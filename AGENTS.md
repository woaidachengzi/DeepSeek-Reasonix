# Local build storage

When `desktop/build-storage.local` exists, use its external storage for builds,
benchmarks, isolated checkouts and QA artifacts. Run build/test/QA commands with:

```sh
node desktop/scripts/build-storage.mjs run COMMAND ARGUMENTS...
```

The helper mounts the configured image when the external drive is connected and
sets the child process's temporary directory and Go cache. `pnpm tauri:build`
also uses it. Use Node 24 or later. Do not hardcode `/private/tmp/reasonix-*` for
new heavyweight work; create temporary directories through the process's normal
temporary-directory API or `mktemp -d` so `TMPDIR` is respected. Reuse the managed
Cargo and Go caches. Keep small reports, screenshots, patches and verification
receipts; release reproducible QA checkouts and test binaries after acceptance.
The default mode is `space`. Use `run --mode speed COMMAND ...` only when local
hot compilation caches are explicitly wanted; scratch data remains external.
See `desktop/BUILD_STORAGE.md` for cache locations and benchmark limits.

For desktop UI and transcript work, also follow `desktop/AGENTS.md`.
