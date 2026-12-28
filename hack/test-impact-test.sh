#!/usr/bin/env bash
# T-94 execution test: run the REAL hack/test-impact.sh against a stubbed
# git (a fake on PATH that serves fixture diffs, answers the scoped-diff
# pathspec check, and emulates merge-base/rev-parse) covering AC1-AC6:
# leaf diff (AC1), one internal/proxy change (AC2), the three big-change
# triggers (AC3a path / AC3b files / AC3c lines), docs-only (AC4), --json in
# every mode (AC5), and a base-ref older than the map (AC6). No cluster,
# no real git repo, <30s. Expected membership is pinned from the committed
# qa/test-map.json (derived against the real map; if the map changes, the
# expectations here must be re-derived).
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin"

cat > "$T/bin/git" <<'STUB'
#!/usr/bin/env bash
echo "git $*" >> "$STUB_DIR/git.argv"
case " $* " in
  *" diff --name-only "*)
    # the real script must scope the diff: every exclusion must reach git.
    for ps in ':(exclude,glob)**/*.md' ':(exclude,glob)qa/**' ':(exclude,glob).samples/**' ':(exclude,glob).gnosis/**' ':(exclude,glob).aw/**'; do
      case " $* " in
        *"$ps"*) ;;
        *) echo "diff call missing scope pathspec: $ps" >&2; exit 99 ;;
      esac
    done
    cat "$STUB_DIR/nameonly"; exit 0 ;;
  *" diff --numstat "*)
    cat "$STUB_DIR/numstat"; exit 0 ;;
  *" merge-base --is-ancestor "*)
    exit "${STUB_ANCESTOR:-1}" ;;
  *" rev-parse "*)
    if [ "$2" = "${STUB_BASE_ARG:-}" ]; then printf '%s\n' "${STUB_BASE_SHA:-aaaaaaa}"; else printf '%s\n' "${STUB_MAP_SHA:-bbbbbbb}"; fi
    exit 0 ;;
esac
echo "unexpected git call: $*" >&2; exit 99
STUB
chmod +x "$T/bin/git"
export STUB_DIR="$T" STUB_BASE_ARG=main

fail() { echo "FAIL: $*" >&2; exit 1; }
has() { grep -Fq -- "$2" "$1" || fail "$3 (missing: $2)"; }
hasnt() { if grep -Fq -- "$2" "$1"; then fail "$3 (unexpected: $2)"; fi; }
line_is() { grep -qxF -- "$2" "$1" || fail "$3 (line not exact: $2)"; }
run() { # <out-file> [extra args...]; uses current fixture + env
  local out=$1; shift
  PATH="$T/bin:$PATH" STUB_ANCESTOR="${STUB_ANCESTOR:-1}" "$ROOT/hack/test-impact.sh" main "$@" > "$out" 2> "$out.err" \
    || { cat "$out" "$out.err"; fail "test-impact.sh exited non-zero (fixture: $FIX)"; }
}

# --- AC1: leaf diff (only images/verify-go) --------------------------------
FIX=ac1
printf 'images/verify-go/main.go\n' > "$T/nameonly"
printf '10\t0\timages/verify-go/main.go\n' > "$T/numstat"
run "$T/ac1"
line_is "$T/ac1" "mode: targeted" "AC1 mode"
line_is "$T/ac1" "packages(root): images/verify-go" "AC1 exact root packages"
line_is "$T/ac1" "packages(runner): (none)" "AC1 runner none"
has "$T/ac1" "t118-e2e" "AC1 e2e group by path"
has "$T/ac1" "standard-agent-runtime-test" "AC1 js runtime suite (smoke)"
has "$T/ac1" "chart-drift-test" "AC1 a smoke guard"
has "$T/ac1" "memory-writer-image-test" "AC1 a smoke guard"
hasnt "$T/ac1" "internal/controller" "AC1 controller must not be selected"
[ -s "$T/ac1.err" ] && fail "AC1 unexpected stderr: $(cat "$T/ac1.err")"

# --- AC2: one internal/proxy/*.go non-test diff ----------------------------
FIX=ac2
printf 'internal/proxy/p.go\n' > "$T/nameonly"
printf '5\t2\tinternal/proxy/p.go\n' > "$T/numstat"
run "$T/ac2"
line_is "$T/ac2" "mode: targeted" "AC2 mode"
line_is "$T/ac2" "packages(root): cmd internal/controller internal/proxy" "AC2 exact root packages (sorted)"
has "$T/ac2" "alpha-e2e" "AC2 e2e group by path"
has "$T/ac2" "i42f-acceptance" "AC2 e2e group by path"
has "$T/ac2" "p2b-e2e" "AC2 e2e group by path"

# --- AC3a: api/v1alpha1 diff -> FULL (big_change path) ---------------------
FIX=ac3a
printf 'api/v1alpha1/loop_types.go\n' > "$T/nameonly"
printf '3\t1\tapi/v1alpha1/loop_types.go\n' > "$T/numstat"
run "$T/ac3a"
line_is "$T/ac3a" "mode: full" "AC3a mode full"
has "$T/ac3a" "big change" "AC3a reason names the big change"
has "$T/ac3a" "api/v1alpha1/loop_types.go" "AC3a reason names the matched path"
has "$T/ac3a" "internal/controller" "AC3a full selects the controller"
line_is "$T/ac3a" "packages(runner): runner/cmd" "AC3a full selects the runner module"

# --- AC3b: 13 scoped files -> FULL (max_files) ------------------------------
FIX=ac3b
for i in $(seq 1 13); do echo "zzz-notes/f$i.txt"; done > "$T/nameonly"
for i in $(seq 1 13); do printf '10\t0\tzzz-notes/f%s.txt\n' "$i"; done > "$T/numstat"
run "$T/ac3b"
line_is "$T/ac3b" "mode: full" "AC3b mode full"
has "$T/ac3b" "13 scoped files" "AC3b reason names the file count"
has "$T/ac3b" "max_files" "AC3b reason names the trigger"

# --- AC3c: 501 scoped lines -> FULL (max_lines) ----------------------------
FIX=ac3c
printf 'zzz-notes/big.txt\n' > "$T/nameonly"
printf '300\t201\tzzz-notes/big.txt\n' > "$T/numstat"
run "$T/ac3c"
line_is "$T/ac3c" "mode: full" "AC3c mode full"
has "$T/ac3c" "501 scoped lines" "AC3c reason names the line count"
has "$T/ac3c" "max_lines" "AC3c reason names the trigger"

# --- AC4: docs-only diff -> 'docs-only: no test run', exit 0 ---------------
FIX=ac4
: > "$T/nameonly"
: > "$T/numstat"
run "$T/ac4"
[ "$(cat "$T/ac4")" = "docs-only: no test run" ] || fail "AC4 exact stdout (got: $(cat "$T/ac4"))"

# --- AC5: --json parses with jq in every mode and carries reason -----------
FIX=ac5
printf 'images/verify-go/main.go\n' > "$T/nameonly"
printf '10\t0\timages/verify-go/main.go\n' > "$T/numstat"
run "$T/ac5" --json
jq -e '.mode == "targeted" and (.reason | length > 0) and (.packages_root | type == "array")' "$T/ac5" >/dev/null || fail "AC5 targeted json"
has "$T/ac5" '"images/verify-go"' "AC5 json carries the package"
printf 'api/v1alpha1/loop_types.go\n' > "$T/nameonly"
printf '3\t1\tapi/v1alpha1/loop_types.go\n' > "$T/numstat"
run "$T/ac5full" --json
jq -e '.mode == "full" and (.reason | length > 0)' "$T/ac5full" >/dev/null || fail "AC5 full json"
: > "$T/nameonly"; : > "$T/numstat"
run "$T/ac5docs" --json
jq -e '.mode == "docs-only" and .reason == "docs-only: no test run" and (.packages_root | length == 0)' "$T/ac5docs" >/dev/null || fail "AC5 docs-only json"

# --- AC6: base-ref older than the map -> stderr warn, still selects, exit 0
FIX=ac6
printf 'images/verify-go/main.go\n' > "$T/nameonly"
printf '10\t0\timages/verify-go/main.go\n' > "$T/numstat"
export STUB_ANCESTOR=0 STUB_BASE_SHA=aaaaaaa STUB_MAP_SHA=bbbbbbb
run "$T/ac6"
unset STUB_ANCESTOR STUB_BASE_SHA STUB_MAP_SHA
has "$T/ac6.err" "older than" "AC6 stderr warning"
has "$T/ac6.err" "qa/test-map.json" "AC6 warning names the map"
line_is "$T/ac6" "mode: targeted" "AC6 still selects"
line_is "$T/ac6" "packages(root): images/verify-go" "AC6 selection intact"

# --- T-101: metering-netpol-only diff -> p2b-e2e selected ------------------
# Regression pin: the p2b-e2e unit's netpol path must be a factual glob
# (config/network-policy/**), not annotated prose; before the fix the glob
# never matched and the e2e was silently skipped (T-8 escape class).
FIX=t101
printf 'config/network-policy/allow-metrics-traffic.yaml\n' > "$T/nameonly"
printf '1\t1\tconfig/network-policy/allow-metrics-traffic.yaml\n' > "$T/numstat"
run "$T/t101"
line_is "$T/t101" "mode: targeted" "T-101 mode stays targeted"
has "$T/t101" "p2b-e2e" "T-101 metering netpol selects p2b-e2e"

echo "ok test-impact-test"
