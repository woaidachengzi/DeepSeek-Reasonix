#![cfg(windows)]

use hmac::{Hmac, Mac};
use serde_json::{json, Value};
use sha2::Sha256;
use std::{
    io::{self, BufRead, BufReader, Read, Write},
    net::{Ipv4Addr, SocketAddr, TcpStream},
    path::PathBuf,
    process::{Child, ChildStdin, Command, ExitStatus, Stdio},
    sync::mpsc::{self, Receiver},
    thread,
    time::{Duration, Instant},
};

const WAIT: Duration = Duration::from_secs(5);

fn worker() -> Child {
    let executable = std::env::var_os("REASONIX_TERMINAL_RUNTIME_TEST_BIN")
        .map(PathBuf::from)
        .unwrap_or_else(|| PathBuf::from(env!("CARGO_BIN_EXE_reasonix-terminal-runtime")));
    assert!(
        executable.is_absolute(),
        "worker fixture must use an absolute executable path"
    );
    Command::new(executable)
        .arg("--manager-direct-tcp")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn()
        .unwrap()
}

struct Fixture {
    child: Child,
    control: Option<ChildStdin>,
    responses: Receiver<Value>,
    next: u64,
    endpoint: SocketAddr,
}

impl Fixture {
    fn start() -> Self {
        let mut child = worker();
        let control = child.stdin.take();
        let output = child.stdout.take().unwrap();
        let (sender, responses) = mpsc::sync_channel(1);
        thread::spawn(move || {
            for line in BufReader::new(output).lines() {
                let frame: Value = serde_json::from_str(&line.unwrap()).unwrap();
                assert_eq!(frame["type"], "response");
                if sender.send(frame).is_err() {
                    break;
                }
            }
        });
        let mut fixture = Self {
            child,
            control,
            responses,
            next: 1,
            endpoint: (Ipv4Addr::LOCALHOST, 0).into(),
        };
        let endpoint = fixture.command(json!({"op":"endpoint"}));
        assert_eq!(endpoint["ok"], true);
        fixture.endpoint = endpoint["value"]["address"]
            .as_str()
            .unwrap()
            .parse()
            .unwrap();
        assert_eq!(fixture.endpoint.ip(), Ipv4Addr::LOCALHOST);
        assert_ne!(fixture.endpoint.port(), 0);
        fixture
    }

    fn command(&mut self, mut frame: Value) -> Value {
        let id = self.next;
        self.next += 1;
        frame["id"] = json!(id);
        writeln!(self.control.as_mut().unwrap(), "{frame}").unwrap();
        let response = self.responses.recv_timeout(WAIT).expect("control response");
        assert_eq!(response["id"], id);
        response
    }
}

impl Drop for Fixture {
    fn drop(&mut self) {
        self.control.take();
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

fn wait(child: &mut Child) -> ExitStatus {
    let deadline = Instant::now() + WAIT;
    loop {
        if let Some(status) = child.try_wait().unwrap() {
            return status;
        }
        if Instant::now() >= deadline {
            let _ = child.kill();
            let _ = child.wait();
            panic!("terminal worker failed to stop");
        }
        thread::sleep(Duration::from_millis(10));
    }
}

fn connect(endpoint: SocketAddr) -> BufReader<TcpStream> {
    let socket = TcpStream::connect_timeout(&endpoint, WAIT).unwrap();
    socket.set_read_timeout(Some(WAIT)).unwrap();
    socket.set_write_timeout(Some(WAIT)).unwrap();
    BufReader::new(socket)
}

fn receive(socket: &mut BufReader<TcpStream>) -> Value {
    let mut line = String::new();
    assert_ne!(socket.read_line(&mut line).unwrap(), 0, "missing TCP frame");
    serde_json::from_str(&line).unwrap()
}

fn closed(socket: &mut BufReader<TcpStream>) {
    match socket.read(&mut [0]) {
        Ok(0) => {}
        Err(error) if error.kind() == io::ErrorKind::ConnectionReset => {}
        result => panic!("expected closed TCP connection, got {result:?}"),
    }
}

fn send(socket: &mut BufReader<TcpStream>, frame: Value) {
    writeln!(socket.get_mut(), "{frame}").unwrap();
}

fn mac(token: &str, side: &str, epoch: u64, client: &str, server: &str) -> String {
    let mut mac = Hmac::<Sha256>::new_from_slice(token.as_bytes()).unwrap();
    mac.update(format!("reasonix-terminal-v1|{side}|{epoch}|{client}|{server}").as_bytes());
    format!("{:x}", mac.finalize().into_bytes())
}

fn begin(endpoint: SocketAddr, token: &str, epoch: u64) -> (BufReader<TcpStream>, String, String) {
    let client = "f".repeat(64);
    let mut socket = connect(endpoint);
    send(
        &mut socket,
        json!({"type":"hello","epoch":epoch,"nonce":client}),
    );
    let proof = receive(&mut socket);
    assert_eq!(proof["type"], "proof");
    let server = proof["nonce"].as_str().unwrap().to_owned();
    assert_eq!(server.len(), 64);
    assert!(server
        .bytes()
        .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte)));
    assert_eq!(proof["mac"], mac(token, "server", epoch, &client, &server));
    let client_mac = mac(token, "client", epoch, &client, &server);
    (socket, server, client_mac)
}

#[test]
fn tcp_authenticates_each_connection_and_fences_pending_proof() {
    let mut fixture = Fixture::start();
    let token = "a".repeat(64);
    let next_token = "b".repeat(64);
    assert_eq!(
        fixture.command(json!({"op":"grant","epoch":1,"token":token}))["ok"],
        true
    );

    let mut raw = connect(fixture.endpoint);
    send(
        &mut raw,
        json!({"id":1,"op":"list","epoch":1,"token":token}),
    );
    closed(&mut raw);

    let (mut subscriber, nonce, proof) = begin(fixture.endpoint, &token, 1);
    send(
        &mut subscriber,
        json!({"id":1,"op":"subscribe","epoch":1,"token":proof}),
    );
    assert_eq!(receive(&mut subscriber)["ok"], true);

    let (mut replay, next_nonce, _) = begin(fixture.endpoint, &token, 1);
    assert_ne!(nonce, next_nonce);
    send(
        &mut replay,
        json!({"id":1,"op":"list","epoch":1,"token":proof}),
    );
    closed(&mut replay);

    let (mut pending, _, pending_proof) = begin(fixture.endpoint, &token, 1);
    assert_eq!(
        fixture.command(json!({"op":"revoke","epoch":1}))["ok"],
        true
    );
    closed(&mut subscriber);
    assert_eq!(
        fixture.command(json!({"op":"grant","epoch":2,"token":next_token}))["ok"],
        true
    );
    send(
        &mut pending,
        json!({"id":1,"op":"list","epoch":1,"token":pending_proof}),
    );
    assert_eq!(receive(&mut pending)["error"], "unavailable");

    let (mut active, _, active_proof) = begin(fixture.endpoint, &next_token, 2);
    send(
        &mut active,
        json!({"id":1,"op":"subscribe","epoch":2,"token":active_proof}),
    );
    assert_eq!(receive(&mut active)["ok"], true);
    fixture.control.take();
    closed(&mut active);
    assert!(wait(&mut fixture.child).success());
}

#[test]
fn broken_control_output_stops_worker_even_while_owner_input_is_open() {
    let mut child = worker();
    let mut control = child.stdin.take().unwrap();
    drop(child.stdout.take());
    writeln!(control, r#"{{"id":1,"op":"endpoint"}}"#).unwrap();
    assert!(!wait(&mut child).success());
    drop(control);
}
