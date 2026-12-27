# Spec: Triage the two controller envtest specs that failed in T-107's base trees — flake or regression

**Status:** accepted: T-115, #692, `5f9a3c6`, released in v0.3.10.
Originally proposed (PO, 2026-12-18)
**Origin:** T-107 rerun (FINAL-REPORT.md rows 60-61 and 106,
.samples/eval-t107-rerun/): the in-cluster `go test ./...` on clean base
trees failed exactly two controller specs, and the report could not tell
regression from flake (I76):

- `I47 follow-up (#570): ... T-20: fails the Loop with the distinct
  PlanAttemptLimit reason when the answer-less planning runs reach the bound
  (default 3)` — `internal/controller/loop_phase_block_envtest_test.go:830`
  — base `56f6676` (t28-step-limit case; 918 passed / 1 failed).
- `I284: the first-clone gate (D146 (a))` — two Its: "deletes the clone pod
  + netpol once the Job has recorded success..." (`:729`) and "pins the
  Succeeded clone Job's backoffLimit to 0 so no retry pod can re-arm the
  gate after the pin (T-52)" (`:801`) —
  `internal/controller/loop_clone_gate_test.go` — base `061b94f`
  (t53-clone-race case; 972 passed / 2 failed).

Both test files have drifted since those bases (I47 file: `ef5b2c4` #613,
`84c3c99` #634; clone-gate file: `2e32800` #658), so a failure on an old
base is not a statement about current main. CI's `make test` was green at
each of those commits. The question this task answers: are these specs
order/timing-dependent flakes (envtest under in-cluster load), or did the
base-tree failures foreshadow a regression that current main still carries?

## Problem

Every `make test` gate and every in-cluster verify run leans on the stability
of these specs. A flaky envtest spec is a defect (R50 / #419: a flaky spec
masks real regressions and burns every reviewer's trust in a green run), and
a real regression sitting in main is worse. Right now both are possible and
nobody has the evidence: the failure was observed once, on an old tree,
under in-cluster load, and the tree has moved since.

## Owner

A builder (envtest only — no kind run is required; local or remote). If the
root cause turns out to be controller code (not the test), STOP and escalate
to the PO for a defect spec before fixing (AC3c).

## Scope

1. Reproduce on current main (≥ `695c280`): the focused I47/#570 spec and
   the two I284 Its, run under stress (`GOMAXPROCS=1`, `-count=200` for
   order-independent specs; an order-dependent spec is run at least
   `-count=20` and the FAIL count reported, per R50), plus at least one full
   `make test`. Record every failure count.
2. If the flake reproduces: root-cause the order/timing dependency WITH the
   failing output (I76), fix it test-only (assertions and waits, not
   semantics), re-run the identical stress, and report the before/after
   failure counts (R50 / #419).
3. If it does not reproduce on main: record the determination
   (base-specific: old spec × old code interaction), with the evidence that
   main is clean, and close with no change.

## Out of scope

- Loosening a spec's assertions to make a flake go away (AC4).
- Controller behaviour changes (escalate instead — AC3c).
- Eval-harness changes (T-107 comparability is devops's turf).
- Re-running the full T-107 eval (the refreshed rerun is already in flight).

## Acceptance criteria

1. **Stress evidence on main.** Focused ginkgo runs of the I47/#570 spec and
   the two I284 Its at `GOMAXPROCS=1` with the R50 counts, output recorded;
   the per-spec FAIL count is reported (an order-dependent result is run at
   least 20 times).
2. **Full-suite evidence.** At least one `make test` on main, output
   recorded (green, or failing with the failing output pasted).
3. **A verdict with its evidence**, exactly one of:
   a. *flake reproduced* → root cause with the failing output (I76) +
      test-only fix + the same stress re-run, before/after FAIL counts in
      the PR (R50 / #419);
   b. *no reproduction on main* → the base-specific determination + the
      main-green evidence;
   c. *regression on main* → STOP, no fix under this task, a defect spec
      request to the PO with the failing output.
4. **No assertion is weakened without a root cause.** If the fix must touch
   controller code (not test code), the branch stops and AC3c applies.
5. **Green gate.** `make test` + `make lint` green on the final branch
   (case a) or on main as-is (case b); the PR names the verdict and pastes
   the evidence; `# sha:` header on any capture (I168).

## Verification (PO)

Accepted against the PR's pasted evidence (stress counts, full-suite output,
verdict) and the task record.
