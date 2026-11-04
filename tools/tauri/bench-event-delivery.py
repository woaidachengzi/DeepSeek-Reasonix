#!/usr/bin/env python3
"""Measure synthetic Go/SSE → Tauri → WKWebView delivery on macOS.

Requires local Go/Cargo dependencies and an unlocked macOS GUI session.
Starts only a fresh incognito fixture window and a loopback test server.
"""

import argparse
import ctypes
import hashlib
import json
import math
import os
from pathlib import Path
import platform
import plistlib
import shutil
import signal
import statistics
import subprocess
import time

ROOT = Path(__file__).resolve().parents[2]
GO = "cmd/reasonix-desktop-bridge"
RUST = "desktop/tauri"
WORKLOADS = {"steady": 64, "burst": 96, "large": 24}
PHASES = ("single", "early", "frame-ready", "warm")
SOURCES = [
    Path(__file__).relative_to(ROOT),
    f"{GO}/event_delivery_bench_test.go", f"{GO}/main.go",
    f"{RUST}/examples/event_delivery_bench.rs", f"{RUST}/src/bridge.rs",
    f"{RUST}/src/bridge/event_stream.rs",
    f"{RUST}/src/bridge/http_response.rs", f"{RUST}/src/protocol_generated.rs",
    f"{RUST}/Cargo.toml", f"{RUST}/Cargo.lock", f"{RUST}/tauri.conf.json",
    f"{RUST}/capabilities/main-window.json",
    "desktop/frontend/src/lib/tauriBridge.ts", "desktop/frontend/src/tauri/TauriChatWorkspace.tsx",
    "go.mod", "go.sum", "internal/eventwire/event.go", "internal/eventwire/wire.go",
    "internal/desktopbridge/events.go", "internal/desktopbridge/ledger.go",
    "internal/desktopbridge/live_state.go", "internal/desktopbridge/live_update.go",
]


def build(output, env):
    sender = output / "go-sender.test"
    app = output / "Reasonix Event Delivery Measurement.app"
    binary = app / "Contents/MacOS/event_delivery_bench"
    binary.parent.mkdir(parents=True)
    (app / "Contents/Info.plist").write_bytes(plistlib.dumps({
        "CFBundleIdentifier": "io.reasonix.testing.event-delivery",
        "CFBundleName": "Reasonix Event Delivery Measurement",
        "CFBundleExecutable": binary.name,
        "CFBundlePackageType": "APPL",
        "CFBundleVersion": "1",
    }))
    steps = [
        ["go", "test", "-mod=readonly", "-c", "-o", str(sender), f"./{GO}"],
        ["cargo", "build", "--release", "--locked", "--offline", "--manifest-path",
         f"{RUST}/Cargo.toml", "--example", binary.name],
    ]
    with (output / "build.log").open("w") as log:
        for args in steps:
            subprocess.run(args, cwd=ROOT, env=env, stdout=log, stderr=subprocess.STDOUT, check=True)
        # Cargo's explicit target directory keeps the measured binary independent
        # of any user Cargo config target path.
        shutil.copy2(Path(env["CARGO_TARGET_DIR"]) / "release/examples" / binary.name, binary)
        subprocess.run(["codesign", "--force", "--sign", "-", str(app)], stdout=log,
                       stderr=subprocess.STDOUT, check=True)
    return sender, binary, app


def stop_owned_probe(pid_file, binary):
    if not pid_file.exists():
        return
    saved = pid_file.read_text()
    if not saved.isdigit() or int(saved) < 2:
        return
    pid = int(saved)
    library = ctypes.CDLL("/usr/lib/libproc.dylib")
    path = ctypes.create_string_buffer(4096)
    if library.proc_pidpath(pid, path, len(path)) > 0 and Path(os.fsdecode(path.value)).resolve() == binary:
        try:
            os.kill(pid, signal.SIGTERM)
        except ProcessLookupError:
            pass


def run_sample(sender, binary, app, output, workload, phase, marker, env):
    output.mkdir(mode=0o700)
    with (output / "go.log").open("w") as log:
        process = subprocess.Popen([str(sender), "-test.run=^TestEventDeliveryFixture$", "-test.v",
                                    "-test.timeout=50s"], env=dict(env,
            REASONIX_EVENT_DELIVERY_DIR=str(output), REASONIX_EVENT_DELIVERY_WORKLOAD=workload),
            stdin=subprocess.PIPE, stdout=log, stderr=subprocess.STDOUT)
        try:
            address_file = output / "go-address"
            deadline = time.monotonic() + 5
            while not address_file.exists() and process.poll() is None and time.monotonic() < deadline:
                time.sleep(0.02)
            if not address_file.exists():
                raise RuntimeError(f"Go fixture did not start: {output}")
            address = address_file.read_text()
            native_log = str(output / "native.log")
            try:
                subprocess.run(["open", "-n", "-W", str(app), "--stdout", native_log, "--stderr", native_log,
                                "--args", str(output), address, workload, phase, marker],
                               env=env, check=True, timeout=25)
            finally:
                stop_owned_probe(output / "native.pid", binary)
            if not (output / "native.json").is_file():
                raise RuntimeError(f"Native fixture did not report: {output}")
            process.communicate(input=b"\n", timeout=5)
            if process.returncode:
                raise RuntimeError(f"Go fixture failed: {output}")
        finally:
            if process.poll() is None:
                process.kill()
                process.wait(timeout=5)
    return summarize(output, workload, phase, marker)


def distribution(values):
    ordered = sorted(values)
    if not ordered or ordered[0] < 0:
        raise RuntimeError(f"missing samples or invalid timing: {values}")
    return {"p50": statistics.median(ordered), "p95": ordered[math.ceil(len(ordered)*0.95)-1],
            "max": ordered[-1]}


def summarize(output, workload, phase, marker):
    go = json.loads((output / "go.json").read_text())
    native = json.loads((output / "native.json").read_text())
    delivery = native["delivery"]
    p, f, r, web = go["publishes"], go["flushes"], delivery["frames"], native["web"]
    receipts = web["received"]
    if {len(p), len(f), len(r), len(receipts)} != {WORKLOADS[workload]}:
        raise RuntimeError(f"incomplete event batch: {output}")
    if web["visibility"] != "visible" or not all(x["bytes"] > go["payloadBytes"] for x in f):
        raise RuntimeError(f"hidden WebView or missing SSE payload: {output}")
    startup, host_marker = web["startup"], delivery["mainThreadMarker"]
    if (native["phase"] != phase or (host_marker is not None) != (marker == "marker") or
            (startup["warmupReceiptMs"] is not None) != (phase == "warm")):
        raise RuntimeError(f"unexpected native probe phase or marker: {output}")
    # Compare wall and monotonic intervals inside each process. These sanity
    # checks do not improve the precision of a cross-process wall checkpoint.
    coarse_wall_ok = (
        abs(native["wallElapsedUs"]-native["monotonicElapsedUs"]) <= 3_000 and
        abs((web["lastWallMs"]-web["firstWallMs"])-(receipts[-1]-receipts[0])) <= 3)

    def coarse_ms(web_ms, host_us):
        return web_ms-host_us//1000 if coarse_wall_ok and web_ms is not None and host_us is not None else None
    ack_after_emit = web["ackUs"] - r[-1]["emitStartUs"]
    ack_after_publish = web["ackUs"] - p[-1]["startUs"]
    if min(ack_after_emit, ack_after_publish) < 0:
        raise RuntimeError(f"wall clock changed during sample: {output}")
    navigation_finished = native["navigationFinishedUs"]
    return {
        "workload": workload, "phase": phase, "host_marker": marker, "directory": output.name,
        "frames": len(receipts), "sse_bytes": sum(x["bytes"] for x in f),
        "payload_bytes_per_event": go["payloadBytes"], "web_focused": web["focused"],
        "web_focused_at_start": startup["startFocused"],
        "web_dom_to_start_ms": startup["startMs"]-startup["domMs"],
        "web_event_listener_register_ms": startup["eventListenerReadyMs"]-startup["domMs"],
        "web_restored_listener_register_ms": (
            None if startup["restoredListenerReadyMs"] is None else
            startup["restoredListenerReadyMs"]-startup["eventListenerReadyMs"]),
        "web_warmup_to_start_ms": (None if startup["warmupReceiptMs"] is None else
                                   startup["startMs"]-startup["warmupReceiptMs"]),
        "first_emit_relative_to_navigation_finished_ms": (
            (r[0]["emitStartUs"]-navigation_finished)/1000 if navigation_finished else None),
        "go_sink_ns": distribution([x["costNs"] for x in p]),
        "go_publish_start_to_flush_us": distribution([end["endUs"]-start["startUs"] for start, end in zip(p, f)]),
        "go_write_to_flush_us": distribution([x["endUs"]-x["startUs"] for x in f]),
        "rust_socket_read_ns": distribution([x["socketReadNs"] for x in r]),
        "rust_framing_and_decode_ns": distribution([x["framingDecodeNs"] for x in r]),
        "rust_emit_ns": distribution([x["emitNs"] for x in r]),
        "web_receipt_interval_ms": distribution([b-a for a, b in zip(receipts, receipts[1:])]),
        "web_first_to_last_receipt_ms": receipts[-1]-receipts[0],
        "coarse_wall_timing_consistent": coarse_wall_ok,
        "coarse_connection_restored_emit_to_receipt_ms": coarse_ms(web["restoredWallMs"], delivery["restoredEmitUs"]),
        "coarse_first_emit_to_first_web_receipt_ms": coarse_ms(web["firstWallMs"], r[0]["emitStartUs"]),
        "coarse_last_emit_to_last_web_receipt_ms": coarse_ms(web["lastWallMs"], r[-1]["emitStartUs"]),
        "coarse_last_web_receipt_to_host_ack_ms": (
            web["ackUs"]//1000-web["lastWallMs"] if coarse_wall_ok else None),
        "host_marker_wait_ms": host_marker["waitNs"]/1_000_000 if host_marker else None,
        "coarse_host_marker_to_first_web_receipt_ms": (
            coarse_ms(web["firstWallMs"], host_marker["observedUs"]) if host_marker else None),
        "last_go_publish_start_to_web_ack_ms": ack_after_publish/1000,
        "last_rust_emit_start_to_web_ack_ms": ack_after_emit/1000,
        "batch_first_go_publish_start_to_web_ack_ms": (web["ackUs"]-p[0]["startUs"])/1000,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--rounds", type=int, default=3)
    parser.add_argument("--workload", choices=WORKLOADS, action="append")
    parser.add_argument("--phase", choices=PHASES, action="append",
                        help="repeat to compare startup phases; default: early")
    parser.add_argument("--main-thread-marker", choices=("clean", "marker", "both"), default="clean",
                        help="include an extra Tao queue diagnostic; default: clean")
    args = parser.parse_args()
    if platform.system() != "Darwin" or args.rounds < 1:
        parser.error("requires macOS and positive rounds")
    output = args.output.resolve()
    output.mkdir(parents=True, mode=0o700)
    # Never propagate model keys, preview variables or other product settings.
    env = {key: os.environ[key] for key in ("PATH", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR",
           "HOME", "CARGO_HOME", "RUSTUP_HOME", "GOCACHE", "GOMODCACHE", "GOPATH") if key in os.environ}
    env.update(GOTOOLCHAIN="local", GOPROXY="off", GOSUMDB="off",
               CARGO_TARGET_DIR=str(ROOT / RUST / "target"), REASONIX_HOME=str(output / "unused-profile"))
    sources = {str(path): hashlib.sha256((ROOT/path).read_bytes()).hexdigest() for path in SOURCES}
    sender, binary, app = build(output, env)
    samples = []
    workloads = dict.fromkeys(args.workload or WORKLOADS)
    phases = dict.fromkeys(args.phase or ["early"])
    markers = ["clean", "marker"] if args.main_thread_marker == "both" else [args.main_thread_marker]
    cases = [(w, p, m) for w in workloads for p in phases for m in markers]
    for index in range(args.rounds):
        for workload, phase, marker in (cases if index % 2 == 0 else reversed(cases)):
            name = f"{index}-{workload}-{phase}-{marker}"
            sample = run_sample(sender, binary, app, output / name, workload, phase, marker, env)
            samples.append(sample)
            print(json.dumps(sample), flush=True)
    report = {
        "scope": (
            "Real Go EventStream.Sink and authorized SSE handler over one loopback HTTP/1.0 socket; "
            "production Rust EventCursor and Tauri app.emit to the real event plugin and a WKWebView "
            "JS listener. Includes the production connection-restored event before the data events. "
            "Early starts after DOM listener registration; frame-ready waits two animation frames; "
            "warm also waits for one same-channel worker emit to reach JavaScript. This does not "
            "reproduce production navigation, presentation or React work. The diagnostic single "
            "phase omits the restoration listener and event, matching the original probe only. "
            "No model or profile. "
            "Marker runs queue one additional task via the same Tao proxy just after the first data "
            "emit. Its wait includes older host tasks and is not a measure of initial wake-up. "
            "It can also change wake-up; clean runs do not enqueue it. Marker-to-JS is a coarse "
            "checkpoint around platform evaluation, not exact WebKit execution time. "
            "Socket-read time includes wait for "
            "paced input; framing/decode excludes time in socket fills. Go publish-to-flush includes "
            "queue, envelope serialization and network-write scheduling. Go Write-to-flush excludes "
            "serialization. Tauri emit measures host-side dispatch, not JS receipt. JS intervals use "
            "the WebView clock. Coarse first/last checkpoints use JS Date.now (whole milliseconds) "
            "and host wall time rounded down to the same unit; they can shift with wall time and "
            "do not measure individual one-way latency. Go/Rust-to-ack uses host wall time and "
            "includes one return IPC call after the final JS callback."),
        "host": platform.platform(),
        "go": subprocess.check_output(["go", "version"], cwd=ROOT, env=env, text=True).strip(),
        "rustc": subprocess.check_output(["rustc", "-V"], cwd=ROOT, env=env, text=True).strip(),
        "commit": subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip(),
        "status": subprocess.check_output(["git", "status", "--short"], cwd=ROOT, text=True).strip(),
        "binary_sha256": {path.name: hashlib.sha256(path.read_bytes()).hexdigest()
                          for path in (sender, binary)},
        "source_sha256": sources, "samples": samples,
    }
    (output / "measurement.json").write_text(json.dumps(report, indent=2) + "\n")


if __name__ == "__main__":
    main()
