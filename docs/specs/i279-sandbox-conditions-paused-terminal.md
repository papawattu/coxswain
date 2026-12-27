# I279: `SandboxFenceNotReady` and `SandboxNotStarting` freeze while the Loop is Paused or terminal

**Status:** accepted: T-7, #587, `eefde37`, released in v0.3.10. Product-owner spec.
**Owner decision (the R61 "owner of the next fence-wait PR chooses"):**
**clear both conditions on the Paused and terminal paths** — they describe a
current hold on the agent, and while Paused/terminal the hold is the
phase, not the fence, so a True condition there is stale (and on terminal it
freezes forever). This matches #515's shipped promise ("It clears (FenceUp)
when … the pod is gone").
**Origin:** `docs/REVIEW-PHASE1-R61.md:108-120` (I279, P3); verified stale in
`docs/REVIEW-PHASE1-R62.md` ("Still open from R61" section).

## Problem

Both conditions are applied from exactly one step, `sandboxFailureStep`
(`internal/controller/loop_s4_phase.go:1231`): `applySandboxNotStarting`
(`:1243`, function `:1473`) and `applySandboxFenceNotReady`
(`:1246`, `internal/controller/loop_sandbox_fence_wait.go:155`). That step is
reached only via `advancePhaseFromClaim` (`loop_s4_phase.go:799`), which
early-returns — `return false, false, ""` — before it:

- Paused: `loop_s4_phase.go:762-764`
- Succeeded/Failed (terminal): `loop_s4_phase.go:765-767`

So a condition that is True when the Loop enters Paused or a terminal phase
is **never refreshed or cleared**:

- terminal: freezes **forever** (a `Succeeded` Loop with
  `SandboxFenceNotReady=True` asserts the agent was held by the fence while
  it demonstrably ran to completion);
- Paused: freezes until resume. In the meantime it is misleading: the
  operator **stops the sandbox** while Paused and while terminal
  (`loopSandboxStopped`, `internal/controller/loop_p2f_paused.go:165`,
  P2f/I74), so the pod the condition describes is gone/stopped and the agent
  is held by the pause, not the fence.

This contradicts #515's body and the live API comment
(`api/v1alpha1/loop_types.go:1708`: "It returns to False (reason FenceUp)
once fence-wait passes or the pod is gone").

**Why "clear" is safe (not evidence loss):** these two conditions are
current-state explanations ("why is the agent held *right now*"), unlike
F6's `AgentFailed` condition, whose clear means "no failure detected on this
pass" and whose frozen-while-Paused behaviour is **documented**
(`loop_s4_phase.go:768-784`) and preserves terminal evidence. Do NOT
"fix" `AgentFailed` the same way in this task.

## Scope

1. In `advancePhaseFromClaim`, **before** the Paused/terminal early returns
   (`loop_s4_phase.go:762-767`): when the phase is Paused, Succeeded or
   Failed and either condition is True, clear it (level-based — the clear
   runs on every reconcile in those phases; `setCondition`
   (`loop_controller.go:6780-6794`) is a no-op when unchanged, so there is
   no status churn once cleared). Guard with the existing
   `conditionTruePresent` pattern. No new Events (the existing clears emit
   none — Events fire only on the True transition).
2. The clear uses a **new, phase-driven reason** — NOT `FenceUp` /
   `PodGone` / `Started`, which assert a fresh pod observation that did not
   happen. Suggested: `SandboxStopped`, with the message naming the Loop's
   phase (e.g. "the Loop is Paused; the sandbox is stopped, so this
   condition no longer applies"). The builder may adjust the wording, not
   the shape: one shared reason for both conditions, phase named.
3. **No pod/sandbox read on the clear path** — the phase is the trigger;
   adding a read would add an I49 no-decision path for no benefit.
4. The early return currently discards `changed` (`return false, false, ""`);
   it must propagate the clear's `changed` so the caller persists the status
   update (`loop_controller.go:1138` already merges `s4Changed`).
5. Docs (D88 old-wording sweep):
   - `api/v1alpha1/loop_types.go:1704-1710` (`SandboxFenceNotReadyCondition`
     comment) and `:1693-1703` (`SandboxNotStartingCondition` comment):
     add that the condition is cleared when the Loop is Paused or terminal
     (the new reason).
   - The `applySandboxFenceNotReady` code comment
     (`loop_sandbox_fence_wait.go:148-154`: "cleared (False, FenceUp) once
     fence-wait passes or the pod is gone") — same addition.
   - `docs/TROUBLESHOOTING.md` `SandboxFenceNotReady` section
     (`:750-760`): a line stating that a True condition is only seen while
     the Loop is active; a Paused/terminal Loop carries it False
     (phase-driven clear).

## Out of scope

- F6's `AgentFailed` (sandboxFailed) condition — its Paused/terminal
  behaviour is documented and intentional (evidence semantics).
- Any set-path change, verdict change, or fence-wait script/probe change
  (the probe wording is I278's separate task).
- No new flags, API fields, or Events.

## Acceptance criteria

1. **envtest, Paused (the R61 spec):** a Loop in a non-terminal phase with
   `SandboxFenceNotReady=True` (and a sibling case with
   `SandboxNotStarting=True`) in status; `spec.suspend=true` so the P2f path
   takes it to Paused (the sandbox is stopped); reconcile. Assert the
   condition is **False** with the new phase-driven reason and a message
   naming the phase. **This spec MUST fail on today's code** — the PR
   records the pre-fix FAIL (command + output).
2. **envtest, terminal:** condition True, `status.phase` set to Succeeded
   directly (envtest status write), reconcile → condition False. A Failed
   variant if cheap. Fails on today's code (recorded with AC1's run or
   separately).
3. **No churn:** a Paused (and a terminal) Loop with the conditions absent
   or already False: repeated reconciles make **no** status write (assert
   the condition/status is unchanged across the passes — the level-based
   clear must be a no-op once cleared).
4. **Running regression:** the existing set/clear specs pass **unmodified**
   — the F48 `SandboxNotStarting` specs and the R51
   `SandboxFenceNotReady` specs (e.g. `TestSandboxFenceNotReadyClearsOnResume`
   and its siblings in `internal/controller/`). If one must change, the PR
   says why (it must be a wording update, not a semantics change).
5. **Re-set on resume (guard against over-clearing):** a Loop cleared while
   Paused (AC1), resumed (`spec.suspend=false`), with a fresh sandbox pod
   whose fence-wait timed out (the R51 spec's pod construction is the
   pattern): the condition is True again on the next pass. The phase-driven
   clear must not disable the condition while the Loop runs.
6. **Mutation (R28 I92):** the exact diff (remove the clear from the
   Paused/terminal early-return block — restore `return false, false, ""`),
   the exact focus command (the AC1 spec by name), and its output showing
   the spec FAILS.
7. **D88 old-wording grep:** after the change, grep `internal/` and `docs/`
   for the old clear-only wording ("no longer reports a timeout", "returns
   to False (reason FenceUp) once fence-wait passes or the pod is gone",
   "returns to False once the pod starts") with a positive control, and paste
   the grep: no comment/doc may still describe the pre-fix clear-only
   semantics.
8. **`make test` and `make lint` green.** Kind run: **not required** — no
   pod spec, volume or RBAC change; the condition logic is fully covered by
   the envtest specs above (the PR says so, with the reasoning).
