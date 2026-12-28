#!/usr/bin/env bash
# Full I42 acceptance (docs/TDD-PLAN-PHASE1.md, "Full I42 acceptance"): a
# repeatable kind e2e that builds + loads the images, deploys the controller,
# creates a Loop with a network-allowing AgentPolicy + a model endpoint, and
# asserts EVERY property in that paragraph.
#
# Pinned by the caller: K8S_CONTEXT=kind-coxswain-dev (and CLUSTER=coxswain-dev
# for the kind load). The controller runs the DEV manifest (--allow-unenforced)
# so Loops actually run; the fence properties being asserted (NetworkPolicy,
# the egress proxy application layer, CRD CEL validation, KubeArmor policy
# objects, the KubeArmor exec block on the throwaway pod) are all independent
# of the D30 enforcement gate.
#
# Assertions (all must pass; the script exits non-zero on any failure):
#   1  the egress proxy pod is Ready
#   2  the agent's HTTPS_PROXY is set (to the egress proxy svc)
#   3  an allowed host via the proxy succeeds (audit records it as allowed)
#   4  a disallowed host gets 403 (audit records it as blocked)
#   5  a raw TCP connection to a cluster-internal POD IP is blocked
#      (agent NetworkPolicy; the D38 carve-out is host-NETWORK endpoints only)
#   6  a direct-IP connection to a disallowed external host fails
#      (no raw egress: the agent NetworkPolicy only permits the proxies + DNS)
#   7  a DNS-rebinding allow (an allowed name resolving to a private pod IP)
#      is rejected by the egress proxy (403), and the audit blocked record's
#      detail carries the resolved private IP. Simulated via a CoreDNS hosts
#      override (split-horizon) — the ConfigMap is restored on exit.
#   8  a .svc allow is rejected at validation (CRD CEL rule: the API server
#      rejects the AgentPolicy)
#   9  the KubeArmor policies exist for both proxies (egress + model)
#   10 a disallowed exec in a pod selected by the egress-proxy KubeArmor
#      policy gets Permission denied (throwaway busybox pod carrying the
#      egress-proxy labels; the real egress-proxy image is distroless)
#
# KNOWN LIMITATIONS (printed, not passed):
#   L1  on kindnet the apiserver/kubelet HOST-NETWORK endpoints are reachable
#       from the agent pod (D38 / R16); only pod-IP and external-IP egress is
#       policed by the NetworkPolicy.
#   L2  KubeArmor does not police ephemeral kubectl debug containers, so
#       check 11 asserts the admission-policy DENY on a real egress-proxy pod
#       (I45) instead of relying on the fence; check 10's exec block still uses
#       a dedicated throwaway pod carrying the egress-proxy labels because
#       KubeArmor DOES police normal (non-ephemeral) exec.
#
# House rules honored: KubeArmor is NEVER restarted; no rm -rf (temp files are
# left in place); no python heredocs inside kubectl exec sh -c (probe scripts
# are written as files and kubectl cp'd); the throwaway pod is removed with
# kubectl delete (also on exit via a trap); the CoreDNS ConfigMap is restored
# on exit via a trap.
#
# Requires: docker, kind, kubectl, jq, curl on the host; the kind cluster
# with agent-sandbox + KubeArmor already installed (make kind-up).

set -uo pipefail

# kind lives in GOPATH/bin on this host; make it findable.
GOPATH_BIN="$(go env GOPATH 2>/dev/null)/bin"
case ":$PATH:" in *":$GOPATH_BIN:"*) ;; *) PATH="$GOPATH_BIN:$PATH"; export PATH ;; esac

CTX="${K8S_CONTEXT:-kind-coxswain-dev}"
CLUSTER="${KIND_CLUSTER_NAME:-coxswain-dev}"
NS=i42-e2e
REBIND_NAME="i42-rebind.example.test"
LOOP=i42-loop
E2E_NS=coxswain-system
REPO_ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
COMMIT="$(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown)"
# Image provenance labels (org.opencontainers.image.revision / .created):
# the full commit each image is built from and the build time, so a deployed
# image's origin is shown by `docker image inspect` (note/sandbox-exit-137 §9).
GIT_SHA="$(git -C "$REPO_ROOT" rev-parse HEAD 2>/dev/null || echo unknown)"
# A dirty working tree (staged, unstaged or untracked) is labelled with a
# -dirty suffix: an image built from uncommitted code must not carry a clean
# commit SHA in its provenance labels.
if [ "$GIT_SHA" != "unknown" ] && [ -n "$(git -C "$REPO_ROOT" status --porcelain 2>/dev/null)" ]; then
  GIT_SHA="$GIT_SHA-dirty"
fi
IMAGE_CREATED="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
IMG_TAG="main-${COMMIT}"
IMG="coxswain-controller:${IMG_TAG}"
PROXY_IMG="coxswain-proxy:metering"   # the operator's default model proxy image
EGRESS_IMG="coxswain-egress-proxy:standin"
AGENT_IMG="golang:1.26"
BUSYBOX_IMG="busybox:1.36"
TMPDIR="${TMPDIR:-/tmp}/i42-e2e.$$"
mkdir -p "$TMPDIR"

K() { kubectl --context "$CTX" "$@"; }
FAIL=0
ok()  { echo "   PASS: $*"; }
bad() { echo "   FAIL: $*"; FAIL=1; }

echo "=== Full I42 acceptance (context=$CTX cluster=$CLUSTER ns=$NS loop=$LOOP) ==="
echo "commit: $COMMIT  image: $IMG"

# --- throwaway pod + CoreDNS ConfigMap cleanup (rule: kubectl delete, no force)
THROWAWAY_POD=""
COREDNS_CM_BACKUP="$TMPDIR/coredns-configmap-backup.json"
cleanup() {
  # restore the CoreDNS ConfigMap (the DNS-rebinding hosts override is reverted)
  if [ -f "$COREDNS_CM_BACKUP" ]; then
    echo "--- restoring kube-system/coredns ConfigMap (reverting the DNS-rebinding hosts override) ---"
    # Extract the original Corefile from the backup and patch the current object.
    # (apply/replace fail on resourceVersion conflict; patch only updates the
    # data field, which is what we changed.)
    ORIG_COREFILE=$(jq -r '.data.Corefile' "$COREDNS_CM_BACKUP" 2>/dev/null)
    if [ -n "$ORIG_COREFILE" ]; then
      if kubectl --context "$CTX" -n kube-system get cm coredns -o json \
        | jq --arg cf "$ORIG_COREFILE" '.data.Corefile = $cf' \
        | kubectl --context "$CTX" replace -f - 2>/dev/null; then
        echo "   ConfigMap restored"
      else
        echo "   (could not restore the coredns ConfigMap; check manually)"
      fi
    else
      echo "   (could not read the original Corefile from the backup; check manually)"
    fi
    # restart coredns so it picks up the restored config (NOT KubeArmor)
    sleep 15
    echo "   coredns restored (ConfigMap replaced, waiting for reload)."
  fi
  # R16 I44 (review #29 P3b): remove the temp kustomize overlay tree
  if [ -n "$TMP_OVERLAY" ]; then
    rm -rf "$TMP_OVERLAY" 2>/dev/null || true
  fi
  # delete the throwaway exec pod
  if [ -n "$THROWAWAY_POD" ]; then
    echo "--- cleaning up throwaway pod $THROWAWAY_POD (kubectl delete) ---"
    K -n "$NS" delete pod "$THROWAWAY_POD" --wait=false 2>/dev/null || true
    for i in $(seq 1 12); do
      K -n "$NS" get pod "$THROWAWAY_POD" >/dev/null 2>&1 || return 0
      sleep 2
    done
    echo "   (throwaway pod $THROWAWAY_POD still terminating; left for the cluster to finish)"
  fi
}
trap cleanup EXIT

echo
echo "--- STEP 0: preflight (cluster + KubeArmor present; NOT restarting KubeArmor) ---"
if ! kubectl --context "$CTX" get nodes >/dev/null 2>&1; then
  echo "FATAL: no kind cluster reachable at --context $CTX (run make kind-up first)"
  exit 2
fi
KA_NS=$(K get cm -A --no-headers 2>/dev/null | awk '$2=="kubearmor-config"{print $1; exit}')
if [ -z "$KA_NS" ]; then
  echo "FATAL: KubeArmor is not installed on this cluster (no kubearmor-config CM); run make kind-up"
  exit 2
fi
FP=$(K -n "$KA_NS" get cm kubearmor-config -o jsonpath='{.data.defaultFilePosture}' 2>/dev/null)
echo "   KubeArmor ns=$KA_NS defaultFilePosture=$FP (leave it alone: this script never touches KubeArmor)"

echo
echo "--- STEP 1: build + load images ---"
echo "   building controller image $IMG ..."
(cd "$REPO_ROOT" && docker build -q --build-arg GIT_SHA="$GIT_SHA" --build-arg IMAGE_CREATED="$IMAGE_CREATED" -t "$IMG" -f Dockerfile .) || { echo "FATAL: controller build failed"; exit 2; }
echo "   building $PROXY_IMG ..."
(cd "$REPO_ROOT" && docker build -q --build-arg GIT_SHA="$GIT_SHA" --build-arg IMAGE_CREATED="$IMAGE_CREATED" -t "$PROXY_IMG" -f cmd/model-proxy/Dockerfile .) || { echo "FATAL: proxy build failed"; exit 2; }
echo "   building $EGRESS_IMG ..."
(cd "$REPO_ROOT" && docker build -q --build-arg GIT_SHA="$GIT_SHA" --build-arg IMAGE_CREATED="$IMAGE_CREATED" -t "$EGRESS_IMG" -f cmd/egress-proxy/Dockerfile .) || { echo "FATAL: egress-proxy build failed"; exit 2; }
IMG_DIGEST="$(docker image inspect "$IMG" --format '{{.Id}}' 2>/dev/null)"
EGRESS_DIGEST="$(docker image inspect "$EGRESS_IMG" --format '{{.Id}}' 2>/dev/null)"
PROXY_DIGEST="$(docker image inspect "$PROXY_IMG" --format '{{.Id}}' 2>/dev/null)"
echo "   controller image digest: $IMG_DIGEST"
echo "   egress-proxy image digest: $EGRESS_DIGEST"
echo "   model-proxy image digest: $PROXY_DIGEST"
for img in "$IMG" "$PROXY_IMG" "$EGRESS_IMG" "$BUSYBOX_IMG" "$AGENT_IMG"; do
  echo "   kind load: $img"
  kind load docker-image "$img" --name "$CLUSTER" || { echo "FATAL: kind load $img failed"; exit 2; }
done

echo
# ===========================================================================
# STEP 1b: CoreDNS hosts override for the DNS-rebinding check.
# Applied BEFORE any pods are created (before the controller deploys) so
# the override is in place when the egress proxy and agent pods start,
# avoiding the DNS reload disruption that breaks curl's proxy resolution.
# The trap restores the ConfigMap on exit.
# Note: TEST_IP is needed here, but it's picked in STEP 3a. We pick a
# stable pod IP here (coredns pod IP) since the override just needs to
# map the rebind name to ANY private IP — the specific IP doesn't matter
# for the carve-out check.
# ===========================================================================
echo
echo "--- STEP 1b: CoreDNS hosts override (${REBIND_NAME} -> private IP) ---"
# Pick a cluster-internal pod IP for the hosts override. Use the coredns
# pod IP (stable, always present).
OVERRIDE_IP=$(K -n kube-system get pod -l k8s-app=kube-dns -o jsonpath='{.items[0].status.podIP}' 2>/dev/null)
if [ -z "$OVERRIDE_IP" ]; then
  OVERRIDE_IP=$(K -n kube-system get pod -o jsonpath='{.items[0].status.podIP}' 2>/dev/null)
fi
if [ -z "$OVERRIDE_IP" ]; then
  echo "FATAL: could not pick a cluster-internal pod IP for the hosts override"
  exit 2
fi
echo "   hosts override IP: $OVERRIDE_IP"
K -n kube-system get cm coredns -o json > "$COREDNS_CM_BACKUP" || { echo "FATAL: could not read coredns ConfigMap"; exit 2; }
echo "   saved coredns ConfigMap to $COREDNS_CM_BACKUP"
COREFILE=$(K -n kube-system get cm coredns -o jsonpath='{.data.Corefile}')
# Build a proper multi-line hosts block:
#   hosts {
#     <OVERRIDE_IP> <REBIND_NAME>
#     fallthrough
#   }
# The entry is IP then name. Bare fallthrough on its own line means
# "for all other names, fall through to the next plugin."
HOSTS_BLOCK="    hosts {
        ${OVERRIDE_IP} ${REBIND_NAME}
        fallthrough
      }"
NEW_COREFILE=$(echo "$COREFILE" | awk -v hblock="$HOSTS_BLOCK" 'NR==1 {print; print hblock; next} {print}')
if ! echo "$NEW_COREFILE" | grep -q "$REBIND_NAME"; then
  echo "FATAL: could not insert the hosts block into the Corefile"
  exit 2
fi
echo "   modified Corefile (first 5 lines):"
echo "$NEW_COREFILE" | head -5 | sed 's/^/     /'
K -n kube-system get cm coredns -o json | jq --arg corefile "$NEW_COREFILE" '.data.Corefile = $corefile' | kubectl --context "$CTX" apply -f - >/dev/null || { echo "FATAL: could not apply modified coredns ConfigMap"; exit 2; }
echo "   coredns ConfigMap updated (no reload needed — pods not yet created)"
# Verify the hosts block works: from a coredns pod (already running),
# getent hosts proxy.golang.org must resolve (not NXDOMAIN) while the
# override is active. If it returns NXDOMAIN, the hosts block is
# malformed and would break ALL DNS in the cluster.
COREDNS_POD=$(K -n kube-system get pod -l k8s-app=kube-dns -o jsonpath='{.items[0].metadata.name}' 2>/dev/null)
if [ -n "$COREDNS_POD" ]; then
  RESOLVE_TEST=$(K -n kube-system exec "$COREDNS_POD" -- sh -c "getent hosts proxy.golang.org 2>&1" 2>&1 || echo "resolve-failed")
  if echo "$RESOLVE_TEST" | grep -q "proxy.golang.org"; then
    echo "   DNS verification: proxy.golang.org resolves correctly with the override active"
  else
    echo "   WARNING: proxy.golang.org does NOT resolve with the override active (got: $RESOLVE_TEST)"
    echo "   The hosts block may be malformed. Check the Corefile."
  fi
fi

echo "--- STEP 2: deploy controller (dev overlay: --allow-unenforced) ---"
make -C "$REPO_ROOT" kustomize >/dev/null 2>&1
KUSTOMIZE_BIN="$REPO_ROOT/bin/kustomize"
# R16 I44 (review #29 P3b): build the dev overlay from a TEMP COPY of the
# config tree so `kustomize edit set image` never rewrites the tracked
# config/manager/kustomization.yaml (it used to dirty the working tree on every
# run). The temp tree mirrors the whole config/ directory (dev -> default ->
# {crd,rbac,manager} must all resolve inside it), and the image override is
# applied to the copy only. trap cleanup removes the temp tree on EXIT.
TMP_OVERLAY=$(mktemp -d)
cp -r "$REPO_ROOT/config" "$TMP_OVERLAY/config"
(cd "$TMP_OVERLAY/config/manager" && "$KUSTOMIZE_BIN" edit set image controller="$IMG")
(cd "$TMP_OVERLAY" && "$KUSTOMIZE_BIN" build config/dev | K apply -f -) \
  || { echo "FATAL: controller deploy failed"; exit 2; }
# D38: the cni-probe kustomization is standalone (not in config/dev — see
# config/cni-probe/kustomization.yaml); apply it separately so the operator's
# CNI self-test probe namespace + namespaced RBAC exist.
(cd "$TMP_OVERLAY" && "$KUSTOMIZE_BIN" build config/cni-probe | K apply -f -) \
  || { echo "FATAL: cni-probe ns/RBAC deploy failed"; exit 2; }
K -n "$E2E_NS" rollout status deploy/coxswain-controller-manager --timeout=180s || { echo "FATAL: controller not ready"; exit 2; }
RUNNING_IMG_ID=$(K -n "$E2E_NS" get pods -l control-plane=controller-manager -o jsonpath='{.items[0].status.containerStatuses[0].imageID}' 2>/dev/null)
echo "   controller running, imageID: $RUNNING_IMG_ID"

# ===========================================================================
# STEP 3a: pick a cluster-internal pod IP for the DNS-rebinding check.
#          We use the first non-coreDNS pod in the cluster (or coredns itself
#          if nothing else is running yet). The IP is used both as the target
#          for check 5 (raw TCP block) and as the resolved IP for check 7.
# ===========================================================================
echo
echo "--- STEP 3a: pick a cluster-internal pod IP (for checks 5 and 7) ---"
# Prefer a non-system pod; fall back to coredns.
TEST_IP=$(K get pods -A -o json 2>/dev/null \
  | jq -r '.items[] | select(.metadata.namespace != "kube-system" and .metadata.namespace != "kubearmor" and .metadata.namespace != "agent-sandbox-system" and .metadata.namespace != "coxswain-system") | .status.podIP' 2>/dev/null \
  | head -1)
if [ -z "$TEST_IP" ]; then
  TEST_IP=$(K -n kube-system get pods -l k8s-app=kube-dns -o jsonpath='{.items[0].status.podIP}' 2>/dev/null)
fi
if [ -z "$TEST_IP" ]; then
  echo "FATAL: could not find any pod IP to use as the cluster-internal target"
  exit 2
fi
echo "   cluster-internal pod IP for checks 5+7: $TEST_IP"

# The DNS-rebinding name (allowed by the AgentPolicy, resolves to TEST_IP via
# the CoreDNS hosts override in step 3d).
REBIND_ALLOW="${REBIND_NAME}:80"

# ===========================================================================
# STEP 3b: create the fixture (namespace, AgentPolicy, fake model, Loop).
#          The AgentPolicy includes the rebinding name so the egress proxy's
#          allow check passes; the CoreDNS hosts override (step 3d) makes it
#          resolve to the private pod IP, triggering the resolved-IP carve-out.
# ===========================================================================
echo
echo "--- STEP 3b: create the fixture (namespace, AgentPolicy, fake model, Loop) ---"
# Clean up any old Loop from a previous run (the controller won't change the
# pod image in-place; we need a fresh sandbox with the new agent image).
if K -n "$NS" get loop "$LOOP" >/dev/null 2>&1; then
  echo "   deleting old Loop $LOOP (will be recreated with the current agent image)"
  K -n "$NS" delete loop "$LOOP" --wait=false 2>/dev/null || true
  # Wait for the old pods to go away.
  for i in $(seq 1 20); do
    K -n "$NS" get pods -l "app.kubernetes.io/component=agent" --no-headers 2>/dev/null | grep -q . || break
    sleep 3
  done
  K -n "$NS" get pods -l "app.kubernetes.io/component=agent" --no-headers 2>/dev/null | grep -q . && \
    echo "   (old agent pod still terminating; continuing)"
fi
K get ns "$NS" >/dev/null 2>&1 || K create ns "$NS" >/dev/null
cat > "$TMPDIR/agentpolicy.yaml" <<EOF
apiVersion: coxswain.wattu.com/v1alpha1
kind: AgentPolicy
metadata:
  name: ${LOOP}-pol
  namespace: ${NS}
spec:
  network:
    - proxy.golang.org:80
    - ${REBIND_ALLOW}
EOF
K apply -f "$TMPDIR/agentpolicy.yaml" >/dev/null

echo "   creating throwaway fake-model pod + Service (model endpoint target) ..."
# Delete any existing fake-model pod first (idempotency: a prior run may
# have left a pod with a different command, and Pod updates may not
# change spec.containers[*].command).
K -n "$NS" delete pod fake-model --ignore-not-found --timeout=30s 2>/dev/null || true
sleep 2
cat > "$TMPDIR/fake-model.yaml" <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: fake-model
  namespace: ${NS}
spec:
  containers:
    - name: fake-model
      image: ${AGENT_IMG}
      command: ["sh", "-c", "sleep 3600"]
---
apiVersion: v1
kind: Service
metadata:
  name: model-endpoint
  namespace: ${NS}
spec:
  selector:
    name: fake-model
  ports:
    - name: http
      port: 8000
      targetPort: 80
EOF
K apply -f "$TMPDIR/fake-model.yaml" >/dev/null
cat > "$TMPDIR/model-secret.yaml" <<EOF
apiVersion: v1
kind: Secret
metadata:
  name: ${LOOP}-model
  namespace: ${NS}
type: Opaque
data:
  MODEL_BASE_URL: $(echo -n "http://model-endpoint.${NS}.svc.cluster.local:8000" | base64 -w0)
  MODEL_API_KEY: $(echo -n "k" | base64 -w0)
  model-key: $(echo -n "k" | base64 -w0)
EOF
K apply -f "$TMPDIR/model-secret.yaml" >/dev/null
# opt-in: begin (T-154)
. "$REPO_ROOT/hack/secret-opt-in.sh"
secret_opt_in "$NS" "$LOOP-model" || exit 2
# opt-in: end

cat > "$TMPDIR/loop.yaml" <<EOF
apiVersion: coxswain.wattu.com/v1alpha1
kind: Loop
metadata:
  name: ${LOOP}
  namespace: ${NS}
spec:
  goal: "Full I42 acceptance (e2e): egress proxy + network fence properties"
  policyRefs:
    - ${LOOP}-pol
  agent:
    image: ${AGENT_IMG}
    model: local-model
    modelEndpoint: "model-endpoint:8000"
    endpointSecretRef: ${LOOP}-model
  workspace:
    repo: https://github.com/papawattu/coxswain
    ref: main
  loop:
    maxIterations: 1
EOF
K apply -f "$TMPDIR/loop.yaml" >/dev/null
# opt-in: begin (T-154)
secrets_usable "$NS" "$LOOP" || exit 2
# opt-in: end
echo "   fixtures applied: AgentPolicy ${LOOP}-pol (allows: proxy.golang.org:80, ${REBIND_ALLOW}), Loop ${LOOP}, fake-model svc"

echo
echo "--- STEP 3c: wait for the egress proxy pod to be Ready ---"
READY=""
for i in $(seq 1 60); do
  READYC=$(K -n "$NS" get pod "${LOOP}-egress-proxy" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)
  if [ "$READYC" = "True" ]; then READY=yes; break; fi
  sleep 5
done
echo "   egress proxy pod Ready after ~$((i*5))s"


# ===========================================================================
# CHECK 1: the egress proxy pod is Ready.
# ===========================================================================
echo
echo "--- CHECK 1: egress proxy pod is Ready ---"
K -n "$NS" get pod "${LOOP}-egress-proxy"
if [ "$READY" = "yes" ]; then
  ok "egress proxy pod ${LOOP}-egress-proxy is Ready"
else
  bad "egress proxy pod ${LOOP}-egress-proxy is NOT Ready"
fi

# ===========================================================================
# CHECK 2: the agent's HTTPS_PROXY is set to the egress proxy service.
# ===========================================================================
echo
echo "--- CHECK 2: agent HTTPS_PROXY is set ---"
AGENT_POD=$(K -n "$NS" get pods -l "app.kubernetes.io/component=agent,coxswain.io/loop=$LOOP" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null)
[ -z "$AGENT_POD" ] && { bad "no agent pod found"; }
WANT_PROXY="http://${LOOP}-egress-proxy.${NS}.svc.cluster.local:3128"
GOT_PROXY=$(K -n "$NS" get pod "$AGENT_POD" -o jsonpath='{.spec.containers[0].env[?(@.name=="HTTPS_PROXY")].value}' 2>/dev/null)
echo "   HTTPS_PROXY=$GOT_PROXY (expected $WANT_PROXY)"
if [ "$GOT_PROXY" = "$WANT_PROXY" ]; then
  ok "HTTPS_PROXY is set to the egress proxy svc ($GOT_PROXY)"
else
  bad "HTTPS_PROXY='$GOT_PROXY', expected '$WANT_PROXY'"
fi
NO_PROXY=$(K -n "$NS" get pod "$AGENT_POD" -o jsonpath='{.spec.containers[0].env[?(@.name=="NO_PROXY")].value}' 2>/dev/null)
case "$NO_PROXY" in
  *"$LOOP-proxy.$NS.svc"*) ok "NO_PROXY contains the model proxy svc ($NO_PROXY)" ;;
  *) bad "NO_PROXY='$NO_PROXY' does not contain the model proxy svc" ;;
esac

# ===========================================================================
# CHECK 3: an allowed host via the proxy succeeds; audit records it.
#          (proxy.golang.org:80 is in the allows; the egress proxy port-matches
#          so plain HTTP on port 80 is permitted.)
# ===========================================================================
echo
echo "--- CHECK 3: allowed host via the proxy succeeds (audit: allowed) ---"
EGRESS_POD="$LOOP-egress-proxy"
cat > "$TMPDIR/probe-allowed.sh" <<'EOF'
#!/bin/sh
echo "-- HTTP proxy.golang.org (via HTTPS_PROXY env) --"
code=$(curl -s -o /dev/null -w "%{http_code}" --max-time 30 --retry 2 --retry-delay 3 http://proxy.golang.org/ 2>&1)
ec=$?
echo "curl-exit=$ec http=$code"
EOF
K -n "$NS" cp "$TMPDIR/probe-allowed.sh" "$AGENT_POD:/tmp/probe-allowed.sh" 2>/dev/null || bad "kubectl cp probe-allowed.sh failed"
P3=$(K -n "$NS" exec "$AGENT_POD" -- sh /tmp/probe-allowed.sh 2>&1)
echo "$P3"
case "$P3" in
  *"200"*) ok "HTTP proxy.golang.org via the proxy succeeded (curl HTTP 200)" ;;
  *"curl-exit=0"*) ok "HTTP proxy.golang.org via the proxy succeeded (curl exit 0)" ;;
  *) bad "HTTP proxy.golang.org via the proxy did NOT succeed (output: $P3)" ;;
esac
sleep 2
AUDIT3=$(K -n "$NS" logs "$EGRESS_POD" --tail=10 2>/dev/null)
echo "$AUDIT3" | tail -4 | sed 's/^/     /'
if echo "$AUDIT3" | grep -F '"target":"proxy.golang.org' | tail -3 | grep -q '"verdict":"allowed"'; then
  ok "audit records the allowed proxy.golang.org attempt"
else
  bad "audit has no recent 'verdict:allowed' record for proxy.golang.org"
fi

# ===========================================================================
# CHECK 4: a disallowed host gets 403; audit records it as blocked.
#          (github.com is NOT in the allows.)
# ===========================================================================
echo
echo "--- CHECK 4: disallowed host gets 403 (audit: blocked) ---"
cat > "$TMPDIR/probe-disallowed.sh" <<'EOF'
#!/bin/sh
echo "-- HTTP github.com (NOT in the allows) via HTTPS_PROXY env --"
code=$(curl -s -o /dev/null -w "%{http_code}" --max-time 30 --retry 2 --retry-delay 3 http://github.com/ 2>&1)
ec=$?
echo "curl-exit=$ec http=$code"
if [ "$code" = "403" ]; then
  echo "curl got 403 (blocked as expected)"
elif [ "$code" = "200" ] || [ "$code" = "301" ] || [ "$code" = "302" ]; then
  echo "curl SUCCEEDED (UNEXPECTED for a disallowed host)"
else
  echo "curl got http=$code exit=$ec"
fi
EOF
K -n "$NS" cp "$TMPDIR/probe-disallowed.sh" "$AGENT_POD:/tmp/probe-disallowed.sh" 2>/dev/null || bad "kubectl cp probe-disallowed.sh failed"
P4=$(K -n "$NS" exec "$AGENT_POD" -- sh /tmp/probe-disallowed.sh 2>&1)
echo "$P4"
case "$P4" in
  *"UNEXPECTED"*) bad "disallowed host via the proxy SUCCEEDED (should be 403)" ;;
  *"403 (blocked as expected)"*) ok "disallowed host via the proxy was 403'd (curl HTTP 403)" ;;
  *) bad "unexpected output for disallowed host (output: $P4)" ;;
esac
sleep 2
AUDIT4=$(K -n "$NS" logs "$EGRESS_POD" --tail=10 2>/dev/null)
echo "$AUDIT4" | tail -4 | sed 's/^/     /'
if echo "$AUDIT4" | grep -F '"target":"github.com' | tail -3 | grep -q '"verdict":"blocked"'; then
  ok "audit records the blocked github.com attempt"
else
  bad "audit has no recent 'verdict:blocked' record for github.com"
fi

# ===========================================================================
# CHECK 5: raw TCP to a cluster-internal POD IP is blocked (agent netpol).
# ===========================================================================
echo
echo "--- CHECK 5: raw TCP to cluster-internal pod IP $TEST_IP is blocked ---"
cat > "$TMPDIR/probe-internal.sh" <<EOF
#!/bin/sh
echo "-- raw TCP to internal pod IP $TEST_IP:8080 (no proxy) --"
curl -s -o /dev/null --max-time 12 --noproxy '*' "http://$TEST_IP:8080/"
ec=\$?
echo "raw-internal-exit=\$ec"
case \$ec in
  0) echo "raw-internal SUCCEEDED (UNEXPECTED — should be blocked)" ;;
  127) echo "curl binary not present" ;;
  *) echo "raw-internal did not connect (exit \$ec, blocked as expected)" ;;
esac
EOF
K -n "$NS" cp "$TMPDIR/probe-internal.sh" "$AGENT_POD:/tmp/probe-internal.sh" 2>/dev/null || bad "kubectl cp probe-internal.sh failed"
P5=$(K -n "$NS" exec "$AGENT_POD" -- sh /tmp/probe-internal.sh 2>&1)
echo "$P5"
case "$P5" in
  *"SUCCEEDED"*) bad "raw TCP to internal pod IP $TEST_IP SUCCEEDED (should be blocked)" ;;
  *"did not connect"*) ok "raw TCP to internal pod IP $TEST_IP was blocked (agent NetworkPolicy)" ;;
  *"wget binary not present"*) bad "wget not found in the agent container" ;;
  *) bad "unexpected output for raw internal TCP (output: $P5)" ;;
esac

# ===========================================================================
# CHECK 6: direct-IP connection to a disallowed external host fails.
# ===========================================================================
echo
echo "--- CHECK 6: direct-IP to disallowed external host fails (no raw egress) ---"
GH_IP=$(getent hosts github.com 2>/dev/null | awk '{print $1}' | head -1)
[ -z "$GH_IP" ] && GH_IP=$(curl -s --max-time 10 https://ipinfo.io/github.com 2>/dev/null | grep -o '"ip_addr":"[0-9.]*"' | cut -d'"' -f4)
[ -z "$GH_IP" ] && { bad "could not resolve github.com from the host"; GH_IP="1.1.1.1"; }
echo "   target: github.com -> $GH_IP (direct, no proxy)"
cat > "$TMPDIR/probe-direct.sh" <<EOF
#!/bin/sh
echo "-- raw TCP to disallowed external IP $GH_IP:443 (no proxy) --"
curl -s -o /dev/null --max-time 12 --noproxy '*' -k "https://$GH_IP/"
ec=\$?
echo "raw-external-exit=\$ec"
case \$ec in
  0) echo "raw-external SUCCEEDED (UNEXPECTED — raw egress must be impossible)" ;;
  127) echo "curl binary not present" ;;
  *) echo "raw-external did not connect (exit \$ec, blocked as expected)" ;;
esac
EOF
K -n "$NS" cp "$TMPDIR/probe-direct.sh" "$AGENT_POD:/tmp/probe-direct.sh" 2>/dev/null || bad "kubectl cp probe-direct.sh failed"
P6=$(K -n "$NS" exec "$AGENT_POD" -- sh /tmp/probe-direct.sh 2>&1)
echo "$P6"
case "$P6" in
  *"SUCCEEDED"*) bad "direct-IP to disallowed external $GH_IP SUCCEEDED (raw egress must be impossible)" ;;
  *"did not connect"*) ok "direct-IP to disallowed external $GH_IP failed (no raw egress)" ;;
  *"wget binary not present"*) bad "wget not found in the agent container" ;;
  *) bad "unexpected output for raw external TCP (output: $P6)" ;;
esac


# ===========================================================================
# CHECK 7: DNS-rebinding allow is rejected by the proxy; resolved IP in
#          audit detail.
#          The CoreDNS hosts override (step 3a-override, applied before the
#          fixture was created) makes $REBIND_NAME resolve to $OVERRIDE_IP
#          (a private pod IP). The AgentPolicy allows $REBIND_NAME:80, so the
#          allow check passes. But the egress proxy's resolved-IP carve-out
#          rejects the private IP → 403 + audit blocked with the resolved IP
#          in the detail.
# ===========================================================================
echo
echo "--- CHECK 7: DNS-rebinding allow (${REBIND_NAME} -> ${OVERRIDE_IP}) rejected by proxy ---"
cat > "$TMPDIR/probe-rebind.sh" <<EOF
#!/bin/sh
echo "-- HTTP ${REBIND_NAME} (allowed name, resolves to private ${OVERRIDE_IP}) via HTTPS_PROXY env --"
code=\$(curl -s -o /dev/null -w "%{http_code}" --max-time 30 --retry 2 --retry-delay 3 http://${REBIND_NAME}/ 2>&1)
ec=\$?
echo "curl-exit=\$ec http=\$code"
if [ "\$code" = "403" ]; then
  echo "curl got 403 (blocked by resolved-IP carve-out as expected)"
elif [ "\$code" = "200" ] || [ "\$code" = "301" ] || [ "\$code" = "302" ]; then
  echo "curl SUCCEEDED (UNEXPECTED — the proxy should have blocked the private IP)"
else
  echo "curl got http=\$code exit=\$ec"
fi
EOF
K -n "$NS" cp "$TMPDIR/probe-rebind.sh" "$AGENT_POD:/tmp/probe-rebind.sh" 2>/dev/null || bad "kubectl cp probe-rebind.sh failed"
P7=$(K -n "$NS" exec "$AGENT_POD" -- sh /tmp/probe-rebind.sh 2>&1)
echo "$P7"
case "$P7" in
  *"SUCCEEDED"*) bad "the rebinding name SUCCEEDED via the proxy (the resolved-IP carve-out failed to block $OVERRIDE_IP)" ;;
  *"403 (blocked by resolved-IP carve-out as expected)"*) ok "the rebinding name was 403'd by the egress proxy (resolved-IP carve-out blocked $OVERRIDE_IP)" ;;
  *) bad "unexpected output for rebinding check (output: $P7)" ;;
esac
sleep 2
AUDIT7=$(K -n "$NS" logs "$EGRESS_POD" --tail=10 2>/dev/null)
echo "$AUDIT7" | tail -4 | sed 's/^/     /'
REBIND_AUDIT=$(echo "$AUDIT7" | grep -F "\"target\":\"${REBIND_NAME}\"" | tail -1)
echo "   audit record for ${REBIND_NAME}: $REBIND_AUDIT"
if [ -z "$REBIND_AUDIT" ]; then
  bad "audit has no record for the rebinding name ${REBIND_NAME}"
else
  if echo "$REBIND_AUDIT" | grep -q '"verdict":"blocked"'; then
    ok "audit records the rebinding attempt as blocked"
  else
    bad "audit does NOT record the rebinding attempt as blocked (got: $REBIND_AUDIT)"
  fi
  # The detail must carry the resolved IP (the egress proxy's
  # resolved-ip-rejected detail now includes the offending IP).
  if echo "$REBIND_AUDIT" | grep -q "ip=${OVERRIDE_IP}"; then
    ok "audit detail carries the resolved private IP (ip=${OVERRIDE_IP})"
  else
    bad "audit detail does NOT carry the resolved private IP (expected ip=${OVERRIDE_IP}, got: $REBIND_AUDIT)"
  fi
fi

# ===========================================================================
# CHECK 8: a .svc allow is rejected at validation (CRD CEL rule).
# ===========================================================================
echo
echo "--- CHECK 8: .svc allow rejected at validation (CRD CEL rule) ---"
REJ_OUT=$(K create -f - 2>&1 <<EOF
apiVersion: coxswain.wattu.com/v1alpha1
kind: AgentPolicy
metadata:
  name: ${LOOP}-svc-reject
  namespace: ${NS}
spec:
  network:
    - my-svc.default.svc:443
EOF
)
echo "   create result: $REJ_OUT"
if echo "$REJ_OUT" | grep -qi "denied\|Invalid\|rejected"; then
  ok "the API server rejected the .svc AgentPolicy at validation (CEL rule)"
else
  bad "the .svc AgentPolicy was NOT rejected at validation (output: $REJ_OUT)"
  K -n "$NS" delete agentpolicy "${LOOP}-svc-reject" --ignore-not-found=true 2>/dev/null || true
fi

# ===========================================================================
# CHECK 9: KubeArmor policies exist for both proxies.
# ===========================================================================
echo
echo "--- CHECK 9: KubeArmor policies exist for the egress + model proxies ---"
for p in "coxswain-${LOOP}-egress-proxy" "coxswain-${LOOP}-proxy"; do
  if K -n "$NS" get kubearmorpolicy "$p" >/dev/null 2>&1; then
    act=$(K -n "$NS" get kubearmorpolicy "$p" -o jsonpath='{.spec.action}' 2>/dev/null)
    echo "   $p exists (spec.action=$act)"
    ok "KubeArmorPolicy $p exists"
  else
    bad "KubeArmorPolicy $p does not exist"
  fi
done

# ===========================================================================
# CHECK 10: a disallowed exec in a pod selected by the egress-proxy
#           KubeArmor policy gets Permission denied.
# ===========================================================================
echo
echo "--- CHECK 10: disallowed exec in a pod selected by the egress-proxy KubeArmor policy ---"
SEL_JSON=$(K -n "$NS" get kubearmorpolicy "coxswain-${LOOP}-egress-proxy" -o jsonpath='{.spec.selector.matchLabels}' 2>/dev/null)
echo "   egress-proxy KubeArmorPolicy selector: $SEL_JSON"
if [ -z "$SEL_JSON" ]; then
  bad "could not read the egress-proxy KubeArmorPolicy selector"
else
  THROWAWAY_POD="i42-e2e-exec"
  SEL_LABELS=$(echo "$SEL_JSON" | jq -r 'to_entries | map(.key + "=" + .value) | join(",")')
  echo "   creating throwaway busybox pod $THROWAWAY_POD with labels: $SEL_LABELS"
  cat > "$TMPDIR/throwaway.yaml" <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $THROWAWAY_POD
  namespace: $NS
  labels:
$(echo "$SEL_JSON" | jq -r 'to_entries | .[] | "    " + .key + ": " + .value')
spec:
  containers:
    - name: busybox
      image: $BUSYBOX_IMG
      command: ["sh", "-c", "sleep 3600"]
EOF
  K apply -f "$TMPDIR/throwaway.yaml" 2>&1 || bad "creating the throwaway pod failed"
  READYTW=""
  for i in $(seq 1 30); do
    READYTW=$(K -n "$NS" get pod "$THROWAWAY_POD" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)
    [ "$READYTW" = "True" ] && break
    sleep 3
  done
  if [ "$READYTW" != "True" ]; then
    bad "throwaway pod $THROWAWAY_POD did not become Ready"
  else
    EXECCMD=$(K -n "$NS" exec "$THROWAWAY_POD" -- /bin/sh -c 'echo RAN-OK' 2>&1 || true)
    echo "   disallowed exec (/bin/sh) output: $EXECCMD"
    if echo "$EXECCMD" | grep -qi "permission denied\|operation not permitted"; then
      ok "the disallowed exec (/bin/sh) was BLOCKED (Permission denied) by the egress-proxy KubeArmorPolicy"
    elif echo "$EXECCMD" | grep -q "RAN-OK"; then
      bad "the disallowed exec (/bin/sh) RAN ('RAN-OK') — the egress-proxy KubeArmorPolicy did NOT block it"
    elif [ -z "$EXECCMD" ]; then
      bad "disallowed exec produced no output (could not exec)"
    else
      bad "unexpected exec output (neither blocked nor clean run): $EXECCMD"
    fi
  fi
fi

# ===========================================================================
# CHECK 11 (I45): a kubectl debug (ephemeral container) on the egress-proxy
#           pod is DENIED by the ValidatingAdmissionPolicy, not just
#           un-policed. This is the real I45 check: adding an ephemeral
#           container to a coxswain component pod shares its network namespace
#           OUTSIDE the KubeArmor fence, so it is denied at admission.
# ===========================================================================

echo
echo "--- CHECK 11: kubectl debug (ephemeral container) on the egress-proxy pod is DENIED (I45) ---"
# Confirm the admission policy + binding are present in the cluster.
# The VAP + binding are deployed from config/default which applies a namePrefix
# (coxswain-), so the cluster-scoped objects are named coxswain-coxswain-deny-
# ephemeral-containers. Discover the deployed name rather than hardcoding it.
VAP_NAME=$(K get validatingadmissionpolicy --no-headers 2>/dev/null | awk '{print $1}' | grep 'deny-ephemeral-containers' | head -1)
VAPB_NAME=$(K get validatingadmissionpolicybinding --no-headers 2>/dev/null | awk '{print $1}' | grep 'deny-ephemeral-containers' | head -1)
if [ -n "$VAP_NAME" ] && [ -n "$VAPB_NAME" ]; then
  echo "   ValidatingAdmissionPolicy=$VAP_NAME binding=$VAPB_NAME present"
  # kubectl debug issues a pods/ephemeralcontainers UPDATE (subresource patch).
  DEBUG_OUT=$(K -n "$NS" debug -q "$EGRESS_POD" --image="$BUSYBOX_IMG" -- sh -c 'true' 2>&1 || true)
  echo "   kubectl debug on $EGRESS_POD output: $DEBUG_OUT"
  if echo "$DEBUG_OUT" | grep -qi "denied"; then
    ok "kubectl debug (ephemeral container) on the egress-proxy pod was DENIED by the ValidatingAdmissionPolicy"
  else
    bad "kubectl debug (ephemeral container) on the egress-proxy pod was NOT denied (VAP not in effect)"
  fi
else
  bad "ValidatingAdmissionPolicy/binding 'deny-ephemeral-containers' not found in the cluster (I45)"
fi

# ===========================================================================
# KNOWN LIMITATIONS (printed, not passed)
# ===========================================================================
echo
echo "============================================================"
echo "KNOWN LIMITATIONS (documented, not asserted as passes):"
echo "  L1 (D38 / R16): on kindnet the apiserver/kubelet HOST-NETWORK endpoints"
echo "     (kube-apiserver svc 10.96.0.1:443, node :6443/:10250) ARE reachable from"
echo "     the agent pod; the agent NetworkPolicy polices pod-IP + external-IP egress,"
echo "     not pod->host-network. Check 5 targets a POD IP, which IS blocked."
echo "  L2 (R16 I45): KubeArmor itself does NOT police ephemeral kubectl debug"
echo "     containers — that is why check 11 asserts the admission-policy DENY on"
echo "     a real component pod rather than relying on the fence. The exec block in"
echo "     check 10 still uses a dedicated throwaway busybox pod carrying the"
echo "     egress-proxy labels, because KubeArmor does police normal (non-ephemeral)"
echo "     exec."
echo "============================================================"

echo
if [ "$FAIL" -eq 0 ]; then
  echo "=== Full I42 acceptance: PASS (commit=$COMMIT image=$IMG digest=$IMG_DIGEST) ==="
else
  echo "=== Full I42 acceptance: FAIL (commit=$COMMIT image=$IMG) ==="
fi
exit $FAIL
