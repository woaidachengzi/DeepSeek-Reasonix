# Rust hot-path pilot — 2026-11-03

This is a measured first migration slice on the macOS Cua edition. The stable
comparison commit is `c8c68f599209be3dc2e4259285ee1c0356574df6` (0.1.69).
The candidate implements one Go computation in Rust and removes repeat work
from the existing Go/Rust event and history paths. It does not remove the Go
core or change the canonical session writer, provider sampling or approvals.

## Scope and ownership

| Scenario | Implemented or observed |
| --- | --- |
| Screenshot preview | Read-only `observe`/`browser_observe` thumbnail work moves to the existing Rust worker. The complete model image and capture/coordinate identity remain unchanged. Go validates a small optional JPEG and keeps its previous fallback. Write actions continue the post-reply Go preview path. |
| High-frequency events | Go replay becomes a lazy bounded ring; live answer append uses an append-only builder. Rust rejects nonterminal frames before cloning their payload. |
| History decode | Rust decodes HTTP bytes directly into the generated display DTO, avoiding an intermediate JSON tree. Go still controls visibility and session state. |
| Streaming stability | Rust bounds each SSE frame/header, ignores duplicates, requests one fresh snapshot on a gap/oversize/bad frame and stops that old stream. EOF reconnects with its last complete global cursor, including terminal frames. Cooperative cancellation is checked within reads and before publish; an in-progress socket operation retains its existing one-second timeout. |
| Model/network wait | No language rewrite is claimed to reduce external generation or network time. No paid model request was used for this trial. |
| React/WebView scroll | Existing transcript/session integration checks are retained. A synthetic Node history benchmark is not a native WebView frame-time measurement, and no renderer speedup is claimed. |

## Serial offline comparisons

Apple M4 / macOS ARM64, Go and Rust release profiles recorded in
[`benchmark.json`](evidence/2026-11-03-rust-hot-paths/benchmark.json).
All data are generated fixtures. The runner builds exact current source,
uses the host's locked dependency versions, alternates old/new Rust samples
and reverses the Go route order across three rounds. There are no CPU or
allocation timing gates in CI. Raw records include source hashes and the
candidate's worktree status; that snapshot precedes the final release commit.

Screenshot pipeline medians include a persistent worker, full screenshot JSON
encoding, pipes, Go decode and thumbnail work/validation. Worker startup, SDK
capture, model requests and renderer work are excluded. MB below are cumulative
**Go allocations per operation**, excluding the Rust worker, not whole-app RSS.

| Fixture | Previous pipeline | Rust preview pipeline | Go allocated bytes |
| --- | ---: | ---: | ---: |
| 640x400 PNG | 4.20 ms | 3.60 ms | 2.51 → 0.95 MB |
| 640x400 JPEG | 6.33 ms | 4.51 ms | 2.58 → 1.00 MB |
| 1920x1080 PNG | 12.62 ms | 8.11 ms | 10.20 → 0.90 MB |
| 1920x1080 JPEG | 19.78 ms | 11.07 ms | 6.50 → 1.28 MB |
| 1080x1920 PNG | 12.55 ms | 7.42 ms | 10.18 → 0.95 MB |
| 1080x1920 JPEG | 19.89 ms | 11.61 ms | 6.62 → 1.36 MB |

Event medians cover the synthetic complete Go publish/checkpoint path with an
answer snapshot. Both versions use the same event workload; this is an
algorithm/data-structure comparison within Go, not a Go-versus-Rust claim.

| Fixture | Previous | Ring + builder | Go allocated bytes |
| --- | ---: | ---: | ---: |
| 512 deltas | 0.68 ms | 0.50 ms | 1.81 → 0.70 MB |
| 2048 deltas | 6.46 ms | 2.03 ms | 20.46 → 2.74 MB |
| 4096 deltas | 17.97 ms | 4.08 ms | 75.97 → 5.20 MB |

Rust history decoding of 200 small messages was 0.154 → 0.102 ms, with 2,030 →
615 allocations. A 5.14 MB text-heavy reply was 9.09 → 8.98 ms: effectively flat,
so this trial does not establish a general large-history latency improvement.
Nonterminal routing allocates zero bytes in the isolated Rust harness; the
previous 1 MiB tool-result fixture copied approximately 1.05 MB per routing call.
Those router figures exclude JSON decode, IPC and rendering.

## Compatibility and validation

The preview is display-only: source ≤5 MiB data URL, decoded edges ≤4096,
preview edges ≤480, JPEG body ≤40 KiB. An invalid/missing optional preview falls
back to Go. If it would exceed the 15 MiB worker reply cap, it is removed before
returning the original action result. The exact host switch
`REASONIX_CUA_RUST_PREVIEW=0` disables this slice without widening the sanitized
worker environment. Older workers remain compatible through missing-field
fallback; the pinned SDK revision/fingerprint are unchanged.

Regression tests cover payload/snapshot isolation, repeated ring wrap,
future cursors from another process lifetime, Unicode limits, malformed preview
fields and image bodies, write-action fallback, unchanged full model images,
HTTP errors/size bounds, global event gaps and cancelled slow partial reads.
The prior parallel prompt test mistook registered identities for actionable
prompts; both the old and new implementations reproduced it. It now waits for
the public owned-prompt reader and joins its fixtures during cleanup. A stale
single-runtime Rust test now asserts that a retained background owner keeps
its original workspace, and supervisor tests use isolated profiles. Production
prompt authority and queued guards were not relaxed.

## Reproduce and remaining work

```sh
python3 tools/tauri/bench-rust-hot-paths.py --output /tmp/reasonix-hot-path-bench
```

The runner is offline and requires the project's already installed toolchains
and locked dependencies. It creates only a scratch terminal benchmark and
synthetic fixtures; it does not capture the screen, send input or call models.

In 0.1.70, Go still projected the full live transcript before keeping the last
200 display rows. The follow-up below removes that repeated work while keeping
private provider messages in their existing owner. Whole-session storage,
model runtime, MCP and tool execution have not been migrated here.
Linux/Windows native acceptance and whole-application peak RSS were not measured.

## Follow-up: incremental history, 0.1.71

The real Tauri history route now asks its concrete Go runtime for a bounded
display page. A session-local opaque cursor atomically distinguishes an
unchanged transcript, an appended suffix and a prefix change. The runtime keeps
only 200 display rows, a rolling canonical-prefix hash and turn-usage carry.
An unchanged read copies the page; an append hashes/projects only new messages.
Initial reads and rewrites still scan the complete canonical transcript.
The old full projector remains the compatibility oracle and legacy-runtime
fallback. This is an algorithm improvement within Go, not another Rust rewrite:
moving raw provider data into Rust would widen the desktop display boundary.

The read fence includes session identity, persistence rewrite version and a
separate in-memory epoch. That epoch covers same-length Replace, unpersisted
tool-guard corrections, and save-time message-ID creation/renaming without
changing persistence conflict classification or the session schema. The cursor
holds a small independent identity token, not a pointer that retains the old
Session after replacement. Cached text owns its bounded string storage.

Usage includes hidden tool-call completions and earlier rows outside the page.
Blank visible users still reset usage before display filtering. Known local
no-deliverable failures retain their special accounting and are localized at
read time. A serialization error invalidates every fork token until a full
reset. Returned DTOs and nested usage counters are isolated from the cache.
Session writers remain authoritative and use immutable replacement of nested
published records; no provider reasoning, tool JSON, results or image data is
sent to the host by this cache.

### Serial HTTP comparison

The fixed comparison is the exact 0.1.70 commit
`cbf06ed4efc4ffea36c5fa1f7ff0846feda0fbc5`. The runner archives that source and
injects the same synthetic harness with a legacy constructor; the candidate
uses the real bounded controller method. Both execute the authenticated
production HTTP handler, runtime manager, controller/session history path and
JSON encoding. Runtime status/title are fixed fixture values. There is no
socket transport, Rust decoding, rendering, disk load, process startup or model
request in this measurement. Fixture sizes are raw provider-message counts;
approximately half project to display rows, and both routes return 200 rows.

Five serial rounds alternate old/new process order, with 20 measured operations
per workload. Preparation, replacing the fixture Session and prewarming are
untimed. Append includes adding two messages. Rewrite includes copying the
replacement log and Replace. Setup may leave background GC work, so the large
repeat-read improvement and bounded allocation trend are more useful than tiny
differences between cold/rewrite samples. Medians and individual samples,
toolchain, binary hashes and measured source hashes are recorded in
[`benchmark.json`](evidence/2026-11-03-incremental-history/benchmark.json).

| Raw fixture / operation | 0.1.70 | Incremental | Go allocated bytes per operation |
| --- | ---: | ---: | ---: |
| 1K / unchanged | 1.49 ms | 0.066 ms | 2.73 → 0.097 MB |
| 10K / unchanged | 12.33 ms | 0.067 ms | 25.28 → 0.097 MB |
| 50K / unchanged | 61.77 ms | 0.070 ms | 125.91 → 0.097 MB |
| 10K / append two | 12.42 ms | 0.155 ms | 25.28 → 0.103 MB |
| 50K / append two | 60.58 ms | 0.463 ms | 125.92 → 0.103 MB |
| 10K, 4KiB tool results / unchanged | 21.25 ms | 0.065 ms | 37.19 → 0.097 MB |
| 50K / initial projection | 63.53 ms | 59.42 ms | 125.92 → 115.54 MB |
| 50K / same-length rewrite | 64.37 ms | 61.19 ms | 154.72 → 144.34 MB |

Allocated MB are cumulative Go allocations, not peak RSS or retained cache
size. Cold scans and prefix rewrites remain O(total messages); this does not
establish any whole-application, WebView or model-generation speedup.

```sh
python3 tools/tauri/bench-history-page.py --output /tmp/reasonix-history-bench
```

The runner builds both binaries before timing, disables module downloads,
checks that measured source hashes did not change, and accepts Go's single-CPU
benchmark output format. Use a fresh output directory for every run.

### Verification and release boundaries

Full race suites passed for agent, control, desktopbridge and the desktop
bridge, including the existing persistence tests. Added parity coverage checks
200-row boundaries, hidden messages, cross-page usage, Unicode/legacy invalid
UTF-8, append, same-length replacement, rewind, session swapping, save-time IDs,
hash failure, localization and returned-pointer isolation. A production-handler
integration test checks exact JSON projection through append, rewrite and
replacement. Frontend history-surface and parallel-session integration tests
also passed. The full repository lint still reports its existing aggregate
struct-state/test-size ceilings; the fixed baseline reports the same totals.

The protocol, persisted session format, approval behavior and pinned Cua SDK
are unchanged. Rollback is the protected 0.1.70 package in
`desktop/tauri/target/releases.noindex/0.1.70/`, outside the bundler cleanup
directory; 0.1.71 is archived beside it. Native package checks are recorded in
that release's verification receipt. Linux/Windows native acceptance remains
outside this macOS batch.

## Follow-up: bounded cold rebuilds, 0.1.72

0.1.71 made unchanged reads and appends cheap; its first projection and prefix
rewrites still allocated a complete provider-message snapshot and constructed
display rows that were immediately evicted. A synthetic 50K cold-read CPU and
allocation profile identified full message-value copies, reflection/value
boxing and Marshal output copies as the main allocation sources. SHA-256 was
a small part of CPU time, so moving that calculation alone into Rust would
not address the measured problem.

The new Go path captures one request-local Session reader and fixes its prefix
identity/count. It copies at most 64 message values per short read lock into a
reused scratch buffer; hashing and display work happen after releasing the
lock. A reverse scan finds the last 200 actual display rows. The forward scan
still visits every message for prefix identity, total and usage, but constructs
text, tokens and usage snapshots only for that retained tail. Ordinary appends
keep the prior incremental path. This reduces allocations of full arrays, not
the total number of canonical message values visited or copied.

A prefix rewrite invalidates a chunked attempt. An independent candidate is
installed only after every chunk succeeds. At most two attempts are made,
then the original atomic Snapshot/Delta path supplies a consistent fallback.
Pure appends can advance the live Session while the reader consumes its fixed
earlier count. The request reader may retain its source Session; the resident
cache continues to hold only the small identity token and display projection.
Scratch references are cleared at return. No JSON hashing or callbacks run
while holding the Session lock, and no second canonical writer was added.

The prefix accumulator now borrows an addressable message only during encoding
and reuses a default JSON Encoder writing into the hash. Its bytes remain
exactly the original Marshal output followed by one newline; the independent
old prefix-token function remains the oracle. Encoder still buffers a complete
single message internally: this is not a streaming parser or constant-memory
claim for arbitrarily large individual messages. Encoding failure drops the
encoder/hash and retains only a static failure marker. Plain text without an
XML opening delimiter skips the wrapper regex copies; wrapper, handoff,
RawContent and legacy Memory v5 behavior retain their existing rules.

### Comparison with the already optimized 0.1.71

The exact baseline is `083cad4dc651f6c6a2fbd9a541f9a9098f0029d4`. Its archived
bounded constructor is retained, rather than replacing it with the older full
History fallback. The same 5-round, 20-operation, alternating-order HTTP harness
and timing boundaries described above are used. Candidate production source
hashes and binary hashes are recorded in
[`benchmark.json`](evidence/2026-11-03-history-rebuild/benchmark.json).

| Raw fixture / operation | 0.1.71 | 0.1.72 | Go allocated bytes per operation |
| --- | ---: | ---: | ---: |
| 1K / initial projection | 1.37 ms | 1.00 ms | 2.55 → 0.321 MB |
| 10K / initial projection | 11.72 ms | 8.66 ms | 23.22 → 0.323 MB |
| 50K / initial projection | 58.23 ms | 41.87 ms | 115.54 → 0.323 MB |
| 50K / same-length rewrite | 59.22 ms | 43.04 ms | 144.34 → 29.12 MB |
| 50K / unchanged | 0.065 ms | 0.064 ms | 0.097 → 0.097 MB |
| 50K / append two | 0.419 ms | 0.374 ms | 0.103 → 0.098 MB |
| 10K, 4KiB tool results / initial projection | 20.40 ms | 16.00 ms | 35.13 → 0.309 MB |

The 50K cold sample reduces cumulative Go allocated bytes by about 99.7% and
latency by about 28%. Rewrite includes the caller's full replacement-slice
copy, which remains necessary in that fixture and explains its larger byte
count. First projection and rewrites remain O(total messages), and the retry
fallback can still allocate an atomic full snapshot. These are in-process
synthetic HTTP measurements, not peak RSS, whole-app startup, WebView frame
time, model latency or a Go-versus-Rust benchmark.

The short 1K unchanged sample varied from 0.064 to 0.087 ms across versions.
A targeted follow-up using the same binaries, seven alternating rounds and
2,000 operations per round measured 0.0702 versus 0.0708 ms, with 625 allocations
in both versions. Both the original samples and the longer
[`warm check`](evidence/2026-11-03-history-rebuild/warm-check.json) are retained;
no small unchanged-read speedup is claimed.

```sh
python3 tools/tauri/bench-history-page.py \
  --baseline 083cad4dc651f6c6a2fbd9a541f9a9098f0029d4 \
  --output /tmp/reasonix-history-rebuild-bench
```

### Verification and remaining candidates

Full agent, control, desktopbridge and desktop-bridge race suites passed.
Additional deterministic cases cover reverse/forward chunk boundaries,
mid-build rewrites, no publication of partial candidates, bounded retries,
atomic fallback, fixed-count concurrent appends and cleared scratch references.
The original complete projector and prefix-token oracle check exact display,
usage, Unicode, privacy and fork-token parity.

The full desktop suite exposed an existing Ask/MCP fixture race: event receipt
and registered identity can precede clearing the queued flag. A test-only sink
barrier reproduces that window on 0.1.71. The fixture now waits for the exact
public scoped prompt reader and cancels/joins its goroutines before store
cleanup. Patched current and baseline tests each passed 20 race repetitions;
production prompt/permission guards and replay/owner rejection assertions are
unchanged. Existing full-repository lint baseline failures remain; scanned
finding weights did not increase from 0.1.71.

The next candidates were audited but are not implemented or assigned speedups
in this slice:

| Candidate | Next evidence needed |
| --- | --- |
| Go event publish re-parses JSON under the shared live-state lock | Mixed large tool events, parallel sessions and a mutex profile before replacing the local JSON round trip with typed deltas. |
| Rust SSE allocates a vector for each line | Complete decoder allocation/latency measurements while retaining frame caps, cancellation and resync behavior. |
| Rust Cua reply builds an intermediate JSON tree containing image strings | Typed-envelope versus current worker measurements, preserving full model images, identities, reply limits and optional-preview fallback. |

The pinned SDK, session format, provider behavior and approval policy are
unchanged. Protected 0.1.71 and 0.1.72 packages live outside the bundler cleanup
directory in `desktop/tauri/target/releases.noindex/`; each release's receipt
records package verification. Linux/Windows native acceptance and whole-app
peak memory remain unmeasured.

## Follow-up: event and reply pipelines, 0.1.73

This slice implements the three candidates identified after 0.1.72. The fixed
comparison commit is `bab3297ba129a0a8db5393e765a5638501713adb`. There is no SDK,
dependency, persisted session format, model sampling or permission-policy
change.

### Ownership and compatibility

Go Agent events still pass through the same ToWire and JSON encoding. Only
after encoding succeeds, a small typed public checkpoint update is prepared
before publication takes the shared mutex. Tool arguments/results and
reasoning are absent from that update. Publication, ledger sequencing, live
state changes and subscriber fanout remain atomic under the original lock.
Raw publishers retain the original JSON interpretation, parsed before the
lock. The wire ledger still retains the complete unchanged payload.

Text and tool names preserve JSON's per-invalid-byte UTF-8 replacement.
Preparation first takes a bounded rune prefix, avoiding a full invalid-input
rune allocation. Tool identifiers/names own their small string storage, and
answer text is copied by the existing builder. Limits, lifecycle resets,
private-content exclusion, inactive eviction, failed serialization and raw
malformed-payload behavior are checked against a frozen 0.1.72 JSON oracle.

The Rust host reuses one SSE line buffer and a local header buffer. Every
event/ignored/error/EOF/cancel path clears its line length; capacity above
64 KiB is dropped rather than retained after an exceptional large frame.
Returned BridgeEvent values own their fields. Header/frame byte limits,
global cursors, duplicate rejection, gap resync, EOF reconnect and cooperative
cancellation keep the original behavior.

The Cua worker serializes borrowed image strings directly into the reply,
avoiding the intermediate image Value trees. Small structured/action/preview
values keep their old representation. Exact compact JSON byte comparisons
check key order, source identity, full image data, null versus absent fields,
refused/error completion and original oversized-reply behavior. Crossing the
15 MiB limit still removes only optional preview, then leaves a still-oversized
original reply for the existing stop condition. No screenshot, coordinate,
input, authorization or retry decision is changed.

### Serial offline results

The runner builds everything before timing and alternates routes across five
rounds. Go event baselines are built from the exact archived source, with only
the shared public-API benchmark injected. SSE includes both actual decoders
with the host's locked serde versions. Cua legacy and borrowed constructors
are checked for identical bytes before measurement. Rust allocation counting
is separate from CPU timing. Source, runner and binary hashes, individual
samples and medians are in
[`benchmark.json`](evidence/2026-11-03-event-pipelines/benchmark.json).

Go measurements include typed Sink, wire encoding, the ledger's full payload
copy, checkpoint and optional subscriber delivery/drain. Synthetic source
setup and ring prefill are excluded. These are single-event medians; model,
socket and rendering work are excluded.

| Go event fixture | 0.1.72 | 0.1.73 |
| --- | ---: | ---: |
| Text, 1 session, no subscriber | 0.90 µs | 0.74 µs |
| 4KiB tool result, 1 session, no subscriber | 7.66 µs | 3.73 µs |
| 1MiB tool result, 1 session, no subscriber | 1.292 ms | 0.494 ms |
| 1MiB tool result, 16 sessions, 1 subscriber | 1.280 ms | 0.493 ms |

Large-event Go allocations remain approximately 2.14 MB/operation: JSON wire
and ledger copies still exist. The gain comes mainly from avoiding the local
JSON decode and shortening the shared critical section. Separate 100-operation
parallel mutex diagnostics support that interpretation; their aggregated
blocking samples are not a latency percentile or a timing gate. Raw
[baseline](evidence/2026-11-03-event-pipelines/baseline-mutex.txt) and
[candidate](evidence/2026-11-03-event-pipelines/candidate-mutex.txt) profiles are
retained separately from unprofiled timing.

SSE measurements include HTTP headers, actual Go-style id/event/data/blank
framing, BridgeEvent JSON decode and global cursor admission. Fixtures contain
public synthetic text and mixed terminal/tool frames. The 7-byte reader is a
fragmentation stress case; 8192 bytes matches the ordinary buffer scale.

| Complete SSE stream | 0.1.72 | 0.1.73 | Allocation calls per stream |
| --- | ---: | ---: | ---: |
| 10K small frames, 8192-byte reader | 4.43 ms | 3.76 ms | 110,519 → 70,007 |
| 10K small frames, 7-byte reader | 8.47 ms | 5.31 ms | 189,739 → 70,011 |
| Mixed 1MiB frames, 8192-byte reader | 2.03 ms | 1.94 ms | 11,353 → 7,225 |

Cua reply-only measurements exclude SDK dispatch, screen capture, thumbnail
calculation and model requests. The isolated Rust path includes construction
and JSON encoding; the persistent-worker pipe path adds complete Go decoding
and full image/source identity validation. Original base64 image size and
encoded output bytes are identical across routes.

| Cua reply fixture | Legacy tree | Borrowed envelope | Rust allocation requests |
| --- | ---: | ---: | ---: |
| 64KiB image, isolated Rust | 0.023 ms | 0.020 ms | 0.333 → 0.198 MB |
| 1MiB image, isolated Rust | 0.352 ms | 0.339 ms | 5.248 → 3.147 MB |
| 8MiB image, isolated Rust | 3.004 ms | 2.370 ms | 41.948 → 25.167 MB |
| 8MiB image, full warm pipe/Go decode | 17.070 ms | 16.124 ms | Go remains 8.390 MB |

The original 20-operation 1MiB pipe batches were nearly flat, at 1.476 versus
1.514 ms. A targeted same-binary follow-up with seven alternating rounds of
200 operations measured 1.451 versus 1.403 ms and 8 Go allocations in both
routes. Both sets of samples are retained in the main report and
[`pipe check`](evidence/2026-11-03-event-pipelines/pipe-check.json). No blanket
full-pipeline speedup is claimed. The larger measured benefit is reduced Rust
temporary allocation, approximately 40% at 8MiB, with a modest pipe gain there.

Go B/op and counted Rust allocation requests are cumulative, not peak RSS.
Rust realloc accounting counts the requested new capacity. These fixtures do
not establish whole-application, capture, model or WebView latency changes.

```sh
python3 tools/tauri/bench-event-pipelines.py --output /tmp/reasonix-event-bench
```

### Verification and release

Full Go race suites passed for desktopbridge, computeruse, the desktop bridge,
eventwire and billing. A pre-existing eventwire compatibility test mixed wire
serialization with a changing catalog anchor and failed identically on the
fixed baseline. It now supplies clearly synthetic CostQuote data and retains
all aliases, basis and scheduling-metadata assertions, with stronger value
checks. Production billing, prices and serializer code are unchanged.

The adapter's 28 tests include exact reply bytes and real 15MiB boundary cases;
the host's 358 tests passed with 6 existing ignored tests. SSE lifecycle tests
cover both ordinary reuse and release after large/cancelled/invalid frames.
Production clippy, frontend/build contracts and package verification are
recorded in the release receipt. No real screen capture, user input, model
request or permissions change was used. Linux/Windows native acceptance and
whole-app peak RSS remain outside this macOS batch.

The 0.1.72 rollback and 0.1.73 release are archived under
`desktop/tauri/target/releases.noindex/`, outside bundler cleanup. Completing
these three measured slices does not remove the Go core or establish that all
application performance work is finished.

## Follow-up: reply buffer capacity, 0.1.74

The borrowed envelope still grew its JSON output vector repeatedly. It now
uses a saturating image/text byte estimate plus modest metadata allowance for
initial capacity, capped by the supplied reply budget (with a small minimum).
This is only an allocation hint: escaping and structured data can exceed it,
and the original actual-byte checks remain authoritative. Preview removal
clears and reuses the first output buffer instead of allocating another one.
The complete original images and wire bytes remain unchanged.

The same-byte oracle now also covers underestimated escaping, large structured
metadata and budgets of zero/one byte. All 29 adapter tests and production
clippy passed, including the existing real 15MiB boundaries. No SDK, dependency,
approval, capture or provider behavior changed.

Five alternating rounds compare the exact 0.1.73 normal-path `to_vec` encoding
with the capacity implementation, using identical below-cap fixtures. Rust
allocation counting is separate from latency timing. The persistent pipe adds
Go decode and complete image/source validation, excluding SDK dispatch,
capture, thumbnails and models. All samples and source hashes are in
[`benchmark.json`](evidence/2026-11-03-reply-capacity/benchmark.json).

| Base64 image body | Rust requested bytes, 0.1.73 → 0.1.74 | Isolated encoding | Complete warm pipe |
| --- | ---: | ---: | ---: |
| 64KiB | 0.198 → 0.067 MB | 0.0192 → 0.0173 ms | 0.123 → 0.119 ms |
| 1MiB | 3.147 → 1.050 MB | 0.287 → 0.268 ms | 1.385 → 1.358 ms |
| 8MiB | 25.167 → 8.390 MB | 2.180 → 2.182 ms | 15.477 → 15.773 ms |

The main gain is about two-thirds fewer cumulative Rust allocation requests
for these image bodies. Large-reply latency is effectively flat; no general
pipeline or whole-app speedup is claimed. These counters are not peak RSS.
Go decode allocation remains approximately unchanged.

```sh
python3 tools/tauri/bench-reply-capacity.py --output /tmp/reasonix-reply-capacity-bench
```

The protected 0.1.73 rollback and 0.1.74 package are stored outside bundler
cleanup in `desktop/tauri/target/releases.noindex/`. Native package verification
is recorded in the archived receipt; no native input or screenshot is used.

## Follow-up: preview/metadata capacity, 0.1.75

The 0.1.74 image/text hint could still grow its output buffer when a large
observation also contained preview and structured metadata. For image bodies
totalling at least 1MiB, the hint now includes a cheap structural estimate of
result/action/preview values. It reads string lengths rather than serializing
them, visits at most 256 nodes per value and descends at most 32 levels.
Smaller images and image-free replies keep the previous sizing strategy.
Underestimation still permits normal buffer growth; actual encoded bytes,
preview-only removal and full-image preservation retain the original rules.

An initial exact-size counting serializer reduced allocations but made small
replies slower, so it was rejected. The bounded estimate avoids that extra
serialization pass. Thirty adapter tests and production clippy pass, including
escaping, underestimated/deep metadata and the real 15MiB boundaries.

Five alternating rounds compare the exact 0.1.74 normal sizing path against
the final code. Synthetic fixtures add a 48KiB preview string and roughly
128KiB of structured metadata; no image decoding or capture occurs. Source
hashes and every sample are in
[`benchmark.json`](evidence/2026-11-03-reply-metadata/benchmark.json).

| Image body | Rust allocation requests, old → new | Isolated encoding | Warm pipe/Go decode |
| --- | ---: | ---: | ---: |
| 64KiB | 0.598 → 0.598 MB | 0.084 → 0.084 ms | 0.431 → 0.405 ms |
| 1MiB | 3.281 → 1.362 MB | 0.456 → 0.367 ms | 2.004 → 1.986 ms |
| 8MiB | 25.301 → 8.702 MB | 2.682 → 2.607 ms | 20.252 → 18.652 ms |

The primary result is fewer cumulative allocation requests for large replies
with preview/metadata. Latencies vary across batches; no guaranteed whole-app
speedup or peak-RSS improvement is claimed. Small replies take the old branch.
The SDK, wire format, permissions, actions and provider behavior are unchanged.

```sh
python3 tools/tauri/bench-reply-metadata.py --output /tmp/reasonix-reply-metadata-bench
```

0.1.74 rollback and 0.1.75 packages are archived under
`desktop/tauri/target/releases.noindex/`, outside bundler cleanup. The release
receipt records signature, source and package checks; no native input is used.


## Follow-up goal: context/index and WebView audit, 0.1.76

This goal follows the scope audit: history display delivery was already
optimized, while model context validation, search/index and actual renderer
measurement still needed separate evidence. It does not mean all Go code is
migrated or all performance opportunities are exhausted.

Two confirmed Go allocation hotspots are changed:

- Provider-visible fingerprinting streams the exact legacy JSON array into
  SHA-256 one record at a time. Field order/tags, HTML escaping, raw replay
  validation and truncated digest bytes remain compatible with stored context
  checkpoints. A malformed replay record still invalidates the entire hash.
  Read-only borrowed fields and one reusable tool-call scratch replace the
  whole-transcript wire copy. Scratch is request-local, with no retained cache
  or provider data transferred to Rust. Encoder storage can still scale with
  the largest individual message; this is not a constant-memory context path.
- History document construction emits the existing V1 joined token vocabulary
  directly, avoiding a string per term and a temporary token slice. Word
  lowercasing, underscores/digits, overlapping CJK bigrams, lone CJK terms,
  ordering and counts match the existing independent `Tokens` oracle. Existing
  truncation, pinned-record exclusion, classifications, FTS schema, ranking and
  cursors are unchanged; no reindex or tokenizer-version migration is required.

Five serial alternating rounds compare archived 0.1.75 against the candidate;
setup is untimed and a complete warm-up round is discarded. Source/toolchain
and binary hashes, all samples and medians are in
[`benchmark.json`](evidence/2026-11-03-context-index/benchmark.json).

| Synthetic workload | Old → new time | Go cumulative allocated bytes/op |
| --- | ---: | ---: |
| 200-message fingerprint | 0.393 → 0.312 ms | 0.537 → 0.0011 MB |
| 10K-message fingerprint | 18.777 → 16.565 ms | 40.627 → 0.0011 MB |
| 50K-message fingerprint | 97.866 → 81.900 ms | 198.037 → 0.0011 MB |
| 10K complete covered-prefix normalize/hash | 24.019 → 19.487 ms | 69.407 → 14.748 MB |
| 1K Latin tool documents, index text | 170.534 → 132.774 ms | 63.527 → 37.800 MB |
| 1K mixed CJK tool documents, index text | 150.837 → 104.395 ms | 105.384 → 60.455 MB |

These measurements exclude model generation, network, session snapshot, disk
persist, IPC and rendering. Allocation figures are not peak RSS. Complete
prefix validation remains O(history), including required model projection and
pairing repair; it still allocates more than the isolated fingerprint.

The unchanged 10K-source FTS query control measured 19.905 → 18.527 ms with the
same 770 allocations/op. Query code is unchanged; this is not attributed as a
search speedup. Tauri currently filters loaded session/project names, whereas
historical full-text indexing is a separate path. Existing Tauri name-filter
measurements are [recorded separately](evidence/2026-11-03-context-index/name-filter.json):
200/1K/10K loaded sessions cost 0.026/0.126/1.187 ms per query in the synthetic
Node probe. It excludes render time and does not justify another cache or a
Rust IPC crossing at this stage.

```sh
python3 tools/tauri/bench-context-index.py --output /tmp/reasonix-context-index-bench
```

### Actual WebView baseline and acceptance boundary

The isolated native WKWebView runner loads the existing production frontend
and shared Transcript with `?mock=bench&bench=1`; its website store is
nonpersistent. It uses product question-navigation controls and observes the
Kernel's accepted/no-op landing transactions, never direct native scroll
assignments. Physical `scrollTop` can legitimately stay unchanged when paged
history rebases its origin, so that scalar is not used as a navigation oracle.
Changed question identity, completed transactions and visible blocks are
checked instead. Test-window activation uses ordinary LaunchServices; an
unfocused/background result is rejected. Only an exactly owned temporary
executable may be stopped during cleanup.

Three serial fresh-WebView runs completed 27 navigation transactions across
the 1,000-turn synthetic fixture: 258 sampled frames all contained visible
blocks, with at most 40 block hosts. All page identity, nonblank, framework
error-overlay, error/rejection, warning/error console and navigation checks
passed at 1200×800; snapshots were inspected. Transaction landing times were
54–83 ms. Frame callback interval P50 was 17 ms; each run had four intervals
above 50 ms, with P95 39–45 ms and a worst interval of 71 ms. The diagnostic
geometry probe itself is included in these timings.

This is a baseline, **not a renderer speedup**. The WebKit runtime reports no
Long Tasks API; rAF callback intervals cannot be called paint time, long-task
CPU duration or FPS. No render/scroll policy was changed. Profiling the slow
cold-navigation frames and larger Markdown/table/code workloads remains the
next renderer investigation; these data do not yet isolate a specific CPU
hotspot that warrants changing the guarded window/anchor implementation.
The browser mock adapter is used, so these figures exclude the Tauri shell,
Go/Rust IPC, model/network wait and real-history loading. They do not accept
physical native wheel/trackpad input: the old local wheel host did not deliver
input in this environment and its failed runs were excluded. The sustained
native-input CI gate and other OSes remain separate acceptance conditions.

The existing native CI assertion contract also records independent rAF cadence
and geometry-probe cost, with unchanged sustained-workload pass gates. Its
local micro gate now additionally requires real movement, mounted coverage,
the existing mount budget and zero stale/reader-owned programmatic writes.
It is never presented as a successful input gate merely because frames ran.

Raw native samples, runtime identity and exact production asset/probe hashes
are in [webview.json](evidence/2026-11-03-context-index/webview.json).
Browser plugin was unavailable; the existing Playwright/installed-Chrome
transcript browser suite separately passed selection, real wheel traversal,
covered range, session replacement, safety, composer resize and IME checks.
No new browser dependency was installed.

```sh
# Existing production frontend build required; macOS only, no native input.
python3 tools/tauri/bench-transcript-native.py --output /tmp/reasonix-webview-measurement
# Run in desktop/frontend using the already installed tsx dependency:
node --import tsx bench/workbench-search.ts
```

### Review, validation and remaining scope

The complete agent/provider/retrieval/historycatalog race suites passed (agent
285.150 s), with vet passing. Independent differential fuzz runs passed
128,831 token-text and 85,976 fingerprint inputs. Existing projection restart,
legacy migration, system refresh, pinned provenance, signed reasoning and
provider isolation tests remain authoritative. Full `test:transcript`,
`test:transcript-browser`, native contract tests and build-contract checks
passed. Repo-lint debt totals and per-file weights match the previous audit;
the existing overall debt ceilings were not changed or represented as clean.

The backend slice was reviewed and committed separately as `f44dc2e69`.
0.1.76 packaging will use a clean final source commit, verify bundled code and
notices, and protect the archived 0.1.75 rollback outside bundler cleanup.
No install, TCC reset, push, paid model, capture or other-OS acceptance is part
of this release. The achieved goal is the measured allocation fixes plus a
reproducible search/renderer audit, not completion of every scenario in the
original Rust migration table.


## Follow-up: renderer content/placement isolation, 0.1.77

The previous native baseline retained long cold-navigation frames. Chrome
CPU/DevTools diagnostics located repeated content construction and DOM updates
under React's layout/position commits. A single traced run is not a benchmark:
complete task duration was effectively flat (940.3 → 948.2 ms), although script
and individual React commit samples suggested avoidable work. The diagnostic
[summary and raw trace hashes](evidence/2026-11-03-render-content/profile-summary.json)
are kept separately from native timing evidence.

A memoized semantic-content child now sits under each existing block host.
Position/index updates still reach that host immediately; unchanged block,
tab and renderer references reuse its content. New content, callback or tab
props render normally. There is no custom equality shortcut, semantic hash
cache, new DOM wrapper, persistent transcript cache or altered key. This
avoids rebuilding message elements when only the window's placement changes.
Context/subscription updates in descendants retain their normal React paths.

The measurement ledger also accepts a lazy estimate fallback. A published DOM
size now bypasses text-height estimation; an unmeasured or merely staged size
still uses the current estimator. Retiring the real measurement restores that
fallback. Staging/publication, window origin, native ownership and the single
physical writer are unchanged. The block mount cap stays 40 and bottom stays
4px. No observer is skipped and no safe-mode or coverage gate is relaxed.

The new deterministic DOM test verifies unchanged-content render counts across
successive placements, exact native block/row identity, committed style/index,
focus and selection endpoints, content patches, current action closures, tab
replacement and new block identity. It is included in `test:transcript` and
ordinary test typechecking. Existing materialization/Kernel/selection races,
production build gates and full browser regressions remain required.

### Serial native comparison

Production 0.1.76 assets were copied from the clean `e12e0b909` build before
candidate compilation. The runner uses the same probe for both directories,
checks exact asset hashes and rejects any source/build mutation. Five old/new
rounds alternate route order; an entire warm-up pair is excluded. Compiler,
launch and activation settling are outside timed navigation. A startup delay
allows ordinary LaunchServices activation to complete, but success still
requires foreground focus/visibility and every original geometry gate.
An earlier background warm-up failed and was discarded as a whole run; it was
not counted or accepted by changing the pass conditions.

Each version completed 45 product question navigations and 430 sampled frames
in fresh nonpersistent 1200×800 WKWebViews. Page identity, meaningful content,
framework-overlay, warning/error console, runtime errors, screenshot and
interaction gates passed. Samples and source/build hashes are in
[comparison.json](evidence/2026-11-03-render-content/comparison.json).

| Native synthetic 1K-turn workload | 0.1.76 | Candidate |
| --- | ---: | ---: |
| Navigation landing median | 67 ms | 60 ms |
| Median of each run's rAF-interval P95 | 43 ms | 37 ms |
| Worst sampled rAF interval | 75 ms | 73 ms |
| rAF intervals above 50 ms | 20 | 20 |
| Empty sampled viewports | 0 | 0 |
| Maximum mounted block hosts | 40 | 40 |

The modest median improvement does not eliminate cold-navigation long frames.
These are shared production-renderer/mock-adapter measurements, not Tauri IPC,
model/network latency, physical wheel input or real-history data. The probe's
geometry work is included; rAF cadence is not paint time, CPU long-task duration
or FPS. Larger Markdown/table/code fixtures and isolation of the remaining
cold-load React/layout work remain future renderer profiling targets.

```sh
# Build each source version separately first. Keep dependencies locked/offline.
python3 tools/tauri/bench-transcript-comparison.py \
  --baseline-dist /tmp/reasonix-0176-dist \
  --baseline-commit e12e0b909fed25909258fc4bc09623ac784c07b7 \
  --candidate-dist desktop/frontend/dist \
  --output /tmp/reasonix-native-comparison
```

The standalone native runner also accepts `--frontend-dist`; its default and
all earlier invocation paths remain unchanged. No new dependency, SDK pin,
permission, native input or model call is introduced. 0.1.77 packaging uses the
clean reviewed commit and archives outside DMG bundler cleanup, retaining
0.1.76 as rollback.


## Follow-up: stable live structural dependencies, 0.1.78

The row-model contract already says it depends on the presence/completion of
live text, while message descendants consume the actual stream through
`LiveStreamContext`. The component's memo nevertheless depended on complete
text/reasoning strings. Every text-only delta therefore created a new flags
object and invalidated turn models, rows and their derived projections even
when the history and row structure were unchanged.

`useTranscriptLiveFlags` now computes answer/reasoning presence before memoizing
on stream ID, those booleans and reasoning completion. The raw snapshot still
reaches the context and subscribers. Initial text/reasoning appearance,
completion, stream identity, settlement/discard, running state and immutable
history changes retain their necessary rebuilds. This adds no cache of
conversation bodies or mutable bridge records and changes no storage, native
writer, observer or geometry ownership rule.

The new regression checks 120 successive answer/reasoning updates: structural
identity stays stable while every current raw value reaches a descendant.
Whitespace-only answers, completion, new IDs, removal and presence changes
remain observable. The actual Transcript test also checks current visible
answer text and native active-block identity. Both tests are in the full
Transcript script and ordinary test typechecking. Production hooks/types/
CSS/single-writer/size gates and the complete existing Transcript suite passed.

### Isolated structural compute

Five serial alternating rounds compare the exact former dependency strategy
with the production hook, using real turn/row builders under React/jsdom.
Initial model construction and a warm-up pair are excluded. The timed phase
contains 80 updates whose presence/completion/ID are already stable. Every
case retains identical row counts; redundant structural rebuilds are 80 → 0.
This is isolated model work, not DOM/layout/Markdown parsing or native latency.
Raw samples, source/script hashes and Node version are in
[model.json](evidence/2026-11-03-live-flags/model.json).

### Full-page browser stream comparison

The old production assets come from clean `6fbbeb2c8` (0.1.77). Three alternating
rounds plus a discarded warm-up use fresh installed-Chrome contexts and the
same fixed browser-mock stream. The windowed case loads 998 historical blocks;
the heavy Markdown fixture's current page has 16 semantic blocks, including
roughly 500KiB of Markdown/table source and a roughly 300KiB code example.
Setup/parsing is awaited before the timed stream. All external HTTP origins
are blocked and any attempted external request fails the run. No real model,
provider key, native bridge, tool execution or filesystem write is involved.

| CDP main-thread median during synthetic stream | 0.1.77 | Candidate |
| --- | ---: | ---: |
| Long history: script duration | 2966.440 ms | 944.107 ms |
| Long history: total task duration | 3769.049 ms | 1627.308 ms |
| Heavy Markdown/code: script duration | 2103.916 ms | 605.992 ms |
| Heavy Markdown/code: total task duration | 2684.526 ms | 1250.961 ms |

All measured samples visibly progressed, contained no empty viewport samples,
and settled within 4px of the physical bottom. Warning/error console,
framework overlay, page/runtime, expected reply and mount-mode gates passed.
Windowed completed blocks stay ≤40, with at most one additional active block;
the full-DOM Markdown page keeps its existing policy. Source and asset changes
invalidate the comparison. The complete evidence is
[browser.json](evidence/2026-11-03-live-flags/browser.json).

These are main-thread cumulative durations, excluding worker CPU. rAF P95 is
effectively unchanged around 16.8ms. The mock's emission timers share the UI
thread, so old UI work can delay the fake producer itself; its wall-time
change is not a model-generation or network speed result. Different counts
of sampled text values reflect rAF coalescing and stream duration, not missing
final text. The independent 120-update context test checks every value.
The diagnostic viewport probe is included in both routes' CPU work.

### Actual WKWebView correctness

The same current production assets and stream probe passed fresh
nonpersistent 1200×800 WKWebViews in both cases. Long history recorded 315
frames/136 visible text changes, heavy Markdown 306 frames/126 changes; both
had zero empty sampled viewports, clean console/runtime checks and final
bottom distance 0. Source, asset and runtime identity are in
[native-windowed.json](evidence/2026-11-03-live-flags/native-windowed.json) and
[native-markdown.json](evidence/2026-11-03-live-flags/native-markdown.json).
These are candidate functional runs, not paired native CPU/FPS comparisons.
No physical keyboard/wheel input, OS capture, TCC change or real model call is
accepted by these fixtures. Browser plugin was unavailable; browser validation
uses the project's existing Playwright and local Chrome.

```sh
# desktop/frontend, existing locked dependencies only:
node --import tsx bench/live-model.ts
node bench/live-stream.mjs --baseline /tmp/reasonix-0177-dist \
  --output /tmp/reasonix-live-stream-comparison --rounds 3
# Repo root, production frontend already built, macOS:
python3 tools/tauri/bench-transcript-native.py --output /tmp/reasonix-live-native \
  --rounds 1 --probe-script tools/tauri/bench-transcript-stream.js --fixture windowed
```

The native runner's default question-navigation path remains unchanged;
`--probe-script`/`--fixture` select these explicit test-only probes. This slice
improves streaming computation and does not complete cold-history navigation,
all renderer profiling, or the full Go-to-Rust migration. 0.1.78 packages use a
clean reviewed commit and keep the archived 0.1.77 rollback outside bundler
cleanup.

## Follow-up: reuse mounted viewport measurements

A Chrome CPU profile of the 0.1.78 synthetic 1K-turn question navigator
showed repeated layout reads in the window's measurement effect and in the
Kernel hook. The window now samples mounted block rectangles once for both
visibility and size, then matches them to the painted items in prefix order.
Bottom-distance rendering reads only the scroller dimensions. Anchor and
coverage work still reads fresh block coordinates, and publication still
rechecks native scroll progress before admitting measurements. Scroll writes,
generation, mount budget, and geometry publication rules stay the same.

In one separate instrumented Chrome replay, block rectangle reads across
fixture setup and nine jumps went from 11,233 to 6,622. Instrumentation also
counts the test probe's reads; those samples were excluded from timing.
Five serial alternating Chrome rounds (warm-up pair excluded) showed median
main-thread script duration of 523.3 → 519.6 ms and total task duration of
944.9 → 904.0 ms. Both include fixture setup; neither measures model speed.

Five serial alternating native WKWebView rounds compared the production
0.1.78 assets from `fde7a5d2b` with the candidate using
`tools/tauri/bench-transcript-comparison.py`. Each build completed 45 jumps
and 430 sampled frames, with zero empty viewports and at most 40 mounted
blocks. Median landing was 60 → 58 ms, median run rAF P95 was 36 → 35 ms,
and intervals above 50 ms were 20 → 21. The worst landing was 70 → 96 ms.
The native results do not establish a consistent latency or long-frame
improvement. The tests use synthetic history and do not measure real
history I/O, model latency, Tauri IPC, or native paint time.

Production build, test typechecking, deterministic transcript tests, and the
Chrome selection, scroll, and composer regressions passed. The separate
cross-browser reader replay did not start because its pinned Playwright
browser binaries were missing; the native WKWebView comparison ran separately.

## Follow-up: skip an unused sampling fingerprint

Ordinary requests below the context fold threshold still prepared a
maintenance fingerprint over all visible messages. The fingerprint only
affects compression and failed-view backoff. The request now skips it when
there is no blocking receipt and no forced maintenance. A failed or blocked
view still uses the original fingerprint and retry rules.

Apple M4, Go 1.27.3, five alternating runs after warm-up. The baseline was
`0292dcb79` with the same benchmark harness; only `context_manager.go` changed
in the candidate. Values are median local request preparation, including the
model-visible projection and admission. The cases do not call a model, encode
the provider's HTTP body, or include any network time.

| Synthetic request | Before | After |
| --- | ---: | ---: |
| 41 messages | 0.103 ms | 0.069 ms |
| 1,001 messages | 2.362 ms | 1.739 ms |
| 201 messages and a 2 MiB image data URL | 2.132 ms | 0.333 ms |

```sh
go test ./internal/agent -run '^$' -bench '^BenchmarkPrepareSamplingRequest$' -benchmem -benchtime=300ms -count=5
```

The receipt regression keeps same-view backoff in force and checks that a
changed input on a later turn can reset it. The related context-manager race
tests passed. First-token latency still includes provider and network time;
these measurements establish only the change on the local side.

## Follow-up: history search and viewport movement

Cursor pages in the history catalog still rank every FTS match, but the
temporary ranked table now carries only the keys used for sorting. The result
metadata is loaded after choosing the page. BM25 ranking, scope filters and
the full cursor order are unchanged. With 10,000 synthetic sessions and a
50-row page on Apple M4 (five runs per version), median cursor-page time was
26.12 → 21.58 ms. The first page was 16.24 → 16.21 ms. The single-row page
regression compares every returned field and the full order against the
unpaged result, including ties. History catalog, history and retrieval race
tests passed.

```sh
go test ./internal/historycatalog -run '^$' -bench '^BenchmarkWarmSearchTenThousandSources$' -benchmem -count=5
```

An incremental catalog update now reads and validates the display index once
to get both the tail boundary and its byte ranges. Revision, digest and
transcript size must still match before the tail can enter SQLite. A regression
with a matching revision and size but a stale digest verifies that the catalog
rejects the fast path and rebuilds from the original records.

The real catalog append path on Apple M4, with SQLite and synthetic history,
measured 0.268 → 0.188 ms at 100 messages and 8.423 → 4.511 ms at 10,000
messages (medians of five alternating rounds, 30 operations per round,
`GOMAXPROCS=4`). The long case dropped from 8.21 to 4.11 MB of cumulative
allocation per append. This measures an append of one message, excluding
transcript persistence, initial index creation and startup.

```sh
GOMAXPROCS=4 go test ./internal/historycatalog -run '^$' \
  -bench '^BenchmarkAppendDisplayTail$' -benchmem -benchtime=30x -count=1
```

A separate first-search benchmark opens an empty on-disk catalog, indexes a
persisted transcript of 10,002 messages (including 2,500 tool results), then
verifies the count, order and digests of the first complete search. Five
alternating samples per build on Apple M4 compared `ab07af612` with
`765b1d878`. Median cumulative allocation fell from 287.5 to 241.4 MB and
allocation count from 2.41 to 0.92 million. Wall time was 575.9 → 547.5 ms
with overlapping samples, so this does not establish a startup speedup.
On the candidate, opening and the first query took about 2.18 and 0.25 ms
respectively; the initial scan took about 545 ms. The scan profile attributes
about 36% of CPU samples and 71% of allocated bytes to session loading. This
starts with an empty catalog, with no attempt to evict the OS file cache.

```sh
GOMAXPROCS=4 go test ./internal/historycatalog -run '^$' \
  -bench '^BenchmarkColdCatalogFirstSearch$' -benchmem -benchtime=2x -count=5
```

The model-visible projection already supplies its own message slice. Context
preparation now passes that slice through instead of copying every message
slot again. Nested values are still read-only. The snapshot regression mutates
the returned slots and checks that canonical history, the compressed view and
its live tail are all intact. With the same sampling benchmark, five alternating
runs on Apple M4 (`GOMAXPROCS=4`) reduced long-case allocations from 4.22 to
3.63 MB per request; the short and image cases also dropped about 14%. Latency
changed only 1–3% in this run, so these results support the allocation saving.

The renderer keeps a validated copy of the virtualizer's position table until
the table is rebuilt. The viewport still checks range coverage on each move;
size publication creates a new snapshot even when the total height does not
change. The retained range now compares the complete ordered key sequence,
so a same-length replacement in the middle cannot reuse a removed block's
placement during native input. Deterministic tests, production build and the
Chrome scroll/selection/composer suite passed.

Five serial alternating 1200×800 WKWebView rounds on a synthetic 1,000-turn
transcript (warm-up excluded) compared the frontend from `0292dcb79` with the
candidate. Navigation median was 55 → 54 ms and the median of the per-run rAF
P95 intervals was 33 → 32 ms. The worst sampled interval was 71 → 59 ms,
but intervals above 50 ms rose from 16 to 18. Both builds had zero empty
viewports and stayed within 40 mounted blocks. These results show no clear
end-to-end latency change. The probe uses product question navigation via DOM
events, and this WKWebView lacks the Long Tasks API. rAF cadence is not paint
time, native wheel latency, or a Tauri IPC measurement.

Five separate alternating Chrome CDP rounds with the same built assets and
synthetic workload measured median cumulative script time of 443.65 →
413.86 ms and layout time of 91.91 → 82.68 ms. Task time was 793.40 → 757.21 ms;
Long Tasks entries across all five runs were 12 → 14. These figures include
fixture setup and probe work. The Chrome reduction in script and layout cost
does not establish that long frames fell or that WKWebView paint got faster.

The native reflow probe also asks an AppKit host to resize its own WKWebView
window between 860 and 1,200 points, with a fixed height of 800. Five
alternating rounds using independently rebuilt assets from `0292dcb79` and
`765b1d878` each measured 30 resizes of the 1,000-turn fixture. The median
request-to-stable time was 83 → 83 ms and median resize-event-to-stable time
was 38.5 → 39.0 ms. Both builds kept the reading anchor at 0 px drift, had
no blank sampled viewports and mounted at most 40 blocks. Stability requires
four equal geometry samples; the numbers include that sampling floor and do
not isolate layout time or paint. This showed no clear reflow speedup.

```sh
python3 tools/tauri/bench-transcript-comparison.py --native-resize \
  --baseline-dist /path/to/baseline/dist --baseline-commit 0292dcb79 \
  --candidate-dist /path/to/candidate/dist --candidate-commit 765b1d878 \
  --rounds 5 --output /tmp/reasonix-native-reflow
```

For local macOS wheel validation, serve a built frontend on loopback and run
the native fixture in manual mode from `desktop/`. When the window displays
the ready title, scroll down inside the transcript. It waits up to 45 seconds
and only passes after trusted wheel input, forward motion, and the mount and
coverage checks. It does not synthesize input in this mode.

```sh
# From the repository root, in separate terminals:
pnpm --dir desktop/frontend exec vite preview --host 127.0.0.1 --port 4173 --strictPort
cd desktop
REASONIX_NATIVE_SMOKE_MANUAL_WHEEL=1 go run -tags reasonix_transcript_smoke \
  ./cmd/transcript-native-smoke -result-file /tmp/reasonix-native-wheel.json
```

One manual run received 40 trusted wheel events. The viewport moved from
24 to 8,846 px, with full coverage across 330 sampled frames and a maximum
of 40 mounted blocks. The run failed the strict write check. The earlier
probe recorded 37 accepted writes near wheel events without identifying the
source. The probe now reports a separate count for one synchronous
`nested-scroll` handoff per trusted, cancelled wheel and continues to reject
other reader writes and stale generations. The updated probe passed on macOS
with 35 trusted wheel events, including two synchronous handoffs and zero
prohibited or stale writes. The viewport moved from 24 to 7,677 px with zero
blank viewports in 182 samples and at most 40 mounted blocks. This single
manual run checks interaction correctness on the fixture. The frame sampling
intervals include probe work and do not isolate paint.

## Follow-up: Go SSE framing and native event delivery

The bridge now reuses a frame buffer per SSE subscription and drops buffers
larger than 128 KiB. The regression compares the full encoded bytes against
the original writer, including escaping and the largest sequence number.
Replay order, flush timing and cursor handling are unchanged.

Five single-CPU Go runs on Apple M4 measured a 32 B payload at 464 → 349 ns
and a 64 KiB payload at 47.0 → 26.1 µs. Cumulative Go allocation for the latter
dropped from about 144 KiB to 202 B per frame. These are encoding measurements,
not process memory or UI latency.

```sh
python3 tools/tauri/bench-event-delivery.py --help
```

The native harness passes synthetic events through the Go sidecar SSE handler,
Rust cursor and Tauri event plugin to a real WKWebView listener. All 920 frames
in the baseline and buffered runs arrived in order, with identical byte counts
for each workload. Some first callbacks took 49–61 ms after Rust emission on
coarse wall-clock timestamps, while adjacent WebView callbacks were 0–2 ms.
The timestamps do not isolate one-way IPC latency, and the fixture excludes
React and model I/O. The native run does not establish an end-to-end gain.

A follow-up varied listener registration and startup, with an optional
marker queued on the same native main-thread route immediately after the
first dispatch. All 2,304 burst events from the 24 follow-up samples arrived
in order. With only the event listener, five of six cold samples registered
in 1–2 ms and waited 50–68 ms for the first JavaScript receipt. With the two
production-style listeners, all six samples waited 48–55 ms for the second
registration and then received the first event in 0–1 ms. Across the two arms,
the interval from DOM ready to first event on the WebView's own clock was
53–71 ms and 51–57 ms respectively. In the slow single-listener samples with
the extra marker, the host executed it within 0.023 ms. That rules out a long
wait before that native queue checkpoint in those samples; it does not isolate
the remaining WebKit and JavaScript scheduling. No production startup or event
protocol change was made from this experiment.

```sh
python3 tools/tauri/bench-event-delivery.py --output /tmp/reasonix-event-listener-run \
  --workload burst --phase single --phase early --main-thread-marker both --rounds 3
```

The Rust reader keeps an open SSE connection when the socket read times out
between complete lines. In a real loopback test, the Go-style stream goes
quiet for one second and the fixture releases the next frame at the timeout
boundary. The old reader reopened the connection and admitted that frame
about 105.5 ms later. The fixed reader used the same connection and admitted
it in about 0.25 ms. Partial-line timeouts still close the stream so a replay
can resume from the last complete cursor; HTTP header errors, EOF, and
cancellation keep their existing handling. This test targets the old
reconnection window and does not measure typical event or renderer latency.

## Follow-up: model waiting and Cua permissions

The [model timing trace](MODEL_REQUEST_TIMING.md) attributes local request
preparation, HTTP transport, retry waits, and first meaningful output across
three adapters. It separates decode from the agent's first publication.
The actual CLI and Preview bridge verified both boundaries against loopback
fixtures. These checks exclude WebView paint and live provider latency.

The [local Cua diagnostic](../../desktop/cua-runtime/README.md#local-macos-latency-diagnostic)
passed five foreground samples after one warm observation. The signed QA
bundle used the pinned driver 0.38.0 and operated on its own native window.
Each sample verified a new PNG capture, a unique accessibility button with a
valid image position, and exactly one increment of the fixture button counter.
The first launch stopped at the foreground check before clicking. The next
launch ran with the QA window in front. The scoped Accessibility and Screen
Recording grants were removed after testing, and preflight confirmed that
all three access checks returned false.

| Measured phase | Median | Maximum |
| --- | ---: | ---: |
| Observe to verified click | 632.1 ms | 691.9 ms |
| Observation worker and pipe | 130.2 ms | 171.1 ms |
| Observation reply JSON decode | 0.360 ms | 0.414 ms |
| PNG metadata validation | 0.163 ms | 0.299 ms |
| Fixture accessibility label lookup | 0.059 ms | 0.080 ms |
| Click request to fixture callback | 149.1 ms | 155.9 ms |
| Click worker and pipe | 500.6 ms | 518.8 ms |

The click callback and worker wait overlap. The SDK foreground coordinate
path retains up to 300 ms of synchronous window-change reporting after
delivery. It also includes platform input pacing and local checks. Keep
foreground reporting so a returned click can include an opened menu, dialog,
or window before the next action. Background mode already uses the SDK's
detached reporting path. This series provides a baseline for the foreground
path on one native fixture. The separate offline comparison measures reply
and thumbnail optimizations. The fixture covers local accessibility
recognition and leaves general OCR and other applications outside its scope.
