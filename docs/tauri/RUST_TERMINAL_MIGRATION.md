# Desktop terminal Rust pilot

The macOS pilot moves PTY execution into an optional, separately signed Rust
worker. The Go bridge still selects the approved shell, working directory, and
sanitized environment, and owns session authorization, request idempotence,
terminal limits, output offsets, and the event stream. Wails still uses its
existing Go backend. A bridge chooses the backend at startup. An explicit
Rust selection requires the exact worker beside that bridge; it does not
replay requests through Go on failure.

The private worker exchanges raw terminal bytes on stdin and stdout. Separate
inherited pipes carry the start, resize, and exit records. The worker launches
one controlling PTY, monitors control-pipe loss even during backpressure, and
reaps its own shell. Terminal bytes still go through the same output buffer and
display contract. The startup request is never sent on the HTTP or WebView
interface.

## Compare both backends

From the repository root, build the two executables into an empty directory:

```sh
fixture=$(mktemp -d)
cargo build --locked --offline --release \
  --manifest-path desktop/terminal-runtime/Cargo.toml --target-dir "$fixture/cargo"
cp "$fixture/cargo/release/reasonix-terminal-runtime" "$fixture/"
go build -o "$fixture/reasonix-desktop-bridge" ./cmd/reasonix-desktop-bridge
for backend in go rust; do
  REASONIX_TERMINAL_BRIDGE_TEST_BIN="$fixture/reasonix-desktop-bridge" \
    REASONIX_TERMINAL_TEST_BACKEND="$backend" \
    cargo test --locked --manifest-path desktop/tauri/Cargo.toml \
    terminal::tests::actual_bridge_pty_end_to_end -- --ignored
done
REASONIX_TERMINAL_TEST_RUST_WORKER_BIN="$fixture/reasonix-terminal-runtime" \
  go test ./internal/terminalprocess -run '^$' -bench '^BenchmarkTerminalProcess$' \
  -benchmem -benchtime=30x -count=5
```

The host integration test uses a fresh profile, a real shell, and the same
requests for both backends. It checks process parentage, resize, request
deduplication, session isolation, model replacement, close, and signed exit
codes. The benchmark measures spawn, terminal readiness and close together,
and separately measures a single byte round trip to a warm PTY. The Rust arm
includes the worker transport. These timings exclude xterm rendering.

On Apple Silicon, both real backends passed the client integration test and
the Go controller's model, settings, and failed-rebuild retention tests. The
Rust path also passed 20 race runs of the worker adapter tests. Closing a
backpressured Darwin PTY signals the owned process group, releases the master,
and then waits for reaping. Keeping the master open while waiting sometimes
left the shell stuck in exit with unread output. Killing the Go owner in the
isolated fixture closed the worker's control pipe and reaped the owned shell
and its child. Forcibly killing the worker itself can bypass its cleanup, and
the adapter reports uncertainty in that case.

Five serial alternating pairs, after discarding a warm-up pair, measured 40
spawn/ready/close operations and 600 byte round trips per backend in each pair.

| Synthetic PTY path | Go median | Rust worker median |
| --- | ---: | ---: |
| Spawn, readiness and close | 6.42 ms | 16.08 ms |
| Warm single-byte round trip | 8.85 µs | 21.93 µs |

This comparison supports keeping the Go default. The separate worker provides
a migration boundary at the cost of another process and pipe transport.

The [optional pilot package](../../desktop/tauri/README.md#macos-rust-pty-试点)
has a separate bundle identity. Run the native integrated terminal smoke with
`--backend rust` to pass the opt-in to its owned test app. Keep the Go default
until shutdown, fault handling, and real Linux PTY and Windows ConPTY runs
have their own results. Removing the terminal HTTP/SSE route belongs to the
next phase, once Rust owns the terminal lifecycle and its output recovery.

## Rust session manager

The macOS pilot also accepts `REASONIX_DESKTOP_TERMINAL_BACKEND=rust-manager`.
The Go bridge retains an exclusive controller lease for each session manager.
The same Rust manager and shell survive a verified controller replacement.
Go still resolves the shell, canonical working directory, and sanitized
environment before sending a launch request. The Rust manager owns terminal
identity and ordering, input backpressure, output byte offsets, the 128 KiB
snapshot, and process cleanup. An uncertain request closes the private
manager connection and is never replayed through another backend.

The `rust-manager` backend sends typed terminal events through a bounded
private pipe and the Go bridge republishes them on the existing SSE stream.
It remains available alongside the original Go and Rust PTY worker modes.

Run the same host test with `REASONIX_TERMINAL_TEST_BACKEND=rust-manager`
or the native package smoke with `--backend rust-manager`. The host
acceptance checks the process chain as well as shell behavior, so it cannot
pass by silently using the previous PTY backend. The worker suite checks a
256 KiB raw stream, exact byte offsets and bounded snapshot, and cleanup
after forcefully terminating the manager process.

## Direct terminal data transport

The pilot accepts `REASONIX_DESKTOP_TERMINAL_BACKEND=rust-direct`.
Go still admits session access and shell creation, applies the launch policy,
and owns the manager lifetime. It supplies shell options and issues a
capability to the native host over the authenticated control API. The
capability and socket path stay outside WebView responses. The private Unix
socket carries terminal lists, input, resize, rename, close, output
snapshots and live output/exit events between Rust processes.

This mode does not register the legacy HTTP data routes or publish terminal
events to Agent SSE. Go synchronously revokes the capability before controller
replacement and issues a fresh one only for the admitted owner. A mutation
already accepted into the old PTY input queue can finish. New requests under
the revoked capability fail, and the host never automatically resends an
uncertain input. Reconnecting registers the new subscriber before reading the
list and recovering output by byte offset. A blocked subscriber is
disconnected independently of the PTY and of Agent event delivery.

Use `REASONIX_TERMINAL_TEST_BACKEND=rust-direct` with the host integration
test or `--backend rust-direct` with the native package smoke. The host test
checks a stale capability after controller replacement, preserved shell PID,
private event delivery without an Agent sequence, and disabled legacy
data routes. The Go default remains in place until native platform and
performance gates have been reviewed.

## Linux PTY and Windows ConPTY

Build the isolated pilot on a native Linux GNU or Windows MSVC host with
`pnpm --dir desktop/frontend tauri:build --rust-pty`. Linux uses AppImage
so both sidecars live inside its own mount. Windows uses a separate NSIS
product and an adjacent worker with a static CRT. Both flavors bundle
notices generated from the locked worker dependencies. Set the terminal
backend in the pilot's launching environment to select Rust. An unset
backend continues to select Go.

Linux uses the Unix PTY process backend and the owner-only Unix socket.
Windows uses native ConPTY, overlapped pipes, and an owned Job Object.
The shell receives a console's default input and output handles and its
full Windows exit status is preserved. Closing a terminal can cancel both
directions of pipe I/O before waiting for ConPTY. An abrupt manager exit
closes its non-inherited job handle and terminates its owned processes.

On Windows the manager binds an exclusive IPv4 loopback address. The host
and worker prove knowledge of the current capability with a fresh nonce
pair and HMAC-SHA256 before sending terminal data. Authorization is checked
again before a data request runs. The capability itself stays on the
control plane. The Go bridge watches its native parent in both pilot modes
so host loss closes the worker's private control pipe.

Use the worker unit suite and `--test manager_direct_windows` for the Windows
transport regression. `REASONIX_TERMINAL_RUNTIME_TEST_BIN` can point that
fixture at a transferred, exact worker. The Go integration fixture uses
`REASONIX_TERMINAL_TEST_RUST_DIRECT_WORKER_BIN` on both platforms and checks
live Shell I/O, old-lease revocation and terminal retention after model
replacement. Windows package launch and pre-24H2 ConPTY behavior require
their own native runs.

The Linux ARM64 acceptance used Alpine's 6.12.114 kernel, a real `devpts`
mount and an unprivileged guest process. All 16 Rust cases passed, including
the raw-byte, resize, backpressure and manager-kill tests. The Go bridge
suite passed live Rust PTY I/O, lease replacement and parent death.

The Windows 11 ARM64 acceptance used build 26300. Nine worker tests, two
direct wire tests, and two tests of the native host transport passed.
The Go bridge suite passed its live ConPTY and parent-death cases. The
Windows x64 Tauri host passed a full cross-check. These runs cover the
process and transport layers. Packaged AppImage and NSIS WebView
acceptance remains pending.

The same shell-marker benchmark ran five alternating pairs on each
platform, with 12 create cycles and 100 warm exchanges per backend in
each pair. Values are medians of the run medians. The benchmark excludes
WebView paint and provider calls. Compare the two backends within each
platform because the guest and shell environments differ.

| ARM64 platform | Go create, ready and close | Rust direct create, ready and close | Go warm input to output | Rust direct warm input to output |
| --- | ---: | ---: | ---: | ---: |
| macOS signed pilot | 6.9 ms | 24.5 ms | 253 µs | 163 µs |
| Linux Alpine guest | 20.9 ms | 28.9 ms | 22.43 ms | 22.35 ms |
| Windows 11 guest | 47.2 ms | 46.6 ms | 549 µs | 629 µs |
