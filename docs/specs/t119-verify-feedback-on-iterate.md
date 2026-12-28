# Spec: T-119 — a failed check's output reaches the agent's next attempt

**Status:** merged: T-119, #712, `ab89e36`. Not accepted yet: the verdict of the
review after the merge is still missing. (product-owner, 2026-12-27)
**Severity:** P1. It blocks the Phase 9 dogfood re-run (T-120).
**Origin:** `docs/ADOPTION-DEFECTS.md`, T-113-D7 part (b). Part (a), the
toolchain mismatch, is fixed by T-118 (#700, `7b76769`).

## Decision

T-119 allowed two outcomes: feed the output to the agent, or record a decision
not to. **We feed it.** An agent that can't see why it failed repeats the same
work until the stall detector ends the Loop, as T-113 run 2 showed.

## Problem

When a check fails and `spec.verify.onVerifyFail` is `Implement` (the
default), the Loop goes back to Implementing. The operator records only the
check's name and exit code, in `status.progress.lastResultStatus`
(`internal/controller/loop_verify_outcome_gates.go`). The runner never reads
that field.

The check's output is kept only on the `Plan` path, in
`status.verify.lastFailureSummary`. It reaches the planning prompt through
`.coxswain/plan-feedback`. `planApprovalFiles`
(`internal/controller/loop_approval.go`) sends no feedback to an Implementing
run.

Since #702 the agent is told which checks will run. That helps only when the
check fails the same way in the sandbox. A failure that happens only in the
verify environment is still invisible to it.

## Users

- **The Loop author:** a fixable failure gets fixed, instead of using up
  iterations.
- **The person reading a failed Loop:** they can see what the agent was told.

## Scope

1. On the `Implement` path, the operator keeps a summary of the failed check.
2. The next Implementing run's prompt shows that summary.
3. The summary is removed when it no longer applies.

## Out of scope

- The `Plan` path. Its behaviour does not change.
- Output from checks that passed, or from earlier iterations.
- Verify outcomes that end the Loop, such as `TamperedVerify`.
- Verify infrastructure retries. They are not the agent's failure.
- Any change to the stall detector or to `maxIterations`.

## Acceptance criteria

1. **The agent sees the failure.** After a check fails on the default path,
   the next Implementing prompt contains the check's command as the author
   wrote it, its exit code, and the end of its output. The command matters:
   the operator counts checks from `check-0`, but the prompt's list counts
   from 1, so a bare name would point at the wrong check.
2. **It is bounded.** The output part is at most 2048 bytes and keeps the end,
   like `verifyFailureSummaryTailCap`. Cutting never leaves invalid UTF-8. A
   check with no output still gives the command and the exit code.
3. **It is marked as data.** The section has a fixed header. It says the text
   is output from the check, not instructions.
4. **It is passed on unchanged.** Output with quotes, newlines, `$$` and
   `$(NAME)` reaches the prompt exactly as recorded (the #703 and #704 rule).
5. **It survives a restart.** If the sandbox is recreated during the same
   iteration, the prompt still has the section.
6. **It is never stale.** Specs cover each case:
   - iteration 1 has no section, and its prompt is unchanged from today;
   - a second, different failure replaces the first;
   - a passing verify clears it;
   - with `onVerifyFail: Plan`, in both Auto and Manual approval mode, the
     Implementing prompt after the re-plan has no section. The new plan already
     answers that failure;
   - a later planning prompt never shows it as rejection feedback, and a
     user's rejection reason still reaches the planner.
7. **No decision while a check runs.** With the check container Waiting or
   Running, no summary is recorded.
8. **The gates are proven.** Two mutations, run in a scratch worktree, each
   fail a named spec: (a) the operator sends no feedback to an Implementing
   run; (b) the runner ignores it. The PR gives the exact diff, the command
   and the output.
9. **It works on kind.** One Loop fails a check in iteration 1 and reaches
   `Succeeded` in a later iteration. The evidence includes the iteration-2
   prompt with the section in it. A scripted stand-in model is fine here:
   T-120 is the real-model proof. The run also shows zero `forbidden` lines
   in the operator log.
10. **The docs match.** `docs/OPERATOR.md` says what the agent receives after
    a failed check. Comments that call the feedback channel planning-only are
    corrected, and the PR pastes the grep for the old wording.

## Notes for the builder

- The mechanism is yours to choose. The defect entry suggests a
  `.coxswain/verify-feedback` file beside `plan-feedback`.
- If you reuse `lastFailureSummary`, check criterion 6 with care:
  `planApprovalFiles` puts that field ahead of the user's rejection reason.
  In Auto mode nothing clears it after a re-plan: `applyApprovalGate` returns
  before any of its clears.
- A status or API comment change needs `make manifests`, and the CRD copies in
  `internal/controller/testdata` must match (T-97's guard).
- An older runner image must ignore the new file without failing.
