# P0–P2 delivery hardening

Scope authorized on 2026-11-07. This record distinguishes implementation,
automated regression and native package acceptance; a source check does not
imply an installed application has passed.

## Acceptance checklist

- [x] P0: ES2021-compatible test types, review existing changes by subsystem,
  run relevant regression gates and retain a reversible source baseline.
- [x] P1: validate local chart image references at final delivery, checking
  workspace confinement, existence and decode through the shared image path;
  bounded recovery, with explicit failure rather than unbounded retries.
- [x] P1: show bounded current-session model timing and serialized request
  bytes in diagnostics; preserve session ownership, missing values and retries.
- [x] P2: generate a machine-readable build receipt linking source identity,
  configuration, phase timings, verification and exact artifact hashes.
- [x] P2: make chart decoration repeatable and test real Mermaid rendering
  with long titles, dense labels, theme, resize and zoom.
- [x] Run integrated regression and rendered QA, update version/progress
  documentation, record limitations and commit reviewed changes locally.

## Constraints

Go remains the default terminal backend. No automatic installation, remote push
or public release is part of this goal. Existing user changes are retained.
Builds and QA use the configured external storage in space mode and Node 24+.
Browser plugin is not available; rendered validation uses existing Playwright.

## Accepted implementation

Implementation and QA source: `e4d5fbe945e2e1e9f13ac907b700502e16eb67da`.
The acceptance update following that commit changes documentation only.
Previously uncommitted storage, image/SVG, chart-prompt and terminal changes
were reviewed, retained and committed with the new hardening work.

The type regression now uses ES2021 array indexing. The cancellation regression
waits for actual provider entry, retains the 500 ms provider-cancellation gate
on an ephemeral run, and separately verifies that a persistent cancellation's
transcript and interrupted outcome are on disk before return. Both cases passed
ten repetitions. Production persistence was not made asynchronous to meet a
test timer. Integrated Go package execution is serial to reduce external-disk
contention.

Final image delivery checks parse Markdown syntax, ignoring examples in code
fences. They validate at most 16 distinct local references in a bounded answer,
using the same confined reader and bounded decoder as the client. Original
image-file links require owned regular files; this permits a valid original SVG
download when rasterization is unavailable. Invalid previews receive one repair
round, then an explicit failure. Remote URLs are not fetched. These checks do
not infer whether missing prose should have contained a chart or prove numerical
correctness; the chart policy and final visual inspection remain necessary.

**Settings → Diagnostics → Model request diagnostics → Refresh request records**
shows the current controller's latest 256 numeric samples, including request
body bytes, HTTP status/attempts and tool durations. A timing-only authenticated
route avoids reading conversation content. The native IPC projects an allowlist.
Missing values remain unknown, phase durations are not added together, and
controller replacement installs a new buffer and both host callbacks.

Chart decoration is repeatable, preserves an accessible full title while
ellipsizing long visible titles, and refreshes label visibility after zoom,
resize and pan. Geometry callbacks are cancelled with their component owner.
SVG sizing prevents a maximum-height preview from clipping its axes; decoration
failure retains the ordinary drawing. Browser tests use the real React,
Mermaid, pan/zoom and styles, with only diagnostic IPC mocked. They check long
titles, 28 date categories, light/dark, 1440/390 px, repeated decoration, zoom
out/reset, fullscreen/Escape, label overlap and clipping. Page identity,
meaningful content, absence of framework overlays and console health passed.

## Verification and package

Machine-local evidence is retained at:
`/Volumes/Reasonix-Build-Storage.noindex/reports/p0-p2-20261107-e4d5fbe94/`.
Its `acceptance.json` links the following receipts and exact artifact hash.

| Gate | Result / retained evidence |
| --- | --- |
| Go affected packages, full suite | Passed; `go-browser/go.log` |
| Browser matrix | Passed; `go-browser/browser.log`, `screenshots/` |
| Rust host | 363 passed, 6 explicitly ignored; `rust/rust-host.log` |
| Rust terminal | 14 passed, 2 explicitly ignored; `rust/rust-terminal.log` |
| Build contract, full transcript and Tauri suites | Passed; `ui-regression/verification.json` and logs |
| Production types, hooks, CSS, ownership and bundle gates | Passed in the exact package build; `build-receipt.json` |
| Native private-profile parallel smoke | Passed; `native/receipt.json`, `native/native.log` |
| Strict app signature and DMG integrity | Passed in `build-receipt.json` |

Go/browser verification used clean commit `67dc20c6e`; the only subsequent
implementation changes are the opt-in native fixture guards in two Rust files,
which received the full Rust rerun on `e4d5fbe94`. The final UI regression and
package were also verified against `e4d5fbe94`. Successful retained receipts
confirm unchanged source throughout their execution.

The installed-package smoke used a fresh external private profile and loopback
provider, with two running owners, independent cancellation, scoped settings
application, background-task quit, two matching model-output publications and
normal sidecar cleanup. Both serialized request bodies measured 30,967 bytes.
Fixture admission checks canonical `core/tmp` layout, current ownership and
0700 directories instead of requiring a specific disk. Takeover profiles,
symlinks, nonprivate directories and real provider credentials are refused.

The archived installer is
`desktop/tauri/target/releases.noindex/p0-p2-20261107-e4d5fbe94/Reasonix Tauri Preview_0.1.0_aarch64.dmg`
(43,626,801 bytes), SHA-256
`904d10bdce35f9fb5642b5cd614e6e6db5f0c646cb4c402820b5e0e802ce9d05`.
It is a macOS ARM64 isolated Preview with local ad-hoc signing. The native
smoke executable hash matches the exact signed executable in the build receipt.
The current installed Cua edition was not replaced. Apple notarization and
new Windows/Linux native acceptance are outside this goal.

The source-change gate also rejected an intermediate build after its source
changed, despite successful compilation/signature/DMG checks. Its failed receipt
is retained as `rejected-source-change.json`; that intermediate is not the
accepted candidate. The final build started and finished clean on `e4d5fbe94`.
Managed caches were reused; native temporary profiles clean up on exit. Small
receipts, logs, screenshots and the accepted installer are retained.
