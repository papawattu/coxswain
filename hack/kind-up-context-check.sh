#!/usr/bin/env bash
# T-224: kind-up installs agent-sandbox and KubeArmor against the CURRENT
# kubectl context. When that context is another cluster (the homelab hazard),
# the install runs against the wrong cluster and the kind cluster it just
# created stays empty. This guard checks the context is the kind cluster
# kind-up is about to use, and stops otherwise.
#
# It is a check, not a fix: it never changes the context (no global side
# effect). kind-up calls it right after the create/skip block, where a fresh
# "kind create cluster" has already set the context to kind-<name>, so a fresh
# create passes. A cluster that already existed leaves the context as it was,
# and a context pointing at another cluster is exactly when this stops.
#
# The guard reads one current-context, which covers kubectl and the karmor
# call of install-kubearmor.sh (it is passed "$$(kubectl config
# current-context)") uniformly; bin/karmor has no verified --context flag, so
# a per-command flag could silently not reach it.
#
# usage: hack/kind-up-context-check.sh <kind-cluster-name>
set -euo pipefail

CLUSTER="${1:-}"
if [ -z "$CLUSTER" ]; then
	echo "KIND_CLUSTER is empty. Set KIND_CLUSTER=<name> before kind-up; an empty name would match every existing cluster and install against the wrong one." >&2
	exit 1
fi

EXPECTED="kind-$CLUSTER"
CTX="$(kubectl config current-context 2>/dev/null || true)"

if [ -z "$CTX" ]; then
	echo "No kubectl context is set; kind-up needs '$EXPECTED'. Create the cluster (kind create cluster --name $CLUSTER) or set it: kubectl config use-context $EXPECTED." >&2
	exit 1
fi

if [ "$CTX" != "$EXPECTED" ]; then
	echo "The current kubectl context is '$CTX', not '$EXPECTED'. kind-up would install agent-sandbox and KubeArmor against '$CTX', not the kind cluster '$CLUSTER'. Set it: kubectl config use-context $EXPECTED." >&2
	exit 1
fi

echo "The kubectl context is '$CTX', the kind cluster '$CLUSTER'."
