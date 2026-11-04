//! The Go bridge owns the controller lease. This pipe carries only its
//! already-admitted terminal operations, never renderer requests or auth.

use crate::manager::{Error, Event, Manager, Spec};
use crate::{manager_direct, protocol};
#[cfg(unix)]
use crate::{manager_process, unix};
use base64::{engine::general_purpose::STANDARD, Engine};
use serde::{Deserialize, Serialize};
use std::io;
#[cfg(unix)]
use std::path::{Path, PathBuf};
use std::sync::{
    atomic::{AtomicBool, Ordering},
    mpsc::{self, Receiver, RecvTimeoutError, SyncSender, TrySendError},
    Arc,
};
use std::thread;
use std::time::{Duration, Instant};

const MAX_REQUEST: usize = (1 << 20) + 4096;
const MAX_INPUT: usize = 64 << 10;
const CONTROL_WAIT: i32 = 50;
const WRITE_TIMEOUT: Duration = Duration::from_secs(1);
const QUEUE_WAIT: Duration = Duration::from_millis(25);
const QUEUE_LIMIT: usize = 64;

#[derive(Deserialize)]
struct Request {
    id: u64,
    #[serde(flatten)]
    operation: Operation,
}

#[derive(Deserialize)]
#[serde(
    tag = "op",
    rename_all = "snake_case",
    rename_all_fields = "camelCase",
    deny_unknown_fields
)]
enum Operation {
    List {},
    Create {
        spec: Spec,
        title: String,
        shell: String,
    },
    Output {
        terminal_id: String,
    },
    Input {
        terminal_id: String,
        data: String,
    },
    Resize {
        terminal_id: String,
        columns: i64,
        rows: i64,
    },
    Rename {
        terminal_id: String,
        title: String,
    },
    Close {
        terminal_id: String,
    },
    Grant {
        epoch: u64,
        token: String,
    },
    Revoke {
        epoch: u64,
    },
    Endpoint {},
    Shutdown {},
}

#[derive(Serialize)]
struct Response<T> {
    #[serde(rename = "type")]
    kind: &'static str,
    id: u64,
    ok: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    value: Option<T>,
    #[serde(skip_serializing_if = "Option::is_none")]
    error: Option<&'static str>,
}

#[derive(Serialize)]
struct EventFrame<T> {
    #[serde(rename = "type")]
    kind: &'static str,
    value: T,
}

pub(super) fn response_line<T: Serialize>(
    id: u64,
    result: Result<T, Error>,
) -> io::Result<Vec<u8>> {
    let (value, error) = match result {
        Ok(value) => (Some(value), None),
        Err(error) => (
            None,
            Some(match error {
                Error::Unavailable => "unavailable",
                Error::NotFound => "not_found",
                Error::Invalid => "invalid",
                Error::Busy => "busy",
            }),
        ),
    };
    encode_line(&Response {
        kind: "response",
        id,
        ok: error.is_none(),
        value,
        error,
    })
}

pub(super) fn event_line(event: Event) -> io::Result<Vec<u8>> {
    match event {
        Event::Output(value) => encode_line(&EventFrame {
            kind: "output",
            value,
        }),
        Event::Exit(value) => encode_line(&EventFrame {
            kind: "exit",
            value,
        }),
    }
}

fn encode_line<T: Serialize>(frame: &T) -> io::Result<Vec<u8>> {
    let mut data = serde_json::to_vec(frame).map_err(|_| protocol::invalid())?;
    data.push(b'\n');
    Ok(data)
}

struct Writer {
    sender: SyncSender<Vec<u8>>,
    failed: AtomicBool,
    finished: AtomicBool,
}

impl Writer {
    fn start() -> io::Result<(Arc<Self>, thread::JoinHandle<io::Result<()>>)> {
        let (sender, receiver) = mpsc::sync_channel(QUEUE_LIMIT);
        let writer = Arc::new(Self {
            sender,
            failed: AtomicBool::new(false),
            finished: AtomicBool::new(false),
        });
        let peer = Arc::clone(&writer);
        let thread = thread::Builder::new()
            .name("terminal-manager-wire".into())
            .spawn(move || {
                let result = peer.drain(receiver);
                if result.is_err() {
                    peer.failed.store(true, Ordering::Release);
                }
                result
            })?;
        Ok((writer, thread))
    }

    fn publish(&self, data: io::Result<Vec<u8>>) -> io::Result<()> {
        if self.failed.load(Ordering::Acquire) {
            return Err(io::ErrorKind::BrokenPipe.into());
        }
        let result = (|| {
            let mut data = data?;
            // A brief burst can use the queue, with bounded wait for a busy
            // writer. Persistent overflow invalidates the owner instead of
            // silently dropping a byte range.
            let deadline = Instant::now() + QUEUE_WAIT;
            loop {
                match self.sender.try_send(data) {
                    Ok(()) => return Ok(()),
                    Err(TrySendError::Full(pending))
                        if !self.failed.load(Ordering::Acquire) && Instant::now() < deadline =>
                    {
                        data = pending;
                        thread::sleep(Duration::from_millis(1));
                    }
                    Err(_) => return Err(io::ErrorKind::BrokenPipe.into()),
                }
            }
        })();
        if result.is_err() {
            self.failed.store(true, Ordering::Release);
        }
        result
    }

    fn drain(&self, receiver: Receiver<Vec<u8>>) -> io::Result<()> {
        #[cfg(windows)]
        let output = windows_control::Output::start()?;
        loop {
            if self.failed.load(Ordering::Acquire) {
                return Err(io::ErrorKind::BrokenPipe.into());
            }
            let data = if self.finished.load(Ordering::Acquire) {
                match receiver.try_recv() {
                    Ok(data) => data,
                    Err(_) => return Ok(()),
                }
            } else {
                match receiver.recv_timeout(Duration::from_millis(CONTROL_WAIT as u64)) {
                    Ok(data) => data,
                    Err(RecvTimeoutError::Timeout) => continue,
                    Err(RecvTimeoutError::Disconnected) => return Ok(()),
                }
            };
            #[cfg(unix)]
            self.write_frame(&data)?;
            #[cfg(windows)]
            output.write(data)?;
        }
    }

    #[cfg(unix)]
    fn write_frame(&self, data: &[u8]) -> io::Result<()> {
        let deadline = Instant::now() + WRITE_TIMEOUT;
        let mut remaining = data;
        while !remaining.is_empty() {
            if self.failed.load(Ordering::Acquire) {
                return Err(io::ErrorKind::BrokenPipe.into());
            }
            let now = Instant::now();
            if now >= deadline {
                return Err(io::ErrorKind::TimedOut.into());
            }
            match unix::write(libc::STDOUT_FILENO, remaining) {
                Ok(0) => return Err(io::ErrorKind::WriteZero.into()),
                Ok(n) => remaining = &remaining[n..],
                Err(error) if error.kind() == io::ErrorKind::Interrupted => {}
                Err(error) if error.kind() == io::ErrorKind::WouldBlock => {
                    let mut fds = [unix::fd(libc::STDOUT_FILENO, libc::POLLOUT)];
                    unix::poll(&mut fds, (deadline - now).as_millis().max(1) as i32)?;
                }
                Err(error) => return Err(error),
            }
        }
        Ok(())
    }

    fn reply<T: Serialize>(&self, id: u64, result: Result<T, Error>) -> io::Result<()> {
        self.publish(response_line(id, result))
    }

    fn event(&self, event: Event) {
        let _ = self.publish(event_line(event));
    }
}

#[cfg(any(unix, test))]
#[derive(Default)]
struct Lines {
    data: Vec<u8>,
    scanned: usize,
}

#[cfg(any(unix, test))]
impl Lines {
    fn request(&mut self) -> io::Result<Option<Request>> {
        let Some(n) = self.data[self.scanned..]
            .iter()
            .position(|byte| *byte == b'\n')
        else {
            self.scanned = self.data.len();
            return if self.scanned <= MAX_REQUEST {
                Ok(None)
            } else {
                Err(protocol::invalid())
            };
        };
        let end = self.scanned + n;
        if end > MAX_REQUEST {
            return Err(protocol::invalid());
        }
        let request = serde_json::from_slice(&self.data[..end]).map_err(|_| protocol::invalid())?;
        self.data.drain(..=end);
        self.scanned = 0;
        Ok(Some(request))
    }
}

fn dispatch(
    manager: &Manager,
    writer: &Writer,
    direct: Option<&manager_direct::Server>,
    request: Request,
) -> io::Result<bool> {
    let id = request.id;
    if direct.is_some()
        && matches!(
            request.operation,
            Operation::Output { .. }
                | Operation::Input { .. }
                | Operation::Resize { .. }
                | Operation::Rename { .. }
        )
    {
        return writer.reply(id, Err::<(), _>(Error::Invalid)).map(|_| true);
    }
    match request.operation {
        Operation::List {} => writer.reply(id, manager.list())?,
        Operation::Create { spec, title, shell } => {
            let result = if title == shell {
                manager.create(spec, title)
            } else {
                Err(Error::Invalid)
            };
            writer.reply(id, result)?;
        }
        Operation::Output { terminal_id } => writer.reply(id, manager.output(&terminal_id))?,
        Operation::Input { terminal_id, data } => {
            let result = if data.len() > MAX_INPUT.div_ceil(3) * 4 {
                Err(Error::Invalid)
            } else {
                STANDARD
                    .decode(data)
                    .map_err(|_| Error::Invalid)
                    .and_then(|data| manager.write(&terminal_id, &data))
            };
            writer.reply(id, result)?;
        }
        Operation::Resize {
            terminal_id,
            columns,
            rows,
        } => writer.reply(id, manager.resize(&terminal_id, columns, rows))?,
        Operation::Rename { terminal_id, title } => {
            writer.reply(id, manager.rename(&terminal_id, &title))?
        }
        Operation::Close { terminal_id } => {
            writer.reply(id, manager.close_terminal(&terminal_id))?
        }
        Operation::Grant { epoch, token } => {
            let direct = direct.ok_or_else(protocol::invalid)?;
            writer.reply(id, direct.grant(epoch, &token))?;
        }
        Operation::Revoke { epoch } => {
            let direct = direct.ok_or_else(protocol::invalid)?;
            writer.reply(id, direct.revoke(epoch))?;
        }
        Operation::Endpoint {} => {
            #[cfg(windows)]
            {
                #[derive(Serialize)]
                struct Endpoint {
                    address: String,
                }
                writer.reply(
                    id,
                    direct
                        .map(|server| Endpoint {
                            address: server.address().to_string(),
                        })
                        .ok_or(Error::Unavailable),
                )?;
            }
            #[cfg(unix)]
            writer.reply(id, Err::<(), _>(Error::Invalid))?;
        }
        Operation::Shutdown {} => {
            if let Some(direct) = direct {
                direct.fence()?;
            }
            writer.reply(id, manager.close())?;
            return Ok(false);
        }
    }
    Ok(true)
}

#[cfg(unix)]
pub fn run() -> io::Result<()> {
    run_manager(Mode::Manager)
}

#[cfg(unix)]
pub fn run_direct(path: &Path) -> io::Result<()> {
    run_manager(Mode::Direct(path.to_path_buf()))
}

#[cfg(windows)]
pub fn run_direct_tcp() -> io::Result<()> {
    run_manager(Mode::DirectTcp)
}

enum Mode {
    #[cfg(unix)]
    Manager,
    #[cfg(unix)]
    Direct(PathBuf),
    #[cfg(windows)]
    DirectTcp,
}

fn run_manager(mode: Mode) -> io::Result<()> {
    setup_control()?;
    let (writer, output) = Writer::start()?;
    let sink = Arc::clone(&writer);
    let hub = Arc::new(manager_direct::Hub::default());
    let direct_events = match &mode {
        #[cfg(unix)]
        Mode::Manager => None,
        #[cfg(unix)]
        Mode::Direct(_) => Some(Arc::clone(&hub)),
        #[cfg(windows)]
        Mode::DirectTcp => Some(Arc::clone(&hub)),
    };
    let manager = Arc::new(Manager::new(start_process, move |event| {
        if let Some(hub) = &direct_events {
            hub.publish(event);
        } else {
            sink.event(event);
        }
    }));
    let direct = match mode {
        #[cfg(unix)]
        Mode::Manager => None,
        #[cfg(unix)]
        Mode::Direct(path) => Some(manager_direct::Server::bind(
            &path,
            Arc::clone(&manager),
            hub,
        )?),
        #[cfg(windows)]
        Mode::DirectTcp => Some(manager_direct::Server::bind_tcp(Arc::clone(&manager), hub)?),
    };
    let result = serve(&manager, &writer, direct.as_ref());
    let direct_cleanup = direct.map_or(Ok(()), manager_direct::Server::stop);
    let cleanup = if matches!(result, Ok(true)) {
        Ok(()) // Explicit shutdown already attempted to close every PTY.
    } else {
        manager
            .close()
            .map_err(|_| io::Error::other("terminal manager cleanup failed"))
    };
    drop(manager);
    writer.finished.store(true, Ordering::Release);
    let flushed = output
        .join()
        .map_err(|_| io::Error::other("terminal manager writer failed"))?;
    result
        .map(|_| ())
        .and(direct_cleanup)
        .and(cleanup)
        .and(flushed)
}

#[cfg(unix)]
fn start_process(spec: Spec) -> io::Result<Arc<dyn crate::manager::Process>> {
    manager_process::start(spec)
        .map(|process| Arc::new(process) as Arc<dyn crate::manager::Process>)
}

#[cfg(windows)]
fn start_process(spec: Spec) -> io::Result<Arc<dyn crate::manager::Process>> {
    crate::windows_process::start(spec)
}

#[cfg(unix)]
fn setup_control() -> io::Result<()> {
    unix::nonblocking(libc::STDIN_FILENO)?;
    unix::nonblocking(libc::STDOUT_FILENO)
}

#[cfg(unix)]
pub(super) fn control_lost() -> bool {
    let mut fds = [unix::fd(libc::STDIN_FILENO, 0)];
    unix::poll(&mut fds, 0).is_err()
        || fds[0].revents & (libc::POLLHUP | libc::POLLERR | libc::POLLNVAL) != 0
}

#[cfg(unix)]
fn read_control(buffer: &mut [u8]) -> io::Result<Option<usize>> {
    let mut fds = [unix::fd(libc::STDIN_FILENO, libc::POLLIN)];
    unix::poll(&mut fds, CONTROL_WAIT)?;
    if fds[0].revents == 0 {
        return Ok(None);
    }
    match unix::read(libc::STDIN_FILENO, buffer) {
        Ok(count) => Ok(Some(count)),
        Err(error)
            if matches!(
                error.kind(),
                io::ErrorKind::WouldBlock | io::ErrorKind::Interrupted
            ) =>
        {
            Ok(None)
        }
        Err(error) => Err(error),
    }
}

#[cfg(windows)]
use windows_control::setup_control;

#[cfg(windows)]
pub(super) fn control_lost() -> bool {
    windows_control::control_lost()
}

// True means an explicit shutdown command already attempted cleanup.
fn serve(
    manager: &Manager,
    writer: &Writer,
    direct: Option<&manager_direct::Server>,
) -> io::Result<bool> {
    #[cfg(unix)]
    let mut lines = Lines::default();
    #[cfg(unix)]
    let mut buffer = [0; 8192];
    #[cfg(windows)]
    let input = windows_control::Input::start()?;
    let mut last_id = 0;
    loop {
        if writer.failed.load(Ordering::Acquire)
            || direct.is_some_and(manager_direct::Server::failed)
        {
            return Err(io::ErrorKind::BrokenPipe.into());
        }
        #[cfg(unix)]
        let request = lines.request()?;
        #[cfg(windows)]
        let request = match input.next()? {
            windows_control::ReadControl::Request(request) => Some(request),
            windows_control::ReadControl::Idle => None,
            windows_control::ReadControl::Eof => return Ok(false),
        };
        if let Some(request) = request {
            if request.id <= last_id {
                return Err(protocol::invalid());
            }
            last_id = request.id;
            if !dispatch(manager, writer, direct, request)? {
                return Ok(true);
            }
            continue;
        }
        #[cfg(unix)]
        match read_control(&mut buffer)? {
            Some(0) if lines.data.is_empty() => return Ok(false),
            Some(0) => return Err(protocol::invalid()),
            Some(n) => lines.data.extend_from_slice(&buffer[..n]),
            None => {}
        }
    }
}

#[cfg(windows)]
mod windows_control {
    use super::{protocol, Request, CONTROL_WAIT, MAX_REQUEST, WRITE_TIMEOUT};
    use std::{
        io::{self, BufRead, BufReader, Read},
        os::windows::io::AsRawHandle,
        ptr,
        sync::{
            atomic::{AtomicU8, Ordering},
            mpsc::{self, Receiver, RecvTimeoutError, SyncSender},
        },
        thread::{self, JoinHandle},
        time::Duration,
    };
    use windows_sys::Win32::{
        Foundation::{
            SetHandleInformation, ERROR_BROKEN_PIPE, ERROR_NO_DATA, ERROR_PIPE_NOT_CONNECTED,
            HANDLE, HANDLE_FLAG_INHERIT, INVALID_HANDLE_VALUE,
        },
        Storage::FileSystem::{GetFileType, ReadFile, WriteFile, FILE_TYPE_PIPE},
        System::{
            Console::{GetStdHandle, STD_INPUT_HANDLE, STD_OUTPUT_HANDLE},
            IO::CancelSynchronousIo,
        },
    };

    const RUNNING: u8 = 0;
    const EOF: u8 = 1;
    const FAILED: u8 = 2;
    // Each worker has exactly one inherited control reader. The direct
    // admission path observes its EOF even during a blocked control operation.
    static CONTROL: AtomicU8 = AtomicU8::new(RUNNING);

    pub(super) fn setup_control() -> io::Result<()> {
        for which in [STD_INPUT_HANDLE, STD_OUTPUT_HANDLE] {
            // SAFETY: these calls query worker-owned standard handles. Clearing
            // inheritance prevents a terminal child from keeping the pipe live.
            unsafe {
                let handle = GetStdHandle(which);
                if handle.is_null()
                    || handle == INVALID_HANDLE_VALUE
                    || GetFileType(handle) != FILE_TYPE_PIPE
                {
                    return Err(protocol::invalid());
                }
                if SetHandleInformation(handle, HANDLE_FLAG_INHERIT, 0) == 0 {
                    return Err(io::Error::last_os_error());
                }
            }
        }
        Ok(())
    }

    pub(in crate::manager_wire) fn control_lost() -> bool {
        CONTROL.load(Ordering::Acquire) != RUNNING
    }

    pub(super) enum ReadControl {
        Request(Request),
        Idle,
        Eof,
    }

    pub(super) struct Input {
        frames: Receiver<Request>,
        thread: JoinHandle<()>,
    }

    impl Input {
        pub(super) fn start() -> io::Result<Self> {
            // Go normally sends one command and awaits its reply. Bounded
            // overflow fails closed instead of hiding EOF behind a full queue.
            let (send, frames) = mpsc::sync_channel(1);
            let thread = thread::Builder::new()
                .name("terminal-control-input".into())
                .spawn(move || {
                    let state = if Self::receive(&send).is_ok() {
                        EOF
                    } else {
                        FAILED
                    };
                    CONTROL.store(state, Ordering::Release);
                })?;
            Ok(Self { frames, thread })
        }

        fn receive(send: &SyncSender<Request>) -> io::Result<()> {
            // SAFETY: startup validated this worker-owned handle, and only this
            // thread reads it until process exit.
            let mut reader = BufReader::new(PipeReader(unsafe { GetStdHandle(STD_INPUT_HANDLE) }));
            let mut bytes = Vec::new();
            loop {
                bytes.clear();
                let count = reader
                    .by_ref()
                    .take((MAX_REQUEST + 2) as u64)
                    .read_until(b'\n', &mut bytes)?;
                if count == 0 {
                    return Ok(());
                }
                if count > MAX_REQUEST + 1 || bytes.pop() != Some(b'\n') {
                    return Err(protocol::invalid());
                }
                let request = serde_json::from_slice(&bytes).map_err(|_| protocol::invalid())?;
                send.try_send(request)
                    .map_err(|_| io::ErrorKind::BrokenPipe)?;
            }
        }

        pub(super) fn next(&self) -> io::Result<ReadControl> {
            let frame = self
                .frames
                .recv_timeout(Duration::from_millis(CONTROL_WAIT as u64));
            match CONTROL.load(Ordering::Acquire) {
                EOF => Ok(ReadControl::Eof),
                FAILED => Err(io::ErrorKind::BrokenPipe.into()),
                _ => match frame {
                    Ok(frame) => Ok(ReadControl::Request(frame)),
                    Err(RecvTimeoutError::Timeout) => Ok(ReadControl::Idle),
                    Err(RecvTimeoutError::Disconnected) => Err(io::ErrorKind::BrokenPipe.into()),
                },
            }
        }
    }

    impl Drop for Input {
        fn drop(&mut self) {
            cancel(&self.thread);
        }
    }

    struct PipeReader(HANDLE);

    impl Read for PipeReader {
        fn read(&mut self, bytes: &mut [u8]) -> io::Result<usize> {
            let mut read = 0;
            let size = bytes.len().min(u32::MAX as usize) as u32;
            // SAFETY: the sole reader owns use of the inherited handle, and
            // the buffer stays writable through the synchronous read.
            let ok =
                unsafe { ReadFile(self.0, bytes.as_mut_ptr(), size, &mut read, ptr::null_mut()) };
            if ok != 0 {
                return Ok(read as usize);
            }
            let error = io::Error::last_os_error();
            match error.raw_os_error().map(|code| code as u32) {
                Some(ERROR_BROKEN_PIPE | ERROR_NO_DATA | ERROR_PIPE_NOT_CONNECTED) => Ok(0),
                _ => Err(error),
            }
        }
    }

    pub(super) struct Output {
        frames: SyncSender<Vec<u8>>,
        result: Receiver<io::Result<()>>,
        thread: JoinHandle<()>,
    }

    impl Output {
        pub(super) fn start() -> io::Result<Self> {
            let (frames, recv) = mpsc::sync_channel::<Vec<u8>>(1);
            let (send, result) = mpsc::sync_channel(1);
            let thread = thread::Builder::new()
                .name("terminal-control-output".into())
                .spawn(move || {
                    // SAFETY: startup validated this worker-owned handle, and
                    // only this thread writes it until process exit.
                    let handle = unsafe { GetStdHandle(STD_OUTPUT_HANDLE) };
                    for frame in recv {
                        let result = write_pipe(handle, &frame);
                        let failed = result.is_err();
                        if send.send(result).is_err() || failed {
                            break;
                        }
                    }
                })?;
            Ok(Self {
                frames,
                result,
                thread,
            })
        }

        pub(super) fn write(&self, data: Vec<u8>) -> io::Result<()> {
            self.frames
                .try_send(data)
                .map_err(|_| io::ErrorKind::BrokenPipe)?;
            self.result
                .recv_timeout(WRITE_TIMEOUT)
                .map_err(|error| match error {
                    RecvTimeoutError::Timeout => io::ErrorKind::TimedOut,
                    RecvTimeoutError::Disconnected => io::ErrorKind::BrokenPipe,
                })?
        }
    }

    impl Drop for Output {
        fn drop(&mut self) {
            // Never join a stuck synchronous write. After cancellation no new
            // frame is submitted, and worker exit releases the inherited pipe.
            cancel(&self.thread);
        }
    }

    fn cancel(thread: &JoinHandle<()>) {
        // SAFETY: the JoinHandle owns this thread handle through the call.
        // ERROR_NOT_FOUND is expected when the thread has no pending I/O.
        unsafe { CancelSynchronousIo(thread.as_raw_handle()) };
    }

    fn write_pipe(handle: HANDLE, mut bytes: &[u8]) -> io::Result<()> {
        while !bytes.is_empty() {
            let mut written = 0;
            let size = bytes.len().min(u32::MAX as usize) as u32;
            // SAFETY: this thread owns use of the inherited output handle, and
            // the buffer remains readable through the synchronous write.
            if unsafe { WriteFile(handle, bytes.as_ptr(), size, &mut written, ptr::null_mut()) }
                == 0
            {
                return Err(io::Error::last_os_error());
            }
            if written == 0 {
                return Err(io::ErrorKind::WriteZero.into());
            }
            bytes = &bytes[written as usize..];
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn command_bound_and_schema_reject_ambiguous_input() {
        let mut lines = Lines::default();
        lines
            .data
            .extend_from_slice(br#"{"id":1,"op":"input","terminalId":"fixture","data":"YQ=="}"#);
        assert!(lines.request().unwrap().is_none());
        lines.data.push(b'\n');
        let request = lines.request().unwrap().unwrap();
        assert_eq!(request.id, 1);
        assert!(matches!(request.operation, Operation::Input { .. }));
        lines.data = b"{\"id\":2,\"op\":\"list\",\"path\":\"untrusted\"}\n".to_vec();
        assert!(lines.request().is_err());
        lines.data = vec![b'x'; MAX_REQUEST + 1];
        assert!(lines.request().is_err());
    }
}
