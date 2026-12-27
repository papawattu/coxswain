# Spec: a distinct condition reason for step-budget exhaustion (the T-28 P3 residual)

**Status:** accepted: T-111, #685, `9acbd77`, released in v0.3.10.
Originally proposed (PO, 2026-12-17)
**Origin:** `docs/ADOPTION-DEFECTS.md`, the T-28 entry (updated 2026-12-17
in PR #679): "Residual (P3, not sliced): step-limit exhaustion is not a
distinct condition reason; a re-run proving the token burn is gone is owed
with the next dogfood run that hits the limit." This task slices the first
half (the distinct reason). The re-run stays owed with the next dogfood run
that hits the limit (T-105 or later).

## Problem

When a phase run exhausts its model-round budget, the runner exits blocked
with the one-line reason `maxSteps reached without a final answer`
(`runner/cmd/main.go:35`). The operator's bounded phase-block surface then
carries it under the generic reason `PhaseBlocked`
(`internal/controller/loop_phase_block.go:78`, `phaseBlockConditionReason`);
only the condition **message** names the offender (capped at 512 chars,
`phaseBlockMessage`). A consumer reading `status.conditions[].reason` —
`kubectl cox describe`, tooling, the aw templates, a human triaging a Failed
Loop — cannot distinguish "the goal did not fit in the budget: raise
`spec.loop.maxSteps` or shrink the goal" (the remedy documented at
`docs/OPERATOR.md:571`) from "the commit kept refusing: fix the workspace"
(the I47 case) — both read `PhaseBlocked`.

## Users

- The operator of a failed Loop: the reason field says which remedy applies,
  without parsing the message.
- Tooling (aw templates, e2e, QA scripts): a stable, greppable class for the
  budget case.

## Scope (builder)

1. **The distinct reason.** The operator maps a blocked claim whose reason is
   the runner's step-budget exhaustion (`maxSteps reached without a final
   answer`) to a distinct condition reason — **`StepBudgetExhausted`** — on:
   - the `PhaseBlocked` hold condition (below the bound),
   - the terminal `Failed` condition written at the bound (instead of
     `PhaseBlocked`),
   - the Warning Event reason on the terminal transition (the
     `PhaseBlockFailed` event currently).
   Every other blocked reason keeps `PhaseBlocked` (the commit-cap case keeps
   the existing I47 behaviour, including its message). The runner's
   one-line reason stays in the message (the offender stays visible).
   - **Mechanism is the builder's choice:** match the runner's stable reason
     string (documented at `runner/cmd/main.go:35`), or add a machine-readable
     field to the phase claim (the claim is the same-repo contract between the
     runner and the operator — if the claim schema moves, the runner, the
     operator, the claim doc comments and the testdata claims move together in
     one PR).
2. **The docs.** A row in the `docs/OPERATOR.md` condition table beside
   `PhaseBlocked` (`:571`) naming `StepBudgetExhausted` and its remedy (raise
   `spec.loop.maxSteps` or shrink the goal); the `loop_types.go` doc comments
   that describe the distinct `PhaseBlocked` reason (around `:1459`, `:2035`)
   updated to name the new class.
3. **The envtest spec** alongside the existing phase-block specs:
   - a Loop whose phase run produces blocked claims with the step-budget
     reason, through three distinct terminations, fails terminally with
     reason `StepBudgetExhausted` (not `PhaseBlocked`), the message carries
     the runner's reason, and the Warning Event fires (same-Loop re-reconcile
     per the test norms; the in-progress count states asserted no-decision).
   - a blocked claim with a NON-step-budget reason (the commit-cap case)
     still holds and fails with `PhaseBlocked` — the control case.
4. **The grep.** Consumers of `PhaseBlocked` / `PhaseBlockFailed` in
   `internal/`, `docs/`, `e2e/`, `hack/` are grepped and each updated or
   verified (per R39 D88: the grep is pasted with a positive control).
5. **The defect log.** The T-28 entry in `docs/ADOPTION-DEFECTS.md`: the
   "no distinct condition reason" residual is sliced (this task, with the
   task ID once filed); the "re-run owed" residual stays, noted as owed with
   the next dogfood run that hits the limit. (Per I57: the entry's text is
   not rewritten — only the status line is appended to, and the closing note
   with the squash hash lands after merge.)

## Out of scope

- Runner behaviour: the one-line reason `maxSteps reached without a final
  answer` is unchanged; no new runner flag.
- The re-run proving the token burn is gone (owed with the next dogfood run
  that hits the limit; T-105 or later).
- New Loop fields (the budget knob exists: `spec.loop.maxSteps`, T-28), and
  the I47 commit-cap behaviour (unchanged, control case).

## Acceptance criteria

1. A step-budget-exhaustion episode (three distinct blocked terminations with
   the runner's step-budget reason) takes the Loop to a terminal `Failed`
   whose condition reason is `StepBudgetExhausted`; the message carries the
   runner's reason; the Warning Event fires (envtest spec, same-Loop
   re-reconcile).
2. A non-step-budget blocked episode (the commit-cap reason) still holds
   below the bound and fails terminally with `PhaseBlocked` (the control
   spec, same PR).
3. `make test` and `make lint` are green.
4. `docs/OPERATOR.md` has the new row and the `loop_types.go` comments name
   the class; the consumer grep (scope item 4) is pasted in the PR with a
   positive control.
5. The T-28 `docs/ADOPTION-DEFECTS.md` entry's status line records the
   slicing; nothing else in the entry is rewritten.

## Verification

`make test` (envtest: the phase-block suite + the new specs), `make lint`.
A kind run is not required (no shared-volume or RBAC change; the claim path
is envtest-covered) — the PR says so, per the R55 I263(c) norm.
