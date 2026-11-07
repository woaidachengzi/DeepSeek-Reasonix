# P0–P2 delivery hardening

Scope authorized on 2026-11-07. This record distinguishes implementation,
automated regression and native package acceptance; a source check does not
imply an installed application has passed.

## Acceptance checklist

- [ ] P0: ES2021-compatible test types, review existing changes by subsystem,
  run relevant regression gates and retain a reversible source baseline.
- [ ] P1: validate local chart image references at final delivery, checking
  workspace confinement, existence and decode through the shared image path;
  bounded recovery, with explicit failure rather than unbounded retries.
- [ ] P1: show bounded current-session model timing and serialized request
  bytes in diagnostics; preserve session ownership, missing values and retries.
- [ ] P2: generate a machine-readable build receipt linking source identity,
  configuration, phase timings, verification and exact artifact hashes.
- [ ] P2: make chart decoration repeatable and test real Mermaid rendering
  with long titles, dense labels, theme, resize and zoom.
- [ ] Run integrated regression and rendered QA, update version/progress
  documentation, record limitations and commit reviewed changes locally.

## Constraints

Go remains the default terminal backend. No automatic installation, remote push
or public release is part of this goal. Existing user changes are retained.
Builds and QA use the configured external storage in space mode and Node 24+.
Browser plugin is not available; rendered validation uses existing Playwright.
