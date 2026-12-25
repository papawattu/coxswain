#!/usr/bin/env bash
# I290: the shell guard — the AGENTS.md shell test norms that a grep can prove,
# enforced on every hack script by `make lint`:
#   1. no `pkill -f` (kill by PID only; a by-name kill takes down the harness);
#   2. no `timeout <n>` around `go test` (go test -timeout owns that job);
#   3. no long sleep (>=100s) in a test flow — keepalives run inside
#      `docker run` / `kubectl ...` lines, which are exempt.
# Comment lines are exempt. The guard's own execution test (hack-guard.test.sh)
# is excluded from the scan: it carries the patterns as fixtures.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SCAN_DIR="${1:-$ROOT/hack}"

found=0
for f in "$SCAN_DIR"/*.sh; do
  [ -e "$f" ] || continue
  b="$(basename "$f")"
  [ "$b" = "hack-guard.test.sh" ] && continue
  [ "$b" = "hack-guard.sh" ] && continue
  hits=$(awk '
    {
      line = $0
      sub(/^[ \t]+/, "", line)
      if (line ~ /^#/) next
      if (line ~ /pkill[ \t]+-f/)
        print FILENAME ":" FNR ": I290: pkill -f (kill by PID only, never by name)"
      if (line ~ /timeout[ \t]+[0-9]/ && line ~ /go test/)
        print FILENAME ":" FNR ": I290: timeout around go test (use go test -timeout)"
      if (line ~ /sleep[ \t]+[0-9][0-9][0-9]+/ && line !~ /docker run/ && line !~ /kubectl/ && line !~ /sh -c/)
        print FILENAME ":" FNR ": I290: long sleep >=100s in a test flow (keepalives via docker run only)"
    }' "$f")
  if [ -n "$hits" ]; then
    printf '%s\n' "$hits"
    found=1
  fi
done

if [ "$found" -ne 0 ]; then
  echo "I290: hack scripts violate the shell test norms; fix the flagged lines." >&2
  exit 1
fi
