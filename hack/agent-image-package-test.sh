#!/usr/bin/env bash
# T-95: the built standard-agent image must carry the REAL production agent
# package — the coding fixture (agents/standard-agent/runtime/test/fixtures/coding,
# SA2b/I289) — and NOT the hello test fixture. T-9: the image once shipped the
# hello fixture as the production package, and nothing asserts what the BUILT
# image contains, so the guard checks the built image five ways:
#   1. agents/Dockerfile must pack test/fixtures/coding into dist/agent.mjs
#      (the declared package is the production one);
#   2. the image is built from HEAD (or the tag-pinned image built from HEAD is
#      reused — see below);
#   3. the entrypoint (the runner adapter) passes -selftest in the image, so
#      the checked image is the runnable one;
#   4. the image's /opt/coxswain/agent.mjs must import, and its
#      __meta.packageId must equal the pinned fixture's package.json name
#      (the image really ships the production package);
#   5. the hello fixture is absent: its path is not in the image filesystem and
#      its identity string is not in the baked module (the hello fixture stays
#      in agents/ for the runtime's unit tests — agents/Dockerfile:103 — it is
#      never shipped).
#
# Docker only (one build + docker run --rm); no cluster. The image is
# tag-pinned (local/coxswain/agent-standard-agent:pkgguard, not :latest) and
# reused when its org.opencontainers.image.revision label equals HEAD; the
# content checks run either way, so a stale or hand-built image cannot pass
# by label alone.
#
# If the production package is ever deliberately swapped, this pin moves with
# it (and the PR shows why).
#
# Usage: hack/agent-image-package-test.sh
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
command -v docker >/dev/null 2>&1 || { echo "Error: docker not found (this guard builds and runs the image; no cluster, but a live docker daemon is required)"; exit 1; }

DF="$ROOT/agents/Dockerfile"
FIX_DIR="$ROOT/agents/standard-agent/runtime/test/fixtures"

# The pinned production package (the fixture directory the image ships).
PIN_PKG="coding"
[ -d "$FIX_DIR/$PIN_PKG" ] || { echo "FATAL: pinned package fixture $FIX_DIR/$PIN_PKG missing"; exit 1; }
[ -f "$DF" ] || { echo "FATAL: $DF missing"; exit 1; }

# 1. The Dockerfile must pack the pinned package (exactly one pack target).
n_packs="$(grep -cE 'node src/pack\.ts ' "$DF" || true)"
[ "$n_packs" = "1" ] || { echo "FATAL: expected exactly one 'node src/pack.ts <pkg> dist/agent.mjs' line in agents/Dockerfile, found $n_packs"; exit 1; }
declared="$(grep -Eo 'node src/pack\.ts test/fixtures/[a-z0-9_-]+ dist/agent\.mjs' "$DF" | awk '{print $3}' | sed 's|^test/fixtures/||' || true)"
[ -n "$declared" ] || { echo "FATAL: could not parse the pack target from agents/Dockerfile"; exit 1; }
if [ "$declared" != "$PIN_PKG" ]; then
	echo "FATAL: agents/Dockerfile packs '$declared' into dist/agent.mjs, want '$PIN_PKG' (the production package; the hello fixture is for the runtime's unit tests only — T-9)"
	exit 1
fi
echo "pack target ok: agents/Dockerfile packs test/fixtures/$declared"

# The expected identity: the name in the pinned fixture's package.json (the
# value pack.ts stamps into __meta.packageId — agents/standard-agent/runtime/src/pack.ts).
want_name="$(sed -n 's/^[[:space:]]*"name":[[:space:]]*"\([^"]*\)".*/\1/p' "$FIX_DIR/$PIN_PKG/package.json" | head -1)"
[ -n "$want_name" ] || { echo "FATAL: no \"name\" in $FIX_DIR/$PIN_PKG/package.json"; exit 1; }

IMG="local/coxswain/agent-standard-agent:pkgguard"
SHA="$(git -C "$ROOT" rev-parse HEAD)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# 2. Build the image (or reuse the tag-pinned image built from this commit).
rev=""
if docker image inspect "$IMG" >/dev/null 2>&1; then
	rev="$(docker image inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$IMG" 2>/dev/null || true)"
fi
if [ "$rev" = "$SHA" ]; then
	echo "reusing $IMG (org.opencontainers.image.revision $rev == HEAD)"
else
	echo "building $IMG from $SHA (agents/Dockerfile target standard-agent; ~1 min warm cache) ..."
	(cd "$ROOT" && DOCKER_BUILDKIT=1 docker build -f agents/Dockerfile --target standard-agent \
		--build-arg GIT_SHA="$SHA" --build-arg IMAGE_CREATED="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
		-t "$IMG" .)
fi

# Run the checks in the sandbox's shape (the operator mounts a read-only root
# with /scratch and /tmp as writable volumes, uid 65532 — the T2 harness in
# hack/agent-images-test.sh): the checked image is the image the sandbox runs.
stub_env=(-e COX_MODEL_BASE_URL=http://stub.invalid:1 -e COX_MODEL=stub -e MODEL_ENDPOINT=http://stub.invalid:1)
# shellcheck disable=SC2054  # the commas are tmpfs mount options, not array separators
sbx=(--read-only --tmpfs /scratch:uid=65532,gid=65532,size=64m --tmpfs /tmp:uid=65532,gid=65532,size=64m)

# 3. The entrypoint is the runner adapter (agents/Dockerfile ENTRYPOINT). Run it
# with stub model env so nothing could dial a real model; -selftest checks the
# engine spec, the CLI on PATH, and a writable scratch, then exits 0.
if ! docker run --rm "${sbx[@]}" "${stub_env[@]}" "$IMG" -selftest; then
	echo "FATAL: entrypoint -selftest failed in $IMG"
	exit 1
fi
echo "selftest ok: entrypoint /usr/local/bin/runner -selftest exit 0"

# 4. The baked package's identity is the pinned package's (the module imports
#    cleanly and its packed __meta carries the pinned fixture's name). The
#    image ENTRYPOINT is the runner adapter, so the content checks override it
#    (--entrypoint node / sh) — running the entrypoint is check 3's job.
cat > "$TMP/pkgcheck.mjs" <<'EOF'
const m = await import("file:///opt/coxswain/agent.mjs");
const pid = m.__meta ? m.__meta.packageId : "(missing __meta)";
if (pid !== process.env.EXPECTED_PKG) {
	console.error("package identity mismatch: __meta.packageId=" + JSON.stringify(pid) + " want " + process.env.EXPECTED_PKG);
	process.exit(1);
}
const meta = m.__meta;
console.log("baked package identity ok: __meta.packageId=" + pid + " version=" + meta.version + " entryAgents=[" + meta.entryAgents.join(",") + "]");
EOF
if ! docker run --rm "${sbx[@]}" -v "$TMP/pkgcheck.mjs":/tmp/pkgcheck.mjs:ro -e EXPECTED_PKG="$want_name" --entrypoint node "$IMG" /tmp/pkgcheck.mjs; then
	echo "FATAL: the baked package in $IMG is not '$want_name'"
	exit 1
fi

# 5. The hello fixture is absent: its path is not in the image filesystem
#    (the build stage's /src never reaches the final image) and its identity
#    string is not in the baked module.
hello_name="$(sed -n 's/^[[:space:]]*"name":[[:space:]]*"\([^"]*\)".*/\1/p' "$FIX_DIR/hello/package.json" | head -1)"
[ -n "$hello_name" ] || { echo "FATAL: no \"name\" in $FIX_DIR/hello/package.json"; exit 1; }
if docker run --rm "${sbx[@]}" --entrypoint sh "$IMG" -c 'test -e /src/test/fixtures/hello'; then
	echo "FATAL: the hello fixture path /src/test/fixtures/hello exists in the image filesystem"
	exit 1
fi
echo "hello fixture path absent: /src/test/fixtures/hello not in the image filesystem"
if docker run --rm "${sbx[@]}" --entrypoint sh "$IMG" -c "grep -qF $hello_name /opt/coxswain/agent.mjs"; then
	echo "FATAL: the hello package identity '$hello_name' is present in the baked /opt/coxswain/agent.mjs (T-9 regression: the fixture shipped as the package)"
	exit 1
fi
echo "hello identity absent: '$hello_name' not in /opt/coxswain/agent.mjs"

echo "agent-image-package-test: OK (pack target $PIN_PKG, identity $want_name, selftest ok, hello absent)"
