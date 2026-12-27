# Spec: I277 — the Phase 9 plan reuses decision IDs D140–D143

**Status:** accepted: T-5, #581, `d434dde`, released in v0.3.10.
Originally proposed (product-owner, 2026-12-05)
**Origin:** R61 I277 (`docs/REVIEW-PHASE1-R61.md:70-88`).
**Erratum:** R61's fix says "renumber to D146–D149". That is stale: D146–D155
are all consumed since (D146 I284 clone Job / OPERATOR.md:788; D147/D148/D149
agent adapters, v0.3.4; D150–D153 standard-agent runtime; D154/D155 in R64).
R64's next-free note (`docs/REVIEW-PHASE1-R64.md:55-57`) is `D156`, so this
spec renames to **D156–D159**.

## Problem

`docs/PLAN-PHASE9-ADOPTION.md` assigns its four owner decisions the IDs
D140–D143, but those IDs already have other meanings:

- D140 = lessons from a flagged Loop (`docs/PLAN-PHASE8.md:146`);
- D141 = the Judge proxy only lives while judging (`docs/OPERATOR.md:819`);
- D142 = a new leader holds before its first probe (`docs/REVIEW-PHASE1-R58.md:55`);
- D143 = the read-only Planning workspace (`docs/REVIEW-PHASE1-R59.md:33`).

Code comments, operator docs and review rounds cite the old meanings, so a
reader following "D142" into the Phase 9 plan reaches a different decision
than the one they were told about. AGENTS.md says decision IDs are unique
across rounds. The defect is confined to the Phase 9 doc: it uses the IDs in
10 places (lines 56, 65, 73, 102, 279, 295, 311–314) and no other doc uses
D140–D143 *for Phase 9*, so renumbering the Phase 9 doc alone resolves the
conflict without touching the old meanings.

## Users

- Anyone navigating by decision ID: reviewers, builders and the owner who
  grep a `D1xx` ID and expect one document to answer.
- The reviewer, whose R61 finding cannot be closed until the IDs are unique.

## Scope

1. **Renumber the four Phase 9 decisions** in `docs/PLAN-PHASE9-ADOPTION.md`:
   - D140 (which owner repos for dogfood) → **D156**
   - D141 (dogfood cadence / window) → **D157**
   - D142 (live homelab cluster runs) → **D158**
   - D143 (when to submit the CNCF entry) → **D159**
   All 10 occurrences — the four prose references (A0.1/A1/A2/A4) and the
   four decision-table rows plus the two prose repeats — are renamed
   consistently. The decision *content* (question, recommendation, owner
   answer, dates) is unchanged; this is an ID rename only.
2. **The tick and the "Next free IDs" pointer — housekeeping after the
   merge, never on the fix branch (I57/I76).** R64's pointer
   (`docs/REVIEW-PHASE1-R64.md:55-57`, "I290 and D156") predates this
   renumbering and must end correct for the next round. The fix branch
   touches only `docs/PLAN-PHASE9-ADOPTION.md`; the tick (I277's box in R61,
   citing the fix's squash hash on `main`) and the pointer update (to "I290
   and D160") land in a **follow-up housekeeping PR after the fix is
   merged** — a box ticked from a pre-merge branch hash is wrong (I76).

## Out of scope

- **The old meanings:** D140–D143 in PLAN-PHASE8, OPERATOR, R58 and R59 keep
  their IDs and text. Nothing outside the Phase 9 doc is renumbered.
- **Any Phase 9 behaviour or decision:** this changes no dogfood plan, target
  repo, cadence, cluster policy or CNCF timing.
- **I278–I280** (the other R61 items): separate specs if picked up.
- **The in-flight owner PRs** #562, #563, #566, #568, #573, #575, #576, #577:
  none touches `docs/PLAN-PHASE9-ADOPTION.md` (verified against each PR's
  file list); this spec leaves them alone.

## Acceptance criteria

1. `git grep -n '\bD14[0-3]\b' docs/PLAN-PHASE9-ADOPTION.md` prints **nothing**
   (the four old IDs are gone from the Phase 9 doc).
2. The Phase 9 decision table and prose now carry D156–D159 with the same
   content as before: the PR pastes the `git diff` of the file showing ID
   changes only (no decision text, recommendation, answer or date altered).
3. **No new collision:** `git grep -n '\bD15[6-9]\b' docs/` matches only
   `docs/PLAN-PHASE9-ADOPTION.md` (plus, after the pointer update, R64's
   "Next free IDs" line) — not any other doc, plan, ADR, release note or code
   comment. The PR shows the grep output.
4. **Positive control for the old meanings:** `git grep -n '\bD14[0-3]\b'
   docs/PLAN-PHASE8.md docs/OPERATOR.md docs/REVIEW-PHASE1-R58.md
   docs/REVIEW-PHASE1-R59.md` still prints the pre-change match count
   (44 references across the docs tree excluding the Phase 9 doc before the
   change; the PR shows before/after so the old meanings are provably
   untouched).
5. The change is docs-only: the PR touches no Go source, no generated files,
   no manifests. CI (`make test`, `make lint`) is green. No kind run is
   required (docs-only; no shared volume, no behaviour change).
6. **After the fix PR merges,** a follow-up housekeeping PR (docs-only,
   its own branch per the review-protocol) ticks I277's checkbox in
   `docs/REVIEW-PHASE1-R61.md` citing the fix's squash hash — the merge
   commit's subject on `main`, not a pre-merge hash (I57/I76) — and updates
   R64's "Next free IDs" pointer from "I290 and D156" to "I290 and D160".
   This housekeeping does not ride the fix branch.

## Notes for the team

- This is a small, deterministic, no-cluster job — suitable as overnight work
  while kind-ref (b1) is out of service.
- If D156–D159 are no longer free when the branch is cut (a same-night merge
  consumed them), the builder picks the next four consecutive free D IDs and
  says so in the PR; AC3's grep is the arbiter, not this spec's numbers.
- The builder bases on current `main` (not on a stale base) and stages
  explicit paths (I31).
