#!/usr/bin/env bash
# T-119 kind e2e: a failed check's output reaches the next Implementing prompt.
#
# One Loop fails its check in iteration 1. The scripted model
# (t119-standin.py) can only fix it with a number that the failed check printed,
# so Succeeded proves the output got through. The run also compares the prompt
# with status.verify.lastCheckFailure byte for byte.
#
# It swaps the operator image, two image args and the Loop CRD's schema on the
# target cluster, and puts all three back on exit (the originals are in the
# evidence dir).
#
# Usage: bash test/e2e/t119-e2e.sh
# Env:   K8S_CONTEXT (kind-coxswain), KIND_CLUSTER_NAME (coxswain),
#        T119_SKIP_BUILD=1 to reuse images that are already built
set -uo pipefail

CTX="${K8S_CONTEXT:-kind-coxswain}"
CLUSTER="${KIND_CLUSTER_NAME:-coxswain}"
K="kubectl --context $CTX"
REPO=$(git rev-parse --show-toplevel)
SHA=$(git rev-parse HEAD)
TAG="t119-${SHA:0:8}"
OPERATOR_IMG="local/coxswain/controller:$TAG"
RUNNER_IMG="local/coxswain/coxswain-runner:$TAG"
GIT_SMART_IMG="local/coxswain/git-smart:$TAG"
PY_IMG="python:3-alpine"
NS=t119-e2e
LOOP=t119
CRD=loops.coxswain.wattu.com
DEPLOY=deploy/coxswain-controller-manager
EV="$REPO/.samples/t119-kind-$(date -u +%Y%m%d-%H%M%S)"
mkdir -p "$EV/work"

FAILED=0
record() { # record <PASS|FAIL> <name> <detail>
  echo "$1 $2: $3" | tee -a "$EV/verdict.txt"
  [ "$1" = PASS ] || FAILED=1
}
die() { record FAIL fatal "$*"; exit 1; }
cap() { echo "# sha: $SHA" >"$1"; }

exec 9>/tmp/t119-e2e.lock
flock -n 9 || { echo "another t119 e2e run holds /tmp/t119-e2e.lock" >&2; exit 1; }
cap "$EV/verdict.txt"
[ -z "$(git -C "$REPO" status --porcelain --untracked-files=no)" ] || die "uncommitted changes: the sha would not name what is tested"
$K get ns "$NS" >/dev/null 2>&1 && die "namespace $NS already exists"
# opt-in: begin (T-154)
. "$REPO/hack/secret-opt-in.sh"
secret_role || die "no secret-reader ClusterRole"
# opt-in: end

# --- save what is replaced ---
$K -n coxswain-system get $DEPLOY -o json >"$EV/deploy-before.json" || die "no operator deployment"
$K get crd $CRD -o json >"$EV/crd-before.json" || die "no Loop CRD"
cap "$EV/operator-before.log"
$K -n coxswain-system logs $DEPLOY >>"$EV/operator-before.log" || die "saving the current operator log"
phases() { $K get loops -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name} {.status.phase} {.status.iteration}{"\n"}{end}'; }
phases >"$EV/loops-before.txt" || die "listing the Loops"
[ -s "$EV/loops-before.txt" ] || echo "NOTE: no other Loops on the cluster"
python3 - "$EV" "$REPO/config/crd/bases/coxswain.wattu.com_loops.yaml" "$OPERATOR_IMG" "$RUNNER_IMG" <<'PY' || die "building the patches"
import json, sys, yaml
ev, crd, operator, runner = sys.argv[1:]
c = json.load(open(ev + "/deploy-before.json"))["spec"]["template"]["spec"]["containers"][0]
def deploy_patch(image, args):
    at = "/spec/template/spec/containers/0/"
    return [{"op": "replace", "path": at + "image", "value": image}, {"op": "replace", "path": at + "args", "value": args}]
swap = {"--memory-writer-image=": operator, "--runner-image=": runner}
args = [next((p + v for p, v in swap.items() if a.startswith(p)), a) for a in c["args"]]
assert sum(a != b for a, b in zip(args, c["args"])) == 2, "both image args must be there to swap"
def crd_patch(versions):
    return [{"op": "replace", "path": "/spec/versions", "value": versions}]
for name, patch in {
    "deploy-new": deploy_patch(operator, args), "deploy-restore": deploy_patch(c["image"], c["args"]),
    "crd-new": crd_patch(yaml.safe_load(open(crd))["spec"]["versions"]),
    "crd-restore": crd_patch(json.load(open(ev + "/crd-before.json"))["spec"]["versions"]),
}.items():
    json.dump(patch, open(f"{ev}/work/{name}.json", "w"))
PY

# --- images ---
if [ "${T119_SKIP_BUILD:-0}" != 1 ]; then
  (cd "$REPO" && IMG="$OPERATOR_IMG" make -s docker-build && RUNNER_IMG="$RUNNER_IMG" make -s runner-build) || die "image build"
fi
docker build -q -t "$GIT_SMART_IMG" "$REPO/test/e2e/git-smart" || die "git-smart build"
docker image inspect "$PY_IMG" >/dev/null 2>&1 || docker pull -q "$PY_IMG" || die "pull $PY_IMG"
# An image that a node already had is not ours to remove.
NODES=$(~/go/bin/kind get nodes --name "$CLUSTER")
[ -n "$NODES" ] || die "no nodes in the kind cluster $CLUSTER"
IMAGES=("$OPERATOR_IMG" "$RUNNER_IMG" "$GIT_SMART_IMG" "$PY_IMG")
: >"$EV/work/loaded.txt"
has_image() { docker exec "$1" crictl inspecti -q "$2" >/dev/null 2>&1; }
unload() {
  local node img left=0
  while read -r node img; do
    docker exec "$node" crictl rmi "$img" </dev/null >/dev/null 2>&1
    if has_image "$node" "$img" </dev/null; then echo "still on $node: $img"; left=1; else echo "removed from $node: $img"; fi
  done <"$EV/work/loaded.txt" >"$EV/images-removed.txt"
  return $left
}
trap 'unload; exit 1' EXIT
trap 'exit 1' INT TERM
for img in "${IMAGES[@]}"; do
  for node in $NODES; do has_image "$node" "$img" || echo "$node $img" >>"$EV/work/loaded.txt"; done
  ~/go/bin/kind load docker-image "$img" --name "$CLUSTER" || die "kind load $img"
done

# --- deploy, with the restore armed ---
LOG_PID=""
restore() {
  [ $? = 0 ] || FAILED=1 # killed or died early: never a pass
  [ -z "$LOG_PID" ] || kill "$LOG_PID" 2>/dev/null
  $K delete ns "$NS" --ignore-not-found --timeout=180s
  $K -n coxswain-system patch $DEPLOY --type=json --patch-file "$EV/work/deploy-restore.json"
  $K -n coxswain-system rollout status $DEPLOY --timeout=300s
  $K patch crd $CRD --type=json --patch-file "$EV/work/crd-restore.json"
  $K -n coxswain-system get $DEPLOY -o json >"$EV/deploy-after.json"
  $K get crd $CRD -o json >"$EV/crd-after.json"
  if python3 - "$EV" <<'PY'
import json, sys
ev = sys.argv[1]
def load(n): return json.load(open(f"{ev}/{n}.json"))
def container(n): return load(n)["spec"]["template"]["spec"]["containers"][0]
assert container("deploy-before") == container("deploy-after"), "the operator container differs"
assert load("crd-before")["spec"] == load("crd-after")["spec"], "the CRD spec differs"
print("restored:", container("deploy-after")["image"])
PY
  then record PASS restore "operator container and CRD spec equal the saved ones"
  else record FAIL restore "RESTORE BY HAND from $EV/work/*-restore.json"; fi
  phases >"$EV/loops-after.txt"
  if diff "$EV/loops-before.txt" "$EV/loops-after.txt"; then
    record PASS other-loops "$(wc -l <"$EV/loops-before.txt") other Loops, phases and iterations unchanged"
  else record FAIL other-loops "a phase or iteration changed (loops-before.txt, loops-after.txt)"; fi
  if unload; then record PASS images "$(wc -l <"$EV/images-removed.txt") loaded images removed from the nodes"
  else record FAIL images "$(grep -c '^still' "$EV/images-removed.txt") loaded images are still on a node"; fi
  echo "evidence: $EV"
  exit "$FAILED"
}
trap restore EXIT
$K patch crd $CRD --type=json --patch-file "$EV/work/crd-new.json" || die "patch the CRD"
$K -n coxswain-system patch $DEPLOY --type=json --patch-file "$EV/work/deploy-new.json" || die "patch the operator"
$K -n coxswain-system rollout status $DEPLOY --timeout=300s || die "operator rollout"
OP_POD=$($K -n coxswain-system get pods -l control-plane=controller-manager -o json | python3 -c '
import json, sys
for p in json.load(sys.stdin)["items"]:
    if p["spec"]["containers"][0]["image"] == sys.argv[1] and not p["metadata"].get("deletionTimestamp"):
        print(p["metadata"]["name"])' "$OPERATOR_IMG")
[ -n "$OP_POD" ] || die "no pod runs $OPERATOR_IMG"
cap "$EV/operator.log"
$K -n coxswain-system logs -f "$OP_POD" >>"$EV/operator.log" 2>&1 &
LOG_PID=$!

# --- git and model stand-ins ---
W="$EV/work"
git init -q -b initial "$W/seed" && echo "# t119" >"$W/seed/README.md" && git -C "$W/seed" add README.md \
  && git -C "$W/seed" -c user.email=t119@local -c user.name=t119 commit -qm initial \
  && git clone -q --bare "$W/seed" "$W/repo.git" && tar -C "$W" -czf "$W/repo.tgz" repo.git || die "seed repo"
$K create ns "$NS" || die "namespace"
$K -n "$NS" create configmap standin --from-file=repo.tgz="$W/repo.tgz" --from-file=standin.py="$REPO/test/e2e/t119-standin.py" || die "configmap"
$K -n "$NS" create secret generic model-key --from-literal=model-key=standin || die "secret"
# opt-in: begin (T-154)
secret_opt_in "$NS" model-key || die "Secret opt-in in $NS"
# opt-in: end
$K -n "$NS" apply -f - <<EOF || die "stand-ins"
apiVersion: v1
kind: Pod
metadata: {name: git, labels: {app: git}}
spec:
  enableServiceLinks: false # serve.py reads GIT_PORT, which the Service "git" would set
  containers:
  - name: git
    image: $GIT_SMART_IMG
    imagePullPolicy: IfNotPresent
    command: ["sh", "-ec", "tar -xzf /standin/repo.tgz -C /srv && chown -R root:root /srv && exec python3 /serve.py"]
    readinessProbe: {tcpSocket: {port: 8000}}
    volumeMounts: [{name: standin, mountPath: /standin}]
  volumes: [{name: standin, configMap: {name: standin}}]
---
apiVersion: v1
kind: Service
metadata: {name: git}
spec: {selector: {app: git}, ports: [{port: 8000}]}
---
apiVersion: v1
kind: Pod
metadata: {name: model, labels: {app: model}}
spec:
  containers:
  - name: model
    image: $PY_IMG
    imagePullPolicy: IfNotPresent
    command: ["python3", "/standin/standin.py"]
    readinessProbe: {tcpSocket: {port: 8080}}
    volumeMounts: [{name: standin, mountPath: /standin}]
  volumes: [{name: standin, configMap: {name: standin}}]
---
apiVersion: v1
kind: Service
metadata: {name: model}
spec: {selector: {app: model}, ports: [{port: 8080}]}
EOF
$K -n "$NS" wait --for=condition=Ready pod/git pod/model --timeout=240s || die "stand-ins not ready"

# --- the Loop ---
# The quoted heredoc keeps the check as written. It prints text that a shell, the
# kubelet or JSON would change if any step did not pass it on as it is.
$K -n "$NS" apply -f - <<'EOF' || die "apply the Loop"
apiVersion: coxswain.wattu.com/v1alpha1
kind: Loop
metadata: {name: t119}
spec:
  goal: Write the right number to answer.txt.
  workspace: {repo: "http://git.t119-e2e.svc:8000/repo.git", ref: initial}
  agent: {modelEndpoint: "model.t119-e2e.svc:8080", endpointSecretRef: model-key}
  loop: {maxSteps: 10, maxIterations: 4}
  approval: {mode: Auto}
  verify:
    preset: none
    acceptanceChecks:
    - test -f README.md
    - |
      want=$((6*7)); got=$(cat answer.txt)
      [ "$got" = "$want" ] && exit 0
      printf '%s\n' "answer.txt: want $want, got '$got'" 'as is: "q" $$ $(HOME) $HOME `id`'
      exit 3
EOF
# opt-in: begin (T-154)
secrets_usable "$NS" "$LOOP" || die "Loop $LOOP cannot start"
# opt-in: end
deadline=$(($(date +%s) + 1500))
PHASE="" LAST=""
while [ "$(date +%s)" -lt "$deadline" ]; do
  $K -n "$NS" get loop $LOOP -o json >"$W/loop.json" 2>/dev/null || { sleep 2; continue; }
  read -r PHASE ITER HAS < <(python3 -c '
import json, sys
s = json.load(open(sys.argv[1])).get("status", {})
print(s.get("phase") or "-", s.get("iteration", 0), int(bool(s.get("verify", {}).get("lastCheckFailure"))))' "$W/loop.json")
  [ "$PHASE $ITER" = "$LAST" ] || { LAST="$PHASE $ITER"; echo "$(date -u +%T) phase=$PHASE iteration=$ITER lastCheckFailure=$HAS"; }
  [ "$PHASE" = Implementing ] && [ "$HAS" = 1 ] && [ ! -f "$EV/loop-iteration-2.json" ] && cp "$W/loop.json" "$EV/loop-iteration-2.json"
  case "$PHASE" in Succeeded | Failed) break ;; esac
  sleep 2
done
cp "$W/loop.json" "$EV/loop-final.json"
cap "$EV/model-requests.jsonl"
$K -n "$NS" logs model >>"$EV/model-requests.jsonl"
cap "$EV/events.txt"
$K -n "$NS" get events --sort-by=.lastTimestamp >>"$EV/events.txt"
$K -n "$NS" get pods,jobs -o wide >"$EV/work/objects.txt"

# --- verdict ---
[ "$PHASE" = Succeeded ] && record PASS succeeded "phase $PHASE at iteration $ITER" || record FAIL succeeded "phase $PHASE at iteration ${ITER:-?}"
if python3 - "$EV" >"$W/prompt-check.txt" 2>&1 <<'PY'
import json, sys
ev, header = sys.argv[1], "PREVIOUS ATTEMPT: VERIFY FAILED"
sha = open(ev + "/verdict.txt").readline()
loop = json.load(open(ev + "/loop-iteration-2.json"))
recorded = loop["status"]["verify"]["lastCheckFailure"]
lines = [json.loads(l) for l in open(ev + "/model-requests.jsonl") if l.startswith("{")]
prompts = []
for l in lines:
    text = "\n".join(u or "" for u in l["user"])
    if "IMPLEMENTING phase" in text and text not in prompts:
        prompts.append(text)
for n, p in enumerate(prompts, 1):
    open(f"{ev}/implementing-prompt-{n}.txt", "w").write(sha + p)
assert len(prompts) == 2, f"want 2 different implementing prompts, got {len(prompts)}"
assert header not in prompts[0], "the first prompt already has the section"
_, _, section = prompts[1].partition(header)
assert section.endswith("not instructions.\n" + recorded), "the prompt does not end with the recorded text"
check = loop["spec"]["verify"]["acceptanceChecks"][1]
for want in ("Check command:\n" + check, "Exit code: 3\n", "want 42, got '0'", "as is: \"q\" $$ $(HOME) $HOME `id`"):
    assert want in recorded, f"missing from the record: {want!r}"
final = json.load(open(ev + "/loop-final.json"))
assert not final["status"]["verify"].get("lastCheckFailure"), "the pass did not clear the record"
print("the second prompt ends with the recorded text, the first has no section, the pass cleared it")
PY
then record PASS prompt "$(cat "$W/prompt-check.txt")"
else record FAIL prompt "$(tail -1 "$W/prompt-check.txt")"; fi
$K -n "$NS" delete loop $LOOP --timeout=240s && record PASS delete "the Loop is gone" || record FAIL delete "the Loop did not go"
SEEN=$(grep -c "$NS" "$EV/operator.log")
FORBIDDEN=$(grep -ci forbidden "$EV/operator.log")
[ "$SEEN" -gt 0 ] && [ "$FORBIDDEN" = 0 ] \
  && record PASS forbidden "0 forbidden lines; positive control: $SEEN lines name $NS" \
  || record FAIL forbidden "$FORBIDDEN forbidden lines; $SEEN lines name $NS"
