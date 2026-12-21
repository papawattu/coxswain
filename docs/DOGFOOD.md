# Dogfood: running a real-repo goal through Coxswain

The dogfood is the adoption harness (Phase 9 A0): point Coxswain at a *real*
owner-repo goal (not a planted sample), run it to a PR draft, capture the
whole run as evidence, and file every defect. Two cluster paths:

- **§1 — the kind-ref path** (the proven A0 path, the default target).
- **§2 — the live-cluster path (A0.1)** (the homelab cluster, owner-gated
  per goal, six guardrails).
- **§3 — capture + defect intake** (both paths).

The guardrailed manifest bundle for a live-cluster run is
`config/samples/dogfood-homelab.yaml` (parameterised on the run namespace;
placeholders documented in its header).

Conventions used throughout:

- **TS** — a UTC timestamp slug, `YYYYMMDD-HHMMSS` (e.g.
  `20261218-120000`, lowercase + hyphen: it is a DNS label, so it may
  name the run namespace directly); it also names the capture dir.
- **The owner gate** — kind-ref is the default target and needs no opt-in;
  the live cluster is per-goal and needs the owner's explicit opt-in
  (guardrail 5). The PO stands in for the owner at plan-approval gates
  (the A0 goal-1 pattern).

## 1. The kind-ref path (the default)

The proven A0 environment. No owner opt-in (guardrail 5 applies to live
runs only), but the run still gets a dedicated namespace and the same
capture/defect discipline.

**The cluster.** `kind-ref` (b1: Calico + KubeArmor BPF enforcer, 3-node),
on the devbox; `kubectl --context kind-ref`. The operator runs there as a
build of `main` (the team keeps it restored to `main` after any mutation
run — I76; a branch build left deployed is a defect, the T-104 P1 class).

**The operator image.** Pin the current `main` build from the devops
record (`docs/specs/main-build-images-ghcr.md`: the recorded main-build tag
on ghcr, e.g. `main-<sha>`, with the controller digest). Install per
`docs/QUICKSTART.md` §2 at that tag; the tag + SHA go in the capture
README. If the operator on kind-ref is OLDER than the code the run needs,
redeploy the pinned build and say so in the capture — a QUICKSTART command
that fails is an A2 input. If the pinned ghcr build does not exist yet
(T-109 pending), follow the T-110/AC3 pattern instead: a throwaway kind
cluster from a locally rendered `install.yaml` at the recorded main SHA
(`make build-installer` + `kind load`), with the deviation recorded.

**The model.** The lab vLLM endpoint `192.168.1.20:8000`, model
`qwen3.8-27b` (the LAN vLLM load balancer over pi6/pi8/pve7). The run
starts only when the endpoint answers:

```console
$ kubectl --context kind-ref -n <run-ns> run probe --rm -it --image=busybox --restart=Never -- sh -c 'wget -qO- --timeout=5 http://192.168.1.20:8000/v1/models && echo MODEL_UP || echo MODEL_DOWN'
```

record the model + endpoint in the README.

**The repo + token.** `hack/github-secret.sh` (D55) builds the git
credential Secret from `~/.config/coxswain/github-token` (owner-held,
never committed). For a real-repo goal the token is a **fine-grained PAT
scoped to that repo only** (contents R/W, pull requests R/W — the
todo-app PAT shape); a run that needed more scope is a defect signal, not
an adjustment. Create the Secret in the run namespace before the Loop:

```console
$ hack/github-secret.sh --secret github-cred --namespace <run-ns>
```

**The Loop.** A dedicated namespace per run (`dogfood-<goal>-<TS>`), then
the Loop CR (QUICKSTART §4 shape; the sample
`config/samples/loop-implement-missing-endpoint.yaml` is the reference
for field names). The checks block declares the goal's own test command
plus a smoke check — not coxswain's lint.

```console
$ kubectl --context kind-ref apply -f <the-loop-crd>.yaml
$ kubectl --context kind-ref -n <run-ns> get loop -w
$ kubectl --context kind-ref -n <run-ns> describe loop <loop>   # conditions
$ kubectl cox plan <loop>                                          # the plan
```

**The plan-approval gate.** The builder presents the plan attempt to the
PO **before approval**; the plan text, the approval, the approver and the
timestamp go in the capture README. A plan that is silently incomplete is
a P1 (T-29 history — the marker must be checked).

**Stop + cleanup (guardrail 6, applied to kind-ref).** On completion (or
owner stop) delete the run namespace and verify no orphaned resources
remain (pods, PVCs, Secrets):

```console
$ kubectl --context kind-ref -n <run-ns> get all,pvc,secret
$ kubectl --context kind-ref delete ns <run-ns>
```

The operator on kind-ref is left at a build of `main`, said in the
report.

## 2. The live-cluster path (A0.1, owner-gated)

The homelab cluster (the owner's cluster at `.21`) is reached **through
the `papawattu/homelab` GitOps repo — not a standing direct kubectl
session**. The operator there is the GitOps-installed build; a run records
that operator's SHA in the capture, and needing a NEWER operator is a
homelab upgrade decision (the A0.2 step-3 precedent: `homelab#173`), not
part of the run.

**The owner gate (guardrail 5) — first, always.** The owner explicitly
opts EACH live-cluster goal in (a `Loop` with the `target: homelab` note
— the label in the sample). No auto-targeting of the live cluster;
kind-ref is the default, the live cluster is per-goal. A goal the owner
has not opted in runs on kind-ref, full stop.

### The six guardrails (all required before any live-cluster run)

1. **Dedicated namespace.** One namespace per run, `dogfood-<goal>-<TS>`.
   The Loop, its pods, its PVC and its Secrets live there and nowhere
   else (the sample's `Namespace`).

2. **Resource caps.** The namespace `ResourceQuota` (the sample) sized to
   ONE Loop + its verify Job — pods, CPU, memory, PVC count/storage
   (no count.* Secret/ConfigMap keys: some API servers reject them,
   see the sample) — plus the Loop's own caps: `spec.agent` /
   verify `tmpSizeLimit: 4Gi` (the A0.2 step-4 probe sizes, T-20/T-26)
   and `spec.workspace.sizeLimit` for a compile-sized workspace (T-68).
   The quota is sized to the goal, never to the cluster; a goal that
   needs more raises the quota in its run plan (recorded in the capture).
   The caps protect the owner workloads the run shares the box with
   (vLLM on the 5090, ComfyUI, the operator itself).

3. **Egress + secret scoping.** The run's egress proxy (J5b) and the
   GitHub token Secret are scoped to the run namespace: the PAT's repo
   access is limited to the goal's repo (fine-grained, contents + PRs
   R/W), and egress is limited to the domains the goal needs (the model
   endpoint, the git host, the registries — the sample's egress rules).
   No run gets cluster-wide or cross-namespace access.

4. **NetworkPolicy / CNI fence (the I265 rule, applied to the live
   cluster).** The sample's `dogfood-fence` policy: `podSelector: {}` +
   `policyTypes: [Ingress, Egress]` with **no ingress rules** and egress
   only to DNS, the model endpoint (single-host CIDR, model port only),
   the git host, and the image registries. Everything else — owner
   workloads, other namespaces' services — is denied by the default.
   The operator's per-Loop egress proxy already narrows the agent pod
   (ADR-0007/0008); this is the NAMESPACE-level fence around the whole
   run, so a per-Loop policy defect cannot reach owner workloads either.
   **The fence is shown, not asserted** (T-110 AC4): the rendered egress
   section is pasted into the capture/PR with the negative control — the
   rules that WOULD allow owner workloads (an owner-CIDR beyond the
   single model host, a `namespaceSelector`/`serviceSelector` peer into
   another namespace, a catch-all `0.0.0.0/0`) are absent, proven by a
   grep with a positive control (the same pattern matching a known
   allow line).

5. **Owner gate per goal.** As above: the opt-in is recorded (the
   `target: homelab` label + the owner's decision in the capture README),
   one goal at a time, no batch opt-in.

6. **Snapshot + rollback.** Before the run, note the namespace's state
   (there should be none — it is fresh; a pre-existing namespace is a
   defect). After the run, delete the namespace; the Loop's finalizer
   cleans its pods/PVC. A failed run that leaves orphaned resources is a
   defect (A1 intake).

### The run (homelab GitOps path)

1. **Opt in (guardrail 5).** The owner approves the goal; the run
   namespace name `dogfood-<goal>-<TS>` is fixed.
2. **Provision.** Render `config/samples/dogfood-homelab.yaml` with the
   placeholders filled (`<RUN-NAMESPACE>`, `<MODEL-CIDR>`/`<MODEL-PORT>`,
   `<GIT-CIDR>`, `<REGISTRY-CIDR>`, the goal name/repo/ref, the checks,
   the model endpoint + model — the Secret names `github-cred` and
   `model-endpoint-key` are fixed in the sample). The recorded operator
   SHA comes from the live deployment FIRST. Dry-run
   the rendered manifest (`kubectl apply --dry-run=server`, the namespace
   present) — a manifest the live CRD rejects is filed, not hand-patched
   at apply time (I90). Then the apply order the sample header gives
   (single apply fails on the not-yet-Active namespace: apply the file,
   `kubectl wait ns <run-ns> --for=condition=Active`, re-apply the file —
   idempotent). Create the per-run `github-cred` Secret (guardrail 3)
   after the namespace is Active.
3. **Run.** Apply the Loop (or push it through the same GitOps commit);
   watch with the §1 commands against the homelab kubeconfig (a
   short-lived session for the run, closed afterwards — no standing
   session).
4. **Capture.** §3, plus the operator SHA and the GitOps commit.
5. **Roll back (guardrail 6).** Delete the run namespace via GitOps
   (remove the manifest); verify no orphaned resources remain (the
   `kubectl get` sweep in §1, against the homelab cluster).
6. **File defects.** §3.3.

## 3. Capture + defect intake

### 3.1 The capture dir

One dir per run, in the coxswain repo's `.samples/` (never committed —
`.samples/` is an evidence dir, the I68 rule):

```
.samples/dogfood-<slug>-<TS>/
├── README.txt        # the run card (below)
├── loop.yaml         # the Loop as applied
├── plan-attempt*.md  # each plan attempt (the PO-gated text)
├── loop-final.yaml   # kubectl get loop <loop> -o yaml at end
├── events-final.txt  # kubectl get events -n <run-ns> --sort-by=.lastTimestamp
├── agent-log-*.txt   # the agent's run log (per attempt)
└── pr-*.md           # the delivered PR body (or the draft state)
```

`<slug>` is the goal slug (`todo`, `fix-<x>`, …); `<TS>` is the run's TS.
Every captured file **opens with a `# sha: <commit>` header** (R42 I168):
the coxswain commit the run's operator build came from (the kind-ref
build or the homelab GitOps SHA — the two are the same only when the
cluster runs `main`); a capture that cannot carry the sha says so in a
labelled `# NOTE` header.

The agent's run log must be **teed while the run is alive** (T-113, run
20261218-123228: the log was never teed and the run namespace cleanup
made it unrecoverable — DOGFOOD.md §3.1's agent-log item then had no
capture and only a gap note): `kubectl logs -f <runner-pod>` (or the
sandbox pod) into `agent-log-<attempt>.txt` during the run, not from a
post-hoc `kubectl logs` after the namespace is gone. Namespace cleanup
for a finished run deletes every pod log with it.

### 3.2 The run card (`README.txt`)

Goal (verbatim), the target (kind-ref / homelab + the owner-gate record
for live runs), the model + endpoint, the operator tag/SHA, the harness
(the reference runner, or which agent), the token scope (repo +
permissions — never the token itself, the I84/A6 rule: no Secret data in
evidence), the outcome (Succeeded / Failed + the failing output), the
defects found (IDs or "none"), and any QUICKSTART deviations (A2
consumes them; a deviation is data, not embarrassment).

### 3.3 Defect intake (A1)

Every defect found goes into `docs/ADOPTION-DEFECTS.md` with the A1
template — one section per run, each defect with:

```markdown
### T-<n> — <one-line title>

- **Symptom:** <what the run showed, with the evidence file>
- **Root cause:** <the verified cause — I76/R25 I84: a root cause is
  stated only when a log/repro shows it; otherwise "unknown, the
  observation is X">
- **Slice:** T-<n> (the fix task, or "not filed — decision first")
- **Proposed fix:** <the fix, as filed>
- **Status:** open | fixed (<PR>, <sha>) | wontfix (<reason>)
```

**P1 defects are filed immediately and block the next dogfood run until
the slice is merged** (a P1 is: the Loop stuck with no visible reason, a
wrong plan approved at the gate, a security bypass — e.g. the fence
allowing owner workloads). Non-blocking defects queue normally. A root
cause the run could not verify is filed with the observation and
"cause unknown" — never a confident guess (I76).
