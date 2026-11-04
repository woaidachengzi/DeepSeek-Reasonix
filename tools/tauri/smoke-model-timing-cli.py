#!/usr/bin/env python3
"""Verify both model timing modes of the real CLI with an isolated loopback provider."""

import argparse
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--reasonix", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True, help="new private evidence directory")
    args = parser.parse_args()
    binary = args.reasonix.resolve(strict=True)
    output = args.output.resolve()
    output.mkdir(mode=0o700)
    sys.dont_write_bytecode = True
    spec = importlib.util.spec_from_file_location("local_provider", Path(__file__).with_name("native-task-provider.py"))
    provider = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(provider)

    for use_trajectory in (False, True):
        with tempfile.TemporaryDirectory(prefix="reasonix-cli-model-timing-") as directory:
            root = Path(directory)
            home, core, work, temporary = (root / name for name in ("home", "core", "work", "tmp"))
            for path in (home, core, work, temporary):
                path.mkdir(mode=0o700)
            # No inherited provider variables, proxy, or credentials.
            env = {k: os.environ[k] for k in ("PATH", "LANG", "LC_ALL") if k in os.environ}
            env.update(HOME=str(home), TMPDIR=str(temporary), DO_NOT_TRACK="1",
                       REASONIX_HOME=str(core), REASONIX_STATE_HOME=str(core),
                       REASONIX_CACHE_HOME=str(root / "cache"), REASONIX_CREDENTIALS_STORE="file")
            timing = output / "timing.jsonl"
            trajectory = output / "trajectory.jsonl"
            # Test precedence with both modes requested during the second run.
            env_file = root / "should-not-be-written.jsonl" if use_trajectory else timing
            env["REASONIX_MODEL_TIMING_FILE"] = str(env_file)
            cli = [str(binary), "run", "--model", "local/alpha", "--events-jsonl"]
            if use_trajectory:
                # The full trajectory also contains content; precreate it privately.
                os.close(os.open(trajectory, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600))
                cli.extend(["--trajectory", str(trajectory)])
            cli.append("Synthetic timing fixture. Respond briefly without using tools.")
            with provider.NativeTaskProvider(core, temporary) as fixture:
                for stage in ("allow-progress", "allow-finish"):
                    (temporary / f"reasonix-native-task-{stage}.json").touch()
                result = subprocess.run(cli, cwd=work, env=env, capture_output=True, text=True, timeout=30)
                if result.returncode or fixture.requests != 1 or not fixture.completed.is_set() or fixture.error:
                    raise RuntimeError(f"isolated CLI fixture failed (exit {result.returncode}): {result.stderr.strip()}")
            events = [json.loads(line)["kind"] for line in result.stdout.splitlines()]
            required = ("turn_started", "text", "run_done")
            if not all(kind in events for kind in required) or sorted(required, key=events.index) != list(required):
                raise RuntimeError("the real CLI did not emit text inside the turn")

            if use_trajectory and env_file.exists():
                raise RuntimeError("--trajectory did not supersede the environment observer")
            path = trajectory if use_trajectory else timing
            if path.stat().st_mode & 0o077:
                raise RuntimeError("CLI timing evidence is not private")
            rows = [json.loads(line) for line in path.read_text().splitlines()]
            samples = [row["model_timing"] for row in rows if "model_timing" in row] if use_trajectory else rows
            if not use_trajectory and "native-before-close" in path.read_text():
                raise RuntimeError("the timing-only file contains the synthetic response")
            first, = [row for row in samples if row["stage"] == "first_output"]
            published, = [row for row in samples if row["stage"] == "first_published_output"]
            if not first["round"] or first["round"] != published["round"] or first["sampling_attempt"] != published["sampling_attempt"]:
                raise RuntimeError("first output and publication are not from the same attempt")
            if first["output_kind"] != "text" or published["output_kind"] != "text" or first["round_at_us"] > published["round_at_us"]:
                raise RuntimeError("invalid first output and publication order")
            if use_trajectory:
                event_row = next(row for row in rows if row.get("event", {}).get("kind") == "text")
                timing_row = next(row for row in rows if row.get("model_timing", {}).get("stage") == "first_published_output")
                if event_row["seq"] >= timing_row["seq"]:
                    raise RuntimeError("publication timing was recorded before forwarding the event")
            print(json.dumps({"mode": "trajectory" if use_trajectory else "file",
                              "decodedToPublicationUs": published["round_at_us"] - first["round_at_us"]}))


if __name__ == "__main__":
    main()
