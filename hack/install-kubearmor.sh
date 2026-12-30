#!/usr/bin/env bash
# Installs KubeArmor with pinned images and a memory limit (T-208).
#
# karmor installs only the operator (--skip-deploy). The configuration comes
# from config/kubearmor/kubearmorconfig.yaml, so the agent starts once, with
# the right limit. It takes the posture from the ConfigMap up to 30 seconds
# after its start. karmor always takes the newest
# release of the Helm chart; it has no flag to pin it. Our config pins every
# image that the operator starts.
#
# usage: hack/install-kubearmor.sh <kubectl context>
#   KARMOR                  the karmor binary (default bin/karmor, downloaded if missing)
#   KUBEARMOR_WAIT_SECONDS  how long to wait for the agents (default 300)
set -euo pipefail

CTX="${1:?usage: hack/install-kubearmor.sh <kubectl context>}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CONFIG="$ROOT/config/kubearmor/kubearmorconfig.yaml"
KARMOR_VERSION=1.4.9
KUBEARMOR_OPERATOR_VERSION=v1.7.8
KARMOR="${KARMOR:-$ROOT/bin/karmor}"
WAIT="${KUBEARMOR_WAIT_SECONDS:-300}"

if [ ! -x "$KARMOR" ]; then
	mkdir -p "$(dirname "$KARMOR")"
	curl -sfL "https://github.com/kubearmor/kubearmor-client/releases/download/v${KARMOR_VERSION}/karmor_${KARMOR_VERSION}_linux_amd64.tar.gz" |
		tar xz -C "$(dirname "$KARMOR")" karmor
fi

# karmor has no --context flag: it takes the current context. Give it a copy of
# the kubeconfig with this context, so the user's kubeconfig does not change.
TMPCONF="$(mktemp)"
trap 'rm -f "$TMPCONF"' EXIT
kubectl --context "$CTX" config view --raw --minify --flatten >"$TMPCONF"
KUBECONFIG="$TMPCONF" "$KARMOR" install --operator-tag "$KUBEARMOR_OPERATOR_VERSION" --skip-deploy
kubectl --context "$CTX" apply -f "$CONFIG"

want="$(sed -n 's/^ *memory: *\([0-9]*[MG]i\)$/\1/p' "$CONFIG" | head -1)"
end=$(($(date +%s) + WAIT))
while :; do
	# <pod> <image> <memory limit> <ready>
	agents="$(kubectl --context "$CTX" -n kubearmor get pods -l kubearmor-app=kubearmor -o json | python3 -c '
import json, sys
for p in json.load(sys.stdin)["items"]:
    c = p["spec"]["containers"][0]
    s = (p["status"].get("containerStatuses") or [{}])[0]
    print(p["metadata"]["name"], c["image"], c.get("resources", {}).get("limits", {}).get("memory", "none"), str(s.get("ready", False)).lower())
')"
	nodes="$(kubectl --context "$CTX" -n kubearmor get daemonsets -l kubearmor-app=kubearmor -o jsonpath='{.items[*].status.desiredNumberScheduled}' | awk '{for (i = 1; i <= NF; i++) n += $i; print n + 0}')"
	if [ -n "$agents" ] && [ "$(grep -c " $want true$" <<<"$agents")" = "$nodes" ] && ! grep -qv " $want true$" <<<"$agents"; then break; fi
	if [ "$(date +%s)" -ge "$end" ]; then
		echo "FAIL: after $WAIT s, not every KubeArmor agent ($nodes nodes) is Ready with the memory limit $want:"
		echo "${agents:-(no agent pod)}"
		exit 1
	fi
	sleep 2
done
for d in kubearmor-operator kubearmor-controller kubearmor-relay; do
	kubectl --context "$CTX" -n kubearmor rollout status "deployment/$d" --timeout="${WAIT}s"
done
echo "$agents"
echo "KubeArmor is installed: operator $KUBEARMOR_OPERATOR_VERSION, memory limit $want for each agent"
echo "Wait one minute before the first Loop: KubeArmor is Ready up to 30 seconds before it blocks"
