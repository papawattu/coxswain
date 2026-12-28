#!/usr/bin/env bash
# T-154: the Secret opt-in (D76/D102) for the e2e scripts and hack/sample-run.sh.
# Source this file; it needs CTX (the kubectl context) and runs nothing itself.
#
# The operator holds a Loop until its namespace has a RoleBinding to the
# secret-reader ClusterRole and every Secret that the Loop names has the label
# coxswain.io/usable=true (docs/UPGRADE.md). A script that forgets this waits for
# a Loop that never starts.
#
# Each function prints "FATAL: <reason>" on stderr and returns 2 when it fails.
# The caller must stop then: `secret_opt_in "$NS" my-secret || die "..."`.
# No function reads or prints Secret data.

opt_in_fatal() { echo "FATAL: $*" >&2; return 2; }

# secret_role: set SECRET_ROLE to the ClusterRole that this cluster has.
# install.yaml doubles the name prefix, a Helm chart install does not.
secret_role() {
  local role out
  for role in coxswain-coxswain-secret-reader coxswain-secret-reader; do
    if out=$(kubectl --context "$CTX" get clusterrole "$role" -o name 2>&1); then SECRET_ROLE="$role"; return 0; fi
    case "$out" in *NotFound*) ;; *) opt_in_fatal "could not look for the ClusterRole $role: $out"; return 2 ;; esac
  done
  opt_in_fatal "neither ClusterRole coxswain-coxswain-secret-reader (install.yaml) nor coxswain-secret-reader (Helm chart) exists on $CTX: no Loop that names a Secret can start"
}

# secret_opt_in <ns> <secret>...: bind the ClusterRole in this namespace and
# label these Secrets. The Secrets must exist.
secret_opt_in() {
  local ns="$1" secret out
  shift
  [ $# -gt 0 ] || { opt_in_fatal "secret_opt_in $ns: no Secret name given"; return 2; }
  [ -n "${SECRET_ROLE:-}" ] || secret_role || return 2
  out=$(kubectl --context "$CTX" apply -f - 2>&1 <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: coxswain-secret-reader, namespace: $ns}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: $SECRET_ROLE}
subjects: [{kind: ServiceAccount, name: coxswain-controller-manager, namespace: coxswain-system}]
EOF
  ) || { opt_in_fatal "could not bind $SECRET_ROLE in namespace $ns: $out"; return 2; }
  for secret in "$@"; do
    out=$(kubectl --context "$CTX" -n "$ns" label secret "$secret" coxswain.io/usable=true --overwrite 2>&1) \
      || { opt_in_fatal "could not label Secret $ns/$secret: $out"; return 2; }
  done
  echo "   Secret opt-in in $ns: $SECRET_ROLE is bound, labelled: $*"
}

# secrets_usable <ns> <loop>: wait until the operator accepts the opt-in. The
# limit is 90 polls, 1 s apart, because the operator looks at a held Loop again
# only after 60 s (secretHoldRequeue in internal/controller/loop_secrets.go).
secrets_usable() {
  local cond=""
  for _ in $(seq 1 90); do
    cond=$(kubectl --context "$CTX" -n "$1" get loop "$2" -o jsonpath='{range .status.conditions[?(@.type=="SecretsUsable")]}{.status}{" "}{.reason}{": "}{.message}{end}' 2>/dev/null) || cond=""
    case "$cond" in "True "*) echo "   Loop $1/$2: SecretsUsable=$cond"; return 0 ;; esac
    sleep 1
  done
  opt_in_fatal "the operator does not let Loop $1/$2 use its Secrets, so the Loop does not start: SecretsUsable=${cond:-not reported}"
}

# loop_manifest_secrets <file>...: the Secrets that these Loop manifests name.
loop_manifest_secrets() {
  sed -nE 's/^ *(gitCredentialSecret|endpointSecretRef): *"?([a-z0-9.-]+)"? *$/\2/p' "$@" | sort -u
}
