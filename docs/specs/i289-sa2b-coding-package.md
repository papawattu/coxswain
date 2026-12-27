# Spec: I289/SA2b — the standard-agent coding package (#566): rebase, kind proof, record D160, merge

**Status:** accepted: T-36, #566, `a75a269`, released in v0.3.10.
Originally proposed (product-owner, 2026-12-08)
**Origin:** R64 I289 (`docs/REVIEW-PHASE1-R64.md:33-58`), owner decisions
D155(a) (11-30) and D160 (12-05, owner — called D156 in the #566 thread
before the I277 renumbering consumed D156–D159; recorded here for the first
time, as D160 per R64's free pointer),
implementation PR #566 (head `a083b08`, reviewer `Verdict: OK`).

## Problem

No Standard Agent package can do a coding task, so a standard-agent Loop
cannot succeed: the hello package (`agents/standard-agent/runtime/test/
fixtures/hello/`) has no file tools (`docs/PLAN-STANDARD-AGENT-RUNTIME.md:211`),
and the SA2 Loops on the gocli sample reached `Failed`/`Stalled` with 3 verify
failures and no diff.

D155(a) fixes this with a new slice **SA2b**: a minimal coding agent package
that reads, writes and edits files and runs a command. **That work is done.**
PR #566 implements it:

- `test/fixtures/coding`: `readFile`, `writeFile` (parent dirs created),
  `editFile` (exact span, must occur exactly once, literal replacement via a
  function replace so `$$`/`$&`/`` $` `` land literally), `runCommand`
  (`argv` array, no shell — D160 — wall-clock timeout capped at 1h, bounded
  head+tail stream collector while the command runs, SIGTERM→SIGKILL
  process-group sweep) plus the coding prompt and the agent (maxSteps 16).
  File tools refuse paths that resolve outside the workspace, **following
  symlinks** (realpath of the nearest existing ancestor against the workspace
  root's realpath; an agent-created symlink is refused).
- `agents/Dockerfile`: the standard-agent target bakes `test/fixtures/coding`
  (hello remains for the runtime's unit tests).
- `config/samples/policies/agent-standard-agent.yaml`: the Go toolchain paths
  and base tools the runs showed were needed (31 entries, evidence-trimmed).
- `hack/agent-images-test.sh`: the standard-agent T2 special case (hello
  calculator) is retired; T2 exercises the coding package's default NOTES.md
  task.
- `docs/PLAN-STANDARD-AGENT-RUNTIME.md`: the SA2b row in Phases and slices and
  the "no shell" wording stating the D154/I288 conflict and the D160
  resolution.

Review history: two CHANGES rounds (symlink escape P1-a, `$`-pattern P1-b,
unbounded streams P2-a, evidence/policy P3s) addressed; the final review
(2026-12-04) is **`Verdict: OK`** — "nothing open from the reviewer". The
P2-b merge blocker (does `runCommand` use a shell?) was resolved by the
owner on 12-05 as **D160, option 1: `runCommand` takes an `argv` array and
spawns with no shell** (the PR thread calls it D156; the ID was mis-allocated
before the I277 renumbering of Phase 9's IDs to D156–D159, so the record uses
D160, R64's free pointer) (`spawn(argv[0], argv.slice(1), { shell: false })`),
implemented at `a083b08` with pinning specs and the mutation (the old
`sh -c` implementation fails the no-shell specs). Verification at the final
head: agent-runtime 208 tests / 0 fail / 1 named skip, lint ok, T2 green.

**What remains** (this spec): the branch predates T-20..T-35 and has not been
rebased; the item's **kind acceptance has never been run** (the PR's T2 runs
are the local image harness, explicitly not the kind proof); D160 is not yet
recorded in the R64 review doc; the PR is unmerged; the I289 box is unticked.

## Users

Operators who run a standard-agent Loop on a real coding goal (the gocli
sample): today no standard-agent Loop can ever reach `Succeeded`, and the
harness's audit/policy story is unproven on an agent that actually writes
code.

## Decision

**Take over PR #566 and finish it.** Do not start a new branch or rewrite the
implementation — it is reviewed and the verdict is OK. The remaining work is
mechanical plus one kind run:

1. Rebase `a083b08` onto current `main`; keep the no-shell (D160) contract and
   its specs intact through the rebase.
2. Run the kind acceptance (AC2) — this is the evidence the item owes.
3. Record D160 in the R64 review doc (it is the first decision in the doc's
   "Owner decisions" section numbering that was never written down).
4. Merge, tick I289.

## Scope

1. `papawattu/coxswain` PR #566 — rebase onto `main`, conflict resolution,
   CI green, reviewer re-check, merge.
2. `docs/REVIEW-PHASE1-R64.md` — a D160 entry in the "Owner decisions"
   section (question, owner answer 12-05 option 1, mechanism, consequence for
   D154/I288: the harness runs no shell at all, so `shell=none` no longer
   conflicts; `/bin/sh` in the standard-agent policy sample is the D46
   -required entry only, never an exec).
3. `docs/PLAN-STANDARD-AGENT-RUNTIME.md` — confirm the SA2b row is present in
   "Phases and slices" on the rebased branch (the PR body claims it; verify,
   don't re-add).
4. `docs/PLAN-STANDARD-AGENT-RUNTIME.md` and
   `config/samples/policies/agent-standard-agent.yaml` on the branch — the
   round-4 doc work names the ruling D156 (the policy sample's shell bullet
   and the plan references); rename those references to D160 so the merged
   tree matches the recorded ID. The GitHub PR body and review comments are
   the historical record of the 12-04/12-05 exchange — they stay as written.
5. Commit this spec file on the branch (house pattern).

## Out of scope

- I288/D154 (the shell-free `shell=none` exemption) — D160 removed the
  conflict SA2b created, but the item itself proceeds on its own track
  (draft PR #568 exists).
- SA3 (hooks) and SA4 (runCode) slices.
- The hello fixture (kept for the runtime's unit tests).
- Operator code under `cmd/` (`main.go`, `loop_reconciler.go`): if the rebase
  or the kind run turns out to require operator changes there, STOP and go to
  the architect/orchestrator — T-31 (I207) is queued against those files.
- Policy changes beyond `config/samples/policies/agent-standard-agent.yaml`
  (if the kind run shows a missing entry, add it there with the blocking
  evidence, per the run-3 pattern — never into a different sample).

## Acceptance criteria

1. **Rebased, CI green, re-reviewed.** #566 rebased onto current `main`
   (in a worktree, never the shared checkout); agent-runtime
   `make standard-agent-runtime-lint` and `make standard-agent-runtime-test`
   green at the rebased head, `make test` and `make lint` green; the PR is
   pushed (no force-push over reviewed commits — rebase is new commits on top
   or a documented rebase), marked ready for review, and the reviewer
   re-checks (at minimum: the no-shell D160 specs still pin the contract, and
   the mutation still fails). The rebase diff and the re-run output are in
   the PR.
2. **Kind acceptance (the item's own criterion).** One kind Loop of the
   standard-agent harness on the gocli sample (the cluster the SA2 runs used —
   kind-ref) reaches **`Succeeded`**, with the verify Job's checks passing on
   **the agent's own diff** (the Loop's commits exist and verify runs against
   them). Evidence in the PR: the final Loop status (`phase: Succeeded` +
   conditions), the verify Job's check results, the agent's commit(s) and
   diff, and the operator log — captured under `.samples/` with a `# sha:`
   header, before anything is torn down. If a step is skipped or its outcome
   unverified, the PR says so explicitly — no PASS for a skipped step.
3. **D160 contract intact.** At the merged head, `runCommand` spawns
   `argv[0]` with `shell: false`; the two pinning specs (metacharacters in an
   argv element pass literally; a command-line string is not parsed) and the
   mutation (the old `sh -c` implementation fails them) are present and
   passing in the re-verification.
4. **D160 recorded.** `docs/REVIEW-PHASE1-R64.md` "Owner decisions" gains the
   D160 entry (docs-only PR, house review-doc rules: one commit touching
   `docs/` only, subject `review(phase1-r<k>): …`, tagged; the next round's
   free-ID line moves from D160 to D161 (the entry may note the thread's
   D156 name for provenance; the reviewer's call)).
5. **Plan row present.** The rebased branch's
   `docs/PLAN-STANDARD-AGENT-RUNTIME.md` "Phases and slices" contains the
   SA2b row naming the coding package, D155(a) and D160.
6. **Merged and ticked.** When the verdict is OK and no threads are open the
   owner squash-merges with subject `I289: …`; the I289 box is ticked in R64
   with the **squash hash** on a review-doc PR (never on the fix branch,
   never before merge); the branch is deleted.
7. **House evidence rules.** Mutation claims name the exact diff and the
   exact focus command with output; any claimed cause is demonstrated, not
   inferred; a count or grep used as evidence carries a positive control.
