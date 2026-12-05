#!/usr/bin/env bash
# Image provenance: every image built from this repo's Dockerfiles carries
# the commit it was built from (org.opencontainers.image.revision) and the
# build time (org.opencontainers.image.created), so a deployed image's origin
# is shown by `docker image inspect` instead of guessed from its tag (the
# open finding of note/sandbox-exit-137 §9).
#
# This is an execution test (no cluster, no real docker):
#   - the REAL Makefile build recipes (proxy-build, egress-proxy-build,
#     runner-build, agent-images, docker-build) with a stubbed docker on
#     PATH (CONTAINER_TOOL=docker): each must pass --build-arg GIT_SHA=<the
#     checkout's own HEAD> and --build-arg IMAGE_CREATED=<RFC3339>;
#   - the REAL e2e docker-build lines (grep-extracted from the committed
#     test/e2e scripts, run with the stubbed docker): the same two args;
#   - the REAL hack/agent-matrix-lab.sh record_image_revisions (sourced with
#     AGENT_MATRIX_LIB=1): records each image's revision label into the
#     evidence, with a "<no revision label>" fallback for images that
#     predate the label;
#   - the Dockerfiles: every in-scope final stage declares ARG GIT_SHA /
#     IMAGE_CREATED and the two LABELs (a docker build is needed for the
#     labels to take effect on a real image; this is the static check).
# ~5 s. Wired into `make test` (image-provenance-test target).
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
T="$(mktemp -d)"; trap 'rm -rf "$T"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
SHA="$(git rev-parse HEAD)"
[ ${#SHA} -eq 40 ] || fail "need a 40-char HEAD sha, got ${#SHA}"

# ---- the stubbed docker ---------------------------------------------------
# Logs every invocation; answers `docker image inspect --format <fmt> <img>`
# with a stub label value (an image whose name contains "nolabel" gets the
# Go-template zero value `<no value>`, what real docker prints for a missing
# label key).
mkdir -p "$T/bin"
cat > "$T/bin/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >> "${STUB_LOG:-/dev/null}"
if [ "${1:-}" = image ] && [ "${2:-}" = inspect ] && [ -n "${4:-}" ]; then
  case "$4" in
    *revision*)
      case "${5:-}" in *nolabel*) printf '<no value>\n' ;; *) printf '%s\n' "${STUB_REV:-}" ;; esac ;;
    *created*)
      case "${5:-}" in *nolabel*) printf '<no value>\n' ;; *) printf '%s\n' "${STUB_CREATED:-}" ;; esac ;;
  esac
fi
exit 0
STUB
chmod +x "$T/bin/docker"

want() { # $1 = file, $2 = fixed string, $3 = what
  grep -Fq -- "$2" "$1" || { echo "--- $3: $1 ---"; cat "$1"; fail "$3 (missing: $2)"; }
}
CREATED_RE='--build-arg IMAGE_CREATED=[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z'

# ---- the real Makefile build recipes (stubbed docker) ---------------------
run_make() { # $1 = target, rest = make args
  local tgt="$1"; shift
  : > "$T/docker.log"
  STUB_LOG="$T/docker.log" PATH="$T/bin:$PATH" make -s "$tgt" "$@" >/dev/null || fail "make $tgt $* failed"
}

run_make docker-build IMG=local/coxswain/main:provtest CONTAINER_TOOL=docker
want "$T/docker.log" "build " "docker-build"
want "$T/docker.log" "--build-arg GIT_SHA=$SHA" "docker-build passes the checkout's HEAD"
grep -Eq -- "$CREATED_RE" "$T/docker.log" || { cat "$T/docker.log"; fail "docker-build: no RFC3339 IMAGE_CREATED build-arg"; }
want "$T/docker.log" "-t local/coxswain/main:provtest" "docker-build -t"

run_make proxy-build CONTAINER_TOOL=docker
want "$T/docker.log" "--build-arg GIT_SHA=$SHA" "proxy-build passes the checkout's HEAD"
grep -Eq -- "$CREATED_RE" "$T/docker.log" || fail "proxy-build: no IMAGE_CREATED build-arg"
want "$T/docker.log" "-t coxswain-proxy:standin" "proxy-build -t"
want "$T/docker.log" "-f cmd/proxy-standin/Dockerfile" "proxy-build -f"

run_make egress-proxy-build CONTAINER_TOOL=docker
want "$T/docker.log" "--build-arg GIT_SHA=$SHA" "egress-proxy-build passes the checkout's HEAD"
want "$T/docker.log" "-t coxswain-egress-proxy:standin" "egress-proxy-build -t"
want "$T/docker.log" "-f cmd/egress-proxy/Dockerfile" "egress-proxy-build -f"

run_make runner-build CONTAINER_TOOL=docker
want "$T/docker.log" "--build-arg GIT_SHA=$SHA" "runner-build passes the checkout's HEAD"
want "$T/docker.log" "-t coxswain-runner:dev" "runner-build -t"
want "$T/docker.log" "-f cmd/runner/Dockerfile" "runner-build -f"

run_make agent-images AGENTS=pi CONTAINER_TOOL=docker
want "$T/docker.log" "--build-arg GIT_SHA=$SHA" "agent-images passes the checkout's HEAD"
want "$T/docker.log" "-f agents/Dockerfile" "agent-images -f"
want "$T/docker.log" "--target pi" "agent-images --target"
want "$T/docker.log" "-t local/coxswain/agent-pi:dev" "agent-images -t"

# The two recipes that are not run here (agent-images-test needs a model
# endpoint; kind-calico-up needs a kind cluster): check the committed lines.
# shellcheck disable=SC2016  # the literal $(GIT_SHA) text in the Makefile is the point
grep -F -- '-t coxswain-controller:d38 -f Dockerfile' Makefile | grep -Fq -- '--build-arg GIT_SHA=$(GIT_SHA) --build-arg IMAGE_CREATED=$(IMAGE_CREATED)' \
  || fail "kind-calico-up d38 build line missing the provenance build-args"
# shellcheck disable=SC2016
grep -F -- '-t local/coxswain/main-model-proxy:t2' Makefile | grep -Fq -- '--build-arg GIT_SHA=$(GIT_SHA) --build-arg IMAGE_CREATED=$(IMAGE_CREATED)' \
  || fail "agent-images-test model-proxy build line missing the provenance build-args"

# Negative: outside a git checkout the guard fails loudly instead of
# labelling the image with an empty revision ($(shell) errors are silent).
# (Capture first: with pipefail, the expected make failure would fail the
# `... | grep` pipeline even when grep matches.)
mkdir -p "$T/nogit"
cp Makefile "$T/nogit/"
nogit_out=$( cd "$T/nogit" && make -s docker-build IMG=x:1 CONTAINER_TOOL=docker 2>&1 ) || true
grep -q "GIT_SHA is empty" <<< "$nogit_out" || fail "the empty-GIT_SHA guard did not fail outside a git checkout: $nogit_out"

# ---- the real e2e docker-build lines (stubbed docker) ----------------------
# Extracts each real `docker build` line (with its `\` continuations) from
# the committed script and runs it with the script's variables set.
check_e2e() { # $1 = script, $2 = expected build-line count, $3 = harness name, rest = env VAR=val
  local f="$1" want_count="$2" harness="$3"; shift 3
  # shellcheck disable=SC2016  # the literal derivation line in the script is the point
  grep -Fq 'GIT_SHA="$(git -C "$REPO_ROOT" rev-parse HEAD 2>/dev/null || echo unknown)"' "$f" \
    || fail "$f: missing the GIT_SHA=rev-parse HEAD derivation"
  {
    echo 'set -u'
    echo 'die() { echo "DIE: $*" >&2; exit 1; }'
    awk '/^[[:space:]]*\(cd "\$REPO_ROOT" && docker build /{p=1} p{print; if ($0 !~ /\\$/) p=0}' "$f"
  } > "$T/$harness"
  local n
  # shellcheck disable=SC2016  # the literal (cd "$REPO_ROOT" && docker build prefix is the point
  n=$(grep -cE '^[[:space:]]*\(cd "\$REPO_ROOT" && docker build ' "$f")
  [ "$n" = "$want_count" ] || fail "$f: expected $want_count docker build lines, got $n"
  : > "$T/docker.log"
  STUB_LOG="$T/docker.log" GIT_SHA="$SHA" IMAGE_CREATED="2026-01-01T00:00:00Z" REPO_ROOT="$PWD" \
    PATH="$T/bin:$PATH" env "$@" bash "$T/$harness" >/dev/null || fail "$f: the real build lines failed under the stub"
  local c
  c=$(grep -c -- "--build-arg GIT_SHA=$SHA" "$T/docker.log")
  [ "$c" = "$want_count" ] || { cat "$T/docker.log"; fail "$f: expected $want_count GIT_SHA build-args, got $c"; }
  c=$(grep -c -- "--build-arg IMAGE_CREATED=2026-01-01T00:00:00Z" "$T/docker.log")
  [ "$c" = "$want_count" ] || { cat "$T/docker.log"; fail "$f: expected $want_count IMAGE_CREATED build-args, got $c"; }
}
check_e2e test/e2e/p2-e2e.sh 2 p2-run.sh CTRL_IMG=local/e2e/ctrl:1 RUNNER_IMG=local/e2e/runner:1
check_e2e test/e2e/p2b-e2e.sh 2 p2b-run.sh CTRL_IMG=local/e2b/ctrl:1 PROXY_IMG=local/e2b/proxy:1
check_e2e test/e2e/i42-e2e.sh 3 i42-run.sh IMG=local/i42/ctrl:1 PROXY_IMG=local/i42/proxy:1 EGRESS_IMG=local/i42/egress:1

# ---- the real record_image_revisions (sourced from agent-matrix-lab.sh) ----
# shellcheck source=/dev/null  # the real script, sourced for its functions (AGENT_MATRIX_LIB)
AGENT_MATRIX_LIB=1 source "$ROOT/hack/agent-matrix-lab.sh"
type record_image_revisions >/dev/null 2>&1 || fail "record_image_revisions is not defined by agent-matrix-lab.sh"
mkdir -p "$T/evid1" "$T/evid2"
(
  # shellcheck disable=SC2030,SC2031  # the stub docker is on PATH for this subshell only
  export PATH="$T/bin:$PATH" STUB_REV="$SHA" STUB_CREATED="2026-01-01T00:00:00Z"
  record_image_revisions "$T/evid1" provtag "main runner"
) >/dev/null
want "$T/evid1/image-revisions.txt" "local/coxswain/main:provtag revision=$SHA created=2026-01-01T00:00:00Z" "record_image_revisions records the revision label"
want "$T/evid1/image-revisions.txt" "local/coxswain/runner:provtag revision=$SHA" "record_image_revisions records every image"
(
  # shellcheck disable=SC2030,SC2031  # the stub docker is on PATH for this subshell only
  export PATH="$T/bin:$PATH" STUB_REV="$SHA" STUB_CREATED="2026-01-01T00:00:00Z"
  record_image_revisions "$T/evid2" provtag "agent-nolabel"
) >/dev/null
want "$T/evid2/image-revisions.txt" "local/coxswain/agent-nolabel:provtag revision=<no revision label> created=<no created label>" "record_image_revisions records a missing label as a finding"

# ---- the Dockerfiles: every in-scope final stage declares the args+labels -
py_check() {
python3 - "$@" <<'PY'
import re, sys
WANT = ["ARG GIT_SHA", "ARG IMAGE_CREATED",
        "LABEL org.opencontainers.image.revision=$GIT_SHA",
        "LABEL org.opencontainers.image.created=$IMAGE_CREATED"]
path, spec = sys.argv[1], sys.argv[2]
lines = open(path).read().splitlines()
stages = []
for i, l in enumerate(lines):
    if re.match(r"^FROM\b", l):
        m = re.match(r"^FROM\b.*\sAS\s+(\S+)", l)
        stages.append([m.group(1) if m else None, i])
for k, (name, i) in enumerate(stages):
    stages[k].append(stages[k+1][1] if k+1 < len(stages) else len(lines))
names = None if spec == "last" else spec.split(",")
targets = [stages[-1]] if names is None else [s for s in stages if s[0] in names]
if len(targets) != (1 if names is None else len(names)):
    print("stages not found in %s: %s" % (path, spec)); sys.exit(1)
for name, i, end in targets:
    body = set(lines[i:end])
    missing = [w for w in WANT if w not in body]
    if missing:
        print("MISSING in %s stage %r: %s" % (path, name, missing)); sys.exit(1)
print("OK %s (%d stage(s) checked)" % (path, len(targets)))
PY
}
py_check Dockerfile last
py_check cmd/egress-proxy/Dockerfile last
py_check cmd/model-proxy/Dockerfile last
py_check cmd/proxy-standin/Dockerfile last
py_check cmd/tool-proxy/Dockerfile last
py_check cmd/runner/Dockerfile last
py_check agents/Dockerfile pi,opencode,codex,claude-code,standard-agent,hermes

echo "image-provenance-test: OK (make recipes, e2e build lines, record_image_revisions, Dockerfiles)"
