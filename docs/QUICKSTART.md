# QUICKSTART

Get a Loop running end-to-end on a cluster: install agent-sandbox and
KubeArmor, install the operator from a release's `install.yaml`, create the
GitHub token Secret, run a first Loop, and read the result with `kubectl cox`.

The alpha ships `dist/install.yaml` (D54: ghcr.io + install.yaml; a Helm chart
is Phase 7 work). A `v*` release tag publishes the public images and the
`install.yaml` that points at them.

When something is not working, start with `docs/TROUBLESHOOTING.md` — the
symptoms alpha users have hit (ModelUnavailable, fresh-kind DNS, the
configmaps RBAC wedge, kubectl debug denials, NetworkEnforced, the #124
Implementing stall, `SecretsUsable=False`), each with its documented cause and
fix. `ModelConfigValid=False reason=NoModelEndpoint` is in the condition table
in `docs/OPERATOR.md`. If a hand edit of `loops/status` is rejected, that is
the status admission policy (§6), not a fault.

## 1. Prerequisites

Coxswain needs three things on the cluster. Dev/CI pins **k8s 1.34**
(`kindest/node:v1.34.0`; `KIND_NODE_IMAGE` in the Makefile) — a cluster that
runs the alpha is expected to be at least that. The production floor is
expected to be higher than the dev pin (see `docs/PLAN.md` for the tracked
requirement), so use a recent stable Kubernetes.

### A Kubernetes cluster

You need a reachable cluster (kubectl in `~/.kube/config` pointing at it).
For local dev the Makefile creates one: `make kind-up` (kind 1.34,
agent-sandbox, KubeArmor), so the next two subsections are already done.

**Tools for the kind path** (Linux, amd64): `git`, `make`, `curl`, Docker
with the buildx plugin (`docker buildx version` must work),
[kind](https://kind.sigs.k8s.io/) v0.30.0, `kubectl` v1.34 and Go 1.26 or
later. Go builds the `kubectl cox` CLI (§5).

**The kind path, in order.** `make kind-up`, `hack/github-secret.sh` and
`config/samples/` all live in the repo, so get it at the release tag first
(`<release tag>` is the tag whose `install.yaml` you use in §2; the example
is `v0.3.11`):

1. Get the repo at the release tag:
   ```sh
   git clone https://github.com/papawattu/coxswain.git && cd coxswain
   git checkout v0.3.11       # your <release tag>
   ```
2. Create the cluster. `KIND_CLUSTER` is its name; `make kind-up` also makes it
   the current `kubectl` context:
   ```sh
   export KIND_CLUSTER=coxswain-quickstart
   make kind-up
   ```
3. Install the operator (§2).
4. Patch in `--allow-unenforced-network` (the end of this section, "To add the
   network escape hatch"). kind's default CNI does not enforce NetworkPolicy,
   so without it every Loop is held Suspended. Do it after step 3: it patches
   the Deployment that §2 creates.
5. Create the namespace and the Secrets, enable the namespace and opt the
   Secrets in (§3).
6. Apply the Loop (§4).

### agent-sandbox

The operator runs each Loop in an isolated agent-sandbox workspace. Install
the v1.0.4 release manifest (the controller image
`registry.k8s.io/agent-sandbox/agent-sandbox-controller:v1.0.4`; the source
`k8s/controller.yaml` is a `ko://` placeholder, so use the **release**
manifest, not the source one):

```sh
kubectl apply -f https://github.com/kubernetes-sigs/agent-sandbox/releases/download/v1.0.4/sandbox.yaml
kubectl rollout status deploy/agent-sandbox-controller -n agent-sandbox-system
```

### KubeArmor (BPF-LSM for the policy gate) — REQUIRED

**KubeArmor with BPF-LSM is required for the alpha** (D57: the alpha ships
KubeArmor-only). The operator enforces egress with KubeArmor
`KubeArmorPolicy` objects (the A1 policy gate, ADR-0007): without KubeArmor
the `PolicyEnforced` gate cannot be enforced and the alpha is not running
as designed. The tool proxy's `matchDNSQueries` fence (the inner egress
fence that restricts the proxy's DNS to the upstream host + platform DNS)
needs **BPF-LSM active** (the `SOCKET_SENDMSG` hook). On a cluster without
BPF-LSM the fence is **not enforced** and the only thing keeping the tool
proxy on the configured upstream is the proxy's own code (it dials the fixed
upstream host only) — an accepted limitation (D50, R23 I64; see
`docs/adr/0008-tool-proxies.md`). For a fully fenced run, use a node/kernel
with BPF-LSM enabled (the dev cluster installs KubeArmor v1.7.5 via the
pinned `karmor` CLI; `make kind-up` does this for kind).

### Network gate (D38)

The alpha enforces the agent's egress at two layers. The KubeArmor policy
gate (above) is the alpha's enforcement layer. The **network gate (D38)** is
a second, network-layer gate: it needs a CNI that **enforces NetworkPolicy**
(e.g. Calico; the tested profile is the `coxswain-calico` cluster from
`test/e2e/d38-cni-e2e.sh` — kindnet is disabled and Calico polices the agent's
allowlist NetworkPolicy against real endpoints). On a CNI that does **not**
enforce NetworkPolicy (kind's default `kindnet` included), the network gate
cannot be satisfied.

The released `install.yaml` is **fail-closed** on this gate. On a CNI that
doesn't enforce NetworkPolicy, Loops are **held Suspended** with the
`NetworkEnforced` condition `False` (reason `CNIUnenforced` — "the CNI does
not police pod -> host-network egress; sandbox held Suspended",
`internal/controller/loop_controller.go:1008`). The operator probes the CNI
with a self-test pod + NetworkPolicy in the `coxswain-cni-probe` namespace
(`cmd/main.go`, `--cni-probe-*` flags) and re-gates every Loop when the result
changes. Until the first probe result, the condition is `Unknown` and a
sandbox that does not exist yet is held Suspended (fail-closed from startup,
not just from the first probe failure). A sandbox that already runs with
`NetworkEnforced=True` recorded keeps running until that result (D142: an
operator restart does not stop running agents); the first result then
re-gates every Loop.

**To run anyway on a non-enforcing CNI** (dev/kind only — never in
production), add `--allow-unenforced-network` to the manager's args. This is
a **dev escape hatch** (D38), separate from `--allow-unenforced` (the eBPF
policy gate). Loops run with `NetworkEnforced=False` reason
`EnforcementDisabled` and the operator's own condition message:

> "--allow-unenforced-network is set: the Loop runs but the CNI does NOT
> police pod -> host-network egress (dev escape hatch)"
> (`cniNetworkStatus` in `internal/controller/loop_controller.go`)

What that gives up, plainly: **the CNI does not police pod → host-network
egress.** The agent can still reach any host-network target the NetworkPolicy
would have blocked; the only egress control left on that path is the proxy's
own code (it dials the fixed upstream host only) — the same accepted
limitation as the D50 DNS-fence note (see `docs/adr/0008-tool-proxies.md`,
"Limitation: DNS fence unenforced on clusters without BPF-LSM (D50, I64)").

Do **not** use `--allow-unenforced` to work around the network gate: that
flag disables the KubeArmor **policy** gate (the A1 enforcement), not the
network gate. The two flags are independent (`cmd/main.go:93-104`).

To add the network escape hatch to a deployed manager, patch the Deployment's
args. **Run this after §2** (it patches the `coxswain-controller-manager`
Deployment, which §2 creates; on the kind path it is step 4). The base manifest carries `--leader-elect` and
`--health-probe-bind-address=:8081` as the manager's args, so this appends:

```sh
kubectl -n coxswain-system patch deploy coxswain-controller-manager --type=json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--allow-unenforced-network"}]'
kubectl -n coxswain-system rollout status deploy/coxswain-controller-manager
```

## 2. Install the operator

Fetch the release's `install.yaml` and apply it. It installs the controller
into the `coxswain-system` namespace (the manifest is namespaced + prefixed
`coxswain-`). From a release tag (pin it; v0.3.11 is the latest release as of 2026-12-29; [QUICKSTART-PROOF.md](QUICKSTART-PROOF.md) is a run with v0.3.10; newer tags are at https://github.com/papawattu/coxswain/releases):

```sh
curl -sfL "https://github.com/papawattu/coxswain/releases/download/v0.3.11/install.yaml" \
  -o install.yaml
kubectl apply -f install.yaml
kubectl rollout status deploy/coxswain-controller-manager -n coxswain-system
```

(From a local checkout, the same file is built with
`make build-installer IMG=ghcr.io/papawattu/coxswain-controller:<tag>`, which
tags every coxswain image in `dist/install.yaml` with `<tag>` — see
`hack/build-installer.sh`.)

`install.yaml` also includes the operator's CNI self-test probe resources
(`config/cni-probe`, applied separately from the default kustomization).

The install is done when the rollout reports success and the operator pod is
Ready in `coxswain-system`.

If you pre-load the release images into kind yourself (instead of letting the
cluster pull them from GHCR), `kind load docker-image` of the multi-arch
release tag fails when only one platform was pulled, because kind imports
every platform in the manifest. Load one platform into an archive instead:

```sh
docker save --platform linux/amd64 -o img.tar <image>
kind load image-archive img.tar
```

After any load, verify the full image set on **every** node (Step 5b):
`kind load` silently leaves a set on only some nodes, and a Loop sandbox then
fails with `ErrImagePull` on the nodes missing it.

## 3. The GitHub token Secret

The deliver Job (the operator-owned Job that opens the Loop's PR) opens the
Loop's PR through the Gitea/GitHub API using a `kubernetes.io/basic-auth`
Secret named **`git-cred`** (username `x-access-token`). The token is a
fine-grained GitHub token scoped to the sandbox repo, and it must never be
printed, `cat`'d, or placed on a command line (D55). In GitHub, create a
fine-grained personal access token with Contents and Pull requests both set
to Read and write on the repo the Loop will use, then save it to `~/.config/coxswain/github-token` (mode 600).

Create the Loop's namespace first, if it does not exist yet. The rest of this
guide writes it as `<namespace>`:

```sh
kubectl create namespace <namespace>
kubectl annotate namespace <namespace> kubearmor-visibility=process,file,network
```

The annotation turns KubeArmor visibility on for this namespace. Do it before
the first Loop. Without it learn mode records little or nothing, and the count
of blocked actions (`PolicyBlocked`) is too low.

There are two ways to create the Secret:

**Option A — the helper (preferred).** Put the token in
`~/.config/coxswain/github-token` (mode `600`; the only credential a script
may read, D55), then:

```sh
# <namespace> = the namespace the Loop runs in (default: the loop's namespace)
hack/github-secret.sh <namespace>            # secret name defaults to git-cred
```

The helper reads the token from the file via `--from-file` (never the
command line) and applies the Secret itself — you do not run the kubectl
command below; it is shown so you can see what the helper does. The helper
does **not** label the Secret: do the opt-in below ("Enable the namespace and
opt the Secrets in") after it:

```sh
kubectl create secret generic git-cred -n <namespace> \
  --type=kubernetes.io/basic-auth \
  --from-literal=username=x-access-token \
  --from-file=password="$HOME/.config/coxswain/github-token" \
  --dry-run=client -o yaml | kubectl apply -f -
```

**Option B — manual `kubectl`** (if you already have the token in a file):

```sh
kubectl create secret generic git-cred -n <namespace> \
  --type=kubernetes.io/basic-auth \
  --from-literal=username=x-access-token \
  --from-file=password=<path-to-token-file> \
  --dry-run=client -o yaml | kubectl apply -f -
```

Create the Secret in **every namespace** where a Loop may run (the deliver Job
reads it from the Loop's namespace). If `spec.workspace.gitCredentialSecret`
points at a missing Secret (or is left empty), the deliver Job fails and the
Loop's PR is not opened. With the field left empty the git push is attempted
unauthenticated and the PR create call has no API auth; with a Secret name
that does not exist the credential is mounted as a Secret **volume** (not an
env), so the deliver pod is stuck in `ContainerCreating` with `FailedMount`
events (kubelet: `secret "…" not found`) until the Job's deadline. Either way
the failure is recorded on the Loop as `Delivered=False` reason
`DeliveryFailed` (the operator's deliver read-back, `ensureDeliverReadback`
in `internal/controller/loop_deliver_job.go`), and the supported way back is
the `coxswain.io/redeliver` annotation.

### Enable the namespace and opt the Secrets in (required)

A Loop that names a Secret is **held** until two things are true (D76/D102;
`docs/OPERATOR.md`, "Secret opt-in"): the Loop's namespace has a `RoleBinding`
to the operator's `coxswain-secret-reader` ClusterRole, and each Secret the
Loop names carries the label `coxswain.io/usable=true`. `install.yaml` ships
the ClusterRole but no RoleBinding, and `hack/github-secret.sh` does not set
the label, so do both once per namespace. For an `install.yaml` install the
ClusterRole is named `coxswain-coxswain-secret-reader` (the kustomize
`namePrefix` doubles the prefix; a Helm install names it
`coxswain-secret-reader`):

```sh
kubectl -n <namespace> create rolebinding coxswain-secret-reader \
  --clusterrole=coxswain-coxswain-secret-reader \
  --serviceaccount=coxswain-system:coxswain-controller-manager
kubectl -n <namespace> label secret git-cred coxswain.io/usable=true
```

§4 creates a second Secret (the model key); label it the same way
(`kubectl -n <namespace> label secret model-creds coxswain.io/usable=true`).

If you skip this, `kubectl get loop <name> -o yaml` shows
`SecretsUsable=False` and the Loop makes no sandbox:

| `SecretsUsable=False` reason | Meaning | Fix |
|---|---|---|
| `NamespaceNotEnabled` | no RoleBinding to `coxswain-secret-reader` in the Loop's namespace | the `create rolebinding` command above |
| `SecretNotOptedIn` | a named Secret lacks `coxswain.io/usable: "true"`; the message names the Secret and the field | the `label secret` command above |

The check re-runs on every reconcile, so the Loop proceeds on its own once the
binding or label exists.

## 4. A first Loop

Apply a Loop CR (a `coxswain.wattu.com/v1alpha1` Loop). The operator
creates the agent-sandbox workspace for it, the runner plans → implements →
verifies inside the sandbox, and on success the Loop's PR is opened by the
deliver Job.

The agent needs a model endpoint. Create a Secret in the Loop's namespace
holding the model API key under the key `model-key`, and label it (§3):

```sh
kubectl -n <namespace> create secret generic model-creds \
  --from-literal=model-key=<your model API key>
kubectl -n <namespace> label secret model-creds coxswain.io/usable=true
```

Then save this as `my-loop.yaml`. **Fill the four marked values before
applying** (the lines marked `# FILL`). `workspace.repo` must be a repo your
`git-cred` token can push to. Use a new repo for this first Loop: it needs a
`main` branch with at least one commit (a README is enough) and no Go module,
because the goal below creates one. The sample in `config/samples/coxswain_v1alpha1_loop.yaml`
points at the maintainers' repo and sets no model, Secret or delivery, so
it is held `ModelConfigValid=False reason=NoModelEndpoint` and opens no PR.

```yaml
apiVersion: coxswain.wattu.com/v1alpha1
kind: Loop
metadata:
  name: loop-sample
  namespace: <namespace>              # FILL: the namespace of §3
spec:
  goal: |
    Create a Go module named fib with no external dependencies.
    Add fib.go with a function Fib(n int) int that returns the nth Fibonacci
    number (Fib(0)=0, Fib(1)=1).
    Add fib_test.go with a test that checks Fib(0)=0, Fib(1)=1, Fib(6)=8 and
    Fib(10)=55.
    Commit only go.mod, fib.go and fib_test.go.
  workspace:
    repo: "https://github.com/<you>/<your-repo>.git"   # FILL: YOUR repo, not a placeholder
    ref: "main"
    gitCredentialSecret: git-cred     # the Secret from §3
  agent:
    endpointSecretRef: model-creds    # the Secret above (key model-key)
    modelEndpoint: "<host>:<port>"    # FILL: your model server, host:port, no scheme (plain HTTP)
    model: "<model name>"             # FILL: the model name your server serves
  delivery:
    mode: PullRequest
  verify:
    preset: none                      # this Loop creates go.mod and a test (see below)
    acceptanceChecks:
      - "go test ./..."
  loop:
    maxIterations: 3
```

**Why `preset: none`.** The default preset, `go`, protects `go.mod`, `go.sum`,
`testdata` and every `*_test.go` file. A Loop that adds or changes one of them
ends as `Failed` with the reason `TamperedVerify`. This first Loop must create
`go.mod` and a test, so it turns the preset off. That also turns off the canary,
the control test that shows a failing Go test is reported. The agent then writes
the only test that judges its work. For a repo that already has tests, leave
`preset` out, so that the agent cannot change them.

```sh
kubectl apply -f my-loop.yaml
kubectl -n <namespace> wait loop/loop-sample --for=jsonpath='{.status.phase}'=Succeeded --timeout=60m
kubectl -n <namespace> get loop loop-sample
```

The wait ends only when the Loop succeeds, or after 60 minutes. A Loop that
fails does not end it. To see the phase and the conditions that explain it, run
`kubectl -n <namespace> get loop loop-sample -o yaml` in a second terminal.

`agent.endpointSecretRef` and `agent.modelEndpoint` must be set together and
are immutable, so a new endpoint means a new Loop.

**The model endpoint is plain HTTP.** `modelEndpoint` is an
OpenAI-compatible server at `host:port`; the CRD pattern
(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?:[0-9]{1,5}$`, `config/crd/bases/coxswain.wattu.com_loops.yaml:141`)
rejects a scheme, and the operator prefixes `http://` itself
(`modelEndpointValue`, `internal/controller/loop_controller.go:5970`). An
HTTPS-only hosted API cannot be named here.
`config/samples/loop-fix-failing-test.yaml` and `loop-d61-proof.yaml` show the
same fields.

What you will see, in order:

1. The operator creates a `Sandbox` (and the agent-sandbox controller starts
   the pod).
2. The runner clones the workspace, plans (`.coxswain/PLAN.md`), implements,
   and verifies the acceptance checks.
3. Each iteration is recorded in the Loop's `status.iterations` ring; on
   success the deliver Job opens the PR (using the `git-cred` Secret from
   section 3) while the Loop is held at `Verifying`; the phase becomes
   `Succeeded` only once delivery is terminal (the PR is open, or delivery
   failed).
4. If the verify keeps failing, the Loop hits its `maxIterations` budget and
   stops with the iteration history in `status` (read it back with
   `kubectl cox history <loop>`).

**Writing the acceptance checks (and AC coverage).** The declared checks
(`spec.verify.acceptanceChecks`) are the whole of verify's contract (D21,
ADR-0005): every acceptance criterion of the task is either asserted by a
declared check or explicitly declared out of verify in the task body. The PR
body the deliver Job writes is the operator's fixed template — its `Last
verify` line states the declared-check count and the fact ("the N declared
checks passed") and never maps checks to ACs. Below it, a `Verify output`
section shows what each check printed on the passing run. So if a criterion
needs evidence in the PR, have a declared check print it (a grep with a
positive control, not `grep -q`), keep it short and put the line that matters
last: only the end of a long output is kept (see "Verify output" in
[OPERATOR.md](OPERATOR.md)). Never plan on agent-written PR-body content: the
`Plan` and `Handoff` sections are the agent's word, not evidence.

**Linting in verify: the standard dogfood checks block (T-78).** A Loop on
this repository can run the project's pinned golangci-lint as declared
checks, so lint findings fail verify before delivery instead of surfacing in
post-delivery CI. Set `spec.verify.image` to the verify-go check image
(`Dockerfile.verify`: the operator's default Go verify image plus
the custom golangci-lint that `make golangci-lint` builds, and warm module and
build caches), raise the per-check scratch and memory above their defaults,
and start the task's checks block with these lines:

```yaml
spec:
  verify:
    image: <the verify-go image built by `make docker-build-verify-go`>
    tmpSizeLimit: 3Gi        # 8Gi platform default since T-91; a lint check only uses ~1.9G of /tmp
    resources:
      limits:
        memory: 3Gi          # default 2Gi; a lint run after a change peaks ~1.8G
```

The sizes are measured (T-78): each lint check seeds the image's warm build
cache (~1.4G) into its own `/tmp` and extracts the module closure (~370M)
from the image's `file://` module proxy, so it needs no network. Without
the warm build cache the scratch is no smaller (the cache regrows to the
same size) and the root lint takes ~10 minutes instead of ~1 to 4.

<!-- T-78: standard dogfood checks block -->
```checks
v=$(golangci-lint version --json | sed -n 's/.*"version":"\(v[0-9][0-9.]*\)-custom-gcl-.*/\1/p'); p=$(sed -n 's/^GOLANGCI_LINT_VERSION ?= //p' Makefile); echo "golangci-lint ${v:-?} (custom build), worktree Makefile GOLANGCI_LINT_VERSION ${p:-?}"; test -n "$p" && test "$v" = "$p"
golangci-lint run ./...
cd runner && golangci-lint run ./...
```

The first line is the drift guard: it passes only when the image's linter is
the custom (plugin) build of exactly the worktree Makefile's
`GOLANGCI_LINT_VERSION`, so a version bump without an image rebuild fails
verify. The other two are the golangci-lint part of `make lint` (the root
module and `runner/`, `Makefile:211-212`), with the worktree's own
`.golangci.yml`. Do not declare `make lint` itself: its tool recipe writes
`bin/` under the checkout, which is read-only in every check container
(F53), and it also runs a container (`standard-agent-runtime-lint`) and
`shellcheck`, neither of which a verify pod has. Those two stay out of verify;
GitHub CI's lint job runs them. The task's own checks follow these lines.

**Running the repository's own test suite in verify (T-100).** The verify-go
image also bakes the envtest control-plane binaries — `etcd`,
`kube-apiserver` and `kubectl`, K8s `1.34.0` at
`/opt/coxswain/envtest/k8s/1.34.0-linux-amd64` (setup-envtest's
`<bin-dir>/k8s/<ver>-<os>-<arch>` store layout), with
`ENV KUBEBUILDER_ASSETS` pointing at that dir — so a declared `go test ./...`
can go green even when the repository's own packages use envtest (the
`internal/controller` suite): before T-100 such a suite failed at BeforeSuite
(\"unable to start control plane\"), because a bare `go test` in a check
container has no Makefile to inject `KUBEBUILDER_ASSETS` and the base image
ships no control-plane binaries. The asset version is pinned to the
Makefile's `ENVTEST_K8S_VERSION` (a global `ARG` in `Dockerfile.verify`,
guarded by `images/verify-go/verifygo_test.go`, which also pins the
`setup-envtest` tool version to the go.mod controller-runtime version — the
same derivation as the Makefile's `ENVTEST_VERSION`). The image also sets
`ENV GOFLAGS=-short -timeout=60m`: `go test`'s 10-minute per-package default
budget cannot run the 876-spec controller suite (~22m on a loaded devbox),
`go test` honours both flags from GOFLAGS and `go build`/`go vet` ignore
them, so the `go build ./...` check is unaffected; the verify Job's
`activeDeadline` remains the hard outer bound. `-short` is explained below. The bake is amd64-only: the kind/hermes verify
nodes are amd64 today, and if the release matrix (T-86) grows architectures
the `setup-envtest` fetch in the image build must follow the target arch.

One operational catch when dogfooding on kind: the check containers set no
`imagePullPolicy`, so a `:latest`-tagged image that was `kind load`ed to the
nodes (e.g. a locally built `coxswain-verify-go:latest`) hits kubelet's
default `Always` pull and fails — there is no such image in the public
registry. Build/load the image under a non-`latest` tag (the T-100 kind
proof used `coxswain-verify-go:t100`), or push it to a registry the nodes
can reach.

**`-short` in verify (T-102, T-187).** The verify env has no direct egress, so a
spec that needs the internet fails there. Such a spec can skip on
`testing.Short()`, because the verify-go image sets `GOFLAGS=-short`. No spec of
coxswain skips this way: the `cmd/egress-proxy` specs, which once dialled
`151.101.0.223:443`, use a local listener since T-187. If a Loop checks out an
older commit with an image that does not set `-short`, two of those specs fail.

**The optional Judge, and the `Judge` column.** `spec.verify.judge` opts the
Loop into an advisory Judge (ADR-0011): after the checks pass, a Judge Job
asks the model whether the change meets the goal without gaming the
acceptance. It never changes `Succeeded`. Its fields are `enabled`,
`maxTokens`, `model`, `modelEndpoint` and `endpointSecretRef`
(`config/crd/bases/coxswain.wattu.com_loops.yaml:498-563`). Admission rules:
`maxTokens` is required when `enabled` is true (`!self.enabled ||
has(self.maxTokens)`), `maxTokens` is 1-32768, and `modelEndpoint` and
`endpointSecretRef` must be set together (`has(self.modelEndpoint) ==
has(self.endpointSecretRef)`); with neither, the Judge uses the Loop's own
endpoint. Without `spec.verify.judge` no Judge Job runs. The Judge's own proxy
is described in `docs/OPERATOR.md` ("The Judge's own proxy (J5b)").

`kubectl get loop` always has a `Judge` column (`+kubebuilder:printcolumn`
on `.status.judgeSummary`, `api/v1alpha1/loop_types.go:1861`). Its values are
`Suspicious`, `False`, `Truncated`, `Unknown` and `True`, most serious first
(`judgeSummary`, `internal/controller/loop_judge_job.go:1084`). It is **empty**
for a Loop with no Judge and no scan hit, so a blank column is normal.

Even with no Judge, the diff scan's `VerifySuspicious=True` (a subversion
pattern in the diff) makes the column read `Suspicious`, forces a **draft** PR
(`deliverDraft`, `internal/controller/loop_deliver_job.go:449`) and withholds
the shared-memory lessons (`judgeWithholdsLessons`,
`internal/controller/loop_memory_writer_job.go:1214`); see
`docs/RELEASE-NOTES-v0.3.0.md` ("The diff scan's `VerifySuspicious` flag
applies to every Loop"). A Judge verdict of false, an Unknown verdict (the
Judge ran but gave none) or a truncated diff force a draft the same way, and
withhold the lessons too (`judgeWithholdsLessons`). Otherwise `delivery.draft` decides, and its CRD
default is `true` (`config/crd/bases/coxswain.wattu.com_loops.yaml:314`), so
PRs are drafts unless you set `draft: false`.

## 5. Reading results with `kubectl cox`

Install the CLI first. From the checkout of the kind path (or any checkout of
the release tag), build it and put it on `PATH` as `kubectl-cox`; kubectl then
finds it as `kubectl cox`:

```sh
go build -o kubectl-cox ./cmd/kubectl-cox
install -D -m 0755 kubectl-cox ~/.local/bin/kubectl-cox    # any directory on PATH
kubectl cox --help
```

Without a checkout, `go install` builds the same binary from the module
(into `$(go env GOBIN)`, default `~/go/bin`, which must be on `PATH`):

```sh
go install github.com/papawattu/coxswain/cmd/kubectl-cox@v0.3.11    # your <release tag>
```

The `cox` CLI (also installed as the `kubectl cox` plugin — `cmd/cox` and
`cmd/kubectl-cox` share one command tree, `internal/cli`) reads Loop results.
Read the first Loop's result, its history, its plan and the log of the Job that
opened the PR:

```sh
kubectl cox -n <namespace> describe loop-sample
kubectl cox -n <namespace> history loop-sample
kubectl cox -n <namespace> plan loop-sample
kubectl cox -n <namespace> logs loop-sample --component deliver
```

All the subcommands (from `internal/cli`) are listed below. This is a reference,
not a block to paste. Add `-n <namespace>` when the Loop is not in your
kubeconfig context's namespace. The `agent` log is available only while the
Loop runs, because the operator deletes the sandbox pod at the end:

```text
kubectl cox describe <loop>     # phase, iteration, conditions, budget, delivery
kubectl cox history <loop>      # the audit trail (phase + verify-failure history ring)
kubectl cox logs <loop> --component agent|proxy|verify|deliver  # stream a component's logs (default: agent)
kubectl cox plan <loop>         # read the plan (.coxswain/PLAN.md) from the workspace
kubectl cox diff <loop>         # show the plan diff (current vs. last approved plan)
kubectl cox approve <loop>      # approve the plan (write the one-shot approve annotation; the operator sets the PlanApproved condition)
kubectl cox reject <loop> --reason <reason>  # reject the plan (write the one-shot reject annotation; the operator sets the PlanRejected condition)
kubectl cox pause <loop>        # set spec.suspend=true
kubectl cox resume <loop>       # clear spec.suspend (set coxswain.io/resume for a Stall/Budget pause)
kubectl cox redeliver <loop>    # run a failed delivery again (the Loop is Succeeded, Delivered=False)
kubectl cox fork <name> --loop <source> --iteration <n>  # fork from a checkpoint
kubectl cox memory export <repo-url> -o backup.tar.gz  # back up the memory PVC (import/delete: OPERATOR.md)
```

`describe` is the one to run first after a Loop finishes: it shows the
terminal phase (Succeeded / the budget or stall condition), the iteration
count, and the delivery outcome (the PR the deliver Job opened, or the
delivery failure reason).

## 6. Plan approval (manual approval gate)

By default the runner drives the phases without an approval gate (the
owner's "option B" decision). To enable the **manual approval gate** (B3),
set `spec.approval.mode: Manual` on the Loop. The Loop then pauses at
`AwaitingApproval` after Planning; the user reads the plan and either
approves or rejects it:

```sh
# Read the plan the agent wrote.
kubectl cox plan <loop>

# Show the diff (the current plan vs. the last approved plan, if any).
kubectl cox diff <loop>

# Approve: writes the one-shot approve annotation with the plan's SHA-256.
# The operator consumes the annotation, sets the PlanApproved condition
# itself, and its approval gate advances the Loop to Implementing.
kubectl cox approve <loop>

# Reject: writes the one-shot reject annotation with a reason. The operator
# consumes the annotation, sets the PlanRejected condition itself, and its
# approval gate applies the onReject action (Replan: re-enter Planning
# with the reason; Fail: terminal). The reason is shown to the agent on
# the next Planning pass.
kubectl cox reject <loop> --reason "the plan does not address the error handling; add retry logic"
```

`loops/status` can be written only by the operator: a
ValidatingAdmissionPolicy (`coxswain-deny-loop-status-writes` in the v0.3.0
`install.yaml`) denies every other `loops/status` write, even from a cluster
admin (`docs/RELEASE-NOTES-v0.2.0.md`, "The status VAP (P6c, #416)"). Use
`cox approve` / `cox reject`, not `kubectl patch`.

A Loop with `approval.mode: Manual` is held at `AwaitingApproval` until
the user runs `cox approve` or `cox reject`. The plan's hash (SHA-256) is
computed by the CLI from the plan's exact bytes; a plan change after
approval invalidates the approval (the operator requires a re-approval
when the hash differs).

### The plan cap (T-29)

The runner writes the plan to `.coxswain/PLAN.md` at a size cap: **16384
bytes by default** (matching the deliver Job's PR-body plan cap),
configurable per Loop with `spec.loop.planMaxBytes` (1024–65536 bytes;
the operator wires it to the runner as `COX_PLAN_MAX_BYTES`). The runner
**fails fast at startup** on a non-numeric or out-of-range
`COX_PLAN_MAX_BYTES` — no silent clamp, no silent fallback to the default
(the CRD bounds the operator-supplied value to the same 1024–65536
range, so an admitted value always parses). When the agent's planning
answer exceeds the cap, the runner cuts `PLAN.md` at the cap and appends
a visible marker line —

```
(truncated: the plan exceeded the 16384-byte cap)
```

— so a cut plan never reaches approval silently missing its end. The
marker is the visibility: it ends the very artifact the approver reads
and `cox plan` shows, and it is part of the hashed file bytes (no claim
field, no extra status to keep in sync). The remedy is to raise
`spec.loop.planMaxBytes` (the Implementing phase embeds the same cut file
at the same cap, so the implementing agent works from exactly the bytes
that were approved), or to reject the plan and ask for a shorter one —
the rejection reason rides the re-plan, so the model gets told its plan
was cut. `cox approve` hashes the on-disk bytes (marker included), so
approval always covers the exact plan the runner saw.

## 7. Forking a Loop

A **fork** seeds a new one-shot Loop from an existing Loop's checkpoint
(ADR-0003: forks, not re-tasks). The fork inherits the source Loop's spec
(goal, agent, verify, delivery, loop, checkpoints) and is seeded from the
source Loop's checkpoint at the given iteration. The fork runs a normal
one-shot Loop (own branch, own deliver, own PR) — it does NOT re-task the
source Loop.

`--check` replaces the fork's whole acceptance-check list (repeat the flag
to set several); without it the fork inherits the source's checks.

```sh
# Fork from iteration 2 of the source Loop (inherits the source's spec
# as-is, including its acceptance checks).
kubectl cox fork my-fork --loop <source-loop> --iteration 2

# Fork with a different acceptance check (replaces
# spec.verify.acceptanceChecks; the rest of verify — preset,
# protectedPaths, etc. — is inherited from the source).
kubectl cox fork my-fork --loop <source-loop> --iteration 2 --check "make -n docs"

# Fork with a different goal (replaces spec.goal; the rest of the spec is
# inherited from the source).
kubectl cox fork my-fork --loop <source-loop> --iteration 2 --goal "a new objective"
```

The `--check` flag (repeatable) replaces the fork's acceptance checks
(`spec.verify.acceptanceChecks`) while keeping the rest of verify intact
(`preset`, `protectedPaths`, `onVerifyFail`, etc. are inherited from the
source). A fork WITHOUT `--check` inherits the source's acceptance checks
(a user forks to try another path toward the SAME acceptance). The `--goal`
flag (when given) replaces the fork's goal (`spec.goal`); a fork WITHOUT
`--goal` inherits the source's goal.

- The operator restores the fork's OWN workspace PVC from the source's
  checkpoint snapshot at the fork's start (the controller's `spec.forkOf`
  handling).
- `--iteration` is required and takes 0 or more. Iteration 0 is the checkpoint
  of the first verify. A Loop that passes at the first attempt has only that one,
  so fork it with `--iteration 0`.
- The source's snapshot for that iteration must exist (an entry in the
  source's `status.checkpoints`) and be ReadyToUse. Not ready: the Restore
  condition is `False` (reason `RestoreSourceNotReady`) and the operator
  retries. Absent: the Restore condition is `False` (reason
  `RestoreSourceMissing`) and the fork is terminal. On a cluster without the
  VolumeSnapshot CRD the reason is `VolumeSnapshotCRDMissing` (no checkpoint
  can exist there), with the same terminal outcome.
- A fork uses only a checkpoint that Coxswain took: a snapshot with the right name
  but without the source Loop's label is refused (reason
  `RestoreSourceUntrusted`).

## 8. Model timeout and tuning

The runner's model client uses a 120-second per-request timeout (I89). If
the model backend hangs (no response within 120s), the runner retries up to
3 times with exponential backoff (2s, 4s, 8s). After all retries are
exhausted, the runner surfaces `ModelUnavailable` in its claim and exits
with a blocked status. The operator maps this to a `ModelAvailable=False`
condition (reason `ModelUnavailable`) on the Loop, visible via
`kubectl cox describe`.

**Worst case:** with the defaults (120s timeout, 3 retries), a fully hung
model backend surfaces `ModelUnavailable` after about 8 minutes
(4×120s + 14s of backoff). This is an improvement over the pre-I89
behaviour (a single 10-minute timeout followed by kubelet back-off churn
with no named reason).

**Tuning:** set `spec.loop.modelTimeoutSeconds` (1-3600) to change the
per-request timeout; the operator passes it to the agent as
`COX_MODEL_TIMEOUT` (F46). Absent keeps the 120s default. The worst case is
then 4 x the value + 14s of backoff. Likewise `spec.loop.planMaxBytes`
(1024-65536, default 16384) caps the `.coxswain/PLAN.md` write; the
operator passes it as `COX_PLAN_MAX_BYTES` (see the plan-cap section
above). For a local 27B-class model under load,
a legitimate response can approach 120s (#124 saw a 60s worst case); if you
see spurious `ModelUnavailable` conditions on a healthy backend, raise the
timeout or reduce the load or the context size. The retry count and backoff base are currently constants
(`defaultModelRetries = 3`, `defaultModelRetryBackoff = 2s` in
`runner/runner.go`).

**Step budget:** each phase run of the agent runner is capped at
`spec.loop.maxSteps` model rounds (1-500; absent keeps the runner default
25), one model call + one shell command each (T-28). A run that reaches the
cap without a final answer exits blocked ("maxSteps reached without a
final answer"); the operator's bounded PhaseBlocked hold counts that and
fails the Loop after 3 distinct blocked terminations rather than restarting
forever — with `reason=StepBudgetExhausted` (T-111) so the remedy (raise
`spec.loop.maxSteps` or shrink the goal) is readable from the reason. A goal that needs a longer agent session (a big plan, a long
implement phase) gets `spec.loop.maxSteps: 100`, not a rebuilt runner image.

## 9. Calico + KubeArmor VM (both gates enforcing)

This section sets up a dedicated VM where both gates (Calico NetworkPolicy
+ KubeArmor BPF-LSM) are live with no escape hatches, as a production
deployment requires. (For comparison: the e2e runs use kind's default
kindnet CNI plus the `--allow-unenforced` / `--allow-unenforced-network`
escape hatches.) Both gates live means:

- **NetworkEnforced=True** — an enforcing CNI (Calico) polices pod →
  host-network egress. The operator's CNI probe confirms this.
- **PolicyEnforced=True** — KubeArmor (BPF-LSM) enforces the Loop's
  effective policy (file, network, process, capabilities). The operator's
  eBPF enforcer confirms this.

This section walks through setting up a dedicated VM with Calico +
KubeArmor and running a Loop with both gates enforcing.

### Prerequisites

- A dedicated VM on the LAN (e.g. Proxmox LXC or VM) with:
  - **BPF-LSM enabled in the kernel** (the host kernel must have
    `CONFIG_BPF_LSM=y`). Verify: `cat /sys/kernel/security/lsm` must
    include `bpf` in the comma-separated list.
  - **Docker** (or a container runtime) for kind.
  - **SSH access** from the devbox.
  - **Network reachability** to the vLLM model endpoint (e.g.
    `192.168.1.20:8000`).
- The coxswain operator built from `main` (the release commit).

### Step 1: Install tools on the VM

```bash
# kind (pinned v0.30.0; v0.34.0 does not exist)
curl -sfSL https://github.com/kubernetes-sigs/kind/releases/download/v0.30.0/kind-linux-amd64 \
  | sudo tee /usr/local/bin/kind >/dev/null && sudo chmod +x /usr/local/bin/kind

# kubectl (pinned v1.34.0)
curl -sfSL https://dl.k8s.io/release/v1.34.0/bin/linux/amd64/kubectl \
  | sudo tee /usr/local/bin/kubectl >/dev/null && sudo chmod +x /usr/local/bin/kubectl
```

### Step 2: Create the kind cluster (Calico CNI)

```bash
# The config disables kindnet; Calico is installed separately.
# The extraMounts give EVERY node the same host dir for the RWX memory PVC
# (see "RWX memory", after Step 6); drop them if you do not use Loop memory. Create the
# host dir first: sudo mkdir -p /srv/local-path-shared && sudo chmod 0777 /srv/local-path-shared
cat > /tmp/kind-calico.yaml <<'EOF'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
  podSubnet: 10.244.0.0/16
nodes:
  - role: control-plane
    extraMounts: [{hostPath: /srv/local-path-shared, containerPath: /var/local-path-shared}]
  - role: worker
    extraMounts: [{hostPath: /srv/local-path-shared, containerPath: /var/local-path-shared}]
  - role: worker
    extraMounts: [{hostPath: /srv/local-path-shared, containerPath: /var/local-path-shared}]
EOF

kind create cluster --name coxswain-ref --image kindest/node:v1.34.0 --config /tmp/kind-calico.yaml

# Calico v3.30.1 (pinned)
kubectl --context kind-coxswain-ref apply -f \
  https://raw.githubusercontent.com/projectcalico/calico/v3.30.1/manifests/calico.yaml

# Wait for the node to become Ready (Calico must be up before anything else)
kubectl --context kind-coxswain-ref get nodes -w
# (wait until READY=Ready; the node transitions NotReady → Ready once Calico is up)
```

### Step 3: Install KubeArmor (BPF-LSM)

```bash
# karmor CLI (pinned v1.4.9; the installer lives in kubearmor-client, not
# KubeArmor, whose install.sh is a 404)
curl -sfSL https://raw.githubusercontent.com/kubearmor/kubearmor-client/main/install.sh | \
  sudo bash -s -- -b /usr/local/bin v1.4.9

# The KubeArmor operator, pinned. --skip-deploy: karmor prints its own
# configuration and does not apply it; the next command applies ours.
karmor install --operator-tag v1.7.8 --skip-deploy

# Our configuration: the pinned images, block posture, visibility off for the
# cluster, the log on stdout, and a memory limit of 2Gi for each KubeArmor agent
kubectl apply -f config/kubearmor/kubearmorconfig.yaml

# Verify: the pinned images, and memory 2Gi for each kubearmor-bpf-... pod
kubectl -n kubearmor get pods -o custom-columns='POD:.metadata.name,IMAGE:.spec.containers[0].image,MEMORY:.spec.containers[0].resources.limits.memory,READY:.status.containerStatuses[0].ready'

# Verify the enforcer is BPF-LSM
karmor probe
# Expected: "Active LSM: BPFLSM" and node label kubearmor.io/enforcer: bpf

# KubeArmor labels the control-plane node too, but its agent cannot run there
# (the node is tainted). The label then holds every Loop with NodeNotEnforcing,
# so remove it. Do this again after each restart of the KubeArmor operator.
kubectl get nodes -l kubearmor.io/enforcer=bpf
kubectl label node coxswain-ref-control-plane kubearmor.io/enforcer-
```

`hack/install-kubearmor.sh <kubectl context>` does the first two steps and
waits until every agent is Ready.

The `status` of the KubeArmorConfig can stay `Pending` ("Installation is
in-progress") although KubeArmor works. We saw this on every cluster that we
checked. Look at the pods, not at this field.

**Why the operator is pinned.** Without `--operator-tag`, karmor installs the
operator `:stable`, and the memory limit of the agent changes when that tag
moves. v1.7.5 of the operator sets no limit, v1.7.6 to v1.7.8 set 600Mi. Only
v1.7.8 and later let you choose the value. karmor always takes the newest
release of the KubeArmor Helm chart and has no flag to pin it.

**Why 2Gi.** When KubeArmor is killed for its memory use, the `exec`, `files`
and DNS lists of an AgentPolicy do not hold until it is back. See
[OPERATOR.md](OPERATOR.md#the-memory-limit-of-kubearmor).

The configuration sets `LOGPATH=stdout`. KubeArmor's own default sends alerts
over gRPC only. Coxswain reads the stdout of the agent, so without this setting
the count of blocked actions and the audit trail stay empty.

Apply the configuration **before any Loop runs**, and wait one minute after all
KubeArmor pods are Ready: they can be Ready up to 30 seconds before the lists
hold. Do not change the configuration while
Loops run. A change restarts the KubeArmor agent on every node (see "Known
limitations").

```bash
# Verify: the agent log's "Final Configuration" line shows the applied value
kubectl -n kubearmor logs -l kubearmor-app=kubearmor -c kubearmor --tail=-1 | grep 'Final Configuration' | grep -o 'LogPath:[a-z]*' | sort -u
# Expected: LogPath:stdout
```

**Turn visibility on for each namespace that runs Loops**, before the first
Loop. The configuration sets `defaultVisibility: none`, so it is off for all
other namespaces. With visibility on for the whole cluster, two busy Loops got
KubeArmor killed for its memory use (see
[OPERATOR.md](OPERATOR.md#the-memory-limit-of-kubearmor)). Without visibility
the lists still hold, but KubeArmor reports only a few of the blocked actions.
In one test it reported 6, and more than 1000 were refused. Learn mode then
records little or nothing.

```bash
kubectl annotate ns <loop-namespace> kubearmor-visibility=process,file,network --overwrite
# Verify: the latest line for the namespace shows File/Process/Network true
kubectl -n kubearmor logs -l kubearmor-app=kubearmor -c kubearmor --tail=-1 | grep -o 'Namespace <loop-namespace> visibility configured {[^}]*}' | tail -1
# Expected: ... {File:true Process:true Network:true ...}
```

**Alert throttling and the block count.** KubeArmor's `alertThrottling` (on by
default, `maxAlertPerSec: 10`) writes one `AlertThreshold` record instead of a
record per refusal once the rate is exceeded. After it, the Loop's block count
reads as a lower bound ("at least N"), and a 0 after a threshold record reads
as Unknown — not "nothing blocked". Turning it off records every refused
file read at the cost of agent log volume. Refused DNS lookups may be missing
from the count: two T-173 Loops with 40 refused lookups each had no Block
record for them, with throttling on, while under a policy that blocks one
name each refused lookup had one (T-241); a count of 0 does not show that no
lookup was refused.
The full trade-off: [OPERATOR.md](OPERATOR.md#the-block-count-and-kubearmors-alert-throttling).

### Step 4: Install agent-sandbox

```bash
# The v1.0.4 release manifest (as the Makefile); it creates the namespace.
kubectl --context kind-coxswain-ref apply -f \
  https://github.com/kubernetes-sigs/agent-sandbox/releases/download/v1.0.4/sandbox.yaml
kubectl --context kind-coxswain-ref -n agent-sandbox-system rollout status deploy/agent-sandbox-controller --timeout=120s
```

### Step 5: Build and load the coxswain images

The build needs a Docker with the buildx component, because the Makefile
exports `DOCKER_BUILDKIT=1` (Makefile:24) and the Dockerfiles use
`FROM --platform=$BUILDPLATFORM`. A Docker without the buildx component fails
the build with:

    ERROR: BuildKit is enabled but the buildx component is missing or broken.
           Install the buildx component to build images with BuildKit:
           https://docs.docker.com/go/buildx/

Docker 20.10 (20.10.24) builds with `DOCKER_BUILDKIT=1` without the buildx
component (rc=0); Docker 29.1.3 without it fails as above.

On the devbox (where the build dependencies live):

```bash
BUILD_TAG="d61-$(git rev-parse --short HEAD)-$(date -u +%Y%m%d%H%M%S)"

make docker-build IMG=coxswain-controller:$BUILD_TAG
make runner-build RUNNER_IMG=coxswain-runner:$BUILD_TAG
make egress-proxy-build EGRESS_IMG=coxswain-egress-proxy:$BUILD_TAG
# model-proxy and tool-proxy have no Makefile target (proxy-build builds the
# dev STAND-IN, cmd/proxy-standin, which is not the metering proxy). These two
# lines are the release workflow's own mapping (.github/workflows/release.yml:
# the model-proxy and tool-proxy matrix rows, context "."), so they build the
# same images a release does, with no build args:
DOCKER_BUILDKIT=1 docker build -t coxswain-model-proxy:$BUILD_TAG -f cmd/model-proxy/Dockerfile .
DOCKER_BUILDKIT=1 docker build -t coxswain-tool-proxy:$BUILD_TAG -f cmd/tool-proxy/Dockerfile .

# All five images are needed: the tag/save/load block below is fixed at five.
# tool-proxy is built even though this Loop uses no tools — §9 is a
# production-parity install, and dropping it would quietly weaken the section.

# Transfer to the VM and load into the kind cluster
for img in controller runner egress-proxy model-proxy tool-proxy; do
  docker tag coxswain-$img:$BUILD_TAG ghcr.io/papawattu/coxswain-$img:$BUILD_TAG
done
docker save ghcr.io/papawattu/coxswain-{controller,runner,egress-proxy,model-proxy,tool-proxy}:$BUILD_TAG \
  | ssh <vm> "sudo docker load"

ssh <vm> "
  for img in controller runner egress-proxy model-proxy tool-proxy; do
    kind load docker-image ghcr.io/papawattu/coxswain-$img:$BUILD_TAG --name coxswain-ref
  done
"
```

### Step 5b: Verify the full image set on every node (lab runbook step, T-70)

`kind load` targets every node, but a partial or silent failure leaves a
cluster where the image set is only on some nodes — a Loop sandbox scheduled
onto a node without it fails with `ErrImagePull` while the operator (on
another node) looks healthy. Observed on kind-coxswain (2026-12-12, QA T-70):
`local/coxswain/*:6b65dda` was present on worker2 only, and
`coxswain-tool-proxy:6b65dda` was on no node at all. After loading, verify
**every** node (replace the cluster name for your lab):

Verify by the **exact registered reference names** in each node's containerd,
not with `crictl`: crictl lists image *content* and collapses registered refs,
so a digest-only containerd ref (e.g. `alpine/git@sha256:...`) passes a naive
repository match while a pod requesting `alpine/git:v2.54.0` or
`alpine/git:v2.54.0@sha256:...` still needs that exact ref registered and
would otherwise hit the registry. (Observed on kind-coxswain, T-70 review:
the T-70 crictl matrix reported PASS on nodes where the bare-tag / pinned
refs were only registered in a different form.)

```bash
# 1) list the exact refs per node
for n in $(kind get nodes --name coxswain); do
  echo "== $n"; docker exec "$n" ctr -n k8s.io images ls -q
done

# 2) check every required ref (replace 6b65dda with your build tag)
REQUIRED='local/coxswain/main:6b65dda
local/coxswain/coxswain-runner:6b65dda
local/coxswain/coxswain-model-proxy:6b65dda
local/coxswain/coxswain-tool-proxy:6b65dda
local/coxswain/coxswain-egress-proxy:6b65dda
library/golang:1.26
library/golang:1.26@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3
library/python:3.13-alpine
library/python:3.13-alpine@sha256:bf12ecc0bea3f171d55145dd02c78b5eeb09f30ee2ac9cc2b4c9e4e8f5e30741
alpine/git:v2.54.0
alpine/git:v2.54.0@sha256:e8ceedc73bd80992ae8d58a7d24c58b8322146c354f1d2e81a97db4452068ec0
agent-sandbox/agent-sandbox-controller:v1.0.4
rancher/local-path-provisioner:v0.0.31'
for n in $(kind get nodes --name coxswain); do
  refs=$(docker exec "$n" ctr -n k8s.io images ls -q)
  while IFS= read -r r; do
    if grep -qF "docker.io/$r" <<<"$refs" || grep -qF "registry.k8s.io/$r" <<<"$refs"; then
      echo "PASS $n $r"
    else
      echo "FAIL $n $r"
    fi
  done <<<"$REQUIRED"
done
```

A FAIL means the exact ref is not registered on that node — repair it there
(see "Repairing a missing ref" below) and re-run until every node prints
PASS for all 13 refs.

The expected set: the five local builds (the operator's deployment args),
the three pinned public defaults (hardcoded in `cmd/main.go` and
`internal/cni/fence_wait.go`; the operator uses them unless the Loop spec
overrides), and the two lab-install images:

| Image | Referenced by |
|---|---|
| `local/coxswain/main:<tag>` | `--memory-writer-image`, `--dns-forwarder-image` |
| `local/coxswain/coxswain-runner:<tag>` | `--runner-image` |
| `local/coxswain/coxswain-model-proxy:<tag>` | `--proxy-image` |
| `local/coxswain/coxswain-tool-proxy:<tag>` | `--tool-proxy-image` |
| `local/coxswain/coxswain-egress-proxy:<tag>` | `--egress-proxy-image` |
| `docker.io/library/golang:1.26@sha256:32e411…` | verify Job default (`pinnedVerifyImage`; digest-equal to the runner base, ADR-0015(a)) |
| `docker.io/library/python:3.13-alpine@sha256:bf12ec…` | CNI self-test probe default (`pinnedCNIProbeImage`) |
| `docker.io/alpine/git:v2.54.0@sha256:e8ceed…` | workspace clone default (`pinnedWorkspaceGitImage`) |
| `registry.k8s.io/agent-sandbox/agent-sandbox-controller:v1.0.4` | lab install (Makefile `kind-up` pre-load) |
| `docker.io/rancher/local-path-provisioner:v0.0.31` | `hack/rwx-storage.sh` (RWX memory) |

The bare tags `golang:1.26`, `python:3.13-alpine` and `alpine/git:v2.54.0`
(the fallback defaults in `internal/controller/loop_controller.go`) are
included in the check above so a node can also satisfy any bare-tag pod
spec offline; the digest-pinned forms are the ones the manager actually
requests (the `--verify-image` / `--cni-probe-image` / `--workspace-git-image`
flags default to them in `cmd/main.go`), so a node with only the bare tag
(or only a bare-digest ref) still pulls from the registry.

Matching rules (observed in T-70 and its review):

- Match the **exact reference string** from `ctr -n k8s.io images ls -q`.
  `crictl images --digests` collapses refs (it lists content by image ID),
  so it cannot distinguish `repo:tag` from `repo@sha256:...` and is not a
  valid per-ref check.
- Local builds register as `docker.io/local/coxswain/...` (kind-loaded
  images carry no registry digest metadata). Provenance from the built commit
  is the `org.opencontainers.image.revision` label (the builds pass `GIT_SHA`
  as an OCI label: `docker image inspect --format '{{index .Config.Labels
  "org.opencontainers.image.revision"}}' <image>`).
- The three pinned images must be present as the **tag + digest** reference
  exactly as printed above. `kind load docker-image repo:tag@sha256:...`
  exits 0 but registers the archive's manifest digest, **not** the pinned
  digest (observed in T-70) — the pod then still pulls from the network (or
  fails offline). `kind load` can also leave a digest-only ref behind, which
  carries the right content but not the requested name.
- The Calico/KubeArmor/kube-proxy images are pulled by their install manifests
  at cluster install time; they are not part of this set.

Repairing a missing ref (node-side, no cluster changes):

```bash
# add a tag from content already on the node (no network needed)
docker exec <node> ctr -n k8s.io images tag \
  docker.io/alpine/git@sha256:e8ceedc73bd80992ae8d58a7d24c58b8322146c354f1d2e81a97db4452068ec0 \
  docker.io/alpine/git:v2.54.0
# register the exact tag+digest ref (content hit when local; pulls otherwise)
docker exec <node> ctr -n k8s.io images pull \
  docker.io/library/golang:1.26@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3
```



### Step 6: Install the operator (NO escape hatches)

```bash
# Render install.yaml with the build tag
make build-installer IMG=ghcr.io/papawattu/coxswain-controller:$BUILD_TAG
# The rendered dist/install.yaml carries all five image args at IMG's tag, so no
# separate variable is needed: the four component images (runner, model-proxy,
# tool-proxy, egress-proxy) are derived from IMG by hack/image-args.sh — same
# registry and path prefix as IMG, IMG's tag (that derivation is why a registry
# with a port still works) — and --memory-writer-image comes from the kustomize
# replacement of IMG_PLACEHOLDER in config/manager/manager.yaml.
# The ghcr.io/papawattu/ prefix matches the names Step 5 re-tags the locally
# built images to and loads into kind, so install.yaml and the loaded images
# agree and nothing is pulled from the registry.
# With RWX memory (see "RWX memory", after Step 6): add MEMORY_STORAGE_CLASS=local-shared
#   make build-installer IMG=ghcr.io/papawattu/coxswain-controller:$BUILD_TAG MEMORY_STORAGE_CLASS=local-shared

# Copy to the VM and apply (NO --allow-unenforced, NO --allow-unenforced-network)
scp dist/install.yaml <vm>:/tmp/install-d61.yaml
ssh <vm> "kubectl --context kind-coxswain-ref apply -f /tmp/install-d61.yaml"
ssh <vm> "kubectl --context kind-coxswain-ref -n coxswain-system rollout status deploy/coxswain-controller-manager --timeout=120s"
```

### RWX memory (optional; Loop memory across nodes)

Loop memory is a ReadWriteMany PVC, and kind's default class is RWO-only. Three
pieces make it work:

1. **The same host dir mounted at the same path on EVERY node**, a
   cluster-creation property (the `extraMounts` in Step 2). Without it each node
   has a private copy and a Loop on another node sees none of the lessons.
2. **`hack/rwx-storage.sh`** installs a second, pinned local-path provisioner
   and the `local-shared` StorageClass (volumeBindingMode `Immediate`):

   ```bash
   hack/rwx-storage.sh --context kind-coxswain-ref
   ```

   Re-running it is safe. See `docs/OPERATOR.md` ("RWX storage for the memory PVC").
3. **Point the operator at the class.** On the `install.yaml` path, render it
   in Step 6 with `MEMORY_STORAGE_CLASS=local-shared` (below); on Helm use
   `manager.args`.

   **If the flag is unset**, the operator leaves the memory PVC's class to
   the cluster, the apiserver defaults it to the cluster default class, and
   on kind that is `standard` — RWO-only — so the memory PVC stays Pending
   and every memory write fails (the Loop still Succeeds).
   A failed write shows up as the `MemoryWriteDone=True reason=MemoryWriteFailed`
   condition on the Loop plus a `MemoryWriteFailed` Warning Event; the writer
   Job's pod log says why (Pending PVC vs. `permission denied` on a root-755
   dir). Remediation: set `--memory-storage-class` (or the cluster default)
   to a class that makes writable dirs, and rebind (delete the Loop and its
   memory PVC) — `docs/OPERATOR.md`, "If a memory write fails".

### Step 7: Create Secrets

```bash
scp hack/github-secret.sh <vm>:/tmp/github-secret.sh
ssh <vm> "
  NS=d61
  kubectl --context kind-coxswain-ref create namespace $NS
  kubectl --context kind-coxswain-ref annotate namespace $NS kubearmor-visibility=process,file,network
  # Model secret (vLLM is no-auth; the metering proxy needs a non-empty key)
  kubectl --context kind-coxswain-ref -n $NS create secret generic beta-model-creds \
    --from-literal='model-key=d61-dummy-key' \
    --from-literal='MODEL_BASE_URL=http://192.168.1.20:8000'   # NOT READ by the operator or runner: the URL comes from spec.agent.modelEndpoint; only model-key is read (§4)
  # GitHub secret (the token file must be on the VM at ~/.config/coxswain/github-token)
  bash /tmp/github-secret.sh $NS
  # Secret opt-in (D76/D102; §3): without these the Loop is held
  # SecretsUsable=False (NamespaceNotEnabled, then SecretNotOptedIn).
  # install.yaml names the ClusterRole coxswain-coxswain-secret-reader.
  kubectl --context kind-coxswain-ref -n $NS create rolebinding coxswain-secret-reader \
    --clusterrole=coxswain-coxswain-secret-reader \
    --serviceaccount=coxswain-system:coxswain-controller-manager
  kubectl --context kind-coxswain-ref -n $NS label secret beta-model-creds git-cred coxswain.io/usable=true
"
```

### Step 8: Run a Loop and verify both gates

```bash
# In config/samples/loop-d61-proof.yaml, spec.agent.modelEndpoint is the VM's
# vLLM, spec.workspace.repo is the sandbox repo, and the two Secrets it names
# are the ones Step 7 creates.
# If you are not the maintainer: change spec.workspace.repo to a repo your
# git-cred token can push to, and spec.agent.endpointSecretRef /
# spec.agent.modelEndpoint to your model backend BEFORE applying; the last two
# are immutable, so a Loop created with the wrong endpoint must be deleted and
# re-created. This section's evidence run used the same spec without the
# `preset: none` line. With today's default preset the sample fails with
# TamperedVerify; the comment in the file says what `preset: none` gives up.
# If the Loop succeeds, it closes the open PRs of earlier Loops with the same
# name in that repo.
scp config/samples/loop-d61-proof.yaml <vm>:/tmp/loop-d61-proof.yaml
ssh <vm> "
  kubectl --context kind-coxswain-ref apply -f /tmp/loop-d61-proof.yaml
  # Watch the Loop
  kubectl --context kind-coxswain-ref -n d61 get loop d61-proof -w
"
```

**Expected conditions (both gates live, no escape hatches):**

```
PolicyEnforced=True    reason=Enforcing     message=the eBPF engine is enforcing the Loop's effective policy
NetworkEnforced=True   reason=CNIEnforced   message=every target was BLOCKED by the NetworkPolicy (pod -> host-network egress is policed)
ModelAvailable=True    reason=Recovered     message=model backend reachable
```

**Expected Loop outcome:** `phase=Succeeded` (the agent implements the goal,
the verify Job runs the acceptance checks, and the Loop reaches Succeeded).

### This run's evidence (post-#155 merge)

A fresh proof ran on the dedicated VM (host `192.168.1.61`) from HEAD
`68b9ac8` (#155 merged to main) — operator installed with **no**
`--allow-unenforced` / `--allow-unenforced-network` flag (images tagged
`d61-68b9ac8-20261015182601`). The Loop `d61-proof` reached `Succeeded`
and `Delivered` (draft PR on the sandbox repo). Evidence:

- **BPF-LSM enforcer** (`karmor probe`): `Active LSM: BPFLSM`, node label
  `kubearmor.io/enforcer=bpf`, kernel `7.0.0-28-generic`. (Not AppArmor.)
- **Gates live**: `PolicyEnforced=True (Enforcing)`, `NetworkEnforced=True
  (CNIEnforced)`, `ModelAvailable=True (Recovered)`, `Delivered=True`.
- **PolicyEnforced = the KubeArmor-enforced DNS/network fence** (the exact
  thing the gate claims, shown enforcing): the operator's KubeArmorPolicy for
  the agent is `action: Block` (default-deny) with a DNS Allow for **only**
  `<loop>-proxy.<ns>.svc` + `model-endpoint`. From inside a running agent
  container, a direct DNS lookup for a non-allowlisted name is **BLOCKED by
  KubeArmor (BPF-LSM)**:
  - `getent hosts github.com` → **exit 2** (no output)
  - `curl -m 10 https://github.com` → `curl: (6) Could not resolve host: github.com`, **exit 6**
  - the KubeArmor audit emits the Block alert: `Enforcer: BPFLSM`, `Action:
    Block`, `Result: "Permission denied"`, `Operation: Network`, `Resource:
    github.com` (see `karmor-dns-fence-block.txt` / `karmor-dns-fence-logs.json`)
  - since T-204 KubeArmor is the second layer here: the Loop's DNS forwarder refuses every
    name that is not on its list, with or without KubeArmor
  - **allowed control**: `getent hosts <loop>-proxy.<ns>.svc` → resolves to the
    model proxy's ClusterIP, **exit 0** (the in-fence name resolves)
  This is the KubeArmor DNS fence — **not** an exec-deny: agent exec is
  **unrestricted by design** (a `kubectl exec` of a non-allowlisted binary is
  not blocked — see `karmor-exec-test-honest.txt` and the `Known limitations`
  note).
- **Blocked egress (CNI gate)**: a pod matching the verify selector attempts a
  **direct** egress to `github.com:443` (bypassing the proxy) — **BLOCKED by
  Calico** (no route).
- **Allowed egress via proxy**: the verify NetworkPolicy allows egress **only**
  to kube-dns (53) and the egress proxy (3128) — no direct egress. The
  deliver Job's git push + GitHub API calls went **through the egress proxy**
  (SNI log: `github.com:443`, `api.github.com:443`, all `verdict=allowed`).

Full evidence (the pinned versions + probe output, the Loop's full status +
gate conditions, the KubeArmorPolicy, the verify NetworkPolicy, the
blocked-egress and egress-proxy SNI logs) is under
`.samples/d61-156-<timestamp>/` (see the PR body for the exact path).

### Pinned versions

| Component     | Version | Source |
|---------------|---------|--------|
| kind          | v0.30.0 | `github.com/kubernetes-sigs/kind/releases` (v0.34.0 does not exist) |
| kindest/node  | v1.34.0 | `kindest/node:v1.34.0`, passed with `--image` |
| kubectl       | v1.34.0 | `dl.k8s.io` (client) |
| Calico        | v3.30.1 | `projectcalico/calico/manifests/calico.yaml` |
| KubeArmor     | agent v1.7.5, operator and controller v1.7.8, relay v1.5.0 | both steps of "Install KubeArmor" above, or `hack/install-kubearmor.sh`. The posture `block` comes from `config/kubearmor/kubearmorconfig.yaml`; `karmor install` alone sets `audit` |
| karmor CLI    | v1.4.9  | `kubearmor/kubearmor-client/main/install.sh` |
| agent-sandbox | v1.0.4  | release `sandbox.yaml`; Deployment `agent-sandbox-controller` (the original VM proof ran v0.5.2) |

### Known limitations

- **BPF-LSM wedge risk (ADR-0007 F2):** never restart/kill the KubeArmor
  agent while Loops run. A BPF wedge locks the node's LSM enforcement and
  requires a host reboot to clear.
- **`PolicyEnforced` is the KubeArmor-enforced DNS/network fence, not an
  exec-deny:** the operator's KubeArmorPolicy for the agent is `action: Block`
  (default-deny) with a DNS Allow for **only** `<loop>-proxy.<ns>.svc` +
  `model-endpoint`. The eBPF engine (BPF-LSM) enforces that fence, and since T-204 the
  Loop's DNS forwarder, which does not need KubeArmor, refuses every name that is not on
  its own list: a direct DNS lookup for a non-allowlisted name (e.g. `github.com`) is **blocked**
  (`getent`/`curl` fail, and the KubeArmor audit emits an `Action: Block` /
  `Result: "Permission denied"` alert for `Operation: Network`). Agent **exec**
  is **unrestricted by design** — the policy has no exec-deny rule, so a
  `kubectl exec` of a non-allowlisted binary is **not** blocked (observed: exit
  0, 0 exec-related Block alerts). Arbitrary-host network egress is blocked both
  by this fence (DNS denied) and by Calico's NetworkPolicy (the separate
  `NetworkEnforced` gate). See the evidence (`karmor-dns-fence-block.txt`,
  `karmor-exec-test-honest.txt`).
