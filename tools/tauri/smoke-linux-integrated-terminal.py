#!/usr/bin/env python3
"""Run the packaged xterm fixture in an isolated Linux X11/D-Bus session.

Use xvfb-run and dbus-run-session as an unprivileged user. Profiles, receipt
and logs are retained under a new temporary directory for inspection.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import select
import signal
import subprocess
import sys
import tempfile
import time

from terminal_smoke_receipt import validate_receipt

PILOT = "io.reasonix.desktop.terminal-pilot"
EXECUTABLES = {"reasonix-tauri-pty-pilot", "reasonix-desktop-bridge", "reasonix-terminal-runtime"}
CONFIG = """default_model = "local/alpha"
[desktop]
provider_access = ["local"]
[[providers]]
name = "local"
kind = "openai"
base_url = "http://127.0.0.1:1/v1"
models = ["alpha"]
default = "alpha"
"""


def descendants(pid):
    stack, seen = [pid], set()
    while stack:
        current = stack.pop()
        if current in seen:
            continue
        seen.add(current)
        directory = Path("/proc") / str(current)
        try:
            executable = (directory / "exe").resolve(strict=True)
            yield current, executable
            for child_file in (directory / "task").glob("*/children"):
                try:
                    stack.extend(int(child) for child in child_file.read_text().split())
                except FileNotFoundError:
                    continue
        except FileNotFoundError:
            continue


def alive(fd):
    return not select.select([fd], [], [], 0)[0]


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def probe(appimage, backend):
    if os.geteuid() == 0 or not os.environ.get("DISPLAY") or not os.environ.get("DBUS_SESSION_BUS_ADDRESS"):
        raise RuntimeError("use an owned X11 and D-Bus session as an unprivileged user")
    image = appimage.resolve(strict=True)
    if not image.is_file() or not os.access(image, os.X_OK):
        raise ValueError("pilot AppImage must be an executable regular file")
    root = Path(tempfile.mkdtemp(prefix="reasonix-linux-terminal-"))
    print(f"Private terminal evidence: {root}", flush=True)
    dirs = {name: root / name for name in ("home", "data", "config", "cache", "tmp", "runtime", "core")}
    for path in dirs.values():
        path.mkdir(mode=0o700)
    (dirs["data"] / PILOT).mkdir(mode=0o700)
    (root / "reasonix-terminal-smoke-owned").write_bytes(b"reasonix-terminal-smoke-v1\n")
    (dirs["core"] / "config.toml").write_text(CONFIG, encoding="utf-8")

    env = {key: os.environ[key] for key in ("DISPLAY", "XAUTHORITY", "DBUS_SESSION_BUS_ADDRESS") if key in os.environ}
    env.update(PATH="/usr/bin:/bin", LANG="C.UTF-8", HOME=str(dirs["home"]), SHELL="/bin/sh",
               ENV="/dev/null", BASH_ENV="/dev/null", TMPDIR=str(dirs["tmp"]),
               XDG_DATA_HOME=str(dirs["data"]), XDG_CONFIG_HOME=str(dirs["config"]),
               XDG_CACHE_HOME=str(dirs["cache"]), XDG_RUNTIME_DIR=str(dirs["runtime"]),
               REASONIX_HOME=str(dirs["core"]), REASONIX_STATE_HOME=str(dirs["core"]),
               REASONIX_CACHE_HOME=str(dirs["cache"] / "core"), REASONIX_CREDENTIALS_STORE="file",
               REASONIX_TAURI_TERMINAL_SMOKE_ROOT=str(root), APPIMAGE_EXTRACT_AND_RUN="1")
    if backend == "rust-direct":
        env["REASONIX_DESKTOP_TERMINAL_BACKEND"] = backend

    processes = {}
    with (root / "host.log").open("wb") as log:
        child = subprocess.Popen([str(image)], cwd=root, env=env, stdout=log, stderr=log, start_new_session=True)
        try:
            deadline = time.monotonic() + 100
            while child.poll() is None:
                for pid, executable in descendants(child.pid):
                    name = executable.name
                    if name in EXECUTABLES and name not in processes:
                        try:
                            processes[name] = (os.pidfd_open(pid), executable)
                        except ProcessLookupError:
                            continue
                if time.monotonic() >= deadline:
                    raise RuntimeError("packaged terminal fixture timed out")
                time.sleep(0.03)
            failure = root / "reasonix-native-integrated-terminal-error.txt"
            if child.returncode != 0:
                detail = failure.read_text(encoding="utf-8").strip() if failure.is_file() else "see the private host log"
                raise RuntimeError(f"packaged terminal fixture exited {child.returncode} ({detail})")
            expected = EXECUTABLES if backend == "rust-direct" else EXECUTABLES - {"reasonix-terminal-runtime"}
            if set(processes) != expected or len({path.parent for _, path in processes.values()}) != 1:
                raise RuntimeError("pilot did not use the expected adjacent AppImage binaries")
            if any(alive(fd) for fd, _ in processes.values()):
                raise RuntimeError("owned AppImage process survived normal exit")
            receipt = json.loads((root / "reasonix-native-integrated-terminal-result.json").read_text(encoding="utf-8"))
            pid = validate_receipt(receipt, backend)
            if (Path("/proc") / str(pid)).exists():
                raise RuntimeError("owned shell PID survived normal application shutdown")
            result = {"appImageSha256": digest(image), "terminal": receipt, "adjacentBinaries": sorted(processes),
                      "normalExit": True, "shellGone": True}
            (root / "package-terminal-verification.json").write_text(json.dumps(result, indent=2) + "\n")
            print(json.dumps(result))
        finally:
            if child.poll() is None:
                os.killpg(child.pid, signal.SIGTERM)
                try:
                    child.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    os.killpg(child.pid, signal.SIGKILL)
                    child.wait(timeout=5)
            for fd, _ in processes.values():
                os.close(fd)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("appimage", type=Path)
    parser.add_argument("--backend", choices=("go", "rust-direct"), default="rust-direct")
    args = parser.parse_args()
    if sys.platform != "linux":
        raise SystemExit("packaged Linux terminal acceptance requires Linux")
    try:
        probe(args.appimage, args.backend)
    except (OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        raise SystemExit(f"Linux terminal package smoke failed ({error})") from error
