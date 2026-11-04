mod manager;
mod manager_direct;
mod manager_process;
mod manager_wire;
mod protocol;
mod unix;

use protocol::{Command, Incoming, Reply};
use std::io;
use std::os::fd::{AsRawFd, RawFd};
use std::time::{Duration, Instant};

const CONTROL_IN: RawFd = 3;
const CONTROL_OUT: RawFd = 4;
const INPUT: RawFd = libc::STDIN_FILENO;
const OUTPUT: RawFd = libc::STDOUT_FILENO;
const LOST_PEER: i16 = libc::POLLHUP | libc::POLLERR | libc::POLLNVAL;
const POLL_INTERVAL_MS: i32 = 25;
const MAX_REPLY_BYTES: usize = 64 << 10;
const DRAIN_TIME: Duration = Duration::from_millis(500);

fn main() {
    let mut args = std::env::args_os().skip(1);
    let result = match (args.next(), args.next(), args.next()) {
        (None, None, None) => run(),
        (Some(mode), None, None) if mode == "--manager" => manager_wire::run(),
        (Some(mode), Some(path), None) if mode == "--manager-direct" => {
            manager_wire::run_direct(std::path::Path::new(&path))
        }
        _ => Err(protocol::invalid()),
    };
    if result.is_err() {
        // OS paths and control input can contain private data.
        eprintln!("terminal worker stopped before completing the session");
        std::process::exit(1);
    }
}

fn run() -> io::Result<()> {
    for fd in [CONTROL_IN, CONTROL_OUT] {
        unix::cloexec(fd)?;
    }
    for fd in [CONTROL_IN, CONTROL_OUT, INPUT, OUTPUT] {
        unix::nonblocking(fd)?;
    }
    // SAFETY: this worker owns its signal disposition and its single child.
    unsafe {
        libc::signal(libc::SIGCHLD, libc::SIG_DFL);
    }
    let mut incoming = Incoming::default();
    let started = match start_shell(&mut incoming) {
        Ok(Some(started)) => started,
        Ok(None) => return Ok(()),
        Err(error) => {
            let _ = send_initial(Reply::Ready {
                ok: false,
                pid: None,
            });
            return Err(error);
        }
    };
    send_initial(Reply::Ready {
        ok: true,
        pid: Some(started.child.pid()),
    })?;
    pump(started, incoming)
}

fn start_shell(incoming: &mut Incoming) -> io::Result<Option<unix::Started>> {
    let spec = loop {
        if let Some(command) = incoming.next()? {
            match command {
                Command::Start(spec) => break spec.prepare()?,
                Command::Resize { .. } => return Err(protocol::invalid()),
            }
        }
        let mut fds = [
            unix::fd(CONTROL_IN, libc::POLLIN),
            unix::fd(CONTROL_OUT, 0),
            unix::fd(OUTPUT, 0),
        ];
        unix::poll(&mut fds, -1)?;
        if fds.iter().any(peer_lost) || !read_controls(incoming)? {
            return Ok(None);
        }
    };
    let child = unix::start(&spec, CONTROL_IN, CONTROL_OUT)?;
    let mut fds = [
        unix::fd(CONTROL_IN, 0),
        unix::fd(CONTROL_OUT, 0),
        unix::fd(OUTPUT, 0),
        unix::fd(child.exec_status.as_raw_fd(), libc::POLLIN),
    ];
    loop {
        unix::poll(&mut fds, -1)?;
        if fds[..3].iter().any(peer_lost) {
            return Ok(None);
        }
        match unix::read(child.exec_status.as_raw_fd(), &mut [0u8; 1]) {
            Ok(0) => return Ok(Some(child)), // execve closed its CLOEXEC pipe.
            Ok(_) => return Err(io::Error::other("terminal shell could not execute")),
            Err(error) if retryable(&error) => continue,
            Err(error) => return Err(error),
        }
    }
}

fn send_initial(reply: Reply) -> io::Result<()> {
    // The first record is smaller than PIPE_BUF and the private pipe is empty.
    let bytes = protocol::encode(reply)?;
    if unix::write(CONTROL_OUT, &bytes)? != bytes.len() {
        return Err(io::Error::from(io::ErrorKind::WriteZero));
    }
    Ok(())
}

fn peer_lost(fd: &libc::pollfd) -> bool {
    fd.revents & LOST_PEER != 0
}

fn read_controls(incoming: &mut Incoming) -> io::Result<bool> {
    let mut bytes = [0; 8192];
    match unix::read(CONTROL_IN, &mut bytes) {
        Ok(0) => Ok(false),
        Ok(count) => {
            incoming.extend(&bytes[..count]);
            Ok(true)
        }
        Err(error) if retryable(&error) => Ok(true),
        Err(error) => Err(error),
    }
}

fn retryable(error: &io::Error) -> bool {
    matches!(
        error.kind(),
        io::ErrorKind::WouldBlock | io::ErrorKind::Interrupted
    )
}

struct Chunk {
    data: Box<[u8; 16 << 10]>,
    start: usize,
    end: usize,
}

impl Default for Chunk {
    fn default() -> Self {
        Self {
            data: Box::new([0; 16 << 10]),
            start: 0,
            end: 0,
        }
    }
}

impl Chunk {
    fn empty(&self) -> bool {
        self.start == self.end
    }

    // Called only when the chunk has been fully forwarded.
    fn read_from(&mut self, fd: RawFd) -> io::Result<bool> {
        debug_assert!(self.empty());
        match unix::read(fd, self.data.as_mut_slice()) {
            Ok(0) => Ok(false),
            Ok(count) => {
                self.start = 0;
                self.end = count;
                Ok(true)
            }
            Err(error) if retryable(&error) => Ok(true),
            Err(error) => Err(error),
        }
    }

    fn forward_to(&mut self, fd: RawFd) -> io::Result<()> {
        self.start += forward(fd, &self.data[self.start..self.end])?;
        Ok(())
    }
}

fn forward(fd: RawFd, bytes: &[u8]) -> io::Result<usize> {
    match unix::write(fd, bytes) {
        Ok(0) => Err(io::Error::from(io::ErrorKind::WriteZero)),
        Err(error) if retryable(&error) => Ok(0),
        other => other,
    }
}

fn queue_reply(replies: &mut Vec<u8>, reply: Reply) -> io::Result<()> {
    let bytes = protocol::encode(reply)?;
    if replies.len() + bytes.len() > MAX_REPLY_BYTES {
        return Err(io::Error::other("terminal control consumer stalled"));
    }
    replies.extend_from_slice(&bytes);
    Ok(())
}

fn handle_resizes(
    incoming: &mut Incoming,
    replies: &mut Vec<u8>,
    master: RawFd,
    live: bool,
) -> io::Result<()> {
    while let Some(command) = incoming.next()? {
        let Command::Resize { id, columns, rows } = command else {
            return Err(protocol::invalid());
        };
        let ok =
            live && protocol::size(columns, rows).is_some_and(|size| unix::resize(master, &size));
        queue_reply(replies, Reply::Resize { id, ok })?;
    }
    Ok(())
}

fn pump(started: unix::Started, mut incoming: Incoming) -> io::Result<()> {
    let unix::Started {
        exec_status,
        mut child,
    } = started;
    drop(exec_status);
    let master_fd = child.master_fd();
    let (mut input, mut output) = (Chunk::default(), Chunk::default());
    let (mut stdin_open, mut master_open) = (true, true);
    let mut replies = Vec::new();
    let mut exit = None;
    loop {
        if exit.is_none() {
            exit = child
                .try_reap()?
                .map(|code| (code, Instant::now() + DRAIN_TIME));
        }
        if let Some((code, deadline)) = exit {
            if !master_open && output.empty() {
                // The parent may consume the final raw bytes before reading exit.
                unsafe {
                    libc::close(OUTPUT);
                }
                return finish(replies, code, deadline);
            }
            if Instant::now() >= deadline {
                return Err(io::Error::other("terminal output did not drain"));
            }
        }
        let live = exit.is_none() && master_open;
        let master_events = (if output.empty() { libc::POLLIN } else { 0 })
            | (if live && !input.empty() {
                libc::POLLOUT
            } else {
                0
            });
        let mut fds = [
            unix::fd(CONTROL_IN, libc::POLLIN),
            unix::fd(
                CONTROL_OUT,
                if replies.is_empty() { 0 } else { libc::POLLOUT },
            ),
            unix::fd(
                if stdin_open && live && input.empty() {
                    INPUT
                } else {
                    -1
                },
                libc::POLLIN,
            ),
            unix::fd(OUTPUT, if output.empty() { 0 } else { libc::POLLOUT }),
            unix::fd(
                if master_open && master_events != 0 {
                    master_fd
                } else {
                    -1
                },
                master_events,
            ),
        ];
        unix::poll(&mut fds, POLL_INTERVAL_MS)?;
        let [control, reply, stdin, stdout, pty] = fds;
        // A close always takes priority over queued input or output.
        if peer_lost(&control)
            || (control.revents & libc::POLLIN != 0 && !read_controls(&mut incoming)?)
        {
            let code = match exit {
                Some((code, _)) => code,
                None => child.stop_and_reap()?,
            };
            // The caller closed its input, so no further shell output is due.
            unsafe {
                libc::close(OUTPUT);
            }
            return finish(replies, code, Instant::now() + DRAIN_TIME);
        }
        if peer_lost(&reply) || peer_lost(&stdout) {
            return Err(io::Error::from(io::ErrorKind::BrokenPipe));
        }
        handle_resizes(&mut incoming, &mut replies, master_fd, live)?;
        if reply.revents & libc::POLLOUT != 0 {
            let count = forward(CONTROL_OUT, &replies)?;
            replies.drain(..count);
        }
        if stdout.revents & libc::POLLOUT != 0 {
            output.forward_to(OUTPUT)?;
        }
        if pty.revents & (libc::POLLIN | LOST_PEER) != 0 && output.empty() {
            master_open = match output.read_from(master_fd) {
                // Linux PTY masters commonly report EIO when the slave closes.
                Err(error) if error.raw_os_error() == Some(libc::EIO) => false,
                other => other?,
            };
        }
        if stdin.revents & (libc::POLLIN | LOST_PEER) != 0 {
            stdin_open = input.read_from(INPUT)?;
        }
        if live && master_open && pty.revents & libc::POLLOUT != 0 {
            if let Err(error) = input.forward_to(master_fd) {
                if error.raw_os_error() != Some(libc::EIO) {
                    return Err(error);
                }
                stdin_open = false;
                input.start = input.end;
            }
        }
    }
}

fn finish(mut replies: Vec<u8>, code: i32, deadline: Instant) -> io::Result<()> {
    queue_reply(&mut replies, Reply::Exit { code })?;
    let mut fds = [unix::fd(CONTROL_OUT, libc::POLLOUT)];
    while !replies.is_empty() && Instant::now() < deadline {
        unix::poll(&mut fds, POLL_INTERVAL_MS)?;
        if peer_lost(&fds[0]) {
            return Err(io::Error::from(io::ErrorKind::BrokenPipe));
        }
        if fds[0].revents & libc::POLLOUT != 0 {
            let count = forward(CONTROL_OUT, &replies)?;
            replies.drain(..count);
        }
    }
    if replies.is_empty() {
        Ok(())
    } else {
        Err(io::Error::other("terminal exit report did not drain"))
    }
}
