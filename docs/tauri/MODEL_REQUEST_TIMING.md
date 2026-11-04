# Diagnose model request latency

The optional model timing trace separates request preparation from HTTP
transport and the wait for meaningful model output. It supports the native
OpenAI-compatible, Anthropic and Responses adapters. It does not change
request bodies, retry behavior, chat events or UI.

For a desktop build containing this change, quit any existing instance, then
launch the bundled executable from a terminal with a private, absolute log
path. For example, from the repository root:

```sh
REASONIX_MODEL_TIMING_FILE="$TMPDIR/reasonix-model-timing.jsonl" \
  "desktop/tauri/target/release/bundle/macos/Reasonix Tauri.app/Contents/MacOS/reasonix-tauri"
```

The child bridge inherits the environment variable. A new file is created with
mode 0600, and later rows are appended. Use a fresh path for each diagnosis or
group by `pid`; timing is disabled when the variable is unset. This entry
does not need changes to the app's computer-control permissions.

In the CLI, `reasonix run --trajectory <path> "<task>"` includes the same
measurements as `model_timing` rows alongside the ordinary trajectory.
The trajectory as a whole still contains chat and tool content. For a
timing-only CLI trace, use `REASONIX_MODEL_TIMING_FILE` without `--trajectory`.
The existing e2ebench TTFT calculation continues to use its event clock.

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

The time after the upload or after headers can include network transit,
upstream queueing, gateway buffering, model work and local decoding. These
client-side measurements cannot independently identify upstream queueing or
inference. They also do not measure renderer time to first paint. No prompt,
reasoning or tool text, credentials, URLs, model names, or raw errors appear
in timing-only rows.
