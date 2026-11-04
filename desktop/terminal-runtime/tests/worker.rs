#![cfg(unix)]

use serde_json::{json, Value};
use std::fs::File;
use std::io::{BufRead, BufReader, Read, Write};
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd};
use std::os::unix::process::CommandExt;
use std::process::{Child, Command, ExitStatus, Stdio};
use std::thread;
use std::time::{Duration, Instant};

const TIMEOUT: Duration = Duration::from_secs(5);

fn pipe() -> (OwnedFd, OwnedFd) {
    let mut pair = [-1; 2];
    // SAFETY: pipe writes to both entries on success.
    assert_eq!(unsafe { libc::pipe(pair.as_mut_ptr()) }, 0);
    // SAFETY: both returned descriptors are newly owned by the test.
    let pair = unsafe { (OwnedFd::from_raw_fd(pair[0]), OwnedFd::from_raw_fd(pair[1])) };
    for end in [&pair.0, &pair.1] {
        // SAFETY: setting close-on-exec on an owned descriptor is valid.
        assert_eq!(
            unsafe { libc::fcntl(end.as_raw_fd(), libc::F_SETFD, libc::FD_CLOEXEC) },
            0
        );
    }
    pair
}

fn high_fd(fd: &OwnedFd) -> OwnedFd {
    // SAFETY: duplicate an owned descriptor so dup2 cannot collide with 3/4.
    let duplicate = unsafe { libc::fcntl(fd.as_raw_fd(), libc::F_DUPFD_CLOEXEC, 10) };
    assert!(duplicate >= 10);
    // SAFETY: fcntl returned a new owned descriptor.
    unsafe { OwnedFd::from_raw_fd(duplicate) }
}

struct Worker {
    child: Child,
    control: Option<File>,
    replies: BufReader<File>,
}

impl Worker {
    fn spawn() -> Self {
        let (command_read, command_write) = pipe();
        let (reply_read, reply_write) = pipe();
        let mut command = Command::new(env!("CARGO_BIN_EXE_reasonix-terminal-runtime"));
        command.env("PATH_INHERITED_TEST", "must-not-inherit");
        let reader = high_fd(&command_read);
        let writer = high_fd(&reply_write);
        // SAFETY: the child callback only uses dup2 on preopened descriptors.
        unsafe {
            command.pre_exec(move || {
                if libc::dup2(reader.as_raw_fd(), 3) < 0 || libc::dup2(writer.as_raw_fd(), 4) < 0 {
                    return Err(std::io::Error::last_os_error());
                }
                Ok(())
            });
        }
        let child = command
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::null())
            .spawn()
            .unwrap();
        Self {
            child,
            control: Some(File::from(command_write)),
            replies: BufReader::new(File::from(reply_read)),
        }
    }

    fn send(&mut self, command: Value) {
        let pipe = self.control.as_mut().unwrap();
        writeln!(pipe, "{command}").unwrap();
    }

    fn reply(&mut self) -> Value {
        wait_readable(&self.replies);
        let mut line = String::new();
        assert_ne!(
            self.replies.read_line(&mut line).unwrap(),
            0,
            "worker closed its control reply pipe"
        );
        serde_json::from_str(&line).unwrap()
    }

    fn start(&mut self, script: &str) -> libc::pid_t {
        self.send(start_request("/bin/sh", script));
        let ready = self.reply();
        assert_eq!(ready["kind"], "ready");
        assert_eq!(ready["ok"], true);
        ready["pid"].as_i64().unwrap().try_into().unwrap()
    }

    fn wait(&mut self) -> ExitStatus {
        let started = Instant::now();
        loop {
            if let Some(status) = self.child.try_wait().unwrap() {
                return status;
            }
            assert!(started.elapsed() < TIMEOUT, "worker did not exit");
            thread::sleep(Duration::from_millis(5));
        }
    }
}

impl Drop for Worker {
    fn drop(&mut self) {
        self.control.take();
        let deadline = Instant::now() + Duration::from_secs(2);
        while Instant::now() < deadline {
            if self.child.try_wait().ok().flatten().is_some() {
                return;
            }
            thread::sleep(Duration::from_millis(5));
        }
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

fn wait_readable<T: AsRawFd + Read>(reader: &BufReader<T>) {
    if !reader.buffer().is_empty() {
        return;
    }
    let mut pollfd = libc::pollfd {
        fd: reader.get_ref().as_raw_fd(),
        events: libc::POLLIN,
        revents: 0,
    };
    // SAFETY: pollfd is a single initialized descriptor.
    assert!(
        unsafe { libc::poll(&mut pollfd, 1, TIMEOUT.as_millis() as i32) } > 0,
        "worker response timed out"
    );
}

fn start_request(path: &str, script: &str) -> Value {
    json!({"op":"start","path":path,"args":["-c",script],"dir":"/tmp",
        "env":["TERM=xterm-256color","WORKER_TEST=explicit"],"columns":80,"rows":24})
}

fn assert_reaped(pid: libc::pid_t) {
    assert!(pid > 0);
    // SAFETY: signal 0 probes existence without delivering a signal.
    assert_eq!(
        unsafe { libc::kill(pid, 0) },
        -1,
        "worker did not reap its shell"
    );
    assert_eq!(
        std::io::Error::last_os_error().raw_os_error(),
        Some(libc::ESRCH)
    );
}

#[test]
fn tty_input_resize_output_and_exit() {
    let mut worker = Worker::spawn();
    let pid = worker.start(concat!(
        "[ -t 0 ] && [ -t 1 ] && [ -t 2 ] && [ -z \"${PATH_INHERITED_TEST:-}\" ] || exit 91; ",
        "[ \"$WORKER_TEST\" = explicit ] || exit 92; stty -echo; ",
        "IFS= read -r line; printf '\\033[31m%s\\033[0m\\n' \"$line\"; stty size; exit 17"
    ));
    worker.send(json!({"op":"resize","id":41,"columns":-1,"rows":30}));
    assert_eq!(worker.reply(), json!({"kind":"resize","id":41,"ok":false}));
    worker.send(json!({"op":"resize","id":42,"columns":102,"rows":34}));
    assert_eq!(worker.reply(), json!({"kind":"resize","id":42,"ok":true}));
    worker
        .child
        .stdin
        .as_mut()
        .unwrap()
        .write_all("PTY 中文\n".as_bytes())
        .unwrap();
    assert_eq!(worker.reply(), json!({"kind":"exit","code":17}));
    let mut output = Vec::new();
    worker
        .child
        .stdout
        .take()
        .unwrap()
        .read_to_end(&mut output)
        .unwrap();
    let output = String::from_utf8(output).unwrap();
    assert!(output.contains("\x1b[31mPTY 中文\x1b[0m"), "{output:?}");
    assert!(output.contains("34 102"), "{output:?}");
    assert!(worker.wait().success());
    assert_reaped(pid);
}

#[test]
fn closing_control_reaps_shell_while_stdout_is_backpressured() {
    let mut worker = Worker::spawn();
    let pid = worker.start("printf 'flood\\n'; exec /usr/bin/yes");
    let mut output = BufReader::new(worker.child.stdout.take().unwrap());
    wait_readable(&output);
    let mut marker = String::new();
    output.read_line(&mut marker).unwrap();
    assert_eq!(marker.trim(), "flood");
    // Leave stdout open and unread while the shell fills both pipes.
    thread::sleep(Duration::from_millis(80));
    worker.control.take();
    assert_eq!(worker.reply(), json!({"kind":"exit","code":-1}));
    assert!(worker.wait().success());
    assert_reaped(pid);
}

#[test]
fn broken_stdout_fails_and_reaps_shell() {
    let mut worker = Worker::spawn();
    let pid = worker.start("exec /usr/bin/yes");
    drop(worker.child.stdout.take());
    assert!(!worker.wait().success());
    assert_reaped(pid);
}

#[test]
fn missing_executable_reports_failed_start() {
    let mut worker = Worker::spawn();
    worker.send(start_request("/dev/null/nonexistent", "exit 0"));
    assert_eq!(worker.reply(), json!({"kind":"ready","ok":false}));
    assert!(!worker.wait().success());
}
