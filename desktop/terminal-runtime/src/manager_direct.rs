//! Private terminal data socket. Go alone admits creation and owns lease
//! grants. The host can only act on an already-admitted terminal.
use crate::manager::{Error, Event, Manager};
use crate::manager_wire::{control_lost, event_line, response_line};
use crate::protocol;
#[cfg(unix)]
use crate::unix;
use base64::{engine::general_purpose::STANDARD, Engine};
#[cfg(windows)]
use hmac::{Hmac, Mac};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::{
    collections::VecDeque,
    io,
    io::{Read, Write},
    net::Shutdown,
    sync::{
        atomic::{AtomicBool, AtomicUsize, Ordering},
        mpsc::{self, Receiver, RecvTimeoutError, SyncSender},
        Arc, Condvar, Mutex, MutexGuard, OnceLock, PoisonError,
    },
    thread,
    time::{Duration, Instant},
};
#[cfg(unix)]
use std::{
    fs,
    os::{
        fd::AsRawFd,
        unix::{
            ffi::OsStrExt,
            fs::{FileTypeExt, MetadataExt},
            net::{UnixListener as Listener, UnixStream as Socket},
        },
    },
    path::{Path, PathBuf},
};
#[cfg(windows)]
use std::{
    net::{Ipv4Addr, SocketAddr, TcpListener as Listener, TcpStream as Socket},
    os::windows::io::{AsRawSocket, FromRawSocket},
    ptr,
};
use subtle::ConstantTimeEq;
#[cfg(windows)]
use windows_sys::Win32::Networking::WinSock::{
    bind, listen, setsockopt, WSAGetLastError, WSAPoll, WSASocketW, WSAStartup, AF_INET,
    INVALID_SOCKET, IN_ADDR, IN_ADDR_0, IPPROTO_TCP, POLLRDNORM, POLLWRNORM, SOCKADDR_IN,
    SOCKET_ERROR, SOCK_STREAM, SOL_SOCKET, SOMAXCONN, SO_EXCLUSIVEADDRUSE, WSADATA, WSAPOLLFD,
    WSA_FLAG_NO_HANDLE_INHERIT,
};

#[cfg(unix)]
const MAX_SOCKET_PATH: usize = 100;
const MAX_CONNECTIONS: usize = 12;
const MAX_REQUEST: usize = 96 << 10;
const MAX_INPUT: usize = 64 << 10;
const EVENT_QUEUE: usize = 64;
const RECEIPT_LIMIT: usize = 256;
const POLL_MS: i32 = 25;
const READ_TIMEOUT: Duration = Duration::from_secs(1);
const WRITE_TIMEOUT: Duration = Duration::from_secs(1);
const FENCE_TIMEOUT: Duration = Duration::from_secs(4);
#[cfg(unix)]
const LOST_PEER: i16 = libc::POLLHUP | libc::POLLERR | libc::POLLNVAL;
#[cfg(unix)]
const READABLE: i16 = libc::POLLIN;
#[cfg(unix)]
const WRITABLE: i16 = libc::POLLOUT;
#[cfg(windows)]
const READABLE: i16 = POLLRDNORM;
#[cfg(windows)]
const WRITABLE: i16 = POLLWRNORM;

#[derive(Deserialize)]
struct Request {
    id: u64,
    epoch: u64,
    token: String,
    #[serde(flatten)]
    operation: Operation,
}

#[cfg(windows)]
#[derive(Deserialize)]
#[serde(tag = "type", rename_all = "snake_case", deny_unknown_fields)]
enum Handshake {
    Hello { epoch: u64, nonce: String },
}

#[cfg(windows)]
#[derive(Serialize)]
struct Proof<'a> {
    #[serde(rename = "type")]
    kind: &'static str,
    nonce: &'a str,
    mac: String,
}

#[derive(Deserialize, Serialize)]
#[serde(
    tag = "op",
    rename_all = "snake_case",
    rename_all_fields = "camelCase",
    deny_unknown_fields
)]
enum Operation {
    List {},
    Output {
        terminal_id: String,
    },
    Input {
        terminal_id: String,
        request_id: String,
        data: String,
    },
    Resize {
        terminal_id: String,
        request_id: String,
        columns: i64,
        rows: i64,
    },
    Rename {
        terminal_id: String,
        request_id: String,
        title: String,
    },
    Close {
        terminal_id: String,
        request_id: String,
    },
    Subscribe {},
}

impl Operation {
    fn fingerprint(&self) -> io::Result<[u8; 32]> {
        struct HashWriter(Sha256);

        impl Write for HashWriter {
            fn write(&mut self, bytes: &[u8]) -> io::Result<usize> {
                self.0.update(bytes);
                Ok(bytes.len())
            }

            fn flush(&mut self) -> io::Result<()> {
                Ok(())
            }
        }

        let mut writer = HashWriter(Sha256::new());
        serde_json::to_writer(&mut writer, self).map_err(|_| protocol::invalid())?;
        Ok(writer.0.finalize().into())
    }

    fn request_id(&self) -> Option<&str> {
        match self {
            Self::Input { request_id, .. }
            | Self::Resize { request_id, .. }
            | Self::Rename { request_id, .. }
            | Self::Close { request_id, .. } => Some(request_id),
            _ => None,
        }
    }

    fn terminal_id(&self) -> Option<&str> {
        match self {
            Self::Output { terminal_id }
            | Self::Input { terminal_id, .. }
            | Self::Resize { terminal_id, .. }
            | Self::Rename { terminal_id, .. }
            | Self::Close { terminal_id, .. } => Some(terminal_id),
            _ => None,
        }
    }

    fn mutate(&self, manager: &Manager) -> Result<(), Error> {
        match self {
            Self::Input {
                terminal_id, data, ..
            } => {
                if data.len() > MAX_INPUT.div_ceil(3) * 4 {
                    return Err(Error::Invalid);
                }
                let bytes = STANDARD.decode(data).map_err(|_| Error::Invalid)?;
                manager.write(terminal_id, &bytes)
            }
            Self::Resize {
                terminal_id,
                columns,
                rows,
                ..
            } => manager.resize(terminal_id, *columns, *rows),
            Self::Rename {
                terminal_id, title, ..
            } => manager.rename(terminal_id, title),
            Self::Close { terminal_id, .. } => manager.close_terminal(terminal_id),
            _ => Err(Error::Invalid),
        }
    }
}

fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(PoisonError::into_inner)
}

#[derive(Default)]
pub(super) struct Hub {
    subscriber: Mutex<Option<Subscriber>>,
}

struct Subscriber {
    socket: Socket,
    queue: SyncSender<Vec<u8>>,
    identity: Arc<()>,
}

impl Drop for Subscriber {
    fn drop(&mut self) {
        let _ = self.socket.shutdown(Shutdown::Both);
    }
}

impl Hub {
    pub(super) fn publish(&self, event: Event) {
        let mut slot = lock(&self.subscriber);
        if let Some(subscriber) = slot.as_ref() {
            if !event_line(event).is_ok_and(|line| subscriber.queue.try_send(line).is_ok()) {
                // A gap requires a new subscription and byte-offset snapshot.
                // Closing only this socket keeps the PTYs and Go control live.
                slot.take();
            }
        }
    }

    fn replace(&self, socket: &Socket) -> io::Result<(Arc<()>, Receiver<Vec<u8>>)> {
        let (queue, receiver) = mpsc::sync_channel(EVENT_QUEUE);
        let identity = Arc::new(());
        *lock(&self.subscriber) = Some(Subscriber {
            socket: socket.try_clone()?,
            queue,
            identity: Arc::clone(&identity),
        });
        Ok((identity, receiver))
    }

    fn disconnect(&self) {
        lock(&self.subscriber).take();
    }

    fn disconnect_if_current(&self, identity: &Arc<()>) {
        let mut slot = lock(&self.subscriber);
        if slot
            .as_ref()
            .is_some_and(|current| Arc::ptr_eq(identity, &current.identity))
        {
            slot.take();
        }
    }
}

#[derive(Default)]
struct Lease {
    last_epoch: u64,
    active: Option<Grant>,
    in_flight: usize,
    closed: bool,
    // The bounded retry window belongs to the retained manager and survives
    // handoff. Capabilities are checked before looking up any receipt.
    receipts: VecDeque<Receipt>,
    completed_receipts: usize,
}

struct Grant {
    epoch: u64,
    token: [u8; 64],
}

struct Receipt {
    id: String,
    request: [u8; 32],
    result: Arc<OnceLock<Result<(), Error>>>,
}

enum ReceiptAction {
    Run(Arc<OnceLock<Result<(), Error>>>),
    Replay(Result<(), Error>),
}

impl Lease {
    fn permits(&self, epoch: u64, token: &str) -> bool {
        let Ok(token) = <&[u8; 64]>::try_from(token.as_bytes()) else {
            return false;
        };
        !self.closed
            && self
                .active
                .as_ref()
                .is_some_and(|grant| grant.epoch == epoch && bool::from(grant.token.ct_eq(token)))
    }
}

struct Shared {
    manager: Arc<Manager>,
    hub: Arc<Hub>,
    lease: Mutex<Lease>,
    changed: Condvar,
    connections: AtomicUsize,
    failed: AtomicBool,
}

struct Admission<'a>(&'a Shared);

impl Drop for Admission<'_> {
    fn drop(&mut self) {
        lock(&self.0.lease).in_flight -= 1;
        self.0.changed.notify_all();
    }
}

struct Connection(Arc<Shared>);

impl Drop for Connection {
    fn drop(&mut self) {
        self.0.connections.fetch_sub(1, Ordering::AcqRel);
    }
}

impl Shared {
    fn fence_now(&self) {
        let mut lease = lock(&self.lease);
        lease.closed = true;
        self.revoke_active(&mut lease);
    }

    fn revoke_active(&self, lease: &mut Lease) {
        lease.active = None;
        self.hub.disconnect();
        self.changed.notify_all();
    }

    fn wait_quiescent<'a>(
        &self,
        lease: MutexGuard<'a, Lease>,
    ) -> io::Result<MutexGuard<'a, Lease>> {
        let (lease, _) = self
            .changed
            .wait_timeout_while(lease, FENCE_TIMEOUT, |lease| lease.in_flight != 0)
            .unwrap_or_else(PoisonError::into_inner);
        if lease.in_flight != 0 {
            // An uncertain data operation cannot share a new lease.
            self.failed.store(true, Ordering::Release);
            return Err(io::ErrorKind::TimedOut.into());
        }
        Ok(lease)
    }

    fn admit(&self, request: &Request) -> Result<Admission<'_>, Error> {
        if control_lost() {
            self.fence_now();
            return Err(Error::Unavailable);
        }
        let mut lease = lock(&self.lease);
        if !lease.permits(request.epoch, &request.token) {
            return Err(Error::Unavailable);
        }
        lease.in_flight += 1;
        Ok(Admission(self))
    }

    fn reserve(&self, request: &Request, id: &str, body: [u8; 32]) -> Result<ReceiptAction, Error> {
        let mut lease = lock(&self.lease);
        if !lease.permits(request.epoch, &request.token) {
            return Err(Error::Unavailable);
        }
        if let Some(receipt) = lease.receipts.iter().find(|item| item.id == id) {
            if receipt.request != body {
                return Err(Error::Invalid);
            }
            // Keep a pending receipt alive for this waiter even if the retry
            // window advances between completion and wakeup.
            let result = Arc::clone(&receipt.result);
            let (lease, _) = self
                .changed
                .wait_timeout_while(lease, FENCE_TIMEOUT, |lease| {
                    result.get().is_none() && lease.permits(request.epoch, &request.token)
                })
                .unwrap_or_else(PoisonError::into_inner);
            if !lease.permits(request.epoch, &request.token) {
                return Err(Error::Unavailable);
            }
            return result
                .get()
                .copied()
                .map(ReceiptAction::Replay)
                .ok_or(Error::Busy);
        }
        let result = Arc::new(OnceLock::new());
        lease.receipts.push_back(Receipt {
            id: id.into(),
            request: body,
            result: Arc::clone(&result),
        });
        Ok(ReceiptAction::Run(result))
    }

    fn finish(&self, receipt: &OnceLock<Result<(), Error>>, result: Result<(), Error>) {
        let mut lease = lock(&self.lease);
        let _ = receipt.set(result);
        // Allow pending receipts in addition to the 256 completed receipts.
        // The connection limit bounds the number of pending entries.
        if lease.completed_receipts == RECEIPT_LIMIT {
            if let Some(index) = lease
                .receipts
                .iter()
                .position(|item| item.result.get().is_some())
            {
                lease.receipts.remove(index);
            }
        } else {
            lease.completed_receipts += 1;
        }
        self.changed.notify_all();
    }

    fn handle(&self, socket: &Socket) -> io::Result<()> {
        socket.set_nonblocking(true)?;
        #[cfg(windows)]
        socket.set_nodelay(true)?;
        #[cfg(unix)]
        let request = decode_request(socket)?;
        #[cfg(windows)]
        let request = self.authenticate(socket)?;
        if request.id != 1 {
            return Err(protocol::invalid());
        }
        if matches!(request.operation, Operation::Subscribe {}) {
            return self.subscribe(socket, &request);
        }
        let _admission = match self.admit(&request) {
            Ok(admission) => admission,
            Err(error) => return reply(socket, Err::<(), _>(error)),
        };
        if request
            .operation
            .terminal_id()
            .is_some_and(|id| !valid_terminal_id(id))
        {
            return reply(socket, Err::<(), _>(Error::Invalid));
        }
        match &request.operation {
            Operation::List {} => reply(socket, self.manager.list()),
            Operation::Output { terminal_id } => reply(socket, self.manager.output(terminal_id)),
            operation => {
                let Some(id) = operation.request_id().filter(|id| valid_request_id(id)) else {
                    return reply(socket, Err::<(), _>(Error::Invalid));
                };
                let digest = operation.fingerprint()?;
                let result = match self.reserve(&request, id, digest) {
                    Ok(ReceiptAction::Run(receipt)) => {
                        let result = operation.mutate(&self.manager);
                        self.finish(&receipt, result);
                        result
                    }
                    Ok(ReceiptAction::Replay(result)) => result,
                    Err(error) => Err(error),
                };
                reply(socket, result)
            }
        }
    }

    #[cfg(windows)]
    fn authenticate(&self, socket: &Socket) -> io::Result<Request> {
        let greeting = read_line(socket, 256)?;
        let Handshake::Hello { epoch, nonce } =
            serde_json::from_slice(&greeting).map_err(|_| protocol::invalid())?;
        if !is_hex(&nonce) || control_lost() {
            return Err(protocol::invalid());
        }
        let token = {
            let lease = lock(&self.lease);
            lease
                .active
                .as_ref()
                .filter(|grant| grant.epoch == epoch)
                .map(|grant| grant.token)
                .ok_or_else(protocol::invalid)?
        };
        let server_nonce = random_nonce()?;
        let mut proof = serde_json::to_vec(&Proof {
            kind: "proof",
            nonce: &server_nonce,
            mac: proof_mac(&token, "server", epoch, &nonce, &server_nonce)?,
        })
        .map_err(|_| protocol::invalid())?;
        proof.push(b'\n');
        write_line(socket, &proof)?;
        let mut request = decode_request(socket)?;
        let client_mac = proof_mac(&token, "client", epoch, &nonce, &server_nonce)?;
        if request.epoch != epoch
            || !bool::from(client_mac.as_bytes().ct_eq(request.token.as_bytes()))
        {
            return Err(protocol::invalid());
        }
        // The capability never crosses the socket. Admit/subscribe recheck
        // the real capability and epoch under the live lease after proof.
        request.token = String::from_utf8(token.to_vec()).map_err(|_| protocol::invalid())?;
        Ok(request)
    }

    fn subscribe(&self, socket: &Socket, request: &Request) -> io::Result<()> {
        if control_lost() {
            self.fence_now();
        }
        let (identity, queue) = {
            let lease = lock(&self.lease);
            if !lease.permits(request.epoch, &request.token) {
                drop(lease);
                return reply(socket, Err::<(), _>(Error::Unavailable));
            }
            self.hub.replace(socket)?
        };
        // Register before acknowledging so an event concurrent with the
        // response is buffered behind it, with no output gap at this edge.
        let result = (|| {
            reply(socket, Ok(()))?;
            loop {
                match queue.recv_timeout(Duration::from_millis(POLL_MS as u64)) {
                    Ok(line) => write_line(socket, &line)?,
                    Err(RecvTimeoutError::Timeout) if !peer_lost(socket) => {}
                    Err(_) => return Ok(()),
                }
            }
        })();
        self.hub.disconnect_if_current(&identity);
        result
    }
}

fn valid_terminal_id(id: &str) -> bool {
    id.len() == 32
        && id
            .bytes()
            .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
}

fn valid_request_id(id: &str) -> bool {
    !id.is_empty()
        && id.len() <= 128
        && id
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || byte == b'_' || byte == b'-')
}

fn retryable(error: &io::Error) -> bool {
    matches!(
        error.kind(),
        io::ErrorKind::WouldBlock | io::ErrorKind::Interrupted
    )
}

#[cfg(unix)]
fn peer_lost(socket: &Socket) -> bool {
    let mut fds = [unix::fd(socket.as_raw_fd(), 0)];
    unix::poll(&mut fds, 0).is_err() || fds[0].revents & LOST_PEER != 0
}

#[cfg(windows)]
fn peer_lost(socket: &Socket) -> bool {
    // The client cannot send another frame after subscription. EOF, errors
    // or unexpected input all disconnect this subscriber.
    !matches!(socket.peek(&mut [0]), Err(error) if retryable(&error))
}

fn wait_socket(socket: &Socket, event: i16, deadline: Instant) -> io::Result<()> {
    let remaining = deadline.saturating_duration_since(Instant::now());
    if remaining.is_zero() {
        return Err(io::ErrorKind::TimedOut.into());
    }
    let millis = remaining.as_millis().max(1) as i32;
    #[cfg(unix)]
    return unix::poll(&mut [unix::fd(socket.as_raw_fd(), event)], millis);
    #[cfg(windows)]
    poll_socket(socket.as_raw_socket(), event, millis)
}

#[cfg(windows)]
fn poll_socket(
    socket: std::os::windows::io::RawSocket,
    events: i16,
    millis: i32,
) -> io::Result<()> {
    let mut entry = WSAPOLLFD {
        fd: socket as usize,
        events,
        revents: 0,
    };
    // SAFETY: the caller owns a live socket for this poll, and `entry` is
    // writable for one WSAPOLLFD through the call.
    if unsafe { WSAPoll(&mut entry, 1, millis) } == SOCKET_ERROR {
        return Err(socket_error());
    }
    Ok(())
}

fn decode_request(socket: &Socket) -> io::Result<Request> {
    serde_json::from_slice(&read_line(socket, MAX_REQUEST)?).map_err(|_| protocol::invalid())
}

fn read_line(mut socket: &Socket, limit: usize) -> io::Result<Vec<u8>> {
    let deadline = Instant::now() + READ_TIMEOUT;
    let mut data = Vec::new();
    let mut buffer = [0; 8192];
    loop {
        if Instant::now() >= deadline {
            return Err(io::ErrorKind::TimedOut.into());
        }
        match socket.read(&mut buffer) {
            Ok(0) => return Err(io::ErrorKind::UnexpectedEof.into()),
            Ok(n) => {
                let end = buffer[..n].iter().position(|byte| *byte == b'\n');
                let take = end.unwrap_or(n);
                if data.len() + take > limit {
                    return Err(protocol::invalid());
                }
                data.extend_from_slice(&buffer[..take]);
                if end.is_some() {
                    return Ok(data);
                }
            }
            Err(error) if retryable(&error) => wait_socket(socket, READABLE, deadline)?,
            Err(error) => return Err(error),
        }
    }
}

fn write_line(mut socket: &Socket, mut line: &[u8]) -> io::Result<()> {
    let deadline = Instant::now() + WRITE_TIMEOUT;
    while !line.is_empty() {
        if Instant::now() >= deadline {
            return Err(io::ErrorKind::TimedOut.into());
        }
        match socket.write(line) {
            Ok(0) => return Err(io::ErrorKind::WriteZero.into()),
            Ok(n) => line = &line[n..],
            Err(error) if retryable(&error) => wait_socket(socket, WRITABLE, deadline)?,
            Err(error) => return Err(error),
        }
    }
    Ok(())
}

fn reply<T: Serialize>(socket: &Socket, result: Result<T, Error>) -> io::Result<()> {
    write_line(socket, &response_line(1, result)?)
}

#[cfg(unix)]
struct SocketPath {
    path: PathBuf,
    identity: (u64, u64),
}

#[cfg(unix)]
impl SocketPath {
    fn bind(path: &Path) -> io::Result<(Self, Listener)> {
        if !path.is_absolute() || path.as_os_str().as_bytes().len() > MAX_SOCKET_PATH {
            return Err(protocol::invalid());
        }
        let directory = fs::symlink_metadata(path.parent().ok_or_else(protocol::invalid)?)?;
        // SAFETY: geteuid has no pointer arguments or process side effects.
        let uid = unsafe { libc::geteuid() };
        if !directory.is_dir() || directory.uid() != uid || directory.mode() & 0o777 != 0o700 {
            return Err(protocol::invalid());
        }
        // Bind before processing any commands or launching terminal children.
        // Set the permissions at creation so no path-based chmod can follow
        // a substituted symlink.
        // SAFETY: umask changes only this worker's process mask. At startup
        // the response writer cannot create files and no child is running.
        let listener = unsafe {
            let previous_mask = libc::umask(0o177);
            let listener = Listener::bind(path);
            libc::umask(previous_mask);
            listener
        }?;
        let info = fs::symlink_metadata(path)?;
        if !info.file_type().is_socket() || info.uid() != uid {
            return Err(protocol::invalid());
        }
        let owned = Self {
            path: path.into(),
            identity: (info.dev(), info.ino()),
        };
        if info.mode() & 0o777 != 0o600 {
            return Err(protocol::invalid());
        }
        listener.set_nonblocking(true)?;
        Ok((owned, listener))
    }
}

#[cfg(unix)]
impl Drop for SocketPath {
    fn drop(&mut self) {
        if fs::symlink_metadata(&self.path).is_ok_and(|info| {
            info.file_type().is_socket() && (info.dev(), info.ino()) == self.identity
        }) {
            let _ = fs::remove_file(&self.path);
        }
    }
}

pub(super) struct Server {
    shared: Arc<Shared>,
    accept: thread::JoinHandle<()>,
    #[cfg(unix)]
    _socket: SocketPath,
    #[cfg(windows)]
    address: SocketAddr,
}

impl Server {
    #[cfg(unix)]
    pub(super) fn bind(path: &Path, manager: Arc<Manager>, hub: Arc<Hub>) -> io::Result<Self> {
        let (socket, listener) = SocketPath::bind(path)?;
        let (shared, accept) = Self::start(listener, manager, hub)?;
        Ok(Self {
            shared,
            accept,
            _socket: socket,
        })
    }

    #[cfg(windows)]
    pub(super) fn bind_tcp(manager: Arc<Manager>, hub: Arc<Hub>) -> io::Result<Self> {
        let listener = bind_loopback()?;
        let address = listener.local_addr()?;
        listener.set_nonblocking(true)?;
        let (shared, accept) = Self::start(listener, manager, hub)?;
        Ok(Self {
            shared,
            accept,
            address,
        })
    }

    #[cfg(windows)]
    pub(super) fn address(&self) -> SocketAddr {
        self.address
    }

    fn start(
        listener: Listener,
        manager: Arc<Manager>,
        hub: Arc<Hub>,
    ) -> io::Result<(Arc<Shared>, thread::JoinHandle<()>)> {
        let shared = Arc::new(Shared {
            manager,
            hub,
            lease: Mutex::new(Lease::default()),
            changed: Condvar::new(),
            connections: AtomicUsize::new(0),
            failed: AtomicBool::new(false),
        });
        let worker = Arc::clone(&shared);
        let accept = thread::Builder::new()
            .name("terminal-direct-accept".into())
            .spawn(move || accept_connections(listener, worker))?;
        Ok((shared, accept))
    }

    pub(super) fn grant(&self, epoch: u64, token: &str) -> Result<(), Error> {
        let token: [u8; 64] = token.as_bytes().try_into().map_err(|_| Error::Invalid)?;
        if epoch == 0
            || !token
                .iter()
                .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(byte))
        {
            return Err(Error::Invalid);
        }
        let mut lease = lock(&self.shared.lease);
        if lease.closed || epoch <= lease.last_epoch || control_lost() {
            return Err(Error::Unavailable);
        }
        self.shared.revoke_active(&mut lease);
        let mut lease = self
            .shared
            .wait_quiescent(lease)
            .map_err(|_| Error::Unavailable)?;
        if lease.closed || control_lost() {
            return Err(Error::Unavailable);
        }
        lease.last_epoch = epoch;
        lease.active = Some(Grant { epoch, token });
        Ok(())
    }

    pub(super) fn revoke(&self, epoch: u64) -> Result<(), Error> {
        let mut lease = lock(&self.shared.lease);
        if lease
            .active
            .as_ref()
            .is_none_or(|active| active.epoch != epoch)
        {
            return Err(Error::Unavailable);
        }
        self.shared.revoke_active(&mut lease);
        drop(
            self.shared
                .wait_quiescent(lease)
                .map_err(|_| Error::Unavailable)?,
        );
        Ok(())
    }

    pub(super) fn failed(&self) -> bool {
        self.shared.failed.load(Ordering::Acquire)
    }

    pub(super) fn fence(&self) -> io::Result<()> {
        self.shared.fence_now();
        drop(self.shared.wait_quiescent(lock(&self.shared.lease))?);
        Ok(())
    }

    pub(super) fn stop(self) -> io::Result<()> {
        let fenced = self.fence();
        let joined = self
            .accept
            .join()
            .map_err(|_| io::Error::other("terminal socket stopped"));
        fenced.and(joined)
    }
}

fn accept_connections(listener: Listener, shared: Arc<Shared>) {
    loop {
        if control_lost() {
            shared.fence_now();
            return;
        }
        if lock(&shared.lease).closed {
            return;
        }
        match listener.accept() {
            Ok((socket, _)) => {
                if shared.connections.load(Ordering::Acquire) >= MAX_CONNECTIONS {
                    continue;
                }
                shared.connections.fetch_add(1, Ordering::AcqRel);
                let connection = Connection(Arc::clone(&shared));
                // The guard is dropped on completion and when spawn fails.
                let _ = thread::Builder::new()
                    .name("terminal-direct-peer".into())
                    .spawn(move || {
                        let _ = connection.0.handle(&socket);
                    });
            }
            Err(error) if retryable(&error) && wait_listener(&listener).is_ok() => {}
            Err(_) => break,
        }
    }
    shared.failed.store(true, Ordering::Release);
    shared.fence_now();
}

fn wait_listener(listener: &Listener) -> io::Result<()> {
    #[cfg(unix)]
    return unix::poll(&mut [unix::fd(listener.as_raw_fd(), READABLE)], POLL_MS);
    #[cfg(windows)]
    poll_socket(listener.as_raw_socket(), READABLE, POLL_MS)
}

#[cfg(windows)]
fn bind_loopback() -> io::Result<Listener> {
    static WINSOCK: OnceLock<Result<(), i32>> = OnceLock::new();
    // SAFETY: WSAStartup writes one WSADATA. The worker owns this Winsock
    // reference for its process lifetime, including accepted sockets.
    WINSOCK
        .get_or_init(|| {
            let mut data = WSADATA::default();
            match unsafe { WSAStartup(0x0202, &mut data) } {
                0 => Ok(()),
                error => Err(error),
            }
        })
        .map_err(io::Error::from_raw_os_error)?;
    // SAFETY: creates a fresh, unbound, noninheritable IPv4 TCP socket.
    let socket = unsafe {
        WSASocketW(
            AF_INET.into(),
            SOCK_STREAM,
            IPPROTO_TCP,
            ptr::null(),
            0,
            WSA_FLAG_NO_HANDLE_INHERIT,
        )
    };
    if socket == INVALID_SOCKET {
        return Err(socket_error());
    }
    // SAFETY: take unique ownership immediately so all error paths close it.
    let listener = unsafe { Listener::from_raw_socket(socket as _) };
    let enable = 1i32;
    let address = SOCKADDR_IN {
        sin_family: AF_INET,
        sin_port: 0,
        sin_addr: IN_ADDR {
            S_un: IN_ADDR_0 {
                S_addr: u32::from_ne_bytes(Ipv4Addr::LOCALHOST.octets()),
            },
        },
        sin_zero: [0; 8],
    };
    // SAFETY: option and address buffers are readable and precisely sized.
    // Exclusive use must be set before binding, so another local process
    // cannot take over this live endpoint using SO_REUSEADDR.
    unsafe {
        if setsockopt(
            socket,
            SOL_SOCKET,
            SO_EXCLUSIVEADDRUSE,
            ptr::from_ref(&enable).cast(),
            size_of::<i32>() as i32,
        ) == SOCKET_ERROR
            || bind(
                socket,
                ptr::from_ref(&address).cast(),
                size_of::<SOCKADDR_IN>() as i32,
            ) == SOCKET_ERROR
            || listen(socket, SOMAXCONN as i32) == SOCKET_ERROR
        {
            return Err(socket_error());
        }
    }
    Ok(listener)
}

#[cfg(windows)]
fn socket_error() -> io::Error {
    // SAFETY: reads the calling thread's Winsock error state.
    io::Error::from_raw_os_error(unsafe { WSAGetLastError() })
}

#[cfg(windows)]
fn is_hex(value: &str) -> bool {
    value.len() == 64
        && value
            .bytes()
            .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
}

#[cfg(windows)]
fn random_nonce() -> io::Result<String> {
    let mut bytes = [0u8; 32];
    crate::windows_process::random_bytes(&mut bytes)?;
    Ok(hex(&bytes))
}

#[cfg(windows)]
fn proof_mac(
    token: &[u8; 64],
    label: &str,
    epoch: u64,
    client: &str,
    server: &str,
) -> io::Result<String> {
    let mut mac = Hmac::<Sha256>::new_from_slice(token).map_err(|_| protocol::invalid())?;
    mac.update(format!("reasonix-terminal-v1|{label}|{epoch}|{client}|{server}").as_bytes());
    Ok(hex(&mac.finalize().into_bytes()))
}

#[cfg(windows)]
fn hex(bytes: &[u8]) -> String {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut encoded = String::with_capacity(bytes.len() * 2);
    for &byte in bytes {
        encoded.push(HEX[usize::from(byte >> 4)] as char);
        encoded.push(HEX[usize::from(byte & 0xf)] as char);
    }
    encoded
}
