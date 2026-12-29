#!/usr/bin/env bash
# T-171 execution test: the deploy block of test/e2e/d38-cni-e2e.sh, run as it
# is, with a stubbed kubectl. No cluster and no docker.
#
# The block must add --cni-check-interval=30s and keep the image and every other
# argument of the operator. A refused deploy must stop the script with a message.
# The old block replaced the argument list with a patch, the API server refused
# that patch (no image), and "|| true" hid it.
#
# D38_E2E_SRC points the test at another copy of the script (for a mutation).
# KUSTOMIZE is the kustomize binary (default: bin/kustomize).
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SRC="${D38_E2E_SRC:-$ROOT/test/e2e/d38-cni-e2e.sh}"
KUSTOMIZE="${KUSTOMIZE:-$ROOT/bin/kustomize}"
[ -x "$KUSTOMIZE" ] || { echo "FATAL: no kustomize at $KUSTOMIZE (run make kustomize)"; exit 2; }
T="$(mktemp -d)"
FAIL=0
ok() { echo "PASS: $*"; }
bad() { echo "FAIL: $*"; FAIL=1; }

# The lines of the script itself: the K function, and the block from the copy of
# config/ to the message after the rollout.
{
  grep '^K() { kubectl ' "$SRC"
  awk '/^TMP_OVERLAY=/ { on = 1 } on { print } /^echo "   cni-probe ns [+] RBAC applied"$/ { on = 0 }' "$SRC"
} > "$T/block.sh"
for want in '^K() { kubectl ' '^TMP_OVERLAY=' 'rollout status' 'cni-probe ns + RBAC applied'; do
  grep -q "$want" "$T/block.sh" || { echo "FATAL: the deploy block of $SRC has no line '$want'"; exit 2; }
done

mkdir "$T/bin"
# The stub logs each call and keeps what "apply -f -" gets. It refuses the first
# apply when REFUSE_APPLY is set. It refuses a patch without an image, as the API
# server does.
cat > "$T/bin/kubectl" <<'EOF'
#!/usr/bin/env bash
echo "$*" >> "$OUT/calls"
case " $* " in
  *" apply "*)
    n=$(($(cat "$OUT/applies" 2>/dev/null || echo 0) + 1)); echo "$n" > "$OUT/applies"
    cat > "$OUT/apply-$n.yaml"
    if [ -n "${REFUSE_APPLY:-}" ] && [ "$n" = 1 ]; then echo "stub: apply refused" >&2; exit 1; fi ;;
  *" patch "*)
    case "$*" in *'"image"'*) ;; *) echo "stub: spec.template.spec.containers[0].image: Required value" >&2; exit 1 ;; esac ;;
esac
EOF
# A kustomize whose overlay lacks --allow-unenforced, and one whose build fails.
cat > "$T/bin/kustomize-no-arg" <<'EOF'
#!/usr/bin/env bash
"$REAL_KUSTOMIZE" "$@" | sed '/- --allow-unenforced$/d'
EOF
cat > "$T/bin/kustomize-fails" <<'EOF'
#!/usr/bin/env bash
[ "$1" = build ] && { echo "stub: build failed" >&2; exit 1; }
exec "$REAL_KUSTOMIZE" "$@"
EOF
chmod +x "$T"/bin/*

IMG=coxswain-controller:d38-deploy-test
# run <case> <kustomize>: runs the block; sets RC, and OUT is its directory.
run() {
  export OUT="$T/$1"
  mkdir -p "$OUT/tmp"
  : > "$OUT/calls"
  RC=0
  PATH="$T/bin:$PATH" KUBECONFIG=/dev/null TMPDIR="$OUT/tmp" REAL_KUSTOMIZE="$KUSTOMIZE" \
    REPO_ROOT="$ROOT" IMG="$IMG" CTX=d38-deploy-test-no-cluster E2E_NS=coxswain-system KUSTOMIZE_BIN="$2" \
    bash -uo pipefail "$T/block.sh" > "$OUT/log" 2>&1 || RC=$?
}
# stops <case> <message>: the block ended with exit 2 and the message, and did not wait for a rollout.
stops() {
  if [ "$RC" = 2 ] && grep -qF "$2" "$OUT/log" && ! grep -q 'rollout status' "$OUT/calls"; then
    ok "$1: the script stops with '$2'"
  else
    bad "$1: want exit 2 with '$2' and no rollout; got exit $RC: $(tr '\n' ' ' < "$OUT/log")"
  fi
}

# What config/calico renders with the image, without the script.
cp -r "$ROOT/config" "$T/config"
(cd "$T/config/manager" && "$KUSTOMIZE" edit set image controller="$IMG") || exit 2
"$KUSTOMIZE" build "$T/config/calico" > "$T/want.yaml" || { echo "FATAL: kustomize build config/calico failed"; exit 2; }
for want in "image: $IMG\$" '- --memory-writer-image='; do
  grep -q -- "$want" "$T/want.yaml" || { echo "FATAL: the control render has no '$want'"; exit 2; }
done

run deploy "$KUSTOMIZE"
if [ "$RC" = 0 ]; then ok "deploy: exit 0"; else bad "deploy: exit $RC: $(tr '\n' ' ' < "$OUT/log")"; fi
n=$(grep -c -- '^ *- --cni-check-interval=30s$' "$OUT/apply-1.yaml")
if [ "$n" = 1 ]; then ok "deploy: the interval is applied once"; else bad "deploy: --cni-check-interval=30s is applied $n times, want 1"; fi
if grep -v -- '- --cni-check-interval=30s$' "$OUT/apply-1.yaml" | diff "$T/want.yaml" - > "$OUT/diff"; then
  ok "deploy: the image and every other argument stay"
else
  bad "deploy: more than the interval changed: $(head -20 "$OUT/diff")"
fi
if grep -q ' patch ' "$OUT/calls"; then bad "deploy: a patch follows the apply: $(grep ' patch ' "$OUT/calls")"; else ok "deploy: no patch follows the apply"; fi
if grep -q 'rollout status deploy/coxswain-controller-manager' "$OUT/calls"; then ok "deploy: the script waits for the rollout"; else bad "deploy: no rollout status call"; fi

REFUSE_APPLY=1 run refused "$KUSTOMIZE"
stops refused "FATAL: controller deploy failed"
if grep -q 'stub: apply refused' "$OUT/log"; then ok "refused: the error of kubectl is shown"; else bad "refused: the error of kubectl is hidden"; fi

run no-arg "$T/bin/kustomize-no-arg"
stops no-arg "FATAL: config/calico has no --allow-unenforced argument"
if [ -s "$OUT/calls" ]; then bad "no-arg: kubectl was called: $(cat "$OUT/calls")"; else ok "no-arg: nothing is applied"; fi

run build-fails "$T/bin/kustomize-fails"
stops build-fails "FATAL: kustomize build config/calico failed"
if [ -s "$OUT/calls" ]; then bad "build-fails: kubectl was called: $(cat "$OUT/calls")"; else ok "build-fails: nothing is applied"; fi

if [ "$FAIL" -ne 0 ]; then echo "d38-deploy-test: FAILED (logs: $T)"; exit 1; fi
echo "d38-deploy-test: OK"
