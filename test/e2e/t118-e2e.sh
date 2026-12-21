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
for img in "$OPERATOR_IMG" "$RUNNER_IMG" "$VERIFY_PIN" "$OLD_VERIFY_PIN"; do
  docker pull "$img" >/dev/null 2>&1 || die "docker pull failed: $img"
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

# every kind node must carry the NEW lockstep digest (and the old one, for the
# negative control) — a missing preload would make the verify job's pull flaky
# regardless of the fix.
cap "$EV/node-preload.txt"
NODE_CONTAINERS=$(docker ps --format '{{.Names}}' | grep -E "^k8s_${KIND_CLUSTER_NAME}-(control-plane|worker)" | sort)
[ -n "$NODE_CONTAINERS" ] || die "no kind node containers for cluster $KIND_CLUSTER_NAME"
PRELOAD_OK=1
for c in $NODE_CONTAINERS; do
  for d in 32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3 \
           dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62 \
           e8ceedc73bd80992ae8d58a7d24c58b8322146c354f1d2e81a97db4452068ec0; do
    cnt=$(docker exec "$c" sh -c "ctr -n k8s.io images ls -q | grep -c ${d:0:16}" 2>/dev/null || echo 0)
    echo "node=$c digest=${d:0:16} count=$cnt" >> "$EV/node-preload.txt"
    [ "$cnt" != "0" ] || PRELOAD_OK=0
  done
done
[ "$PRELOAD_OK" = 1 ] || die "a lockstep digest is missing on a node (see $EV/node-preload.txt)"
record PASS preflight "cluster reachable; operator state saved (image $ORIG_IMG); digests preloaded on all nodes"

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
  [ "$RESTORED" = 1 ] && return 0
  [ "${T118_KEEP:-0}" = 1 ] && { echo "-- T118_KEEP=1: leaving $OPERATOR_IMG deployed"; return 0; }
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
# operator log for the whole run (tee while it is alive — T-123 note)
$K -n coxswain-system logs -f deploy/coxswain-controller-manager -c manager > "$EV/operator.log.raw" 2>&1 &
OP_LOG_PID=$!
echo "$OP_LOG_PID" > "$EV/operator.log.pid"
sleep 3
record PASS deploy "branch operator $OPERATOR_IMG rolled out (no --verify-image flag)"

# --- 3. fixtures (namespace + stand-ins + A1 toolchain identity) ---------------
$K create namespace "$NS" >/dev/null || die "namespace create"

cap "$EV/toolchain-identity.txt"
echo "-- runner image go version"
$K -n "$NS" run t118-go-runner --restart=Never --image="$RUNNER_IMG" --image-pull-policy=IfNotPresent \
  -- go version >> "$EV/toolchain-identity.txt" 2>&1 || die "t118-go-runner create"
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
( cd "$SEED" && git init -q -b initial work && mkdir work
  echo "# todo-app" > work/README.md
  git -C work -c user.email=t118@local -c user.name=t118 commit -qm \
    "initial (README only; no go.mod — the agent runs go mod init)"
  git clone -q --bare work todo-app.git
  git -C todo-app.git update-server-info
  tar -czf seed.tgz todo-app.git
  base64 < seed.tgz > seed.tgz.b64 ) || die "seed repo build failed"

$K -n "$NS" create configmap t118-git-seed --from-file=seed.tgz.b64="$SEED/seed.tgz.b64" >/dev/null || die "git seed cm"
$K -n "$NS" create configmap t118-standin --from-file=standin.py="$REPO/test/e2e/t118-standin.py" >/dev/null || die "standin cm"
cat > "$SEED/git-standin.yaml" <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: t118-git-standin
  namespace: $NS
spec:
  containers:
  - name: git
    image: $PYALPINE
    imagePullPolicy: IfNotPresent
    command: ["sh", "-c"]
    args:
    - |
      set -e
      mkdir -p /srv
      base64 -d /seed/seed.tgz.b64 | tar -xz -C /srv
      exec python3 -m http.server 8000 --directory /srv
    volumeMounts:
    - name: seed
      mountPath: /seed
  volumes:
  - name: seed
    configMap:
      name: t118-git-seed
EOF
cat > "$SEED/model-standin.yaml" <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: t118-model-standin
  namespace: $NS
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
EOF
$K apply -f "$SEED/git-standin.yaml" >/dev/null || die "git-standin apply"
$K apply -f "$SEED/model-standin.yaml" >/dev/null || die "model-standin apply"
$K -n "$NS" expose pod t118-git-standin --name=t118-git-standin --port=8000 >/dev/null || die "git svc"
$K -n "$NS" expose pod t118-model-standin --name=t118-model-standin --port=8080 >/dev/null || die "model svc"
$K -n "$NS" create secret generic model-endpoint-key --from-literal=model-key=standin >/dev/null || die "model cred secret"
wait_running2 "$NS" t118-git-standin t118-model-standin 240 \
  || { $K -n "$NS" get pods >> "$EV/toolchain-identity.txt" 2>&1 || true; die "stand-in pods not running"; }
# the Loop's modelEndpoint must be IP:port (the proxy resolves with ndots:1
# and the T-113 dogfood used a host IP): the model service's ClusterIP.
MODEL_IP=$($K -n "$NS" get svc t118-model-standin -o jsonpath='{.spec.clusterIP}')
[ -n "$MODEL_IP" ] || die "model service ClusterIP unreadable"
# I284B kind finding: with the per-Loop ndots:1 forwarder, in-cluster
# service NAMES in the repo URL come back NXDOMAIN (the shipped sample's
# gitea.samples.svc failed). The repo URL must be IP:port too.
GIT_IP=$($K -n "$NS" get svc t118-git-standin -o jsonpath='{.spec.clusterIP}')
[ -n "$GIT_IP" ] || die "git service ClusterIP unreadable"

cap "$EV/preflight-reachability.txt"
$K -n "$NS" run t118-clone-test --restart=Never --image="$GIT_IMG" --image-pull-policy=IfNotPresent \
  -- git ls-remote "http://$GIT_IP:8000/todo-app.git" >> "$EV/preflight-reachability.txt" 2>&1 || die "clone-test create"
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
    repo: http://$GIT_IP:8000/todo-app.git
    ref: initial
  agent:
    modelEndpoint: $MODEL_IP:8080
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
# straight from the workspace PVC with a helper pod
if ! grep -qE '^go ' "$EV/go.mod.txt" 2>/dev/null; then
  cap "$EV/go.mod-pvc.txt"
  $K -n "$NS" run t118-pvc-read --restart=Never --image="$PYALPINE" --image-pull-policy=IfNotPresent \
    --overrides="$(python3 -c "import json;print(json.dumps({'spec':{'volumes':[{'name':'ws','persistentVolumeClaim':{'claimName':'$LOOP-workspace'}}],'containers':[{'name':'t118-pvc-read','image':'$PYALPINE','command':['sh','-c','cat /data/go.mod || echo NO-GOMOD'],'volumeMounts':[{'name':'ws','mountPath':'/data'}]}]})))")" \
    || true
  wait_phase "$NS" t118-pvc-read Succeeded 120 || true
  $K -n "$NS" logs t118-pvc-read >> "$EV/go.mod-pvc.txt" 2>&1 || true
  grep -E '^go ' "$EV/go.mod-pvc.txt" >/dev/null 2>&1 && { echo "# (sandbox was gone; go.mod read from PVC $LOOP-workspace via t118-pvc-read)"; cat "$EV/go.mod-pvc.txt" >> "$EV/go.mod.txt"; }
fi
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
