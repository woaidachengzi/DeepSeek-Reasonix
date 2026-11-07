# Upstream review — 2026-11-07

This is a selective source review after the accepted P0–P2 release. The reviewed
upstream changes below are **not included** in Cua `0.1.82`. That release packages
our accepted hardening at `b5a1b0f310ee19ae24a3cb86d56ae5db78e84ccb`.

## Installed Cua release

`0.1.82` was installed at `/Applications/Reasonix Tauri.app`, retaining
`io.reasonix.desktop.takeover`. Build gates, strict signatures, DMG integrity,
private synthetic-profile startup/normal shutdown, Cua source fingerprint,
and exact installed-file comparison passed. The installed app was launched;
its local service reported healthy and an existing history rendered. No model
request was submitted by this acceptance.

- Installer: `desktop/tauri/target/releases.noindex/0.1.82/Reasonix Tauri_0.1.82_aarch64.dmg` (59,077,804 bytes).
- SHA-256: `22938d73ea74be12957baf65d7952750b8935e7dbecf2cb26b854c960d82ec1f`.
- Receipts: `/Volumes/Reasonix-Build-Storage.noindex/reports/cua-0.1.82/`.
- Verified previous installation: `rollback/Reasonix Tauri.app` under that receipt directory (`0.1.81`).
- The private startup probe uses a synthetic takeover receipt; it does not
  claim full imported-history or live computer-control acceptance. The broader
  code regression evidence remains in [P0_P2_HARDENING.md](P0_P2_HARDENING.md).

## Verified upstream snapshot

Fresh `git ls-remote --symref upstream HEAD` and `git fetch upstream studio
main-v2 --no-tags` confirmed:

- Default branch `studio`: [`c155364b3d3433e81dcc0eb9b4733fa9e06710cd`](https://github.com/esengine/DeepSeek-Reasonix/commit/c155364b3d3433e81dcc0eb9b4733fa9e06710cd), dated November 6 in the author's timezone (November 7 in Shanghai).
- `main-v2`: [`e81658de81ab957d8f9f6277f6a7b48b8400261f`](https://github.com/esengine/DeepSeek-Reasonix/commit/e81658de81ab957d8f9f6277f6a7b48b8400261f), dated November 2. No new commits since November 3 appeared on this branch.

The default branch now uses `internal/state`, `internal/runtime`, and
`desktop/frontend-next`. This checkout uses `internal/agent`, `internal/store`,
and the Tauri frontend. A different commit ancestry does not establish that a
behavior is missing: existing local implementations must be compared first.

## Candidates and local disposition

| Candidate | Local comparison and next step |
| --- | --- |
| Long-session save/resume: [`868a14cad`](https://github.com/esengine/DeepSeek-Reasonix/commit/868a14cadcdaeccf45db2fa8edf3d8e26ea8885e), [`7c7e3ff99`](https://github.com/esengine/DeepSeek-Reasonix/commit/7c7e3ff99c92c33082a04f7fa736d6b35314e56d) | Highest-value performance candidate. Upstream caches verified save baselines, batches event framing, and avoids repeated touched-path observations. Local `save_persist.go` already has a digest baseline, but explicitly leaves a loaded baseline unverified for snapshot no-op. Profile the local load/switch/save paths first; adapt only with ledger/transcript agreement, generation-bound write authority, damaged-log recovery, and external-change checks intact. Upstream timing figures are not measurements of this fork. |
| Cross-version inbox: [`47fb2f3ac`](https://github.com/esengine/DeepSeek-Reasonix/commit/47fb2f3ac26ea3b4806c34bfea14b840f683b1aa) | Compatibility candidate when sharing/importing 1.x queues. Upstream moves to schema 3 and preserves request fingerprints and foreign-image refusal. Local schema is 2; higher schemas already open read-only. Reproduce with real-format synthetic 1.x fixtures before migrating; retain idempotency and never silently omit images. This review does not establish a live local queue failure. |
| Memory proposals: [`813af4958`](https://github.com/esengine/DeepSeek-Reasonix/commit/813af4958e120f34b97697e264289f3311ae91cd) | Partly overlapping behavior, not an exact backport. Local `AssessRememberWrite` already requires decisions for pinned/global/sensitive/updated/duplicate facts and permits bounded new project facts; the bridge exposes suggestions and acceptance. Upstream introduces explicit `ask/auto/off` policy. Evaluate that setting and edit/dismiss UX separately rather than replacing existing safeguards. |
| Background job outcomes and identity: [`7d2e9b945`](https://github.com/esengine/DeepSeek-Reasonix/commit/7d2e9b945741a4404852bcfd62ee8d66c5508702), [`200db241a`](https://github.com/esengine/DeepSeek-Reasonix/commit/200db241af8337fcea0687c974c21af229e923b3) | Local jobs already persist IDs, owner/session identity, status, finish time, output artifacts and completion evidence; output/wait collection is implemented. Compare any remaining presentation gap in the task monitor. Studio event-wire/card changes are not directly compatible with our bridge contract. |
| Whole-span archive compaction: [`76ed2566e`](https://github.com/esengine/DeepSeek-Reasonix/commit/76ed2566edc5cf80676abdc8f1c2ae2f56e18fcc) | Defer as a product strategy change. Upstream retires summary/tail/pinned-turn retention in favor of an archive pointer. Local bounded compaction recovery preserves checkpoints and canonical history. Adoption needs retrieval-quality, context-budget, cancellation and migration acceptance; it is not a small reliability patch. |
| Missing project folders: [`1ff0525a3`](https://github.com/esengine/DeepSeek-Reasonix/commit/1ff0525a34a7eec35487fc46ce4afc932b388cb7) | Small UX candidate: distinguish a missing folder from an opaque filesystem error and offer removal from the project list. Adapt to the local Tauri project commands and localizable error model; do not remove any directory automatically. |
| Serve MIME-table initialization: [`63da66261`](https://github.com/esengine/DeepSeek-Reasonix/commit/63da66261c6e9b84a2f3c87dfd9b74f45a12783e) | No direct patch target: the removed `internal/frontend/serve/page.go` initializer is absent here; no matching `mime.AddExtensionType` exists in local `internal/serve`. Do not claim the upstream Windows startup speedup for this Mac build. |

Recent Studio select, code wrapping, table wrapping, onboarding and plan-card
changes may offer design ideas. They need browser/WebView and transcript-layout
review against our existing scroll contracts before adoption; replacing the
frontend or merging the default branch is outside this installation.

## Follow-up order

1. Measure long-session load/switch/save locally and preserve recovery invariants.
2. Exercise cross-version inbox fixtures if 1.x interoperability is required.
3. Evaluate explicit memory policy and missing-folder recovery UX.

No recurring GitHub watcher or upstream merge was configured. Future reviews
can compare against this exact snapshot and record applied, already-covered,
deferred and inapplicable changes separately.
