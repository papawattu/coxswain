#!/usr/bin/env bash
# I290 execution test (the test norm: run the REAL guard with a fixture tree in
# a temp dir — never a real cluster). Asserts each flagged class is caught, the
# exempt forms pass, and the real hack/ dir is clean.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
GUARD="$ROOT/hack/hack-guard.sh"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

mkdir -p "$tmp/hack"
printf '%s\n' '#!/usr/bin/env bash' 'pkill -f sleep-infinity' > "$tmp/hack/bad-pkill.sh"
printf '%s\n' '#!/usr/bin/env bash' 'timeout 60 go test ./...' > "$tmp/hack/bad-timeout.sh"
printf '%s\n' '#!/usr/bin/env bash' 'sleep 120' > "$tmp/hack/bad-sleep.sh"
printf '%s\n' '#!/usr/bin/env bash' 'docker run -d --name h alpine:3.22 sleep 7200' > "$tmp/hack/ok-keepalive.sh"
printf '%s\n' '#!/usr/bin/env bash' "docker exec h sh -c 'sleep 3600'" > "$tmp/hack/ok-dockerexec.sh"
printf '%s\n' '#!/usr/bin/env bash' '# pkill -f is banned; a comment must not trip the guard.' 'sleep 5' > "$tmp/hack/ok-comment.sh"

# 1. the three violations are flagged, the exempt forms pass.
out="$("$GUARD" "$tmp/hack" 2>&1)" && { echo "FAIL: guard passed on violating fixtures"; exit 1; }
for pat in "bad-pkill.sh:2: I290: pkill -f" "bad-timeout.sh:2: I290: timeout around go test" "bad-sleep.sh:2: I290: long sleep"; do
  grep -q "$pat" <<<"$out" || { echo "FAIL: missing flag: $pat"; echo "$out"; exit 1; }
done
for pat in "ok-keepalive" "ok-comment" "ok-dockerexec"; do
  grep -q "$pat" <<<"$out" && { echo "FAIL: exempt fixture flagged: $pat"; exit 1; }
done

# 2. the real hack/ dir is clean today.
out2="$("$GUARD" 2>&1)" || { echo "FAIL: real hack/ dir violates I290:"; echo "$out2"; exit 1; }

echo "hack-guard.test.sh: PASS"
