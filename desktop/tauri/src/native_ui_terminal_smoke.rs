//! Opt-in packaged WebView -> registered IPC -> native bridge -> PTY acceptance.
//! DOM InputEvent exercises xterm's input handler, not a physical keyboard or
//! clipboard. Only fresh runner-owned profiles and working directories are used.
use crate::bridge::{BridgeSupervisor, OpenSessionRequest, RenameSessionRequest, SessionRequest};
use crate::terminal::{TargetRequest, WorkspaceRequest};
use base64::{engine::general_purpose::STANDARD, Engine};
use std::{
    path::Path,
    time::{Duration, Instant},
};
use tauri::{AppHandle, Manager};

const FIRST: &str = "terminal-ui-first";
const SECOND: &str = "terminal-ui-second";

#[cfg(any(target_os = "linux", target_os = "windows"))]
pub(crate) struct PortableFixture {
    root: std::path::PathBuf,
    core: std::path::PathBuf,
    backend: &'static str,
}

#[cfg(any(target_os = "linux", target_os = "windows"))]
impl PortableFixture {
    pub(crate) fn prepare(app: &AppHandle) -> Result<Option<Self>, String> {
        let Some(root) = std::env::var_os("REASONIX_TAURI_TERMINAL_SMOKE_ROOT") else {
            return Ok(None);
        };
        let root = std::path::PathBuf::from(root);
        if app.config().identifier != "io.reasonix.desktop.terminal-pilot" || !root.is_absolute() {
            return Err(
                "terminal smoke requires the isolated pilot identity and an absolute directory"
                    .into(),
            );
        }
        let root = root
            .canonicalize()
            .map_err(|_| "terminal smoke directory unavailable")?;
        let marker = root.join("reasonix-terminal-smoke-owned");
        const OWNERSHIP_MARKER: &[u8] = b"reasonix-terminal-smoke-v1\n";
        let marker_type = std::fs::symlink_metadata(&marker)
            .map_err(|_| "terminal smoke ownership marker missing")?;
        if !marker_type.is_file()
            || marker_type.len() != OWNERSHIP_MARKER.len() as u64
            || std::fs::read(&marker).ok().as_deref() != Some(OWNERSHIP_MARKER)
        {
            return Err("terminal smoke ownership marker is invalid".into());
        }
        let app_data = app
            .path()
            .app_data_dir()
            .map_err(|_| "terminal smoke application data unavailable")?;
        // The runner creates the app data directory first so a symlink or an
        // unexpected platform default cannot silently select a real profile.
        let app_data = app_data
            .canonicalize()
            .map_err(|_| "terminal smoke application data missing")?;
        let core = std::env::var_os("REASONIX_HOME")
            .ok_or("terminal smoke requires an explicit Reasonix home")
            .and_then(|path| {
                std::path::PathBuf::from(path)
                    .canonicalize()
                    .map_err(|_| "terminal smoke home missing")
            })?;
        if !app_data.starts_with(&root) || core == root || !core.starts_with(&root) {
            return Err("terminal smoke application data or profile escaped the fixture".into());
        }
        let webview = root.join("webview");
        if std::fs::symlink_metadata(&webview).is_ok() {
            return Err("terminal smoke requires a fresh WebView data directory".into());
        }
        if [
            "reasonix-native-integrated-terminal-result.json",
            "reasonix-native-integrated-terminal-error.txt",
        ]
        .into_iter()
        .any(|name| std::fs::symlink_metadata(root.join(name)).is_ok())
        {
            return Err("terminal smoke receipt already exists".into());
        }
        let backend = match std::env::var("REASONIX_DESKTOP_TERMINAL_BACKEND").as_deref() {
            Ok("rust-direct") => "rust-direct",
            Ok("go" | "") | Err(std::env::VarError::NotPresent) => "go",
            _ => return Err("terminal smoke requires Go or Rust direct".into()),
        };
        Ok(Some(Self {
            root,
            core,
            backend,
        }))
    }

    pub(crate) fn webview_directory(&self) -> std::path::PathBuf {
        self.root.join("webview")
    }

    pub(crate) fn start_if_requested(app: &AppHandle) {
        let Some(fixture) = app.try_state::<Self>() else {
            return;
        };
        let root = fixture.root.clone();
        let core = fixture.core.clone();
        let app = app.clone();
        std::thread::spawn(move || {
            let active = app.state::<crate::PreviewProfile>().home().canonicalize();
            let result = if active.ok().as_ref() == Some(&core) {
                run(&app, &root)
            } else {
                Err("terminal smoke active profile differs from the owned fixture".into())
            };
            if let Err(error) = result {
                let _ = std::fs::write(
                    root.join("reasonix-native-integrated-terminal-error.txt"),
                    error,
                );
                app.exit(2);
            } else {
                app.exit(0);
            }
        });
    }
}

#[cfg(target_os = "macos")]
use crate::native_edit_smoke::{evaluate, focus};

#[cfg(any(target_os = "linux", target_os = "windows"))]
fn evaluate(app: &AppHandle, script: String) -> Result<bool, String> {
    let window = app
        .get_webview_window("main")
        .ok_or("main WebView is missing")?;
    let (send, receive) = std::sync::mpsc::sync_channel(1);
    window
        .eval_with_callback(script, move |raw| {
            let response = serde_json::from_str::<String>(&raw).ok();
            let outcome = match response.as_deref() {
                Some("edit-ok") => Ok(true),
                Some("edit-pending") => Ok(false),
                _ => Err("WebView returned an invalid terminal receipt".into()),
            };
            let _ = send.try_send(outcome);
        })
        .map_err(|_| "schedule terminal WebView evaluation")?;
    match receive.recv_timeout(Duration::from_secs(5)) {
        Ok(result) => result,
        // Wry queues the script without its callback until WebKit commits the
        // page. Read-only checks can keep polling. UI actions still fail on
        // a missing receipt and are never retried.
        #[cfg(target_os = "linux")]
        Err(std::sync::mpsc::RecvTimeoutError::Disconnected) => Ok(false),
        Err(_) => Err("terminal WebView evaluation timed out".into()),
    }
}

#[cfg(any(target_os = "linux", target_os = "windows"))]
fn focus(app: &AppHandle) -> Result<(), String> {
    let window = app
        .get_webview_window("main")
        .ok_or("main WebView is missing")?;
    window
        .show()
        .and_then(|()| window.set_focus())
        .map_err(|_| "focus terminal fixture window".into())
}

fn record(app: &AppHandle, stage: &'static str) -> Result<(), String> {
    #[cfg(target_os = "macos")]
    crate::native_window_smoke::record(app, stage)?;
    #[cfg(not(target_os = "macos"))]
    let _ = (app, stage);
    Ok(())
}

fn trusted_page(app: &AppHandle) -> Result<(), String> {
    #[cfg(target_os = "macos")]
    let origin = "location.protocol === 'reasonix-preview:'";
    #[cfg(target_os = "linux")]
    let origin = "location.protocol === 'tauri:' && location.host === 'localhost'";
    #[cfg(target_os = "windows")]
    let origin =
        "['http:', 'https:'].includes(location.protocol) && location.host === 'tauri.localhost'";
    check(app, &format!("({origin}) && document.querySelector('.tauri-shell') && document.querySelector('.tauri-sidebar__new')?.disabled === false"), "trusted initialized app")
}

fn check(app: &AppHandle, expression: &str, stage: &str) -> Result<(), String> {
    let script = format!("(() => {{try {{return ({expression}) ? 'edit-ok' : 'edit-pending'}} catch {{return 'edit-pending'}}}})()");
    let deadline = Instant::now() + Duration::from_secs(10);
    loop {
        if evaluate(app, script.clone())? {
            return Ok(());
        }
        if Instant::now() >= deadline {
            return Err(format!("terminal UI did not settle: {stage}"));
        }
        std::thread::sleep(Duration::from_millis(25));
    }
}
fn act(app: &AppHandle, script: &str) -> Result<(), String> {
    if evaluate(
        app,
        format!(
            "(() => {{ try {{ {script}; return 'edit-ok'; }} catch {{return 'edit-pending'}} }})()"
        ),
    )? {
        Ok(())
    } else {
        Err("terminal UI action failed".into())
    }
}
fn click(app: &AppHandle, selector: &str) -> Result<(), String> {
    act(
        app,
        &format!(
            "document.querySelector({}).click()",
            serde_json::to_string(selector).unwrap()
        ),
    )
}
fn select(app: &AppHandle, title: &str) -> Result<(), String> {
    let title = serde_json::to_string(title).map_err(|_| "encode terminal session title")?;
    act(app, &format!("[...document.querySelectorAll('.tauri-sidebar__session')].find(node => node.textContent.trim() === {title}).click()"))?;
    check(app, &format!("document.querySelector('.tauri-topbar__title strong')?.textContent.trim() === {title} && document.querySelector('[aria-label=\"切换终端面板\"]')?.disabled === false"), "active owned conversation")
}
fn new_terminal(app: &AppHandle, session_id: &str) -> Result<String, String> {
    click(app, ".terminal-panel__actions .terminal-icon-button")?;
    check(app, "document.querySelector('.terminal-session__close') && document.querySelector('.xterm-helper-textarea') && document.querySelector('.xterm-screen')?.getBoundingClientRect().height > 0", "created visible xterm")?;
    let response = app
        .state::<BridgeSupervisor>()
        .terminal_client()?
        .workspace(WorkspaceRequest {
            session_id: session_id.into(),
        })?;
    if response.workspace.sessions.len() != 1 || !response.workspace.sessions[0].running {
        return Err("native UI did not create exactly one PTY".into());
    }
    Ok(response.workspace.sessions[0].id.clone())
}
fn input(app: &AppHandle, command: &str) -> Result<(), String> {
    let literal = serde_json::to_string(command).map_err(|_| "encode owned terminal input")?;
    // Uses the production xterm textarea's InputEvent listener. No direct IPC,
    // native client input, model submission or mock is used for this action.
    act(app, &format!("const editor=document.querySelector('.xterm-helper-textarea'); editor.focus(); editor.dispatchEvent(new InputEvent('input', {{data:{literal},inputType:'insertText',bubbles:true,cancelable:true}}))"))
}

fn set_fixture_shell(app: &AppHandle) -> Result<(), String> {
    let shell = if cfg!(target_os = "windows") {
        "cmd"
    } else {
        "sh"
    };
    let literal = serde_json::to_string(shell).map_err(|_| "encode fixture shell")?;
    check(app, &format!("[...document.querySelectorAll('.terminal-shell-select option')].some(option => option.value === {literal})"), "approved terminal fixture shell")?;
    act(app, &format!("const select=document.querySelector('.terminal-shell-select'); const setter=Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype,'value').set; setter.call(select,{literal}); select.dispatchEvent(new Event('change',{{bubbles:true}}))"))
}

#[cfg(unix)]
fn cwd_matches(text: &str, cwd: &Path) -> bool {
    text.contains(&format!("{}\r\n", cwd.display()))
}

#[cfg(windows)]
const WINDOWS_CWD_MARKER: &str = "reasonix-owned-terminal-cwd";

fn colored_marker(text: &str) -> bool {
    #[cfg(unix)]
    return text.contains("\x1b[32m中文-output\x1b[0m");
    #[cfg(windows)]
    text.match_indices("中文-output").any(|(start, _)| {
        let prefix = &text[..start];
        prefix.ends_with("\x1b[32m") || prefix.ends_with("\x1b[38;5;2m")
    })
}

#[cfg(windows)]
fn windows_shell_probe(app: &AppHandle, retained: bool) -> Result<(), String> {
    // EncodedCommand uses UTF-16LE and keeps markers out of cmd's echo. The
    // probe uses cmd's real console and identifies the persistent parent.
    const START: &str = concat!(
        "$ErrorActionPreference='Stop'\n",
        "Write-Output 'owned-powershell:started'\n",
        "$parent=(Get-CimInstance Win32_Process -Filter ('ProcessId='+$PID)).ParentProcessId\n",
        "if ((Get-Process -Id $parent).ProcessName -ne 'cmd') { exit 9 }\n",
    );
    const INITIAL: &str = concat!(
        "if ($Host.UI.RawUI.WindowSize.Width -gt 0) { Write-Output ('owned-terminal:'+$parent) }\n",
        "[Console]::OutputEncoding=[System.Text.UTF8Encoding]::new($false)\n",
        "$color=[Console]::ForegroundColor\n",
        "[Console]::ForegroundColor=[ConsoleColor]::DarkGreen\n",
        "[Console]::WriteLine(('{0}{1}-output' -f [char]0x4e2d,[char]0x6587))\n",
        "[Console]::ForegroundColor=$color\n",
    );
    // ConPTY can wrap long paths in the terminal stream. Check the marker
    // from inside the shell and emit a short, unambiguous receipt instead.
    let initial = format!(
        "if (Test-Path -LiteralPath '.\\{WINDOWS_CWD_MARKER}' -PathType Leaf) {{ Write-Output 'owned-cwd:verified' }}\n{INITIAL}"
    );
    let probe = if retained {
        "Write-Output ('retained-terminal:'+$parent)\n"
    } else {
        &initial
    };
    let bytes: Vec<_> = START
        .encode_utf16()
        .chain(probe.encode_utf16())
        .flat_map(u16::to_le_bytes)
        .collect();
    let encoded = STANDARD.encode(bytes);
    let mut command = format!(
        r#"echo owned-next-%OS% & "%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe" -NoLogo -NoProfile -NonInteractive -EncodedCommand {encoded}"#
    );
    command.push('\r');
    input(app, &command)
}

fn owned_pid(
    app: &AppHandle,
    session_id: &str,
    terminal_id: &str,
    cwd: &Path,
) -> Result<u32, String> {
    // Split the marker across printf calls so driver echo cannot satisfy it.
    #[cfg(unix)]
    input(app, "if test -t 0 && test -t 1; then printf 'owned-'; printf 'terminal:%s\\n' \"$$\"; fi; printf '\\033[32m中文-output\\033[0m\\n'; pwd\r")?;
    let client = app.state::<BridgeSupervisor>().terminal_client()?;
    let output = || -> Result<Vec<u8>, String> {
        let response = client.output(TargetRequest {
            session_id: session_id.into(),
            terminal_id: terminal_id.into(),
        })?;
        STANDARD
            .decode(response.output.data)
            .map_err(|_| "decode native PTY receipt".into())
    };
    #[cfg(windows)]
    {
        input(app, "echo owned-cmd-%OS%\r")?;
        let deadline = Instant::now() + Duration::from_secs(8);
        loop {
            let bytes = output()?;
            let text = String::from_utf8_lossy(&bytes);
            if text.contains("owned-cmd-Windows_NT") {
                break;
            }
            if Instant::now() >= deadline {
                return Err(format!(
                    "native xterm cmd probe did not execute (output={}, inputEcho={})",
                    !bytes.is_empty(),
                    text.contains("owned-cmd-%OS%")
                ));
            }
            std::thread::sleep(Duration::from_millis(25));
        }
        windows_shell_probe(app, false)?;
    }
    let deadline = Instant::now() + Duration::from_secs(12);
    loop {
        let bytes = output()?;
        let text = String::from_utf8_lossy(&bytes);
        let tty = text
            .split("owned-terminal:")
            .nth(1)
            .and_then(|suffix| suffix.split(|c: char| !c.is_ascii_digit()).next())
            .and_then(|pid| pid.parse::<u32>().ok())
            .filter(|pid| *pid > 1);
        #[cfg(unix)]
        let cwd_seen = cwd_matches(&text, cwd);
        #[cfg(windows)]
        let cwd_seen = text.contains("owned-cwd:verified");
        let color_seen = colored_marker(&text);
        if let Some(pid) = tty {
            if cwd_seen && color_seen {
                if let Err(error) = check(app, &format!("document.querySelector('.xterm-rows')?.textContent.includes('owned-terminal:{pid}') && document.querySelector('.xterm-rows')?.textContent.includes('中文-output')"), "real PTY bytes painted in xterm") {
                    // Fixed booleans only: no terminal text, DOM dump, profile
                    // data, environment or model response enters diagnostics.
                    let mut diagnostics = serde_json::Map::new();
                    for (name, expression) in [
                        ("rowsPresent", "!!document.querySelector('.xterm-rows')"),
                        ("rowsHaveText", "!!document.querySelector('.xterm-rows')?.textContent.trim()"),
                        ("screenVisible", "document.querySelector('.xterm-screen')?.getBoundingClientRect().height > 0"),
                        ("terminalMarkerPainted", "!!document.querySelector('.xterm-rows')?.textContent.includes('owned-terminal:')"),
                        ("utf8Painted", "!!document.querySelector('.xterm-rows')?.textContent.includes('中文-output')"),
                        ("panelOpen", "document.querySelector('.tauri-terminal-drawer')?.hidden === false"),
                        ("documentVisible", "document.visibilityState === 'visible'"),
                        ("documentFocused", "document.hasFocus()"),
                        ("terminalErrorVisible", "!!document.querySelector('.terminal-panel [role=alert]')"),
                    ] {
                        let value = evaluate(app, format!("(() => (({expression}) ? 'edit-ok' : 'edit-pending'))()"));
                        diagnostics.insert(name.into(), value.map(serde_json::Value::Bool).unwrap_or(serde_json::Value::Null));
                    }
                    std::fs::write(cwd.parent().ok_or("terminal diagnostic directory missing")?.join("reasonix-native-terminal-paint-diagnostic.json"), serde_json::Value::Object(diagnostics).to_string()).map_err(|_| "write fixed terminal paint diagnostic")?;
                    return Err(error);
                }
                return Ok(pid);
            }
        }
        if Instant::now() >= deadline {
            let message = format!("native xterm input did not produce an owned TTY receipt (pid={}, cwd={cwd_seen}, color={color_seen})", tty.is_some());
            #[cfg(windows)]
            let message = format!(
                "{message}; second cmd={}, PowerShell started={}, Unicode={}",
                text.contains("owned-next-Windows_NT"),
                text.contains("owned-powershell:started"),
                text.contains("中文-output")
            );
            return Err(message);
        }
        std::thread::sleep(Duration::from_millis(25));
    }
}
#[cfg(unix)]
fn gone(pid: u32) -> Result<(), String> {
    let deadline = Instant::now() + Duration::from_secs(5);
    loop {
        // Signal 0 is read-only; only a PID printed by this owned shell is used.
        let result = std::process::Command::new("/bin/kill")
            .args(["-0", &pid.to_string()])
            .output()
            .map_err(|_| "probe owned terminal PID")?;
        if !result.status.success() {
            return Ok(());
        }
        if Instant::now() >= deadline {
            return Err("owned terminal PID survived cleanup".into());
        }
        std::thread::sleep(Duration::from_millis(25));
    }
}
#[cfg(windows)]
fn gone(pid: u32) -> Result<(), String> {
    use std::os::windows::io::{AsRawHandle, FromRawHandle, OwnedHandle};
    use windows_sys::Win32::{
        Foundation::{ERROR_INVALID_PARAMETER, WAIT_OBJECT_0},
        System::Threading::{OpenProcess, WaitForSingleObject, PROCESS_SYNCHRONIZE},
    };
    let handle = unsafe { OpenProcess(PROCESS_SYNCHRONIZE, 0, pid) };
    if handle.is_null() {
        return if std::io::Error::last_os_error().raw_os_error()
            == Some(ERROR_INVALID_PARAMETER as i32)
        {
            Ok(())
        } else {
            Err("could not open owned terminal process for a cleanup check".into())
        };
    }
    let handle = unsafe { OwnedHandle::from_raw_handle(handle) };
    if unsafe { WaitForSingleObject(handle.as_raw_handle(), 5_000) } == WAIT_OBJECT_0 {
        Ok(())
    } else {
        Err("owned terminal PID survived cleanup".into())
    }
}

pub fn run(app: &AppHandle, directory: &Path) -> Result<(), String> {
    trusted_page(app)?;
    // WKWebView may suspend xterm animation-frame paints while fully occluded.
    // Require the owned native window to be active before asserting rendering,
    // exactly as the existing image-history acceptance does; no clipboard.
    focus(app)?;
    check(
        app,
        "document.visibilityState === 'visible'",
        "visible owned terminal page",
    )?;
    record(app, "terminal-visible-ready")?;
    let workspace = directory.join(if cfg!(target_os = "windows") {
        "tty-中文"
    } else {
        "terminal-workspace 中文"
    });
    std::fs::create_dir(&workspace).map_err(|_| "create private terminal workspace")?;
    #[cfg(windows)]
    std::fs::write(workspace.join(WINDOWS_CWD_MARKER), b"")
        .map_err(|_| "create the private terminal workspace marker")?;
    let workspace_root = workspace.to_string_lossy();
    // The fixture keeps its canonical path for safety checks. For the local
    // workspace request, use the drive path the Windows folder picker uses.
    // cmd.exe can treat a verbatim path as a network working directory.
    #[cfg(windows)]
    let workspace_root = workspace_root
        .strip_prefix(r"\\?\")
        .filter(|path| path.as_bytes().get(1..3) == Some(b":\\"))
        .ok_or("Windows terminal smoke needs a local drive workspace")?;
    let supervisor = app.state::<BridgeSupervisor>();
    #[cfg(any(target_os = "linux", target_os = "windows"))]
    let backend = {
        let backend = app.state::<PortableFixture>().backend;
        if supervisor.terminal_client()?.uses_direct_data() != (backend == "rust-direct") {
            return Err("terminal smoke selected the wrong data backend".into());
        }
        backend
    };
    #[cfg(target_os = "macos")]
    let backend =
        std::env::var("REASONIX_DESKTOP_TERMINAL_BACKEND").unwrap_or_else(|_| "go".into());
    for (id, title) in [
        (FIRST, "Terminal acceptance A"),
        (SECOND, "Terminal acceptance B"),
    ] {
        // Each seeded session has a distinct runtime slot in the bridge pool.
        supervisor
            .switch_session(OpenSessionRequest {
                session_id: id.into(),
                workspace_root: Some(workspace_root.to_string()),
                model_ref: None,
                effort: None,
            })
            .map_err(|error| format!("seed terminal fixture {id}: {error}"))?;
        supervisor
            .rename_session(RenameSessionRequest {
                session_id: id.into(),
                title: title.into(),
            })
            .map_err(|error| format!("name terminal fixture {id}: {error}"))?;
    }
    trusted_page(app)?;
    click(app, ".tauri-sidebar__refresh[aria-label='刷新会话']")?;
    check(app, "[...document.querySelectorAll('.tauri-sidebar__session')].some(node => node.textContent.trim() === 'Terminal acceptance A')", "registered session list")?;
    select(app, "Terminal acceptance A")?;
    click(app, "[aria-label='切换终端面板']")?;
    check(app, "document.querySelector('.terminal-panel__actions .terminal-icon-button')?.disabled === false", "lazy terminal IPC capability")?;
    let before = supervisor.terminal_client()?.workspace(WorkspaceRequest {
        session_id: FIRST.into(),
    })?;
    if !before.workspace.sessions.is_empty() {
        return Err("opening panel executed a shell".into());
    }
    set_fixture_shell(app)?;
    let terminal = new_terminal(app, FIRST)?;
    let first_pid = owned_pid(app, FIRST, &terminal, &workspace)?;
    record(app, "terminal-first-pty-painted")?;
    if !supervisor
        .history(SessionRequest {
            session_id: FIRST.into(),
        })?
        .messages
        .is_empty()
    {
        return Err("terminal output entered model history".into());
    }
    click(app, "[aria-label='切换终端面板']")?;
    check(
        app,
        "document.querySelector('.tauri-terminal-drawer')?.hidden === true",
        "collapse without closing PTY",
    )?;
    click(app, "[aria-label='切换终端面板']")?;
    check(app, &format!("document.querySelector('.xterm-rows')?.textContent.includes('owned-terminal:{first_pid}')"), "reopen without duplicate creation")?;
    let after = supervisor.terminal_client()?.workspace(WorkspaceRequest {
        session_id: FIRST.into(),
    })?;
    if after.workspace.sessions.len() != 1 || after.workspace.sessions[0].id != terminal {
        return Err("reopen replaced the owned PTY".into());
    }
    record(app, "terminal-collapsed-reopened")?;
    click(
        app,
        ".terminal-panel__actions .terminal-icon-button:nth-of-type(2)",
    )?;
    check(
        app,
        "document.querySelectorAll('.composer-context__item--selection').length === 1",
        "explicit output-to-chat card",
    )?;
    // The card intentionally shows only a 72-character snippet. Inspect its
    // production tooltip, not the truncated label, for the executed output.
    act(app, "document.querySelector('.composer-context__label').closest('.tooltip-trigger').dispatchEvent(new MouseEvent('mouseover',{bubbles:true,relatedTarget:null}))")?;
    check(app, &format!("[...document.querySelectorAll('[role=tooltip]')].some(node => node.textContent.includes('owned-terminal:{first_pid}') && node.textContent.includes('中文-output') && !node.textContent.includes('\\u001b'))"), "complete sanitized output-to-chat preview")?;
    act(app, "document.querySelector('.composer-context__label').closest('.tooltip-trigger').dispatchEvent(new MouseEvent('mouseout',{bubbles:true,relatedTarget:document.body}))")?;
    record(app, "terminal-context-preview-closed")?;
    if !supervisor
        .history(SessionRequest {
            session_id: FIRST.into(),
        })?
        .messages
        .is_empty()
    {
        return Err("explicit context action submitted a model message".into());
    }
    click(app, ".terminal-session__close")?;
    check(
        app,
        "!document.querySelector('.xterm-helper-textarea')",
        "close visible terminal",
    )?;
    gone(first_pid)?;
    record(app, "terminal-first-pty-closed")?;
    let switch_terminal = new_terminal(app, FIRST)?;
    let switch_pid = owned_pid(app, FIRST, &switch_terminal, &workspace)?;
    select(app, "Terminal acceptance B")?;
    check(app, "!document.querySelector('.tauri-terminal-drawer') && !document.querySelector('.xterm-helper-textarea')", "conversation switch revokes old UI")?;
    let client = supervisor.terminal_client()?;
    if !client
        .workspace(WorkspaceRequest {
            session_id: SECOND.into(),
        })?
        .workspace
        .sessions
        .is_empty()
        || client
            .output(TargetRequest {
                session_id: SECOND.into(),
                terminal_id: switch_terminal.clone(),
            })
            .is_ok()
    {
        return Err("second conversation acquired the first terminal".into());
    }
    select(app, "Terminal acceptance A")?;
    act(app, "const toggle=document.querySelector('[aria-label=\"切换终端面板\"]'); if (toggle.getAttribute('aria-expanded') !== 'true') toggle.click()")?;
    check(app, &format!("document.querySelector('.xterm-rows')?.textContent.includes('owned-terminal:{switch_pid}')"), "restored original terminal after conversation switch")?;
    let retained = client.workspace(WorkspaceRequest {
        session_id: FIRST.into(),
    })?;
    if retained.workspace.sessions.len() != 1
        || retained.workspace.sessions[0].id != switch_terminal
        || !retained.workspace.sessions[0].running
    {
        return Err("conversation switch replaced the retained PTY".into());
    }
    #[cfg(unix)]
    input(app, "printf 'retained-'; printf 'terminal:%s\\n' \"$$\"\r")?;
    #[cfg(windows)]
    windows_shell_probe(app, true)?;
    check(app, &format!("document.querySelector('.xterm-rows')?.textContent.includes('retained-terminal:{switch_pid}')"), "retained shell accepted real xterm input")?;
    click(app, ".terminal-session__close")?;
    gone(switch_pid)?;
    record(app, "terminal-conversation-switched")?;
    select(app, "Terminal acceptance B")?;
    click(app, "[aria-label='切换终端面板']")?;
    check(app, "document.querySelector('.terminal-panel__actions .terminal-icon-button')?.disabled === false", "second conversation terminal capability")?;
    set_fixture_shell(app)?;
    let shutdown_terminal = new_terminal(app, SECOND)?;
    let shutdown_pid = owned_pid(app, SECOND, &shutdown_terminal, &workspace)?;
    record(app, "terminal-before-normal-shutdown")?;
    // Normal app shutdown, executed by native_window_smoke after this returns,
    // must clean this third shell. The Python runner verifies its disappearance.
    std::fs::write(
        directory.join("reasonix-native-integrated-terminal-result.json"),
        serde_json::json!({
            "ok": true, "realWebViewIPC": true, "xtermInputEvent": true, "realTTY": true,
            "utf8AnsiPainted": true, "explicitCreateOnly": true, "collapseSamePTY": true,
            "explicitContextOnly": true, "closePIDGone": true, "switchRetainedSamePTY": true,
            "switchRejectedForeignTerminal": true,
            "shutdownPID": shutdown_pid, "noModelHistory": true, "backend": backend
        })
        .to_string(),
    )
    .map_err(|_| "write native terminal receipt")?;
    Ok(())
}
