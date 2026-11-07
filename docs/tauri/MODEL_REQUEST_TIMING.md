# Diagnose model request latency

## Desktop panel

In builds containing the 2026-11-07 hardening changes, open the conversation,
then **Settings → Diagnostics → Model request diagnostics → Refresh request
records**. The panel displays the latest 256 numeric phase samples from that
conversation's live controller, including tool execution durations. It does not
read conversation history, poll automatically, or send records elsewhere.
Controller replacement, model rebuild and service restart clear these samples.
Missing measurements are unknown, never zero. A controller shared by planner
and executor records both; round and request identities distinguish requests.

`request_bytes` on each HTTP attempt is the serialized request body's known
`Content-Length`, including inline image data. It is not a token estimate or
the number of bytes sent over TLS. An unknown body length remains absent.
The table preserves attempt numbers and HTTP statuses, including 413, rather
than merging retries. Network-to-headers and headers-to-first-output durations
do not identify upstream queueing or model inference independently. Published
output is the Agent sink boundary, not WebView paint. Do not sum overlapping
phase durations. AI diagnostic exports also include the bounded timing rows.

The environment-file workflow below still works alongside the panel.

The optional model timing trace separates request preparation from HTTP
transport and the wait for meaningful model output. It supports the native
OpenAI-compatible, Anthropic and Responses adapters. It does not change
request bodies, retry behavior, chat events or UI.

For a desktop build containing this change, quit any existing instance of
that edition, then launch the bundled executable from a terminal. Substitute
the actual `.app` path; the isolated package is named `Reasonix Tauri Preview.app`
and the original-profile edition is named `Reasonix Tauri.app`.

```sh
trace_dir=$(mktemp -d)
app='/Applications/Reasonix Tauri.app'
REASONIX_MODEL_TIMING_FILE="$trace_dir/timing.jsonl" \
  "$app/Contents/MacOS/reasonix-tauri"
```

Run one task with the intended provider and wait for completion. The child
bridge inherits the variable and creates the file with mode 0600 when it first
samples model work. If the file is missing after a response, check the bundle
version, that the previous instance quit, and that the absolute destination
has an existing writable parent directory. Later rows append; group by `pid`
and `round` or use a fresh path. Restart without the variable to turn it off.
No computer-control permission is needed.

In the CLI, use the same environment variable with `reasonix run`. For a
controlled local provider already selected in your config, an example is:

```sh
trace_dir=$(mktemp -d)
REASONIX_MODEL_TIMING_FILE="$trace_dir/timing.jsonl" \
  reasonix run --model local/alpha --events-jsonl 'Reply briefly without tools.'
```

`local/alpha` is the name of the sample local connection, not a built-in model.
For a full diagnostic recording, `reasonix run --trajectory <path> "<task>"`
uses `model_timing` rows alongside the event stream. When both are specified,
the run's trajectory observer takes precedence for its sampled turns. The
trajectory also contains chat and tool content; use the environment-only mode
when sharing timing data, and keep full trajectories in a private directory.
The existing e2ebench TTFT uses its event clock.

All durations and offsets are in microseconds:

| Stage | What it measures |
|---|---|
| `agent_prepare` | Context preflight, projections, interceptors, admission and the frozen request. If preflight runs a summarizer, this stage includes its wait, so it is not always pure local CPU time. |
| `wire_prepare` | Adapter-specific request mapping, serialization and local body preparation, once per payload. |
| `http_request_build` | Time to a request construction error, before the transport started. Successful builds appear as `request_build_us` in `http_attempt`. |
| `http_attempt` | One `http.Client.Do` call through returned headers or transport failure. `request_build_us` separately measures the creation of the HTTP request. Connection acquisition, upload completion and first response byte are offsets from the attempt's start, present only if the transport reported them. |
| `http_error_body` | Time spent reading and draining a non-success response. No response bytes are retained. |
| `http_retry_wait` | Adapter retry delay before the indicated HTTP attempt, including interrupted waits. |
| `agent_retry_wait` | Agent recovery delay following the indicated sampling attempt; the next sampling attempt has a different ID. |
| `first_output` | Returned headers to the first decoded non-whitespace text, reasoning or tool-call output, before the adapter hands it to the agent. Keepalives, empty deltas and usage/reasoning metadata do not count. |
| `first_published_output` | Sampling round start to the agent handing its first non-whitespace reasoning or text delta to the outer event sink, after any speculative buffering. Tool cards do not count. |
| `first_published_text` | Sampling round start to the first answer delta if reasoning was published first. If text came first, `first_published_output` already records it. |
| `stream_end` | Returned headers to the end of body processing, including cancellation or a stream error. |

Within a process, `round` groups agent preparation and subsequent sampling.
`sampling_attempt` joins the existing attempt lifecycle; auxiliary requests
can lack an attempt ID. `request` identifies one adapter payload and
`http_attempt` numbers its header attempts. Continuation or adapter recovery
that rebuilds a payload receives a new request ID.

Do not add all columns or all rows to infer end-to-end latency. HTTP offsets
share one origin; `first_output` is inside `stream_end`; and a summarizer's
requests may be inside `agent_prepare`. The trace is for attribution, not a
replacement for the event-based TTFT measurement.

For a single `(pid, round, sampling_attempt)`, the decoded and published
milestones carry monotonic `round_at_us` offsets from the same round start.
Subtract the decoded offset from the published one to estimate the local
handoff delay when their `output_kind` matches. If a tool or reasoning came
first, later answer time is a different milestone; do not attribute that
whole interval to event delivery. An attempt discarded before publishing can
have a decoded milestone and no published one. Publication is the agent's
sink boundary: it does not include when the CLI terminal drew text, when
Tauri delivered the event to JavaScript, or when the WebView painted it.
The measured interval can include writing the opt-in decode marker itself.

The time after the upload or after headers can include network transit,
upstream queueing, gateway buffering, model work and local decoding. These
client-side measurements cannot independently identify upstream queueing or
inference. They also do not measure renderer time to first paint. No prompt,
reasoning or tool text, credentials, URLs, model names, or raw errors appear
in timing-only rows.

## Verify the boundaries locally

These smoke checks launch the actual CLI and, on macOS, the actual bundled
Preview host with a private profile and a loopback provider. They need no
service account or API key. Build a fresh CLI, and for the second command use
a Preview bundle whose bundled bridge contains these changes:

```sh
trace_dir=$(mktemp -d)
go build -o "$trace_dir/reasonix" ./cmd/reasonix
python3 tools/tauri/smoke-model-timing-cli.py \
  --reasonix "$trace_dir/reasonix" --output "$trace_dir/cli"
python3 tools/tauri/smoke-parallel-sessions.py \
  --app 'desktop/tauri/target/release/bundle/macos/Reasonix Tauri Preview.app' \
  --model-timing-output "$trace_dir/preview-timing.jsonl"
```

The CLI smoke verifies environment-file and trajectory modes. The desktop
smoke verifies the bundled child receives the environment and records timing
for both fixture streams. It refuses to attach to an already running Preview
and does not use the original-profile edition.

From the repository root, run the synthetic comparison with a fresh output
directory:

```sh
trace_dir=$(mktemp -d)
REASONIX_MODEL_TIMING_COMPARE_DIR="$trace_dir" \
  go test ./internal/agent -run '^TestModelTimingLoopbackComparison$' -count=1 -v
```

The test uses the real sampling path, OpenAI adapter and a local HTTPS server
with a synthetic credential. It sends 21 serial requests per arm, with no
delay, an 80 ms delay before headers, or the same delay after flushed headers.
It tests new and reused TLS connections separately and checks connection reuse
on every request. The fixture's empty initial event must not count as first
output. A final warm arm exercises a 1,000-message context and a synthetic
2 MiB image. Raw synthetic trajectories and median/p95 figures are in
`$trace_dir`; no external endpoint is used. Use
`-run '^TestModelTimingLoopbackComparison$/^large_warm$'` for just the large arm.

On Apple M4 with Go 1.27.3, the warm arms gave these medians:

| Where the fixture waits | Upload complete to first response byte | Response headers to first output |
|---|---:|---:|
| No delay | 0.052 ms | 0.015 ms |
| 80 ms before headers | 81.234 ms | 0.256 ms |
| 80 ms after headers | 0.107 ms | 81.118 ms |

With no delay, connection acquisition took 1.372 ms cold and 0.002 ms warm.
For the large warm arm, agent preparation took 1.191 ms, adapter serialization
5.058 ms, and upload after connection acquisition 1.618 ms. These are local
synthetic timings; an external endpoint has its own transport and wait costs.

For the local preparation optimization, a separate CPU profile of
`BenchmarkPrepareSamplingRequest/long` showed the request text shape taking
15.25% of collected CPU samples. Admission and usage calibration used to scan
the same final messages and tools separately. They now reuse the admitted
shape; the output cap is outside the shape. Against commit `7d58c25bb`, on
Apple M4 with Go 1.27.3, seven alternating pairs of 150 operations (after a
discarded warm-up pair) gave these medians:

| Synthetic preparation | Before | After |
|---|---:|---:|
| 41 messages | 63.9 µs | 55.0 µs |
| 1,001 messages | 1.490 ms | 1.334 ms |
| 201 messages and a 2 MiB image | 286.0 µs | 249.9 µs |

Reproduce each arm with:

```sh
go test ./internal/agent -run '^$' -bench '^BenchmarkPrepareSamplingRequest$' \
  -benchmem -benchtime=150x -count=1
```

These measurements exclude adapter serialization, network and model work.
An isolated alternative that removed one OpenAI buffer copy preserved the
synthetic request SHA-256 but moved large-request wire preparation only from
4.046 to 3.923 ms and total loopback time from 7.221 to 7.270 ms across seven
alternating pairs. It was not adopted.
