# External build storage

This checkout can keep build output on an external APFS volume while preserving
its normal paths. `desktop/tauri/target`, `desktop/cua-runtime/target`,
`desktop/terminal-runtime/target` and `desktop/frontend/sourcemaps` may be local
symbolic links to that volume.
Installed applications and user workspaces are independent of these directories.

The machine-specific configuration is JSON in `desktop/build-storage.local`
(ignored by Git):

```json
{
  "schemaVersion": 1,
  "mode": "space",
  "localCacheDir": "/Users/YOU/reasonix-tauri/.build-cache.noindex",
  "mountPoint": "/Volumes/Reasonix-Build-Storage.noindex",
  "diskImage": "/Volumes/EXTERNAL/ReasonixBuildCache.sparsebundle",
  "tmpDir": "/Volumes/Reasonix-Build-Storage.noindex/tmp",
  "goCacheDir": "/Volumes/Reasonix-Build-Storage.noindex/managed/reasonix-tauri/tauri-target/go-cache"
}
```

The image is useful for ExFAT drives because APFS retains executable permissions,
hard links, symbolic links and sparse files. It grows as data is written; its
configured maximum size is not reserved up front. Connect the drive before
building. The helper checks the mounted volume's identity and the cache paths.
A configured but unavailable volume produces an error instead of a large local
fallback.

## Storage modes

`space` is the default, including existing configurations without `mode`. It
keeps Go compilation caches and existing Cargo target links on the external
volume. It does not move or duplicate any current caches.

## Build and verification receipts

`pnpm tauri:build` writes `build-<id>.json` into `build-receipts` beside the
effective Cargo bundle directory. It records the source commit, staged and
unstaged diff digest, untracked source digests, target/configuration arguments,
Node version, storage mode, test-type and delivery-regression gates, phase
durations and exact newly produced installer hashes. macOS receipts also
record executable hashes, strict signature verification and DMG integrity.
Only installers written during that invocation enter the receipt; old bundles
in a shared target directory do not inherit a successful result.

Failures retain a failed receipt. Source changes during the build make the
result fail verification even when compilation succeeds. A dirty checkout is
identified explicitly; use a reviewed commit for release candidates. These
receipts do not imply Apple notarization, installation or native UI acceptance.

Run the integrated regression recorder from the repository root:

```sh
node desktop/scripts/build-storage.mjs run node desktop/scripts/verify-hardening.mjs
```

It writes logs and a source-bound `verification.json` into a fresh temporary
directory on the configured external volume. Optional phase names select a
subset, for example `test-types delivery browser`; the receipt lists only the
phases actually executed. Browser QA uses existing Playwright and an installed
Chrome when a bundled Chromium is unavailable. It requires no download.

## Cache selection

`speed` puts hot Go and Rust compilation caches in the explicitly owned local
`localCacheDir` (default: `.build-cache.noindex` under this checkout). Normal
Tauri, Cua, PTY worker and PTY pilot application outputs use separate target
directories. Temporary QA data and sourcemap archives still stay external.
The local directory must have no symlink ancestors and must not be on the
configured external volume. An existing nonempty unowned directory is refused.
Set `localCacheDir` explicitly when sharing this configuration with an isolated
checkout located on the external volume.

Select a mode for one command without changing the default or existing links:

```sh
node desktop/scripts/build-storage.mjs run --mode space pnpm --dir desktop/frontend tauri:build -- --config tauri.cua.conf.json
node desktop/scripts/build-storage.mjs run --mode speed pnpm --dir desktop/frontend tauri:build -- --config tauri.cua.conf.json
node desktop/scripts/build-storage.mjs run --mode speed pnpm --dir desktop/frontend tauri:build:cua
```

`REASONIX_BUILD_STORAGE_MODE=space|speed` also selects the mode and propagates to
nested build commands. Explicit `GOCACHE`, `CARGO_TARGET_DIR`,
`REASONIX_CUA_TARGET_DIR`, `REASONIX_PTY_TARGET_DIR` and
`REASONIX_PTY_BUNDLE_TARGET_DIR` remain caller overrides. The PTY pilot has its
own bundle-target override so it does not overwrite normal application output.
For a persistent choice, edit `mode` in the ignored machine-local JSON. `status`
shows the selected plan without creating caches. Without that configuration,
ordinary commands retain their original behavior.

Speed mode begins with empty local caches and consumes additional SSD space;
switching modes never deletes external caches or old installation packages.
Its Cargo targets also contain the newly built application and installer until
those outputs are published to external release storage.
The first build is not a warm-cache performance comparison. This checkout
remains in `space` mode. Local caches are not automatically swept while builds
may be using them; do not remove them during compilation. Installed application
performance is independent of this choice.

```sh
node desktop/scripts/build-storage.mjs status
node desktop/scripts/build-storage.mjs mount
node desktop/scripts/build-storage.mjs run go test ./internal/agent
node desktop/scripts/build-storage.mjs run pnpm --dir desktop/frontend build
```

Use Node 24 or newer. `pnpm tauri:build` mounts the configured volume and uses the
external temporary directory and Go cache automatically. Existing Cargo target
links route its artifacts to the same external disk. A checkout without the
local configuration keeps its normal build behavior.

The machine's shared Go cache may also be linked from
`~/Library/Caches/go-build` onto this volume. In that case other Go projects
need the volume mounted too; use the helper's `mount` command after reconnecting
the drive. An explicitly supplied `GOCACHE` remains a caller override.

Sourcemaps are copied into a target-volume stage, hashed, and published as an
owned generation before removing the dist copies. Retention keeps the latest
two generations plus the latest two dirty builds per retained commit, across
five new managed commits. Legacy flat archives and unknown files are preserved.
New manifests are at
`<commit>/.reasonix-sourcemaps-v1/<generation>/manifest.json`; archive upload
tools must include that hidden directory and preserve the generation's manifest.

Archive copying uses at most four concurrent workers. Every copied map is
hashed and synced before publication; all workers settle before failed-stage
cleanup. The source is checked again immediately before removal, and cleanup
failures restore removed files from the protected published copy. A metadata
preflight replaces an additional full source read. Vite logs copy/sync,
publication/cleanup and retention timings separately.

For a repeatable archive-only comparison, save the previous module and select
an existing completed generation, then run through the storage helper:

```sh
node desktop/scripts/build-storage.mjs run node desktop/frontend/scripts/bench-sourcemap-archive.mjs /absolute/previous-archive.mjs /absolute/completed-generation /absolute/external-report.json
```

The benchmark uses real files, isolated fixtures, the same volume and ABBA
ordering; it verifies archived bytes and removes only its own temporary data.
It does not modify the source generation or clear OS/device caches. Report its
timings as archive measurements, not full-build or cold-disk speedups.

2026-11-07 validation used 366 production maps (28,833,366 bytes) on the same
USB-backed APFS image, after other regression tasks finished. ABBA samples were
15.614 / 8.063 / 7.136 / 14.949 seconds: baseline mean 15.281 seconds, candidate
mean 7.600 seconds (50.3% less elapsed time). This is a warm, archive-only
comparison; the previous complete build's 55.4-second archive measurement is
not a controlled baseline. The machine-local external report is
`reports/build-storage-20261107/benchmark-isolated.json`; exact executed module
snapshots are retained beside it. A later indentation-only cleanup does not
change the candidate's behavior.

Migration plans, progress and receipts are stored in the external volume's
`reports` directory. Original QA paths can remain symbolic links to archived
sessions. Verify that no processes or disk images use a directory before moving
it, and verify the latest application and installer before releasing local
copies. Keep the external volume mounted while tools use these links.
