# Spec: A0.1 — live-homelab dogfood: the procedure (docs/DOGFOOD.md) + guardrailed sample, no live run

**Status:** accepted: T-110, #686, `23e2f39`, released in v0.3.10.
Originally proposed (PO, 2026-12-17)
**Origin:** `docs/PLAN-PHASE9-ADOPTION.md`, slice A0.1 (live-homelab-cluster
runs, D158) and its file list ("Modify: `docs/DOGFOOD.md` — the live-cluster
procedure"; "Create: `config/samples/dogfood-homelab.yaml` — the Loop CR +
ResourceQuota + NetworkPolicy for a live-cluster dogfood run, parameterised on
the namespace"), plus slice A0's create item (`docs/DOGFOOD.md` — how to run a
real-repo goal, what to capture, how to file defects). Neither file exists yet.

The phase's "Done when" requires "at least one on the live homelab cluster per
A0.1, owner-opted". The live run itself is owner-gated (a human
decision per goal) and is **not** part of this task; this task builds the
procedure and the guardrailed sample the run consumes, so the opt-in run is a
paste-and-go follow-up.

## Problem

A0's goal-1 run (T-105) plays on kind-ref (the devbox). The phase outcome 1
also requires a live-homelab run, and there is currently nothing a builder or
the owner can follow: no `docs/DOGFOOD.md`, no guardrailed sample (namespace,
quota, egress/secret scoping, CNI fence), and the live-cluster path (the
homelab GitOps path, per the plan) is undocumented. The A0.2 step 3/4 probes
(2026-12-12, run 2026-12-12 in `docs/ADOPTION-DEFECTS.md`) already proved the
mechanics on the live cluster (the GitOps-installed operator runs Loops there;
`--runner-limits` works; a controller-compiling Loop Succeeded), so what is
missing is the documented, guardrailed procedure + sample — not new operator
code.

## Users

- The owner: the per-goal opt-in decision has a concrete, safe procedure to
  approve (the six guardrails, spelled out).
- The builder who runs the A0.1 follow-up: a parameterised sample to adapt,
  not an improvisation.
- The team: one home for the dogfood conventions (capture, defect intake),
  referenced by the A0 goal-1 run and by A1.

## Scope (builder, docs + sample only)

1. **Create `docs/DOGFOOD.md`** — the real-repo dogfood runbook (A0's create
   item), with three sections:
   - **The kind-ref path** (the proven A0 path): the cluster (kind-ref, the
     devbox), the model endpoint (`192.168.1.20:8000`, `qwen3.8-27b`, the lab
     vLLM), the GitHub token Secret via `hack/github-secret.sh` (the
     `~/.config/coxswain/github-token` file, D55), and the operator image tag
     pinned from the devops record (see
     `docs/specs/main-build-images-ghcr.md` on this branch).
   - **The live-cluster path (A0.1)**: the plan's six guardrails verbatim in
     operational form (dedicated namespace; ResourceQuota + pod `limits`;
     egress + secret scoping to the goal's repo/domains; the CNI fence — the
     agent pod cannot reach owner workloads outside its namespace, the I265
     rule; the owner gate per goal — no auto-targeting, kind-ref is the
     default; snapshot + rollback — fresh namespace, namespace deleted after,
     orphaned resources are a defect). The path to the live cluster is the
     homelab GitOps path (the `papawattu/homelab` repo), not a standing direct
     kubectl session; the run uses the GitOps-installed operator's SHA
     (recorded in the capture), and needing a newer operator is a homelab
     upgrade decision (the A0.2 step 3 precedent, `homelab#173`), not part of
     the run.
   - **Capture + defect intake**: evidence in
     `.samples/dogfood-<slug>-<TS>/` opening with a `# sha:` header (R42
     I168) — the goal, the model, the operator tag/SHA, the harness, the
     outcome, `kubectl get loop` output, the defects found; every defect goes
     through the A1 intake into `docs/ADOPTION-DEFECTS.md` (the entry template
     there: symptom / root cause / slice / proposed fix / status; P1 defects
     filed immediately, non-blocking ones queue).
2. **Create `config/samples/dogfood-homelab.yaml`** — the parameterised
   live-cluster sample (placeholders + comments, not runnable as-is),
   parameterised on the run namespace (`dogfood-<goal>-<TS>` per the plan):
   - a `Namespace`,
   - a `ResourceQuota` sized to one Loop + its verify Job (not the cluster),
   - a `NetworkPolicy` implementing the CNI fence guardrail: no egress from
     the run namespace to owner workloads (hermes/owner namespaces and
     services) outside it; egress allowed only to what the goal needs (the
     model endpoint, the git host, the image registries the sandbox pulls),
   - a `Loop` CR in the shape of
     `config/samples/loop-implement-missing-endpoint.yaml` (current CRD
     fields): `spec.goal` placeholder, `spec.workspace.repo/ref/
     gitCredentialSecret` placeholders, `spec.verify` (preset `go`,
     acceptanceChecks placeholder, `tmpSizeLimit` 4Gi — the A0.2 step 4
     lesson), `spec.agent` (`endpointSecretRef`/`modelEndpoint`/`model`
     placeholders, `tmpSizeLimit` 4Gi), `spec.loop.maxSteps` set (default 25)
     and `maxIterations` set (the token budget guardrail).
   A header comment names the guardrails each object implements and points to
   `docs/DOGFOOD.md`.

## Out of scope

- The live-cluster run itself (the A0.1 follow-up task; the owner opts each
  goal in — a human decision at that time).
- Applying anything to the live cluster (the verification here is dry-runs;
  the GitOps apply is the follow-up run's step).
- Operator code changes, CRD changes, and homelab-repo changes (the aw Loop
  templates' defaults — `tmpSizeLimit` 4Gi — already landed per A0.2 step 4;
  nothing else is owed from this task).
- CNCF (A3).

## Acceptance criteria

1. `docs/DOGFOOD.md` exists and covers, with the exact commands/names the
   team uses: the kind-ref path, the live-cluster path with all six A0.1
   guardrails (dedicated namespace; quota + limits; egress + secret scoping;
   the CNI fence; the owner gate per goal; snapshot + rollback), the
   capture convention (`.samples/dogfood-<slug>-<TS>/`, `# sha:` header), and
   the defect-intake path into `docs/ADOPTION-DEFECTS.md`.
2. `config/samples/dogfood-homelab.yaml` contains the Namespace,
   ResourceQuota, NetworkPolicy and Loop, parameterised on the run namespace
   with placeholders documented, and the Loop CR uses only fields of the
   current CRD (same shape as the existing samples).
3. Every manifest in the sample passes `kubectl apply --dry-run=server`
   against a cluster with the current CRDs (kind-ref if its operator is at
   `0c2f172` or newer — the builder records the SHA — otherwise a throwaway
   kind cluster from the main-build install.yaml per
   `docs/specs/main-build-images-ghcr.md`); the cluster, SHA, commands and
   outputs are recorded in the PR.
4. The NetworkPolicy is shown to implement the fence: the rendered manifest
   denies egress from the run namespace to owner workloads and allows only
   the model endpoint / git host / registries, with a negative control (a
   sample line that would allow owner workloads is absent / rejected).
5. `make lint` is green; the sample and the doc are committed under
   `config/samples/` and `docs/` respectively.

## Prerequisites

- None for the docs; AC3's dry-run cluster is kind-ref (current operator) or
  the throwaway-kind path (needs the main-build images,
  `docs/specs/main-build-images-ghcr.md`).

## Verification

Per R49 I226(e): every generated manifest dry-run against the real CRD,
outputs pasted in the PR. The fence is proven by the rendered policy (AC4),
not asserted. No live-cluster apply in this task.
