#!/usr/bin/env bash
# T-208: every KubeArmor install of ours is pinned, and the memory limit of the
# KubeArmor agent is set on purpose.
#
# Before T-208 only the agent image was pinned. The operator image was
# `:stable`, so the limit of the agent changed when that tag moved: v1.7.5 of
# the operator sets no limit, v1.7.6 and later set 600Mi.
#
# It runs the REAL hack/install-kubearmor.sh with a stub karmor and a stub
# kubectl, and reads the real config, the QUICKSTART, the Makefile and the e2e
# scripts. No cluster.
#
# Usage: hack/kubearmor-install-test.sh
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CONFIG="$ROOT/config/kubearmor/kubearmorconfig.yaml"
SCRIPT="$ROOT/hack/install-kubearmor.sh"
TMP="$(mktemp -d)"
trap 'rm -f "$TMP"/bin/karmor "$TMP"/bin/kubectl "$TMP"/config.txt "$TMP"/calls "$TMP"/out "$TMP"/nodes "$TMP"/pods.json "$TMP"/old-install "$TMP"/ctx; rm -rf "$TMP/kindup" "$TMP/kindup-calls"; rmdir "$TMP/bin" "$TMP"' EXIT
mkdir "$TMP/bin"
FAILED=0
ok() { echo "ok: $1"; }
bad() { echo "FAIL: $1"; FAILED=1; }

# 1. The config: four images with a version tag, a memory limit, the block posture, the stdout log (Q1), and visibility off (Q2).
python3 - "$CONFIG" >"$TMP/config.txt" <<'EOF'
import re, sys, yaml
s = yaml.safe_load(open(sys.argv[1]))["spec"]
for k in ("kubearmorImage", "kubearmorInitImage", "kubearmorControllerImage", "kubearmorRelayImage"):
    image = s[k]["image"]
    print("image", k, image, "pinned" if re.search(r":v\d+\.\d+\.\d+$", image) else "NOT-PINNED")
print("limit", s["kubearmorImage"].get("resources", {}).get("limits", {}).get("memory", "none"))
print("posture", s["defaultFilePosture"], s["defaultNetworkPosture"], s["defaultCapabilitiesPosture"])
logpath = next((e.get("value") for e in s.get("globalEnv", []) if e.get("name") == "LOGPATH"), "missing")
print("logpath", logpath)
print("visibility", s.get("defaultVisibility", "missing"))
EOF
if [ "$(grep -c ' pinned$' "$TMP/config.txt")" = 4 ]; then ok "the config pins four images"; else bad "an image of the config has no version tag: $(grep NOT-PINNED "$TMP/config.txt")"; fi
if grep -qE '^limit [0-9]+(Mi|Gi)$' "$TMP/config.txt"; then ok "the config sets a memory limit"; else bad "the config sets no memory limit"; fi
if grep -q '^posture block block block$' "$TMP/config.txt"; then ok "the config blocks"; else bad "the posture is not block: $(grep posture "$TMP/config.txt")"; fi
if [ "$(awk '$1=="logpath"{print $2}' "$TMP/config.txt")" = "stdout" ]; then ok "the config logs to stdout (Q1)"; else bad "the config does not log to stdout: $(grep logpath "$TMP/config.txt")"; fi
if [ "$(awk '$1=="visibility"{print $2}' "$TMP/config.txt")" = "none" ]; then ok "the config has visibility off (Q2)"; else bad "the config does not have visibility off: $(grep visibility "$TMP/config.txt")"; fi

# 2. The script: the operator is pinned, the config of karmor is not used, ours is applied.
cat >"$TMP/bin/karmor" <<EOF
#!/usr/bin/env bash
echo "karmor \$*" >>"$TMP/calls"
EOF
cat >"$TMP/bin/kubectl" <<EOF
#!/usr/bin/env bash
echo "kubectl \$*" >>"$TMP/calls"
case "\$*" in *"get pods"*) cat "$TMP/pods.json" ;; *"get daemonsets"*) cat "$TMP/nodes" ;; esac
EOF
chmod +x "$TMP/bin/karmor" "$TMP/bin/kubectl"
pods() { # <memory limit or none> <ready>: one agent pod
	python3 - "$@" >"$TMP/pods.json" <<'EOF'
import json, sys
limits = {} if sys.argv[1] == "none" else {"memory": sys.argv[1]}
print(json.dumps({"items": [{
    "metadata": {"name": "kubearmor-bpf-containerd-abc12-x"},
    "spec": {"nodeName": "n1", "containers": [{"image": "kubearmor/kubearmor:v1.7.5", "resources": {"limits": limits}}]},
    "status": {"containerStatuses": [{"ready": sys.argv[2] == "true", "restartCount": 0}]}}]}))
EOF
}
run() {
	: >"$TMP/calls"
	PATH="$TMP/bin:$PATH" KARMOR="$TMP/bin/karmor" KUBEARMOR_WAIT_SECONDS=2 bash "$SCRIPT" "$@" >"$TMP/out" 2>&1
}
want="$(awk '$1=="limit"{print $2}' "$TMP/config.txt")"

echo 1 >"$TMP/nodes"
pods "$want" true
if run kind-test; then ok "the script ends with 0 when the agent is Ready with the limit"; else bad "the script failed: $(cat "$TMP/out")"; fi
if grep -qE '^karmor install .*--operator-tag v[0-9]+\.[0-9]+\.[0-9]+( |$)' "$TMP/calls"; then ok "the script pins the operator"; else bad "no --operator-tag with a version: $(cat "$TMP/calls")"; fi
if grep -qE '^karmor install .*--skip-deploy' "$TMP/calls"; then ok "karmor does not write its own config"; else bad "karmor writes its own config first, and the agent starts twice"; fi
if grep -qE '^kubectl --context kind-test .*apply -f .*config/kubearmor/kubearmorconfig.yaml' "$TMP/calls"; then ok "the script applies our config to the named context"; else bad "our config is not applied"; fi

echo 2 >"$TMP/nodes"
if run kind-test; then bad "the script passes when one of two nodes has no agent"; else ok "the script fails when one of two nodes has no agent"; fi
echo 1 >"$TMP/nodes"
pods none true
if run kind-test; then bad "the script passes when the agent has no memory limit"; else ok "the script fails when the agent has no memory limit"; fi
pods "$want" false
if run kind-test; then bad "the script passes when the agent is not Ready"; else ok "the script fails when the agent is not Ready"; fi

# 3. No other install: each `karmor install` in our steps pins the operator and skips the config of karmor.
check_installs() { # <file>...: prints the install lines without the pins; comments, tables and messages do not count
	grep -HnE '(karmor"?|KARMOR"?) install ' "$@" | grep -vE '^[^:]*:[0-9]+:[[:space:]]*(#|\||@?echo|")' | grep -vE -- '--operator-tag .*--skip-deploy' || true
}
printf 'bin/karmor install -b all --tag v1.7.5\n' >"$TMP/old-install"
if [ -n "$(check_installs "$TMP/old-install")" ]; then ok "positive control: the old install line is found"; else bad "the check does not find the old install line"; fi
left="$(cd "$ROOT" && check_installs Makefile docs/QUICKSTART.md hack/install-kubearmor.sh test/e2e/*.sh)"
if [ -z "$left" ]; then ok "every install is pinned"; else bad "an install without pins: $left"; fi
op="$(sed -n 's/^KUBEARMOR_OPERATOR_VERSION=//p' "$SCRIPT")"
if [ -n "$op" ] && grep -q -- "^karmor install --operator-tag $op --skip-deploy" "$ROOT/docs/QUICKSTART.md"; then ok "the QUICKSTART installs the operator version of the script"; else bad "the QUICKSTART does not install operator '$op'"; fi
if grep -q "memory.*$want\|$want.*memory" "$ROOT/docs/QUICKSTART.md"; then ok "the QUICKSTART names the limit"; else bad "the QUICKSTART does not name the limit $want"; fi
if grep -qF "kubectl apply -f config/kubearmor/kubearmorconfig.yaml" "$ROOT/docs/QUICKSTART.md"; then ok "the QUICKSTART applies our config (Q4)"; else bad "the QUICKSTART has no apply line for config/kubearmor/kubearmorconfig.yaml (Q4)"; fi

# 4. T-224: the kind-up context guard. It runs the REAL
# hack/kind-up-context-check.sh with a stub kubectl that reports one
# current-context. The guard must pass only when that context is kind-<cluster>,
# and must stop (loudly) on an empty KIND_CLUSTER, a foreign context, or no
# context. It never changes the context itself.
GUARD="$ROOT/hack/kind-up-context-check.sh"
set_ctx() { # <context>: the stub kubectl reports it as the current context
	printf '%s' "$1" >"$TMP/ctx"
	cat >"$TMP/bin/kubectl" <<EOF
#!/usr/bin/env bash
if [ "\$1" = config ] && [ "\$2" = current-context ]; then
	c=\$(cat "$TMP/ctx" 2>/dev/null) || c=
	if [ -n "\$c" ]; then printf '%s\n' "\$c"; exit 0; fi
	exit 1
fi
exit 0
EOF
	chmod +x "$TMP/bin/kubectl"
}
guard() { # <cluster>: run the real guard with the stub; output lands in $TMP/out
	PATH="$TMP/bin:$PATH" bash "$GUARD" "$1" >"$TMP/out" 2>&1
}

set_ctx ""
if guard ""; then bad "the guard passed when KIND_CLUSTER is empty"; else
	ok "the guard fails loudly when KIND_CLUSTER is empty"
	grep -q "KIND_CLUSTER is empty" "$TMP/out" || bad "the empty-KIND_CLUSTER message is missing: $(cat "$TMP/out")"
fi

set_ctx "kind-coxswain"
if guard "coxswain"; then ok "the guard passes when the context is kind-<cluster>"; else bad "the guard failed when the context is kind-<cluster>: $(cat "$TMP/out")"; fi

set_ctx "hermes"
if guard "coxswain"; then bad "the guard passed when the context points at another cluster"; else
	ok "the guard stops when the context points at another cluster"
	grep -q "hermes" "$TMP/out" || bad "the foreign-context message does not name it: $(cat "$TMP/out")"
fi

set_ctx ""
if guard "coxswain"; then bad "the guard passed when no context is set"; else
	ok "the guard fails when no context is set"
	grep -q "No kubectl context" "$TMP/out" || bad "the no-context message is missing: $(cat "$TMP/out")"
fi

# 5. T-226: the kind-up target installs KubeArmor (Q5), runs the context guard
# (T-224 (a)(i)), and matches an existing cluster's name with a whole-line grep
# ((a)(ii): a substring match would treat "cox" as "coxswain-dev"). These read
# the real Makefile's kind-up recipe.
kindup="$(awk '/^kind-up:/{f=1; print; next} f && /^[^[:space:]]/{exit} f{print}' "$ROOT/Makefile")"
if [ -n "$kindup" ]; then ok "the kind-up target is found"; else bad "the kind-up target is not found in the Makefile"; fi
if printf '%s\n' "$kindup" | grep -q 'hack/install-kubearmor.sh'; then ok "kind-up installs KubeArmor (Q5)"; else bad "kind-up does not call hack/install-kubearmor.sh (Q5)"; fi
if printf '%s\n' "$kindup" | grep -q 'hack/kind-up-context-check.sh'; then ok "kind-up runs the context guard (a-i)"; else bad "kind-up does not call hack/kind-up-context-check.sh (a-i)"; fi
if printf '%s\n' "$kindup" | grep -q 'get clusters | grep -qxF'; then ok "kind-up matches the cluster name with a whole-line grep (a-ii)"; else bad "kind-up does not use grep -qxF for the cluster name (a-ii)"; fi

# 6. T-226 (b): an empty KIND_CLUSTER must stop kind-up with the NAME message
# before any cluster is created. Run the REAL kind-up recipe with a stubbed
# kind/kubectl/docker/curl/karmor (no cluster, no network): the name check must
# fire ahead of "kind create cluster".
mkdir "$TMP/kindup"
for t in kind kubectl docker curl karmor; do
	printf '#!/usr/bin/env bash\necho "%s $*" >>"%s"\nexit 0\n' "$t" "$TMP/kindup-calls" >"$TMP/kindup/$t"
	chmod +x "$TMP/kindup/$t"
done
: >"$TMP/kindup-calls"
set +e
env -u MAKEFLAGS -u MAKELEVEL PATH="$TMP/kindup:$PATH" make -C "$ROOT" --no-print-directory kind-up KIND_CLUSTER="" KIND="$TMP/kindup/kind" >"$TMP/out" 2>&1
rc=$?
set -e
if [ "$rc" != 0 ]; then ok "kind-up stops when KIND_CLUSTER is empty (b)"; else bad "kind-up exited 0 when KIND_CLUSTER is empty (b)"; fi
if grep -q "KIND_CLUSTER is empty" "$TMP/out"; then ok "kind-up names the empty KIND_CLUSTER (b)"; else bad "the empty-KIND_CLUSTER message is missing: $(cat "$TMP/out")"; fi
if grep -q "create cluster" "$TMP/kindup-calls"; then bad "kind-up created a cluster when KIND_CLUSTER is empty (b): $(cat "$TMP/kindup-calls")"; else ok "kind-up did not create a cluster when KIND_CLUSTER is empty (b)"; fi

[ "$FAILED" = 0 ] || exit 1
echo "PASS"
