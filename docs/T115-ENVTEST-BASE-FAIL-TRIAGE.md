# T-115: envtest base-fail triage (T-107 rerun, 2026-12-17)

Spec: `docs/specs/envtest-base-fail-triage.md` (batch 4, PR #688). Task:
T-115. Working base: `origin/main @ 695c280` (T-104). Date: 2026-12-18.

## Scope recap

Two controller envtest specs failed during the T-107 rerun on OLD base trees
(`.samples/eval-t107-rerun/FINAL-REPORT.md`, rows 60-61 and 106):

1. `I47 follow-up (#570): ... [It] T-20: fails the Loop with the distinct
   PlanAttemptLimit reason when the answer-less planning runs reach the bound
   (default 3)` — `internal/controller/loop_phase_block_envtest_test.go:830`
   — base `56f6676` (t28-step-limit case, run verify-4; 918 passed / 1 failed
   of 919).
2. `I284: the first-clone gate (D146 (a))` — two Its: "deletes the clone pod
   + netpol once the Job has recorded success, and keeps the Job as evidence"
   (`:729`) and "pins the Succeeded clone Job's backoffLimit to 0 so no retry
   pod can re-arm the gate after the pin (T-52)" (`:801`) —
   `internal/controller/loop_clone_gate_test.go` — base `061b94f`
   (t53-clone-race case, run verify-1; 972 passed / 2 failed of 974).

Both test files have drifted since those bases (I47 file: `ef5b2c4` #613,
`84c3c99` #634; clone-gate file: `2e32800` #658).

## Verdict: (b) base-specific — both failures

No reproduction on current main. Both failing specs existed ONLY in the eval
pod's `/verify` base snapshot (the case's own TDD specs for the tasks the
eval runs) — not on any mainline commit — and each failed against
base-tree interactions (a not-shipped reason string; the apiserver's
Job-condition validation) that current main does not exercise. Neither is a
flake, and neither indicates a current-main regression. Current main is
green under the R50 stress and on the full suite (below). No product change,
no test change.

### Evidence 1 — the failing specs are not on mainline

The report's line numbers cannot be mainline lines:

- `56f6676:internal/controller/loop_phase_block_envtest_test.go` is 726
  lines; `061b94f`'s copy is 807 lines. The failing It is at line 830 in the
  eval's `/verify` tree — a file shape that exists only in the base snapshot
  (the failing run says "Ran 919 of 919 Specs" — the base snapshot's
  spec set, with the case's TDD spec added).
- `internal/controller/loop_clone_gate_test.go` is 662 lines at BOTH
  `56f6676`, `061b94f` and `origin/main`, with an identical It list at all
  three. The failing Its are at lines 729/801 in the `/verify` tree only.
- `PlanAttemptLimit` appears NOWHERE on mainline — not in code, not in docs:
  `git grep -i planattemptlimit` → zero matches at `56f6676`, `061b94f` and
  `origin/main`.

### Evidence 2 — t28: a stale reason-string expectation against the shipped design

The t28 failure (check-1 log, run verify-4, verbatim, ANSI-stripped; source:
`.samples/eval-t107-rerun/t107-steps120/eval-t107-steps120-cox-t28-step-limit/eval-t107-steps120-cox-t28-step-limit-verify-4-vl79x.check-1.log:137-156`)
is a reason-string assertion:

    [FAILED] the distinct terminal reason (not the I47 PhaseBlocked bound):
    &Condition{Type:Failed,Status:True,...,Reason:PhaseBlocked,
    Message:phase Planning held by a blocked claim 3 times: maxSteps reached
    without a final answer,}
    Expected
        <string>: PhaseBlocked
    to equal
        <string>: PlanAttemptLimit

The eval base's TDD spec — whose own STEP label names the shipped I47
`PhaseBlocked` bound as the thing it is NOT testing — expected a distinct
`PlanAttemptLimit` terminal reason that was never shipped. The shipped design
fails an answer-less planning bound through the I47 bounded count with the
distinct `PhaseBlocked` reason, and the current mainline I47 spec covers that
shipped behavior:

- `It("bounds the count on DISTINCT terminations: holds below the bound, and
  fails the Loop terminally with the distinct PhaseBlocked reason at the
  bound")` (`loop_phase_block_envtest_test.go:273`)
- `It("bounds the A2 re-run: ... the bound still reaches terminal Failed
  (PhaseBlockFailed)")` (`loop_phase_block_envtest_test.go:716`)

### Evidence 3 — t53: the spec's own helper hit the apiserver's Job-condition validation

Both t53 Its failed in the step `the clone completes and the Job records
success`: the spec's helper wrote `Complete=True` into the Job's
`status.conditions`, and the 1.34.0 apiserver — the D5 envtest pin
(`ENVTEST_K8S_VERSION ?= 1.34.0`, Makefile:774; the SAME version the eval
pod and
this triage use) — rejected it (verbatim, source:
`.samples/eval-t107-rerun/t107-steps120/eval-t107-steps120-cox-t53-clone-race/eval-t107-steps120-cox-t53-clone-race-verify-1-k2564.check-1.log:150,196`):

    Job.batch "cg-race2-clone" is invalid: status.conditions: Invalid value:
    cannot set Complete=True condition without the SuccessCriteriaMet=true
    condition   (likewise cg-race4-clone)

Current main is unaffected: no mainline spec writes `Complete=True` into Job
conditions — `grep -n "SuccessCriteriaMet\|Complete"
internal/controller/loop_clone_gate_test.go` → no matches; the clone-gate and
T-53 specs mark success with `job.Status.Succeeded = 1` (a field the
apiserver accepts).

Behavioral successors — the old Its' coverage on current main:

- old It 1 (delete clone pod + netpol on recorded success, keep the Job):
  `It("holds the sandbox Suspended while the first clone is not done and
  releases it on the recorded baseCommit (I284)")`
  (`loop_clone_gate_test.go:146`) — asserts the clone pod and netpol are
  deleted and the Job is kept (as evidence, until its 24h TTL — T-79).
- old It 2 (pin `backoffLimit=0` so no retry pod re-arms the gate): the
  backoffLimit pin was NEVER shipped. The T-52 race (devops' kind run on lab
  `061b94f` — the same commit as the t53 eval base —
  `.samples/t52-lab-061b94f/run1-failed/06-root-cause.md`) was fixed by T-53
  via cleanup ordering: `cleanupCloneJob` (loop_clone_job.go:431) must not
  delete a clone pod (or remove the clone netpol / clear the stale condition)
  while the clone Job can still spawn a retry pod, so the re-arm window closes
  by construction. Covered by
  `loop_t53_clone_job_race_test.go` (3 specs, incl. AC2 "keeps the pinned +
  succeeded steady state stable: no new clone pod re-arms the gate, the Job
  is kept"). The clone Job keeps `backoffLimit = 3`
  (`loop_clone_job.go:74`).

### R50 stress on current main (AC1)

Method: ginkgo v2 refuses `go test -count>1` ("Ginkgo does not support using
go test -count to rerun suites. Only -count=1 is allowed"), so `-count=200`
is run as **200 independent `go test -count=1` invocations** — each a fresh
suite run + fresh envtest (1.34.0) — with `GOMAXPROCS=1`, on
`origin/main @ 695c280`, under the host test lock (`flock
/tmp/coxswain-test.lock`). Envtest only; no kind run; no live cluster.

- Focus A: `I47 follow-up (#570)` describe (13 specs) — the current I47/#570
  spec — **0/200 FAIL** (04:41 → 07:08 UTC, 2026-12-18).
- Focus B: `I284: the first-clone gate` + `T-53:` describes (17 specs — the
  successors of the two old t53 Its; the old Its no longer exist in the
  mainline, so Focus B is the current-main coverage of the same
  behavior) — **0/200 FAIL** (07:08 → 09:20 UTC, 2026-12-18).
- Master log: `/tmp/t115-stress.log` (opens with `# sha: 695c280`); per-run
  logs `/tmp/t115-A-run<N>.log`, `/tmp/t115-B-run<N>.log` (400 files, not
  committed — the master log's per-run PASS lines + the two DONE lines are
  the recorded evidence; all 400 runs passed, so no per-run failure output
  exists to paste).

### Full-suite + lint gate on main (AC2, AC5 — case b: "on main as-is")

- `make test` on `origin/main @ 695c280`: GREEN — `MAKEMTEST_RC=0`;
  `ok github.com/papawattu/coxswain/internal/controller 1492.339s coverage:
  88.9% of statements` (log `/tmp/t115-main-maketest.log`, opens with
  `# sha: 695c280`).
- `make lint` on `origin/main @ 695c280`: GREEN — `LINT_RC=0` (log
  `/tmp/t115-main-lint.log`, opens with `# sha: 695c280`).

## Conclusion

Both failures are artifacts of the eval base trees (case TDD specs against
pre-implementation code and against the apiserver's Job-condition
validation), not flakes and not mainline regressions. No product change. No
test change. Close with no change (spec scope item 3, verdict b).
