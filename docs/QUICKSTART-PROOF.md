# QUICKSTART proof (2026-12-27, v0.3.10)

A new kind cluster was built from `docs/QUICKSTART.md` alone. Its first Loop
ended as `Succeeded` and opened a draft pull request. Every command block of the
kind path ran, in the order that the guide gives, and none ended with an error.

This is one run, on one host, with one model. It is a snapshot: the guide can
change after it.

## What was used

| Item | Value |
|---|---|
| Date | 2026-12-27, 14:35Z to 14:45Z |
| Guide | `docs/QUICKSTART.md` at `dfae5ffa38e035604d825719fe6fc6d27fee17c1`, a commit of pull request #725 (line numbers below are from this version) |
| Release | `v0.3.10`, commit `f07a614f05d64733d1cfb667dc6da1197f824715` on `main` |
| Controller image | `ghcr.io/papawattu/coxswain-controller:v0.3.10@sha256:a6489bac5a31bbd1ca7efdd88be96ff7c6c3a633d54369326b4ac63c8510a7ad` |
| Runner image | `ghcr.io/papawattu/coxswain-runner:v0.3.10@sha256:b90477b61620488918af506bc69e53bee5e6ca4341ad43edea500ca583716aa7` |
| Cluster | `kind-proof-2`: kind v0.30.0, one node, `kindest/node:v1.34.0`, kind's default CNI, KubeArmor v1.7.5 (BPF-LSM), agent-sandbox v1.0.4 |
| Host | `coxswain-lab` VM, amd64, kernel `7.0.0-48-generic`, Docker 29.1.3 |
| Model | `qwen3.8-27b` at `192.168.1.20:8000` |
| Repo of the Loop | `papawattu/coxswain-sandbox`; its `main` branch has a README and `.coxswain/lessons.json`, and no Go module |

**Tools.** The VM already had `git`, `make`, `curl`, Docker, kind v0.30.0 and
`kubectl` v1.34.0. It did not have Go or Docker's buildx plugin. Both are in the
guide's list of tools. Go 1.26.12 and buildx 0.39.1 were installed before this run.
Docker on the VM already held the `kindest/node` image and the build layers of
the proxy stand-in from earlier work, so a first run elsewhere downloads more.

**Settings made before the first command.**

- `HOME` was a new, empty directory apart from the buildx plugin. So the
  run had its own kubeconfig, because another cluster runs on the same VM.
- `PATH` included `~/.local/bin` and Go.
- `KIND_CLUSTER` has the value `kind-proof-2` where the guide has
  `coxswain-quickstart`.

**One deviation.** The token step (line 211) ran on another machine, through an SSH
tunnel to the cluster's API. The token file is on that machine only, and it was
not copied to the VM. The command is the guide's own, and the helper script is
identical to the one in `v0.3.10`.

## Guide compared with transcript

Each block that ran was compared with the guide. Only placeholders and the
cluster name differ:

```diff
L45: 2 lines, identical
L51: 2 lines, differs:
  -export KIND_CLUSTER=coxswain-quickstart
  +export KIND_CLUSTER=kind-proof-2
L144: 3 lines, identical
L156: 4 lines, identical
L201: 1 lines, differs:
  -kubectl create namespace <namespace>
  +kubectl create namespace quickstart
L211: 2 lines, differs:
  -# <namespace> = the namespace the Loop runs in (default: the loop's namespace)
  -hack/github-secret.sh <namespace>            # secret name defaults to git-cred
  +# quickstart = the namespace the Loop runs in (default: the loop's namespace)
  +hack/github-secret.sh quickstart            # secret name defaults to git-cred
L265: 4 lines, differs:
  -kubectl -n <namespace> create rolebinding coxswain-secret-reader \
  +kubectl -n quickstart create rolebinding coxswain-secret-reader \
  -kubectl -n <namespace> label secret git-cred coxswain.io/usable=true
  +kubectl -n quickstart label secret git-cred coxswain.io/usable=true
L296: 3 lines, differs:
  -kubectl -n <namespace> create secret generic model-creds \
  -  --from-literal=model-key=<your model API key>
  -kubectl -n <namespace> label secret model-creds coxswain.io/usable=true
  +kubectl -n quickstart create secret generic model-creds \
  +  --from-literal=model-key=not-needed
  +kubectl -n quickstart label secret model-creds coxswain.io/usable=true
L310: 29 lines, differs:
  -  namespace: <namespace>              # FILL: the namespace of §3
  +  namespace: quickstart              # FILL: the namespace of §3
  -    repo: "https://github.com/<you>/<your-repo>.git"   # FILL: YOUR repo, not a placeholder
  +    repo: "https://github.com/papawattu/coxswain-sandbox.git"   # FILL: YOUR repo, not a placeholder
  -    modelEndpoint: "<host>:<port>"    # FILL: your model server, host:port, no scheme (plain HTTP)
  -    model: "<model name>"             # FILL: the model name your server serves
  +    modelEndpoint: "192.168.1.20:8000"    # FILL: your model server, host:port, no scheme (plain HTTP)
  +    model: "qwen3.8-27b"             # FILL: the model name your server serves
L350: 3 lines, differs:
  -kubectl -n <namespace> wait loop/loop-sample --for=jsonpath='{.status.phase}'=Succeeded --timeout=60m
  -kubectl -n <namespace> get loop loop-sample
  +kubectl -n quickstart wait loop/loop-sample --for=jsonpath='{.status.phase}'=Succeeded --timeout=60m
  +kubectl -n quickstart get loop loop-sample
L529: 3 lines, identical
L547: 4 lines, differs:
  -kubectl cox -n <namespace> describe loop-sample
  -kubectl cox -n <namespace> history loop-sample
  -kubectl cox -n <namespace> plan loop-sample
  -kubectl cox -n <namespace> logs loop-sample --component deliver
  +kubectl cox -n quickstart describe loop-sample
  +kubectl cox -n quickstart history loop-sample
  +kubectl cox -n quickstart plan loop-sample
  +kubectl cox -n quickstart logs loop-sample --component deliver
12 blocks, 60 lines compared
```

These command blocks of sections 1 to 5 did **not** run, so this proof says nothing about them:

| Line | Block | Reason |
|---|---|---|
| 72 | install agent-sandbox by hand | `make kind-up` does it on the kind path |
| 179 | load release images into kind | optional; the cluster pulled the images |
| 222 | what the token helper does | shown for information only |
| 232 | token Secret, option B | the alternative to option A, which ran |
| 410 | `verify-go` image settings | for Loops on this repository |
| 538 | `go install` of the CLI | the alternative to the build, which ran |

Sections 6 to 9 did not run either. None of them is needed for the first Loop:

| Section | Reason |
|---|---|
| 6, plan approval | an option (`spec.approval.mode: Manual`) that the first Loop does not set |
| 7, forking a Loop | needs a checkpoint of another Loop, and this cluster makes none (`CheckpointsAvailable=False`, reason `NoSnapshotClassForDriver`) |
| 8, model timeout and tuning | settings for slow models; the first Loop uses the defaults |
| 9, Calico and KubeArmor VM | a different setup, on its own VM and cluster |

The sample of section 9, `config/samples/loop-d61-proof.yaml`, does not work at
`v0.3.10`. It uses the default preset, and its goal creates `go.mod` and a test.
On 2026-12-27 a Loop with its spec ended as `Failed` with the reason
`TamperedVerify`, as in the first run below. With `preset: none`, which the
sample on `main` now sets, one Loop succeeded. Both ran on another kind cluster
with `v0.3.10`, so the setup of section 9 itself is still not tested.

## Transcript

Text after `$` is the command. `[... output cut ...]` marks removed lines.

### 1. Repo and cluster

```text
# sha: dfae5ffa38e035604d825719fe6fc6d27fee17c1
=== QUICKSTART.md:L45 (14:35:30)
$ git clone https://github.com/papawattu/coxswain.git && cd coxswain
$ git checkout v0.3.10       # your <release tag>
Cloning into 'coxswain'...
[... output cut ...]
HEAD is now at f07a614 Show the agent's handoff claims in the PR description (#706)
[ok L45.sh]

=== QUICKSTART.md:L51 (14:35:33)
$ export KIND_CLUSTER=kind-proof-2
$ make kind-up
Creating Kind cluster 'kind-proof-2' on kindest/node:v1.34.0...
[... output cut ...]
Set kubectl context to "kind-kind-proof-2"
[... output cut ...]
Installing agent-sandbox v1.0.4 from the release manifest...
[... output cut ...]
ERROR: failed to load image: command "docker exec --privileged -i kind-proof-2-control-plane ctr --namespace=k8s.io images import --all-platforms --digests --snapshotter=overlayfs -" failed with error: exit status 1
[... output cut ...]
Command Output: ctr: content digest sha256:fc4f0c752b07b8b89835da5c59f12bab886076bedbc25892a03c2692aa533810: not found
(could not pre-load registry.k8s.io/agent-sandbox/agent-sandbox-controller:v1.0.4; the node will pull it)
[... output cut ...]
deployment "agent-sandbox-controller" successfully rolled out
Installing KubeArmor v1.7.5 via the pinned karmor CLI...
[... output cut ...]
	🛡️	Your Cluster is Armored Up!
KubeArmor v1.7.5 installed (BPF-LSM enforcer).
[... output cut ...]
   defaultFilePosture=block visibility=process,file,network
[... output cut ...]
make proxy-build
make[1]: Entering directory '/home/jamie/t106-proof2/work/coxswain'
[... output cut ...]
#13 naming to docker.io/library/coxswain-proxy:standin 0.1s done
[... output cut ...]
make[1]: Leaving directory '/home/jamie/t106-proof2/work/coxswain'
kind load docker-image "coxswain-proxy:standin" --name kind-proof-2
[... output cut ...]
[ok L51.sh]
```

The failed image load is not fatal: the next line of the output says that the
node pulls the image, and the rollout succeeded. The cause of the failed load was not examined.

### 2. Operator and network flag

```text
# sha: dfae5ffa38e035604d825719fe6fc6d27fee17c1
=== QUICKSTART.md:L156 (14:39:25)
$ curl -sfL "https://github.com/papawattu/coxswain/releases/download/v0.3.10/install.yaml" \
$   -o install.yaml
$ kubectl apply -f install.yaml
$ kubectl rollout status deploy/coxswain-controller-manager -n coxswain-system
namespace/coxswain-system created
[... output cut ...]
customresourcedefinition.apiextensions.k8s.io/loops.coxswain.wattu.com created
[... output cut ...]
deployment.apps/coxswain-controller-manager created
[... output cut ...]
namespace/coxswain-cni-probe created
[... output cut ...]
Waiting for deployment "coxswain-controller-manager" rollout to finish: 0 of 1 updated replicas are available...
deployment "coxswain-controller-manager" successfully rolled out
[ok L156.sh]

=== QUICKSTART.md:L144 (14:39:46)
$ kubectl -n coxswain-system patch deploy coxswain-controller-manager --type=json \
$   -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--allow-unenforced-network"}]'
$ kubectl -n coxswain-system rollout status deploy/coxswain-controller-manager
deployment.apps/coxswain-controller-manager patched
[... output cut ...]
deployment "coxswain-controller-manager" successfully rolled out
[ok L144.sh]
```

### 3. Namespace and Secrets

```text
# sha: dfae5ffa38e035604d825719fe6fc6d27fee17c1
=== QUICKSTART.md:L201 (14:40:00)
$ kubectl create namespace quickstart
namespace/quickstart created
[ok L201.sh]
[stage 1 exit 0 at 2026-12-27T14:40:00Z]
```

```text
# sha: dfae5ffa38e035604d825719fe6fc6d27fee17c1 (docs/QUICKSTART.md that the block comes from)
# host: devbox (the devbox, not coxswain-lab: the token file stays there); context kind-kind-proof-2 through ssh -L; start 2026-12-27T14:40:31Z

=== QUICKSTART.md:L211 (14:40:31)
$ # quickstart = the namespace the Loop runs in (default: the loop's namespace)
$ hack/github-secret.sh quickstart            # secret name defaults to git-cred
secret/git-cred serverside-applied
[ok L211.sh]
check (name, type, key names only): git-cred kubernetes.io/basic-auth password username
[stage 2 exit 0 at 2026-12-27T14:40:33Z]
```

```text
# sha: dfae5ffa38e035604d825719fe6fc6d27fee17c1
=== QUICKSTART.md:L265 (14:40:34)
$ kubectl -n quickstart create rolebinding coxswain-secret-reader \
$   --clusterrole=coxswain-coxswain-secret-reader \
$   --serviceaccount=coxswain-system:coxswain-controller-manager
$ kubectl -n quickstart label secret git-cred coxswain.io/usable=true
rolebinding.rbac.authorization.k8s.io/coxswain-secret-reader created
secret/git-cred labeled
[ok L265.sh]
```

### 4. The first Loop

```text
# sha: dfae5ffa38e035604d825719fe6fc6d27fee17c1
=== QUICKSTART.md:L296 (14:40:34)
$ kubectl -n quickstart create secret generic model-creds \
$   --from-literal=model-key=not-needed
$ kubectl -n quickstart label secret model-creds coxswain.io/usable=true
secret/model-creds created
secret/model-creds labeled
[ok L296.sh]

=== QUICKSTART.md:L310 (14:40:34)
$ apiVersion: coxswain.wattu.com/v1alpha1
$ kind: Loop
$ metadata:
$   name: loop-sample
$   namespace: quickstart              # FILL: the namespace of §3
$ spec:
$   goal: |
$     Create a Go module named fib with no external dependencies.
$     Add fib.go with a function Fib(n int) int that returns the nth Fibonacci
$     number (Fib(0)=0, Fib(1)=1).
$     Add fib_test.go with a test that checks Fib(0)=0, Fib(1)=1, Fib(6)=8 and
$     Fib(10)=55.
$     Commit only go.mod, fib.go and fib_test.go.
$   workspace:
$     repo: "https://github.com/papawattu/coxswain-sandbox.git"   # FILL: YOUR repo, not a placeholder
$     ref: "main"
$     gitCredentialSecret: git-cred     # the Secret from §3
$   agent:
$     endpointSecretRef: model-creds    # the Secret above (key model-key)
$     modelEndpoint: "192.168.1.20:8000"    # FILL: your model server, host:port, no scheme (plain HTTP)
$     model: "qwen3.8-27b"             # FILL: the model name your server serves
$   delivery:
$     mode: PullRequest
$   verify:
$     preset: none                      # this Loop creates go.mod and a test (see below)
$     acceptanceChecks:
$       - "go test ./..."
$   loop:
$     maxIterations: 3
(saved as my-loop.yaml)
[ok L310.yaml]

=== QUICKSTART.md:L350 (14:40:34)
$ kubectl apply -f my-loop.yaml
$ kubectl -n quickstart wait loop/loop-sample --for=jsonpath='{.status.phase}'=Succeeded --timeout=60m
$ kubectl -n quickstart get loop loop-sample
loop.coxswain.wattu.com/loop-sample created
loop.coxswain.wattu.com/loop-sample condition met
NAME          PHASE       ITERATION   JUDGE   AGE
loop-sample   Succeeded   0                   3m56s
[ok L350.sh]
```

### 5. The result

```text
# sha: dfae5ffa38e035604d825719fe6fc6d27fee17c1
=== QUICKSTART.md:L529 (14:44:30)
$ go build -o kubectl-cox ./cmd/kubectl-cox
$ install -D -m 0755 kubectl-cox ~/.local/bin/kubectl-cox    # any directory on PATH
$ kubectl cox --help
[... output cut ...]
Drive coxswain Loops (kubectl plugin: kubectl cox)
[... output cut ...]
  cox [command]
[... output cut ...]
[ok L529.sh]

=== QUICKSTART.md:L547 (14:45:03)
$ kubectl cox -n quickstart describe loop-sample
$ kubectl cox -n quickstart history loop-sample
$ kubectl cox -n quickstart plan loop-sample
$ kubectl cox -n quickstart logs loop-sample --component deliver
Name:         loop-sample
Namespace:    quickstart
Phase:        Succeeded
DesiredPhase: Succeeded
Iteration:    0
[... output cut ...]
Base commit:  a0422371094b
Verified:     c73b8fbb1398
[... output cut ...]
  SecretsUsable          True    reason=OptedIn
[... output cut ...]
  PolicyEnforced         True    reason=Enforcing
[... output cut ...]
  NetworkEnforced        False   reason=EnforcementDisabled
[... output cut ...]
  PolicyBlocked          Unknown reason=AuditStreamNoAlerts
[... output cut ...]
  ModelAvailable         True    reason=Recovered
[... output cut ...]
  CanarySkipped          True    reason=CanaryNotApplicable
[... output cut ...]
  VerifySuspicious       False   reason=NoSubversionPattern
[... output cut ...]
  Delivered              True    reason=Delivered
      delivered c73b8fbb139804ac4f10d5e8b2cd1bdc0bb5bac2 to branch coxswain/loop-sample-37c94560; PR 64 open
  MemoryWriteDone        True    reason=MemoryWriteSkipped
[... output cut ...]
  BudgetReadingStale     True    reason=UsageReadFailed
[... output cut ...]
  active:     4m6s (no cap)
  tokens:     23913
[... output cut ...]
  readFails:  25
[... output cut ...]
  branch:     coxswain/loop-sample-37c94560
  pr:         #64
  url:        https://github.com/papawattu/coxswain-sandbox/pull/64
[... output cut ...]
Loop:       loop-sample
Phase:      Succeeded
Iteration:  0
[... output cut ...]
Verify-failure history (stallHistory, last 10):
  <none>
[... output cut ...]
PLAN.md
[... output cut ...]
**Goal:** Add a Go module `fib` with a `Fib` function and its test, then commit only `go.mod`, `fib.go`, and `fib_test.go`.
[... output cut ...]
deliver push: closed superseded PR 63 (an earlier instance of Loop loop-sample)
deliver push: created PR 64 for coxswain/loop-sample-37c94560
[ok L547.sh]
[... output cut ...]
```

## Final state

The `Judge` column is empty because this Loop has no Judge.

```text
# sha: dfae5ffa38e035604d825719fe6fc6d27fee17c1 (guide); operator v0.3.10; kind-proof-2; 2026-12-27T14:45:42Z
# $ kubectl -n quickstart get loop
NAME          PHASE       ITERATION   JUDGE   AGE
loop-sample   Succeeded   0                   5m8s
```

Verify, from the pod's own logs and exit codes:

```text
# sha: dfae5ffa38e035604d825719fe6fc6d27fee17c1 (guide); operator v0.3.10; kind-proof-2; 2026-12-27T14:45:42Z
## clone-base
clone-base ok
## import-agent
7e5e4a2d675ae7e291527f4f4f3aa4c3bfb80915
Previous HEAD position was a042237 seed lessons.json with a keep-lesson and a drop-marker lesson (P5c kind evidence)
HEAD is now at c73b8fb Add fib module with Fib function and tests
import-agent ok
## tamper
diffhash: a479c0fb112aba6d82a37853b2f56683d7f5682f6875502450c2124e46a273f4
tamper: clean (no protected paths)
## artifact
artifact: clean
## scan-prep
scan-prep: done
## scan
{"v":1,"files":2,"hits":[],"errors":[]}
## check-0
ok  	fib	0.004s
clone-base exit 0
import-agent exit 0
tamper exit 0
artifact exit 0
scan-prep exit 0
scan exit 0
check-0 exit 0
```

The pull request is `papawattu/coxswain-sandbox` number 64. It is a draft and
adds three files: `go.mod`, `fib.go` and `fib_test.go`.

## What this run does not show

- **Network enforcement.** kind's default CNI does not enforce NetworkPolicy, so
  the guide sets `--allow-unenforced-network`. The Loop shows
  `NetworkEnforced=False`.
- **Checks against the agent's own test.** The Loop sets `preset: none`, so
  the canary was skipped, and the agent wrote the only test.
- **Blocked actions.** `PolicyBlocked` is `Unknown`: no KubeArmor alert reached
  the operator.
- **Token use at the end.** `BudgetReadingStale` is `True`: the operator could
  no longer read the usage endpoint of the model proxy. The last reading is from
  14:44:25Z, and the Loop was `Succeeded` by 14:44:30Z.
- **Other platforms.** Only amd64 was used.

## What the first run found

A first run, on the cluster `kind-proof`, found the faults below. Each fix is its
own commit in pull request #725, which adds this file. The run above
started again from the top, on a new cluster, with all of them in the guide.

| Fault in the guide | What happened | Fix |
|---|---|---|
| Three places named `v0.3.0` | found by reading | they name `v0.3.10` |
| The goal needed a repo with a failing test, no step created the namespace, and `~` in `--from-file=password=~/...` is not expanded | found by reading | a goal for a new repo, a `create namespace` step, `$HOME` in the path |
| No list of tools; the cluster had no name of its own; no command waited for the Loop | found by reading | a list, `KIND_CLUSTER` and `kubectl wait` |
| buildx was not listed | `make kind-up` ended with exit 2: `the buildx component is missing or broken` | buildx is in the list |
| The first Loop creates `go.mod` and a test, which the default preset protects | the Loop ended as `Failed`, reason `TamperedVerify`: `protected paths changed: fib_test.go go.mod` (T-113-D5) | the Loop sets `preset: none`, and the guide says what that gives up |
| The `kubectl cox` list could not be pasted | found by reading | a block for the first Loop, apart from the list |

## A fault in the release

The deliver Job of this run closed pull request 63 as "an earlier instance of
Loop loop-sample". That is wrong. Pull request 63 came from a different Loop,
`loop-sample-2`, which tested the `preset: none` fix on `kind-proof`. The Job
closes every open pull request whose branch starts with the Loop's name and a
hyphen (`ref.startswith(prefix + "-")` in
`internal/controller/loop_deliver_job.go`), so `loop-sample` also matches
`loop-sample-2`. It did not affect the result of this run. Pull request #725 does
not fix it; task T-137 does.

## Evidence

The full files are in `.samples/t106/` on the devbox, which is not in git:
`run1/` (first run and `loop-sample-2`), `run2/` (this run: transcripts, `guide-diff.txt` and
`evidence/`), and `tools/` (the scripts that pasted the blocks and made the
comparison).
