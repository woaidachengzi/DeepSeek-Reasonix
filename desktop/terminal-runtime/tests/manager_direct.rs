#![cfg(unix)]

use base64::{engine::general_purpose::STANDARD, Engine};
use serde_json::{json, Value};
use std::{
    fs, io,
    io::{BufRead, BufReader, Read, Write},
    os::unix::{
        fs::{DirBuilderExt, PermissionsExt},
        net::UnixStream,
    },
    path::{Path, PathBuf},
    process::{Child, ChildStdin, Command, ExitStatus, Stdio},
    sync::{
        atomic::{AtomicU64, Ordering},
        mpsc::{self, Receiver},
    },
    thread,
    time::{Duration, Instant},
};

const WAIT: Duration = Duration::from_secs(5);
static NEXT: AtomicU64 = AtomicU64::new(0);

struct Fixture {
    dir: PathBuf,
    socket: PathBuf,
    child: Child,
    control: Option<ChildStdin>,
    responses: Receiver<Value>,
    next: u64,
}

impl Fixture {
    fn start() -> Self {
        let dir = loop {
            let seq = NEXT.fetch_add(1, Ordering::Relaxed);
            let path = PathBuf::from(format!(
                "/tmp/reasonix-terminal-test-{}-{seq}",
                std::process::id()
            ));
            match fs::DirBuilder::new().mode(0o700).create(&path) {
                Ok(()) => break path,
                Err(error) if error.kind() == io::ErrorKind::AlreadyExists => {}
                Err(error) => panic!("private fixture directory: {error}"),
            }
        };
        let socket = dir.join("socket");
        let mut child = Command::new(env!("CARGO_BIN_EXE_reasonix-terminal-runtime"))
            .arg("--manager-direct")
            .arg(&socket)
            .env_clear()
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::null())
            .spawn()
            .unwrap();
        let control = child.stdin.take();
        let output = child.stdout.take().unwrap();
        let (sender, responses) = mpsc::sync_channel(8);
        thread::spawn(move || {
            for line in BufReader::new(output).lines() {
                let Ok(line) = line else { break };
                let frame: Value = serde_json::from_str(&line).unwrap();
                // In direct mode even an active terminal cannot write an event
                // frame to Go's control reply stream.
                assert_eq!(frame["type"], "response");
                if sender.send(frame).is_err() {
                    break;
                }
            }
        });
        Self {
            dir,
            socket,
            child,
            control,
            responses,
            next: 1,
        }
    }

    fn command(&mut self, mut request: Value) -> Value {
        let id = self.next;
        self.next += 1;
        request["id"] = json!(id);
        writeln!(self.control.as_mut().unwrap(), "{request}").unwrap();
        let response = self.responses.recv_timeout(WAIT).expect("control response");
        assert_eq!(response["id"], id);
        response
    }

    fn create(&mut self, command: &str) -> String {
        let response = self.command(json!({
            "op":"create","title":"sh","shell":"sh",
            "spec":{"path":"/bin/sh","dir":self.dir,"args":["-c",command],
                    "env":["PATH=/bin:/usr/bin"],"columns":80,"rows":24}
        }));
        assert_eq!(response["ok"], true);
        response["value"]["id"].as_str().unwrap().to_owned()
    }

    fn wait(&mut self) -> ExitStatus {
        let deadline = Instant::now() + WAIT;
        loop {
            if let Some(status) = self.child.try_wait().unwrap() {
                return status;
            }
            assert!(Instant::now() < deadline, "direct manager did not exit");
            thread::sleep(Duration::from_millis(10));
        }
    }
}

impl Drop for Fixture {
    fn drop(&mut self) {
        self.control.take();
        let deadline = Instant::now() + WAIT;
        while self.child.try_wait().ok().flatten().is_none() && Instant::now() < deadline {
            thread::sleep(Duration::from_millis(10));
        }
        if self.child.try_wait().ok().flatten().is_none() {
            let _ = self.child.kill();
            let _ = self.child.wait();
        }
        let _ = fs::remove_dir_all(&self.dir);
    }
}

fn request(epoch: u64, token: &str, mut body: Value) -> Value {
    body["id"] = json!(1);
    body["epoch"] = json!(epoch);
    body["token"] = json!(token);
    body
}

fn connect(path: &Path, request: &Value) -> BufReader<UnixStream> {
    let mut stream = UnixStream::connect(path).unwrap();
    stream.set_read_timeout(Some(WAIT)).unwrap();
    stream.set_write_timeout(Some(WAIT)).unwrap();
    writeln!(stream, "{request}").unwrap();
    BufReader::new(stream)
}

fn receive(stream: &mut BufReader<UnixStream>) -> Value {
    let mut line = String::new();
    assert_ne!(
        stream.read_line(&mut line).unwrap(),
        0,
        "socket closed before frame"
    );
    serde_json::from_str(&line).unwrap()
}

fn call(path: &Path, epoch: u64, token: &str, body: Value) -> Value {
    let response = receive(&mut connect(path, &request(epoch, token, body)));
    assert_eq!(response["type"], "response");
    assert_eq!(response["id"], 1);
    response
}

fn subscribe(path: &Path, epoch: u64, token: &str) -> BufReader<UnixStream> {
    let mut stream = connect(path, &request(epoch, token, json!({"op":"subscribe"})));
    let ack = receive(&mut stream);
    assert_eq!(ack["type"], "response");
    assert_eq!(ack["id"], 1);
    assert_eq!(ack["ok"], true);
    stream
}

fn snapshot(path: &Path, epoch: u64, token: &str, id: &str, end: u64) -> Value {
    let deadline = Instant::now() + WAIT;
    loop {
        let response = call(path, epoch, token, json!({"op":"output","terminalId":id}));
        assert_eq!(response["ok"], true);
        if response["value"]["end"].as_u64().unwrap() >= end {
            return response["value"].clone();
        }
        assert!(
            Instant::now() < deadline,
            "snapshot did not reach expected offset"
        );
        thread::sleep(Duration::from_millis(10));
    }
}

fn output(stream: &mut BufReader<UnixStream>, id: &str, cursor: &mut u64) -> Vec<u8> {
    let frame = receive(stream);
    assert_eq!(frame["type"], "output");
    let value = &frame["value"];
    assert_eq!(value["id"], id);
    assert_eq!(value["start"], *cursor);
    let bytes = STANDARD.decode(value["data"].as_str().unwrap()).unwrap();
    *cursor += bytes.len() as u64;
    assert_eq!(value["end"], *cursor);
    bytes
}

#[test]
fn direct_leases_revoke_stale_connections_and_mutations_replay_once() {
    let mut fixture = Fixture::start();
    let first = "a".repeat(64);
    let next = "b".repeat(64);
    assert_eq!(fixture.command(json!({"op":"list"}))["ok"], true);
    assert_eq!(
        fs::symlink_metadata(&fixture.socket)
            .unwrap()
            .permissions()
            .mode()
            & 0o777,
        0o600
    );
    assert_eq!(
        call(&fixture.socket, 1, &first, json!({"op":"list"}))["error"],
        "unavailable"
    );
    assert_eq!(
        fixture.command(json!({"op":"grant","epoch":1,"token":first}))["ok"],
        true
    );
    assert_eq!(
        call(&fixture.socket, 1, &next, json!({"op":"list"}))["error"],
        "unavailable"
    );

    let id =
        fixture.create("/bin/stty -echo -icanon min 1 time 0 && printf ready && exec /bin/cat");
    let initial = snapshot(&fixture.socket, 1, &first, &id, 5);
    let mut cursor = initial["end"].as_u64().unwrap();
    let mut stream = subscribe(&fixture.socket, 1, &first);
    let raw = [0, 255, b'x'];
    let input =
        json!({"op":"input","terminalId":id,"requestId":"input-1","data":STANDARD.encode(raw)});
    assert_eq!(call(&fixture.socket, 1, &first, input.clone())["ok"], true);
    assert_eq!(call(&fixture.socket, 1, &first, input.clone())["ok"], true);
    assert_eq!(
        call(
            &fixture.socket,
            1,
            &first,
            json!({
                "op":"input","terminalId":id,"requestId":"input-1","data":"Zg=="
            })
        )["error"],
        "invalid"
    );
    assert_eq!(
        call(
            &fixture.socket,
            1,
            &first,
            json!({
                "op":"input","terminalId":id,"requestId":"input-2","data":"IQ=="
            })
        )["ok"],
        true
    );
    let mut observed = Vec::new();
    while !observed.ends_with(b"!") {
        observed.extend(output(&mut stream, &id, &mut cursor));
        assert!(observed.len() <= raw.len() + 1);
    }
    assert_eq!(observed, [0, 255, b'x', b'!']);

    // Fill the bounded receipt window and keep the last rename available to
    // replay across a handoff. The host never retries an uncertain request.
    for index in 0..256 {
        assert_eq!(
            call(
                &fixture.socket,
                1,
                &first,
                json!({
                    "op":"rename","terminalId":id,"requestId":format!("rename-{index}"),"title":"sh"
                })
            )["ok"],
            true
        );
    }
    assert_eq!(
        fixture.command(json!({"op":"revoke","epoch":1}))["ok"],
        true
    );
    let mut stale = [0];
    assert_eq!(stream.read(&mut stale).unwrap(), 0);
    assert_eq!(
        call(&fixture.socket, 1, &first, json!({"op":"list"}))["error"],
        "unavailable"
    );
    assert_eq!(
        fixture.command(json!({"op":"grant","epoch":1,"token":first}))["error"],
        "unavailable"
    );
    assert_eq!(
        fixture.command(json!({"op":"grant","epoch":2,"token":next}))["ok"],
        true
    );
    assert_eq!(
        call(&fixture.socket, 1, &first, input)["error"],
        "unavailable"
    );
    assert_eq!(
        call(&fixture.socket, 2, &first, json!({"op":"list"}))["error"],
        "unavailable"
    );
    assert_eq!(
        fixture.command(json!({"op":"revoke","epoch":1}))["error"],
        "unavailable"
    );
    assert_eq!(
        call(
            &fixture.socket,
            2,
            &next,
            json!({"op":"rename","terminalId":id,"requestId":"after-grant","title":"resumed"})
        )["ok"],
        true
    );
    assert_eq!(
        call(
            &fixture.socket,
            2,
            &next,
            json!({"op":"rename","terminalId":id,"requestId":"rename-255","title":"sh"})
        )["ok"],
        true
    );
    let list = call(&fixture.socket, 2, &next, json!({"op":"list"}));
    assert_eq!(list["value"][0]["id"], id);
    assert_eq!(list["value"][0]["title"], "resumed");
    assert_eq!(
        snapshot(&fixture.socket, 2, &next, &id, cursor)["end"],
        cursor
    );
    assert_eq!(
        fixture.command(json!({"op":"close","terminalId":id}))["ok"],
        true
    );
    assert_eq!(fixture.command(json!({"op":"shutdown"}))["ok"], true);
    assert!(fixture.wait().success());
    assert!(!fixture.socket.exists());
}

#[test]
fn stalled_subscriber_disconnects_and_new_snapshot_recovers_raw_offsets() {
    let mut fixture = Fixture::start();
    let token = "c".repeat(64);
    assert_eq!(
        fixture.command(json!({"op":"grant","epoch":1,"token":token}))["ok"],
        true
    );
    let id = fixture.create("/bin/stty -echo && printf ready && read trigger && /usr/bin/head -c 2097152 /dev/zero && printf end && exec /bin/cat");
    snapshot(&fixture.socket, 1, &token, &id, 5);
    let mut stalled = subscribe(&fixture.socket, 1, &token);
    assert_eq!(
        call(
            &fixture.socket,
            1,
            &token,
            json!({
                "op":"input","terminalId":id,"requestId":"generate","data":"Z28K"
            })
        )["ok"],
        true
    );
    let final_offset = (2 << 20) + 8;
    let retained = snapshot(&fixture.socket, 1, &token, &id, final_offset);
    assert_eq!(retained["end"], final_offset);
    assert_eq!(retained["start"], final_offset - (128 << 10));
    let tail = STANDARD.decode(retained["data"].as_str().unwrap()).unwrap();
    assert_eq!(tail.len(), 128 << 10);
    assert!(tail.ends_with(b"end"));
    // The receiver stopped draining during a stream larger than both socket
    // and channel buffers. Its EOF must leave the session owner live.
    let mut discarded = Vec::new();
    stalled.read_to_end(&mut discarded).unwrap();
    assert!(discarded.len() < 2 << 20);
    let mut resumed = subscribe(&fixture.socket, 1, &token);
    let mut cursor = final_offset;
    assert_eq!(
        call(
            &fixture.socket,
            1,
            &token,
            json!({
                "op":"input","terminalId":id,"requestId":"next","data":"aGVsbG8K"
            })
        )["ok"],
        true
    );
    let mut resumed_bytes = Vec::new();
    while !resumed_bytes.ends_with(b"hello\r\n") {
        resumed_bytes.extend(output(&mut resumed, &id, &mut cursor));
        assert!(resumed_bytes.len() <= 7);
    }
    assert_eq!(fixture.command(json!({"op":"shutdown"}))["ok"], true);
    assert!(fixture.wait().success());
}

#[test]
fn control_eof_closes_the_socket_and_reaps_owned_shell() {
    let mut fixture = Fixture::start();
    let token = "d".repeat(64);
    assert_eq!(
        fixture.command(json!({"op":"grant","epoch":1,"token":token}))["ok"],
        true
    );
    fixture.create("printf '%s' \"$$\" > fixture.pid; exec /bin/sleep 30");
    let mut stream = subscribe(&fixture.socket, 1, &token);
    let deadline = Instant::now() + WAIT;
    let pid = loop {
        if let Ok(value) = fs::read_to_string(fixture.dir.join("fixture.pid")) {
            if let Ok(pid) = value.parse::<i32>() {
                if pid > 1 {
                    break pid;
                }
            }
        }
        assert!(
            Instant::now() < deadline,
            "owned shell did not publish its fixture PID"
        );
        thread::sleep(Duration::from_millis(10));
    };
    fixture.control.take();
    let mut none = [0];
    assert_eq!(stream.read(&mut none).unwrap(), 0);
    assert!(fixture.wait().success());
    assert!(!fixture.socket.exists());
    // SAFETY: signal zero only queries the PID from our private fixture.
    assert_eq!(unsafe { libc::kill(pid, 0) }, -1);
    assert_eq!(io::Error::last_os_error().raw_os_error(), Some(libc::ESRCH));
}
