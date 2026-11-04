//! Isolated Tauri event delivery probe. No product UI, profile, or model calls.
// The imported production cursor's unit tests belong to the host binary.
#![cfg(not(test))]

#[cfg(not(target_os = "macos"))]
fn main() {
    eprintln!("the native event delivery probe requires macOS");
    std::process::exit(2);
}

#[cfg(target_os = "macos")]
#[path = "../src/protocol_generated.rs"]
mod protocol_generated;
#[cfg(target_os = "macos")]
use protocol_generated::BridgeEvent;
#[cfg(target_os = "macos")]
const PROTOCOL_VERSION: u8 = 1;
// The cursor refers to the host response cap. Import production source so
// the fixture uses the same framing limits and sequence admission.
#[cfg(target_os = "macos")]
#[path = "../src/bridge/event_stream.rs"]
mod event_stream;
#[cfg(target_os = "macos")]
#[allow(dead_code)]
#[path = "../src/bridge/http_response.rs"]
mod http_response;

#[cfg(target_os = "macos")]
mod native {
    use super::event_stream::{self, EventCursor, EventRead};
    use crate::{BridgeEvent, PROTOCOL_VERSION};
    use serde::{Deserialize, Serialize};
    use std::{
        fs,
        io::{self, BufRead, BufReader, Read, Write},
        net::{SocketAddr, TcpStream},
        os::unix::fs::PermissionsExt,
        path::PathBuf,
        sync::{
            atomic::{AtomicU64, Ordering},
            mpsc, Arc, Mutex,
        },
        time::{Duration, Instant, SystemTime, UNIX_EPOCH},
    };
    use tauri::{Emitter, Manager, WebviewUrl, WebviewWindowBuilder};

    const PAGE: &str = "<!doctype html><meta charset=utf-8><title>Reasonix Event Delivery Measurement</title><h1>Reasonix Event Delivery Measurement</h1><p>Synthetic events in a private WebView.</p>";
    // Same Tauri core event plugin and target as @tauri-apps/api's listen().
    // No React rendering: the endpoint of this measurement is JS receipt.
    const LISTENER: &str = r#"
async ({count, bytes, phase}) => {
  const {invoke, transformCallback} = window.__TAURI_INTERNALS__;
  const listen = (event, handler) => invoke('plugin:event|listen', {
    event, target:{kind:'Any'}, handler:transformCallback(handler)
  });
  const received = [];
  const startup = {domMs:performance.now(), eventListenerReadyMs:0, restoredListenerReadyMs:null,
    startMs:0, startFocused:false, warmupReceiptMs:null};
  let firstWallMs, restoredWallMs = null, acceptWarmup;
  const warmup = new Promise(resolve => { acceptWarmup = resolve; });
  await listen('bridge:event', ({payload}) => {
    const now = performance.now();
    const wallMs = received.length === 0 || received.length + 1 === count ? Date.now() : null;
    if (phase === 'warm' && payload?.sequence === 0 &&
        payload?.sessionId === 'synthetic-event-warmup' && startup.warmupReceiptMs === null) {
      startup.warmupReceiptMs = now;
      acceptWarmup();
      return;
    }
    const text = payload?.payload?.text;
    if ((phase !== 'single' && restoredWallMs === null) || payload?.sequence !== received.length + 1 ||
        payload?.protocolVersion !== 1 ||
        payload?.eventKind !== 'text' ||
        payload?.sessionId !== 'synthetic-event-delivery' ||
        typeof text !== 'string' || text.length !== bytes ||
        !text.startsWith("<>&'\"\t\n") || text.at(-1) !== 'x') {
      void invoke('probe_error', {message: 'invalid or out-of-order fixture event'});
      return;
    }
    if (received.length === 0) firstWallMs = wallMs;
    received.push(now);
    if (received.length === count) {
      void invoke('probe_finished', {received, firstWallMs, lastWallMs:wallMs,
        restoredWallMs, startup, visibility:document.visibilityState,
        focused:document.hasFocus(), userAgent:navigator.userAgent});
    }
  });
  startup.eventListenerReadyMs = performance.now();
  if (phase !== 'single') {
    await listen('bridge:connection-restored', () => {
      if (restoredWallMs !== null) {
        void invoke('probe_error', {message: 'duplicate connection-restored'});
      }
      restoredWallMs = Date.now();
    });
    startup.restoredListenerReadyMs = performance.now();
  }
  if (phase === 'frame-ready' || phase === 'warm') {
    // Give the document two frame opportunities, without assuming it painted.
    const frame = () => new Promise(resolve => requestAnimationFrame(resolve));
    await frame();
    await frame();
  }
  if (phase === 'warm') {
    await invoke('probe_warmup');
    await warmup; // An actual callback, not a guessed warm-up sleep.
  }
  startup.startMs = performance.now();
  startup.startFocused = document.hasFocus();
  await invoke('probe_ready');
}
"#;

    #[derive(Serialize)]
    #[serde(rename_all = "camelCase")]
    struct Frame {
        socket_read_ns: u64,
        framing_decode_ns: u64,
        emit_ns: u64,
        emit_start_us: u64,
        emit_end_us: u64,
    }

    #[derive(Serialize, Deserialize)]
    #[serde(rename_all = "camelCase")]
    struct WebStartup {
        dom_ms: f64,
        event_listener_ready_ms: f64,
        restored_listener_ready_ms: Option<f64>,
        start_ms: f64,
        start_focused: bool,
        warmup_receipt_ms: Option<f64>,
    }

    #[derive(Serialize)]
    #[serde(rename_all = "camelCase")]
    struct WebReceipt {
        received: Vec<f64>,
        first_wall_ms: u64,
        last_wall_ms: u64,
        restored_wall_ms: Option<u64>,
        startup: WebStartup,
        visibility: String,
        focused: bool,
        user_agent: String,
        ack_us: u64,
    }

    #[derive(Default)]
    struct Navigation {
        started_us: AtomicU64,
        finished_us: AtomicU64,
    }

    #[derive(Serialize)]
    #[serde(rename_all = "camelCase")]
    struct MainThreadMarker {
        wait_ns: u64,
        observed_us: u64,
    }

    #[derive(Serialize)]
    #[serde(rename_all = "camelCase")]
    struct Delivery {
        frames: Vec<Frame>,
        restored_emit_us: Option<u64>,
        main_thread_marker: Option<MainThreadMarker>,
    }

    struct State {
        address: SocketAddr,
        count: usize,
        output: PathBuf,
        phase: String,
        main_thread_marker: bool,
        navigation: Arc<Navigation>,
        receipt_tx: mpsc::SyncSender<WebReceipt>,
        receipt_rx: Mutex<Option<mpsc::Receiver<WebReceipt>>>,
    }

    fn now_us() -> u64 {
        SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .expect("clock predates Unix epoch")
            .as_micros() as u64
    }

    // Count only BufReader fills that can actually touch the socket. An
    // already-buffered fill is part of the production framing cost.
    struct MeasuredReader {
        inner: BufReader<TcpStream>,
        socket_read_ns: u64,
    }

    impl Read for MeasuredReader {
        fn read(&mut self, data: &mut [u8]) -> io::Result<usize> {
            self.inner.read(data)
        }
    }

    impl BufRead for MeasuredReader {
        fn fill_buf(&mut self) -> io::Result<&[u8]> {
            if !self.inner.buffer().is_empty() {
                return self.inner.fill_buf();
            }
            let started = Instant::now();
            let result = self.inner.fill_buf();
            self.socket_read_ns += started.elapsed().as_nanos() as u64;
            result
        }

        fn consume(&mut self, amount: usize) {
            self.inner.consume(amount);
        }
    }

    fn receive(
        address: SocketAddr,
        app: &tauri::AppHandle,
        count: usize,
        emit_restored: bool,
        mark_main_thread: bool,
    ) -> Result<Delivery, String> {
        let timeout = Some(Duration::from_secs(1));
        let mut stream =
            TcpStream::connect_timeout(&address, timeout.unwrap()).map_err(|e| e.to_string())?;
        stream
            .set_read_timeout(timeout)
            .map_err(|e| e.to_string())?;
        stream
            .set_write_timeout(timeout)
            .map_err(|e| e.to_string())?;
        stream.write_all(format!(
            "GET /v1/events?afterSequence=0 HTTP/1.0\r\nHost: {address}\r\nAuthorization: Bearer synthetic-local-event-delivery\r\nAccept: text/event-stream\r\nConnection: close\r\n\r\n"
        ).as_bytes()).map_err(|e| e.to_string())?;
        let mut reader = MeasuredReader {
            inner: BufReader::new(stream),
            socket_read_ns: 0,
        };
        let active = || false;
        event_stream::read_headers_cancellable(&mut reader, &active)
            .map_err(|e| format!("SSE handshake: {e:?}"))?;
        // Mirror the production forwarder: restoration is dispatched from
        // this worker immediately after headers, before the first data frame.
        let restored_emit_us = if emit_restored {
            let started = now_us();
            app.emit("bridge:connection-restored", ())
                .map_err(|e| e.to_string())?;
            Some(started)
        } else {
            None
        };
        let mut cursor = EventCursor::new(0);
        let mut frames = Vec::with_capacity(count);
        let (marker_tx, marker_rx) = mpsc::sync_channel(1);
        let mut marker_tx = mark_main_thread.then_some(marker_tx);
        for _ in 0..count {
            reader.socket_read_ns = 0;
            let started = Instant::now();
            let event = loop {
                match cursor
                    .next_cancellable(&mut reader, &active)
                    .if_active(&active)
                {
                    EventRead::Event(event) => break event,
                    EventRead::Ignored => continue,
                    _ => {
                        return Err(
                            "SSE ended or required resync before fixture batch completed".into(),
                        )
                    }
                }
            };
            let framing_decode_ns =
                (started.elapsed().as_nanos() as u64).saturating_sub(reader.socket_read_ns);
            let emit_start_us = now_us();
            let emit_started = Instant::now();
            app.emit("bridge:event", event).map_err(|e| e.to_string())?;
            let emit_ns = emit_started.elapsed().as_nanos() as u64;
            let emit_end_us = now_us();
            if let Some(tx) = marker_tx.take() {
                // Tauri/Wry sends worker EvaluateScript and Task messages
                // through the same Tao proxy. This diagnostic enqueue can
                // perturb wake-up, so the runner also has marker-free runs.
                let queued = Instant::now();
                app.run_on_main_thread(move || {
                    let _ = tx.try_send(MainThreadMarker {
                        wait_ns: queued.elapsed().as_nanos() as u64,
                        observed_us: now_us(),
                    });
                })
                .map_err(|e| e.to_string())?;
            }
            frames.push(Frame {
                socket_read_ns: reader.socket_read_ns,
                framing_decode_ns,
                emit_ns,
                emit_start_us,
                emit_end_us,
            });
        }
        if cursor.after_sequence() != count as u64 {
            return Err("wrong final SSE cursor".into());
        }
        let main_thread_marker = if mark_main_thread {
            Some(
                marker_rx
                    .recv_timeout(Duration::from_secs(5))
                    .map_err(|e| e.to_string())?,
            )
        } else {
            None
        };
        Ok(Delivery {
            frames,
            restored_emit_us,
            main_thread_marker,
        })
    }

    #[tauri::command]
    fn probe_warmup(app: tauri::AppHandle, state: tauri::State<'_, State>) -> Result<(), String> {
        if state.phase != "warm" {
            return Err("warm-up is only available in the warm fixture".into());
        }
        std::thread::spawn(move || {
            let event = BridgeEvent {
                protocol_version: u64::from(PROTOCOL_VERSION),
                sequence: 0,
                event_kind: "text".into(),
                session_id: "synthetic-event-warmup".into(),
                payload: serde_json::json!({"kind":"text","text":"warmup"}),
                tab_id: None,
            };
            if let Err(error) = app.emit("bridge:event", event) {
                eprintln!("{error}");
                app.exit(1);
            }
        });
        Ok(())
    }

    #[tauri::command]
    fn probe_ready(app: tauri::AppHandle, state: tauri::State<'_, State>) -> Result<(), String> {
        let started = Instant::now();
        let started_us = now_us();
        let address = state.address;
        let count = state.count;
        let output = state.output.clone();
        let phase = state.phase.clone();
        let mark_main_thread = state.main_thread_marker;
        let navigation = Arc::clone(&state.navigation);
        let rx = state
            .receipt_rx
            .lock()
            .map_err(|e| e.to_string())?
            .take()
            .ok_or("fixture can subscribe only once")?;
        std::thread::spawn(move || {
            let result = (|| {
                let delivery = receive(address, &app, count, phase != "single", mark_main_thread)?;
                let receipt = rx
                    .recv_timeout(Duration::from_secs(10))
                    .map_err(|e| e.to_string())?;
                if receipt.received.len() != count
                    || receipt.visibility != "visible"
                    || receipt.startup.warmup_receipt_ms.is_some() != (phase == "warm")
                    || receipt.restored_wall_ms.is_some() != (phase != "single")
                    || receipt.startup.restored_listener_ready_ms.is_some() != (phase != "single")
                    || !receipt.received.windows(2).all(|pair| pair[0] <= pair[1])
                {
                    return Err("invalid WebView receipt".to_string());
                }
                let report = serde_json::json!({
                    "phase": phase, "delivery": delivery, "web": receipt,
                    "navigationStartedUs": navigation.started_us.load(Ordering::Acquire),
                    "navigationFinishedUs": navigation.finished_us.load(Ordering::Acquire),
                    "wallElapsedUs": now_us().saturating_sub(started_us),
                    "monotonicElapsedUs": started.elapsed().as_micros() as u64,
                });
                let bytes = serde_json::to_vec(&report).map_err(|e| e.to_string())?;
                fs::write(output.join("native.json"), bytes).map_err(|e| e.to_string())
            })();
            if let Err(error) = result {
                eprintln!("{error}");
                app.exit(1);
            } else {
                app.exit(0);
            }
        });
        Ok(())
    }

    #[tauri::command]
    fn probe_finished(
        state: tauri::State<'_, State>,
        received: Vec<f64>,
        first_wall_ms: u64,
        last_wall_ms: u64,
        restored_wall_ms: Option<u64>,
        startup: WebStartup,
        visibility: String,
        focused: bool,
        user_agent: String,
    ) -> Result<(), String> {
        let ack_us = now_us();
        if received.len() != state.count
            || received.iter().any(|v| !v.is_finite())
            || restored_wall_ms.is_some_and(|restored| first_wall_ms < restored)
            || last_wall_ms < first_wall_ms
            || startup.start_ms < startup.dom_ms
            || startup.event_listener_ready_ms < startup.dom_ms
            || startup.restored_listener_ready_ms.is_some_and(|ready| {
                ready < startup.event_listener_ready_ms || ready > startup.start_ms
            })
            || startup.start_ms > received[0]
        {
            return Err("wrong receipt sample count or timestamp".into());
        }
        state
            .receipt_tx
            .try_send(WebReceipt {
                received,
                first_wall_ms,
                last_wall_ms,
                restored_wall_ms,
                startup,
                visibility,
                focused,
                user_agent,
                ack_us,
            })
            .map_err(|e| e.to_string())
    }

    #[tauri::command]
    fn probe_error(app: tauri::AppHandle, message: String) {
        eprintln!("{message}");
        app.exit(1);
    }

    pub(super) fn run() {
        let args: Vec<_> = std::env::args().collect();
        assert_eq!(
            args.len(),
            6,
            "usage: event_delivery_bench PRIVATE_DIR LOOPBACK_ADDR WORKLOAD PHASE MAIN_THREAD_MARKER"
        );
        let output = PathBuf::from(&args[1]);
        assert!(
            output.is_absolute()
                && output.is_dir()
                && fs::metadata(&output).unwrap().permissions().mode() & 0o777 == 0o700
        );
        let address: SocketAddr = args[2].parse().expect("numeric loopback fixture address");
        assert!(address.ip().is_loopback() && address.port() != 0);
        let (count, bytes) = match args[3].as_str() {
            "steady" => (64, 32),
            "burst" => (96, 32),
            "large" => (24, 64 << 10),
            _ => panic!("invalid event delivery workload"),
        };
        let phase = args[4].clone();
        assert!(matches!(
            phase.as_str(),
            "single" | "early" | "frame-ready" | "warm"
        ));
        let main_thread_marker = match args[5].as_str() {
            "marker" => true,
            "clean" => false,
            _ => panic!("invalid main-thread marker option"),
        };
        fs::write(output.join("native.pid"), std::process::id().to_string()).unwrap();
        let (receipt_tx, receipt_rx) = mpsc::sync_channel(1);
        let mut context = tauri::generate_context!();
        let config = context.config_mut();
        config.identifier = "io.reasonix.testing.event-delivery".into();
        config.product_name = Some("Reasonix Event Delivery Measurement".into());
        config.app.windows.clear();
        config.app.security.asset_protocol.enable = false;
        config.build.dev_url = None;
        let webview_directory = output.join("webview");
        let navigation = Arc::new(Navigation::default());
        tauri::Builder::default()
            .enable_macos_default_menu(false)
            .manage(State { address, count, output, phase: phase.clone(), main_thread_marker,
                navigation, receipt_tx, receipt_rx: Mutex::new(Some(receipt_rx)) })
            .invoke_handler(tauri::generate_handler![probe_ready, probe_finished, probe_error, probe_warmup])
            .on_page_load(|webview, payload| {
                if webview.label() != "main" {
                    return;
                }
                let state = webview.state::<State>();
                let stamp = match payload.event() {
                    tauri::webview::PageLoadEvent::Started => &state.navigation.started_us,
                    tauri::webview::PageLoadEvent::Finished => &state.navigation.finished_us,
                };
                let _ = stamp.compare_exchange(0, now_us(), Ordering::AcqRel, Ordering::Acquire);
            })
            .register_uri_scheme_protocol("tauri", |_, request| {
                let (status, body) = if request.uri().path() == "/" || request.uri().path() == "/index.html" {
                    (200, PAGE)
                } else {
                    (404, "not found")
                };
                tauri::http::Response::builder().status(status)
                    .header("Content-Type", "text/html")
                    .header("Content-Security-Policy", "default-src 'none'; connect-src ipc:")
                    .body(body.as_bytes().to_vec()).unwrap()
            })
            .setup(move |app| {
                let init = format!(
                    "window.addEventListener('DOMContentLoaded', () => {{ ({LISTENER})({{count:{count},bytes:{bytes},phase:'{phase}'}}).catch(error => window.__TAURI_INTERNALS__.invoke('probe_error', {{message:String(error)}})); }}, {{once:true}});"
                );
                // The generated local capability permits core event listening
                // for main; no product plugins are registered in this process.
                WebviewWindowBuilder::new(app, "main", WebviewUrl::App("index.html".into()))
                    .title("Reasonix Event Delivery Measurement")
                    .inner_size(520.0, 180.0)
                    .data_directory(webview_directory)
                    .incognito(true)
                    .initialization_script(init)
                    .build()?;
                Ok(())
            })
            .run(context)
            .expect("run isolated native event delivery fixture");
    }
}

#[cfg(target_os = "macos")]
fn main() {
    native::run();
}
