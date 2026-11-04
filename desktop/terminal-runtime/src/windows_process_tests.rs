use super::*;
use std::fs;
use std::io::{BufRead, BufReader, Write as _};
use std::os::windows::process::CommandExt;
use std::path::PathBuf;
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicUsize, Ordering as AtomicOrdering};
use windows_sys::Win32::System::Console::{
    GetConsoleMode, GetConsoleScreenBufferInfo, GetStdHandle, SetConsoleMode,
    CONSOLE_SCREEN_BUFFER_INFO, ENABLE_ECHO_INPUT, ENABLE_PROCESSED_OUTPUT,
    ENABLE_VIRTUAL_TERMINAL_PROCESSING, STD_INPUT_HANDLE, STD_OUTPUT_HANDLE,
};
use windows_sys::Win32::System::Threading::{
    ExitProcess, GetProcessId, OpenProcess, DETACHED_PROCESS,
};

const FIXTURE: &str = "REASONIX_CONPTY_FIXTURE";
const READY: &str = "PTY_READY:";
const ARGUMENT: &str = r#"space "quote" tail\"#;
const EXIT: u32 = 0xf123_4567;
const WAIT: Duration = Duration::from_secs(8);

fn exact(test: &str) -> String {
    format!("windows_process::tests::{test}")
}

fn fixture_command(test: &str) -> Command {
    let mut command = Command::new(std::env::current_exe().unwrap());
    command.args(["--exact", &exact(test), "--ignored", "--nocapture"]);
    command
}

struct Temporary(PathBuf);

impl Temporary {
    fn new() -> Self {
        let mut bytes = [0; 16];
        random_bytes(&mut bytes).unwrap();
        let name = bytes
            .iter()
            .fold("reasonix ConPTY ".to_string(), |mut name, byte| {
                write!(name, "{byte:02x}").unwrap();
                name
            });
        let path = std::env::temp_dir().join(name);
        fs::create_dir(&path).unwrap();
        Self(path)
    }
}

impl Drop for Temporary {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}

fn spec(mode: &str, cwd: &Path) -> Spec {
    let command = fixture_command("console_child");
    Spec {
        path: command.get_program().to_str().unwrap().into(),
        args: command
            .get_args()
            .map(|arg| arg.to_str().unwrap().to_owned())
            .collect(),
        dir: cwd.to_str().unwrap().into(),
        env: vec![
            format!("SystemRoot={}", std::env::var("SystemRoot").unwrap()),
            format!("{FIXTURE}={mode}"),
            "PROBE_EXPLICIT=wrong".into(),
            "probe_explicit=汉字".into(),
            format!("PROBE_ARG={ARGUMENT}"),
            "=C:=C:\\".into(),
        ],
        columns: 80,
        rows: 24,
    }
}

fn marker(bytes: &[u8], prefix: &str) -> Option<u32> {
    let start = bytes
        .windows(prefix.len())
        .position(|window| window == prefix.as_bytes())?
        + prefix.len();
    let bytes = &bytes[start..];
    let end = bytes.iter().position(|byte| !byte.is_ascii_digit())?;
    std::str::from_utf8(&bytes[..end]).ok()?.parse().ok()
}

fn reader(
    process: Arc<WindowsProcess>,
    keep_reading: bool,
) -> (mpsc::Receiver<u32>, mpsc::Receiver<Vec<u8>>) {
    let (ready_tx, ready_rx) = mpsc::sync_channel(1);
    let (out_tx, out_rx) = mpsc::sync_channel(1);
    thread::spawn(move || {
        let mut chunk = [0; 4096];
        let mut output = Vec::new();
        let mut ready = false;
        loop {
            let count = process.read(&mut chunk).unwrap();
            if count == 0 {
                break;
            }
            output.extend_from_slice(&chunk[..count]);
            assert!(output.len() <= 128 << 10);
            if !ready {
                if let Some(pid) = marker(&output, READY) {
                    ready = true;
                    let _ = ready_tx.send(pid);
                    if !keep_reading {
                        break;
                    }
                }
            }
        }
        let _ = out_tx.send(output);
    });
    (ready_rx, out_rx)
}

struct Cleanup(Arc<WindowsProcess>);

impl Drop for Cleanup {
    fn drop(&mut self) {
        let _ = self.0.close();
    }
}

fn owned_process(pid: u32) -> OwnedHandle {
    const SYNCHRONIZE: u32 = 0x0010_0000;
    let handle = unsafe { owned(OpenProcess(SYNCHRONIZE, 0, pid)) }.unwrap();
    assert_eq!(
        unsafe { WaitForSingleObject(handle.as_raw_handle(), 0) },
        WAIT_TIMEOUT
    );
    handle
}

fn assert_gone(process: &OwnedHandle) {
    assert_eq!(
        unsafe { WaitForSingleObject(process.as_raw_handle(), WAIT.as_millis() as u32) },
        WAIT_OBJECT_0
    );
}

#[test]
fn windows_command_and_environment() {
    let mut command = Vec::new();
    append_argument(ARGUMENT, &mut command).unwrap();
    assert_eq!(
        String::from_utf16(&command).unwrap(),
        r#""space \"quote\" tail\\""#
    );
    command.clear();
    append_argument("/D", &mut command).unwrap();
    assert_eq!(String::from_utf16(&command).unwrap(), "/D");
    let entries = ["z=first", "Path=first", "=C:=C:\\test", "PATH=last", "A=值"];
    let entries = entries.map(str::to_string);
    assert_eq!(
        environment_block(&entries).unwrap(),
        "=C:=C:\\test\0A=值\0PATH=last\0z=first\0\0"
            .encode_utf16()
            .collect::<Vec<_>>()
    );
    assert_eq!(environment_block(&[]).unwrap(), [0, 0]);
    assert!(environment_block(&["=value".into()]).is_err());
}

#[test]
#[ignore = "requires a native Windows console; invoked by parent tests"]
fn console_child() {
    let mode = std::env::var(FIXTURE).expect("owned fixture mode");
    assert_eq!(std::env::var("PROBE_EXPLICIT").unwrap(), "汉字");
    assert_eq!(std::env::var("PROBE_ARG").unwrap(), ARGUMENT);
    assert!(std::env::current_dir()
        .unwrap()
        .file_name()
        .unwrap()
        .to_string_lossy()
        .starts_with("reasonix ConPTY "));
    let input = unsafe { GetStdHandle(STD_INPUT_HANDLE) };
    let output = unsafe { GetStdHandle(STD_OUTPUT_HANDLE) };
    let (mut input_mode, mut output_mode) = (0, 0);
    unsafe {
        win(GetConsoleMode(input, &mut input_mode)).unwrap();
        win(GetConsoleMode(output, &mut output_mode)).unwrap();
        win(SetConsoleMode(input, input_mode & !ENABLE_ECHO_INPUT)).unwrap();
        win(SetConsoleMode(
            output,
            output_mode | ENABLE_PROCESSED_OUTPUT | ENABLE_VIRTUAL_TERMINAL_PROCESSING,
        ))
        .unwrap();
    }
    // This child does not attach to the pseudoconsole, so closing ConPTY
    // alone cannot pass the process-tree cleanup check.
    let descendant = OwnedChild(
        fixture_command("detached_child")
            .creation_flags(DETACHED_PROCESS)
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .unwrap(),
    );
    println!("{READY}{}", descendant.0.id());
    io::stdout().flush().unwrap();
    match mode.as_str() {
        "interactive" => {
            let mut input = String::new();
            io::stdin().read_line(&mut input).unwrap();
            assert_eq!(input.trim_end(), "terminal 汉字");
            let mut buffer = CONSOLE_SCREEN_BUFFER_INFO::default();
            unsafe { win(GetConsoleScreenBufferInfo(output, &mut buffer)).unwrap() };
            assert_eq!(buffer.srWindow.Right - buffer.srWindow.Left + 1, 103);
            assert_eq!(buffer.srWindow.Bottom - buffer.srWindow.Top + 1, 37);
            println!("\x1b[31mPTY_FINAL:terminal 汉字\x1b[0m");
            io::stdout().flush().unwrap();
            unsafe { ExitProcess(EXIT) };
        }
        "flood" => {
            let line = [b'x'; 4096];
            let mut output = io::stdout().lock();
            loop {
                output.write_all(&line).unwrap();
                output.write_all(b"\n").unwrap();
                output.flush().unwrap();
            }
        }
        "idle" => thread::sleep(Duration::from_secs(60)),
        _ => panic!("unexpected fixture mode"),
    }
}

#[test]
#[ignore = "owned detached fixture"]
fn detached_child() {
    thread::sleep(Duration::from_secs(60));
}

#[test]
fn real_conpty_preserves_tail_and_full_status() {
    let cwd = Temporary::new();
    let process = Arc::new(WindowsProcess::start(spec("interactive", &cwd.0)).unwrap());
    let _cleanup = Cleanup(Arc::clone(&process));
    let (ready, output) = reader(Arc::clone(&process), true);
    let descendant = owned_process(ready.recv_timeout(WAIT).unwrap());
    process.resize(103, 37).unwrap();
    let input = "terminal 汉字\r".as_bytes();
    assert_eq!(process.write(input).unwrap(), input.len());
    let (wait_tx, wait_rx) = mpsc::sync_channel(1);
    let waiter = Arc::clone(&process);
    thread::spawn(move || {
        let _ = wait_tx.send(waiter.wait());
    });
    assert_eq!(
        wait_rx.recv_timeout(WAIT).unwrap().unwrap(),
        i64::from(EXIT)
    );
    let bytes = output.recv_timeout(WAIT).unwrap();
    let output = String::from_utf8_lossy(&bytes);
    assert!(output.contains("PTY_FINAL:terminal 汉字"), "{output:?}");
    assert!(output.contains("\x1b[31m"), "{output:?}");
    assert_gone(&descendant);
    process.close().unwrap();
    process.close().unwrap();
}

#[test]
fn real_conpty_close_releases_blocked_input_and_output() {
    let cwd = Temporary::new();
    let process = Arc::new(WindowsProcess::start(spec("flood", &cwd.0)).unwrap());
    let _cleanup = Cleanup(Arc::clone(&process));
    let (ready, output) = reader(Arc::clone(&process), false);
    let descendant = owned_process(ready.recv_timeout(WAIT).unwrap());
    let _ = output.recv_timeout(WAIT).unwrap();
    // No reader remains. Fill ConHost's output pipe while input is also
    // offered faster than the fixture can consume it.
    let (write_tx, write_rx) = mpsc::sync_channel(1);
    let writer = Arc::clone(&process);
    let started = Arc::new(AtomicUsize::new(0));
    let writer_started = Arc::clone(&started);
    thread::spawn(move || {
        let chunk = [b'x'; PIPE_BYTES as usize];
        loop {
            writer_started.fetch_add(1, AtomicOrdering::SeqCst);
            if let Err(error) = writer.write(&chunk) {
                let _ = write_tx.send(error);
                break;
            }
        }
    });
    let deadline = Instant::now() + WAIT;
    loop {
        let pending = started.load(AtomicOrdering::SeqCst);
        assert!(matches!(
            write_rx.recv_timeout(Duration::from_millis(100)),
            Err(mpsc::RecvTimeoutError::Timeout)
        ));
        if pending != 0 && started.load(AtomicOrdering::SeqCst) == pending {
            break;
        }
        assert!(
            Instant::now() < deadline,
            "input never became backpressured"
        );
    }
    process.close().unwrap();
    write_rx.recv_timeout(WAIT).unwrap();
    assert_eq!(process.wait().unwrap(), i64::from(TERMINATED));
    assert_gone(&descendant);

    // An output reader with no more available data can be cancelled as well.
    let process = Arc::new(WindowsProcess::start(spec("idle", &cwd.0)).unwrap());
    let _cleanup = Cleanup(Arc::clone(&process));
    let (ready, output) = reader(Arc::clone(&process), true);
    let descendant = owned_process(ready.recv_timeout(WAIT).unwrap());
    assert!(matches!(
        output.recv_timeout(Duration::from_millis(100)),
        Err(mpsc::RecvTimeoutError::Timeout)
    ));
    process.close().unwrap();
    let _ = output.recv_timeout(WAIT).unwrap();
    assert_gone(&descendant);
}

struct OwnedChild(Child);

impl Drop for OwnedChild {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

#[test]
#[ignore = "owned manager-loss fixture"]
fn conpty_owner() {
    let cwd = PathBuf::from(std::env::var(FIXTURE).unwrap());
    let process = Arc::new(WindowsProcess::start(spec("idle", &cwd)).unwrap());
    let (ready, _) = reader(Arc::clone(&process), false);
    let descendant = ready.recv_timeout(WAIT).unwrap();
    let shell = unsafe { GetProcessId(process.process.as_raw_handle()) };
    println!("PTY_OWNER:{shell}:{descendant}:");
    io::stdout().flush().unwrap();
    thread::sleep(Duration::from_secs(60));
}

#[test]
fn real_conpty_owner_loss_reaps_detached_job_members() {
    let cwd = Temporary::new();
    let mut owner = OwnedChild(
        fixture_command("conpty_owner")
            .env(FIXTURE, &cwd.0)
            .stdout(Stdio::piped())
            .spawn()
            .unwrap(),
    );
    let pipe = owner.0.stdout.take().unwrap();
    let (ready_tx, ready_rx) = mpsc::sync_channel(1);
    thread::spawn(move || {
        for line in BufReader::new(pipe).lines().map_while(Result::ok) {
            if let Some((_, ids)) = line.split_once("PTY_OWNER:") {
                let ids = ids
                    .split(':')
                    .take(2)
                    .map(|pid| pid.parse::<u32>().unwrap())
                    .collect::<Vec<_>>();
                let _ = ready_tx.send(ids);
                return;
            }
        }
    });
    let handles: Vec<_> = ready_rx
        .recv_timeout(WAIT)
        .unwrap()
        .into_iter()
        .map(owned_process)
        .collect();
    assert_eq!(handles.len(), 2);
    owner.0.kill().unwrap();
    owner.0.wait().unwrap();
    for handle in handles {
        assert_gone(&handle);
    }
}
