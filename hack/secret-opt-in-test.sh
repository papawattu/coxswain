#!/usr/bin/env bash
# T-154: the execution test of hack/secret-opt-in.sh and of the blocks that use
# it in the e2e scripts and hack/sample-run.sh.
#
# Each block between "# opt-in: begin" and "# opt-in: end" is cut out of the
# real script and run with that script's own stop function and EXIT trap, against
# a stubbed kubectl. The stub keeps the RoleBindings and the Secret labels and
# answers the Loop's SecretsUsable condition from them, as
# internal/controller/loop_secrets.go does. No cluster.
#
# shellcheck disable=SC2015  # "test && pass || fail": pass always succeeds
# shellcheck disable=SC2016  # the literal $ in the stub and in a pattern is the point
set -uo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT" || exit 1
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
N=0 FAILS=0
pass() { N=$((N + 1)); echo "PASS: $*"; }
fail() { N=$((N + 1)); FAILS=$((FAILS + 1)); echo "FAIL: $*"; sed 's/^/    | /' "$T/out"; }

mkdir -p "$T/bin"
cat > "$T/bin/kubectl.py" <<'STUB'
# MODE: ok | no-role | api-down | binding-refused | binding-lost
# ROLE: the ClusterRoles that the cluster has. SECRETS: "ns/name ..." that exist.
# NAMED: the Secrets that the Loop names.
import os, re, sys
env, args = os.environ, sys.argv[1:]
st, mode, roles = env["STATE"], env["MODE"], env["ROLE"].split()
def put(name, text):
    with open(f"{st}/{name}", "a") as f: f.write(text + "\n")
def get(name):
    try: return open(f"{st}/{name}").read().splitlines()
    except FileNotFoundError: return []
def die(msg): print(msg, file=sys.stderr); sys.exit(1)
if args[:2] != ["--context", "test-ctx"]: die("stub: a call without the script's context: " + " ".join(args))
args = args[2:]
ns = ""
if args[0] == "-n": ns, args = args[1], args[2:]
if mode == "api-down": die("The connection to the server was refused")
if args[:2] == ["get", "clusterrole"]:
    if mode == "no-role" or args[2] not in roles: die(f'Error from server (NotFound): clusterroles "{args[2]}" not found')
    print("clusterrole/" + args[2])
elif args[0] == "apply":
    doc = sys.stdin.read()
    if mode == "binding-refused": die("The RoleBinding is invalid: roleRef: cannot change roleRef")
    if mode != "binding-lost":
        r = re.search(r"kind: ClusterRole, name: ([\w-]+)", doc).group(1)
        n = re.search(r"kind: RoleBinding\nmetadata: \{name: [\w-]+, namespace: ([\w-]+)\}", doc).group(1)
        s = re.search(r"kind: ServiceAccount, name: ([\w-]+), namespace: ([\w-]+)", doc)
        put("bindings", f"{n} {r} {s.group(2)}:{s.group(1)}")
elif args[:2] == ["label", "secret"]:
    if f"{ns}/{args[2]}" not in env["SECRETS"].split(): die(f'Error from server (NotFound): secrets "{args[2]}" not found')
    if args[3] != "coxswain.io/usable=true": die("stub: wrong label " + args[3])
    put("labels", f"{ns}/{args[2]}")
elif args[:2] == ["get", "rolebinding"]: # its roleRef, for -o jsonpath={.roleRef.name}
    if args[3:] != ["-o", "jsonpath={.roleRef.name}"]: die("stub: unexpected call: " + " ".join(args))
    bound = [b.split()[1] for b in get("bindings") if b.split()[0] == ns]
    if not bound: die(f'Error from server (NotFound): rolebindings "{args[2]}" not found')
    print(bound[0], end="")
elif args[:2] == ["get", "secret"] and "labels" in args[-1]:
    print("true" if f"{ns}/{args[2]}" in get("labels") else "", end="")
elif args[:2] == ["get", "loop"] and "SecretsUsable" in " ".join(args):
    put("asked", f"{ns}/{args[2]}")
    if not [r for r in roles if f"{ns} {r} coxswain-system:coxswain-controller-manager" in get("bindings")]:
        print("False NamespaceNotEnabled: no RoleBinding", end="")
    elif [s for s in env["NAMED"].split() if f"{ns}/{s}" not in get("labels")]:
        print("False SecretNotOptedIn: a named Secret has no label", end="")
    else: print("True OptedIn: all Secrets are opted in", end="")
else: die("stub: unexpected call: " + " ".join(args))
STUB
# A held Loop is asked for 90 times: that answer comes without python, for speed.
cat > "$T/bin/kubectl" <<'STUB'
#!/bin/sh
case "$MODE $*" in "binding-lost --context test-ctx -n "*" get loop "*SecretsUsable*) printf 'False NamespaceNotEnabled: no RoleBinding'; exit 0 ;; esac
exec python3 "$(dirname "$0")/kubectl.py" "$@"
STUB
printf '#!/bin/sh\n' > "$T/bin/sleep"
chmod +x "$T/bin/kubectl" "$T/bin/sleep"

# run <mode> <role> <secrets> <named> <file>: run a file against a new state.
run() {
  STATE=$(mktemp -d "$T/state.XXXX")
  STATE="$STATE" MODE="$1" ROLE="$2" SECRETS="$3" NAMED="$4" PATH="$T/bin:$PATH" bash "$5" > "$T/out" 2>&1
  RC=$?
}
lines() { sort -u "$STATE/$1" 2>/dev/null | tr '\n' ' ' | sed 's/ $//'; }
says() { grep -qE -- "$1" "$T/out"; }
YAML_ROLE=coxswain-coxswain-secret-reader # an install from install.yaml
HELM_ROLE=coxswain-secret-reader          # a Helm chart install

echo "=== the helper ==="
got=$(bash -c '. hack/secret-opt-in.sh; loop_manifest_secrets "$@"' _ examples/gocli/tasks/1.loop.yaml test/e2e/a2-sandbox-after-write.loop.yaml 2>"$T/out" | tr '\n' ' ')
[ "$got" = "samples-git-cred vllm-no-auth " ] && pass "loop_manifest_secrets reads the real manifests" || fail "loop_manifest_secrets gave: $got"
printf 'CTX=test-ctx; . hack/secret-opt-in.sh; secret_opt_in ns1; echo "rc=$?"\n' > "$T/noname.sh"
run ok "$YAML_ROLE" "" "" "$T/noname.sh"
says 'FATAL: .*no Secret name' && says '^rc=2$' && pass "an opt-in without a Secret name is refused" || fail "an opt-in without a Secret name is refused"

# block <script>: its opt-in blocks, the ones that wait for the Loop last (p2 and
# p2e wait in a function, which can stand above the setup).
block() {
  awk '/# opt-in: begin/{p=1; b=""; next}
       /# opt-in: end/{p=0; if (b ~ /secrets_usable/) wait=wait b; else printf "%s", b}
       p{b=b $0 "\n"} END{printf "%s", wait}' "$1"
}
# harness <script> <stop function or ""> <variables>
harness() {
  {
    echo "ROOT='$ROOT' REPO='$ROOT' REPO_ROOT='$ROOT' CTX=test-ctx EVIDENCE='$T' EV='$T' LOG=run.log LOCK_FILE='$T/lock' TMP_OVERLAY='' TMPDIR='$T/none' FAILED=0"
    echo "$3"
    echo 'log() { echo "log: $*"; }; record() { echo "$*"; }; restore() { [ $? = 0 ] || exit 1; }; cleanup() { :; }; gitea_stop() { :; }; kube() { :; }'
    grep -E '^set -[euo]' "$1" | head -1
    [ -z "$2" ] || grep -E "^$2\(\) *\{.*\}" "$1" || echo "echo 'no one-line $2() in $1'; exit 99"
    grep -E "^trap .* EXIT" "$1" | tail -1
    block "$1"
    echo 'echo REACHED'
  } > "$T/block.sh"
}

# script | stop function | variables | namespace | Loop | Secrets that the Loop names
while IFS='|' read -r script stop vars ns loop named; do
  echo "=== $script ==="
  harness "$script" "$stop" "$vars"
  have=""
  for s in $named; do have="$have $ns/$s"; done
  for role in "$YAML_ROLE" "$HELM_ROLE"; do
    run ok "$role" "$have $ns/other" "$named" "$T/block.sh"
    [ "$RC" = 0 ] && says '^REACHED$' && pass "$script goes on with $role" || fail "$script goes on with $role (rc=$RC)"
    [ "$(lines bindings)" = "$ns $role coxswain-system:coxswain-controller-manager" ] && pass "it binds $role in $ns only" || fail "bindings: $(lines bindings)"
  done
  [ "$(lines labels)" = "$(echo "$have" | xargs -n1 | sort | xargs)" ] && pass "it labels only the Secrets that the Loop names" || fail "labels: $(lines labels)"
  [ "$(lines asked)" = "$ns/$loop" ] && pass "it asks for the condition of $ns/$loop" || fail "asked: $(lines asked)"
  says "SecretsUsable=True OptedIn" && pass "it prints the condition" || fail "it prints the condition"
  first=${named%% *}
  while IFS='|' read -r what mode secrets needle; do
    run "$mode" "$YAML_ROLE" "$secrets" "$named" "$T/block.sh"
    [ "$RC" -ne 0 ] && ! says '^REACHED$' && says "FATAL: .*$needle" && ! says 'PASS' && pass "$what: it stops, not with exit 0" || fail "$what: rc=$RC, want a stop that says '$needle'"
    case "$mode" in no-role | api-down) [ -z "$(lines bindings)$(lines labels)" ] && pass "$what: it changes nothing" || fail "$what: bindings '$(lines bindings)', labels '$(lines labels)'" ;; esac
    # secrets_usable stops the script too, so the stop alone does not show that the script checks the opt-in.
    case "$mode" in ok | binding-refused) [ -z "$(lines asked)" ] && pass "$what: it stops at the opt-in, before it asks for the condition" || fail "$what: it goes on after the failed opt-in and asks for $(lines asked)" ;; esac
  done <<EOF
no ClusterRole|no-role|$have|neither ClusterRole
the API server does not answer|api-down|$have|connection to the server was refused
the RoleBinding is refused|binding-refused|$have|cannot change roleRef
the Secret $first is missing|ok|$ns/other|"$first" not found
the operator still holds the Loop|binding-lost|$have|NamespaceNotEnabled
EOF
done <<'EOF'
test/e2e/a2-restart-e2e.sh|die|NS=samples name=a2-x LOOP_SRC=examples/gocli/tasks/1.loop.yaml AFTER_WRITE_SRC=test/e2e/a2-sandbox-after-write.loop.yaml|samples|a2-x|samples-git-cred vllm-no-auth
test/e2e/a3-cli-e2e.sh|fail|NS=samples LOOP_NAME=a3-x LOOP_SRC=examples/gocli/tasks/1.loop.yaml|samples|a3-x|samples-git-cred vllm-no-auth
test/e2e/beta-e2e.sh|die|NS=beta-e2e MODEL_SECRET=beta-model-creds name=b6-x|beta-e2e|b6-x|beta-model-creds git-cred
test/e2e/d41-e2e.sh||NS=d41-e2e LOOP=d41-loop TOOL_SECRET_NAME=d41-tool-cred|d41-e2e|d41-loop|d41-tool-cred
test/e2e/i42-e2e.sh||NS=i42-e2e LOOP=i42-loop|i42-e2e|i42-loop|i42-loop-model
test/e2e/p2-e2e.sh|die|NS=p2h-e2e loop=p2h-x|p2h-e2e|p2h-x|git-credentials p2h-model-creds
test/e2e/p2b-e2e.sh||NS=p2b-e2e LOOP=p2b-loop|p2b-e2e|p2b-loop|p2b-model-creds
test/e2e/p2e-e2e.sh|fail|NS=p2e-e2e loop=p2e-x|p2e-e2e|p2e-x|git-credentials
hack/sample-run.sh|die|NS=samples LOOP=gocli-task1 GIT_CRED_SECRET=samples-git-cred MODEL_SECRET=vllm-no-auth|samples|gocli-task1|samples-git-cred vllm-no-auth
test/e2e/t118-e2e.sh|die|NS=t118-e2e LOOP=todo-t118|t118-e2e|todo-t118|model-endpoint-key
test/e2e/t119-e2e.sh|die|NS=t119-e2e LOOP=t119|t119-e2e|t119|model-key
hack/agent-matrix-lab.sh|fatal|K="kubectl --context test-ctx" NS=samples SECRET=agent-matrix-model lp=m-runner CHG_RB= CHG_LABEL=|samples|m-runner|samples-git-cred agent-matrix-model
EOF

echo "=== agent-matrix-lab leaves an opt-in that it did not make ==="
# Its cleanup deletes the RoleBinding if CHG_RB is set, and takes the label off
# samples-git-cred if CHG_LABEL is set. The lab run itself installs the
# ClusterRole of install.yaml, so a lab from the Helm chart has both names. A
# roleRef cannot be changed, so the run must keep the role of a RoleBinding that exists.
lab_state() { # <what the namespace has before the run: a line for the state file, or nothing>
  harness hack/agent-matrix-lab.sh fatal 'K="kubectl --context test-ctx" NS=samples SECRET=agent-matrix-model lp=m-runner CHG_RB= CHG_LABEL='
  { [ -z "$1" ] || printf '%s\n' "$1"; cat "$T/block.sh"; echo 'echo "CHG_RB=[$CHG_RB] CHG_LABEL=[$CHG_LABEL]"'; } > "$T/lab.sh"
  run ok "$YAML_ROLE $HELM_ROLE" "samples/samples-git-cred samples/agent-matrix-model" "samples-git-cred agent-matrix-model" "$T/lab.sh"
}
lab_state ""
[ "$RC" = 0 ] && says '^CHG_RB=\[1\] CHG_LABEL=\[1\]$' && pass "a new opt-in is marked for the cleanup" || fail "a new opt-in is marked for the cleanup (rc=$RC)"
lab_state "echo 'samples $HELM_ROLE coxswain-system:coxswain-controller-manager' > \"\$STATE/bindings\"; echo samples/samples-git-cred > \"\$STATE/labels\""
[ "$RC" = 0 ] && says '^CHG_RB=\[\] CHG_LABEL=\[\]$' && pass "an opt-in that was there is not marked for the cleanup" || fail "an opt-in that was there is not marked for the cleanup (rc=$RC)"
[ "$(lines bindings)" = "samples $HELM_ROLE coxswain-system:coxswain-controller-manager" ] && pass "the RoleBinding keeps its ClusterRole $HELM_ROLE" || fail "bindings: $(lines bindings)"

echo "=== t118 and t119 look for the ClusterRole before they change the operator ==="
for s in t118 t119; do
  f=test/e2e/$s-e2e.sh; : > "$T/out"
  role=$(grep -nE '^secret_role ' "$f" | head -1 | cut -d: -f1)
  swap=$(grep -nE 'set image deploy/|patch (\$DEPLOY|deploy|crd) ' "$f" | grep -v restore | head -1 | cut -d: -f1)
  [ -n "$role" ] && [ -n "$swap" ] && [ "$role" -lt "$swap" ] && pass "$s: line ${role} is before line $swap" || fail "$s: role check at line ${role:-none}, first change at line ${swap:-none}"
done

echo "=== i42 and d41 give the model proxy its key ==="
# The model proxy reads the key "model-key" of the Secret that endpointSecretRef
# names, and exits without it. Then the sandbox never starts.
while IFS='|' read -r f vars; do
  { echo "$vars TMPDIR='$T'"; awk '/^cat > "\$TMPDIR\/(model|tool)-secret.yaml"/{p=1} p{print} p&&/^EOF$/{exit}' "$f"; } > "$T/secret.sh"
  rm -f "$T/model-secret.yaml" "$T/tool-secret.yaml"
  bash "$T/secret.sh" > "$T/out" 2>&1
  key=$(sed -n 's/^  model-key: //p' "$T"/*-secret.yaml 2>/dev/null | base64 -d 2>/dev/null)
  [ -n "$key" ] && pass "$f: the Secret has a model-key" || fail "$f: the Secret has no model-key"
done <<'EOF'
test/e2e/i42-e2e.sh|NS=i42-e2e LOOP=i42-loop
test/e2e/d41-e2e.sh|NS=d41-e2e TOOL_SECRET_NAME=d41-tool-cred TEST_TOKEN=t
EOF

echo "=== d41 connects every kind node to its upstream network, and takes each one off again ==="
printf '#!/bin/sh\n[ -z "$NO_NODES" ] || exit 1\nprintf "n1\\nn2\\nn3\\n"\n' > "$T/bin/kind"
printf '#!/bin/sh\necho "$*" >> "$DLOG"\ncase "$*" in "inspect -f "*) echo "{\\"kind\\":{}}" ;; esac\n' > "$T/bin/docker"
chmod +x "$T/bin/kind" "$T/bin/docker"
d41_nodes() { # <what runs after the trap>: the real setup, cleanup and connect lines
  {
    echo 'set -uo pipefail; CLUSTER=c NS=d41-e2e TMP_OVERLAY=""; K() { :; }'
    awk '/^UPSTREAM_NET=/{p=1} p{print} /^trap cleanup EXIT/{exit}' test/e2e/d41-e2e.sh
    [ "$1" != connect ] || awk '/^for n in \$NODES; do$/{p=1} p{print} p&&/^done$/{exit}' test/e2e/d41-e2e.sh
    echo 'echo REACHED'
  } > "$T/d41.sh"
  : > "$T/docker.log"
  DLOG="$T/docker.log" NO_NODES="${2:-}" PATH="$T/bin:$PATH" bash "$T/d41.sh" > "$T/out" 2>&1
  RC=$?
}
d41_nodes connect
for v in connect "disconnect -f"; do
  [ "$(grep -c "^network $v d41-upstream-net n[123]$" "$T/docker.log")" = 3 ] && pass "network $v: all three nodes" || fail "network $v: $(grep "^network $v" "$T/docker.log" | tr '\n' ';')"
done
d41_nodes early
[ "$RC" = 0 ] && ! says 'unbound variable' && pass "a stop before the network exists still cleans up" || fail "a stop before the network exists still cleans up (rc=$RC)"
d41_nodes early 1
[ "$RC" = 2 ] && says 'FATAL: no kind nodes' && ! says '^REACHED$' && pass "no kind nodes: it stops" || fail "no kind nodes: it stops (rc=$RC)"

echo "=== p2 and p2b run the model on the node that the Loop calls ==="
# The model pod has the network of its node, and the Loop calls the IP of one node.
for s in p2 p2b; do
  {
    echo "NS=n STUB_PORT=1 FAKE_PORT=1 STUB_POD=m FAKE_POD=m STUB_IMG=i FAKE_IMG=i REPO_ROOT='$ROOT'"
    echo 'K() { case "$*" in "get node "*metadata.name*) echo "node-a 10.0.0.1" ;; "get node "*) echo 10.0.0.1 ;; *"apply -f -") cat >&2 ;; esac; }' # the scripts drop stdout
    awk '/get node -o jsonpath/{p=1} p{print} p&&/^EOF$/{exit}' "test/e2e/$s-e2e.sh"
    echo 'echo "calls: $MODEL_ENDPOINT"'
  } > "$T/model.sh"
  PATH="$T/bin:$PATH" bash "$T/model.sh" > "$T/out" 2>&1
  says '^  nodeName: node-a$' && says '^  hostNetwork: true$' && says '^calls: 10.0.0.1:1$' && pass "$s: the model pod runs on the node of its endpoint" || fail "$s: the model pod runs on the node of its endpoint"
done

echo "=== the changed waits and checks of p2b, i42 and d41 ==="
part() { # <script> <first line, a pattern> <last line, a pattern> <K stub>: run that part of the real script
  {
    echo "NS=n LOOP=l TOOL_POD=t AGENT_POD=a CURL_IMG=i GATE_SUSPENDED=''"
    echo 'ok() { echo "PASS: $*"; }; bad() { echo "BAD: $*"; }'
    echo "K() { $4; }"
    awk -v a="$2" -v z="$3" '$0 ~ a{p=1} p{print} p&&$0 ~ z{exit}' "$1"
  } > "$T/part.sh"
  rm -f "$T/asked"
  env "T=$T" "PATH=$T/bin:$PATH" bash "$T/part.sh" > "$T/out" 2>&1
}
part test/e2e/p2b-e2e.sh '^DNS_IP=' '^EOF$' 'case "$*" in *"get svc l-dns "*) echo 10.0.0.53 ;; *"apply -f -") cat >&2 ;; esac'
says '^  dnsPolicy: None$' && says '^    nameservers: \["10.0.0.53"\]$' && pass "p2b: the agent-shaped pod asks the Loop's DNS forwarder" || fail "p2b: the agent-shaped pod asks the Loop's DNS forwarder"
wait_part() { part test/e2e/i42-e2e.sh '^AGENT_POD=""$' 'no Ready agent pod' "$1"; }
wait_part 'case "$*" in *"get pods"*) echo x >> "$T/asked"; [ "$(wc -l < "$T/asked")" -lt 3 ] || echo agent-1 ;; esac'
! says BAD && [ "$(wc -l < "$T/asked")" = 3 ] && pass "i42: it waits until the agent pod is there" || fail "i42: it waits until the agent pod is there"
wait_part 'case "$*" in *"get pods"*) echo agent-1 ;; *" wait "*) return 1 ;; esac'
says 'BAD: no Ready agent pod' && pass "i42: an agent pod that is never Ready is a failure" || fail "i42: an agent pod that is never Ready is a failure"
while IFS='|' read -r what made ready want; do
  part test/e2e/d41-e2e.sh '^if \[ "\$GATE_SUSPENDED" != "yes" \]' '^fi$' "case \"\$*\" in *creationTimestamp*) echo '$made' ;; *lastTransitionTime*) echo '$ready' ;; esac"
  says "^$want: assertion 5a" && pass "d41 5a: $what" || fail "d41 5a: $what"
done <<'EOF'
an agent pod that is newer than the Ready time passes|2026-12-28T10:00:09Z|2026-12-28T10:00:08Z|PASS
an agent pod that is older fails|2026-12-28T10:00:07Z|2026-12-28T10:00:08Z|BAD
an unknown agent time fails||2026-12-28T10:00:08Z|BAD
an unknown Ready time fails|2026-12-28T10:00:09Z||BAD
EOF

echo "=== p2 changes only the runner image in the operator's arguments ==="
# The operator exits without --memory-writer-image, so the arguments of the overlay must stay.
p2_deploy() { # <the runner argument that the overlay has>
  {
    echo "E2E_NS=s CTRL_IMG=op:1 RUNNER_IMG=run:1 TMP_OVERLAY='$T' KUSTOMIZE_BIN=overlay"
    echo "overlay() { echo '- --memory-writer-image=op:1'; echo '- --allow-unenforced'; echo '- $1'; }"
    echo 'die() { echo "FATAL: $*"; exit 1; }'
    echo 'K() { echo "K $*" >&2; case "$*" in "apply -f -") cat >&2 ;; esac; }' # the script drops stdout
    awk '/build config\/dev/{p=1} /rollout status/{exit} p{print}' test/e2e/p2-e2e.sh
    echo 'echo REACHED'
  } > "$T/deploy.sh"
  bash "$T/deploy.sh" > "$T/out" 2>&1
}
p2_deploy --runner-image=coxswain-runner:dev
says '^- --memory-writer-image=op:1$' && says '^- --runner-image=run:1$' && says '^REACHED$' && pass "p2: the overlay is applied with the runner image of this run" || fail "p2: the overlay is applied with the runner image of this run"
! says '^K .*patch .*"args"' && pass "p2: no patch replaces the arguments" || fail "p2: no patch replaces the arguments"
p2_deploy --other
says 'FATAL: .*--runner-image' && ! says '^REACHED$' && pass "p2: an overlay without the runner argument stops the script" || fail "p2: an overlay without the runner argument stops the script"

echo "=== p2e makes its Gitea repo ==="
# Gitea refuses a push to a repo that does not exist. Real git, a bare repo for Gitea, a stubbed curl.
mkdir -p "$T/seedbin" "$T/gitea"
cat > "$T/seedbin/curl" <<'EOF'
#!/bin/sh
case "$*" in *"-X POST http://gitea.samples.svc:3000/api/v1/user/repos"*'"name":"p2e-verify"'*) ;; *) printf 422; exit 0 ;; esac
[ -z "$API_CODE" ] || { printf %s "$API_CODE"; exit 0; }
[ ! -d "$T/gitea/p2e-verify.git" ] || { printf 409; exit 0; }
git init -q --bare "$T/gitea/p2e-verify.git" && printf 201
EOF
chmod +x "$T/seedbin/curl"
p2e_seed() { # <answer of the API, or nothing>
  {
    echo "GITEA_NS=samples LOG_DIR='$T'"
    echo 'fail() { echo "FATAL: $*"; exit 2; }; K() { while [ "$1" != -- ]; do shift; done; shift; "$@"; }'
    awk '/^K -n "\$GITEA_NS" exec/{p=1} p{print} /^echo "   base commit: /{exit}' test/e2e/p2e-e2e.sh | sed "s#/tmp/#$T/#g"
  } > "$T/seed.sh"
  env "T=$T" "API_CODE=$1" "PATH=$T/seedbin:$PATH" GIT_CONFIG_COUNT=1 "GIT_CONFIG_KEY_0=url.$T/gitea/.insteadOf" \
    "GIT_CONFIG_VALUE_0=http://samples:samples-git-password@gitea.samples.svc:3000/samples/" bash "$T/seed.sh" > "$T/out" 2>&1
  RC=$?
}
p2e_seed 500
[ "$RC" = 2 ] && says 'FATAL: .*http 500' && pass "p2e: a refused repo stops the script with the reason" || fail "p2e: a refused repo stops the script with the reason (rc=$RC)"
for what in "a new repo" "a repo that exists"; do
  p2e_seed ""
  sha=$(git -C "$T/gitea/p2e-verify.git" rev-parse initial 2>/dev/null)
  [ "$RC" = 0 ] && [ -n "$sha" ] && says "base commit: $sha$" && pass "p2e: $what gets the base commit" || fail "p2e: $what gets the base commit (rc=$RC)"
done

echo "=== t118 reads its evidence from the verify Job ==="
# A Loop also has a handoff Job, and that one is newer than the verify Job.
{
  echo 'NS=n LOOP=l K=jobs'
  echo 'jobs() { cat "$T/jobs.json"; }'
  awk '/^VJ=/{p=1} p{print} p&&/\|\| true\)$/{exit}' test/e2e/t118-e2e.sh
  echo 'echo "VJ=[$VJ]"'
} > "$T/vj.sh"
vj() { # <what> <name that it must take> <Job name:minute:succeeded> ...
  local what=$1 want=$2; shift 2
  printf '%s\n' "$@" | python3 -c 'import json, sys
jobs = [line.strip().split(":") for line in sys.stdin]
print(json.dumps({"items": [{"metadata": {"name": n, "creationTimestamp": f"2026-12-28T10:{m}:00Z"}, "status": {"succeeded": 1} if s == "1" else {"failed": 1}} for n, m, s in jobs]}))' > "$T/jobs.json"
  env "T=$T" bash "$T/vj.sh" > "$T/out" 2>&1
  says "^VJ=\[$want\]$" && pass "t118: $what" || fail "t118: $what"
}
vj "a newer handoff Job is not taken" l-verify-2 l-verify-1:10:1 l-verify-2:20:1 l-handoff-2:30:1
vj "a verify Job that failed is not taken" l-verify-1 l-verify-1:10:1 l-verify-2:20:0
vj "only a handoff Job: none is taken" "" l-handoff-1:30:1

echo "=== every script that creates a Loop with a Secret makes the opt-in ==="
: > "$T/out"
# evil-agent-e2e has its own; alpha installs a release that is older than D102.
for f in test/e2e/*.sh hack/*.sh; do
  grep -qE '^[^#]*(endpointSecretRef|gitCredentialSecret|\.loop\.yaml)' "$f" || continue
  case "$f" in
    test/e2e/evil-agent-e2e.sh | test/e2e/evil-agent-e2e-selftest.sh | hack/agent-matrix-lab-test.sh | test/e2e/alpha-e2e.sh | hack/secret-opt-in.sh | hack/secret-opt-in-test.sh) continue ;;
  esac
  grep -qF 'hack/secret-opt-in.sh"' "$f" && pass "$f" || fail "$f creates a Loop that names a Secret, but does not use hack/secret-opt-in.sh"
done

echo
echo "secret-opt-in-test: $N assertions, $FAILS failed"
[ "$FAILS" = 0 ]
