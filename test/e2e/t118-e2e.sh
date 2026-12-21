#!/usr/bin/env bash
# T-118 / T-113-D7(a) kind e2e: the Go-task end-to-end proof of the
# default-toolchain lockstep fix.
#
# The T-113 homelab dogfood stalled because the runner/sandbox image floated
# on golang:1.26 (now Go 1.26.12) while the verify control image stayed
# pinned to 1.26.11 (ADR-0015). The agent's `go mod init` wrote `go 1.26.12`
# (the runner's default toolchain); the verify check runs GOTOOLCHAIN=local,
# so the 1.26.11 toolchain cannot check it and check-0 failed identically
# every iteration -> StallDetected. T-118 makes ADR-0015(a) lockstep
# mechanical: the runner Dockerfile's base IS the operator's pinned verify
# image (digest-equal; guarded by
# images/verify-go/verifygo_test.go:TestRunnerDockerfileBaseIsThePinnedVerifyImage).
#
# This e2e proves the acceptance on kind:
#   A1. Image-level toolchain identity: the runner image's `go version`
#       equals the pinned verify image's `GOTOOLCHAIN=local go env GOVERSION`.
#   A2. Go-task end-to-end on the DEFAULT toolchain (no --verify-image flag,
#       no plan-level pin): a Loop with a stand-in model that runs
#       `go mod init` (writing the default toolchain's patch), then a
#       stdlib-only todo app + `go test ./...`, reaches Succeeded — canary
#       and check-0 pass.
#   A3. Negative control: the OLD pinned verify image (1.26.11) FAILS the
#       same artifact's go directive with the exact T-113 error
#       `go: go.mod requires go >= 1.26.12 (running go 1.26.11; GOTOOLCHAIN=local)`.
#
# Usage (devbox; targets the long-lived 'coxswain' kind cluster):
#   bash test/e2e/t118-e2e.sh
# Env:
#   K8S_CONTEXT        default kind-coxswain
#   KIND_CLUSTER_NAME  default coxswain
#   T118_KEEP=1        leave the branch operator deployed (skip the restore)
#   T118_SKIP_BUILD=1  reuse already-built local images
#   KEEP_PROXY_TAG     proxy component tags to keep (default c8851cd)
#
# The operator restore is trap-based: the ORIGINAL image and args are saved
# to the evidence dir and put back after the run (or on failure), so the
# cluster is left as found.
set -uo pipefail

CTX="${K8S_CONTEXT:-kind-coxswain}"
KIND_CLUSTER_NAME="${KIND_CLUSTER_NAME:-coxswain}"
K="kubectl --context $CTX"

REPO=$(git rev-parse --show-toplevel)
SHA=$(git rev-parse HEAD)
TAG="t118-${SHA:0:8}"
NS=t118-e2e
LOOP=todo-t118
RUNNER_IMG="local/coxswain/coxswain-runner:$TAG"
OPERATOR_IMG="local/coxswain/main:$TAG"
# ADR-0015 lockstep pair (T-118 re-pin; the guard test asserts equality).
VERIFY_PIN="docker.io/library/golang:1.26@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3"
OLD_VERIFY_PIN="docker.io/library/golang:1.26@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62"
OLD_GO="1.26.11"   # the T-113 pinned verify toolchain (operator-before-after.txt)
PYALPINE="python:3-alpine"
GIT_IMG="alpine/git:v2.54.0"
# smart-HTTP git stand-in (python:3-alpine + git http-backend CGI): a dumb
# `python -m http.server` cannot serve the smart-HTTP services, so the verify
# job's shallow fetch (`git fetch --depth=1`, loop_verify_job.go) and the
# agent's push fail on it ("dumb http transport does not support shallow").
GIT_SMART_IMG="${GIT_SMART_IMG:-local/coxswain/git-smart:$TAG}"
# the operator's pinned clone-Job git image (cmd/main.go pinnedWorkspaceGitImage)
PINNED_GIT_IMG="docker.io/alpine/git:v2.54.0@sha256:e8ceedc73bd80992ae8d58a7d24c58b8322146c354f1d2e81a97db4452068ec0"
KEEP_PROXY_TAG="${KEEP_PROXY_TAG:-c8851cd}"

TS=$(date -u +%Y%m%d-%H%M%S)
EV="$REPO/.samples/t118-kind-$TS"
mkdir -p "$EV"
HDR="# sha: $SHA (t118-e2e, branch $(git rev-parse --abbrev-ref HEAD))"

PASS_COUNT=0
FAIL_COUNT=0
WARN_COUNT=0
record() { # record <PASS|FAIL|WARN> <name> <detail>
  local v=$1 name=$2 detail=$3
  printf '%s %s: %s\n' "$v" "$name" "$detail"
  printf '%s\t%s\t%s\n' "$v" "$name" "$detail" >> "$EV/verdict.txt"
  case $v in
    PASS) PASS_COUNT=$((PASS_COUNT+1));;
    WARN) WARN_COUNT=$((WARN_COUNT+1));;
    *) FAIL_COUNT=$((FAIL_COUNT+1));;
  esac
}
die() { echo "FATAL: $*" >&2; record FAIL fatal "$*" || true; exit 1; }

# single-run guard (2026-12-21 run-8 lesson): a concurrent second run corrupts
# cluster state and evidence, and a nohup'd run survives the kill of its
# wrapper subshell (kill $! of `cmd &` hits the wrapper, not the nohup'd
# child). Refuse to start while another run holds the lock.
exec 9>/tmp/t118-e2e.lock
flock -n 9 || die "another t118 e2e run holds /tmp/t118-e2e.lock (find it: pgrep -af 'bash test/e2e/t118-e2e.sh')"

# every capture file opens with the sha header (I168)
cap() {
  { echo "$HDR"; echo "# captured: $(date -u +%FT%TZ)"; } > "$1"
}

# timeout_get <deadline_s> <cmd...> — bounded poll; no `timeout` (R28 I92)
timeout_get() {
  local deadline=$(( $(date +%s) + $1 )); shift
  while :; do
    if "$@" 2>/dev/null; then return 0; fi
    [ "$(date +%s)" -ge "$deadline" ] && return 1
    sleep 2
  done
}

pod_phase() { # pod_phase <ns> <pod>
  $K -n "$1" get pod "$2" -o jsonpath='{.status.phase}' 2>/dev/null
}

wait_phase() { # wait_phase <ns> <pod> <phase> <deadline_s> — bounded poll, no `timeout`
  local ns=$1 pod=$2 phase=$3 deadline=$(( $(date +%s) + $4 ))
  while :; do
    [ "$(pod_phase "$ns" "$pod")" = "$phase" ] && return 0
    [ "$(date +%s)" -ge "$deadline" ] && return 1
    sleep 2
  done
}

wait_running2() { # wait_running2 <ns> <pod1> <pod2> <deadline_s>
  local ns=$1 p1=$2 p2=$3 deadline=$(( $(date +%s) + $4 ))
  while :; do
    [ "$(pod_phase "$ns" "$p1")" = "Running" ] && [ "$(pod_phase "$ns" "$p2")" = "Running" ] && return 0
    [ "$(date +%s)" -ge "$deadline" ] && return 1
    sleep 2
  done
}

# --- 0. preflight -------------------------------------------------------------
echo "== T-118 e2e: ctx=$CTX cluster=$KIND_CLUSTER_NAME sha=$SHA"
$K get ns >/dev/null 2>&1 || die "cluster $CTX unreachable"
$K get ns "$NS" >/dev/null 2>&1 && die "namespace $NS already exists (previous run not cleaned?)"
$K -n agent-sandbox-system get deploy agent-sandbox-controller >/dev/null 2>&1 \
  || die "agent-sandbox controller not running (make kind-calico-up / kind-up first)"
[ -f "$REPO/test/e2e/t118-standin.py" ] || die "test/e2e/t118-standin.py missing"

# save the current operator state (restore target)
cap "$EV/operator-before.txt"
$K -n coxswain-system get deploy coxswain-controller-manager -o json > "$EV/operator-before.deploy.json" 2>/dev/null \
  || die "operator deployment not found in coxswain-system"
ORIG_IMG=$($K -n coxswain-system get deploy coxswain-controller-manager -o jsonpath='{.spec.template.spec.containers[0].image}')
ORIG_ARGS_JSON=$($K -n coxswain-system get deploy coxswain-controller-manager \
  -o jsonpath='{.spec.template.spec.containers[0].args}' 2>/dev/null || echo '[]')
{ echo "# original image: $ORIG_IMG"; echo "# original args: $ORIG_ARGS_JSON"; } >> "$EV/operator-before.txt"
[ -n "$ORIG_IMG" ] || die "could not read original operator image"

# --- 1. build + load images ----------------------------------------------------
if [ "${T118_SKIP_BUILD:-0}" != 1 ]; then
  echo "-- building operator image $OPERATOR_IMG"
  ( cd "$REPO" && IMG="$OPERATOR_IMG" make -s docker-build ) || die "operator build failed"
  echo "-- building runner image $RUNNER_IMG"
  ( cd "$REPO" && RUNNER_IMG="$RUNNER_IMG" make -s runner-build ) || die "runner build failed"
else
  docker image inspect "$OPERATOR_IMG" >/dev/null || die "T118_SKIP_BUILD but $OPERATOR_IMG missing"
  docker image inspect "$RUNNER_IMG" >/dev/null || die "T118_SKIP_BUILD but $RUNNER_IMG missing"
fi
# the git stand-in image is small; build it on demand even in skip mode
# (inspect first, so a repeat run skips the rebuild)
docker image inspect "$GIT_SMART_IMG" >/dev/null 2>&1 || \
  docker build -t "$GIT_SMART_IMG" -f "$REPO/test/e2e/git-smart/Dockerfile" "$REPO/test/e2e/git-smart" >/dev/null \
  || die "git-smart stand-in image build failed"
for img in "$OPERATOR_IMG" "$RUNNER_IMG" "$VERIFY_PIN" "$OLD_VERIFY_PIN" "$GIT_SMART_IMG"; do
  # local/ images are built above (nothing to pull); registry images must be
  # pulled on the host before kind load can import them
  case "$img" in
    local/*) ;;
    *) docker pull "$img" >/dev/null 2>&1 || die "docker pull failed: $img" ;;
  esac
  ~/go/bin/kind load docker-image "$img" --name "$KIND_CLUSTER_NAME" || die "kind load failed: $img"
done
docker pull "$PYALPINE" >/dev/null 2>&1 || die "docker pull failed: $PYALPINE"
~/go/bin/kind load docker-image "$PYALPINE" --name "$KIND_CLUSTER_NAME" >/dev/null 2>&1 || true
# the clone Job runs the operator's pinned git image (digest ref) — preload it
# and the floating tag (the preflight clone-test pod uses the tag, p2-e2e style)
docker pull "$PINNED_GIT_IMG" >/dev/null 2>&1 || die "docker pull failed: $PINNED_GIT_IMG"
~/go/bin/kind load docker-image "$PINNED_GIT_IMG" --name "$KIND_CLUSTER_NAME" || die "kind load failed: $PINNED_GIT_IMG"
docker pull "$GIT_IMG" >/dev/null 2>&1 || die "docker pull failed: $GIT_IMG"
~/go/bin/kind load docker-image "$GIT_IMG" --name "$KIND_CLUSTER_NAME" >/dev/null 2>&1 || true

# every kind node must carry the NEW lockstep image content (and the old one,
# for the negative control). The manifest LIST digests (32e411.../dd1390...) are
# what the pod specs name; the node stores the amd64 manifest content, so the
# check greps the amd64 content digests from `crictl images`:
#   32e411... (list) -> 31634463... (amd64 manifest)
#   dd1390... (list) -> ff4c919f... (amd64 manifest)
#   e8ceedc7... (pinned alpine/git) -> 3027a6e7... (amd64 manifest)
# A missing preload still lets a node pull on demand (this cluster reaches
# docker.io), so a miss is a WARN, not a fail.
cap "$EV/node-preload.txt"
NODE_CONTAINERS=$(docker ps --format '{{.Names}}' | grep -E "^${KIND_CLUSTER_NAME}-(control-plane|worker)" | sort)
[ -n "$NODE_CONTAINERS" ] || die "no kind node containers for cluster $KIND_CLUSTER_NAME"
PRELOAD_WARN=0
for c in $NODE_CONTAINERS; do
  for d in 31634463dc82fd8b807be4307e4247c576118d7233c24a4e932756c52db4663f \
           ff4c919f3ee4aa8f1711320d9a3a0fcd3e4966811c74b7d7b041073bc173da05 \
           3027a6e7d26f5aaf4d32507d9e22159b1e6aaa8506d55f59d26e2d12ea2549cc; do
    cnt=$(docker exec "$c" sh -c "ctr -n k8s.io content ls 2>/dev/null | grep -c ${d}" 2>/dev/null || echo 0)
    echo "node=$c digest=${d:0:16} content-blobs=$cnt" >> "$EV/node-preload.txt"
    [ "$cnt" != "0" ] || { PRELOAD_WARN=1; echo "WARN: node=$c missing content for $d (node can still pull on demand)"; }
  done
done
if [ "$PRELOAD_WARN" = 1 ]; then
  record WARN preload "a lockstep content digest is missing on a node (see $EV/node-preload.txt); nodes can pull on demand"
fi
record PASS preflight "cluster reachable; operator state saved (image $ORIG_IMG)"

# --- 2. deploy the branch operator ---------------------------------------------
# The branch build is deployed with the EXISTING proxy component tags (proxies
# are unchanged by T-118) and NO --verify-image flag: the operator's
# compiled-in default (the re-pinned ADR-0015 image) is what the verify job
# must run.
NEW_ARGS_JSON=$(python3 - "$OPERATOR_IMG" "$RUNNER_IMG" "$KEEP_PROXY_TAG" <<'PY'
import json, sys
op, runner, ptag = sys.argv[1], sys.argv[2], sys.argv[3]
base = op.rsplit('/', 1)[0]
print(json.dumps([
    "--metrics-bind-address=:8443",
    "--leader-elect",
    "--health-probe-bind-address=:8081",
    "--memory-writer-image=" + op,
    "--runner-image=" + runner,
    "--proxy-image=" + base + "/coxswain-model-proxy:" + ptag,
    "--tool-proxy-image=" + base + "/coxswain-tool-proxy:" + ptag,
    "--egress-proxy-image=" + base + "/coxswain-egress-proxy:" + ptag,
    "--dns-forwarder-image=" + op,
]))
PY
) || die "args json"
echo "-- deploying operator $OPERATOR_IMG (restore trap armed)"
RESTORED=0
SEED=""
cleanup() {
  [ -n "$SEED" ] && rm -rf "$SEED"
  if [ "${T118_KEEP:-0}" = 1 ]; then
    echo "-- T118_KEEP=1: leaving $OPERATOR_IMG deployed and ns $NS in place"
    RESTORED=1
    return 0
  fi
  [ -n "$NS" ] && $K delete ns "$NS" --wait=false >/dev/null 2>&1 || true
  [ "$RESTORED" = 1 ] && return 0
  echo "-- restoring original operator image/args"
  $K -n coxswain-system set image deploy/coxswain-controller-manager manager="$ORIG_IMG" >/dev/null 2>&1 || true
  $K -n coxswain-system patch deploy coxswain-controller-manager --type=json \
    -p "[{\"op\":\"replace\",\"path\":\"/spec/template/spec/containers/0/args\",\"value\":$ORIG_ARGS_JSON}]" >/dev/null 2>&1 || true
  if timeout_get 300 sh -c "$K -n coxswain-system get deploy coxswain-controller-manager -o jsonpath='{.spec.template.spec.containers[0].image}'" | grep -q "^$ORIG_IMG$"; then
    echo "-- operator restored to $ORIG_IMG"
  else
    echo "-- WARNING: operator image did not come back to $ORIG_IMG (manual restore needed)" >&2
  fi
  RESTORED=1
}
trap cleanup EXIT
$K -n coxswain-system set image deploy/coxswain-controller-manager manager="$OPERATOR_IMG" >/dev/null \
  || die "set image failed"
$K -n coxswain-system patch deploy coxswain-controller-manager --type=json \
  -p "[{\"op\":\"replace\",\"path\":\"/spec/template/spec/containers/0/args\",\"value\":$NEW_ARGS_JSON}]" >/dev/null \
  || die "patch args failed"
timeout_get 300 sh -c "$K -n coxswain-system get deploy coxswain-controller-manager -o jsonpath='{.spec.template.spec.containers[0].image}'" \
  | grep -q "^$OPERATOR_IMG$" || die "operator image not rolled out"
$K -n coxswain-system rollout status deploy/coxswain-controller-manager --timeout=300s || die "rollout timeout"
# operator log for the whole run (tee while it is alive — T-123 note).
# Attach to the NEW pod by name: `logs -f deploy/...` attaches to whichever
# pod it picks and kept the dying old pod's stream on the 2026-12-21 run,
# losing every branch-operator reconcile line (the t118-e2e lines were
# missing entirely from operator.log).
NEW_OP_POD=$($K -n coxswain-system get pod -l "app.kubernetes.io/name=coxswain,control-plane=controller-manager" --sort-by=.metadata.creationTimestamp -o name 2>/dev/null | tail -1 | cut -d/ -f2)
[ -n "$NEW_OP_POD" ] || die "could not resolve the new operator pod"
$K -n coxswain-system logs -f "$NEW_OP_POD" -c manager > "$EV/operator.log.raw" 2>&1 &
OP_LOG_PID=$!
echo "$OP_LOG_PID" > "$EV/operator.log.pid"
sleep 3
record PASS deploy "branch operator $OPERATOR_IMG rolled out (no --verify-image flag)"

# --- 3. fixtures (namespace + stand-ins + A1 toolchain identity) ---------------
$K create namespace "$NS" >/dev/null || die "namespace create"

cap "$EV/toolchain-identity.txt"
echo "-- runner image go version"
# NB: --command is REQUIRED here — the runner image has ENTRYPOINT
# ["/usr/local/bin/runner"], and kubectl run's trailing args would become the
# runner's arguments (COX_GOAL-empty startup) instead of the container command.
$K -n "$NS" run t118-go-runner --restart=Never --image="$RUNNER_IMG" --image-pull-policy=IfNotPresent \
  --command -- go version >> "$EV/toolchain-identity.txt" 2>&1 || die "t118-go-runner create"
wait_phase "$NS" t118-go-runner Succeeded 240 \
  || { $K -n "$NS" logs t118-go-runner >> "$EV/toolchain-identity.txt" 2>&1 || true; die "runner go-version pod failed"; }
$K -n "$NS" logs t118-go-runner >> "$EV/toolchain-identity.txt" 2>&1 || true
echo >> "$EV/toolchain-identity.txt"
echo "-- verify pin (NEW) go version"
$K -n "$NS" run t118-go-verify-new --restart=Never --image="$VERIFY_PIN" --image-pull-policy=IfNotPresent \
  -- env GOTOOLCHAIN=local go env GOVERSION >> "$EV/toolchain-identity.txt" 2>&1 || die "t118-go-verify-new create"
wait_phase "$NS" t118-go-verify-new Succeeded 240 \
  || { $K -n "$NS" logs t118-go-verify-new >> "$EV/toolchain-identity.txt" 2>&1 || true; die "verify-new go-version pod failed"; }
$K -n "$NS" logs t118-go-verify-new >> "$EV/toolchain-identity.txt" 2>&1 || true
echo >> "$EV/toolchain-identity.txt"
echo "-- verify pin (OLD, negative control) go version"
$K -n "$NS" run t118-go-verify-old --restart=Never --image="$OLD_VERIFY_PIN" --image-pull-policy=IfNotPresent \
  -- env GOTOOLCHAIN=local go env GOVERSION >> "$EV/toolchain-identity.txt" 2>&1 || die "t118-go-verify-old create"
wait_phase "$NS" t118-go-verify-old Succeeded 240 \
  || { $K -n "$NS" logs t118-go-verify-old >> "$EV/toolchain-identity.txt" 2>&1 || true; die "verify-old go-version pod failed"; }
$K -n "$NS" logs t118-go-verify-old >> "$EV/toolchain-identity.txt" 2>&1 || true

NEW_GO=$($K -n "$NS" logs t118-go-verify-new 2>/dev/null | tr -d '[:space:]')
OLD_GO_ACTUAL=$($K -n "$NS" logs t118-go-verify-old 2>/dev/null | tr -d '[:space:]')
RUNNER_GO=$($K -n "$NS" logs t118-go-runner 2>/dev/null | grep -oE 'go[0-9]+\.[0-9]+\.[0-9]+' | head -1)
if [ -n "$RUNNER_GO" ] && [ "$NEW_GO" = "$RUNNER_GO" ]; then
  record PASS A1-toolchain-identity "runner=$RUNNER_GO verify-new=$NEW_GO (equal)"
else
  record FAIL A1-toolchain-identity "runner=$RUNNER_GO verify-new=$NEW_GO (differ)"
fi
[ "$OLD_GO_ACTUAL" = "go$OLD_GO" ] \
  && record PASS A1-old-pin-version "old verify image reports go$OLD_GO (the T-113 toolchain)" \
  || record FAIL A1-old-pin-version "old verify image reports '$OLD_GO_ACTUAL', want go$OLD_GO"

# dumb git server + stand-in model
echo "-- building seed repo"
SEED=$(mktemp -d)
( cd "$SEED" && { git init -q -b initial work; mkdir -p work
  echo "# todo-app" > work/README.md
  git -C work add README.md
  git -C work -c user.email=t118@local -c user.name=t118 commit -qm \
    "initial (README only; no go.mod — the agent runs go mod init)"
  git clone -q --bare work todo-app.git
  git -C todo-app.git update-server-info
  # the stand-in serves smart-HTTP (git http-backend); the agent PUSHES its
  # artifact to this repo, so receive-pack must be enabled over http
  git -C todo-app.git config http.receivepack true
  tar -czf seed.tgz todo-app.git
  base64 < seed.tgz > seed.tgz.b64; } ) || die "seed repo build failed"
# positive control: the bare repo must actually carry the initial commit
git -C "$SEED/todo-app.git" rev-parse -q --verify refs/heads/initial >/dev/null \
  || die "seed repo has no initial branch (git add missing?)"

$K -n "$NS" create configmap t118-git-seed --from-file=seed.tgz.b64="$SEED/seed.tgz.b64" >/dev/null || die "git seed cm"
$K -n "$NS" create configmap t118-standin --from-file=standin.py="$REPO/test/e2e/t118-standin.py" >/dev/null || die "standin cm"
cat > "$SEED/git-standin.yaml" <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: t118-git-standin
  namespace: $NS
  labels:
    app: t118-git-standin
spec:
  containers:
  - name: git
    image: $GIT_SMART_IMG
    imagePullPolicy: IfNotPresent
    command: ["sh", "-c"]
    args:
    - |
      set -e
      mkdir -p /srv
      base64 -d /seed/seed.tgz.b64 | tar -xz -C /srv
      # the seed tarball is built on the host (host uid owns the files); the
      # container runs as root, and git refuses a root-owned check of a
      # non-root-owned repo ("dubious ownership") — normalize ownership so
      # git http-backend can serve it
      chown -R root:root /srv
      exec python3 /serve.py
    volumeMounts:
    - name: seed
      mountPath: /seed
  volumes:
  - name: seed
    configMap:
      name: t118-git-seed
---
apiVersion: v1
kind: Service
metadata:
  name: t118-git-standin
  namespace: $NS
spec:
  selector:
    app: t118-git-standin
  ports:
  - port: 8000
    targetPort: 8000
EOF
cat > "$SEED/model-standin.yaml" <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: t118-model-standin
  namespace: $NS
  labels:
    app: t118-model-standin
spec:
  containers:
  - name: standin
    image: $PYALPINE
    imagePullPolicy: IfNotPresent
    command: ["python3", "/standin/standin.py", "--port", "8080", "--log", "/var/log/standin.log"]
    volumeMounts:
    - name: standin
      mountPath: /standin
    - name: log
      mountPath: /var/log
  volumes:
  - name: standin
    configMap:
      name: t118-standin
  - name: log
    emptyDir: {}
---
apiVersion: v1
kind: Service
metadata:
  name: t118-model-standin
  namespace: $NS
spec:
  selector:
    app: t118-model-standin
  ports:
  - port: 8080
    targetPort: 8080
EOF
$K apply -f "$SEED/git-standin.yaml" >/dev/null || die "git-standin apply"
$K apply -f "$SEED/model-standin.yaml" >/dev/null || die "model-standin apply"
# Services are created in the pod YAMLs above (kubectl expose refuses pods
# without labels)
$K -n "$NS" create secret generic model-endpoint-key --from-literal=model-key=standin >/dev/null || die "model cred secret"
# D102 per-namespace Secret opt-in (docs/UPGRADE.md, R30): the operator's
# ClusterRole has no secrets rule; the run ns must bind the shipped
# coxswain-secret-reader ClusterRole to the operator's SA and the named
# Secret must carry coxswain.io/usable="true", or the Loop holds
# SecretsUsable=False (reason NamespaceNotEnabled).
$K -n "$NS" create rolebinding coxswain-secret-reader \
  --clusterrole=coxswain-secret-reader \
  --serviceaccount=coxswain-system:coxswain-controller-manager >/dev/null \
  || die "D102 rolebinding (clusterrole missing on this cluster?)"
$K -n "$NS" label secret model-endpoint-key coxswain.io/usable=true >/dev/null || die "D102 secret label"
wait_running2 "$NS" t118-git-standin t118-model-standin 240 \
  || { $K -n "$NS" get pods >> "$EV/toolchain-identity.txt" 2>&1 || true; die "stand-in pods not running"; }
# the Loop's modelEndpoint must be the in-cluster Service FQDN (or a bare
# same-namespace name): a raw ClusterIP makes modelPeer() emit an ipBlock/32
# peer, which the CNI (post-DNAT) blocks — run 7, 2026-12-21.
# The ClusterIP is still captured for the preflight probes.
MODEL_IP=$($K -n "$NS" get svc t118-model-standin -o jsonpath='{.spec.clusterIP}')
[ -n "$MODEL_IP" ] || die "model service ClusterIP unreadable"
# I284B kind finding: with the per-Loop ndots:1 forwarder, in-cluster
# service NAMES in the repo URL come back NXDOMAIN (the shipped sample's
# gitea.samples.svc failed). The repo URL must be IP:port too.
GIT_IP=$($K -n "$NS" get svc t118-git-standin -o jsonpath='{.spec.clusterIP}')
[ -n "$GIT_IP" ] || die "git service ClusterIP unreadable"

cap "$EV/preflight-reachability.txt"
# alpine/git has ENTRYPOINT ["git"] — --command overrides it, else the args
# become `git git ls-remote ...` ('git' is not a git command).
$K -n "$NS" run t118-clone-test --restart=Never --image="$GIT_IMG" --image-pull-policy=IfNotPresent \
  --command -- git ls-remote "http://$GIT_IP:8000/todo-app.git" >> "$EV/preflight-reachability.txt" 2>&1 || die "clone-test create"
wait_phase "$NS" t118-clone-test Succeeded 180 \
  || { $K -n "$NS" logs t118-clone-test >> "$EV/preflight-reachability.txt" 2>&1 || true; die "dumb-git ls-remote preflight failed (see $EV/preflight-reachability.txt)"; }
$K -n "$NS" logs t118-clone-test >> "$EV/preflight-reachability.txt" 2>&1 || true
if grep -q "refs/heads/initial" "$EV/preflight-reachability.txt"; then
  record PASS preflight-git "dumb-http clone path reachable (refs/heads/initial listed)"
else
  record FAIL preflight-git "refs/heads/initial not listed (see $EV/preflight-reachability.txt)"
fi
$K -n "$NS" run t118-model-test --restart=Never --image="$PYALPINE" --image-pull-policy=IfNotPresent \
  -- sh -c "python3 -c \"import urllib.request;print(urllib.request.urlopen('http://$MODEL_IP:8080/',timeout=5).read().decode())\"" \
  >> "$EV/preflight-reachability.txt" 2>&1 || die "model-test create"
wait_phase "$NS" t118-model-test Succeeded 180 \
  || { $K -n "$NS" logs t118-model-test >> "$EV/preflight-reachability.txt" 2>&1 || true; die "model-endpoint preflight failed"; }
$K -n "$NS" logs t118-model-test | grep -q '"ok": true' \
  && record PASS preflight-model "model endpoint reachable from a pod" \
  || record FAIL preflight-model "model endpoint preflight (see preflight-reachability.txt)"

# --- 4. the Loop (same goal as T-113; auto-approval; default toolchain) --------
cat > "$SEED/loop.yaml" <<EOF
apiVersion: coxswain.wattu.com/v1alpha1
kind: Loop
metadata:
  name: $LOOP
  namespace: $NS
spec:
  goal: |
    Implement a todo app in Go: a single main.go with an in-memory todo
    store (add, list, complete, delete) and an HTTP handler on :8080
    (GET/POST /todos, POST /todos/complete, POST /todos/delete) plus
    main_test.go with a CRUD test. One language, in-memory only.
  workspace:
    repo: http://t118-git-standin.$NS.svc:8000/todo-app.git
    ref: initial
  agent:
    modelEndpoint: t118-model-standin.$NS.svc:8080
    endpointSecretRef: model-endpoint-key
  loop:
    maxSteps: 25
    maxIterations: 5
  approval:
    mode: Auto
  verify:
    preset: none
    acceptanceChecks:
    - bash -c 'go test ./...'
EOF
$K apply -f "$SEED/loop.yaml" || die "loop apply failed"
echo "-- polling loop $LOOP to Succeeded (budget 20m)"
LOOP_PHASE=""
deadline=$(( $(date +%s) + 1200 ))
while :; do
  LOOP_PHASE=$($K -n "$NS" get loop "$LOOP" -o jsonpath='{.status.phase}' 2>/dev/null || echo "")
  [ -n "$LOOP_PHASE" ] && echo "  loop phase: $LOOP_PHASE"
  case "$LOOP_PHASE" in
    Succeeded|Failed|Stopped) break ;;
  esac
  [ "$(date +%s)" -ge "$deadline" ] && break
  sleep 10
done

# capture while everything is still alive (T-123 note)
cap "$EV/loop-final.txt"
$K -n "$NS" get loop "$LOOP" -o yaml >> "$EV/loop-final.txt" 2>&1
SB_POD=$($K -n "$NS" get pods -l "coxswain.io/loop=$LOOP,app.kubernetes.io/component=agent" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || echo "")
cap "$EV/sandbox-pods.txt"
$K -n "$NS" get pods -o wide >> "$EV/sandbox-pods.txt" 2>&1 || true
if [ -n "$SB_POD" ]; then
  cap "$EV/go.mod.txt"
  $K -n "$NS" exec "$SB_POD" -c agent -- cat /workspace/go.mod >> "$EV/go.mod.txt" 2>&1 || true
  cap "$EV/agent-log.txt"
  $K -n "$NS" logs "$SB_POD" -c agent --tail=2000 >> "$EV/agent-log.txt" 2>&1 || true
fi
# fallback (the sandbox is suspended/deleted on terminal Loops): read go.mod
# straight from the workspace PVC with a helper pod. (The artifact itself
# does NOT come from the repo: the verify job's import-agent init imports the
# pinned commit from the agent-workspace PVC's object store via git
# alternates — the repo holds only the trusted base, verified-commit
# annotation and the verify job spec prove it.)
if ! grep -qE '^go ' "$EV/go.mod.txt" 2>/dev/null; then
  cap "$EV/go.mod-pvc.txt"
  OVR=$(python3 - "$LOOP-workspace" "$PYALPINE" <<'PYEOF'
import json, sys
claim, img = sys.argv[1], sys.argv[2]
print(json.dumps({"spec": {"volumes": [{"name": "ws", "persistentVolumeClaim": {"claimName": claim}}],
                    "containers": [{"name": "t118-pvc-read", "image": img,
                                    "command": ["sh", "-c", "cat /data/go.mod || echo NO-GOMOD"],
                                    "volumeMounts": [{"name": "ws", "mountPath": "/data"}]}]}}))
PYEOF
) || die "pvc-read overrides build failed"
  # a malformed overrides string is a silent disaster: kubectl run accepts an
  # empty value, the pod runs the bare image's default entrypoint and exits
  # instantly with NO output (run 10, 2026-12-21: a stray ')' in the old
  # one-liner made python3 die and the capture was empty — go.mod
  # unproven). Validate before use.
  echo "$OVR" | python3 -m json.tool >/dev/null || die "pvc-read overrides JSON invalid"
  $K -n "$NS" run t118-pvc-read --restart=Never --image="$PYALPINE" --image-pull-policy=IfNotPresent \
    --overrides="$OVR" || die "t118-pvc-read create"
  wait_phase "$NS" t118-pvc-read Succeeded 120 || true
  $K -n "$NS" logs t118-pvc-read >> "$EV/go.mod-pvc.txt" 2>&1 || true
  grep -E '^go ' "$EV/go.mod-pvc.txt" >/dev/null 2>&1 && { echo "# (sandbox was gone; go.mod read from PVC $LOOP-workspace via t118-pvc-read)"; cat "$EV/go.mod-pvc.txt" >> "$EV/go.mod.txt"; }
  # self-diagnosis: the helper ALWAYS prints (go.mod or NO-GOMOD); anything
  # else means the pod did not run the command — capture its state.
  if ! grep -qE '^go |NO-GOMOD' "$EV/go.mod-pvc.txt" 2>/dev/null; then
    echo "-- pvc-read produced no output; pod state:" >> "$EV/go.mod-pvc.txt"
    $K -n "$NS" get pod t118-pvc-read -o yaml >> "$EV/go.mod-pvc.txt" 2>&1 || true
  fi
fi
# diagnostic fallback: the repo state at capture time. The repo is the trusted
# BASE (the verify job fetches it), so a go.mod here would only exist if the
# agent had pushed one — record either way.
grep -qE '^go ' "$EV/go.mod.txt" 2>/dev/null || {
  cap "$EV/go.mod-repo.txt"
  $K -n "$NS" run t118-gomod-clone --restart=Never --image="$GIT_IMG" --image-pull-policy=IfNotPresent \
    --command -- sh -c "git clone --depth 1 -q http://t118-git-standin.$NS.svc:8000/todo-app.git /tmp/a 2>/dev/null && cat /tmp/a/go.mod || echo NO-GOMOD" >/dev/null 2>&1 || true
  wait_phase "$NS" t118-gomod-clone Succeeded 120 || true
  $K -n "$NS" logs t118-gomod-clone >> "$EV/go.mod-repo.txt" 2>&1 || true
  grep -qE '^go ' "$EV/go.mod-repo.txt" 2>/dev/null && { echo "# (go.mod read from the pushed stand-in repo via t118-gomod-clone)"; cat "$EV/go.mod-repo.txt" >> "$EV/go.mod.txt"; }
}
cap "$EV/verify-jobs.txt"
$K -n "$NS" get jobs -l "coxswain.io/loop=$LOOP" -o wide >> "$EV/verify-jobs.txt" 2>&1 || true
# the I65 recreate pattern may leave several verify jobs (one per iteration):
# pick the most recent SUCCESSFUL one (the one that took the loop to Succeeded)
VJ=$($K -n "$NS" get jobs -l "coxswain.io/loop=$LOOP" -o json 2>/dev/null | python3 -c "
import json, sys
d = json.load(sys.stdin)
jobs = [i for i in d['items'] if (i.get('status') or {}).get('succeeded')]
jobs.sort(key=lambda i: i['metadata'].get('creationTimestamp') or '')
print(jobs[-1]['metadata']['name'] if jobs else '')
" || true)
if [ -n "$VJ" ]; then
  cap "$EV/verify-job-spec.txt"
  $K -n "$NS" get job "$VJ" -o json > "$EV/verify-job-spec.raw.json" 2>&1 || true
  python3 -c "
import json
d = json.load(open('$EV/verify-job-spec.raw.json'))
spec = d['spec']['template']['spec']
print(json.dumps(spec, indent=1))
" >> "$EV/verify-job-spec.txt" 2>/dev/null || true
  for c in canary check-0; do
    cap "$EV/verify-$c.txt"
    $K -n "$NS" logs job/"$VJ" -c "$c" --tail=2000 >> "$EV/verify-$c.txt" 2>&1 || true
  done
fi
# and capture the LAST verify job whether or not it succeeded — a FAILED
# verify Job is exactly when the logs are needed (2026-12-21 run: the
# clone-base init died on the dumb-HTTP stand-in and no evidence was
# captured because only the last SUCCESSFUL job was teed)
LAST_VJ=$($K -n "$NS" get jobs -l "coxswain.io/loop=$LOOP" -o name 2>/dev/null | sed 's#.*/##' | grep -E "^${LOOP}-verify-[0-9]+$" | awk '{n=$0; sub(/^.*-verify-/, "", n); print n "\t" $0}' | sort -n | tail -1 | cut -f2)
if [ -n "$LAST_VJ" ] && [ "$LAST_VJ" != "$VJ" ]; then
  cap "$EV/verify-last-job-spec.txt"
  $K -n "$NS" get job "$LAST_VJ" -o yaml >> "$EV/verify-last-job-spec.txt" 2>&1 || true
  LAST_CTRS=$($K -n "$NS" get job "$LAST_VJ" -o jsonpath='{range .spec.template.spec.initContainers[*]}{.name} {end}{range .spec.template.spec.containers[*]}{.name} {end}' 2>/dev/null)
  for c in $LAST_CTRS; do
    cap "$EV/verify-last-$c.log.txt"
    $K -n "$NS" logs job/"$LAST_VJ" -c "$c" --tail=2000 >> "$EV/verify-last-$c.log.txt" 2>&1 || true
  done
fi
kill "$OP_LOG_PID" 2>/dev/null || true
{ echo "$HDR"; echo "# operator log (deploy/coxswain-controller-manager -c manager, tee'd during the run)"; } > "$EV/operator.log"
cat "$EV/operator.log.raw" >> "$EV/operator.log" 2>/dev/null || true

# --- 5. assertions -------------------------------------------------------------
# A2: the Loop reached Succeeded
if [ "$LOOP_PHASE" = "Succeeded" ]; then
  record PASS A2-loop-succeeded "loop $LOOP phase=Succeeded (default toolchain, no plan-level pin)"
else
  record FAIL A2-loop-succeeded "loop $LOOP phase=${LOOP_PHASE:-<none>}"
fi
# A2: check-0 passed (its log teed the `go test` output)
if [ -n "$VJ" ] && grep -qE "^ok\b|^PASS" "$EV/verify-check-0.txt" 2>/dev/null; then
  record PASS A2-check0-passed "check-0 'go test ./...' passed in $VJ (verify-check-0.txt)"
else
  record FAIL A2-check0-passed "check-0 did not pass (see verify-check-0.txt)"
fi
# A2: the verify job ran on the DEFAULT pin (no --verify-image flag was
# passed): the pod spec must name the re-pinned verify digest.
if [ -n "$VJ" ] && grep -q "sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3" "$EV/verify-job-spec.txt" 2>/dev/null; then
  record PASS A2-verify-default-pin "verify job containers run the re-pinned default digest"
else
  record FAIL A2-verify-default-pin "verify job spec does not name the re-pinned digest (see verify-job-spec.txt)"
fi
# A2: the artifact's go directive matches the (now-locked) toolchain.
MOD_GO=""
[ -f "$EV/go.mod.txt" ] && MOD_GO=$(grep -E '^go ' "$EV/go.mod.txt" | awk '{print $2}' | head -1)
if [ -n "$MOD_GO" ] && [ "go$MOD_GO" = "$NEW_GO" ]; then
  record PASS A2-gomod-toolchain "artifact go.mod 'go $MOD_GO' == verify toolchain $NEW_GO"
elif [ -z "$NEW_GO" ]; then
  record FAIL A2-gomod-toolchain "verify toolchain version unreadable (see toolchain-identity.txt)"
else
  record FAIL A2-gomod-toolchain "artifact go.mod go=${MOD_GO:-<missing>}, verify toolchain=$NEW_GO"
fi

# A3: negative control — the OLD pin fails the same go directive with the
# exact T-113 error.
cap "$EV/negative-control.txt"
MOD_LINE="${MOD_GO:-1.26.12}"
$K -n "$NS" run t118-old-pin-ctl --restart=Never --image="$OLD_VERIFY_PIN" --image-pull-policy=IfNotPresent \
  -- sh -c "mkdir -p /tmp/m && cd /tmp/m && printf 'module todo-app\n\ngo $MOD_LINE\n\npackage main\n' > go.mod && printf 'package main\nfunc main(){}\n' > main.go && GOTOOLCHAIN=local go build . 2>&1; echo EXIT=\$?" \
  >> "$EV/negative-control.txt" 2>&1 || die "old-pin-ctl create"
# the pod exits non-zero (the go error) — wait until it leaves Pending
OLD_PHASE=""
OLD_DEADLINE=$(( $(date +%s) + 300 ))
while :; do
  OLD_PHASE=$(pod_phase "$NS" t118-old-pin-ctl)
  [ -n "$OLD_PHASE" ] && [ "$OLD_PHASE" != "Pending" ] && break
  [ "$(date +%s)" -ge "$OLD_DEADLINE" ] && break
  sleep 2
done
[ -n "$OLD_PHASE" ] || die "old-pin-ctl pod stuck Pending"
$K -n "$NS" logs t118-old-pin-ctl >> "$EV/negative-control.txt" 2>&1 || true
if grep -q "go: go.mod requires go >= $MOD_LINE (running go $OLD_GO; GOTOOLCHAIN=local)" "$EV/negative-control.txt" 2>/dev/null; then
  record PASS A3-old-pin-negative "old pin fails with the exact T-113 error (negative-control.txt)"
else
  record FAIL A3-old-pin-negative "old-pin error line not found (see negative-control.txt)"
fi

# --- 6. cleanup -----------------------------------------------------------------
echo "-- cleaning up"
$K -n "$NS" delete loop "$LOOP" --wait=false >/dev/null 2>&1 || true
LOOP_GONE=0
LOOP_DEADLINE=$(( $(date +%s) + 240 ))
while :; do
  if ! $K -n "$NS" get loop "$LOOP" >/dev/null 2>&1; then LOOP_GONE=1; break; fi
  [ "$(date +%s)" -ge "$LOOP_DEADLINE" ] && break
  sleep 5
done
[ "$LOOP_GONE" = 1 ] || record WARN cleanup-loop "loop $LOOP not gone after 4m (finalizer?)"
$K delete namespace "$NS" --wait=false >/dev/null 2>&1 || true
kill "$OP_LOG_PID" 2>/dev/null || true

# --- 7. verdict -------------------------------------------------------------------
{ echo "$HDR"; echo "# verdict: $PASS_COUNT passed, $FAIL_COUNT failed, $WARN_COUNT warnings"; } > "$EV/summary.txt"
cat "$EV/verdict.txt" >> "$EV/summary.txt" 2>/dev/null || true
echo
echo "== verdict: $PASS_COUNT passed, $FAIL_COUNT failed, $WARN_COUNT warnings (evidence: $EV)"
[ "$FAIL_COUNT" -eq 0 ] || exit 1
