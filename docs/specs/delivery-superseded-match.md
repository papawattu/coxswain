# Spec: a delivery never closes another Loop's pull request

**Status:** merged: T-137, #727, `2a8b19e`. Not accepted yet: the verdict of the review
is still missing. (PO, 2026-12-27)
**Priority:** P1. The next release waits for it.
**Origin:** found by cox-builder-1 in the T-106 clean run, on the released v0.3.10.

## Problem

When a Loop delivers, it closes the open PRs of earlier Loops with the same name
(T-104, ruling 2). The check is too wide. It takes every open PR whose branch
starts with the Loop's name and a hyphen:
`ref.startswith(prefix + "-")`, `internal/controller/loop_deliver_job.go:1783` on
`main` at `9861ffa`. So Loop `x` also closes the PR of Loop `x-2`.

Seen on 2026-12-27: Loop `loop-sample` closed PR 63 of `coxswain-sandbox`. That
PR has the branch `coxswain/loop-sample-2-5bcd63e7`, so it belongs to Loop
`loop-sample-2`. The deliver log calls it "an earlier instance of Loop
loop-sample".

## Users

Anyone who runs two or more Loops on one repo. They lose an open PR that they
still want, and the log gives a wrong reason. They can reopen it by hand.

## Decisions

1. **Match the exact branch shape.** `deliverBranchName` builds the branch as the
   branch prefix, the Loop's name, `-` and the first 8 characters of the uid. A PR
   is superseded only if its branch has the same prefix and name, then `-`, then
   exactly 8 lowercase hex characters, and nothing after them.
2. **The bare name no longer counts.** Today a branch that is exactly the prefix
   and the Loop's name, with no uid, is superseded too. That can hit another
   Loop: Loop `x` with a uid that starts with `5bcd63e7` has the branch
   `x-5bcd63e7`, which is the bare name of a Loop called `x-5bcd63e7`. The API
   always sets a uid, so no Loop on a cluster makes a bare branch now. An open PR
   on an old bare branch stays open, and someone closes it by hand.
3. **The Loop's own current branch is never closed,** as now.
4. **When in doubt, leave the PR open.** An extra open PR costs less than a closed
   one that someone needs.

## Scope

- The check in the deliver script, for every delivery provider that uses it.
- The comments and docs that say "starts with this prefix".

## Out of scope

- Two Loops with the same name in different namespaces or clusters, on one repo.
  They still count as instances of one Loop (T-104).
- Reopening PRs that were closed by mistake.
- The open-PR list stays one page long (T-104).

## Acceptance criteria

1. Loop `x` delivers while an open PR has the branch `x-2-<8 hex>`. That PR stays
   open, and no log line, Event or PR text calls it superseded.
2. An open PR from an earlier Loop `x` (branch `x-<8 other hex>`) is still closed
   and still reported. One with the bare branch `x` stays open.
3. Loop `x` delivers while a Loop named `x-5bcd63e7` has an open PR (branch
   `x-5bcd63e7-<8 hex>`). That PR stays open. The other way round: Loop
   `x-5bcd63e7` delivers while Loop `x` has an open PR with the branch
   `x-5bcd63e7`. That PR stays open too.
4. Criteria 1 to 3 also hold with a custom `spec.delivery.branchPrefix`. A
   character in the prefix or the name that is special in a pattern, such as
   `.`, matches only itself.
5. The specs run the real generated script. With the old `startswith` check put
   back, the specs for criterion 1 and the first case of criterion 3 fail. With
   only the bare-name match put back, the spec for the second case of criterion 3
   fails. The PR gives each exact diff, the command and its output.
6. A kind run with a build of the fix: `x-2` delivers, then `x` delivers to the
   same repo, and both PRs are open afterwards. Then `x` is deleted, created again
   and delivers: its first PR is closed and the PR of `x-2` is still open. The
   evidence is in `.samples/` with a `# sha:` header.
7. The old wording ("starts with", "carrying this Loop name's delivery-branch
   prefix") is corrected in `internal/` and `docs/`. The PR pastes the grep with a
   positive control (D88). The comment on `deliverBranchName` that calls uids
   "15-char lowercase alphanumerics" (line 460) is corrected as well.

## Release

The v0.3.10 page gets a notice (D136) that names this defect, the fix PR and the
release that fixes it. It goes up with that release, together with the other
v0.3.10 notice. The human approves the text. Until then: do not run two Loops
on one repo when one name is the other name plus `-` and more text.
