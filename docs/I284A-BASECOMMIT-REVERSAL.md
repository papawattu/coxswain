# I284A: the baseCommit set→empty reversal — provenance investigation

Status: investigation note, branch `note/basecommit-reversal` (builder 1, 12-05).
Answers the open question named in #574 round 2 (review queue 12-05 ~02:25):
"an I284A timeline contradiction (the baseCommit set-to-empty reversal = the real
open question)".

Every claim below cites the raw evidence (file + line) or the incident code at
`2a73073` (the build that ran: `i284-2a73073`, evidence.txt §3). The two Loop
instances are kept distinct throughout: instance 1 = uid
`eefc5b4e-92b0-4eed-a26b-f885a77256c1` (created 05:50:36Z), instance 2 = uid
`d3e0edd8-99f6-4b7c-a693-1a4b86cd5e9b` (created 06:18:48Z).

## Evidence (all paths under `.samples/i284a-kind-20261203/`)

### E1. The API held the pinned value at 06:16:14Z (instance 1)

`raw/loop.yaml` — captured 06:16:14.73Z (file mtime) by `kubectl get` (direct to
the apiserver; no operator cache in the read path):

- :15 `resourceVersion: "3722"`; :16 `uid: eefc5b4e-…`
- :39 `baseCommit: b4b202dc5a4c0f820e965505f9f9a8d91b7b1fbe`
- :88–90 `WorkspaceCloneFailed` `lastTransitionTime 2026-12-04T06:06:23Z`,
  `reason: Resolved`
- :108 `phase: Failed`

### E2. The operator decided on an EMPTY baseCommit at 06:16:35Z

`raw/operator-logs-coxswain-controller-manager-7c9d5977b4-tn8gn.log`
(2711 lines, 2026-12-04T05:49:04Z .. 07:46:27Z, per evidence.txt :192):

- line 426 (06:16:35Z): Warning event, object `{kind: Loop, uid: eefc5b4e-…,
  resourceVersion: "5027"}`, reason `CloneFailed`, message "the clone Job
  i284-loop-clone succeeded but its pod is gone and status.baseCommit was never
  recorded; delete the clone Job to re-run the clone".
- line 428 (06:16:35Z): `Created clone Job` (reconcileID 9ae7842a) — the clone Job
  (and its netpol, `raw/live-clone-netpol.yaml`, created 06:16:35Z, evidence.txt §9)
  was re-created in the same second.

### E3. Both 06:16:35 branches require an in-memory empty baseCommit

At `2a73073`:

- `internal/controller/loop_clone_job.go:97-100` — `cloneJobNeeded`:
  `return loop.Spec.Workspace.Repo != "" && loop.Status.BaseCommit == ""`.
- `internal/controller/loop_clone_job.go:191` — `ensureCloneJob` is the only caller
  of the CloneFailed branch (`cloneJobOutcome`, :276–296, message at :291) and of
  the NotFound create branch ("Created clone Job"); both are reachable only when
  `cloneJobNeeded(loop)` is true, i.e. only when the in-memory `Status.BaseCommit`
  is empty (the repo is set — `raw/loop.yaml` spec.workspace.repo).
- The ONLY non-test writer of a non-empty baseCommit is
  `internal/controller/loop_controller.go:3319` (`recordBaseCommitFromClone`,
  :3302–3325 — the clone pod termination-message read-back).
  `git grep -n "Status.BaseCommit =" 2a73073 -- internal/ ':!*_test.go'`
  (scoped to non-test files) shows exactly one assignment and four
  reads/guards, and nothing else:

      2a73073:internal/controller/loop_clone_job.go:98:	return loop.Spec.Workspace.Repo != "" && loop.Status.BaseCommit == ""
      2a73073:internal/controller/loop_controller.go:3319:		loop.Status.BaseCommit = sha
      2a73073:internal/controller/loop_controller.go:4402:	return loop.Spec.Workspace.Repo != "" && loop.Status.BaseCommit == "" &&
      2a73073:internal/controller/loop_judge_job.go:476:	if loop.Status.BaseCommit == "" || verifiedCommit == "" {
      2a73073:internal/controller/loop_verify_job.go:315:	if loop.Status.BaseCommit == "" {

  No non-test code path ever writes the field to empty: it can only
  disappear from a full status replace carrying a stale value.
- Positive control (the scope is doing work): the unscoped
  `git grep -n "Status.BaseCommit =" 2a73073 -- internal/` additionally hits
  58 test-fixture setup lines in 30 `*_test.go` files — including the one
  write to empty in the whole tree,
  `internal/controller/loop_f70_fork_init_gate_test.go:188`
  (`c.Status.BaseCommit = ""`). Those fixture lines are exactly what the
  `':!*_test.go'` scope excludes; the conclusion above is about non-test
  code only.

### E4. The pin write landed by 06:06:23Z (and the earlier CloneFaileds pre-date it)

- `raw/clone-job.yaml` (instance 1's final clone Job): :6 created 06:06:18Z,
  :155 completionTime 06:06:22Z, :171 `succeeded: 1`.
- `WorkspaceCloneFailed → Resolved` is set only by `cleanupCloneJob`
  (`loop_clone_job.go:338–371`, "the clone is complete (or the repo was removed)"),
  which runs only when `!cloneJobNeeded` — i.e. only with an in-memory
  non-empty baseCommit (repo is set). The condition's
  `lastTransitionTime 06:06:23Z` (E1) therefore places the pin — the read-back of
  this Job's pod — at 06:06:23Z.
- The six earlier CloneFailed events (log lines 168, 291, 373, 399, 408, 417;
  05:58:24Z .. 06:06:18Z) are the PRE-pin re-triggers: the clone pod was
  repeatedly deleted before the read-back (evidence.txt §11b). They do not
  contradict E1/E2 — they are the same failure mode, while baseCommit was still
  legitimately empty.

### E5. The clobber window is (06:16:14.73Z, 06:16:35Z]

The API held the pinned value at the start of the window (E1); the operator's
06:16:35Z decision required an empty in-memory value (E2/E3). Whatever dropped
the pinned value wrote the API inside that 21-second window. The window is the
burst triggered when the builder deleted instance 1's clone Job to capture the
clone netpol live (evidence.txt §9, §11b): the Job's deletion and its pod's
deletion enqueued the Loop, and the burst's reconciles are the only Loop activity
in the log between 06:06:23Z and 06:18:48Z (the log is silent 06:06:23Z →
06:16:35Z; the terminal-phase Loop is not re-queued on a timer).

Note: the rv gap (3722 → 5027) is a cluster-wide monotonic `resourceVersion`;
it proves the 06:16:35Z decision post-dates the 06:16:14Z capture — not that the
Loop itself was written 1305 times.

### E6. The incident write path can drop the field, and has no guard

At `2a73073`:

- `internal/controller/loop_controller.go:941` — Reconcile entry reads the Loop
  from the (cached) client.
- `internal/controller/loop_controller.go:1380–1384` — `finalizeLoopStatus`
  writes the whole in-memory status with a full `Status().Update`; nothing
  restores `baseCommit` first.
- rv-refresh-without-status-refresh sites (the in-memory `resourceVersion` is
  brought current while `Status` keeps whatever the entry read carried):
  - `internal/controller/loop_quiet_marker.go:141` — re-Get after the annotation
    patch, `loop.ResourceVersion = fresh.ResourceVersion`.
  - `internal/controller/loop_f93a_unschedulable.go:308, 346, 397` — the patch
    response's new rv.
- Single operator, single worker: `config/manager/manager.yaml:24`
  `replicas: 1`; operator log line 21 `"worker count": 1`. There is no second
  writer in the operator; the builder's `kubectl` commands in the window are
  reads plus the Job deletion (which writes the Job, not the Loop).

### E7. This exact race is routine in the log: 17 conflicts

17 `Reconciler error` lines, all 409s ("the object has been modified"): lines
26 (05:53:25Z), 172 (05:58:29Z), 446 (06:18:49Z), then a ~5-minute cadence on
idle instance 2 (06:23:50Z, 06:28:53Z, 06:33:56Z, 06:38:58Z, 06:43:58Z,
06:49:02Z, 06:54:05Z). Line 172 is the quiet-marker pass (the "memory PVC not
Bound" event at 05:58:29Z): the rv-refresh at loop_quiet_marker.go:141 did NOT
prevent the conflict there. The clobber is the same race resolving the other
way — a stale in-memory status plus a current rv writes cleanly, silently.

### E8. The mechanism is demonstrated, and the guard is proven

`40c263d` (branch `fix/i284-basecommit-lost-update`, #573): the commit message
names rv 5027 / rv 3722 and the `finalizeLoopStatus` full status replace as the
writer class. `internal/controller/loop_clone_job_clobber_test.go`:

- spec 1: a full status replace with a stale (empty) baseCommit and a current
  resourceVersion clobbers the pinned value — the incident, reproduced;
- spec 2: `restorePinnedBaseCommit` (re-reads the immutable field from the
  non-cached `apiReader` before the replace, at Reconcile entry and in
  `finalizeLoopStatus`) preserves it.
- Mutation: removing the restore line kills spec 2 (review queue 12-04,
  `.samples/basecommit-lost-update-20261204/mutation-clobber-restore-removed.*`).

## What follows

1. **The reversal is real.** The pinned value (E1) was lost between 06:16:14.73Z
   and 06:16:35Z (E2, E5). It is not a read-back that "never happened": the pin
   demonstrably landed (E4) and was still in the API 21 seconds before the
   decision (E1).
2. **The writer is the Loop controller** — the only controller of the Loop's
   status (single pod, single worker; E6) — and the only way the field can
   disappear is a full status replace carrying a stale (empty) in-memory value
   (E3: nothing writes the field to empty).
3. **The demonstrated write path is `finalizeLoopStatus`** (E6), the only status
   write that can pair a stale status with a current rv (the rv-refresh sites).
   #572 (merged) is NOT this writer: its `apiReader` guard makes the clone POD
   read-back non-cached; it does not guard the Loop's own status replace.

## What the raw evidence cannot establish (stated, not asserted)

- **Which specific reconcile/write dropped the pin.** A successful trailing
  `Status().Update` is silent — the log shows the 06:16:35Z decision (E2), not
  the clobber write itself. No log line identifies the writer pass.
- **Why the deciding object's in-memory status was stale (empty) at 06:16:35Z.**
  The entry object's field state is not logged, and the log contains no
  watch/reflector errors. The 10-minute silent window (06:06:23Z → 06:16:35Z)
  hides whether a stale in-memory object survived it or the cache re-synced
  during the burst; both remain possible and neither is shown. The 409 history
  (E7) shows the race is routine for this operator; that is evidence of the
  mechanism's reach, not of the specific instance.
- The §11b statement "the manual re-trigger left baseCommit unpinned" is an
  endpoint description (the field was empty at the 06:18:41Z deletion), not an
  explanation of the mechanism.

## Disposition

The guard (#573, `40c263d`) makes the write path safe regardless of which
specific write performed the incident clobber: with `restorePinnedBaseCommit` in
place, no full status replace can drop an already-pinned baseCommit, so the
demonstrated class is closed without having to identify the one unobserved
write. The residual open question (why the deciding object was stale) is a
cache/watch-liveness property of the incident run and is unprovable from the
saved evidence; if it recurs with the guard in place, the guard's own entry-sync
log line (added in `39e81ba`) will name the pass.
