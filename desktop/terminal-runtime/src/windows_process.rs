//! A Windows console session owned by the Rust manager.
use crate::manager::{Process, Spec};
use std::cmp::Ordering;
use std::ffi::c_void;
use std::fmt::Write as _;
use std::io;
use std::os::windows::io::{AsRawHandle, FromRawHandle, OwnedHandle};
use std::path::Path;
use std::ptr::{null, null_mut};
use std::sync::{mpsc, Arc, Condvar, Mutex, MutexGuard, PoisonError};
use std::thread;
use std::time::{Duration, Instant};
use windows_sys::Win32::Foundation::{
    ERROR_BROKEN_PIPE, ERROR_IO_PENDING, ERROR_NO_DATA, ERROR_PIPE_CONNECTED,
    ERROR_PIPE_NOT_CONNECTED, GENERIC_READ, GENERIC_WRITE, HANDLE, INVALID_HANDLE_VALUE,
    WAIT_OBJECT_0, WAIT_TIMEOUT,
};
use windows_sys::Win32::Globalization::CompareStringOrdinal;
use windows_sys::Win32::Security::Cryptography::{
    BCryptGenRandom, BCRYPT_USE_SYSTEM_PREFERRED_RNG,
};
use windows_sys::Win32::Storage::FileSystem::{
    CreateFileW, ReadFile, WriteFile, FILE_FLAG_FIRST_PIPE_INSTANCE, FILE_FLAG_OVERLAPPED,
    OPEN_EXISTING, PIPE_ACCESS_INBOUND, PIPE_ACCESS_OUTBOUND,
};
use windows_sys::Win32::System::Console::{
    ClosePseudoConsole, CreatePseudoConsole, ResizePseudoConsole, COORD, HPCON,
};
use windows_sys::Win32::System::JobObjects::{
    CreateJobObjectW, JobObjectBasicAccountingInformation, JobObjectExtendedLimitInformation,
    QueryInformationJobObject, SetInformationJobObject, TerminateJobObject,
    JOBOBJECT_BASIC_ACCOUNTING_INFORMATION, JOBOBJECT_EXTENDED_LIMIT_INFORMATION,
    JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
};
use windows_sys::Win32::System::Pipes::{
    ConnectNamedPipe, CreateNamedPipeW, GetNamedPipeClientProcessId, PIPE_REJECT_REMOTE_CLIENTS,
    PIPE_TYPE_BYTE, PIPE_WAIT,
};
use windows_sys::Win32::System::Threading::{
    CreateEventW, CreateProcessW, DeleteProcThreadAttributeList, GetCurrentProcessId,
    GetExitCodeProcess, InitializeProcThreadAttributeList, SetEvent, UpdateProcThreadAttribute,
    WaitForMultipleObjects, WaitForSingleObject, CREATE_UNICODE_ENVIRONMENT,
    EXTENDED_STARTUPINFO_PRESENT, INFINITE, LPPROC_THREAD_ATTRIBUTE_LIST, PROCESS_INFORMATION,
    PROC_THREAD_ATTRIBUTE_JOB_LIST, PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, STARTF_USESTDHANDLES,
    STARTUPINFOEXW,
};
use windows_sys::Win32::System::IO::{CancelIoEx, GetOverlappedResult, OVERLAPPED};

const CLOSE_TIMEOUT: Duration = Duration::from_millis(1500);
const RESIZE_TIMEOUT: Duration = Duration::from_secs(1);
const PIPE_BYTES: u32 = 32 << 10;
const TERMINATED: u32 = 0xc000_013a;

fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(PoisonError::into_inner)
}

fn win(result: i32) -> io::Result<()> {
    if result == 0 {
        Err(io::Error::last_os_error())
    } else {
        Ok(())
    }
}

fn hresult(status: i32) -> io::Result<()> {
    if status < 0 {
        Err(io::Error::other(format!(
            "ConPTY HRESULT 0x{:08x}",
            status as u32
        )))
    } else {
        Ok(())
    }
}

fn invalid() -> io::Error {
    io::Error::new(
        io::ErrorKind::InvalidInput,
        "invalid Windows terminal specification",
    )
}

fn stopped() -> io::Error {
    io::Error::new(io::ErrorKind::BrokenPipe, "terminal pipe closed")
}

fn timed_out() -> io::Error {
    io::Error::new(
        io::ErrorKind::TimedOut,
        "Windows terminal operation timed out",
    )
}

// A successful creation API transfers a real handle to this caller.
unsafe fn owned(handle: HANDLE) -> io::Result<OwnedHandle> {
    if handle.is_null() || handle == INVALID_HANDLE_VALUE {
        Err(io::Error::last_os_error())
    } else {
        Ok(unsafe { OwnedHandle::from_raw_handle(handle) })
    }
}

fn event() -> io::Result<OwnedHandle> {
    // No name or inheritable security attributes. Each waiter owns its event.
    unsafe { owned(CreateEventW(null(), 1, 0, null())) }
}

pub(crate) fn random_bytes(bytes: &mut [u8]) -> io::Result<()> {
    let size = u32::try_from(bytes.len()).map_err(|_| invalid())?;
    // The system provider writes only the supplied destination.
    let status = unsafe {
        BCryptGenRandom(
            null_mut(),
            bytes.as_mut_ptr(),
            size,
            BCRYPT_USE_SYSTEM_PREFERRED_RNG,
        )
    };
    if status < 0 {
        Err(io::Error::other("Windows random generator unavailable"))
    } else {
        Ok(())
    }
}

#[derive(Clone, Copy)]
enum Direction {
    Input,
    Output,
}

struct Pipe {
    endpoint: Mutex<Option<Arc<OwnedHandle>>>,
    stop: OwnedHandle,
}

impl Pipe {
    fn pair(direction: Direction) -> io::Result<(Self, OwnedHandle)> {
        let mut nonce = [0u8; 16];
        random_bytes(&mut nonce)?;
        let mut name = String::from(r"\\.\pipe\reasonix-terminal-");
        for byte in nonce {
            write!(name, "{byte:02x}").expect("writing to String");
        }
        let name = wide(&name)?;
        let (server_access, client_access) = match direction {
            Direction::Input => (PIPE_ACCESS_OUTBOUND, GENERIC_READ),
            Direction::Output => (PIPE_ACCESS_INBOUND, GENERIC_WRITE),
        };
        // ConPTY requires synchronous handles, so only our end is overlapped.
        // A random first-instance pipe accepts exactly one local peer.
        let server = unsafe {
            owned(CreateNamedPipeW(
                name.as_ptr(),
                server_access | FILE_FLAG_OVERLAPPED | FILE_FLAG_FIRST_PIPE_INSTANCE,
                PIPE_TYPE_BYTE | PIPE_WAIT | PIPE_REJECT_REMOTE_CLIENTS,
                1,
                PIPE_BYTES,
                PIPE_BYTES,
                0,
                null(),
            ))?
        };
        let client = unsafe {
            owned(CreateFileW(
                name.as_ptr(),
                client_access,
                0,
                null(),
                OPEN_EXISTING,
                0,
                null_mut(),
            ))?
        };
        let ready = event()?;
        let mut connect = OVERLAPPED {
            hEvent: ready.as_raw_handle(),
            ..OVERLAPPED::default()
        };
        let connected = unsafe { ConnectNamedPipe(server.as_raw_handle(), &mut connect) };
        if connected == 0 {
            let error = io::Error::last_os_error();
            match error.raw_os_error().map(|code| code as u32) {
                Some(ERROR_PIPE_CONNECTED) => {}
                Some(ERROR_IO_PENDING) => {
                    // The synchronous client open already completed. This
                    // branch only handles an outstanding connect defensively.
                    unsafe { cancel_pending(server.as_raw_handle(), &connect) };
                    return Err(io::Error::other("terminal pipe connection was not ready"));
                }
                _ => return Err(error),
            }
        }
        let mut client_pid = 0;
        unsafe {
            win(GetNamedPipeClientProcessId(
                server.as_raw_handle(),
                &mut client_pid,
            ))?;
            if client_pid != GetCurrentProcessId() {
                return Err(io::Error::new(
                    io::ErrorKind::PermissionDenied,
                    "unexpected terminal pipe peer",
                ));
            }
        }
        Ok((
            Self {
                endpoint: Mutex::new(Some(Arc::new(server))),
                stop: event()?,
            },
            client,
        ))
    }

    fn stop(&self) -> io::Result<()> {
        let signaled = unsafe { win(SetEvent(self.stop.as_raw_handle())) };
        lock(&self.endpoint).take();
        signaled
    }

    fn transfer(
        &self,
        operation: impl FnOnce(HANDLE, *mut OVERLAPPED) -> i32,
    ) -> io::Result<usize> {
        let endpoint = lock(&self.endpoint).clone().ok_or_else(stopped)?;
        let handle = endpoint.as_raw_handle();
        let stop = self.stop.as_raw_handle();
        match unsafe { WaitForSingleObject(stop, 0) } {
            WAIT_OBJECT_0 => return Err(stopped()),
            WAIT_TIMEOUT => {}
            _ => return Err(io::Error::last_os_error()),
        }
        let complete = event()?;
        let mut request = OVERLAPPED {
            hEvent: complete.as_raw_handle(),
            ..OVERLAPPED::default()
        };
        if operation(handle, &mut request) == 0 {
            let error = io::Error::last_os_error();
            if error.raw_os_error() != Some(ERROR_IO_PENDING as i32) {
                return Err(error);
            }
            let handles = [stop, complete.as_raw_handle()];
            match unsafe {
                WaitForMultipleObjects(handles.len() as u32, handles.as_ptr(), 0, INFINITE)
            } {
                WAIT_OBJECT_0 => {
                    unsafe { cancel_pending(handle, &request) };
                    return Err(stopped());
                }
                result if result == WAIT_OBJECT_0 + 1 => {}
                _ => {
                    let error = io::Error::last_os_error();
                    unsafe { cancel_pending(handle, &request) };
                    return Err(error);
                }
            }
        }
        let mut count = 0;
        // A synchronous result or the completion event makes the buffer safe.
        unsafe { win(GetOverlappedResult(handle, &request, &mut count, 0))? };
        Ok(count as usize)
    }
}

/// The caller owns this operation and keeps its event and buffer alive until
/// completion. CancelIoEx only requests cancellation, so settle it before
/// returning even if cancellation races with normal completion.
unsafe fn cancel_pending(handle: HANDLE, request: &OVERLAPPED) {
    unsafe {
        CancelIoEx(handle, request);
        let mut ignored = 0;
        GetOverlappedResult(handle, request, &mut ignored, 1);
    }
}

fn pipe_eof(error: &io::Error) -> bool {
    error.kind() == io::ErrorKind::BrokenPipe
        || matches!(
            error.raw_os_error().map(|code| code as u32),
            Some(ERROR_BROKEN_PIPE | ERROR_NO_DATA | ERROR_PIPE_NOT_CONNECTED)
        )
}

fn wide(value: &str) -> io::Result<Vec<u16>> {
    if value.contains('\0') {
        return Err(invalid());
    }
    Ok(value.encode_utf16().chain([0]).collect())
}

// The Windows CRT interprets backslashes preceding a quote as escape syntax.
fn append_argument(argument: &str, command: &mut Vec<u16>) -> io::Result<()> {
    if argument.contains('\0') {
        return Err(invalid());
    }
    let quote = argument.is_empty() || argument.contains([' ', '\t']);
    if quote {
        command.push(b'"' as u16);
    }
    let mut slashes = 0;
    for unit in argument.encode_utf16() {
        match unit {
            92 => slashes += 1,
            _ => {
                let count = if unit == 34 { slashes * 2 + 1 } else { slashes };
                command.extend(std::iter::repeat_n(92, count));
                command.push(unit);
                slashes = 0;
            }
        }
    }
    let tail = if quote { slashes * 2 } else { slashes };
    command.extend(std::iter::repeat_n(92, tail));
    if quote {
        command.push(b'"' as u16);
    }
    Ok(())
}

fn command_line(spec: &Spec) -> io::Result<Vec<u16>> {
    let mut command = Vec::new();
    append_argument(&spec.path, &mut command)?;
    for arg in &spec.args {
        command.push(b' ' as u16);
        append_argument(arg, &mut command)?;
    }
    command.push(0);
    if command.len() > 32767 {
        return Err(invalid());
    }
    Ok(command)
}

fn env_order(a: &[u16], b: &[u16]) -> Ordering {
    // Names are nonempty, valid UTF-16 and short enough for the API.
    let result =
        unsafe { CompareStringOrdinal(a.as_ptr(), a.len() as i32, b.as_ptr(), b.len() as i32, 1) };
    result.cmp(&2)
}

fn environment_block(entries: &[String]) -> io::Result<Vec<u16>> {
    let mut pairs = Vec::with_capacity(entries.len());
    for entry in entries {
        // Windows includes hidden keys such as "=C:". Their separator is
        // the second '='. Preserve the key while ordering case-insensitively.
        let rest = entry.strip_prefix('=').unwrap_or(entry);
        let (key, _) = rest.split_once('=').ok_or_else(invalid)?;
        if key.is_empty() {
            return Err(invalid());
        }
        let key_end = entry.len() - rest.len() + key.len();
        let key_len = entry[..key_end].encode_utf16().count();
        if key_len > i32::MAX as usize {
            return Err(invalid());
        }
        pairs.push((wide(entry)?, key_len));
    }
    // Stable ordering permits last-value-wins for duplicate keys.
    pairs.sort_by(|(a, a_len), (b, b_len)| env_order(&a[..*a_len], &b[..*b_len]));
    let mut pairs = pairs.into_iter().peekable();
    let mut block = Vec::new();
    while let Some((entry, len)) = pairs.next() {
        if !pairs.peek().is_some_and(|(next, next_len)| {
            env_order(&entry[..len], &next[..*next_len]) == Ordering::Equal
        }) {
            block.extend(entry);
        }
    }
    if block.is_empty() {
        block.push(0);
    }
    block.push(0);
    Ok(block)
}

fn size(columns: i64, rows: i64) -> io::Result<COORD> {
    if !(1..=1000).contains(&columns) || !(1..=500).contains(&rows) {
        return Err(invalid());
    }
    Ok(COORD {
        X: columns as i16,
        Y: rows as i16,
    })
}

struct Attributes(Vec<usize>);

impl Attributes {
    fn new() -> io::Result<Self> {
        let mut bytes = 0;
        unsafe { InitializeProcThreadAttributeList(null_mut(), 2, 0, &mut bytes) };
        if bytes == 0 {
            return Err(io::Error::last_os_error());
        }
        let mut storage = vec![0; bytes.div_ceil(size_of::<usize>())];
        unsafe {
            win(InitializeProcThreadAttributeList(
                storage.as_mut_ptr().cast(),
                2,
                0,
                &mut bytes,
            ))?;
        }
        Ok(Self(storage))
    }

    fn pointer(&mut self) -> LPPROC_THREAD_ATTRIBUTE_LIST {
        self.0.as_mut_ptr().cast()
    }

    fn set(&mut self, attribute: u32, value: *const c_void, size: usize) -> io::Result<()> {
        unsafe {
            win(UpdateProcThreadAttribute(
                self.pointer(),
                0,
                attribute as usize,
                value,
                size,
                null_mut(),
                null(),
            ))
        }
    }
}

impl Drop for Attributes {
    fn drop(&mut self) {
        unsafe { DeleteProcThreadAttributeList(self.pointer()) };
    }
}

struct Job(OwnedHandle);

impl Job {
    fn new() -> io::Result<Self> {
        let job = unsafe { owned(CreateJobObjectW(null(), null()))? };
        let mut limits = JOBOBJECT_EXTENDED_LIMIT_INFORMATION::default();
        limits.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE;
        unsafe {
            win(SetInformationJobObject(
                job.as_raw_handle(),
                JobObjectExtendedLimitInformation,
                (&limits as *const JOBOBJECT_EXTENDED_LIMIT_INFORMATION).cast(),
                size_of_val(&limits) as u32,
            ))?;
        }
        Ok(Self(job))
    }

    fn terminate(&self) -> io::Result<()> {
        unsafe { win(TerminateJobObject(self.0.as_raw_handle(), TERMINATED)) }
    }

    fn wait_empty(&self, deadline: Instant) -> io::Result<()> {
        loop {
            let mut stats = JOBOBJECT_BASIC_ACCOUNTING_INFORMATION::default();
            unsafe {
                win(QueryInformationJobObject(
                    self.0.as_raw_handle(),
                    JobObjectBasicAccountingInformation,
                    (&mut stats as *mut JOBOBJECT_BASIC_ACCOUNTING_INFORMATION).cast(),
                    size_of_val(&stats) as u32,
                    null_mut(),
                ))?;
            }
            if stats.ActiveProcesses == 0 {
                return Ok(());
            }
            let remaining = deadline.saturating_duration_since(Instant::now());
            if remaining.is_zero() {
                return Err(timed_out());
            }
            thread::sleep(remaining.min(Duration::from_millis(5)));
        }
    }
}

struct Console(HPCON);

impl Drop for Console {
    fn drop(&mut self) {
        unsafe { ClosePseudoConsole(self.0) };
    }
}

struct Resize {
    size: COORD,
    reply: mpsc::SyncSender<io::Result<()>>,
}

#[derive(Default)]
struct ControlState {
    pending: Option<Resize>,
    resizing: bool,
    closing: bool,
    closed: bool,
}

#[derive(Default)]
struct Control {
    state: Mutex<ControlState>,
    changed: Condvar,
}

struct ConsoleThread(Arc<Control>);

impl ConsoleThread {
    fn start(console: Console) -> io::Result<Self> {
        let control = Arc::new(Control::default());
        let worker = Arc::clone(&control);
        // Resize and ClosePseudoConsole may synchronously wait for ConHost.
        // Keep them off callers so forced close can still stop the pipes.
        thread::Builder::new()
            .name("reasonix-conpty-control".into())
            .spawn(move || {
                loop {
                    let mut state = worker
                        .changed
                        .wait_while(lock(&worker.state), |state| {
                            !state.closing && state.pending.is_none()
                        })
                        .unwrap_or_else(PoisonError::into_inner);
                    if state.closing {
                        break;
                    }
                    let resize = state.pending.take().expect("pending resize");
                    drop(state);
                    let result = unsafe { hresult(ResizePseudoConsole(console.0, resize.size)) };
                    lock(&worker.state).resizing = false;
                    let _ = resize.reply.send(result);
                }
                drop(console);
                lock(&worker.state).closed = true;
                worker.changed.notify_all();
            })?;
        Ok(Self(control))
    }

    fn resize(&self, size: COORD) -> io::Result<()> {
        let (reply, receipt) = mpsc::sync_channel(1);
        {
            let mut state = lock(&self.0.state);
            if state.closing {
                return Err(stopped());
            }
            if state.resizing {
                return Err(io::Error::new(
                    io::ErrorKind::WouldBlock,
                    "terminal resize in progress",
                ));
            }
            state.resizing = true;
            state.pending = Some(Resize { size, reply });
        }
        self.0.changed.notify_one();
        match receipt.recv_timeout(RESIZE_TIMEOUT) {
            Ok(result) => result,
            Err(mpsc::RecvTimeoutError::Timeout) => Err(timed_out()),
            Err(mpsc::RecvTimeoutError::Disconnected) => Err(stopped()),
        }
    }

    fn begin_close(&self) {
        let mut state = lock(&self.0.state);
        state.closing = true;
        state.pending.take();
        self.0.changed.notify_all();
    }

    fn wait_closed(&self, deadline: Instant) -> io::Result<()> {
        let (state, _) = self
            .0
            .changed
            .wait_timeout_while(
                lock(&self.0.state),
                deadline.saturating_duration_since(Instant::now()),
                |state| !state.closed,
            )
            .unwrap_or_else(PoisonError::into_inner);
        if state.closed {
            Ok(())
        } else {
            Err(timed_out())
        }
    }
}

impl Drop for ConsoleThread {
    fn drop(&mut self) {
        self.begin_close();
    }
}

struct WindowsProcess {
    // Drop releases the owned job and both I/O endpoints before requesting
    // console close. No other process inherits the job handle.
    job: Job,
    process: OwnedHandle,
    input: Pipe,
    output: Pipe,
    console: ConsoleThread,
}

pub(crate) fn start(spec: Spec) -> io::Result<Arc<dyn Process>> {
    WindowsProcess::start(spec).map(|process| Arc::new(process) as Arc<dyn Process>)
}

impl WindowsProcess {
    fn start(spec: Spec) -> io::Result<Self> {
        if !Path::new(&spec.path).is_absolute() || !Path::new(&spec.dir).is_absolute() {
            return Err(invalid());
        }
        let dimensions = size(spec.columns, spec.rows)?;
        let path = wide(&spec.path)?;
        let cwd = wide(&spec.dir)?;
        let mut command = command_line(&spec)?;
        let environment = environment_block(&spec.env)?;
        let job = Job::new()?;
        let job_handle = job.0.as_raw_handle();
        let (input, console_input) = Pipe::pair(Direction::Input)?;
        let (output, console_output) = Pipe::pair(Direction::Output)?;
        let mut handle = 0;
        unsafe {
            hresult(CreatePseudoConsole(
                dimensions,
                console_input.as_raw_handle(),
                console_output.as_raw_handle(),
                0,
                &mut handle,
            ))?;
        }
        let console = ConsoleThread::start(Console(handle))?;

        // The job handle array outlives the attribute list. Assignment is
        // atomic at child creation, including abrupt manager death at launch.
        let mut attributes = Attributes::new()?;
        attributes.set(
            PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE,
            handle as *const c_void,
            size_of::<HPCON>(),
        )?;
        attributes.set(
            PROC_THREAD_ATTRIBUTE_JOB_LIST,
            (&job_handle as *const HANDLE).cast(),
            size_of::<HANDLE>(),
        )?;
        let mut startup = STARTUPINFOEXW::default();
        startup.StartupInfo.cb = size_of_val(&startup) as u32;
        // Explicit null standard handles select ConPTY even when the
        // manager itself has redirected standard input or output.
        startup.StartupInfo.dwFlags = STARTF_USESTDHANDLES;
        startup.lpAttributeList = attributes.pointer();
        let mut process = PROCESS_INFORMATION::default();
        unsafe {
            win(CreateProcessW(
                path.as_ptr(),
                command.as_mut_ptr(),
                null(),
                null(),
                0,
                CREATE_UNICODE_ENVIRONMENT | EXTENDED_STARTUPINFO_PRESENT,
                environment.as_ptr().cast(),
                cwd.as_ptr(),
                &startup.StartupInfo,
                &mut process,
            ))?;
        }
        drop(console_input);
        drop(console_output);
        let (process_handle, thread_handle) = unsafe {
            (
                OwnedHandle::from_raw_handle(process.hProcess),
                OwnedHandle::from_raw_handle(process.hThread),
            )
        };
        drop(thread_handle);
        Ok(Self {
            job,
            process: process_handle,
            input,
            output,
            console,
        })
    }
}

impl Process for WindowsProcess {
    fn read(&self, data: &mut [u8]) -> io::Result<usize> {
        let len = data.len().min(PIPE_BYTES as usize);
        if len == 0 {
            return Ok(0);
        }
        match self.output.transfer(|handle, request| unsafe {
            ReadFile(handle, data.as_mut_ptr(), len as u32, null_mut(), request)
        }) {
            Err(error) if pipe_eof(&error) => Ok(0),
            result => result,
        }
    }

    fn write(&self, data: &[u8]) -> io::Result<usize> {
        let len = data.len().min(PIPE_BYTES as usize);
        if len == 0 {
            return Ok(0);
        }
        self.input.transfer(|handle, request| unsafe {
            WriteFile(handle, data.as_ptr(), len as u32, null_mut(), request)
        })
    }

    fn resize(&self, columns: i64, rows: i64) -> io::Result<()> {
        self.console.resize(size(columns, rows)?)
    }

    fn wait(&self) -> io::Result<i64> {
        let process = self.process.as_raw_handle();
        if unsafe { WaitForSingleObject(process, INFINITE) } != WAIT_OBJECT_0 {
            return Err(io::Error::last_os_error());
        }
        let mut status = 0;
        let result = unsafe { win(GetExitCodeProcess(process, &mut status)) };
        // The manager continues reading. Closing only input here allows
        // final output to drain while ConHost disconnects from its client.
        let _ = self.input.stop();
        let _ = self.job.terminate();
        self.console.begin_close();
        result.map(|()| i64::from(status))
    }

    fn close(&self) -> io::Result<()> {
        let deadline = Instant::now() + CLOSE_TIMEOUT;
        // Do not wait for a synchronous ConHost operation with either
        // pipe still held open by this process.
        let input = self.input.stop();
        let output = self.output.stop();
        let job = self.job.terminate();
        self.console.begin_close();
        let stopped = self.job.wait_empty(deadline);
        let console = self.console.wait_closed(deadline);
        input.and(output).and(job).and(stopped).and(console)
    }
}

#[cfg(test)]
#[path = "windows_process_tests.rs"]
mod tests;
