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
#     every build script also carries the dirty-tree GIT_SHA=-dirty
#     derivation (checked);
#   - the REAL hack/agent-matrix-lab.sh record_image_revisions (sourced with
#     AGENT_MATRIX_LIB=1): records each image's revision label into the
#     evidence, with a "<no revision label>" fallback for images that
#     predate the label, and flags a revision label that differs from the
#     expected sha;
#   - the Dockerfiles: every in-scope final stage declares ARG GIT_SHA /
#     IMAGE_CREATED (defaulting to `unknown`, so a build without the args
#     shows a visible label) and the two LABELs (a docker build is needed
#     for the labels to take effect on a real image; this is the static
#     check);
#   - repo scan: every docker build/buildx line in the Makefile, test/ and
#     hack/ that builds a repo Dockerfile passes both provenance build-args
#     (a new build line without them fails here);
#   - dirty working tree: the Makefile derivation and all seven e2e
#     derivations carry a -dirty suffix when the tree is dirty (run, not
#     grepped).
# ~10 s. Wired into `make test` (image-provenance-test target).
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

run_make docker-build-verify-go VERIFY_GO_IMG=coxswain-verify-go:provtest CONTAINER_TOOL=docker
want "$T/docker.log" "--build-arg GIT_SHA=$SHA" "docker-build-verify-go passes the checkout's HEAD"
grep -Eq -- "$CREATED_RE" "$T/docker.log" || fail "docker-build-verify-go: no IMAGE_CREATED build-arg"
want "$T/docker.log" "-t coxswain-verify-go:provtest" "docker-build-verify-go -t"
want "$T/docker.log" "-f Dockerfile.verify" "docker-build-verify-go -f"

run_make agent-images AGENTS=pi CONTAINER_TOOL=docker
want "$T/docker.log" "--build-arg GIT_SHA=$SHA" "agent-images passes the checkout's HEAD"
want "$T/docker.log" "-f agents/Dockerfile" "agent-images -f"
want "$T/docker.log" "--target pi" "agent-images --target"
want "$T/docker.log" "-t local/coxswain/agent-pi:dev" "agent-images -t"

run_make usage-reader-build CONTAINER_TOOL=docker
want "$T/docker.log" "--build-arg GIT_SHA=$SHA" "usage-reader-build passes the checkout's HEAD"
grep -Eq -- "$CREATED_RE" "$T/docker.log" || fail "usage-reader-build: no IMAGE_CREATED build-arg"
want "$T/docker.log" "-t local/coxswain/usage-reader:dev" "usage-reader-build -t"
want "$T/docker.log" "hack/images/usage-reader" "usage-reader-build builds the reader image"

# The two recipes that are not run here (agent-images-test needs a model
# endpoint; kind-calico-up needs a kind cluster): check the committed lines.
# shellcheck disable=SC2016  # the literal $(GIT_SHA) text in the Makefile is the point
grep -F -- '-t coxswain-controller:d38 -f Dockerfile' Makefile | grep -Fq -- '--build-arg GIT_SHA=$(GIT_SHA) --build-arg IMAGE_CREATED=$(IMAGE_CREATED)' \
  || fail "kind-calico-up d38 build line missing the provenance build-args"
# shellcheck disable=SC2016
grep -F -- '-t local/coxswain/main-model-proxy:t2' Makefile | grep -Fq -- '--build-arg GIT_SHA=$(GIT_SHA) --build-arg IMAGE_CREATED=$(IMAGE_CREATED)' \
  || fail "agent-images-test model-proxy build line missing the provenance build-args"

# T-42: outside a git checkout (a source tarball) the build must SUCCEED with
# the explicit `unknown` revision instead of failing at parse time (even
# `make help` must work from a tarball).
mkdir -p "$T/nogit"
cp Makefile "$T/nogit/"
cp -r hack "$T/nogit/"
cp Dockerfile "$T/nogit/"
: > "$T/nogit.docker.log"
( cd "$T/nogit" && STUB_LOG="$T/nogit.docker.log" PATH="$T/bin:$PATH" make -s docker-build IMG=x:1 CONTAINER_TOOL=docker ) >/dev/null \
  || fail "docker-build outside a git checkout must succeed (the SHA falls back to unknown, T-42)"
want "$T/nogit.docker.log" "--build-arg GIT_SHA=unknown" "outside a git checkout: the explicit unknown label is stamped, not an error"
( cd "$T/nogit" && make -s help >/dev/null ) || fail "make help outside a git checkout must not fail (the parse-time guard is gone, T-42)"
# The guard still fires for an explicitly empty GIT_SHA override (a loud
# failure beats a silently empty label).
empty_out=$( cd "$T/nogit" && make -s docker-build IMG=x:1 GIT_SHA= CONTAINER_TOOL=docker 2>&1 ) || true
grep -q "GIT_SHA is empty" <<< "$empty_out" || fail "an explicitly empty GIT_SHA must still fail loudly: $empty_out"

# ---- the real e2e docker-build lines (stubbed docker) ----------------------
# Extracts each real `docker build` line (with its `\` continuations) from
# the committed script and runs it with the script's variables set.
check_e2e() { # $1 = script, $2 = expected build-line count, $3 = harness name, rest = env VAR=val
  local f="$1" want_count="$2" harness="$3"; shift 3
  # shellcheck disable=SC2016  # the literal derivation line in the script is the point
  grep -Fq 'GIT_SHA="$(git -C "$REPO_ROOT" rev-parse HEAD 2>/dev/null || echo unknown)"' "$f" \
    || fail "$f: missing the GIT_SHA=rev-parse HEAD derivation"
  # A dirty working tree must be labelled, not silently labelled with a clean SHA.
  # shellcheck disable=SC2016  # the literal $GIT_SHA-dirty line in the script is the point
  grep -Fq 'GIT_SHA="$GIT_SHA-dirty"' "$f" \
    || fail "$f: missing the dirty-tree GIT_SHA=-dirty suffix"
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
check_e2e test/e2e/p2-e2e.sh 4 p2-run.sh CTRL_IMG=local/e2e/ctrl:1 RUNNER_IMG=local/e2e/runner:1 PROXY_IMG=local/e2e/proxy:1 EGRESS_IMG=local/e2e/egress:1
check_e2e test/e2e/p2b-e2e.sh 3 p2b-run.sh CTRL_IMG=local/e2b/ctrl:1 PROXY_IMG=local/e2b/proxy:1 EGRESS_IMG=local/e2b/egress:1
check_e2e test/e2e/i42-e2e.sh 3 i42-run.sh IMG=local/i42/ctrl:1 PROXY_IMG=local/i42/proxy:1 EGRESS_IMG=local/i42/egress:1
# d38 (controller, proxy stand-in, egress proxy), d41 (controller, tool,
# model and egress proxy — the e2e probe image is built from the test/e2e/probe context and
# is not a repo image) and p2e (controller, egress proxy): the same harness over their
# build lines.
check_e2e test/e2e/d38-cni-e2e.sh 3 d38-run.sh IMG=local/d38/ctrl:1 PROXY_IMG=local/d38/proxy:1 EGRESS_IMG=local/d38/egress:1
check_e2e test/e2e/d41-e2e.sh 4 d41-run.sh IMG=local/d41/ctrl:1 TOOL_IMG=local/d41/tool:1 PROXY_IMG=local/d41/proxy:1 EGRESS_IMG=local/d41/egress:1
check_e2e test/e2e/p2e-e2e.sh 2 p2e-run.sh CTRL_IMG=local/p2e/ctrl:1 EGRESS_IMG=local/p2e/egress:1

# beta-e2e.sh derives from $ROOT (not $REPO_ROOT) and builds through
# build_load_record with a $df dockerfile param, so the (cd ... && docker
# build) extraction does not reach it: the same derivations, checked
# statically (its build line is covered by the repo scan; its derivation is
# executed in the dirty-tree section below).
# shellcheck disable=SC2016  # the literal derivation lines in the script are the point
for v in 'GIT_SHA="$(git -C "$ROOT" rev-parse HEAD 2>/dev/null || echo unknown)"' 'GIT_SHA="$GIT_SHA-dirty"' 'IMAGE_CREATED="$(date -u +%Y-%m-%dT%H:%M:%SZ)"'; do
  grep -Fq -- "$v" test/e2e/beta-e2e.sh || fail "beta-e2e.sh: missing $v"
done

# The ARG defaults make a build without the provenance args visible
# (label `unknown`), not silently empty.
for f in Dockerfile Dockerfile.verify cmd/egress-proxy/Dockerfile cmd/model-proxy/Dockerfile cmd/proxy-standin/Dockerfile cmd/runner/Dockerfile cmd/tool-proxy/Dockerfile hack/images/usage-reader/Dockerfile; do
  grep -Fq -- 'ARG GIT_SHA=unknown' "$f" || fail "$f: missing the ARG GIT_SHA=unknown default"
  grep -Fq -- 'ARG IMAGE_CREATED=unknown' "$f" || fail "$f: missing the ARG IMAGE_CREATED=unknown default"
done
grep -q -- 'ARG GIT_SHA=unknown' agents/Dockerfile || fail "agents/Dockerfile: missing the ARG GIT_SHA=unknown default"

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
# A matching expected sha must not be flagged (the match path): every line
# begins with the image name, so the match arm must accept a line whose
# revision equals the expected sha wherever it starts. With the old
# leading-space-anchored pattern the match arm never fired, and every
# correctly built image was a false MISMATCH.
mkdir -p "$T/evid5"
(
  # shellcheck disable=SC2030,SC2031  # the stub docker is on PATH for this subshell only
  export PATH="$T/bin:$PATH" STUB_REV="$SHA" STUB_CREATED="2026-01-01T00:00:00Z"
  record_image_revisions "$T/evid5" provtag "main runner" "$SHA"
) >/dev/null
grep -q "MISMATCH" "$T/evid5/image-revisions.txt" && { cat "$T/evid5/image-revisions.txt"; fail "record_image_revisions: a matching revision must not be a MISMATCH"; }
(
  # shellcheck disable=SC2030,SC2031  # the stub docker is on PATH for this subshell only
  export PATH="$T/bin:$PATH" STUB_REV="$SHA" STUB_CREATED="2026-01-01T00:00:00Z"
  record_image_revisions "$T/evid2" provtag "agent-nolabel"
) >/dev/null
want "$T/evid2/image-revisions.txt" "local/coxswain/agent-nolabel:provtag revision=<no revision label> created=<no created label>" "record_image_revisions records a missing label as a finding"
# An image whose revision label is not the expected sha is flagged (it was
# built from different code, or a dirty tree whose label carries the -dirty
# suffix); a missing label stays a finding, not a mismatch.
OTHER_SHA=9999999999999999999999999999999999999999
mkdir -p "$T/evid3" "$T/evid4"
(
  # shellcheck disable=SC2030,SC2031  # the stub docker is on PATH for this subshell only
  export PATH="$T/bin:$PATH" STUB_REV="$SHA" STUB_CREATED="2026-01-01T00:00:00Z"
  record_image_revisions "$T/evid3" provtag "main" "$OTHER_SHA"
) >/dev/null
want "$T/evid3/image-revisions.txt" "MISMATCH: revision label != $OTHER_SHA" "record_image_revisions flags a wrong revision label"
want "$T/evid3/image-revisions.txt" "local/coxswain/main:provtag" "record_image_revisions names the flagged image"
(
  # shellcheck disable=SC2030,SC2031  # the stub docker is on PATH for this subshell only
  export PATH="$T/bin:$PATH" STUB_REV='' STUB_CREATED=''
  record_image_revisions "$T/evid4" provtag "agent-nolabel" "$OTHER_SHA"
) >/dev/null
grep -q "MISMATCH" "$T/evid4/image-revisions.txt" && fail "record_image_revisions: a missing label must be a finding, not a MISMATCH"

# ---- the Dockerfiles: every in-scope final stage declares the args+labels -
py_check() {
python3 - "$@" <<'PY'
import re, sys
WANT = ["ARG GIT_SHA=unknown", "ARG IMAGE_CREATED=unknown",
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
py_check Dockerfile.verify last
py_check cmd/egress-proxy/Dockerfile last
py_check cmd/model-proxy/Dockerfile last
py_check cmd/proxy-standin/Dockerfile last
py_check cmd/tool-proxy/Dockerfile last
py_check cmd/runner/Dockerfile last
py_check hack/images/usage-reader/Dockerfile last
py_check agents/Dockerfile pi,opencode,codex,claude-code,standard-agent,hermes

# ---- repo scan: every repo-Dockerfile build line passes the args ----------
# A new docker build/buildx line in the Makefile, test/ or hack/ that builds
# a repo Dockerfile — the root Dockerfile, Dockerfile.cross, cmd/<name>/
# Dockerfile, agents/Dockerfile, hack/images/<name>/Dockerfile, the beta
# build_load_record's $df param, or a repo-root context — must carry the
# provenance build-args. Builds of other contexts (the e2e probe image from
# test/e2e/probe, a stdin '-' context)
# are out of scope by construction.
repo_build_lines() {
  awk '
    {
      start = FNR
      line = $0
      while (line ~ /\\[ \t]*$/ && (getline nxt) > 0) { sub(/\\[ \t]*$/, "", line); line = line " " nxt }
      if (line ~ /docker build|docker image build|buildx build|podman build|\$\(CONTAINER_TOOL\) build/ &&
          line ~ /-f Dockerfile(\.cross)?|-f cmd\/[^ ]+\/Dockerfile|-f agents\/Dockerfile|-f hack\/images\/[^ ]+\/Dockerfile|-f "\$df"|\(cd "\$REPO_ROOT" &&|"\$(REPO_ROOT|ROOT|PWD)"[ \t]*$|-t [^ ]+ \.[ \t]*$/)
        print FILENAME ":" start ": " line
    }' "$@"
}
SCANNED="$(repo_build_lines Makefile test/e2e/*.sh hack/*.sh | grep -v 'image-provenance-test\.sh' || true)"
[ -n "$SCANNED" ] || fail "repo scan: found no repo-Dockerfile build lines (broken scanner)"
# positive controls: lines known to be in scope must be in the scan
# shellcheck disable=SC2016  # the literal scan output format is the point
for probe in 'Makefile:.*-f Dockerfile ' 'test/e2e/p2-e2e.sh:.*cmd/runner/Dockerfile' 'test/e2e/beta-e2e.sh:.*-f "\$df"'; do
  echo "$SCANNED" | grep -Eq "$probe" || fail "repo scan: positive control missing: $probe"
done
# Negative controls for the scan (the build forms it used to miss): a dummy
# script with one in-scope build line per form, none passing the args, must
# have every line flagged by the scanner.
DUMMY="$T/dummy-builds.sh"
# shellcheck disable=SC2016  # the dummy line must keep its literal $REPO_ROOT text for the scanner to read
{
  echo 'docker build -t foo "$REPO_ROOT"'
  echo 'podman build -t foo -f cmd/runner/Dockerfile .'
  echo 'docker image build -t foo -f Dockerfile .'
} > "$DUMMY"
DUMMY_HIT="$(repo_build_lines "$DUMMY" | wc -l)"
[ "$DUMMY_HIT" = "3" ] || { repo_build_lines "$DUMMY"; fail "repo scan: expected all 3 dummy build lines flagged, got $DUMMY_HIT"; }
MISSING=$(echo "$SCANNED" | grep -v -- '--build-arg GIT_SHA=' || true)
[ -z "$MISSING" ] || fail "repo scan: build lines without --build-arg GIT_SHA=:$MISSING"
MISSING2=$(echo "$SCANNED" | grep -v -- '--build-arg IMAGE_CREATED=' || true)
[ -z "$MISSING2" ] || fail "repo scan: build lines without --build-arg IMAGE_CREATED=:$MISSING2"

# ---- dirty working tree: the label carries a -dirty suffix ----------------
# Real execution: a scratch git repo with the real Makefile, then all seven
# e2e derivation blocks (their real text, extracted) run against it clean
# and dirty.
mkdir -p "$T/gitrepo"
( cd "$T/gitrepo" && git init -q && git config user.email t@example && git config user.name t && cp "$ROOT/Makefile" . && git add Makefile && git commit -qm init )
CLEAN_SHA="$(git -C "$T/gitrepo" rev-parse HEAD)"
: > "$T/docker.log"
# shellcheck disable=SC2031  # PATH is for the make run in the subshell only
( cd "$T/gitrepo" && STUB_LOG="$T/docker.log" PATH="$T/bin:$PATH" make -s proxy-build CONTAINER_TOOL=docker )
want "$T/docker.log" "--build-arg GIT_SHA=$CLEAN_SHA" "clean tree: the Makefile passes the exact commit"
[ "$(grep -c -- "--build-arg GIT_SHA=$CLEAN_SHA-dirty" "$T/docker.log")" = "0" ] || fail "clean tree: no -dirty suffix expected"
derive_block() { # $1 = e2e script: its real GIT_SHA derivation (GIT_SHA= ... through the closing fi)
  awk '/^GIT_SHA="\$\(git -C "\$/{f=1} f{print; if ($0 == "fi") exit}' "$1"
}
run_derivations() { # $1 = expected GIT_SHA; runs each script's real derivation block
  local spec f v out
  for spec in "test/e2e/p2-e2e.sh:REPO_ROOT" "test/e2e/p2b-e2e.sh:REPO_ROOT" "test/e2e/i42-e2e.sh:REPO_ROOT" \
              "test/e2e/d38-cni-e2e.sh:REPO_ROOT" "test/e2e/d41-e2e.sh:REPO_ROOT" "test/e2e/p2e-e2e.sh:REPO_ROOT" \
              "test/e2e/beta-e2e.sh:ROOT"; do
    f=${spec%%:*}; v=${spec#*:}
    derive_block "$f" > "$T/derive.sh"
    [ -s "$T/derive.sh" ] || fail "$f: no GIT_SHA derivation block found"
    # shellcheck disable=SC2016  # the literal $GIT_SHA in the derived block is the point
    out=$(env "$v"="$T/gitrepo" bash -c '. "$1"; printf "%s" "$GIT_SHA"' _ "$T/derive.sh")
    [ "$out" = "$1" ] || fail "$f: derivation gave $out, want $1"
  done
}
run_derivations "$CLEAN_SHA"
touch "$T/gitrepo/untracked"   # dirty the tree (untracked)
: > "$T/docker.log"
# shellcheck disable=SC2031  # PATH is for the make run in the subshell only
( cd "$T/gitrepo" && STUB_LOG="$T/docker.log" PATH="$T/bin:$PATH" make -s proxy-build CONTAINER_TOOL=docker )
want "$T/docker.log" "--build-arg GIT_SHA=$CLEAN_SHA-dirty" "dirty tree: the Makefile passes the commit with the -dirty suffix"
run_derivations "$CLEAN_SHA-dirty"

echo "image-provenance-test: OK (make recipes, e2e build lines, repo scan, dirty tree, record_image_revisions, Dockerfiles)"
