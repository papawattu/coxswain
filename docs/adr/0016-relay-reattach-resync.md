# ADR 0016: alert relay re-attach resync — a re-read containing the last accepted line proves the gap is covered

**Status:** built: T-67, #638, `9e7bbc3`; T-128 (#718) and T-135 (#726) changed the
dedup rule. Proposed (2026-12-12, T-65 finding by builder-1; **amended 2026-12-12** for the T-67 design question 1874a75228: the Holder's never-cleared Gap is the second latch layer); owner/orchestrator to accept

**Context**

T-65's e2e evidence (kind-coxswain, 2026-12-12) found that the alert relay
latches `PolicyBlocked=Unknown` permanently after ANY engine-stream
re-attach, on a long-lived operator, until an operator restart:

- The operator had run 14.5h. Four consecutive fresh Loops ended
  `PolicyBlocked=Unknown` even though the block was COUNTED and the stream
  was live (F63 lines attributed the sandbox's blocks in real time).
- Restarting the operator (first attach with `since == nil` → no D118 gap)
  made the next run reach `PolicyBlocked=True` (BlocksObserved) within
  seconds.
- The operator log had ZERO `follow failed` / `stream read ended` lines for
  the engine peers: a clean EOF (no `scanner.Err()`) logs nothing
  (`relay.go` ~:752 logs only when `err != nil`), so the re-attach was
  silent.

Mechanics — LAYER 1 (relay level, `internal/alerts/relay.go`, `follow()`):

- Every re-attach (`since != nil`) calls `attachedNow`, which clears
  `engineFailedByNode[node]` (`:907`). Then `gapPending` is true, and the
  FIRST non-replayed line of the re-read calls
  `degraded(HealthGap, ReasonStreamGap)` (`:732-735`) which re-sets the flag
  (`:944`).
- In a stable live stream there is no further attach, so the flag is never
  cleared again: `engineOK` (`:981`) is false, and `workloadSeen` (every
  30s) keeps rewriting the snapshot Unknown. Only a fresh process (first
  attach, `since == nil`) recovers.
- D118's gap rule — "a first line later than the last accepted alert is a
  gap → Unknown, never a smaller number" (design F62) — is conservative by
  design because KubeArmor's `updatedTime` is non-monotonic, so
  "the re-read covered the boundary" was held unprovable. Its EMERGENT
  consequence — a live, attached, line-producing stream can never again
  make any Loop's count provable on a long-lived operator — goes beyond the
  intended "Unknown, never a smaller number".

Mechanics — LAYER 2 (Holder + condition, found by builder-1 in T-67,
mail 1874a75228): even if layer 1 is fixed, the rotation case stays
latched, because:

- `Holder.noteHealthy` (`relay.go:222`) refuses to clear `HealthGap`
  ("a GAP is never cleared, because the count is genuinely incomplete,
  I32"), and `degrade` never upgrades.
- `recordBlockedActions` (`internal/controller/loop_audit.go`) derives
  `HealthGap`/`HealthUnavailable` → **Unknown, `blockedCount` cleared —
  REGARDLESS OF THE COUNT**. A Loop with 1+ observed, attributed blocks
  stays Unknown and its count is hidden (the observed T-65 behaviour).
- The documented contract (`loop_audit.go` doc, :33-45) makes True
  require "the audit stream was healthy" — so an observed block is
  suppressed forever once the count is even a lower bound.

Why the latch is wrong, not just conservative:

1. **Fail-dead, not fail-closed.** After the first routine re-attach (log
   rotation, API stream close — normal events), `PolicyBlocked` can never
   be True again without a manual operator restart. A safety signal that
   is permanently Unknown provides no safety: it hides the real state
   (blocks ARE being counted and attributed) and makes the enforcement
   guarantee vacuous on any long-lived deployment. Fail-closed means
   "never claim what is not proven", not "permanently refuse to claim
   what becomes proven".
2. **The unprovability is not permanent.** The re-attach re-read is a
   `pods/log` API call with `SinceTime` (`LogSource.Follow`,
   `internal/alerts/discover.go:83`), which returns lines with a per-line
   LOG timestamp ≥ sinceTime, in emission order, to the end of the file,
   then follows live. The `updatedTime` non-monotonicity (D118) is in the
   alert JSON field; the log-line timestamp is the CRI's emission time. If
   the re-read CONTAINS the relay's last accepted line (the anchor), the
   file still retains the tail from the anchor's emission, and every line
   emitted after the anchor (the ENTIRE disconnect window) is in the
   re-read and is consumed. The boundary is then provably covered.
3. **A gapped count is a LOWER BOUND, and a lower bound of ≥1 is a
   complete proof of the True claim.** A gap means lines may be MISSING
   (the count can only be an undercount, never an overcount: re-read
   dedup (D118; `replayState` in `relay_replay.go`) prevents double-counting, and
   attribution is per-line, independent of the gap). An observed block
   stays a proven block no matter what happened before or after it.
   Hiding a proven ≥1 behind Unknown is the same fail-dead error as the
   relay latch — at the condition layer.

**Decision**

Two complementary layers. Neither alone is sufficient: layer 1 fixes the
common (phantom) case for ALL counts; layer 2 makes the surface correct
for ANY gap (phantom or real) whenever the count is ≥ 1.

**Layer 1 — anchor resync (relay level).** A re-attach whose re-read
contains the last accepted line is treated as **provable (no gap)**; the
relay-level healthy state recovers without an operator restart.

1. **Anchor.** Per `follow()` goroutine, track the raw bytes of the last
   accepted line at the current max accepted `updatedTime` (the same value
   that sets `since`, D118/I242). It
   updates wherever `since` advances and in the equal-time (I242) branch.
2. **Resync.** During a re-attach's boundary-filter phase, when a re-read
   line equals the anchor (raw-line equality, compared by hash): skip the anchor line itself (a replay of an accepted
   line) and end the filter for this attach — `boundary = nil`,
   `gapPending = false`. The `degraded(HealthGap, ReasonStreamGap)` call is
   suppressed for this attach, and every subsequent line of the attach is
   accepted as the live continuation (emission order after a line already
   accepted). `attachedNow` has already cleared the node's flag at attach,
   so the node is healthy again.
3. **No anchor in the re-read (rotation / evicted tail).** The relay-level
   behavior is UNCHANGED: the first non-replayed line triggers
   `degraded(HealthGap)` and the node stays degraded until the next
   re-attach or a fresh attach. Because the relay keeps accepting lines
   while degraded (`since` advances), the NEXT re-attach's re-read will
   contain the then-current (recent, retained) anchor and resyncs then.
   Engine-pod replacement is unaffected: a new pod is a NEW follower
   (`since == nil`, bounded `TailLines` first attach) — already clean.
4. **Observability.** Every re-attach logs one V(1) line naming the
   outcome — `resynced at the last accepted line` or `gap: last accepted
   line not present in the re-read` — including on a clean EOF (today a
   clean EOF logs nothing; the 14.5h diagnosis had to rely on the ABSENCE
   of log lines).

**Layer 2 — lower-bound derivation (Holder + condition).** The Holder's
state stays HONEST: `noteHealthy` KEEPS refusing to clear `HealthGap`
(I32) — a gapped count genuinely IS a lower bound, and clearing the state
to Healthy would present that lower bound as an exact count (unsound:
the evicted rotation window is permanently lost, so `N=0` → a
"trustworthy 0" / `False` would be false). Instead, the CONDITION
derivation claims exactly what the lower bound proves:

1. **Rule.** In `recordBlockedActions` (`loop_audit.go`), for the
   `HealthGap`/`HealthUnavailable` branch:
   - **`snap.Count > 0` → `True` (reason `BlocksObserved`)**, publish
     `blockedCount = snap.Count`, and the message renders it as a LOWER
     BOUND: "at least N action(s) blocked …; a stream gap (reason) means
     the count may be a lower bound". The gap is surfaced, not hidden.
   - **`snap.Count == 0` → `Unknown` (as today**, reason `snap.Reason`),
     `blockedCount` cleared (I32: the evicted window cannot be ruled out,
     so 0 is not claimable).
   - `HealthHealthy` (exact count: 0 → `False`, N → `True`), `HealthUnknown`
     (no decision) and no snapshot (absent) are UNCHANGED.
2. **Why this is fail-closed:** a degraded count can only ever be
   under-counted; `True` claims only "at least one block", which the lower
   bound proves; `False` is never claimed while a window is unproven.
   Nothing is promoted to `False`; nothing is claimed that the observed
   lines do not prove.
3. **Timing.** Under layer 2, a Loop with ≥1 observed block is `True`
   ACROSS a real gap (no resync even needed); a Loop at 0 with a real gap
   stays `Unknown` (correct — the hole is permanent for that Loop); the
   phantom case (layer 1) never records a gap at all, so its `False`
   ("trustworthy 0") is restored as well.
4. **Doc/contract update (D88):** the four-state doc at
   `loop_audit.go:33-45` changes: `True` no longer requires a fully
   healthy stream — it requires ≥1 observed AND attributed block; a gap is
   reflected in the message (lower bound) and, at 0, in `Unknown`. The
   `noteHealthy`/`attachedNow` comments keep the I32 wording for the
   Holder state and gain the ADR-0016 note for the relay flag: "stays
   degraded until a re-attach proves the boundary (anchor present —
   ADR-0016)".

**Rejected**

- **`clearGap` on resync (builder-1's original recommendation,
  1874a75228).** Clearing the Holder's Gap to Healthy makes the derivation
  treat the count as EXACT: the message "N action(s) blocked" reads as a
  complete count and `N=0` → "trustworthy 0" / `False` — false when the
  rotation window is permanently lost. It presents a lower bound as a
  fact. Layer 2 achieves the same recovery while keeping the state honest.
- **Keep both latches (relay + "Unknown regardless of count").** Preserves
  the defect: a proven ≥1 stays hidden forever. The T-65 observation
  (block counted, condition Unknown) is exactly this.
- **Clear the flag on a timer / after N healthy lines.** Arbitrary:
  "healthy for a while" is not proof; can claim a smaller number.
- **Re-read the whole file on re-attach (drop `SinceTime`).** Bounded
  `TailLines` exists because a long-lived engine pod's log can be 100 MB
  (`discover.go` first-attach comment); a full re-read on every re-attach
  re-introduces that cost per rotation.
- **Make `since` the anchor's LOG timestamp instead of its
  `updatedTime`.** The relay does not record log-line timestamps (it
  decodes alert JSON); and passing `updatedTime` is already conservative
  (it is ≤ the anchor's emission time, so the re-read window starts at or
  before the anchor).

**Residual risk (accepted)**

- The `SinceTime` filter is timestamp-based: a large NTP step during the
  disconnect window could give a post-anchor line a log timestamp below
  `since`, making it absent from the re-read (undercount; layer 2 keeps
  that Loop Unknown at 0 or lower-bounded at >0). Rare; pre-existing in
  the design (the relay already passes the third clock, `updatedTime`, as
  `sinceTime`); the alternative (permanent latch) is strictly worse.
- **Lower-bound publication (layer 2):** when a real gap is open and the
  count is > 0, the published `blockedCount` is a LOWER BOUND (the
  message says "at least"). Consumers must not treat it as exact. The
  evicted window's lost blocks are accepted as permanent residual
  undercount for that Loop; at 0 the condition stays Unknown, so the
  undercount is never presented as zero.

**Files**

- `internal/alerts/relay.go`: `follow()` (~:615-770) — anchor tracking,
  resync branch in the boundary filter, V(1) re-attach outcome line; doc
  comments at :595-614 (D118 note) and `attachedNow` (:896-905, "stays
  degraded" wording per the ADR note in Decision L2-4).
- `internal/alerts/relay_test.go`: new specs on the existing
  `scriptedSource` (:51).
- `internal/controller/loop_audit.go`: `recordBlockedActions` Gap/
  Unavailable branch (lower-bound rule), the four-state doc comment
  (:33-45), message rendering (lower-bound wording).
- `internal/controller/loop_audit_test.go` (or the reconciler spec that
  covers `recordBlockedActions`): derivation specs per Acceptance 5.
- API: check the `status.policy.blockedCount` field comment in
  `api/v1alpha1` (it documents the count's semantics; a "may be a lower
  bound when the stream is gapped" line if the comment is prescriptive).
- T-65's lab design note: the "fresh operator for `PolicyBlocked=True`
  evidence" caveat is superseded by this ADR (updated by the implementing
  task).
- `docs/TROUBLESHOOTING.md` and any other doc describing the latch
  (implementing task greps, D88, positive control).

**Acceptance**

1. **Spec (layer-1 resync):** scripted source: attach 1 accepts lines up
   to anchor L; stream EOF; attach 2's re-read contains L followed by new
   Block lines → the node's flag is cleared (or never set), the blocks are
   counted and attributed, and the Loop's count is provable
   (`PolicyBlocked=True` reachable) — with NO operator restart.
2. **Spec (layer-1 no-anchor):** attach 2's re-read does NOT contain L
   (truncated) → the relay degrades the node (`HealthGap`,
   `ReasonStreamGap`) and recovers at the NEXT re-attach whose re-read
   contains the then-current anchor.
3. **Mutations, both directions (exact diff + focus command, R28 I92):**
   (a) disable the anchor check (always treat the re-attach as a gap) →
   spec 1 FAILS (node stays Unknown); (b) suppress the
   `degraded(HealthGap)` unconditionally (resync WITHOUT the anchor
   check) → spec 2 FAILS (node healthy without proof).
4. **Specs (layer-2 derivation):** a gapped snapshot with `Count=1`
   → `PolicyBlocked=True` (`BlocksObserved`), `blockedCount=1` published,
   message renders "at least" + the gap reason; a gapped snapshot with
   `Count=0` → `Unknown` (`AuditStreamGap`), `blockedCount` nil (never 0);
   a healthy `Count=0` still → `False` (regression guard); an unavailable
   snapshot with `Count>0` → `True` lower bound (the rule is uniform over
   degraded states).
5. **Kind proof (kind-coxswain, long-lived operator, NO restart):** a Loop
   with a real Block reaches `PolicyBlocked=True`; force a real engine
   stream EOF that leaves the engine pod in place (trigger: a
   stream-SEVERING event — the kubelet restart, the named fallback. NOT
   CRI log rotation: on kind a `logMaxSize` rotation renames the log file
   but the ATTACHED relay stream does not EOF (2026-12-13 observation,
   `.samples/t67-ac5/00-15`: two 1 Mi rotations, no stream close, no
   re-attach), so rotation is not a resync trigger — it proves nothing
   about this ADR and must not be used. The engine pods are the
   `kubearmor-bpf-containerd-*` DaemonSet, and a DS roll or node restart
   replaces the pod, which starts a NEW follower (`since == nil`, already
   clean) and proves the clean-attach path, NOT resync — it must not be
   used either); the new V(1) re-attach line shows the resync outcome (anchor
   present → resynced, or absent → gap); after the re-attach, a fresh Loop
   reaches `PolicyBlocked=True` without restarting the operator — if the
   re-read was an anchor-present resync, also verify a 0-block fresh Loop
   can reach `False` (the trustworthy 0 is back), and if the trigger
   produced a real gap (anchor evicted), verify the 0-block Loop stays
   `Unknown` while any >0-block Loop is `True` with the lower-bound
   message. Evidence under `.samples/` with `# sha:` headers; the re-attach
   log line is the positive control. (2026-12-13: the AC5 run used the
   kubelet-restart trigger and the relay resynced — the observation above
   is why the CRI log-config path was not the one that proved it.)
6. **D88:** grep `internal/` and `docs/` for the old latch wording ("until
   an operator restart", "stays degraded", "the audit stream was healthy
   and at least one action was blocked") with a positive control; every
   hit updated.
