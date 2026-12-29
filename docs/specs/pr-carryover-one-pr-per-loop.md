# Spec: Delivery invariant — one open PR per Loop name (the per-round new-PR defect)

**Status:** accepted: T-104, #683, `695c280`, released in v0.3.10.
Originally proposed (PO, 2026-12-17)
**Origin:** `docs/ADOPTION-DEFECTS.md`, run 2026-12-12, entry
"Each Loop round opens a new PR instead of updating the open one" (T-72:
round 1 delivered as PR #642, round 2 as PR #649 — same task, two PRs).
The entry sat "open (product decision; not yet sliced)"; the product
decision is made below (PO ruling), which unblocks the slice.

## Product decision (PO, 2026-12-17)

Three rulings, in priority order:

1. **The lookup must not fail open.** The deliver script's PR lookup is
   `EXISTING=$(curl -sfS …) || EXISTING=""`
   (`internal/controller/loop_deliver_job.go:1570`): any curl failure
   (network, rate limit, API error) silently yields "no open PR" and the
   script opens a second one. A lookup error is a deliver error with the
   bounded deliver retries (ADR-0014, T-21) — **never** a new PR.
   **The same fail-closed rule covers the superseded-PR list and close:**
   a failure of the list-open-PRs call or of a close PATCH is a deliver
   error with the bounded retries — never skip the close and create the
   new PR (which would leave two open PRs and break the invariant). A
   delivery is complete only when list + close + create all succeed.
2. **A new instance closes the superseded PR.** When a NEW Loop instance
   (new UID, new delivery branch) of the same-named Loop delivers, the
   deliver Job closes the previous open PR(s) of that Loop (same repo,
   head ref exactly `<prefix><loop-name>-<8 hex>` for that Loop name, other
   than the current branch; T-137 made this match exact) and records the closure (Event on the Loop and
   a line in the new PR body). The invariant after a successful delivery:
   **at most one open PR per Loop name**.
3. **Flow preference: redeliver the existing instance.** The dogfood/aw
   flow prefers the redeliver-annotation path (the still-alive Loop
   instance) so the branch — and the PR — carry over and the existing
   per-branch reuse does the rest. This is flow guidance (docs + the aw
   Loop template note), not operator code.

   **Withdrawn (product-owner, 2026-12-29, T-188): the operator ignores
   redeliver on a delivered Loop, and it would push the same commit again. For
   a new review round, start a new Loop with the same name; ruling 2 closes the
   old PR.**

Ruling 1 is the safety core (it is what makes a lookup blip cost a
duplicate PR instead of a retry). Ruling 2 makes the invariant true
regardless of instance churn. Ruling 3 keeps the common case from
producing a second PR at all.

## Problem

Delivery is idempotent PER BRANCH: the deliver Job looks up the open PR
whose head is the delivery branch and reuses it. The branch is
`<prefix><loop-name>-<uid8>` — stable within one Loop instance, unique per
instance. When round 2 runs on a new instance (recreated after a failed
round), the lookup finds nothing, a second PR opens, and the first PR is
left open forever: nothing closes the superseded PR. Reviewer records and
the merge target fragment, and the repo accumulates parallel PRs per task.

## Users

- The dogfood builders (cox-builder-1 on the homelab cluster): one task,
  one open PR, no lingering duplicates.
- The reviewer/owner: the merge target is unambiguous.
- The repo: no PR accumulation.

## Scope

1. **Fail-closed lookup** (ruling 1) in the deliver push script: a lookup
   curl failure exits the push container with the bounded-retry error path
   (never `EXISTING=""`); the existing per-branch reuse is unchanged when
   the lookup succeeds.
2. **Superseded-PR close** (ruling 2): before creating (and when reusing) a
   PR, the script lists the repo's open PRs, selects the ones whose head
   ref is exactly `<prefix><loop-name>-<8 hex>` for THIS Loop name (T-137)
   and is not the current branch, closes them (state=closed), and records each closure in
   a Loop Event and in the PR body ("supersedes #N, closed"). A failure of
   the list or close step is a deliver error with bounded retries
   (ADR-0014), not a skip-and-create.
3. **Flow guidance** (ruling 3): the dogfood flow docs note the
   redeliver-annotation preference.
4. **T-72 root cause, shown not inferred (I84):** locate T-72's round-2
   deliver Job log / evidence (aw task record, `.samples/` captures).
   Record which case it was — new-instance (expected) or same-branch lookup
   miss (would indict ruling 1's premise) — or record that the log is not
   obtainable. Do not assert a cause without the output.
5. **The ADOPTION-DEFECTS entry:** status moves from
   "open (product decision; not yet sliced)" to the PO ruling (above) +
   slice = this task; dated-closed at merge (the T-26/T-49 pattern).

## Out of scope

- Changing the delivery-branch naming (I81) or the PR body contract.
- Auto-merging or commenting on the superseded PR.
- Closing PRs of DIFFERENT-named Loops or of other repos.
- The redeliver-annotation mechanism itself (it exists; ruling 3 only
  prefers it).
- Gitea-provider parity (the provider API for "list open PRs by head
  prefix" is the GitHub flow's; a Gitea limitation is recorded, not
  half-implemented).

## Acceptance criteria

1. **Lookup fail-closed.** Execution test with a stubbed `curl` on the PATH
   (the shell-script norm): the lookup call exits non-zero (HTTP error,
   non-JSON, timeout) → the push script exits with the deliver error and
   opens NO PR (the stub records no POST to `/pulls`). Positive control:
   the same harness with a successful lookup shows the normal path. The
   exact mutated script block is copied into the harness, not
   re-implemented.
2. **Superseded PR closed.** Execution test: the stubbed `curl` reports an
   open PR for a head ref matching the Loop-name prefix (different branch)
   and none for the current branch → the script closes the old PR
   (stub records `PATCH …/pulls/<n>` with `state=closed`), opens the new
   one, and the PR body carries the "supersedes #<n>" line. Positive
   control: an open PR of a different Loop name is NOT closed.
   Close-failure control: the stubbed `curl` errors on the list call or on
   the close PATCH → the script exits with the deliver error and opens NO
   new PR (the stub records no POST to `/pulls`); a retry after the close
   succeeds completes the delivery with the supersession line.
3. **Per-branch reuse unchanged.** The existing reuse behaviour (same
   branch → same PR, no create, no close) still passes its existing
   execution test unchanged; a lookup that matches the current branch does
   not trigger a close.
4. **Kind run (real GitHub API).** Two Loop instances of the same name
   deliver in sequence on kind (first instance fails after delivery or is
   deleted; second instance redelivers the goal): at the end, exactly one
   open PR for that Loop name, the first closed, the Event + PR-body
   supersession line present. Evidence capture with the `# sha:` header
   (I168). Cluster restored to a build of `main` afterwards, said in the
   PR (I76).
5. **T-72 finding recorded.** The defect entry carries the T-72 case
   determination with its evidence (or an explicit "log not obtainable"
   note). No root-cause assertion without the failing output (I84).
6. **Tests + docs.** `make test` and `make lint` green. D88 grep: the old
   wording ("reusing open PR for the branch" descriptions in
   `internal/` and `docs/` that do not mention the one-PR-per-Loop-name
   invariant) is grepped and pasted with a positive control before the
   verdict; the dogfood flow doc carries the ruling-3 note.

## Notes for the builder

- The script already shells out to `curl` + `python3` for JSON
  (F83e/`f861679`); the prefix filter fits that pattern.
- The Loop name is available to the script (the branch is built from it);
  the delivery-branch prefix format is the I81 one — read it, don't
  re-derive it.
- Bounded retries: reuse the ADR-0014 deliver-retry shape (T-21) — the
  lookup error is one more retried step, not a new mechanism.
- The "list open PRs" call is one page of the dogfood repo's PRs; keep it
  a single call and record the rate-limit header in the evidence.
