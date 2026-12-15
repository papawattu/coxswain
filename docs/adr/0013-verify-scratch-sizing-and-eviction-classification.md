# ADR-0013: Verify scratch sizing (`spec.verify.tmpSizeLimit`) and eviction
# classification

**Status:** accepted — implemented in T-20 and merged to main as squash
b13fe75 (PR #604, 2026-12-08). The file entered the tree in the first T-20
builder PR (the T-1 spec-file / ADR-0012 pattern).

**Owner clarification (2026-12-07):** T-20 moved from the remote builder to
builder-1 (local). The task text's "no CRD change in this fix /
`--check-scratch-limit`" scope was written for the remote sandbox (no
controller-gen, no controller-package compile) and does **not** govern the
local implementation. This ADR — the CRD field — governs. The flag variant is
recorded under "Rejected alternatives" (e) for the record.

**Sequencing:** touches `internal/controller/loop_verify_job.go`, the same
file as T-19 (ADR-0012) — queue T-20 AFTER T-19 merges (builder-1's queue).

## Context

T-20 (human-filed, T-18 homelab run): the Go preset's per-check scratch
`emptyDir` is fixed at 1Gi (`verifyCheckTmpSizeLimit`,
`internal/controller/loop_verify_job.go:499`). A heavy `go build ./...` check
(k8s.io-sized dependency set: module downloads + cold build cache) exceeded
it; the kubelet evicted the verify pod with
`Usage of EmptyDir volume "check-tmp-2" exceeds the limit "1Gi"` and killed
the check with exit 137. The Loop then treated the 137 as a **failed check**
(`verifyIterate`) and sent the agent back to implement — blaming the agent
for the operator's disk bound.

Two distinct defects:

1. **Classification (the bug).** F58's own doc (`loop_verify_job.go:485`)
   promises: "a check that legitimately needs more than 1Gi in the build
   fails as an ephemeral storage eviction → Job Failed →
   VerifyInfraFailed (bounded), not a blamed failed check." The code never
   read the pod-level eviction: `checkGateDecision`
   (`loop_verify_outcome_gates.go:254`) maps `OOMKilled → infra` and
   **any other non-zero code → `verifyIterate`**. An emptyDir-evicted
   container is
   killed (137, reason not `OOMKilled`), so it falls into the
   iterate branch. (An evicted pod's evidence is incomplete in general —
   the Job cannot have completed — so every check code read from it is a
   kill artifact, not the agent's.) The same misclassification class exists
   in the earlier gates: a killed tamper init (137, no reason) maps to
   `verifyTampered` (TERMINAL, blaming the agent for tampering) and a
   killed artifact init to `verifyIterate` (`:61`/`:110`).
2. **No sizing knob.** The Loop author cannot give the scratch more than
   1Gi. `spec.verify.resources.ephemeral-storage` exists but does not move
   the emptyDir bound (the F58 doc says the SizeLimit is the hard disk
   bound), and `resources` defaults cap the pair at 1Gi/2Gi regardless.

Precedent: `spec.agent.tmpSizeLimit`
(`api/v1alpha1/loop_types.go:841-854`) sizes the sandbox pod's /tmp
emptyDir: optional, pattern `^[0-9]+(Mi|Gi|T)?$`, immutable XValidation,
1Gi default. (Its doc comment claims an admission bound against the
container's ephemeral-storage limit, but that bound is not enforced in
code — the agent's limit is DERIVED from tmpSizeLimit, so no value is ever
rejected; the stale comment, `loop_types.go:846-848`, is fixed in this
PR, see Decision 2.)

## Decision

### 1. An evicted verify pod is an infra failure, always

The pod-level eviction is checked in the evidence gates, at **TERMINATED
container states only** (amendment v2, 2026-12-07 — v1's top-of-
`verifyOutcome` placement is withdrawn, see the correction note below):

```
podEvicted(pod) := pod.Status.Reason == "Evicted"
```

- **`checkGateDecision`:** a TERMINATED check on an evicted pod →
  `verifyInfraFailed`, regardless of the check's exit code (137, 1, or 0 —
  an evicted pod means the run is incomplete; a completed check's 0 is real
  but the verdict is not). Checked BEFORE the OOM / code!=0 branches.
- **`tamperGateDecision` / `artifactGateDecision`:** a TERMINATED
  NON-ZERO gate container on an evicted pod → `verifyInfraFailed` (the
  kill is the kubelet's act, never a tamper or check verdict), checked
  BEFORE the git-error / OOM / code!=0 branches. A TERMINATED 0 gate on an
  evicted pod still PASSES (a completed clean result is real — the pod's
  later death does not falsify it).
- **In-progress states (Running/Waiting) never get the override**: on an
  evicted pod they remain no-decision + requeue (the I49 rule), exactly as
  the merged F58 spec pins (`loop_f58_verify_resources_envtest_test.go:593`:
  an evicted pod with clean terminated gates and a still-Running check-0
  decides NOTHING; only once the pod is GC'd does the Failed Job become
  the infra decision). The run is bounded either way (the deadline branch
  above, or the pod's GC).
- **Canary: no structural change** — its default branch already maps
  unrecognized non-zero codes (including a 137 kill) to infra; only its
  failure message gains the eviction name (the shared helper below).
- **Trusted inits: unchanged** — a terminated non-zero trusted init is
  already infra (naming the container); a stale-Running one stays
  no-decision (I49).

Every infra decision that rides an evicted pod (check, tamper, artifact,
canary) carries the pod's `status.message` (which names the evicted volume
and limit) plus the actionable pointer: `raise spec.verify.tmpSizeLimit
for a scratch-bound eviction` (R26 I90: a fallback/degradation must name
its cause; an evidence claim names the file/line — here the message names
the volume and the field), via a new `podEvicted` branch in the shared
`verifyInfraFailureMessage` helper.

Rationale:

- **Fail-closed / never blame the agent on a kill.** An eviction is the
  kubelet's act, not the agent's code: emptyDir bound (operator constant)
  or node pressure (node condition). Mapping a killed gate container to
  `verifyTampered` (terminal, blaming the agent for tampering) or
  `verifyIterate` is the I49-class error — reading a kill artifact as a
  verdict.
- **It is the F58 promise** that the doc already made; this makes the doc
  true.

Correction note (amendment v2, 2026-12-07): amendment v1 (ruling mail
6932c5246a) moved the check to the top of `verifyOutcome`, before any
gate. Builder-1's Q1 correction was right (verified against the code):
the merged F58 spec (`loop_f58_verify_resources_envtest_test.go:593`,
`f58TrustedInits` plants tamper/artifact terminated 0 + check-0 Running +
pod Reason=Evicted) pins NO-decision + requeue for that shape, and a
top-level unconditional check would decide infra there, breaking a
reviewed spec. v2 keeps the ADR's original gate-level mechanism and
EXTENDS it to the tamper and artifact gates (terminated non-zero only —
terminated 0 must keep passing, or the same F58 spec breaks at the tamper
gate), closing the tamper-kill → `verifyTampered` and artifact-kill →
`verifyIterate` misclassifications that a check-gate-only placement would
have left open. The asymmetry (check gate: any code including 0;
tamper/artifact: non-zero only) is deliberate: the check gate's 0-completion
is the RUN verdict (incomplete on an evicted pod); a clean terminated
tamper/artifact is a completed result of its own gate.

### 2. `spec.verify.tmpSizeLimit` sizes every verify scratch volume

New field on `spec.verify`:

```go
// +optional
// +kubebuilder:validation:Pattern="^[0-9]+(Mi|Gi|T)?$"
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="tmpSizeLimit is immutable (the verify Job's emptyDir sizeLimits cannot change)"
TmpSizeLimit string `json:"tmpSizeLimit,omitempty"`
```

- **Default 1Gi** (the current constant behaviour — unchanged for existing
  Loops).
- The constant `verifyCheckTmpSizeLimit` becomes
  `verifyTmpSizeLimit(loop) string` (field, else "1Gi"). It drives
  **every** emptyDir that currently uses the constant (they all share it
  today, `loop_verify_job.go:1429/1541/1546/1560/1567`): per-check
  `check-tmp-N`, canary `check-tmp-canary`, tamper `tamper-tmp`, scan-prep
  `scan`. The 16Mi `scan-tmp` volume is untouched (operator-owned, tiny).
- **The check containers' ephemeral-storage pair follows S** (request =
  S, limit = S): the request makes the scheduler account for the scratch
  the check can actually use (F58: "a request the scheduler accounts
  for"); the limit makes the kubelet evict this pod, not the node's
  neighbours. Today's 1Gi/2Gi defaults become S/S (default S=1Gi lowers
  the default limit 2Gi→1Gi: the emptyDir SizeLimit is the hard bound
  either way, so the observable failure class is unchanged — an eviction,
  now correctly classified as infra).
- `spec.verify.resources` still overlays per resource name (F58 merge,
  clamping requests to limits): a user who explicitly sets
  `resources.ephemeral-storage` keeps their limit — **and a
  `tmpSizeLimit` above that limit is held in `validateStep`** (a
  sizeLimit above the container's ephemeral limit is meaningless — the
  pod limit fires first). Mechanism (amendment 2026-12-07, builder-1
  Q2): this repo has no Go validating webhook — admission is CRD CEL
  XValidation, and the controller mirrors admission checks in
  `validateStep` (`loop_controller.go:830`; the C6a/D34/D147/D76 hold
  pattern: condition + Event + hold). The bound check is one such hold:
  when `verify.tmpSizeLimit` > the effective verify ephemeral-storage
  limit (the user-set `resources.ephemeral-storage.limit` — the only case
  that can exceed, since the pair follows S otherwise), the Loop is held
  with a condition + Event naming both values and the fix. A CRD CEL
  cross-field rule was considered and rejected: the LHS is the
  restricted `^[0-9]+(Mi|Gi|T)?$` pattern but the RHS is a full
  `resource.Quantity`, and a CEL quantity→bytes conversion is fragile
  across quantity forms; the hold pattern is the codebase's established
  mirror for exactly this class of cross-field check. The agent-side
  "bound" this ADR originally referenced is not enforced in code (the
  agent's limit is derived from tmpSizeLimit,
  `loop_controller.go:2419-2421`); its stale doc comment
  (`loop_types.go:846-848`) is fixed in this PR. The immutability half
  stays a CRD XValidation (`self == oldSelf`) either way — API-level, no
  webhook involved.
- **Immutable** (XValidation, mirroring `agent.tmpSizeLimit`): the Job
  pod template is immutable; a size change applies to the next verify
  Job (new pin) at the earliest. Operational recovery after a bounded
  `VerifyInfraFailed`: the Loop is terminal-failed either way; the human
  recreates the Loop (or a fork) with the larger size.

### Rejected alternatives

- **(b) No new field; SizeLimit follows `spec.verify.resources`
  ephemeral-storage limit.** Overloads the limit's meaning (today it is a
  kubelet-eviction backstop, not the scratch bound), the coupling is
  invisible (a user raising only the request gets nothing), and the
  default limit (2Gi) would silently cap a default run. A knob with one
  meaning beats a dual-meaning field.
- **(c) Shared module cache across checks.** Saves the duplicate
  downloads, not the cold **build cache** (`GOCACHE`) that is the other
  half of the scratch; does not help non-Go checks; adds uid/fsGroup
  plumbing for a cross-container shared volume (the F67 #331 class of
  kind-only failure). Same rejection as ADR-0012 (b).
- **(d) Docs only ("slim the check").** A heavy `go build` on a real repo
  legitimately needs GiB of scratch; the agent cannot shrink the
  operator's constant, and blaming it (the observed T-20 outcome) is the
  defect.
- **Node-pressure distinction.** Both emptyDir and node-pressure
  evictions set `status.reason=Evicted`; both are infra. No message
  parsing — the reason is the complete signal.
- **(e) Operator flag `--check-scratch-limit` instead of a CRD field**
  (the T-20 task text's interim scope, 2026-12-06, written for the remote
  builder's sandbox — no controller-gen, no controller-package compile).
  Superseded 2026-12-07 when T-20 moved to builder-1 local: the constraint
  that motivated it no longer applies, and a per-Loop field gives the Loop
  author — who knows their repo's scratch needs — control the operator
  admin's global flag cannot. If an operator-level knob is wanted anyway,
  the flag design (wiring, value pattern, fail-fast on unparseable) is in
  architect mail 429d7a72bb (2026-12-07).

## Files

| Part | File(s) |
|---|---|
| Field + markers | `api/v1alpha1/loop_types.go` (+ `make manifests generate`; `config/crd/bases/*.yaml` generated) |
| Bound check | `internal/controller/loop_controller.go` (`validateStep` `:830`, C6a/D34/D147/D76 hold pattern); stale agent-bound doc comment `api/v1alpha1/loop_types.go:846-848` fixed in the same PR |
| `verifyTmpSizeLimit(loop)`, volumes, resources pair | `internal/controller/loop_verify_job.go` (`:499`, `:547`, `:1464/1575/1580/1601` at `3279013`) |
| Eviction classification | `internal/controller/loop_verify_outcome_gates.go` (`checkGateDecision` `:254` — terminated, any code; `tamperGateDecision` `:61` / `artifactGateDecision` `:110` — terminated non-zero; each before the code/reason branches) + the `podEvicted` message branch in `verifyInfraFailureMessage` (`loop_verify_job.go`) |
| Tests | envtest/fixture specs in `internal/controller/loop_*verify*_test.go` (new + existing gate specs) |
| ADR (this file) | committed by the first T-20 PR |
| Doc wording | F58 comments in `loop_verify_job.go` ("It is a CONSTANT, not part of spec.verify.resources" `:492` — D88), `OPERATOR.md` knob entry |

## Acceptance

**Unit/envtest (must fail when the fix is disabled — gate specs mutated in
a scratch worktree, result recorded in the PR):**

1. Evicted pod (status.reason=Evicted, message naming an emptyDir) + a
   TERMINATED check 137 → decision `verifyInfraFailed`, **not**
   `verifyIterate`; the condition/Event message carries the pod message
   and the `tmpSizeLimit` pointer.
2. Evicted pod + a TERMINATED check that shows 0 (run incomplete) →
   infra, not OK.
3. Non-evicted pod + check exit 1 → `verifyIterate` (regression guard:
   honest failures still send the agent back).
4. Non-evicted pod + `OOMKilled` → infra (regression guard, existing).
5. Evicted pod + canary 137 → infra with the eviction named (message).
6. Evicted pod + TERMINATED tamper 137 (Reason=Error, no OOMKilled) →
   `verifyInfraFailed`, **not** `verifyTampered` (no terminal condition,
   the infra attempt counter increments).
7. Evicted pod + TERMINATED artifact non-zero → `verifyInfraFailed`,
   **not** `verifyIterate` (no iteration burned).
8. Evicted pod + clean TERMINATED gates (tamper/artifact 0) + check-0
   still RUNNING → NO decision, requeue, no Event (the merged F58 spec
   `loop_f58_verify_resources_envtest_test.go:593` — must not regress);
   after the pod is deleted + the Job Failed → infra (same spec, second
   half).
9. Job pod template: `tmpSizeLimit` unset → all shared volumes 1Gi,
   ephemeral pair 1Gi/1Gi; `tmpSizeLimit: 4Gi` → all shared volumes 4Gi,
   ephemeral pair 4Gi/4Gi; 16Mi `scan-tmp` unchanged.
10. Bound + immutability: `tmpSizeLimit: 4Gi` +
    `resources.ephemeral-storage` limit 2Gi → HELD in `validateStep`
    (condition + Event naming both values and the fix; no verify Job
    created, no sandbox); patch of `tmpSizeLimit` after creation →
    API-rejected (CRD immutability XValidation).

**Kind proof (evidence with `# sha:` headers; a Go repo with a heavy
outside module set — the T-18 shape):**

1. Default Loop (no `tmpSizeLimit`): the heavy check evicts; operator log
   carries the `EmptyDir volume "check-tmp-N" exceeds the limit "1Gi"`
   line; the Loop ends `VerifyInfraFailed` (bounded) with the condition
   naming the eviction + the pointer; **the agent is never sent back to
   implement** (no `verifyIterate` on a 137 — assert the phase never
   returns to Implement and no rework request is recorded).
2. Same Loop recreated with `verify.tmpSizeLimit: 4Gi`: verify completes
   inside `activeDeadlineSeconds=900`.
3. Operator log: zero `forbidden` lines (no RBAC change expected — the
   Job is still created by the same path; positive control: an existing
   `can-i` yes line).

**No regressions:** `make test` and `make lint` green; the F58/F60 gate
specs for 43/46/infra classifications unchanged.

## D88

Before the verdict: grep `internal/` and `docs/` for the old wording —
"CONSTANT, not part of spec.verify.resources", "1Gi" scratch claims in
F58 comments, any doc stating the verify scratch is fixed at 1Gi — and
paste the grep with a positive control. The F58 eviction promise
(`:491-497`) stays TRUE (now implemented); the "CONSTANT" sentence is
replaced by the knob's wording. The stale agent-bound doc comment
(`loop_types.go:846-848` — "rejected at admission" / "default 1Gi") is
replaced in the same PR: the agent's ephemeral limit is derived from
tmpSizeLimit, so no admission bound exists.

## Amendment (T-91, 2026-12-15): the default moves from 1Gi to 8Gi

The mechanism above is unchanged (one field sizes every scratch volume,
the check ephemeral pair tracks it, an evicted verify pod is
`VerifyInfraFailed`, the field is immutable). What changes is the
**default** in `verifyTmpSizeLimitDefault` (`internal/controller/
loop_verify_job.go`): **1Gi → 8Gi**.

**Why the 1Gi default was wrong.** It was sized for the shipped sample
apps (small `go build` / `go test` targets). Two facts measured during
the t23 eval and re-measured for T-91 on the kind cluster break it:

1. **A cold Go check of a real Kubernetes-operator monorepo writes
   ~1.7Gi of scratch** (Go module cache ~385Mi + build cache ~1.3Gi,
   plus object files in flight). The t23 eval (the coxswain repo, two
   cold checks `go build ./...` + `go test -run '^$' ./...`, `golang`
   image) failed with an explicit `tmpSizeLimit: 4Gi` override: the pod
   was evicted with "Pod ephemeral local storage usage exceeds the
   total limit of containers 4Gi" while the checks were still running.
2. **The pod-level ephemeral eviction budget is the MAX, not the sum,
   over the init containers' limits** (KEP-753; verified in the
   Kubernetes 1.34 source, `pkg/kubelet/eviction/eviction_manager.go` +
   component-helpers `resource/helpers.go` `PodLimits` /
   `AggregateContainerLimits`). Two 4Gi check inits give a 4Gi pod
   budget, not 8Gi — so the scratch's sizeLimit (per container) and the
   pod budget (max over containers) only line up when the per-container
   size is the value the pod can actually use. A probe pod on kind
   (two init containers, 4Gi limits each, 5.2Gi written) was evicted at
   4Gi, confirming the max formula.

**The measured basis for 8Gi** (kind cluster `coxswain`, evidence
`.samples/t91-kind/`, all captures carry `# sha:` headers):

- `02-pre`: the PRE loop (main operator, `tmpSizeLimit` UNSET, so the
  old 1Gi default) on the coxswain repo was evicted at the **canary**
  — "Usage of EmptyDir volume \"check-tmp-canary\" exceeds the limit
  \"1Gi\"" — on all 3 attempts, ending `VerifyInfraFailed` (the ADR's
  eviction classification working as designed: infra, not subversion,
  no iteration burned).
- `03-post`: the same loop with the T-91 operator (8Gi default,
  `tmpSizeLimit` still UNSET) SUCCEEDED: canary 6m02s, check-0
  (`go build ./...`, cold) 4m00s, check-1 (`go test -run '^$' ./...`,
  cold) 4m54s; the verify Job completed in 15m21s (well inside the
  5400s run deadline). Two cold checks ≈ 3.4Gi of scratch plus the
  toolchain's own footprint fit the 8Gi budget with margin for heavier
  check sets and toolchain growth — while still being small enough that
  a runaway check evicts THIS pod (request = limit = scratch) instead
  of taking the node's neighbours.

**Operational consequence.** A verify pod now REQUESTS 8Gi of node
ephemeral storage by default (request = limit = the scratch, so the
scheduler accounts for it). On a node with less than 8Gi of
allocatable `ephemeral-storage`, an unset-default verify pod is
unschedulable; the Loop author recreates the Loop with a smaller
`spec.verify.tmpSizeLimit` (the field is immutable, so it cannot be
added to an existing Loop). This is recorded in `docs/UPGRADE.md`
("Verify scratch default raised from 1Gi to 8Gi (T-91)").

**Acceptance criterion 9 above is superseded** for the unset case:
`tmpSizeLimit` unset → all shared volumes 8Gi, ephemeral pair
8Gi/8Gi; `tmpSizeLimit: 4Gi` → all shared volumes 4Gi, ephemeral pair
4Gi/4Gi; the 16Mi `scan-tmp` stays unchanged. The unit spec
`TestT91DefaultScratchFitsTwoColdChecks` (test-first: it failed on the
1Gi constant) pins the new default and the shape; the F58 and T-20
envtest expectations moved with it.

The REJECTED shared-module-cache alternative (decision context above)
is unaffected: T-91 sizes the scratch, it does not shrink it.
