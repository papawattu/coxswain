# Spec: A0.1 first live-homelab dogfood run — one owner-opted real-repo goal on the live cluster

**Status:** partly done. T-113 (accepted) ran the procedure on kind-ref on
2026-12-18 and closed under owner stop; defects in #694 (`c2e9cf6`). The run on
the live homelab cluster is still owed.
Originally proposed (PO, 2026-12-18)
**Origin:** `docs/PLAN-PHASE9-ADOPTION.md` slice A0.1 (live-homelab-cluster
runs, D158: "Yes — live homelab cluster (owner, 2026-11-22). See A0.1.") and
the phase "Done when" A0 item (unchecked, `docs/PLAN-PHASE9-ADOPTION.md:289-292`):
"at least one real (non-planted) goal on the new todo-app repo runs
Planning→Implementing→Verify and produces a PR draft (first on kind-ref;
**at least one on the live homelab cluster per A0.1, owner-opted**); captured
in `.samples/dogfood-real-<TS>/`". The A0 goal-1 spec
(`docs/specs/a0-dogfood-real-goal-1-todo-app.md`, merged in #679) defers this
explicitly: "Live-homelab-cluster runs (A0.1) — owner opt-in per goal; the
first live-cluster todo-app goal is a separate, owner-gated task." T-110
(`docs/specs/a01-live-homelab-dogfood-procedure.md`, PR #686 in review)
delivers the procedure (`docs/DOGFOOD.md`) and the guardrailed sample
(`config/samples/dogfood-homelab.yaml`); this task is the first run that
consumes them.

## Problem

D158's outcome — dogfood runs on the live homelab cluster, the owner's
day-to-day cluster — currently exists only as A0.2 probes: the
2026-12-12 A0.2 step 4 probe (`docs/ADOPTION-DEFECTS.md`, run 2026-12-12)
proved the mechanics (the GitOps-installed operator runs Loops on the live
cluster; `--runner-limits` works; a controller-compiling Loop Succeeded). No
**owner-opted real-repo goal** has run the A0.1 guardrailed procedure
(dedicated namespace, ResourceQuota, egress/secret scoping, CNI fence,
snapshot+rollback) end to end. Until the first A0.1 run lands, the live-cluster
half of the adoption claim is probe-only, and the phase Done-when line stays
unchecked.

## Users

- The owner: the per-goal opt-in (A0.1 guardrail 5) has a concrete,
  guardrailed procedure to approve — and gets the first live-cluster dogfood
  outcome (D158).
- A1 intake: a live-cluster run with the guardrails exercised, so the defect
  log has live-cluster data (quota behaviour, fence behaviour, cleanup).
- The T-28 residual: `docs/ADOPTION-DEFECTS.md` T-28 status (2026-12-17
  update) owes "a re-run proving the token burn is gone … with the next
  dogfood run that hits the limit" — this run is that next dogfood run.

## The owner gate (the run starts only after this)

The human opts one goal in, with a window (relayed by the PO in the batch
mail). PO-proposed candidates, owner's choice:

1. **The todo-app goal 1 on the live cluster** (default): the same verbatim
   goal as T-105 (`docs/specs/a0-dogfood-real-goal-1-todo-app.md`, "The goal"
   section) run against `papawattu/todo-app` with the Loop pods on the live
   cluster. The target repo is the phase's sandbox repo (D156), so the
   blast radius is owner workloads on the cluster only, fenced by the A0.1
   guardrails. This candidate satisfies the phase Done-when line with one
   run.
2. **A small real goal on an owner repo** (owner's choice, e.g. a
   docs/config change on the homelab repo or a small pixme fix): higher
   value, higher sensitivity; the quota is sized to the goal, the fence is
   deny-all (T-218), and the owner is told before plan approval (AC4).
3. **Owner's own choice.**

The opt-in (goal text, run namespace name, the owner's message + timestamp)
is recorded in the capture README and the task history **before** the Loop is
created. Guardrail 5 is satisfied by the recorded opt-in, not by this spec.

## Scope

The A0.1 procedure (`docs/DOGFOOD.md`, T-110) executed for one opted-in goal:

1. **Fresh run namespace** `dogfood-<goal>-<TS>` (plan A0.1 guardrail 1),
   created via the homelab GitOps path (the `papawattu/homelab` repo — the
   plan's live-cluster path, "not a standing direct kubectl session"; direct
   `kubectl` is used for evidence capture only).
2. **Apply the guardrailed sample** (T-110's
   `config/samples/dogfood-homelab.yaml`, parameterised on the run namespace):
   `Namespace`, `ResourceQuota` (sized to one Loop + its verify Job, not the
   cluster), `NetworkPolicy` (the deny-all fence, T-218: `podSelector: {}`,
   no ingress rules, no egress rules — what the Loop's pods may reach is
   carried by the operator's per-Loop policies and proxies, not by the
   fence; do not add allow rules to it), and the `Loop` CR (the opted-in
   goal, current CRD fields, the sample's `spec.loop.maxSteps` step budget,
   `spec.verify.tmpSizeLimit` 4Gi, `spec.agent.tmpSizeLimit` 4Gi,
   `maxIterations` set).
3. **GitHub token Secret** scoped to the goal's repo (fine-grained PAT; for
   candidate 1 the todo-app PAT — the same owner item as T-105's
   prerequisite), in the run namespace only (guardrail 3).
4. **The run.** Planning → Implementing → Verify to `Succeeded` (or a clean
   owner stop with the reason recorded). The plan-approval gate: the PO
   reviews and records the plan attempt before approval (PO stands in for the
   owner at this gate, as in T-105 AC7); for candidate 2 the owner is told
   the plan outcome before approval.
5. **Capture** per `docs/DOGFOOD.md`: `.samples/dogfood-<slug>-<TS>/` opening
   with a `# sha:` header (R42 I168) — goal, model, operator SHA (the
   GitOps-installed operator's SHA, recorded before the run per the T-110
   procedure), harness, outcome, `kubectl get loop`, defects found.
6. **Cleanup** (guardrail 6, plan A0.1 step 5): delete the run namespace via
   GitOps; verify no orphaned resources (pods/PVCs/Secrets in the namespace;
   any cluster-scoped leftovers). An orphan is a defect (A1 intake), not a
   cleanup step.
7. **Defect intake (A1):** every defect found enters
   `docs/ADOPTION-DEFECTS.md` with the A1 template (symptom / root cause /
   slice / proposed fix / status); a P1 (Loop stuck, wrong plan approved,
   security bypass) blocks the next dogfood run until its slice is merged.
8. **The T-28 residual (this run's owed re-run).** If the run hits
   `spec.loop.maxSteps`: record the step-budget behaviour — the token counts
   across the episode, the condition reasons observed (`StepBudgetExhausted`
   if the operator build carries T-111, PR #685, else the generic
   `PhaseBlocked`), and the terminal outcome. This discharges T-28's owed
   re-run and is noted in the T-28 entry of `docs/ADOPTION-DEFECTS.md`
   (appended to the entry's status line; the entry's text is not rewritten — the I57 tick-only discipline applied to the defect log). If the run does **not** hit
   the limit, the README says so and the debt stays with the next run that
   does.

## Out of scope

- **Upgrading the hermes operator.** The run uses the GitOps-installed
  operator's SHA as-is (T-110 procedure: "needing a newer operator is a
  homelab upgrade decision (the A0.2 step 3 precedent, `homelab#173`), not
  part of the run"). If the opted-in goal requires a newer operator than
  hermes carries, the upgrade is a separate devops task and the orchestrator
  orders it.
- **The A0 incremental goals 2–5** (cut after goal 1's defect intake, per the
  goal-1 spec's out-of-scope line; one per day per D157).
- **QUICKSTART / A2** (the stranger-proof is the kind cluster; this run
  feeds A2 only with live-cluster observations, and the live-cluster install
  path is not QUICKSTART's scope).
- **CNCF (A3)** (premature until the A2 proof exists).
- **Multiple goals in one namespace or concurrent live runs** (one goal, one
  namespace, per the guardrails).

## Prerequisites

- T-110 merged (procedure + sample; PR #686 in review as of 2026-12-18).
- The owner's opt-in: goal + window (human decision; PO relayed).
- A GitHub token for the goal's repo (candidate 1: the todo-app fine-grained
  PAT — the same owner item as T-105).
- The model endpoint answers from the live cluster (the lab vLLM load
  balancer; the run starts only when it answers, recorded in the README).
- No dependency on the T-109 main-build images: the operator is the
  GitOps-pinned hermes build, not the ghcr canary.

## Acceptance criteria

1. **The opt-in is on record before the Loop exists** (goal, namespace, the
   owner's message + timestamp) — guardrail 5.
2. **The guardrailed manifests are the T-110 sample.** The run namespace is
   fresh, applied via the homelab GitOps path, and carries all four objects
   (Namespace / ResourceQuota / NetworkPolicy / Loop); the applied manifests
   differ from the T-110 sample only in the parameterised values (the diff is
   recorded).
3. **The run completes.** The Loop reaches `Succeeded` (or a clean owner stop
   with the reason recorded). A `Failed` run that is root-caused with the
   failing output and filed as a defect also satisfies this AC once the fix
   lands and the re-run is `Succeeded` (I76: no unverified root causes).
4. **The gate record.** The plan text, the approver, and the timestamp are in
   the capture README; for candidate 2 the owner's acknowledgement is
   recorded.
5. **Guardrail evidence (R25 I84: no PASS without the output; R28 I92:
   the probe as evidence needs its control pair):**
   - the ResourceQuota and the run pods' `resources.limits` are present
     (`kubectl get` output pasted);
   - the fence is live: an egress probe from a run-namespace pod that no
     operator policy selects **fails to every target** — owner workload,
     model endpoint, git host (probe commands + failing outputs pasted).
     The control is the Loop itself: its pods reach the git host, the
     model and the registries via the operator's per-Loop policies and
     proxies — the run's clone, model calls and verify succeeding is the
     positive control (T-218: the deny-all fence has no fence-level
     "model succeeds" outcome; a failing probe is the fence working, not
     a defect);
   - the token Secret is in the run namespace only; the evidence names the
     Secret's name, type, and key names, never its data (A6).
6. **The capture is complete:** `.samples/dogfood-<slug>-<TS>/` with the
   `# sha:` header, every DOGFOOD.md capture item (goal, model, operator
   SHA, harness, outcome, `kubectl get loop` final state, defects), and the
   opt-in record (AC1).
7. **Cleanup is verified:** the namespace is deleted and the orphan check
   prints nothing (pods/PVCs/Secrets for the namespace, plus the cluster
   scoped to the run); the command + output are recorded. Any orphan is
   filed as a defect instead of silently removed.
8. **Defect intake:** every defect is in `docs/ADOPTION-DEFECTS.md` with the
   A1 template; P1s are filed before the next dogfood run.
9. **No live-cluster mutation left behind:** the hermes operator is left at
   its GitOps-pinned build (SHA recorded before and after the run; the two
   are equal) and the run namespace is gone (the I76 redeploy rule applied
   to the live cluster).
10. **The T-28 note:** the README carries the step-budget record per scope
    item 8 (hit or not-hit, said explicitly).

## Verification

Evidence in the task history and a mail to the PO + orchestrator: the GitOps
apply (the homelab-repo commit), the `kubectl get` outputs (quota, limits,
pods), the fence probes (the failing probe's output, plus the Loop's own
clone/model/verify success as the control pair), `kubectl get loop` (final state with
the Judge column), the delivered PR (candidate 1/2; the body carries the
declared checks and their output, T-73), the cleanup orphan check, and the
capture directory as the durable record. Evidence claims name the file and,
where practical, the line (R25 I84). The live cluster is restored to its
pre-run state (operator SHA unchanged, namespace deleted) and that is said in
the report, not just shown by one check.

## Notes for the executor

- **Lane split:** the homelab GitOps apply + cleanup is the devops lane
  (the `papawattu/homelab` repo); the Loop run, the plan gate, and the
  capture are the builder lane (whichever builder the orchestrator assigns
  with hermes access). The orchestrator assigns; this spec does not.
- **Model + budget:** the model is the lab vLLM endpoint (`qwen3.8-27b`
  from the live cluster, A3); the goal is small by design (D156) — a run
  that needs more than the default iteration budget is itself a defect
  signal (record it, don't silently extend the budget, T-105 notes).
- **The T-111 interaction:** if PR #685 (`StepBudgetExhausted`) is in the
  hermes operator build when the run happens, the terminal step-budget
  outcome carries the distinct reason; if not, it carries `PhaseBlocked` —
  both are valid records for AC10; the operator SHA in the capture is what
  tells them apart later.
- **Defects are the point.** A live-cluster run that finds nothing about the
  guardrails (quota, fence, cleanup) is a suspicious result: re-check the
  probes (AC5) before calling it clean.
