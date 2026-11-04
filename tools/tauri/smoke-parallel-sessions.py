#!/usr/bin/env python3
"""Verify packaged Preview parallel tasks with an owned private loopback fixture.
Never targets the actual login profile or an already running Preview instance.
Uses the normal native setup, supervisor API, and application Exit cleanup.
"""
import argparse
import importlib.util
import json
import os
import plistlib
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tempfile
import time

sys.dont_write_bytecode = True
def module(name, filename):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(filename))
    loaded = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(loaded)
    return loaded

package = module("parallel_package", "smoke-packaged-app.py")
provider = module("parallel_provider", "native-task-provider.py")

def wait_file(path, process):
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline:
        if path.is_file():
            return
        if process.poll() is not None:
            raise RuntimeError("private parallel host exited before acceptance marker")
        time.sleep(0.05)
    raise RuntimeError("private parallel host timed out")

def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--app", type=Path, required=True)
    parser.add_argument("--model-timing-output", type=Path,
                        help="verify and save content-free timing from the actual bundled bridge")
    args = parser.parse_args()
    app = args.app.resolve(strict=True)
    with (app / "Contents/Info.plist").open("rb") as file:
        if plistlib.load(file).get("CFBundleIdentifier") != "io.reasonix.desktop.preview":
            raise RuntimeError("parallel acceptance requires the isolated Preview package")
    if package.matching_package_is_running("io.reasonix.desktop.preview"):
        raise RuntimeError("Preview is already running; private acceptance must not attach to it")
    subprocess.run(["codesign", "--verify", "--deep", "--strict", str(app)], check=True)
    with tempfile.TemporaryDirectory(prefix="reasonix-parallel-native-", dir="/private/tmp") as tmp:
        root = Path(tmp)
        root.chmod(0o700)
        home, core, temporary = root / "home", root / "core", root / "tmp"
        for directory in (home, core, temporary):
            directory.mkdir(mode=0o700)
        env = {name: value for name, value in os.environ.items() if name in ("PATH", "USER", "LOGNAME", "LANG", "LC_ALL", "__CF_USER_TEXT_ENCODING")}
        env.update(HOME=str(home), TMPDIR=str(temporary), REASONIX_HOME=str(core),
                   REASONIX_CACHE_HOME=str(root / "cache"), REASONIX_CREDENTIALS_STORE="file",
                   REASONIX_TAURI_PROFILE_SMOKE="parallel", DO_NOT_TRACK="1")
        timing = root / "model-timing.jsonl"
        if args.model_timing_output is not None:
            env["REASONIX_MODEL_TIMING_FILE"] = str(timing)
        process = None
        with provider.NativeTaskProvider(core, temporary, host_death=True) as fixture:
            try:
                declaration = core / "parallel-fixture.json"
                declaration.write_text(json.dumps({"port": fixture.server.server_port}))
                declaration.chmod(0o600)
                binary = app / "Contents/MacOS/reasonix-tauri"
                process = subprocess.Popen([str(binary)], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True)
                wait_file(temporary / "reasonix-native-profile-waiting.json", process)
                (temporary / "reasonix-native-profile-begin.json").write_text("{}")
                wait_file(temporary / "reasonix-native-profile-result.json", process)
                result = json.loads((temporary / "reasonix-native-profile-result.json").read_text())
                if not result.get("ok"):
                    raise RuntimeError(result.get("error", "native parallel acceptance failed"))
                deadline = time.monotonic() + 5
                independently_closed = False
                while time.monotonic() < deadline:
                    with fixture.lock:
                        independently_closed = fixture.closed_requests == {1}
                    if independently_closed:
                        break
                    time.sleep(0.05)
                if not independently_closed:
                    raise RuntimeError("A cancellation did not leave B provider connected")
                (temporary / "reasonix-native-profile-exit.json").write_text("{}")
                if process.wait(timeout=20) != 0:
                    raise RuntimeError("parallel host did not exit cleanly")
                fixture.verify_parallel_quit()
                deadline = time.monotonic() + 5
                while package.own_sidecars(temporary, app / "Contents/MacOS/reasonix-desktop-bridge") and time.monotonic() < deadline:
                    time.sleep(0.05)
                if package.own_sidecars(temporary, app / "Contents/MacOS/reasonix-desktop-bridge"):
                    raise RuntimeError("parallel host left an owned sidecar running")
                result["providerRequests"] = fixture.requests
                result["bothProvidersDisconnectedOnExit"] = True
                result["sidecarCleanedOnExit"] = True
                if args.model_timing_output is not None:
                    result["modelTimingPublications"] = verify_model_timing(timing, args.model_timing_output)
                print(json.dumps(result))
            finally:
                if process is not None and process.poll() is None:
                    os.killpg(process.pid, signal.SIGTERM)
                    process.wait(timeout=10)


def verify_model_timing(timing, output):
    if not timing.is_file() or timing.stat().st_mode & 0o077:
        raise RuntimeError("the bundled bridge did not create a private model timing file")
    rows = [json.loads(line) for line in timing.read_text().splitlines()]
    decoded = {}
    published = {}
    for row in rows:
        key = (row.get("pid"), row.get("round"), row.get("sampling_attempt"))
        if row["stage"] == "first_output":
            stage = decoded
        elif row["stage"] == "first_published_output":
            stage = published
        else:
            continue
        if key in stage:
            raise RuntimeError("duplicate native model timing milestone")
        stage[key] = row
    if len(published) != 2 or decoded.keys() != published.keys():
        raise RuntimeError("expected two matching decoded and published native milestones")
    for key, row in published.items():
        first = decoded[key]
        if not all(key) or first["output_kind"] != "text" or row["output_kind"] != "text" or row["round_at_us"] < first["round_at_us"]:
            raise RuntimeError("invalid native model timing join")
    with timing.open("rb") as source, os.fdopen(os.open(output, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "wb") as target:
        shutil.copyfileobj(source, target)
    return len(published)


if __name__ == "__main__":
    main()
