//! Adapter from a manager-owned terminal to the single-threaded PTY worker.
use crate::manager::{Process, Spec};
use crate::unix;
use serde::{Deserialize, Serialize};
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::os::unix::process::CommandExt;
use std::path::Path;
use std::process::{Child, Command, Stdio};
use std::sync::{Arc, Condvar, Mutex, MutexGuard};
use std::thread;
use std::time::{Duration, Instant};

const CONTROL_LIMIT: usize = 1 << 20;
const REPORT_LIMIT: usize = 4 << 10;
const START_TIMEOUT: Duration = Duration::from_secs(3);
const RESIZE_TIMEOUT: Duration = Duration::from_secs(1);
const WORKER_GRACE: Duration = Duration::from_millis(1500);
const CLOSE_TIMEOUT: Duration = Duration::from_millis(1800);
const POLL_MS: i32 = 25;
static SPAWN_GATE: Mutex<()> = Mutex::new(());

#[derive(Serialize)]
#[serde(tag = "op", rename_all = "snake_case")]
enum Request<'a> {
    Start(&'a Spec),
    Resize { id: u64, columns: i64, rows: i64 },
}

#[derive(Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
enum Report {
    Ready { ok: bool, pid: Option<i32> },
    Resize { id: u64, ok: bool },
    Exit { code: i32 },
}

fn unavailable() -> io::Error {
    io::Error::other("terminal worker is unavailable")
}

fn invalid() -> io::Error {
    io::Error::new(
        io::ErrorKind::InvalidInput,
        "invalid terminal worker request",
    )
}

fn deadline_error() -> io::Error {
    io::Error::new(io::ErrorKind::TimedOut, "terminal worker deadline expired")
}

fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(|error| error.into_inner())
}

struct Resize {
    id: u64,
    result: Option<bool>,
}

#[derive(Default)]
struct Status {
    ready: bool,
    closed: bool,
    stop_deadline: Option<Instant>,
    next_resize: u64,
    resize: Option<Resize>,
    exit: Option<Result<i32, ()>>,
}

struct State {
    status: Mutex<Status>,
    changed: Condvar,
    control: Mutex<Option<OwnedFd>>,
}

impl State {
    fn stop(&self) {
        let mut status = lock(&self.status);
        if status.stop_deadline.is_some() {
            return;
        }
        status.stop_deadline = Some(Instant::now() + WORKER_GRACE);
        self.changed.notify_all();
        drop(status);
        // Closing the sole writer sends FD 3 EOF, even if raw output is full.
        lock(&self.control).take();
    }

    fn stop_deadline(&self) -> Option<Instant> {
        lock(&self.status).stop_deadline
    }

    fn send(&self, request: Request<'_>, deadline: Instant) -> io::Result<()> {
        let mut bytes = serde_json::to_vec(&request).map_err(|_| invalid())?;
        if bytes.len() >= CONTROL_LIMIT {
            return Err(invalid());
        }
        bytes.push(b'\n');
        let control = lock(&self.control);
        let fd = control.as_ref().ok_or_else(unavailable)?.as_raw_fd();
        let mut remaining = bytes.as_slice();
        while !remaining.is_empty() {
            if self.stop_deadline().is_some() {
                return Err(unavailable());
            }
            if Instant::now() >= deadline {
                return Err(deadline_error());
            }
            match unix::write(fd, remaining) {
                Ok(0) => return Err(unavailable()),
                Ok(count) => remaining = &remaining[count..],
                Err(error) if retryable(&error) => poll(fd, libc::POLLOUT)?,
                Err(_) => return Err(unavailable()),
            }
        }
        Ok(())
    }

    fn await_until(
        &self,
        deadline: Instant,
        waiting: impl Fn(&Status) -> bool,
    ) -> MutexGuard<'_, Status> {
        self.changed
            .wait_timeout_while(
                lock(&self.status),
                deadline.saturating_duration_since(Instant::now()),
                |status| waiting(status),
            )
            .unwrap_or_else(|error| error.into_inner())
            .0
    }

    fn reserve_resize(&self, deadline: Instant) -> io::Result<u64> {
        let mut status = self.await_until(deadline, |status| {
            status.resize.is_some() && status.stop_deadline.is_none()
        });
        if status.stop_deadline.is_some() {
            return Err(unavailable());
        }
        if status.resize.is_some() || Instant::now() >= deadline {
            return Err(deadline_error());
        }
        let id = status.next_resize.checked_add(1).ok_or_else(unavailable)?;
        status.next_resize = id;
        status.resize = Some(Resize { id, result: None });
        Ok(id)
    }
}

pub(crate) struct WorkerProcess {
    state: Arc<State>,
    input: Mutex<Option<OwnedFd>>,
    output: Mutex<Option<OwnedFd>>,
}

pub(crate) fn start(spec: Spec) -> io::Result<WorkerProcess> {
    start_at(spec, &std::env::current_exe().map_err(|_| unavailable())?)
}

fn start_at(spec: Spec, executable: &Path) -> io::Result<WorkerProcess> {
    let Spawned {
        child,
        input,
        output,
        control,
        reports,
    } = spawn_worker(executable)?;
    let state = Arc::new(State {
        status: Mutex::new(Status::default()),
        changed: Condvar::new(),
        control: Mutex::new(Some(control)),
    });
    let process = WorkerProcess {
        state: Arc::clone(&state),
        input: Mutex::new(Some(input)),
        output: Mutex::new(Some(output)),
    };
    thread::Builder::new()
        .name("terminal-worker-monitor".into())
        .spawn(move || monitor(child, reports, &state))
        .map_err(|_| unavailable())?;
    let deadline = Instant::now() + START_TIMEOUT;
    process.state.send(Request::Start(&spec), deadline)?;
    let status = process.state.await_until(deadline, |status| {
        !status.ready && status.stop_deadline.is_none()
    });
    let ready = status.ready;
    drop(status);
    if ready {
        Ok(process)
    } else {
        Err(unavailable())
    }
}

struct Spawned {
    child: ChildGuard,
    input: OwnedFd,
    output: OwnedFd,
    control: OwnedFd,
    reports: OwnedFd,
}

fn pipe() -> io::Result<(OwnedFd, OwnedFd)> {
    let (reader, writer) = io::pipe().map_err(|_| unavailable())?;
    Ok((reader.into(), writer.into()))
}

fn child_fd(fd: &OwnedFd) -> io::Result<OwnedFd> {
    // SAFETY: fcntl duplicates a valid owned descriptor. Keeping the source
    // above FD 4 prevents a dup2 from overwriting the other source descriptor.
    let copied = unsafe { libc::fcntl(fd.as_raw_fd(), libc::F_DUPFD_CLOEXEC, 5) };
    if copied < 0 {
        return Err(unavailable());
    }
    // SAFETY: fcntl returned a new owned descriptor.
    Ok(unsafe { OwnedFd::from_raw_fd(copied) })
}

fn spawn_worker(executable: &Path) -> io::Result<Spawned> {
    // Darwin's std pipe() sets CLOEXEC after allocation. Serialize worker
    // spawns so another exec cannot inherit an unrelated control writer in
    // that short interval and keep its shell alive when the manager exits.
    let _spawn = lock(&SPAWN_GATE);
    let (stdin, input) = pipe()?;
    let (output, stdout) = pipe()?;
    let (child_control, control) = pipe()?;
    let (reports, child_reports) = pipe()?;
    let child_control = child_fd(&child_control)?;
    let child_reports = child_fd(&child_reports)?;
    for fd in [&input, &output, &control, &reports] {
        unix::nonblocking(fd.as_raw_fd()).map_err(|_| unavailable())?;
    }
    let mut command = Command::new(executable);
    command
        .env_clear()
        .stdin(Stdio::from(stdin))
        .stdout(Stdio::from(stdout))
        .stderr(Stdio::null());
    // SAFETY: the callback only duplicates preopened descriptors. It runs
    // no manager code before exec, and all other pipe ends are CLOEXEC.
    unsafe {
        command.pre_exec(move || {
            if libc::dup2(child_control.as_raw_fd(), 3) < 0
                || libc::dup2(child_reports.as_raw_fd(), 4) < 0
            {
                return Err(io::Error::last_os_error());
            }
            Ok(())
        });
    }
    let child = ChildGuard(command.spawn().map_err(|_| unavailable())?);
    Ok(Spawned {
        child,
        input,
        output,
        control,
        reports,
    })
}

struct ChildGuard(Child);

impl Drop for ChildGuard {
    fn drop(&mut self) {
        // Only the monitor reaps the exec child. If starting that thread
        // failed, no shell start request was sent yet.
        if matches!(self.0.try_wait(), Ok(None)) {
            let _ = self.0.kill();
            let _ = self.0.wait();
        }
    }
}

fn retryable(error: &io::Error) -> bool {
    matches!(
        error.kind(),
        io::ErrorKind::WouldBlock | io::ErrorKind::Interrupted
    )
}

fn poll(fd: RawFd, events: i16) -> io::Result<()> {
    unix::poll(&mut [unix::fd(fd, events)], POLL_MS).map_err(|_| unavailable())
}

fn monitor(mut child: ChildGuard, reports: OwnedFd, state: &State) {
    let exit = unix::ChildExit::watch(child.0.id() as libc::pid_t);
    let receipt = receive_reports(reports.as_raw_fd(), state);
    state.stop();
    drop(reports);
    let deadline = state.stop_deadline().expect("worker shutdown requested");
    let exited = wait_for_child(&mut child.0, exit, deadline);
    let mut status = lock(&state.status);
    status.exit = Some(if exited {
        receipt.map_err(|_| ())
    } else {
        Err(())
    });
    state.changed.notify_all();
}

fn wait_for_child(child: &mut Child, mut exit: unix::ChildExit, deadline: Instant) -> bool {
    loop {
        match child.try_wait() {
            Ok(Some(status)) => return status.success(),
            Ok(None) if Instant::now() < deadline => exit.wait(deadline),
            _ => {
                // If the worker did not acknowledge a graceful stop, signal
                // only the exact exec child. Its shell PID is never trusted
                // as authority to signal an unrelated process from here.
                let _ = child.kill();
                let _ = child.wait();
                return false;
            }
        }
    }
}

fn receive_reports(fd: RawFd, state: &State) -> io::Result<i32> {
    let mut pending = Vec::new();
    let mut buffer = [0u8; REPORT_LIMIT];
    loop {
        if state
            .stop_deadline()
            .is_some_and(|deadline| Instant::now() >= deadline)
        {
            return Err(deadline_error());
        }
        match unix::read(fd, &mut buffer) {
            Ok(0) => return Err(unavailable()),
            Ok(count) => pending.extend_from_slice(&buffer[..count]),
            Err(error) if retryable(&error) => {
                poll(fd, libc::POLLIN)?;
                continue;
            }
            Err(_) => return Err(unavailable()),
        }
        while let Some(end) = pending.iter().position(|&byte| byte == b'\n') {
            if end >= REPORT_LIMIT {
                return Err(unavailable());
            }
            let report = serde_json::from_slice(&pending[..end]).map_err(|_| unavailable())?;
            pending.drain(..=end);
            if let Some(code) = accept_report(state, report)? {
                if !pending.is_empty() {
                    return Err(unavailable());
                }
                return Ok(code);
            }
        }
        if pending.len() >= REPORT_LIMIT {
            return Err(unavailable());
        }
    }
}

fn accept_report(state: &State, report: Report) -> io::Result<Option<i32>> {
    let mut status = lock(&state.status);
    match report {
        Report::Ready {
            ok: true,
            pid: Some(pid),
        } if !status.ready && pid > 1 => status.ready = true,
        Report::Resize { id, ok } if status.ready => {
            let resize = status
                .resize
                .as_mut()
                .filter(|resize| resize.id == id && resize.result.is_none())
                .ok_or_else(unavailable)?;
            resize.result = Some(ok);
        }
        Report::Exit { code } if status.ready && (-1..=255).contains(&code) => {
            return Ok(Some(code))
        }
        _ => return Err(unavailable()),
    }
    state.changed.notify_all();
    Ok(None)
}

impl Process for WorkerProcess {
    fn read(&self, bytes: &mut [u8]) -> io::Result<usize> {
        loop {
            if bytes.is_empty() || lock(&self.state.status).closed {
                return Ok(0);
            }
            let output = lock(&self.output);
            let Some(fd) = output.as_ref().map(AsRawFd::as_raw_fd) else {
                return Ok(0);
            };
            match unix::read(fd, bytes) {
                Ok(count) => return Ok(count),
                Err(error) if retryable(&error) => poll(fd, libc::POLLIN)?,
                Err(_) => {
                    self.state.stop();
                    return Err(unavailable());
                }
            }
        }
    }

    fn write(&self, bytes: &[u8]) -> io::Result<usize> {
        if bytes.is_empty() {
            return Ok(0);
        }
        loop {
            if self.state.stop_deadline().is_some() {
                return Err(unavailable());
            }
            let input = lock(&self.input);
            let fd = input.as_ref().ok_or_else(unavailable)?.as_raw_fd();
            match unix::write(fd, bytes) {
                Ok(count) => return Ok(count),
                Err(error) if retryable(&error) => poll(fd, libc::POLLOUT)?,
                Err(_) => {
                    self.state.stop();
                    return Err(unavailable());
                }
            }
        }
    }

    fn resize(&self, columns: i64, rows: i64) -> io::Result<()> {
        crate::protocol::size(columns, rows).ok_or_else(invalid)?;
        let deadline = Instant::now() + RESIZE_TIMEOUT;
        let id = self.state.reserve_resize(deadline)?;
        if let Err(error) = self
            .state
            .send(Request::Resize { id, columns, rows }, deadline)
        {
            self.state.stop();
            return Err(error);
        }
        let mut status = self.state.await_until(deadline, |status| {
            status.stop_deadline.is_none()
                && status
                    .resize
                    .as_ref()
                    .is_some_and(|resize| resize.result.is_none())
        });
        let result = status.resize.as_ref().and_then(|resize| resize.result);
        if result.is_some() {
            status.resize = None;
            self.state.changed.notify_all();
        }
        drop(status);
        match result {
            Some(true) => Ok(()),
            Some(false) => Err(unavailable()),
            None => {
                // A sent resize with no matching acknowledgement cannot be replayed.
                self.state.stop();
                Err(unavailable())
            }
        }
    }

    fn wait(&self) -> io::Result<i64> {
        let status = self
            .state
            .changed
            .wait_while(lock(&self.state.status), |status| status.exit.is_none())
            .unwrap_or_else(|error| error.into_inner());
        status
            .exit
            .expect("worker result available")
            .map(i64::from)
            .map_err(|_| unavailable())
    }

    fn close(&self) -> io::Result<()> {
        lock(&self.state.status).closed = true;
        self.state.stop();
        let status = self
            .state
            .await_until(Instant::now() + CLOSE_TIMEOUT, |status| {
                status.exit.is_none()
            });
        let exit = status.exit;
        drop(status);
        lock(&self.input).take();
        lock(&self.output).take();
        exit.ok_or_else(deadline_error)?
            .map(|_| ())
            .map_err(|_| unavailable())
    }
}

impl Drop for WorkerProcess {
    fn drop(&mut self) {
        self.state.stop();
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::PathBuf;

    fn worker(script: &str) -> WorkerProcess {
        let path = PathBuf::from(
            std::env::var_os("REASONIX_TERMINAL_TEST_RUST_WORKER_BIN")
                .expect("exact built worker binary"),
        );
        assert!(path.is_absolute());
        start_at(
            Spec {
                path: "/bin/sh".into(),
                args: vec!["-c".into(), script.into()],
                dir: "/tmp".into(),
                env: vec!["TERM=xterm-256color".into()],
                columns: 80,
                rows: 24,
            },
            &path,
        )
        .unwrap()
    }

    #[test]
    #[ignore = "requires REASONIX_TERMINAL_TEST_RUST_WORKER_BIN pointing to the exact worker"]
    fn wait_preserves_last_raw_bytes_and_exit_status() {
        let process = worker("stty -echo; IFS= read -r line; printf '\\033[31m%s\\377\\033[0m\\n' \"$line\"; stty size; exit 17");
        process.resize(102, 34).unwrap();
        assert_eq!(process.write(b"adapter-marker\n").unwrap(), 15);
        assert_eq!(process.wait().unwrap(), 17);
        assert_eq!(process.wait().unwrap(), 17);
        let mut bytes = [0; 4096];
        let mut output = Vec::new();
        loop {
            let count = process.read(&mut bytes).unwrap();
            if count == 0 {
                break;
            }
            output.extend_from_slice(&bytes[..count]);
            assert!(output.len() < 4096);
        }
        assert!(output
            .windows(b"\x1b[31madapter-marker\xff\x1b[0m".len())
            .any(|w| w == b"\x1b[31madapter-marker\xff\x1b[0m"));
        assert!(output.windows(b"34 102".len()).any(|w| w == b"34 102"));
        process.close().unwrap();
        process.close().unwrap();
    }

    #[test]
    #[ignore = "requires REASONIX_TERMINAL_TEST_RUST_WORKER_BIN pointing to the exact worker"]
    fn closing_releases_backpressured_output_and_input() {
        let process = worker("exec /usr/bin/yes");
        assert!(process.read(&mut [0; 32]).unwrap() > 0);
        thread::scope(|scope| {
            let writer = scope.spawn(|| {
                while let Ok(n) = process.write(&[b'x'; 16 << 10]) {
                    assert_ne!(n, 0);
                }
            });
            // Leave stdout open and unread so the worker reaches backpressure.
            thread::sleep(Duration::from_millis(80));
            process.close().unwrap();
            writer.join().unwrap();
        });
        assert_eq!(process.wait().unwrap(), -1);
        assert_eq!(process.read(&mut [0; 1]).unwrap(), 0);
    }
}
