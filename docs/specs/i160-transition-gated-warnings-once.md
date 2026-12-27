# Spec: I160 — transition-gated Warnings fire exactly once, even when the pass errors before its status write

**Status:** accepted: T-30, #609, `7041766`, released in v0.3.10.
Originally proposed (product-owner, 2026-12-07; fix decision (b) persistence made by
product-owner per the R41 item's (a)/(b) choice — see Decision below)
**Origin:** R41 I160 (`docs/REVIEW-PHASE1-R41.md:416-429`).

## Problem

Three Warning Events are gated on a *transition* — the gate fires the Event
when the observation CHANGES, not on every reconcile of a stuck Loop:

| Surface | Condition | Gate (reads the **fetched** status) | Event |
|---|---|---|---|
| F56 | `RunnerAvailable=False` | `was := conditionFalse(loop, …)` — `internal/controller/loop_controller.go:2230` (in `surfaceRunnerAvailable` :2212, called from `f84cF56Surfaces` :1340-1342) | `RunnerUnavailable` :2234 |
| F84 | `ModelProxyNotReady=True` | `was := conditionTruePresent(loop, …)` — `loop_controller.go:2958` (in `surfaceModelProxyNotReady` :2955, called from `modelProxyHold` :2913) | `ModelProxyNotReady` :2965 |
| F92 | `PolicyEnforced=Unknown/EngineUnavailable` | `priorPolicyEnforced(loop)` on the fetched status — `loop_controller.go:6397`, gate `:6549` | `PolicyEnforcementUnavailable` :6551 |

The promise (docs + item text): **one Event per observed transition, not one
per reconcile.** The R41 mechanism breaks that promise:

- `Reconcile` (`loop_controller.go:941`) snapshots the conditions
  (`condsBefore` :1034-1035), computes `conditionsChanged` (:1239) and
  persists once, at the end (`reconcileFinal` :1293 → `finalizeLoopStatus`
  :1388-1390).
- Any pass that sets a condition in memory, emits its transition Warning,
  and then **returns an error before that final write** discards the
  condition. The next pass fetches the old status, the gate re-observes the
  "transition", and the Warning re-fires. A Loop that keeps failing before
  its status write shows one Warning **per failing retry** — exactly the
  shape the gate exists to prevent.
- The error returns that drop the pass sit between the surfaces and the
  write: `:1067-1068` (policy pass), `:1079-1080`, `:1094-1095`, `:1108-1109`
  (checkpoint gate), `:1114-1116`, `:1144` (s4/verify), `:1158-1159` (judge
  settle), `:1191` (memory), `:1202-1203`, `:1212-1213`.
- Item state: F56's instance is closed (a docs caveat now covers it);
  F92's and F84's instances are open.

The F92 error shape named by the item needs a correction: a non-enforcing
enforcer whose enforcement write fails with `apierrors.NewForbidden` errors
the pass AT the policy pass, before the F92 condition half runs (the F92-S2
shape: no `PolicyEnforced` condition, no Warning) — that is the shape that
demonstrates I160 for the F56 surface, which runs before the policy pass.
The F92 surface's own once-on-error shape is the tolerated no-match one (the
CRD absent): the condition half runs, sets
`PolicyEnforced=Unknown/EngineUnavailable` and fires the Warning, and the
pass then errors at a later step (the bootstrap). The tolerated no-match
path already falls through to the caller's persist and is genuinely one-shot
— it must not regress.

## Users

Operators watching a Loop that keeps failing before its status write (the
KubeArmor-CRD-missing cluster, the model proxy not coming Ready, a runner
image that will not pull): today they see the "degraded" Warning re-fire on
every retry and cannot tell whether the condition is being tracked; the docs
promise they can.

## Decision: (b) — persist the changed status on the error path

The R41 item offered two fixes:

- **(a) wording:** adjust the docs to say the Event is "one per observed
  transition *of the persisted state*", and let the retry re-fire.
- **(b) persistence:** "write the changed status before returning the
  error. The mechanism is already in `Reconcile` (the `condsBefore`
  snapshot / `conditionsChanged`), and the precedent is in-file (the
  foreign-Kapt branch returns `r.Status().Update`,
  `loop_controller.go:6348-6351`; the budget hold writes before returning,
  `:1376-1380`)."

Product-owner decision: **(b)**. (a) keeps the broken behaviour (a stuck
Loop spams the same Warning on every retry) and only concedes it in prose;
(b) makes the documented promise true for **all three surfaces at once**,
because all three gates read the fetched status — one persisted condition
satisfies all three gates on the retry. Fallback rule: if the builder or
reviewer determines (b) is infeasible or too risky for one specific surface,
that surface may take (a) wording instead — the spec and the PR must name
which surface and why, and the reviewer confirms; the choice is never
mixed silently.

## Scope

1. `internal/controller/loop_controller.go` — Reconcile's error paths
   persist the in-memory condition change (a `Status().Update` of the
   current conditions) **before** returning the error, when and only when
   the conditions changed. The mechanism is the builder's design (route the
   error-return sites through one helper, or a deferred persist); the
   constraints are the acceptance criteria below. The R41 note applies to
   the best-effort variant (`applyEffectivePolicyAndConditionsBestEffort`
   :6587, which returns nothing): if the mechanism needs a signal from the
   policy pass, thread a flag out of it rather than reusing one.
2. `docs/TROUBLESHOOTING.md` — the F56 section's caveat at :579-581 ("A
   pass that fails before its status write re-observes the shape on every
   retry…") describes the shape (b) removes; update the section to state
   the one-shot guarantee that (b) now implements (and drop any remaining
   "never recorded" wording the (b) shape makes dead). D88: grep the old
   wording across `internal/` and `docs/` before the verdict, with a
   positive control.
3. Commit this spec file on the fix branch (house pattern, I286 T-1).

## Out of scope

- F92's tolerated no-match path (already one-shot — do not regress).
- Event recorder / aggregation behaviour, retry cadence, requeue semantics
  (errors are still returned and requeued).
- Condition *semantics* (reasons stay the observed ones, I46; the escape
  hatch stays a comment, I46).
- R46 I207 (separate spec), I206/I213 (owner homelab, not builder work).

## Acceptance criteria

1. **F92 once-on-error (envtest).** The tolerated missing-CRD shape: engine
   unavailable / KubeArmorPolicy CRD absent (`ApplyEnforcementWritesFn`
   returns a wrapped `meta.NoKindMatchError` — the condition half runs, so
   the F92 surface fires; the `apierrors.NewForbidden` shape errors the pass
   before the condition half — see Problem above); the pass errors at a named
   later step (the bootstrap). Pass 1:
   `PolicyEnforced=Unknown/EngineUnavailable` set and the
   `PolicyEnforcementUnavailable` Warning emitted **exactly once**.
   Pass 2 (same error): **zero** additional Warnings — the gate sees the
   condition pass 1 persisted. Both passes still return the error (retry
   semantics unchanged).
2. **F84 once-on-error (envtest).** Model proxy pod not Ready; the pass
   errors before the final write. Exactly one `ModelProxyNotReady` Warning
   across both passes; the condition is persisted.
3. **F56 once-on-error (envtest).** Degraded shape (no `--runner-image`,
   `spec.agent.image` empty); the pass errors before the status write.
   Exactly one `RunnerUnavailable` Warning across both passes;
   `RunnerAvailable=False` is persisted.
4. **Distinct error sites.** The three specs above collectively exercise at
   least **two distinct** `return` sites from the list in Problem; the PR
   names which site each spec forces.
5. **Zero-emit control (all three).** The second pass succeeds (the failing
   step is fixed): it emits **zero** Warnings (the transition is already
   recorded) and the condition moves as observed.
6. **No churn, no double-write.** (i) An error path with **no** condition
   change performs **zero** extra status writes. (ii) The foreign-Kapt path
   (which persists its own `Status().Update` at :6351 before returning the
   error) is not written a second time by the shared persist — one spec
   asserts exactly one `Status().Update` on that path.
7. **No regression.** The existing F56/F84/F92 transition specs (the
   one-shot, no-error happy paths) pass **unmodified**; `make test` and
   `make lint` green.
8. **Mutation (R28 I92).** The exact diff that removes the error-path
   persist (named in the PR) fails AC1–AC3's specs — the exact focus
   command and its output recorded; positive control: the unmutated code
   passes.
9. **D88 grep.** Before the verdict: grep the old wording ("re-observes",
   "fails before its status write") across `internal/` and `docs/`, paste
   the grep with a positive control; the TROUBLESHOOTING F56 section no
   longer promises the re-observation shape.
10. **Kind:** not required — no shared-volume pod-script change, no RBAC
    change; envtest only. Say so in the PR.
11. **Spec committed** on the fix branch.
