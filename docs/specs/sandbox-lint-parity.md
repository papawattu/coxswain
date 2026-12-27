# Spec: Sandbox lint parity — the dogfood checks block runs the project's pinned golangci-lint in verify, so findings surface before delivery, not in post-delivery CI

**Status:** accepted: T-78, #655, `457c642`, released in v0.3.10.
Originally proposed (PO, 2026-12-13)
**Origin:** the orchestrator's 2026-12-13 board question (dd800a4646): the remote
dogfood Loops cannot run `make lint` in the sandbox (read-only `/go/pkg`, sumdb
blocked), so lint findings appear only in GitHub CI *after* delivery. That cost a
full review round on T-72 (and again in round 2, when the fix moved the unparam
finding to `delFn`) and repeated on T-76. The friction has no ADOPTION-DEFECTS
entry.
**Why now:** T-66 (`84c3c99` / #634) pinned golangci-lint v2.16.0 and the custom
plugin build's `--version`, so the linter is reproducible outside CI; and
ADR-0012 (T-19, merged) already routes verify-side module fetches through the
audited egress proxy under the `go-toolchain` policy shape — the egress mechanism
exists, the linter just doesn't fit the sandbox yet.

## Problem

The coxswain dogfood Loops (the cox-builder-1 pattern, `aw-coxswain` on hermes)
declare their acceptance checks in the task template's checks block, and those
checks run in the verify Job. But the project's lint target cannot execute in
the sandbox: the linter has to be installed (`go run golangci-lint@v2.16.0` /
the custom plugin build), which needs module fetches that the dogfood AgentPolicy
does not allow (sumdb blocked), and the module cache surface is read-only
(`/go/pkg`). The practical result:

- a builder's round ships a PR whose CI then reports lint findings (unparam and
  similar);
- the review round is spent on findings the builder could have seen before
  delivering; a second round is sometimes needed because the first fix moves the
  finding to another function (T-72: #642 round 1 → #649 round 2);
- the PR record shows a defect the verify step, which exists to catch exactly
  this, could not see.

The T-69 authoring rule ("every AC is asserted by a declared check or explicitly
declared out-of-verify") pushes lint toward being a *declared* check — but a
declared check that cannot run in the sandbox is a declared gap, not a check.

## Users

- **Builders on remote Loops:** findings before delivery, not after. A failed
  post-delivery CI round is the worst possible feedback loop: the work is
  already out in a PR and the review clock is running.
- **Reviewer / orchestrator:** fewer fix rounds, shorter queue, a PR record that
  matches what verify actually proved.
- **The adoption record:** lint state is proven in-verify, per the project's
  evidence norms, instead of silently "CI will catch it".

## Scope

1. **The project's real, pinned lint runs in verify.** The standard dogfood task
   template's checks block gains (or regains) a lint step that executes the
   project's Makefile lint target — golangci-lint v2.16.0 with the T-66 custom
   plugin build — in the verify Job, and its real output (findings, or "0
   issues") is the check's output. The mechanism is the architect's choice:
   (a) egress — the dogfood AgentPolicy allowlists the go-toolchain hosts
   (`proxy.golang.org`, `sum.golang.org`) so the linter installs through the
   existing audited egress proxy, the ADR-0012 pattern; or (b) offline — the
   linter binary (and the module content it needs) ships pinned in the
   runner/verify image, `GOPROXY=off`, no fetch at all. Either is fine; the
   constraints below bind both.
2. **Lint findings fail verify before delivery.** A tree with a live lint
   finding (the unparam class T-72 hit) makes the declared check fail, the Loop
   ends `VerifyFailed`, and no PR is opened for the dirty state.
3. **The security surface does not widen.** No new egress hosts beyond the
   go-toolchain policy shape already used by the canary/checks (ADR-0012); no
   agent-controlled linter configuration; the linter version is the T-66 pin —
   there is no second, drifting linter version in the sandbox.
4. **The record catches up.** An ADOPTION-DEFECTS entry for the lint-in-sandbox
   gap (it has none today) is added as part of this work, with this spec's task
   as its slice.

## Out of scope

- The GitHub CI lint path: unchanged, remains the backstop for local and
  non-Loop work.
- Other linters or tools (gofmt, the formatter linter inside golangci-lint is
  fine — it ships with the pinned binary; new linters are a follow-up).
- The agent (runner) container: this is a verify-side capability. The checks
  run in the trusted verify Job, not in the agent's sandbox.
- Module-cache warming as an optimization (the ADR-0012 option-(b) precedent):
  only if a run shows fetch time binding the 900s verify deadline.
- The per-round PR behaviour (new PR per round instead of updating the open
  one): separate ADOPTION-DEFECTS line, product decision to follow.

## Acceptance criteria

1. **Real lint output in verify.** A dogfood Loop whose checks block includes
   the project lint step completes in verify, and the verify log / check output
   shows genuine golangci-lint output at version 2.16.0 (the version appears in
   the output; findings are listed, or "0 issues"). Evidence: a live Loop on
   hermes, `# sha:`-headed capture with the output pasted (R25 I84).
2. **Findings fail before delivery.** A Loop whose tree carries an introduced
   unparam violation (the same class T-72 hit) FAILs in verify with the finding
   text in the check output, and no PR is opened for that state. Live demo +
   evidence capture.
3. **No egress widening, or a named exception.** The PR shows the exact
   mechanism with evidence: (b) offline — the pinned image content and
   `GOPROXY=off` behaviour, no fetch; or (a) egress — an allowlist diff of zero
   new hosts beyond the go-toolchain shape, with the proxy verdict / policy
   evidence per R28 I92. If a genuinely new host is required, the PR names it
   and the architect approves it in review before merge.
4. **One pinned linter version.** The linter used in verify is golangci-lint
   v2.16.0 — the same pin as CI (T-66). A test or build guard fails if the
   sandbox linter version drifts from the Makefile pin.
5. **The dogfood template carries the check.** The standard dogfood task
   template declares the lint step in its checks block, so the T-69 authoring
   rule is satisfied (lint coverage is a declared check, not an out-of-verify
   declaration). If the decision is opt-in instead, the PR says why and the
   authoring rule in QUICKSTART/OPERATOR is updated to match.
6. **The record catches up.** `docs/ADOPTION-DEFECTS.md` gains the
   lint-in-sandbox entry (symptom, root cause, this task as slice, status), and
   the project norms hold: `make test` + `make lint` green, and a live cluster
   run with real output before merge (a dogfood Loop under the real operator,
   `# sha:`-headed capture, R25 I84) — the live run is the cluster evidence.
   A kind run is owed only when the change touches operator code or a pod
   script (R42/D91(b), R55 I263(c)); this change is a verify image plus docs,
   so the live runs stand in for it. (AC6 reworded per the PO's ruling
   2b24620ed6, conveyed by the orchestrator 2026-12-14.)

## Notes for the builder

- Ground first: reproduce the failure the spec claims. Run the lint target in a
  dogfood Loop today and capture the exact failure (`sumdb blocked` /
  `module lookup disabled` / `read-only file system` at `/go/pkg`) — that
  capture is the BEFORE evidence and pins the mechanism choice.
- ADR-0012 is the design reference for the egress path: the checks containers
  already get the egress-proxy env when `verifyNeedsProxy`, the proxy 403s
  non-allowlisted SNI in ~1s, and the canary parity argument (option (a)) is
  the model for "does this weaken the trust boundary" — it does not, because
  the SNI allowlist is the AgentPolicy's and the linter content is sumdb-pinned.
- The offline path (b) is the closed option: if the linter binary + its module
  closure ship in the image at the T-66 pin, `GOPROXY=off` makes it
  deterministic and needs no netpol change at all. If you choose (b), the
  image build (and its CI) is in scope; keep the linter out of the agent's
  control (operator-built image, pinned digest or tag).
- Do not assert a root cause for the current failure in the record until the
  BEFORE capture shows it (I84): "read-only `/go/pkg`, sumdb blocked" is the
  reported symptom, and the capture decides which of the two mechanisms the
  fix actually needs.
- The T-72 evidence (round 1 finding, round 2 the finding moving to `delFn`)
  is the cost baseline; name it in the PR body.
