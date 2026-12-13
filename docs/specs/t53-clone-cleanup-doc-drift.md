# Spec: T-64 — T-53 clone-cleanup doc drift in OPERATOR.md + I284A-CLONE-JOB.md

**Status:** accepted (product-owner, 2026-12-11; shipped as T-64 — merged f4f1f66 / #640, 2026-12-12; task accepted 2026-12-13)

**Origin:** refile of **T-59** (same spec, same ACs). T-59's Loop
(cox-builder-1-t-59-1) stalled at verify: the template's default check
`go build ./...` gets `proxy.golang.org` Forbidden from the verify pod
(evidence `.samples/t59-stall/verify-pods.log`) — the docs diff itself was
fine. This refile (T-64, dogfood run 2 on cox-builder-1) adds a
docs-appropriate checks block so verify needs no module downloads.

Upstream bug: **T-53** (merged `6b65dda`, PR #628) changed
`cleanupCloneJob` (internal/controller/loop_clone_job.go) to hold the clone
pod + netpol deletion until the clone Job has recorded a terminal outcome
(`status.succeeded > 0`, a `JobFailed` condition, or the Job gone) — so a
completed clone pod is not deleted before the Job controller records it as
success (which would spawn a retry pod on backoff and re-arm the gate).
Two prose docs still state the pre-T-53 deletion condition.

## Problem

T-53 changed the clone-cleanup condition in code, but two docs were left
stale. They state the pre-T-53 condition — delete on pin alone:

- `docs/OPERATOR.md:~868` — "Once `status.baseCommit` is pinned the clone
  pod and its netpol are deleted and no pod in the Loop can reach the repo
  host at all."
- `docs/I284A-CLONE-JOB.md:~112` — "The clone netpol is cleaned up once
  `status.baseCommit` is pinned (the clone will never run again)."

(The above quotes are the pre-T-53 wording this spec removes — which is why
the AC2 grep sweep excludes `docs/specs/`, since this very file quotes the
old wording in this section.)

## Scope

Update ONLY the stale deletion-condition clauses so they state the
post-T-53 condition (pinned **and** the clone Job has recorded a terminal
outcome), citing T-53:

1. `docs/OPERATOR.md:~868` — the clone pod and its netpol are deleted once
   `status.baseCommit` is pinned **and** the clone Job has recorded a
   terminal outcome (T-53). Keep "no pod in the Loop can reach the repo
   host at all" as is.
2. `docs/I284A-CLONE-JOB.md:~112` — the clone netpol is cleaned up once
   `status.baseCommit` is pinned **and** the clone Job has recorded a
   terminal outcome (T-53). Keep "the Job itself is left as evidence, like
   the deliver Job" as is.
3. Commit this spec file (`docs/specs/t53-clone-cleanup-doc-drift.md`) in
   the PR (T-31 pattern).

## Out of scope

- No code change. `cleanupCloneJob` (internal/controller/loop_clone_job.go)
  is already correct post-T-53; this item is prose only.
- The "no pod in the Loop can reach the repo host at all" sentence stays
  verbatim; the "the Job itself is left as evidence" sentence stays verbatim.

## Checks (docs-appropriate — no module downloads)

This is a docs-only change; verify with grep/diff, not `go build`/`go vet`
(which need module downloads blocked in the sandbox — the reason T-59
stalled). All checks run locally and are pasted in the PR.

- **C1 (diff scope):** `git diff --stat` shows exactly three files —
  `docs/OPERATOR.md`, `docs/I284A-CLONE-JOB.md`, and this spec file.
  `git diff --name-only` contains no `.go` file.
- **C2 (old wording gone, excluding specs):** grep `docs/`
  (`--exclude-dir=specs`) and `internal/` for each old phrase:
  - `Once \`status.baseCommit\` is pinned the clone pod and its netpol`
  - `cleaned up once \`status.baseCommit\` is pinned (the`
  → expect zero hits.
- **C3 (positive control, new wording present):** grep the same scope for
  `the clone Job has recorded a terminal outcome (T-53)` → expect exactly
  the two updated lines (one per doc).
- **C4 (specs exclusion is load-bearing):** grep `docs/specs/` for the old
  phrase → expect a hit in this file (the Problem section quotes it),
  proving why `docs/specs/` is excluded from C2.

## Acceptance criteria

1. **AC1:** the two clauses state "pinned + the clone Job has recorded a
   terminal outcome" and cite T-53; `git diff --stat` is the two docs +
   this spec file only.
2. **AC2:** the grep sweep of `docs/` (excluding `docs/specs/`) and
   `internal/` for the old wording is pasted in the PR with a positive
   control matching the new wording. `docs/specs/` is excluded because the
   committed spec quotes the old wording (C4 proves the exclusion is
   load-bearing).
3. **AC3:** docs-only — no `.go` file in `git diff --name-only`; CI green
   (confirmed from the deliver job's CI run ids, not the sandbox).
