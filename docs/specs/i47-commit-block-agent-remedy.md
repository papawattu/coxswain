# Spec: I47/A2 — feed the commit-block reason to the agent (self-remedy)

**Status:** accepted: T-39, #613, `ef5b2c4`, released in v0.3.10.
Originally proposed (product-owner, 2026-12-08)
**Origin:** R65's item for the commit-blocked Loop deadlock — I290, R64's
next-free I pointer (the R65 doc is not yet on main); the design note
`docs/I47-COMMIT-BLOCK-SURFACE.md` (PR #570, merged `279cc49`), option A2 and
§6 "the agent never sees the reason"; the owner ruling on the T-36 acceptance
(status mail `8319cccec0`) that the I47 commit-guard deadlock is a real product
defect.
**Already on main — do NOT re-build:** options A and C of the note are
implemented by PR #571 (merged `9bd10d8`): the `PhaseBlocked` condition + one
Warning Event per transition (A), and the `phaseBlockMaxAttempts` bound on
distinct blocked terminations → terminal `Failed` with the distinct
`PhaseBlockFailed` reason (C, the F6/I65 pattern) —
`internal/controller/loop_phase_block.go`, envtest
`internal/controller/loop_phase_block_envtest_test.go`, kind evidence
`i47-kind-20261204-r3/`. This spec is the remaining gap: **A2**.

## Problem

The I47 commit guard (`runner/phase.go:872` `commitFileMaxBytes = 1MiB`,
refusal at `runner/phase.go:1037`) refuses a workspace commit that contains an
oversized new file — typically the agent's own build byproduct (run 4 left a
4.3 MB `round.test`). A+C (main) now surface the hold and bound it to a
terminal `Failed`, so the Loop no longer hangs invisibly. But the entity that
could remedy the block is never told about it:

- The phase prompt is built by the **runner** (`implementingPrompt`,
  `runner/phase.go:1388`) from the goal, the plan cap, and SHARED MEMORY
  (`runner/phase.go:1435`). The previous blocked claim's refusal text
  (`VerificationNotes`, persisted in the workspace's `result.json`, read as
  `prior` at `runner/phase.go:340ff`) never reaches a new model run.
- The run-4 shape: the agent compiles a test binary → commit refused →
  restart re-commits the same PVC and is refused again (the re-commit path,
  `runner/phase.go:348-364`, emits a blocked claim
  "commit failed: re-commit on restart: …") → the next restart re-runs the
  model, which regenerates the artifact **without knowing the last commit was
  refused and why**. The only recovery in run 4 was a human `rm` (the T-36
  hand-assist).
- The coding agent package (I289/SA2b, merged `a75a269`) gives the standard
  agent exactly the remedy tools: `runCommand` (`rm`) and
  `writeFile`/`editFile` (a `.gitignore` entry). Feeding the blocker to the
  agent turns the most common block — the agent's own byproduct — into
  something the agent can fix inside the C bound.

## User

The operator of a coding Loop. Today every commit-blocked Loop still needs a
human to delete a file — although the agent created the file and has the tools
to delete it. A+C made the block visible and bounded; A2 makes it
self-remediable.

## Scope

1. **Prompt injection (runner-only).** When a model run starts for a phase and
   the claim persisted in the workspace's `result.json` is `status=blocked`
   for that phase, the runner appends the blocker to the implementing prompt in
   a labeled section: the claim's `VerificationNotes` (the I47 refusal text —
   file, size, cap, remedy hint) **verbatim**, under a fixed header that names
   it as the previous attempt's commit refusal and states the two remedies
   (remove the file or add a `.gitignore` entry). No blocked claim → no
   section (the prompt stays byte-identical to today's otherwise). Planning
   prompts are unchanged (commit refusals are Implementing-only).
2. **Clearing.** After a `status=success` claim (with `headCommit`) is
   persisted, the blocker must not leak into later runs: the next run's prompt
   has no section, and a later re-block re-introduces it.
3. **No operator changes.** A+C stand as merged in #571. The C bound must
   count an A2 re-run that fails to remedy the same way (a model run that
   leaves the block produces a blocked claim → counts → terminal). #571's
   envtest suite passes **unmodified** (regression).
4. **Record the decision on the #570 note.** Flip
   `docs/I47-COMMIT-BLOCK-SURFACE.md`'s status from "PROPOSAL — no code" to
   decided: A and C adopted as implemented in #571 (`9bd10d8`) — C promoted
   from "follow-up" into the fix because an unbounded-but-visible hold is
   still a hang (R26 I90 / F6 doctrine); A2 tracked by this spec; B's
   rejection stands. Tick the note's "decision requested" checkbox and cite
   the implementation hash (the T-37 D160-record precedent).

## Out of scope

- Option B (runner-side artifact pattern-ignore) — rejected in the note
  (defeats I47's generic invariant; the tree's F13 precedent is
  location-based, not pattern-based).
- Changing the C bound value (`phaseBlockMaxAttempts`) or A's
  condition/Event shape.
- Operator-side prompt construction (the runner owns the prompt).
- Teaching the model Go build hygiene beyond the verbatim refusal text —
  that is SHARED MEMORY / lessons territory, not this change.
- Planning-phase blocks.

## Acceptance criteria

1. **The blocker reaches the prompt (mechanism, deterministic).** A unit spec
   on prompt construction: a workspace whose `result.json` holds a blocked
   Implementing claim (VerificationNotes = an I47 refusal naming file, size,
   cap) produces an implementing prompt that contains the refusal text
   **verbatim** under the fixed section header; with no blocked claim the
   prompt is byte-identical to today's. Mutation (remove the injection) fails
   the spec.
2. **Clearing.** Same-Loop: blocked → success (headCommit) → the next prompt
   has no section; a later new block re-introduces it. (I160-style: the
   section is a state function of the persisted claim, not a one-shot.)
3. **Termination preserved (regression + interaction).** #571's envtest
   (`loop_phase_block_envtest_test.go`) passes unmodified, plus one new
   envtest spec: a blocked run that is re-run through the A2 path and still
   blocked counts toward `phaseBlockMaxAttempts` and reaches terminal
   `Failed` (`PhaseBlockFailed`) — A2 cannot stretch the episode past the
   bound. Gate spec must FAIL when the A2 injection is disabled (scratch
   mutation, recorded, worktree deleted — house test norms).
4. **The re-commit shape is covered.** The failed re-commit path
   (`runner/phase.go:348-364`) is unchanged in behavior (still emits the
   blocked claim with "commit failed: re-commit on restart: …"); the model run
   that follows that blocked claim carries the section (spec: prior =
   re-commit-blocked claim → prompt contains the refusal). This is what makes
   the run-4 shape self-remediable: at most one cheap no-model re-commit
   cycle is spent, then the model sees the reason.
5. **Kind run (mechanism proof, real cluster — kind-ref).** A standard-agent
   coding Loop on the gocli sample (or an equivalent Go sample): induce a
   commit block — either the agent's own work leaves a >1MiB byproduct (a
   test-binary compile, the run-4 shape) or, if the model never produces one,
   a synthetic >1MiB file placed in the workspace before the first commit
   (disclose which shape was used). Evidence, each file named with line/grep
   pattern and a `# sha:` header:
   (a) the `PhaseBlocked` condition + Warning Event are visible on the real
   cluster (A regression);
   (b) the agent's next model run's prompt contained the section — captured
   from the runner/agent log or a named evidence file (if the runner does not
   already log the prompt or the section, the PR adds the minimal log line
   that captures it and says so);
   (c) the outcome, disclosed honestly (R25 I84: no PASS for an unproven
   step): either the agent self-remedied (removed/gitignored the byproduct;
   the Loop reached `Succeeded` — the full proof), or the Loop failed
   terminally at the bound (`PhaseBlockFailed`) — product-correct either
   way; a run that ends `Failed` must say the model did not self-remedy and
   must not claim it did.
   After the run: redeploy a build of `main` and record the restore (I76).
6. **House evidence rules** (I76, R25 I84, R28 I92, R42 I168): mutation
   claims name the exact diff + exact focus command + output; evidence
   captures open with a `# sha:` header; claimed causes are shown, not
   inferred; no Secret data in evidence.
7. **Recorded.** The #570 note decision update (scope item 4) is on main and
   cites the implementation hash; the R65 I290 tick lands in a later
   review-doc PR with the squash hash (I57: title line only, box + hash —
   never before merge).

## Notes for the builder

- Runner-only change + one doc edit. No `cmd/` files (T-31/I207 stays free),
  no operator changes (A+C already merged).
- The refusal text is a one-line, runner-generated message that already
  states the remedy — safe to include verbatim. It comes from the runner's
  own refusal path, not from model output (state this in the PR; the
  prompt-injection surface is negligible but should be named).
- If AC1 shows the prompt construction is not directly testable, extract a
  small pure helper for the section builder — the same pattern as the I207
  flag-mapping extraction. Do not restructure `implementingPrompt` beyond
  that.
- Do not resolve the R65 tick in this PR; it belongs to the review-doc PR.
