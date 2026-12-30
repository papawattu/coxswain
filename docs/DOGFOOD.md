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

**The run.** Follow §1.1, then:

```console
$ kubectl --context kind-ref -n <run-ns> get loop -w
$ kubectl --context kind-ref -n <run-ns> describe loop <goal>   # conditions
```

**The plan-approval gate.** The sample sets `spec.approval.mode: Manual`, so
the Loop stops at `AwaitingApproval` once it has a plan. The CRD default is
`Auto`. Auto skips the owner's approval: the agent starts to change code
without anyone reading the plan. Don't use it for a dogfood run.

```console
$ kubectl cox --context kind-ref -n <run-ns> plan <goal>       # read the plan
$ kubectl cox --context kind-ref -n <run-ns> approve <goal>    # after the PO accepts it
```

The builder presents the plan attempt to the PO **before approval**; the plan
text, the approval, the approver and the timestamp go in the capture README. A
plan that is silently incomplete is a P1 (T-29 history — the marker must be
checked). After the approval the Loop moves to `Implementing`.

**Stop + cleanup (guardrail 6, applied to kind-ref).** On completion (or
owner stop) delete the run namespace and verify no orphaned resources
remain (pods, PVCs, Secrets):

```console
$ kubectl --context kind-ref -n <run-ns> get all,pvc,secret
$ kubectl --context kind-ref delete ns <run-ns>
```

If the Loop opened no PR (no `Delivered` condition, or `DeliveryFailed`),
the verified commit lives only on the workspace volume: save it BEFORE
deleting the namespace (copy it out of the sandbox pod, or snapshot it).
`kubectl delete ns` destroys the workspace (T-199).

The operator on kind-ref is left at a build of `main`, said in the
report.

### 1.1 Set up the run (both paths)

Do these steps in order. The commands show `--context kind-ref`; on the
homelab, use its context (§2). `<run-ns>` is `dogfood-<goal>-<TS>`.

**Step 1. Check that KubeArmor runs on every node a sandbox can use.** Those
are the nodes with the label `kubearmor.io/enforcer=bpf`. If the operator runs
with `--loop-node-selector`, only the labelled nodes that match it count.

```console
$ kubectl --context kind-ref get nodes -l kubearmor.io/enforcer=bpf -o name
$ kubectl --context kind-ref -n kubearmor get pods -l kubearmor-app=kubearmor \
    -o custom-columns='NODE:.spec.nodeName,READY:.status.containerStatuses[0].ready'
```

Every node in the first list must be in the second with `true`. If one is
missing, the operator holds every sandbox with `PolicyEnforced=False`, reason
`NodeNotEnforcing`. The usual cause is the control-plane node's taint.

**On the homelab, only run the check.** If a node is missing, stop. The
toleration goes through the `papawattu/homelab` GitOps repo, with the owner's
approval, when no Loop runs in any namespace of that cluster.

**On kind-ref**, this toleration fixes it:

```console
$ kubectl --context kind-ref -n kubearmor get ds    # the DaemonSet's name
$ kubectl --context kind-ref -n kubearmor patch ds <name> --type merge -p \
    '{"spec":{"template":{"spec":{"tolerations":[{"key":"node-role.kubernetes.io/control-plane","operator":"Exists","effect":"NoSchedule"}]}}}}'
```

The patch replaces any tolerations the DaemonSet has, so add those to the list.
It also restarts the KubeArmor agents. **Never do that while a Loop runs**: it
can lock up a node until the host reboots (`docs/QUICKSTART.md`, "Known
limitations"). Run the check again afterwards, and record the patch in the
capture.

**Step 2. Create the namespace, and check the model.** The lab model is
`qwen4-35b-a3b-pool` at `192.168.1.20:8000` (the LAN vLLM load balancer over
pi6/pi8/pve7). Run the probe now. After step 5 the quota rejects a pod that
declares no CPU or memory.

```console
$ kubectl --context kind-ref create namespace <run-ns>
$ kubectl --context kind-ref annotate namespace <run-ns> kubearmor-visibility=process,file,network
$ kubectl --context kind-ref -n <run-ns> run probe --rm -it --image=busybox --restart=Never -- sh -c 'wget -qO- --timeout=5 http://192.168.1.20:8000/v1/models && echo MODEL_UP || echo MODEL_DOWN'
```

The annotation turns KubeArmor visibility on for this namespace. Without it
learn mode records little or nothing, and the count of blocked actions is too
low. The sample sets it too.

Go on only if it prints `MODEL_UP`. Record the model and endpoint in the README.

**Step 3. Create the two Secrets the Loop names, and label them.**
`hack/github-secret.sh` (D55) builds the git Secret from
`~/.config/coxswain/github-token` (owner-held, never committed); set
`COXSWAIN_GITHUB_TOKEN_FILE` to use another file. For a real-repo goal the token
is a **fine-grained PAT scoped to that repo only** (contents R/W, pull requests
R/W — the todo-app PAT shape); a run that needed more scope is a defect signal,
not an adjustment. The script uses kubectl's current context. Give it a
kubeconfig of its own, because changing the shared one affects everyone on the
machine.

```console
$ kc=$(mktemp)    # readable by you only; delete it after the run
$ kubectl config view --minify --flatten --context kind-ref > "$kc"
$ KUBECONFIG="$kc" hack/github-secret.sh <run-ns> github-cred
$ kubectl --context kind-ref -n <run-ns> create secret generic model-endpoint-key \
    --from-literal=model-key=<the model API key>
$ kubectl --context kind-ref -n <run-ns> label secret github-cred model-endpoint-key coxswain.io/usable=true
```

The lab model checks no key, but the Secret must exist: any value works. A
Secret without the label holds the Loop with `SecretsUsable=False`, reason
`SecretNotOptedIn`.

**Step 4. Render the sample.** Copy `config/samples/dogfood-homelab.yaml` and
fill every `<...>` placeholder, the goal, the repo and the ref.

- The fence has no rules to fill (T-218): `dogfood-fence` is deny-all
  (`podSelector: {}`, no ingress rules, no egress rules). What the Loop's
  pods may reach — the git host, the registries, the model — is carried
  by the operator's per-Loop policies and proxies, not by the fence. Do
  not add allow rules to the fence: policies are additive, so a fence
  rule only widens what the operator's policies allow (§2, guardrail 4).
- On kind-ref, remove the `target: homelab` label.
- The sample sets `spec.delivery: mode: PullRequest, draft: true` (T-199):
  the Loop delivers the verified commit as a draft PR. The CRD default is
  `None` — with `None` the Loop Succeeds, opens no PR, and the verified
  commit survives only on the workspace volume the cleanup deletes. Keep
  it.
- The checks are the goal's own test command and a smoke check, not coxswain's
  lint. Each check is ONE command: a `||` chain can hide a failed test,
  and a tool the verify image lacks turns a test failure into a confusing
  exit 127 (T-199).
- The sample's RoleBinding lets the operator read this namespace's Secrets. It
  names the ClusterRole that `install.yaml` creates. This command must find it:

  ```console
  $ kubectl --context kind-ref get clusterrole coxswain-coxswain-secret-reader
  ```

  A Helm install names it `coxswain-secret-reader`; change `roleRef.name` to that.
- Choose `spec.verify.preset`, and record the choice in the run card:

  | The goal | Preset | What it does |
  |---|---|---|
  | leaves tests, `go.mod` and `go.sum` alone | `go` (the sample) | The Loop fails with `TamperedVerify` if the agent adds or changes `*_test.go`, `testdata/`, `go.mod` or `go.sum` |
  | must add or change any of those | `none` | Nothing protects those paths, and the Go canary doesn't run |

  With `none` you lose two safeguards. The agent can weaken a test to make it
  pass, and no canary checks that the tests can fail. Read the tests in the PR
  yourself. Paths you list in `spec.verify.protectedPaths` stay protected.

**Step 5. Dry-run the file, then apply it.**

```console
$ kubectl --context kind-ref apply --dry-run=server -f <rendered>.yaml
$ kubectl --context kind-ref apply -f <rendered>.yaml
```

A manifest the CRD rejects is filed as a defect, not patched by hand (I90).
kubectl warns that the namespace lacks the `last-applied-configuration`
annotation, because step 2 created it. That is harmless.

**Checkpoints.** A checkpoint is a volume snapshot, so it needs a
`VolumeSnapshotClass` for the workspace volume's storage driver. Local-path
storage, which kind-ref uses, has none. There the run has **no checkpoints**:
the Loop shows `CheckpointsAvailable=False` and carries on, and you can't roll
back or fork from an iteration. The workspace volume still survives a sandbox
restart. Don't set `spec.checkpoints: Required` there: the Loop would fail at
the start.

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
   `policyTypes: [Ingress, Egress]` with **no rules at all** — a
   deny-all fence. Every pod in the namespace that no operator policy
   selects has no ingress and no egress: a stray or leftover pod reaches
   nothing, owner workloads included.
   The fence has NO allow rules, and that is the fix (T-218).
   NetworkPolicies are additive — a connection is allowed when ONE
   policy that selects the pod allows it — so a fence rule cannot narrow
   what the operator's per-Loop policies allow; it can only widen it.
   The fence's old shape (egress allow rules for DNS, the model, the git
   host and the registries) gave the agent and verify pods direct paths
   past the operator's proxies and DNS forwarder: measured on
   kind-katest with v0.3.11 code (qa, `.samples/t218/RESULT.md`), the
   agent and the verify check reached github.com:443, the cluster DNS
   and 1.1.1.1, 3 of 3, while every Loop still reported Succeeded. With
   the deny-all fence they reach nothing. What a Loop's pods may reach
   is the operator's job: the per-Loop policies, the egress proxy
   (ADR-0007/0008) and the DNS forwarder (T-204). The fence is the
   namespace-level backstop for pods WITHOUT an operator policy.
   **The fence is shown, not asserted**: the rendered policy is pasted
   into the capture/PR, and the check is that its `ingress` and `egress`
   sections are empty — a fence with allow rules is the defect, not the
   guardrail (the sample spec pins this shape: T-218).

5. **Owner gate per goal.** As above: the opt-in is recorded (the
   `target: homelab` label + the owner's decision in the capture README),
   one goal at a time, no batch opt-in. The owner also approves the plan:
   the sample sets `spec.approval.mode: Manual` (§1, "The plan-approval
   gate").

6. **Snapshot + rollback.** Before the run, note the namespace's state
   (there should be none — it is fresh; a pre-existing namespace is a
   defect). After the run, delete the namespace; the Loop's finalizer
   cleans its pods/PVC. This is a rollback of the namespace, not of the
   Loop's work: that needs checkpoints (§1.1). A failed run that leaves
   orphaned resources is a defect (A1 intake).

### The run (homelab GitOps path)

1. **Opt in (guardrail 5).** The owner approves the goal; the run
   namespace name `dogfood-<goal>-<TS>` is fixed.
2. **Provision.** Record the operator SHA from the live deployment first.
   Then follow §1.1 against the homelab: the check in step 1 (**not** its
   patch), steps 2 to 4, and the dry run in step 5. Use a short-lived kubectl session for the run and close it
   afterwards. The Secrets are created in that session and never committed.
3. **Run.** Apply the rendered file, or push it through the GitOps repo. Watch
   it, and approve the plan, with the commands in §1.
4. **Capture.** §3, plus the operator SHA and the GitOps commit.
5. **Roll back (guardrail 6).** Delete the run namespace. If you pushed the
   file through the GitOps repo, remove the manifest there. If you applied it
   directly, run `kubectl --context <homelab> delete namespace <run-ns>`. Then
   verify that no orphaned resources remain (the `kubectl get` sweep in §1,
   against the homelab cluster).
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
for a finished run deletes every pod log with it. Start before the plan is
ready: the operator deletes the sandbox pod, and its log, while the Loop
waits at `AwaitingApproval`. Start again after the approval.

### 3.2 The run card (`README.txt`)

Goal (verbatim), the target (kind-ref / homelab + the owner-gate record
for live runs), the model + endpoint, the operator tag/SHA, the harness
(the reference runner, or which agent), the token scope (repo +
permissions — never the token itself, the I84/A6 rule: no Secret data in
evidence), the verify preset and why (§1.1 step 4), the outcome
(Succeeded / Failed + the failing output), the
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
