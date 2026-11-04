//! Native-only terminal data connection. The bridge issues scoped leases;
//! PTY commands and events use the Rust manager's private Unix socket.
use super::{terminal_id, valid_exit, validate_output, BAD_RESPONSE, MAX_EVENT, VERSION};
use crate::protocol_generated::{BridgeTerminalExitView, BridgeTerminalOutputView};
use serde::{de::DeserializeOwned, Deserialize};
use serde_json::{json, Value};
use std::{
    collections::VecDeque,
    fs, io,
    io::{BufRead, BufReader, Write},
    os::unix::{
        fs::{FileTypeExt, MetadataExt},
        net::UnixStream,
    },
    path::{Path, PathBuf},
    sync::{Arc, Mutex, MutexGuard, Weak},
    thread,
    time::Duration,
};

const UNAVAILABLE: &str = "terminal_unavailable";
const MAX_FRAME: usize = 512 << 10;
const MAX_SESSIONS: usize = 24;
const REQUEST_TIMEOUT: Duration = Duration::from_secs(4);
const EVENT_POLL: Duration = Duration::from_millis(400);

pub(crate) type Sink = Arc<dyn Fn(&'static str, Value) + Send + Sync>;
pub(super) type Bind = Arc<dyn Fn() -> Result<Endpoint, String> + Send + Sync>;

#[derive(Clone, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct Endpoint {
    path: PathBuf,
    epoch: u64,
    token: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Reply {
    #[serde(rename = "type")]
    kind: String,
    id: u64,
    ok: bool,
    value: Option<Value>,
    error: Option<String>,
}

#[derive(Deserialize)]
#[serde(tag = "type", content = "value", rename_all = "snake_case")]
enum Frame {
    Output(BridgeTerminalOutputView),
    Exit(BridgeTerminalExitView),
}

struct Lines {
    reader: BufReader<UnixStream>,
    partial: Vec<u8>,
}

impl Lines {
    fn next(&mut self) -> io::Result<&[u8]> {
        loop {
            let source = self.reader.fill_buf()?;
            if source.is_empty() {
                return Err(io::ErrorKind::UnexpectedEof.into());
            }
            let newline = source.iter().position(|byte| *byte == b'\n');
            let count = newline.map_or(source.len(), |index| index + 1);
            if self.partial.len() + count > MAX_FRAME {
                return Err(io::ErrorKind::InvalidData.into());
            }
            self.partial.extend_from_slice(&source[..count]);
            self.reader.consume(count);
            if newline.is_some() {
                return Ok(&self.partial[..self.partial.len() - 1]);
            }
        }
    }

    fn decode<T: DeserializeOwned>(&mut self) -> io::Result<T> {
        let value =
            serde_json::from_slice(self.next()?).map_err(|_| io::ErrorKind::InvalidData.into());
        self.partial.clear();
        value
    }
}

impl Endpoint {
    pub(super) fn validate(self) -> Result<Self, String> {
        let parent = self.path.parent().ok_or(BAD_RESPONSE)?;
        let suffix = parent
            .file_name()
            .and_then(|name| name.to_str())
            .and_then(|name| name.strip_prefix("reasonix-terminal-"))
            .filter(|suffix| {
                !suffix.is_empty() && suffix.bytes().all(|byte| byte.is_ascii_alphanumeric())
            });
        if parent.parent() != Some(Path::new("/tmp"))
            || self.path.file_name().and_then(|name| name.to_str()) != Some("socket")
            || suffix.is_none()
            || self.path.as_os_str().len() > 100
            || self.epoch == 0
            || self.token.len() != 64
            || !self
                .token
                .bytes()
                .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
        {
            return Err(BAD_RESPONSE.into());
        }
        Ok(self)
    }

    fn exchange(&self, command: Value) -> Result<(Lines, Value), String> {
        // The endpoint is issued by the exact authenticated bridge. The path
        // format and ownership also exclude aliases and renderer-selected I/O.
        let parent = fs::symlink_metadata(self.path.parent().ok_or(UNAVAILABLE)?)
            .map_err(|_| UNAVAILABLE)?;
        let socket = fs::symlink_metadata(&self.path).map_err(|_| UNAVAILABLE)?;
        if !parent.is_dir()
            || parent.mode() & 0o777 != 0o700
            || !socket.file_type().is_socket()
            || socket.mode() & 0o777 != 0o600
            || socket.uid() != parent.uid()
        {
            return Err(UNAVAILABLE.into());
        }
        let mut stream = UnixStream::connect(&self.path).map_err(|_| UNAVAILABLE)?;
        stream
            .set_read_timeout(Some(REQUEST_TIMEOUT))
            .map_err(|_| UNAVAILABLE)?;
        stream
            .set_write_timeout(Some(REQUEST_TIMEOUT))
            .map_err(|_| UNAVAILABLE)?;
        let mut command = command;
        let fields = command.as_object_mut().ok_or(BAD_RESPONSE)?;
        fields.insert("id".into(), json!(1));
        fields.insert("epoch".into(), json!(self.epoch));
        fields.insert("token".into(), json!(self.token));
        let mut bytes = serde_json::to_vec(&command).map_err(|_| BAD_RESPONSE)?;
        bytes.push(b'\n');
        stream.write_all(&bytes).map_err(|_| UNAVAILABLE)?;
        let mut lines = Lines {
            reader: BufReader::new(stream),
            partial: Vec::new(),
        };
        let reply: Reply = lines.decode().map_err(|_| UNAVAILABLE)?;
        if reply.kind != "response" || reply.id != 1 {
            return Err(BAD_RESPONSE.into());
        }
        if reply.ok && reply.error.is_none() {
            return Ok((lines, reply.value.unwrap_or(Value::Null)));
        }
        if reply.ok || reply.value.is_some_and(|value| !value.is_null()) {
            return Err(BAD_RESPONSE.into());
        }
        Err(match reply.error.as_deref() {
            Some("unavailable") => UNAVAILABLE,
            Some("not_found") => "terminal_not_found",
            Some("invalid") => "terminal_invalid_request",
            Some("busy") => "terminal_busy",
            _ => BAD_RESPONSE,
        }
        .into())
    }

    fn subscribe(&self) -> Result<Lines, String> {
        let (lines, value) = self.exchange(json!({"op":"subscribe"}))?;
        if !value.is_null() {
            return Err(BAD_RESPONSE.into());
        }
        lines
            .reader
            .get_ref()
            .set_read_timeout(Some(EVENT_POLL))
            .map_err(|_| UNAVAILABLE)?;
        Ok(lines)
    }

    pub(super) fn request<T: DeserializeOwned>(&self, command: Value) -> Result<T, String> {
        // Once sent, a mutation is never replayed through another connection.
        let (_, value) = self.exchange(command)?;
        serde_json::from_value(value).map_err(|_| BAD_RESPONSE.into())
    }
}

struct Slot {
    state: Mutex<SlotState>,
    active: Mutex<bool>,
}
impl Default for Slot {
    fn default() -> Self {
        Self {
            state: Mutex::default(),
            active: Mutex::new(true),
        }
    }
}
#[derive(Default)]
struct SlotState {
    endpoint: Option<Endpoint>,
    monitoring: bool,
}

#[derive(Default)]
pub struct Registry {
    state: Mutex<RegistryState>,
}
#[derive(Default)]
struct RegistryState {
    slots: VecDeque<(String, Arc<Slot>)>,
    closed: bool,
}
impl std::fmt::Debug for Registry {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter
            .debug_struct("DirectTerminalRegistry")
            .finish_non_exhaustive()
    }
}

fn lock<T>(value: &Mutex<T>) -> MutexGuard<'_, T> {
    value
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner)
}

impl Registry {
    pub fn close(&self) {
        let mut state = lock(&self.state);
        state.closed = true;
        for (_, slot) in state.slots.drain(..) {
            *lock(&slot.active) = false;
        }
    }

    pub(super) fn endpoint(&self, session: &str) -> Result<Endpoint, String> {
        let slot = lock(&self.state)
            .slots
            .iter()
            .find_map(|(key, slot)| (key == session).then(|| Arc::clone(slot)))
            .ok_or(UNAVAILABLE)?;
        let endpoint = lock(&slot.state)
            .endpoint
            .clone()
            .ok_or_else(|| UNAVAILABLE.into());
        endpoint
    }

    pub(super) fn ensure(&self, session: &str, bind: Bind, sink: Sink) -> Result<Endpoint, String> {
        let slot = {
            let mut state = lock(&self.state);
            if state.closed {
                return Err(UNAVAILABLE.into());
            }
            let slots = &mut state.slots;
            let slot = slots
                .iter()
                .position(|(key, _)| key == session)
                .and_then(|index| slots.remove(index))
                .map(|(_, slot)| slot)
                .unwrap_or_default();
            slots.push_back((session.into(), Arc::clone(&slot)));
            if slots.len() > MAX_SESSIONS {
                if let Some((_, evicted)) = slots.pop_front() {
                    *lock(&evicted.active) = false;
                }
            }
            slot
        };
        let mut state = lock(&slot.state);
        if let Some(endpoint) = &state.endpoint {
            return Ok(endpoint.clone());
        }
        if state.monitoring {
            return Err(UNAVAILABLE.into());
        }
        let endpoint = bind()?;
        let lines = endpoint.subscribe()?;
        if !*lock(&slot.active) {
            return Err(UNAVAILABLE.into());
        }
        let session = session.to_owned();
        let weak = Arc::downgrade(&slot);
        state.monitoring = true;
        state.endpoint = Some(endpoint.clone());
        if thread::Builder::new()
            .name("reasonix-terminal-events".into())
            .spawn(move || monitor(weak, &session, bind, sink, lines))
            .is_err()
        {
            *state = SlotState::default();
            return Err(UNAVAILABLE.into());
        }
        Ok(endpoint)
    }
}

fn event(frame: Frame, session: &str) -> Result<Value, String> {
    let (kind, payload) = match frame {
        Frame::Output(output) => {
            validate_output(&output, MAX_EVENT)?;
            if output.start == output.end {
                return Err(BAD_RESPONSE.into());
            }
            ("terminal_output", json!(output))
        }
        Frame::Exit(exit) => {
            terminal_id(&exit.id)?;
            if !valid_exit(exit.exit_code) {
                return Err(BAD_RESPONSE.into());
            }
            ("terminal_exit", json!(exit))
        }
    };
    // Terminal byte offsets are authoritative. Direct frames never share
    // the Agent SSE sequence or affect its replay cursor.
    Ok(json!({"protocolVersion":VERSION,"sessionId":session,"eventKind":kind,"payload":payload}))
}

fn monitor(slot: Weak<Slot>, session: &str, bind: Bind, sink: Sink, mut lines: Lines) {
    let emit = |name, payload| {
        if let Some(current) = slot.upgrade() {
            let active = lock(&current.active);
            if *active {
                sink(name, payload);
            }
        }
    };
    let status = |connected| {
        emit(
            "bridge:terminal-connection",
            json!({"sessionId":session,"connected":connected}),
        );
    };
    loop {
        while slot.strong_count() != 0 {
            match lines.decode::<Frame>() {
                Ok(frame) => match event(frame, session) {
                    Ok(payload) => emit("bridge:terminal-event", payload),
                    Err(_) => break,
                },
                Err(error)
                    if matches!(
                        error.kind(),
                        io::ErrorKind::TimedOut | io::ErrorKind::WouldBlock
                    ) =>
                {
                    continue
                }
                Err(_) => break,
            }
        }
        // Drop the reader before trying another subscription. EOF also
        // covers subscriber overflow and exact owner revocation.
        drop(lines);
        let Some(current) = slot.upgrade() else {
            return;
        };
        lock(&current.state).endpoint = None;
        drop(current);
        status(false);
        let mut recovered = None;
        for delay in [50, 150, 400, 800, 1600, 3200] {
            thread::sleep(Duration::from_millis(delay));
            if slot.strong_count() == 0 {
                return;
            }
            if let Ok(endpoint) = bind() {
                if let Ok(reader) = endpoint.subscribe() {
                    recovered = Some((endpoint, reader));
                    break;
                }
            }
        }
        let Some(current) = slot.upgrade() else {
            return;
        };
        let mut state = lock(&current.state);
        match recovered {
            Some((endpoint, reader)) => {
                state.endpoint = Some(endpoint);
                lines = reader;
                drop(state);
                status(true);
            }
            None => {
                state.monitoring = false;
                return;
            }
        }
    }
}
