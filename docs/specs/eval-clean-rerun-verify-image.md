# Spec: Clean eval re-run — full cox case on the retagged verify image (T-88/T-98 follow-up)

**Status:** proposed (PO, 2026-12-17)
**Origin:** the T-88 → T-98 → T-100 → T-102 chain. T-88's eval asked
whether CI's go-test signal can move in-cluster; T-98 re-ran the eval
(cox case only) with the in-cluster go-test wiring and got 19 of 30 units
in-cluster because the verify-go image lacked the envtest control-plane
bake; T-100 (`a973470`, #672) baked it into the image but the in-tree
image was stale — "the next clean run must use a freshly built image from
81fb928, not the stale in-tree one"; T-102 (`81fb928`, #674) skips the 2
real-internet SNI dial specs in the verify env. Devops (mail
`4aadb6b55c`, 2026-12-17 09:23Z): "T-88 follow-up eval re-run: the next
clean eval run with the retagged verify image will be the first true
in-cluster go-test signal for the cox case." This spec is that run.

## Problem

The cox-case eval's go-test signal has never been clean: the first
in-cluster run (T-98) proved the wiring but ran 19/30 units in-cluster
(the image gap), so the "how much of the signal moves in-cluster" number
is still provisional. With the control-plane baked (T-100) and the 2
real-internet SNI dial specs excluded from the verify env (T-102), a run
on a freshly built image from `81fb928` produces the first true,
repeatable in-cluster go-test signal for the cox case — the evidence the
adoption/CI story (and the canary note) needs.

## Owner

devops (an evidence/eval task, not a builder code task; no repo change is
expected — a defect found is filed as its own task).

## Acceptance criteria

1. **Fresh image.** The verify-go image is built from `origin/main`
   (`81fb928` or later) with the T-100 control-plane bake, retagged, and
   its digest recorded in the report. The build command + the digest are
   in the capture (no reuse of the stale in-tree image — the exact gap
   T-100 flagged).
2. **Full cox case, in-cluster.** The T-98 eval harness is re-run
   unchanged (same harness, cox case only) against that image: every
   go-test unit the cox case declares runs in-cluster. The unit list with
   per-unit in-cluster status (pass/fail/skipped) is in the report.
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
- The hermes case or other cases (cox case only, per T-98's scope).
- The release cut (T-86) — this run is independent of it.
- Re-deploying anything on kind-coxswain that is not the verify image
  under test.

## Notes for the builder (devops)

- If the build of `81fb928`+ is not yet pushed, building it is step 0 of
  this task, not a prerequisite to wait on.
- The run is load-bearing for the adoption case: do not shortcut a unit
  to keep the run green — a skipped unit with its reason is the honest
  state (I84).
