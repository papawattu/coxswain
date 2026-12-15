#!/usr/bin/env bash
# T-94: select the tests a change affects, per qa/test-map.json (shape per
# `aw guide test-strategy`, authored/reviewed by qa).
#
# Selection (targeted): the smoke units + every unit whose `paths` globs
# match a changed file. The scoped diff is `git diff <base-ref>...HEAD`
# excluding *.md, qa/**, .samples/**, .gnosis/**, .aw/**.
#
# Full regression (mode: full) when the change is big: any big_change.paths
# glob matches, OR the scoped diff exceeds max_files files, OR it exceeds
# max_lines lines (all thresholds from the map). Circuit breaker (documented
# in qa/test-map.md): a targeted selection covering >=50% of the test-bearing
# package units (kind == "package") runs everything anyway.
#
# Output: `mode:`, a `reason:` line, then the sections
# packages(root) / packages(runner) / guards / e2e (suite-kind units —
# go-e2e and js — are reported in the e2e section), or the single line
# `docs-only: no test run` when the scoped diff is empty. --json emits
# {"mode","packages_root","packages_runner","guards","e2e","reason"}.
#
# A base-ref older than the map's generation base warns on stderr and
# continues (exit 0): the map's paths/imports may no longer reflect the
# branch point, but the selection still applies.
set -euo pipefail

usage() { echo "usage: hack/test-impact.sh <base-ref> [--json]" >&2; exit 2; }
[ $# -ge 1 ] || usage
BASE_REF=$1; shift
JSON=0
if [ $# -ge 1 ]; then
  [ "$1" = "--json" ] || usage
  JSON=1; shift
fi
[ $# -eq 0 ] || usage

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MAP="$ROOT/qa/test-map.json"
[ -f "$MAP" ] || { echo "error: test map not found: $MAP" >&2; exit 1; }
command -v jq >/dev/null 2>&1 || { echo "error: jq is required" >&2; exit 1; }

# --- map-base mismatch: warn and continue ---------------------------------
# The map's `base` string carries the snapshot sha (e.g. "… @ 9405bc6 …");
# a base-ref that is a strict ancestor of that snapshot diverged before the
# map was generated.
map_base="$(jq -r '.base // empty' "$MAP" | grep -oE '[0-9a-f]{7,40}' | head -1 || true)"
if [ -n "$map_base" ] && git merge-base --is-ancestor "$BASE_REF" "$map_base" >/dev/null 2>&1; then
  if [ "$(git rev-parse "$BASE_REF" 2>/dev/null || true)" != "$(git rev-parse "$map_base" 2>/dev/null || true)" ]; then
    echo "warning: base-ref $BASE_REF is older than the test map's base $map_base (qa/test-map.json, generated $(jq -r '.generated // empty' "$MAP" 2>/dev/null || true)); the map's paths/imports may not reflect the branch point — selection continues" >&2
  fi
fi

# --- scoped diff ------------------------------------------------------------
# Scope: the repo root, minus docs and the non-code dirs. The pathspecs are
# part of the interface (hack/test-impact-test.sh asserts each one reaches
# git), so keep the list in sync with the test.
SCOPE=(-- . ':(exclude,glob)**/*.md' ':(exclude,glob)qa/**' ':(exclude,glob).samples/**' ':(exclude,glob).gnosis/**' ':(exclude,glob).aw/**')

CHANGED="$(git diff --name-only "$BASE_REF"...HEAD "${SCOPE[@]}")"
NUMSTAT="$(git diff --numstat "$BASE_REF"...HEAD "${SCOPE[@]}")"

if [ -z "$CHANGED" ]; then
  if [ "$JSON" = 1 ]; then
    jq -n '{mode:"docs-only", packages_root:[], packages_runner:[], guards:[], e2e:[], reason:"docs-only: no test run"}'
  else
    echo "docs-only: no test run"
  fi
  exit 0
fi

nfiles="$(printf '%s\n' "$CHANGED" | grep -c . || true)"
nlines="$(printf '%s\n' "$NUMSTAT" | awk -F'\t' '$1 != "-" { l += $1 + $2 } END { print l + 0 }')"

# --- unit loading -----------------------------------------------------------
# One jq pass loads every unit with its paths as TSV fields: ~60 per-unit jq
# spawns (one per unit) cost ~40 ms each on a loaded host and made the
# execution test outrun its <30s bound (T-94 P3: 42-44s measured). Tabs can
# never appear in a repo path, so TSV is a safe field separator.
# Map globs: ** = any string, * = any run within one path segment.
glob_to_re() {
  printf '%s' "$1" | sed \
    -e 's/[].[^$\\]/\\&/g' \
    -e 's#\*\*#\x01#g' \
    -e 's#[*]#[^/]*#g' \
    -e 's#\x01#.*#g'
}

declare -A U_KIND SMOKE U_RE
UNIT_NAMES=()
while IFS=$'\t' read -r name kind rest; do
  [ -n "$name" ] || continue
  UNIT_NAMES+=("$name")
  U_KIND[$name]=$kind
  re=""
  if [ -n "$rest" ]; then
    IFS=$'\t' read -r -a _p <<< "$rest"
    for p in "${_p[@]}"; do
      [ -n "$re" ] && re="$re|"
      re="${re}$(glob_to_re "$p")"
    done
  fi
  U_RE[$name]="^(${re})$"
done < <(jq -r '.units[] | [.name, .kind] + .paths | @tsv' "$MAP")
while IFS= read -r s; do SMOKE[$s]=1; done < <(jq -r '.smoke[]' "$MAP")

matches_file() { # <unit> <file>
  [[ "$2" =~ ${U_RE[$1]} ]]
}

# --- targeted selection -----------------------------------------------------
declare -A SEL
for u in "${UNIT_NAMES[@]}"; do SEL[$u]=0; done
while IFS= read -r file; do
  [ -n "$file" ] || continue
  for u in "${UNIT_NAMES[@]}"; do
    [ "${SEL[$u]}" = 1 ] && continue
    if [ -n "${SMOKE[$u]:-}" ]; then
      SEL[$u]=1
      continue
    fi
    if matches_file "$u" "$file"; then
      SEL[$u]=1
    fi
  done
done <<< "$CHANGED"
# smoke units always run, even when no path matched
for u in "${UNIT_NAMES[@]}"; do
  [ -n "${SMOKE[$u]:-}" ] && SEL[$u]=1
done

selected=()
for u in "${UNIT_NAMES[@]}"; do
  [ "${SEL[$u]}" = 1 ] && selected+=("$u")
done

# --- big change (full regression) ------------------------------------------
max_files="$(jq -r '.big_change.max_files' "$MAP")"
max_lines="$(jq -r '.big_change.max_lines' "$MAP")"
big_re=""
while IFS= read -r p; do
  [ -n "$big_re" ] && big_re="$big_re|"
  big_re="${big_re}$(glob_to_re "$p")"
done < <(jq -r '.big_change.paths[]' "$MAP")
big_re="^(${big_re})$"

big_reasons=()
big_files=()
while IFS= read -r file; do
  [ -n "$file" ] || continue
  if [[ "$file" =~ $big_re ]]; then
    big_files+=("$file")
  fi
done <<< "$CHANGED"
if [ ${#big_files[@]} -gt 0 ]; then
  shown="$(printf '%s\n' "${big_files[@]}" | head -3 | paste -sd' ' -)"
  [ ${#big_files[@]} -gt 3 ] && shown="$shown (+$(( ${#big_files[@]} - 3 )) more)"
  big_reasons+=("touches big_change path $shown")
fi
[ "$nfiles" -gt "$max_files" ] && big_reasons+=("$nfiles scoped files (> max_files $max_files)")
[ "$nlines" -gt "$max_lines" ] && big_reasons+=("$nlines scoped lines (> max_lines $max_lines)")

# circuit breaker (qa/test-map.md): selection covering >=50% of the
# test-bearing package units runs everything.
total_pkg=0; sel_pkg=0
for u in "${UNIT_NAMES[@]}"; do
  if [ "${U_KIND[$u]}" = "package" ]; then
    total_pkg=$((total_pkg + 1))
    [ "${SEL[$u]}" = 1 ] && sel_pkg=$((sel_pkg + 1))
  fi
done
breaker=0
if [ "$total_pkg" -gt 0 ] && [ $((sel_pkg * 2)) -ge "$total_pkg" ]; then
  breaker=1
fi

mode="targeted"
reason=""
if [ ${#big_reasons[@]} -gt 0 ]; then
  joined=""
  for r in "${big_reasons[@]}"; do joined+="${joined:+; }$r"; done
  mode="full"
  reason="big change: $joined"
  [ "$breaker" = 1 ] && reason="$reason; circuit breaker: $sel_pkg/$total_pkg test-bearing package units selected (>=50%)"
  selected=("${UNIT_NAMES[@]}")
elif [ "$breaker" = 1 ]; then
  mode="full"
  reason="circuit breaker: $sel_pkg/$total_pkg test-bearing package units selected (>=50% of the test map's package units)"
  selected=("${UNIT_NAMES[@]}")
else
  reason="$nfiles scoped file(s) -> ${#selected[@]} unit(s) (smoke + path match)"
fi

# --- sections ---------------------------------------------------------------
# runner module: package unit names prefixed runner/ (modules map:
# github.com/papawattu/coxswain/runner).
root_pkgs=(); runner_pkgs=(); guards=(); e2e=()
for u in "${selected[@]}"; do
  case "${U_KIND[$u]}" in
    package) case "$u" in runner/*) runner_pkgs+=("$u") ;; *) root_pkgs+=("$u") ;; esac ;;
    guard) guards+=("$u") ;;
    e2e|go-e2e|js) e2e+=("$u") ;;
    *) echo "error: unknown unit kind for $u in $MAP" >&2; exit 1 ;;
  esac
done

fmt() { local -n _a=$1; if [ ${#_a[@]} -eq 0 ]; then echo "(none)"; else printf '%s\n' "${_a[@]}" | LC_ALL=C sort -u | paste -sd' ' -; fi; }

if [ "$JSON" = 1 ]; then
  arr() { local -n _a=$1; if [ ${#_a[@]} -eq 0 ]; then echo '[]'; else printf '%s\n' "${_a[@]}" | LC_ALL=C sort -u | jq -R . | jq -s .; fi; }
  jq -n \
    --arg mode "$mode" \
    --arg reason "$reason" \
    --argjson pr "$(arr root_pkgs)" \
    --argjson rr "$(arr runner_pkgs)" \
    --argjson g "$(arr guards)" \
    --argjson e "$(arr e2e)" \
    '{mode: $mode, packages_root: $pr, packages_runner: $rr, guards: $g, e2e: $e, reason: $reason}'
else
  echo "mode: $mode"
  echo "reason: $reason"
  echo "packages(root): $(fmt root_pkgs)"
  echo "packages(runner): $(fmt runner_pkgs)"
  echo "guards: $(fmt guards)"
  echo "e2e: $(fmt e2e)"
fi
