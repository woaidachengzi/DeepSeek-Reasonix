//! One session's terminal state. The caller owns session authorization and
//! supplies only backend-approved process specifications.
use base64::{engine::general_purpose::STANDARD, Engine};
use serde::{Deserialize, Serialize};
use std::{
    collections::VecDeque,
    fmt::Write as _,
    io,
    path::Path,
    sync::{Arc, Condvar, Mutex, MutexGuard, PoisonError},
    thread,
    time::{Duration, Instant, SystemTime, UNIX_EPOCH},
};
#[cfg(unix)]
use std::{fs::File, io::Read as _};

const SESSION_LIMIT: usize = 10;
const INPUT_LIMIT: usize = 64 << 10;
const INPUT_QUEUE: usize = 4;
const OUTPUT_LIMIT: usize = 128 << 10;
const OUTPUT_CHUNK: usize = 8 << 10;
const CLOSE_WAIT: Duration = Duration::from_secs(2);

#[derive(Clone, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub(crate) struct Spec {
    pub path: String,
    pub args: Vec<String>,
    pub dir: String,
    pub env: Vec<String>,
    pub columns: i64,
    pub rows: i64,
}

pub(crate) trait Process: Send + Sync {
    fn read(&self, data: &mut [u8]) -> io::Result<usize>;
    fn write(&self, data: &[u8]) -> io::Result<usize>;
    fn resize(&self, columns: i64, rows: i64) -> io::Result<()>;
    fn wait(&self) -> io::Result<i64>;
    fn close(&self) -> io::Result<()>;
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct Session {
    pub id: String,
    pub title: String,
    pub shell: String,
    pub cwd: String,
    pub created_at: i64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub exit_code: Option<i64>,
    pub running: bool,
}

#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct Output {
    pub id: String,
    pub data: String,
    pub start: u64,
    pub end: u64,
}

#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct Exit {
    pub id: String,
    pub exit_code: i64,
    pub removed: bool,
}

pub(crate) enum Event {
    Output(Output),
    Exit(Exit),
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Error {
    Invalid,
    Busy,
    NotFound,
    Unavailable,
}

type Result<T> = std::result::Result<T, Error>;
type Starter = dyn Fn(Spec) -> io::Result<Arc<dyn Process>> + Send + Sync;
type Emitter = dyn Fn(Event) + Send + Sync;

pub(crate) struct Manager {
    inner: Arc<Inner>,
}

struct Inner {
    state: Mutex<State>,
    start: Box<Starter>,
    emit: Box<Emitter>,
}

#[derive(Default)]
struct State {
    closed: bool,
    starting: usize,
    cleanup_failed: bool,
    entries: Vec<Entry>,
    closing: Vec<Arc<Terminal>>,
}

struct Entry {
    view: Session,
    terminal: Arc<Terminal>,
    output: VecDeque<u8>,
    end: u64,
}

struct Terminal {
    id: String,
    process: Arc<dyn Process>,
    control: Mutex<Control>,
    changed: Condvar,
}

#[derive(Default)]
struct Control {
    input: VecDeque<Vec<u8>>,
    stopping: bool,
    read_done: bool,
    wait_done: bool,
    close_started: bool,
    close_ok: Option<bool>,
}

fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(PoisonError::into_inner)
}

fn valid_size(columns: i64, rows: i64) -> bool {
    (1..=1000).contains(&columns) && (1..=500).contains(&rows)
}

fn valid_title(title: &str) -> bool {
    !title.trim().is_empty() && title.chars().count() <= 80 && !title.chars().any(char::is_control)
}

fn valid_spec(spec: &Spec) -> bool {
    Path::new(&spec.path).is_absolute()
        && Path::new(&spec.dir).is_absolute()
        && !spec.path.contains('\0')
        && !spec.dir.contains('\0')
        && valid_size(spec.columns, spec.rows)
        && !spec.args.iter().any(|arg| arg.contains('\0'))
        && spec.env.iter().all(|entry| {
            let key_value = if cfg!(windows) {
                entry.strip_prefix('=').unwrap_or(entry)
            } else {
                entry
            };
            !entry.contains('\0')
                && key_value
                    .split_once('=')
                    .is_some_and(|(key, _)| !key.is_empty())
        })
}

fn terminal_id() -> Result<String> {
    let mut bytes = [0; 16];
    #[cfg(unix)]
    File::open("/dev/urandom")
        .and_then(|mut random| random.read_exact(&mut bytes))
        .map_err(|_| Error::Unavailable)?;
    #[cfg(windows)]
    crate::windows_process::random_bytes(&mut bytes).map_err(|_| Error::Unavailable)?;
    let mut id = String::with_capacity(32);
    for byte in bytes {
        write!(id, "{byte:02x}").map_err(|_| Error::Unavailable)?;
    }
    Ok(id)
}

impl Manager {
    /// `emit` must enqueue in bounded time and must not reenter this manager.
    /// Serial publication under the state lock binds each event to its snapshot.
    pub(crate) fn new(
        start: impl Fn(Spec) -> io::Result<Arc<dyn Process>> + Send + Sync + 'static,
        emit: impl Fn(Event) + Send + Sync + 'static,
    ) -> Self {
        Self {
            inner: Arc::new(Inner {
                state: Mutex::new(State::default()),
                start: Box::new(start),
                emit: Box::new(emit),
            }),
        }
    }

    pub(crate) fn list(&self) -> Result<Vec<Session>> {
        let state = lock(&self.inner.state);
        if state.closed {
            return Err(Error::Unavailable);
        }
        Ok(state
            .entries
            .iter()
            .map(|entry| entry.view.clone())
            .collect())
    }

    pub(crate) fn create(&self, spec: Spec, label: String) -> Result<Session> {
        if !valid_spec(&spec) || !valid_title(&label) {
            return Err(Error::Invalid);
        }
        let id = terminal_id()?;
        {
            let mut state = lock(&self.inner.state);
            if state.closed {
                return Err(Error::Unavailable);
            }
            if state.entries.len() + state.closing.len() + state.starting >= SESSION_LIMIT {
                return Err(Error::Busy);
            }
            state.starting += 1;
        }
        let cwd = spec.dir.clone();
        let started = (self.inner.start)(spec);
        let mut state = lock(&self.inner.state);
        state.starting -= 1;
        let process = started.map_err(|_| Error::Unavailable)?;
        let terminal = Arc::new(Terminal {
            id: id.clone(),
            process,
            control: Mutex::new(Control::default()),
            changed: Condvar::new(),
        });
        if state.closed
            || state.entries.iter().any(|entry| entry.view.id == id)
            || state.closing.iter().any(|item| item.id == id)
        {
            // A stale create never publishes output or exit. The manager
            // retains a reservation until the unregistered process is reaped.
            state.closing.push(Arc::clone(&terminal));
            drop(state);
            self.inner.begin_close(&terminal);
            let inner = Arc::clone(&self.inner);
            thread::spawn(move || {
                let _ = terminal.process.wait();
                terminal.finish_wait();
                inner.release_closed(&terminal);
            });
            return Err(Error::Unavailable);
        }
        let view = Session {
            id,
            title: label.clone(),
            shell: label,
            cwd,
            created_at: SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .map_or(0, |elapsed| {
                    elapsed.as_millis().min(i64::MAX as u128) as i64
                }),
            exit_code: None,
            running: true,
        };
        state.entries.push(Entry {
            view: view.clone(),
            terminal: Arc::clone(&terminal),
            output: VecDeque::new(),
            end: 0,
        });
        drop(state);
        self.inner.start_tasks(Arc::clone(&terminal));
        if lock(&self.inner.state).active(&terminal).is_some() {
            Ok(view)
        } else {
            Err(Error::Unavailable)
        }
    }

    pub(crate) fn write(&self, id: &str, data: &[u8]) -> Result<()> {
        if data.is_empty() || data.len() > INPUT_LIMIT {
            return Err(Error::Invalid);
        }
        let mut state = lock(&self.inner.state);
        let entry = state.entry(id)?;
        let mut control = lock(&entry.terminal.control);
        if control.stopping || !entry.view.running {
            return Err(Error::Unavailable);
        }
        if control.input.len() >= INPUT_QUEUE {
            return Err(Error::Busy);
        }
        control.input.push_back(data.to_vec());
        entry.terminal.changed.notify_all();
        Ok(())
    }

    pub(crate) fn resize(&self, id: &str, columns: i64, rows: i64) -> Result<()> {
        if !valid_size(columns, rows) {
            return Err(Error::Invalid);
        }
        let terminal = {
            let mut state = lock(&self.inner.state);
            Arc::clone(&state.entry(id)?.terminal)
        };
        terminal
            .process
            .resize(columns, rows)
            .map_err(|_| Error::Unavailable)
    }

    pub(crate) fn rename(&self, id: &str, title: &str) -> Result<()> {
        let title = title.trim();
        if !valid_title(title) {
            return Err(Error::Invalid);
        }
        lock(&self.inner.state).entry(id)?.view.title = title.to_owned();
        Ok(())
    }

    pub(crate) fn output(&self, id: &str) -> Result<Output> {
        let mut state = lock(&self.inner.state);
        let entry = state.entry(id)?;
        Ok(Output {
            id: entry.view.id.clone(),
            start: entry.end - entry.output.len() as u64,
            end: entry.end,
            data: STANDARD.encode(entry.output.make_contiguous()),
        })
    }

    pub(crate) fn close_terminal(&self, id: &str) -> Result<()> {
        let terminal = {
            let mut state = lock(&self.inner.state);
            let index = state.index(id)?;
            let terminal = state.entries.remove(index).terminal;
            terminal.stop_input();
            state.closing.push(Arc::clone(&terminal));
            terminal
        };
        self.inner.begin_close(&terminal);
        let result = terminal.wait_closed(Instant::now() + CLOSE_WAIT);
        self.inner.release_closed(&terminal);
        result
    }

    pub(crate) fn close(&self) -> Result<()> {
        let terminals = {
            let mut state = lock(&self.inner.state);
            state.closed = true;
            let entries = std::mem::take(&mut state.entries);
            for entry in entries {
                entry.terminal.stop_input();
                state.closing.push(entry.terminal);
            }
            state.closing.clone()
        };
        for terminal in &terminals {
            self.inner.begin_close(terminal);
        }
        let deadline = Instant::now() + CLOSE_WAIT;
        let mut failed = false;
        for terminal in &terminals {
            failed |= terminal.wait_closed(deadline).is_err();
            self.inner.release_closed(terminal);
        }
        let state = lock(&self.inner.state);
        if failed || state.cleanup_failed || state.starting != 0 || !state.closing.is_empty() {
            Err(Error::Unavailable)
        } else {
            Ok(())
        }
    }
}

impl Drop for Manager {
    fn drop(&mut self) {
        // Explicit close already started cleanup for every owned process. A
        // timed-out caller must not pay the same blocking deadline on Drop.
        if !lock(&self.inner.state).closed {
            let _ = self.close();
        }
    }
}

impl State {
    fn index(&self, id: &str) -> Result<usize> {
        if self.closed {
            return Err(Error::Unavailable);
        }
        self.entries
            .iter()
            .position(|entry| entry.view.id == id.trim())
            .ok_or(Error::NotFound)
    }

    fn entry(&mut self, id: &str) -> Result<&mut Entry> {
        let index = self.index(id)?;
        Ok(&mut self.entries[index])
    }

    fn active(&mut self, terminal: &Arc<Terminal>) -> Option<&mut Entry> {
        self.entries
            .iter_mut()
            .find(|entry| Arc::ptr_eq(&entry.terminal, terminal))
    }
}

impl Terminal {
    fn stop_input(&self) {
        let mut control = lock(&self.control);
        control.stopping = true;
        control.input.clear();
        self.changed.notify_all();
    }

    fn finish_wait(&self) {
        lock(&self.control).wait_done = true;
        self.changed.notify_all();
    }

    fn wait_closed(&self, deadline: Instant) -> Result<()> {
        let (control, _) = self
            .changed
            .wait_timeout_while(
                lock(&self.control),
                deadline.saturating_duration_since(Instant::now()),
                |control| control.close_ok.is_none() || !control.wait_done,
            )
            .unwrap_or_else(PoisonError::into_inner);
        if control.close_ok == Some(true) && control.wait_done {
            Ok(())
        } else {
            Err(Error::Unavailable)
        }
    }
}

impl Inner {
    fn start_tasks(self: &Arc<Self>, terminal: Arc<Terminal>) {
        let inner = Arc::clone(self);
        let task = Arc::clone(&terminal);
        thread::spawn(move || inner.read(&task));
        let inner = Arc::clone(self);
        let task = Arc::clone(&terminal);
        thread::spawn(move || inner.write(&task));
        let inner = Arc::clone(self);
        thread::spawn(move || inner.wait(&terminal));
    }

    fn read(self: &Arc<Self>, terminal: &Arc<Terminal>) {
        let mut buffer = [0; OUTPUT_CHUNK];
        loop {
            match terminal.process.read(&mut buffer) {
                Ok(n) if (1..=buffer.len()).contains(&n) => {
                    let mut state = lock(&self.state);
                    let Some(entry) = state.active(terminal).filter(|entry| entry.view.running)
                    else {
                        break;
                    };
                    let start = entry.end;
                    let Some(end) = start.checked_add(n as u64) else {
                        break;
                    };
                    let drop_count = (entry.output.len() + n).saturating_sub(OUTPUT_LIMIT);
                    entry.output.drain(..drop_count);
                    entry.output.extend(&buffer[..n]);
                    entry.end = end;
                    (self.emit)(Event::Output(Output {
                        id: terminal.id.clone(),
                        data: STANDARD.encode(&buffer[..n]),
                        start,
                        end,
                    }));
                }
                Err(error) if error.kind() == io::ErrorKind::Interrupted => continue,
                _ => break,
            }
        }
        self.begin_close(terminal);
        lock(&terminal.control).read_done = true;
        terminal.changed.notify_all();
    }

    fn write(self: &Arc<Self>, terminal: &Arc<Terminal>) {
        loop {
            let data = {
                let mut control = terminal
                    .changed
                    .wait_while(lock(&terminal.control), |state| {
                        !state.stopping && state.input.is_empty()
                    })
                    .unwrap_or_else(PoisonError::into_inner);
                if control.stopping {
                    return;
                }
                control.input.pop_front().expect("input queue is nonempty")
            };
            let mut pending = data.as_slice();
            while !pending.is_empty() {
                if lock(&terminal.control).stopping {
                    return;
                }
                match terminal.process.write(pending) {
                    Ok(n) if (1..=pending.len()).contains(&n) => pending = &pending[n..],
                    Err(error) if error.kind() == io::ErrorKind::Interrupted => continue,
                    _ => {
                        self.begin_close(terminal);
                        return;
                    }
                }
            }
        }
    }

    fn wait(self: &Arc<Self>, terminal: &Arc<Terminal>) {
        let code = terminal.process.wait().unwrap_or(-1);
        terminal.stop_input();
        // Normal exits publish after the last raw byte. A broken reader cannot
        // hold the exit indefinitely, and no late bytes can follow the exit.
        drop(
            terminal
                .changed
                .wait_timeout_while(lock(&terminal.control), CLOSE_WAIT, |control| {
                    !control.read_done
                })
                .unwrap_or_else(PoisonError::into_inner),
        );
        self.begin_close(terminal);
        {
            let mut state = lock(&self.state);
            if !state.closed {
                let removed = if let Some(entry) = state.active(terminal) {
                    entry.view.running = false;
                    entry.view.exit_code = Some(code);
                    false
                } else {
                    true
                };
                (self.emit)(Event::Exit(Exit {
                    id: terminal.id.clone(),
                    exit_code: code,
                    removed,
                }));
            }
        }
        terminal.finish_wait();
        self.release_closed(terminal);
    }

    fn begin_close(self: &Arc<Self>, terminal: &Arc<Terminal>) {
        terminal.stop_input();
        {
            let mut control = lock(&terminal.control);
            if control.close_started {
                return;
            }
            control.close_started = true;
        }
        let inner = Arc::clone(self);
        let terminal = Arc::clone(terminal);
        thread::spawn(move || {
            let close_ok = terminal.process.close().is_ok();
            lock(&terminal.control).close_ok = Some(close_ok);
            terminal.changed.notify_all();
            inner.release_closed(&terminal);
        });
    }

    fn release_closed(&self, terminal: &Arc<Terminal>) {
        let close_ok = {
            let control = lock(&terminal.control);
            if !control.wait_done {
                return;
            }
            control.close_ok
        };
        if let Some(close_ok) = close_ok {
            let mut state = lock(&self.state);
            if let Some(index) = state
                .closing
                .iter()
                .position(|item| Arc::ptr_eq(item, terminal))
            {
                state.closing.remove(index);
                state.cleanup_failed |= !close_ok;
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::mpsc;

    #[derive(Default)]
    struct FixtureState {
        output: VecDeque<u8>,
        eof: bool,
        exit: Option<i64>,
        write_blocked: bool,
        writes: Vec<Vec<u8>>,
        sizes: Vec<(i64, i64)>,
        closes: usize,
    }

    #[derive(Default)]
    struct Fixture {
        state: Mutex<FixtureState>,
        changed: Condvar,
    }

    impl Fixture {
        fn await_state(&self, ready: impl Fn(&FixtureState) -> bool) {
            let (state, _) = self
                .changed
                .wait_timeout_while(lock(&self.state), CLOSE_WAIT, |state| !ready(state))
                .unwrap();
            assert!(ready(&state), "fixture state did not advance");
        }
    }

    impl Process for Fixture {
        fn read(&self, data: &mut [u8]) -> io::Result<usize> {
            let mut state = self
                .changed
                .wait_while(lock(&self.state), |state| {
                    !state.eof && state.output.is_empty()
                })
                .unwrap();
            let count = data.len().min(state.output.len());
            for (destination, byte) in data.iter_mut().zip(state.output.drain(..count)) {
                *destination = byte;
            }
            Ok(count)
        }

        fn write(&self, data: &[u8]) -> io::Result<usize> {
            let mut state = lock(&self.state);
            state.writes.push(data.to_vec());
            self.changed.notify_all();
            let state = self
                .changed
                .wait_while(state, |state| state.write_blocked)
                .unwrap();
            if state.closes != 0 {
                return Err(io::Error::from(io::ErrorKind::BrokenPipe));
            }
            Ok(data.len())
        }

        fn resize(&self, columns: i64, rows: i64) -> io::Result<()> {
            lock(&self.state).sizes.push((columns, rows));
            Ok(())
        }

        fn wait(&self) -> io::Result<i64> {
            let state = self
                .changed
                .wait_while(lock(&self.state), |state| state.exit.is_none())
                .unwrap();
            Ok(state.exit.unwrap())
        }

        fn close(&self) -> io::Result<()> {
            let mut state = lock(&self.state);
            state.closes += 1;
            state.eof = true;
            state.exit.get_or_insert(-1);
            state.write_blocked = false;
            self.changed.notify_all();
            Ok(())
        }
    }

    fn spec() -> Spec {
        Spec {
            path: if cfg!(windows) {
                "C:/fixture/shell.exe"
            } else {
                "/bin/sh"
            }
            .into(),
            args: vec![],
            dir: if cfg!(windows) {
                "C:/fixture"
            } else {
                "/private/fixture"
            }
            .into(),
            env: vec!["TERM=xterm-256color".into()],
            columns: 80,
            rows: 24,
        }
    }

    fn fixture_manager(fixture: Arc<Fixture>) -> (Manager, mpsc::Receiver<Event>) {
        let (emit, events) = mpsc::channel();
        let manager = Manager::new(
            move |_| Ok(Arc::clone(&fixture) as Arc<dyn Process>),
            move |event| {
                let _ = emit.send(event);
            },
        );
        (manager, events)
    }

    #[test]
    fn raw_tail_is_bounded_and_all_bytes_precede_exit() {
        let fixture = Arc::new(Fixture::default());
        let all: Vec<u8> = (0..OUTPUT_LIMIT + 407)
            .map(|index| (index % 251) as u8)
            .collect();
        {
            let mut state = lock(&fixture.state);
            state.output.extend(&all);
            state.eof = true;
            // The process wait can finish before the reader drains its tail.
            state.exit = Some(7);
        }
        let (manager, events) = fixture_manager(Arc::clone(&fixture));
        let session = manager.create(spec(), "Shell".into()).unwrap();
        assert_eq!(session.id.len(), 32);
        assert!(session
            .id
            .bytes()
            .all(|byte| byte.is_ascii_hexdigit() && !byte.is_ascii_uppercase()));
        assert!(session.created_at > 0);
        let encoded = serde_json::to_value(&session).unwrap();
        assert_eq!(encoded["cwd"], spec().dir);
        assert!(encoded.get("createdAt").is_some());
        assert!(encoded.get("exitCode").is_none());
        let mut received = Vec::new();
        loop {
            match events.recv_timeout(CLOSE_WAIT).unwrap() {
                Event::Output(output) => {
                    let data = STANDARD.decode(output.data).unwrap();
                    assert_eq!(output.id, session.id);
                    assert_eq!(output.start, received.len() as u64);
                    assert!(data.len() <= OUTPUT_CHUNK);
                    received.extend(data);
                    assert_eq!(output.end, received.len() as u64);
                }
                Event::Exit(exit) => {
                    assert_eq!(exit.id, session.id);
                    assert_eq!(exit.exit_code, 7);
                    assert!(!exit.removed);
                    break;
                }
            }
        }
        assert_eq!(received, all);
        let snapshot = manager.output(&session.id).unwrap();
        assert_eq!((snapshot.start, snapshot.end), (407, all.len() as u64));
        assert_eq!(STANDARD.decode(snapshot.data).unwrap(), all[407..]);
        let listed = manager.list().unwrap();
        assert!(!listed[0].running);
        assert_eq!(listed[0].exit_code, Some(7));
        assert_eq!(manager.write(&session.id, b"late"), Err(Error::Unavailable));
        manager.close().unwrap();
        assert!(events.try_recv().is_err());
        assert_eq!(lock(&fixture.state).closes, 1);
    }

    #[test]
    fn input_backpressure_and_close_discard_only_queued_input() {
        let fixture = Arc::new(Fixture::default());
        lock(&fixture.state).write_blocked = true;
        let (manager, events) = fixture_manager(Arc::clone(&fixture));
        let session = manager.create(spec(), "Shell".into()).unwrap();
        manager.write(&session.id, b"in flight").unwrap();
        fixture.await_state(|state| state.writes.len() == 1);
        for _ in 0..INPUT_QUEUE {
            manager
                .write(&session.id, &vec![b'x'; INPUT_LIMIT])
                .unwrap();
        }
        assert_eq!(
            manager.write(&session.id, b"one too many"),
            Err(Error::Busy)
        );
        assert_eq!(
            manager.write(&session.id, &[0; INPUT_LIMIT + 1]),
            Err(Error::Invalid)
        );
        manager.close_terminal(&session.id).unwrap();
        let Event::Exit(exit) = events.recv_timeout(CLOSE_WAIT).unwrap() else {
            panic!("expected one removed terminal exit");
        };
        assert_eq!(exit.exit_code, -1);
        assert!(exit.removed);
        let state = lock(&fixture.state);
        assert_eq!(state.writes, vec![b"in flight".to_vec()]);
        assert_eq!(state.closes, 1);
        drop(state);
        assert!(manager.list().unwrap().is_empty());
        assert_eq!(manager.write(&session.id, b"late"), Err(Error::NotFound));
        manager.close().unwrap();
    }

    #[test]
    fn creation_order_metadata_and_session_limit() {
        let processes = Arc::new(Mutex::new(Vec::new()));
        let manager = Manager::new(
            {
                let processes = Arc::clone(&processes);
                move |_| {
                    let fixture = Arc::new(Fixture::default());
                    lock(&processes).push(Arc::clone(&fixture));
                    Ok(fixture)
                }
            },
            |_| {},
        );
        let sessions: Vec<_> = (0..SESSION_LIMIT)
            .map(|_| manager.create(spec(), "Shell".into()).unwrap())
            .collect();
        assert_eq!(manager.list().unwrap(), sessions);
        assert_eq!(manager.create(spec(), "Shell".into()), Err(Error::Busy));
        let id = &sessions[0].id;
        manager.rename(id, "  测试  ").unwrap();
        manager.resize(id, 123, 42).unwrap();
        assert_eq!(manager.list().unwrap()[0].title, "测试");
        assert_eq!(manager.list().unwrap()[0].shell, "Shell");
        assert_eq!(lock(&lock(&processes)[0].state).sizes, vec![(123, 42)]);
        assert_eq!(manager.rename(id, "bad\nname"), Err(Error::Invalid));
        assert_eq!(manager.resize(id, 0, 24), Err(Error::Invalid));
        manager.close_terminal(id).unwrap();
        manager.create(spec(), "Another shell".into()).unwrap();
        drop(manager);
        assert!(lock(&processes)
            .iter()
            .all(|process| lock(&process.state).closes == 1));
    }

    #[test]
    fn shutdown_fences_a_blocked_create_and_reaps_its_process() {
        let fixture = Arc::new(Fixture::default());
        let (enter, entered) = mpsc::channel();
        let (release, released) = mpsc::channel();
        let released = Mutex::new(released);
        let manager = Arc::new(Manager::new(
            {
                let fixture = Arc::clone(&fixture);
                move |_| {
                    enter.send(()).unwrap();
                    lock(&released).recv_timeout(CLOSE_WAIT).unwrap();
                    Ok(Arc::clone(&fixture) as Arc<dyn Process>)
                }
            },
            |_| panic!("an unregistered process must not publish"),
        ));
        let candidate = Arc::clone(&manager);
        let create = thread::spawn(move || candidate.create(spec(), "Shell".into()));
        entered.recv_timeout(CLOSE_WAIT).unwrap();
        assert_eq!(manager.close(), Err(Error::Unavailable));
        assert_eq!(manager.list(), Err(Error::Unavailable));
        release.send(()).unwrap();
        assert_eq!(create.join().unwrap(), Err(Error::Unavailable));
        fixture.await_state(|state| state.closes == 1);
        manager.close().unwrap();
    }
}
