# Spec: T-128 — the relay must not re-emit already-emitted lines on a resync re-read (duplicate F63 lines, count overcount)

**Status:** accepted: T-128, #718, `879f056`. Not in a release yet.
`docs/specs/t128-index-cap.md` replaces ruling 2 and criterion 9.
(product-owner, 2026-12-21; ruling 1 amended 2026-12-27, see "Amendment")
**Decision: option (a)** — dedup of already-emitted lines on a resync
re-read, restoring ADR-0016's invariant as written. Option (b)
(document the over-delivery, relax the invariant) is **rejected**.
Severity: **P2** (qa's proposal, adopted).

**Origin:** the T-116 flake (`internal/alerts`
TestRelayKeepsOutOfOrderLines, 1 failure in many runs) was reproduced as a
real double-delivery while qa fixed the test (PR #698, test-only). Per the
T-116 acceptance condition ("if real double-delivery, file a defect spec to
PO"), qa filed bug **T-128** and asked the PO for the dedup decision (mail
ee3e4d5917, 2026-12-21; full trace + repro: `qa/T-116.md`,
`.samples/t116/before-stress.txt`). The T-116 test-only fix stands
independently of this spec and does not pin the re-emit as expected
behaviour.

## Problem

ADR-0016's layer-1 resync (`docs/adr/0016-relay-reattach-resync.md:78-110`,
`internal/alerts/relay.go` follow loop): a re-attach whose re-read contains
the anchor (the last accepted line at the max accepted `updatedTime`) is
treated as provable — the anchor line is skipped, the boundary is lifted,
and "every subsequent line of the attach is accepted as the live
continuation". The ADR's count guarantee rests on this premise:

> "the count can only be an undercount, never an overcount: re-read dedup
> (D118 `boundarySeen`/`sinceAtMax`) prevents double counting"
> (docs/adr/0016-relay-reattach-resync.md:78)

The dedup that actually exists is **boundary-instant only**: `sinceAtMax`
holds the raw lines accepted AT the max accepted time (relay.go:641-651);
`boundarySeen` is its copy for the re-attach filter (relay.go:690-699); the
filter skips Before-boundary lines, the anchor line, and `boundarySeen`
lines (relay.go:736-750). D118 out-of-order tail lines — accepted live,
strictly earlier `updatedTime` than the boundary, physically AFTER the
anchor in the file — match no skip branch: the boundary is lifted at the
anchor and they are re-accepted, then re-emitted on every filter cycle
(5 ms in the repro). `Holder.observe` (relay.go:202) has no content dedup,
so a re-emitted BLOCKED line increments `snap.Count` again.

Consequences (all on the ROUTINE re-attach path — ADR-0016's own AC5 kind
run demonstrates the resync; with 30% of real agent lines out of order
(D118, kind-ref run 10), a typical disconnect window contains such lines):

- **F63 audit trail:** duplicate lines for the same alert record — the
  audit shows one action twice (corrupted audit data, not a trade-off).
- **Counts:** `blockedCount` (exact on a Healthy stream) can be HIGHER
  than the number of distinct blocked actions, breaking the
  undercount-only invariant that the layer-2 lower-bound logic
  (docs/adr/0016-relay-reattach-resync.md:74-78: "a gapped count is a
  LOWER BOUND") builds on. An overcount is not a bound at all.
- **D119 learn summaries:** same-key duplicate records bump their Count —
  policy-suggestion input inflated by delivery, not by behaviour.

The design tension named in T-128: a resync re-read cannot tell an old
already-emitted out-of-order line from a new one **by content alone** — a
new line could look identical to an old one. The ruling below resolves it
by fixing the semantics of the count and preferring suppression in ties.

## Decision (product-owner ruling)

1. **Option (a): the relay keeps an emitted-lines index and a re-read
   (resync or not) never re-emits a line already in the index.**
   Identity: the **raw line bytes** — the same identity the existing
   anchor/`boundarySeen` machinery already uses. Consequence, stated
   plainly: the count semantics are **distinct alert records observed in
   this relay's lifetime**; a double delivery of the same record (resync
   re-serve, stream replay, agent retry) counts once. The builder must
   verify with real testdata (e.g. `kubearmor-out-of-order.jsonl`) that a
   byte-identical record is the SAME alert record (the content carries the
   per-event `updatedTime`), and record the evidence in the PR. If two
   distinct events could produce byte-identical lines, the tie case is a
   **suppression — an undercount, which the invariant allows — never an
   overcount**. When in doubt, suppress.
2. **Retention: the index covers the relay's lifetime** (per `follow()`
   goroutine; the relay dies with the node's tracking). One entry per
   distinct line; the alert stream is low-volume, so the cost is small.
   Bounded retention / eviction is acceptable ONLY with a proof in the PR
   that the bound is at least the largest possible re-read window — and a
   disconnect can be arbitrarily long, so the honest default is the
   lifetime index. A hash of the line (instead of the raw bytes as map
   key) is fine; a hash collision is another suppression tie (undercount).
3. **D118 kept:** a genuinely NEW line at or before the boundary instant
   (not in the index) is still accepted and counted. The index skips only
   lines already emitted.
4. **ADR-0016 is NOT changed.** The invariant text stays; the fix makes
   the layer-1 premise true (re-read lines that are not new are skipped;
   new lines are consumed). If the builder clarifies a sentence in the
   ADR or a stale relay.go comment (house rule D88: grep the old wording
   across `internal/` and `docs/` before the verdict), it is docs-only and
   cited in the PR.
5. **Option (b) is rejected.** Duplicate F63 audit lines are corrupted
   audit data; D119 double counts inflate what the agent learns; and the
   layer-2 logic only works because a gap is a lower bound — an overcount
   silently destroys that. Documenting the trade-off instead of fixing it
   would trade a bounded P2 defect for a permanent invariant violation on
   every routine re-attach.

## Amendment (product-owner, 2026-12-27)

Builder-1 found a case that ruling 1 got wrong. The proxies stamp their audit
records to the second (`cmd/egress-proxy/main.go`, `time.RFC3339`). Two
blocked requests in one second can therefore give two byte-identical lines.
Byte-identical lines are not always the same alert record.

This text replaces ruling 1 where the two differ:

- A line is skipped only if an **earlier attach** of the same follower
  accepted it. That is what a re-read is.
- The index adds no skip within **one attach**: identical lines there both
  count, as they did before this fix. The existing dedup at the boundary
  instant of a re-attach stays.
- A new line that is identical to a line from an earlier attach is skipped.
  This is the tie case. It can only make the count too low, never too high.

The count is therefore the number of lines accepted, without re-reads. It is
not the number of distinct lines.

## Scope

1. `internal/alerts/relay.go` (follow loop): the emitted-lines index
   (raw bytes or a full-line hash; lifetime-scoped per goroutine). Record
   every line accepted on the live path. In the re-attach boundary-filter
   phase, skip lines in the index **in addition to** the existing
   anchor/`boundarySeen` skips — and **after the resync lifts the
   boundary**, keep skipping index members (the currently-uncovered
   lines-5/6 case of the repro).
2. `Holder.observe` (relay.go:202) is UNCHANGED: the count stays per
   accepted emission; the fix is at the delivery side, so the count ends
   up per distinct record.
3. F63 audit: the audit emits on the accept path, so the upstream dedup
   covers it; the PR must show (unit spec or the kind run) that one record
   yields one audit line across a resync.
4. D119 learn summaries: inherit the fix; verify the existing D119 specs
   still pass and cover the resync case (add one if not).
5. No CRD, operator, or webhook change. No change to the boundary-instant
   dedup behaviour for the boundary-instant case (TestRelayReattachSkipsOnlyReplayedLines
   stays green).

## Acceptance criteria

1. **Static-resync case pinned (currently NO spec pins it — qa's named
   gap):** the T-128 repro (PR #698's test in its BEFORE state: single
   scripted attach of the 6 real testdata lines from
   `kubearmor-out-of-order.jsonl`, Retry=5 ms; the scripted source
   re-serves the same 6 lines on re-attach) with the fix applied emits
   **exactly one line each of the 6 across at least 3 re-attach cycles**
   (the repro re-emits every 5 ms cycle, so a single cycle would not pin
   it).
2. **D118 kept:** a NEW out-of-order line (strictly-earlier
   `updatedTime`, LOG timestamp after the anchor, never previously
   emitted) is accepted and counted exactly once across a resync re-read.
3. **Record identity evidence (real output, R49 I220):** for proxy lines, see
   "Amendment" and criterion 10. For KubeArmor lines, the PR carries
   the real-testdata check that byte-identical content implies the same
   alert record (the per-event `updatedTime` in the content); if it cannot
   be established, the PR states the tie case is a suppression
   (undercount) and names the affected shape.
4. **F63 audit:** no duplicate audit line for one record across a resync
   (asserted in the unit spec and shown in the kind run).
5. **D119:** the existing D119 specs pass unmodified or gain a resync case
   asserting the summary Count is not double-counted.
6. **Mutation (I92/R50):** the EXACT diff removing the post-resync index
   check (name the occurrence; count occurrences first) makes the
   static-resync spec FAIL. The outcome is timing-dependent (5 ms cycle),
   so run `-count=20` under the same stress as the T-116 before-run and
   report the FAIL count.
7. **Kind run (ADR-0016 AC5 precedent):** on a kind cluster, a real
   re-attach (stream interruption) whose re-read contains the anchor shows
   (a) the F63 audit count is stable across the re-attach (no re-emit) and
   (b) a new line emitted during the disconnect is delivered after the
   resync. Evidence in `.samples/` with a `# sha:` header; paste the key
   output in the PR.
8. **ADR-0016 byte-identical** in the count-invariant sentence; any docs
   edit is docs-only and cited (D88).
9. **Retention:** lifetime index, or a bounded retention with the
   bound-proof in the PR (review gate).
10. **Identical lines in one attach (amendment):** two real byte-identical
    egress-proxy lines in one attach give two audit lines and a count of 2.
    The count stays at 2 after at least 3 re-reads. The spec fails when the
    index skips identical lines within one attach too.

## Sequencing (orchestrator's lane)

- **After D7** (T-118/T-119): the local builder lane has this repo's
  relay test harness and e2e history; the cox-builder-1 remote stall risk
  is specific to the D7 feedback gap, but the relay's re-attach semantics
  belong where the ADR-0016 kind tests run.
- **Not a gate on the v0.3.10 cut** (Dec 22 04:00-05:30Z window): D7 has
  not started, so this realistically rides the NEXT cut after D7.
- T-116 itself (flake reproduction + test-only fix PR #698 + this spec
  filed) meets its acceptance condition and can go to its verdict
   independently of this fix.
