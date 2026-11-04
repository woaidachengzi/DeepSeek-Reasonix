//! The Go bridge owns the controller lease. This pipe carries only its
//! already-admitted terminal operations, never renderer requests or auth.

use crate::manager::{Error, Event, Manager, Spec};
use crate::{manager_direct, manager_process, protocol, unix};
use base64::{engine::general_purpose::STANDARD, Engine};
use serde::{Deserialize, Serialize};
use std::io;
use std::path::Path;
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
            self.write_frame(&data)?;
        }
    }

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

#[derive(Default)]
struct Lines {
    data: Vec<u8>,
    scanned: usize,
}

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

pub fn run() -> io::Result<()> {
    run_manager(None)
}

pub fn run_direct(path: &Path) -> io::Result<()> {
    run_manager(Some(path))
}

fn run_manager(path: Option<&Path>) -> io::Result<()> {
    unix::nonblocking(libc::STDIN_FILENO)?;
    unix::nonblocking(libc::STDOUT_FILENO)?;
    let (writer, output) = Writer::start()?;
    let sink = Arc::clone(&writer);
    let hub = path.map(|_| Arc::new(manager_direct::Hub::default()));
    let event_hub = hub.clone();
    let manager = Arc::new(Manager::new(
        |spec| {
            manager_process::start(spec)
                .map(|process| Arc::new(process) as Arc<dyn crate::manager::Process>)
        },
        move |event| {
            if let Some(hub) = &event_hub {
                hub.publish(event);
            } else {
                sink.event(event);
            }
        },
    ));
    let direct = match (path, hub) {
        (Some(path), Some(hub)) => Some(manager_direct::Server::bind(
            path,
            Arc::clone(&manager),
            hub,
        )?),
        _ => None,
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

// True means an explicit shutdown command already attempted cleanup.
fn serve(
    manager: &Manager,
    writer: &Writer,
    direct: Option<&manager_direct::Server>,
) -> io::Result<bool> {
    let mut lines = Lines::default();
    let mut last_id = 0;
    let mut buffer = [0; 8192];
    loop {
        if writer.failed.load(Ordering::Acquire)
            || direct.is_some_and(manager_direct::Server::failed)
        {
            return Err(io::ErrorKind::BrokenPipe.into());
        }
        if let Some(request) = lines.request()? {
            if request.id <= last_id {
                return Err(protocol::invalid());
            }
            last_id = request.id;
            if !dispatch(manager, writer, direct, request)? {
                return Ok(true);
            }
            continue;
        }
        let mut fds = [unix::fd(libc::STDIN_FILENO, libc::POLLIN)];
        unix::poll(&mut fds, CONTROL_WAIT)?;
        if fds[0].revents == 0 {
            continue;
        }
        match unix::read(libc::STDIN_FILENO, &mut buffer) {
            Ok(0) if lines.data.is_empty() => return Ok(false),
            Ok(0) => return Err(protocol::invalid()),
            Ok(n) => lines.data.extend_from_slice(&buffer[..n]),
            Err(error)
                if matches!(
                    error.kind(),
                    io::ErrorKind::WouldBlock | io::ErrorKind::Interrupted
                ) => {}
            Err(error) => return Err(error),
        }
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
