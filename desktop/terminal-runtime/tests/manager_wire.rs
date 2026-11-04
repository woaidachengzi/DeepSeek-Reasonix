#![cfg(unix)]

use base64::{engine::general_purpose::STANDARD, Engine};
use serde_json::{json, Value};
use std::io::{BufRead, BufReader, Write};
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::mpsc::{self, Receiver};
use std::thread;
use std::time::{Duration, Instant};

struct Fixture {
    child: Child,
    input: Option<ChildStdin>,
    replies: Receiver<Value>,
}

impl Fixture {
    fn start() -> Self {
        let mut child = Command::new(env!("CARGO_BIN_EXE_reasonix-terminal-runtime"))
            .arg("--manager")
            .env_clear()
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::null())
            .spawn()
            .unwrap();
        let input = child.stdin.take();
        let output = child.stdout.take().unwrap();
        let (sender, replies) = mpsc::sync_channel(16);
        thread::spawn(move || {
            for line in BufReader::new(output).lines() {
                let Ok(line) = line else { break };
                let value: Value = serde_json::from_str(&line).unwrap();
                if sender.send(value).is_err() {
                    break;
                }
            }
        });
        Self {
            child,
            input,
            replies,
        }
    }

    fn send(&mut self, value: Value) {
        writeln!(self.input.as_mut().unwrap(), "{value}").unwrap();
    }

    fn receive(&self) -> Value {
        self.replies
            .recv_timeout(Duration::from_secs(5))
            .expect("manager stopped replying")
    }

    fn wait(&mut self) -> std::process::ExitStatus {
        let deadline = Instant::now() + Duration::from_secs(5);
        loop {
            if let Some(status) = self.child.try_wait().unwrap() {
                return status;
            }
            assert!(Instant::now() < deadline, "manager did not exit");
            thread::sleep(Duration::from_millis(10));
        }
    }
}

impl Drop for Fixture {
    fn drop(&mut self) {
        self.input.take();
        if self.child.try_wait().ok().flatten().is_none() {
            let _ = self.child.kill();
            let _ = self.child.wait();
        }
    }
}

fn output(value: &Value, id: &str, cursor: &mut usize) -> Vec<u8> {
    assert_eq!(value["type"], "output");
    let frame = &value["value"];
    assert_eq!(frame["id"], id);
    let bytes = STANDARD.decode(frame["data"].as_str().unwrap()).unwrap();
    assert_eq!(frame["start"], *cursor as u64);
    *cursor += bytes.len();
    assert_eq!(frame["end"], *cursor as u64);
    bytes
}

#[test]
fn manager_retains_a_bounded_tail_and_delivers_raw_bytes_in_order() {
    let mut fixture = Fixture::start();
    fixture.send(json!({
        "id": 1, "op": "create", "title": "sh", "shell": "sh",
        "spec": {"path": "/bin/sh", "dir": std::env::temp_dir(),
                 "args": ["-c", "/bin/stty -echo -icanon min 1 time 0 && printf ready && /usr/bin/head -c 262144 /dev/zero && exec /bin/cat"],
                 "env": ["PATH=/bin:/usr/bin"], "columns": 80, "rows": 24}
    }));
    let mut early = Vec::new();
    let id = loop {
        let frame = fixture.receive();
        if frame["type"] == "response" {
            assert_eq!(frame["id"], 1);
            assert_eq!(frame["ok"], true);
            break frame["value"]["id"].as_str().unwrap().to_owned();
        }
        assert!(early.len() < 100);
        early.push(frame);
    };
    let mut cursor = 0;
    let mut initial = Vec::new();
    for frame in &early {
        initial.extend(output(frame, &id, &mut cursor));
    }
    while cursor < 262149 {
        initial.extend(output(&fixture.receive(), &id, &mut cursor));
    }
    assert_eq!(&initial[..5], b"ready");
    assert_eq!(initial.len(), 262149);
    assert!(initial[5..].iter().all(|byte| *byte == 0));
    fixture.send(json!({"id": 2, "op": "output", "terminalId": id}));
    let snapshot = fixture.receive();
    assert_eq!(snapshot["id"], 2);
    let tail = &snapshot["value"];
    assert_eq!(tail["start"], (cursor - (128 << 10)) as u64);
    assert_eq!(tail["end"], cursor as u64);
    let bytes = STANDARD.decode(tail["data"].as_str().unwrap()).unwrap();
    assert_eq!(bytes.len(), 128 << 10);
    assert!(bytes.iter().all(|byte| *byte == 0));

    let raw = [0, 255, b'x'];
    fixture.send(json!({"id": 3, "op": "input", "terminalId": id, "data": STANDARD.encode(raw)}));
    let mut ack = false;
    let mut echoed = Vec::new();
    while !ack || echoed.len() < raw.len() {
        let frame = fixture.receive();
        if frame["type"] == "response" {
            assert!(!ack);
            assert_eq!(frame["id"], 3);
            assert_eq!(frame["ok"], true);
            ack = true;
        } else {
            echoed.extend(output(&frame, &id, &mut cursor));
            assert!(echoed.len() <= raw.len());
        }
    }
    assert_eq!(echoed, raw);

    fixture.send(json!({"id": 4, "op": "shutdown"}));
    let shutdown = fixture.receive();
    assert_eq!(shutdown["id"], 4);
    assert_eq!(shutdown["ok"], true);
    assert!(fixture.wait().success());
}

#[test]
fn killing_manager_releases_its_shell_and_child() {
    let mut fixture = Fixture::start();
    fixture.send(json!({
        "id": 1, "op": "create", "title": "sh", "shell": "sh",
        "spec": {"path": "/bin/sh", "dir": std::env::temp_dir(),
                 "args": ["-c", "/bin/sleep 10 & printf 'owned:%s %s\n' \"$$\" \"$!\"; wait"],
                 "env": [], "columns": 80, "rows": 24}
    }));
    let mut ready = false;
    let mut bytes = Vec::new();
    while !ready || !bytes.contains(&b'\n') {
        let frame = fixture.receive();
        if frame["type"] == "response" {
            assert_eq!(frame["id"], 1);
            assert_eq!(frame["ok"], true);
            ready = true;
        } else {
            assert_eq!(frame["type"], "output");
            bytes.extend(
                STANDARD
                    .decode(frame["value"]["data"].as_str().unwrap())
                    .unwrap(),
            );
            assert!(bytes.len() <= 1024, "unexpected fixture shell output");
        }
    }
    let text = String::from_utf8(bytes).unwrap();
    let pids: Vec<libc::pid_t> = text
        .trim()
        .strip_prefix("owned:")
        .unwrap()
        .split_whitespace()
        .map(|pid| pid.parse().unwrap())
        .collect();
    assert_eq!(pids.len(), 2);
    assert!(pids.iter().all(|pid| *pid > 1));
    // Only the exact Child handle is terminated. Signal 0 merely checks
    // whether the two process identities printed by our fixture still exist.
    fixture.child.kill().unwrap();
    assert!(!fixture.wait().success());
    let deadline = Instant::now() + Duration::from_secs(3);
    while pids.iter().any(|pid| unsafe { libc::kill(*pid, 0) } == 0) {
        assert!(
            Instant::now() < deadline,
            "owned shell group survived manager loss"
        );
        thread::sleep(Duration::from_millis(10));
    }
}
