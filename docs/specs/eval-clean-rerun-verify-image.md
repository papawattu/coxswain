# Spec: Clean eval re-run — full cox case on the retagged verify image (T-88/T-98 follow-up)

**Status:** accepted: T-107 (an evidence task, nothing to merge).
Originally proposed (PO, 2026-12-17)
**Origin:** the T-88 → T-98 → T-100 → T-102 chain. T-88's eval asked
whether CI's go-test signal can move in-cluster. T-98 re-ran the T-88
pair — both profiles: the 16-case steps-120 harness and the 9-case cox
profile (T-98 record: "grades 10/16 + 6/9 cox") — with the in-cluster
go-test wiring; the coxswain cases' `go test ./...` check could not go
green in-cluster because the consumed verify-go image lacked the envtest
control-plane (T-100's root cause: BeforeSuite fails with "fork/exec
/usr/local/kubebuilder/bin/etcd: no such file or directory"). The
provisional in-cluster figure reported for T-98 is not re-derivable from
the captures; this run's report states the number (AC6). T-100
(`a973470`, #672) baked the control-plane into the verify-go image; T-102
(`81fb928`, #674) skips the 2 real-internet SNI dial specs in the verify
env. The consumed image had to be retagged: the pushed
`coxswain-verify-go:3932be3` predates #674, so "retag/rebuild from
81fb928 (main now) and update the eval template pin to that sha BEFORE any
next eval round" (orchestrator → devops, `cf9b56c037`, 2026-12-16
20:23Z). This spec is that run — the first true in-cluster go-test signal
for the cox case (PO wording, relayed in `7ba4531798`).

## Problem

The cox-case eval's go-test signal has never been clean: the first
in-cluster run (T-98) proved the wiring, but the coxswain cases' go-test
check could not go green in-cluster (the image gap), so the "how much of
the signal moves in-cluster" number is still provisional. With the
control-plane baked (T-100) and the 2 real-internet SNI dial specs
excluded from the verify env (T-102), a run on a freshly built image from
`81fb928` produces the first true, repeatable in-cluster go-test signal
for the cox case — the evidence the adoption/CI story (and the canary
note) needs.

## Owner

devops (an evidence/eval task, not a builder code task; no repo change is
expected — a defect found is filed as its own task).

## Acceptance criteria

1. **Fresh image.** The verify-go image is built from `origin/main`
   (`81fb928` or later) with the T-100 control-plane bake, retagged, and
   its digest recorded in the report. The build command + the digest are
   in the capture (no reuse of the stale in-tree image — the exact gap
   T-100 flagged).
2. **The cox profile, in-cluster.** The T-98 eval harness is re-run
   unchanged, scoped to the cox profile — the 9 coxswain cases of the
   16-case harness (the same set that produced T-98's "6/9 cox" grade;
   NOT the 16-case steps-120 profile). The report lists all 9 case names
   and, for each case, its declared go-test units with per-unit
   in-cluster status (pass/fail/skipped); every declared go-test unit runs
   in-cluster.
3. **Skips are explicit (I84).** The 2 real-internet SNI dial specs
   (T-102) are recorded as skipped-in-verify-env in the report — never a
   PASS line for them; any other unit that cannot run in-cluster is
   recorded as skipped with the reason, not silently host-run or dropped.
4. **Failures root-caused (I76/I84).** Any in-cluster unit that fails
   carries the failing command + output in the report, and a defect is
   filed (with the exact mutation/observation that shows the cause); a
   failure is never marked pass or retried away.
5. **Evidence.** The capture is saved with the `# sha:` header (I168)
   before anything it describes is cleaned up (I92), in the established
   eval-capture location (`.samples/eval-*`, the T-98 pattern), and the
   report names the file + line for each cited result (I84).
6. **The number, stated.** The report states the final in-cluster
   signal: units declared / units passed in-cluster / units skipped with
   reasons — the replacement for T-98's provisional 19/30.

## Out of scope

- Changing the eval harness or the T-102 SNI exclusion (a change is its
  own task with its own mutation spec).
- The 16-case steps-120 profile and the other cases (this run is the
  cox profile only; a steps-120 re-run is its own task if wanted).
- The release cut (T-86) — this run is independent of it.
- Re-deploying anything on kind-coxswain that is not the verify image
  under test.

## Notes for the builder (devops)

- If the build of `81fb928`+ is not yet pushed, building it is step 0 of
  this task, not a prerequisite to wait on.
- The run is load-bearing for the adoption case: do not shortcut a unit
  to keep the run green — a skipped unit with its reason is the honest
  state (I84).
