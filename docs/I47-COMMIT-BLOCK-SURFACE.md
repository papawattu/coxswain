# I47 commit-blocked Loop: surfacing the deadlock (design note)

Status: **Decided.** A and C adopted as implemented in #571 (merged
`9bd10d8`); A2 adopted by `docs/specs/i47-commit-block-agent-remedy.md`
(I290) and implemented by T-39 (runner prompt injection); B's rejection
stands.
Source: SA2b kind run 4 follow-up (PR #566).

## What happened (run 4, 2026-12-04, kind-ref)

The standard-agent coding Loop (`sa2b-gocli`) repeatedly compiled its test
binary. Earlier runs left `round.test` (4365592 bytes) in the workspace; the
I47 guard refused it on every commit:

```
new file round.test is 4365592 bytes (cap 1048576); build artifacts must be
gitignored (add a .gitignore entry) or removed before re-running
```

(`runner/phase.go:1018-1021`; cap `commitFileMaxBytes = 1MiB` at
`runner/phase.go:851`; refusal behaviour specified in
`runner/phase_i47_test.go:119-138`.)

The Loop held in `Implementing` through repeated agent-container restarts
(the run-4 nohup log shows 40+ polls in Implementing;
`.samples/sa2b-20261204/run4/` devbox copy; lab nohup log
`/tmp/sa2b-run4-nohup.log:20-49`). Recovery was manual: a peek pod deleted
the leftover test binaries; the next re-commit staged the source diff and the
Loop advanced to `Succeeded` (verifiedCommit `c435cb1`).

Evidence caveat (R28 I92): the refusal lines were observed interactively in
the operator pod log during the run; the pod was replaced by the post-run
restore, so they are **not** saved in the evidence dir. Preserved evidence:
`run4/peek-result.json` (final run's agent summary — it names the seccomp
exec-allowlist block on test binaries and shows the final run compiling with
`-o /tmp/round.test`; its LESSON mentions seccomp, **not** the commit cap),
`run4/peek-ls.txt` (workspace after the manual cleanup),
`run4/loop-status-final4.yaml`.

## Why the loop is self-sustaining (code path)

1. `commitWorkspace` refuses (runner/phase.go:1002-1024) → the claim is
   `blocked` with no `headCommit` (runner/phase.go:662-683).
2. The operator records the claim into `status.progress` only
   (`recordPhaseClaim`, internal/controller/loop_s4_phase.go:474ff). A
   blocked claim never advances (`runner/phase.go:543`; the
   Implementing→Verifying pin holds on the missing `headCommit`). **No
   condition, no Event for the generic case** — only the special cases have
   them (PlanMismatch condition+Event at loop_s4_phase.go:924;
   ModelUnavailable at :1003-1009).
3. The kubelet restarts the agent container (the agent-sandbox CR's
   RestartPolicy, at most N times). Restart with a prior success that has no
   `headCommit` re-commits the **same PVC** and is refused again
   (runner/phase.go:345-360); a restart after a prior block re-runs the
   model, which can regenerate the artifact and be refused again.
4. After the restart cap, the container stops. A blocked claim is a *valid*
   claim (`hasValidSandboxClaim`, loop_s4_phase.go:1145), so the F6
   infra-failure path (bounded retry → `Failed:SandboxFailed`,
   loop_s4_phase.go:1024-1035) does not fire; the P2e stall detector is
   keyed on verify checks, not on this state. The Loop holds in
   Implementing.
5. **Surfacing today:** `kubectl cox describe` prints
   `status.conditions` (internal/cli/describe.go) — nothing exists for this
   block. The reason is visible only via `kubectl get loop -o yaml`
   (`status.progress.blockedReason`), the pod termination message,
   `result.json` on the PVC, and the operator log.
6. **The agent never sees the reason.** The phase prompt is the goal plus the
   operator's SHARED MEMORY append; the previous claim's `blockedReason`
   never reaches a new run. The entity that could remedy the block (delete
   the file or add a `.gitignore` entry) is never told.

## Options

**A — surface it (recommended; small, operator-only).**
When a claim with `status=blocked` is recorded and no special case applies
(PlanMismatch / PlanChanged / ModelUnavailable keep their existing handling),
set a new condition `PhaseBlocked=True` (message = the claim's
`blockedReason`, truncated; reason a short CamelCase token) and emit a
Warning Event on the False→True transition; clear the condition (and no
further events) on the next `status=success` claim for that phase.
`kubectl cox describe` then shows exactly what holds the Loop — file, size,
cap, remedy hint — per R26 I90 (surface, don't hang silently). No runner
change; I47's fail-closed semantics and the agent-remedies-it design are
unchanged.

**A2 — feed the blocker to the agent (follow-up, needs its own spec).**
**Status: adopted — implemented by T-39.** Spec:
`docs/specs/i47-commit-block-agent-remedy.md` (the R65 I290 tick lands in a
later review-doc PR, per I57). The runner appends the previous blocked
Implementing commit claim's `VerificationNotes` (the I47 refusal) **verbatim**
under a fixed header (`PREVIOUS ATTEMPT: THE WORKSPACE COMMIT WAS REFUSED`)
to the implementing prompt, stating the two remedies; a success claim clears
the section; the C bound (#571) counts an un-remedied A2 re-run the same way
(`runner/phase.go` `commitBlockSection`).
Include the previous run's `blockedReason` in the phase prompt (the way the
operator appends SHARED MEMORY) so the agent can act on it (`rm round.test`
or a `.gitignore` entry). This changes what the model sees; spec + review it
separately. Without A2, A makes the deadlock visible to the operator but the
Loop still waits for a human.

**B — runner auto-ignores known build artifacts (rejected).**
A pattern list (`*.test`, `*.out`, …) defeats I47's generic invariant
(nothing the agent left rides into the verified commit), is defeated by
renaming, silently drops files the agent may have meant to commit, and
duplicates git's `.gitignore` — which the refusal message already names as
the remedy. The tree's precedent for operator-controlled artifacts (F13
GOTMPDIR, runner/runner.go:31-40) is **location-based** (keep them inside
the commit-excluded `.coxswain/`), not pattern-based; `round.test` is an
agent-controlled placement, so it belongs in the agent's `.gitignore`.

**C — make the hold terminal (complementary to A).**
Count blocked claims for the same phase+iteration in Loop status (F6/I65
pattern) and, after a small bound (e.g. 3), fail the Loop
(`Failed` with a commit-block reason + Event), instead of relying on the
kubelet restart cap — a bound the operator never sees. Details (exact match
vs. prefix on the reason, interaction with the no-model re-commit path) at
implementation review.

## Recommendation (decided)

A and C adopted, implemented in #571 (merged `9bd10d8`): the `PhaseBlocked`
condition + transition-gated Warning Event (A) and the
`phaseBlockMaxAttempts` bound on distinct blocked terminations → terminal
`Failed` with the distinct `PhaseBlockFailed` reason (C). C was promoted from
"follow-up" into the fix because an unbounded-but-visible hold is still a
hang (R26 I90 / F6 doctrine). A2 adopted via
`docs/specs/i47-commit-block-agent-remedy.md` and implemented by T-39 (the
runner's implementing prompt now carries the previous blocked commit
claim's refusal; see the A2 status above). B rejected; the rejection stands.

## Precedents cited

- F13 (runner/runner.go:31-40): operator-controlled artifacts stay inside
  the commit-excluded `.coxswain/` — location-based, not pattern-based.
- F6/I65/I90 (loop_s4_phase.go:1014-1035): infra failure → condition +
  Event + bounded retry → terminal `Failed:SandboxFailed`.
- PlanMismatch (loop_s4_phase.go:924): blocked claim → condition + Warning
  Event, visible in `cox describe`.
- I47 (runner/phase.go:851, 1002-1024; runner/phase_i47_test.go:119-138):
  the refusal behaviour is intentional, fail-closed, and tested.
