#!/usr/bin/env bash
# T-97 (T-34 gap): the coxswain CRD fixtures under internal/controller/testdata
# (the crds-* envtest dirs) must track the GENERATED CRDs in config/crd/bases.
# T-34: the Loops CRD fixtures went stale (missing planMaxBytes, added in T-29)
# as a merge-order artifact, and no spec compared the fixtures against the
# generated CRDs, so the staleness could not fail a build. This guard makes any
# base -> fixture drift — a field present in the base but absent in the
# fixture, or a divergent value — fail the build, naming the field.
#
# The envtest dirs are named for the EXTERNAL CRD they intentionally omit
# (crds-no-kubearmor: no KubeArmorPolicy CRD; crds-no-snapshot: no
# VolumeSnapshot CRDs) — the coxswain CRDs inside them are copies of the
# generated base, so they must not differ from it. External CRD fixtures with
# no generated base here (agents.x-k8s.io_sandboxes.yaml) are skipped and the
# skip is printed, never a silent pass.
#
# Allowlist: a fixture that INTENTIONALLY differs from its base gets an
# explicit, documented entry below — "<fixture dir>/<name>: { '<field path
# under .spec>': '<reason>' }". An entry exempts that exact field path only,
# and the reason is mandatory. Start with an EMPTY allowlist; nothing today
# intentionally differs.
#
# Direction: the spec'd failure is base -> fixture (a base field missing from
# the fixture, or a divergent value). Fixture-only fields (absent from the
# base) are printed as a warning, not a failure.
#
# Usage: hack/crd-fixture-test.sh   (python3 + pyyaml only; no cluster, ~ms)

set -euo pipefail
cd "$(dirname "$0")/.."

python3 - <<'PY'
import glob, os, sys, yaml

# ---------------------------------------------------------------------------
# Allowlist: intentionally-different fixture fields. Start EMPTY — every
# coxswain fixture today must match its generated base.
#   "<fixture dir>/<name>": { "<field path under .spec>": "<reason>" }
# ---------------------------------------------------------------------------
ALLOWLIST = {
    # "crds-no-snapshot/coxswain.wattu.com_loops.yaml": {
    #     "versions[0].schema.openAPIV3Schema.properties.spec.properties.<field>": "reason",
    # },
}

BASE_DIR = "config/crd/bases"
FIXTURE_DIRS = sorted(glob.glob("internal/controller/testdata/crds-*"))

def fail(msgs):
    for m in msgs:
        print(f"FAIL: {m}", file=sys.stderr)
    sys.exit(1)

def load_spec(path):
    try:
        with open(path) as f:
            doc = yaml.safe_load(f)  # single document; a multi-doc file raises
    except Exception as e:
        fail([f"{path}: unparseable YAML ({e})"])
    if not isinstance(doc, dict) or "spec" not in doc:
        fail([f"{path}: no .spec (not a CRD document)"])
    return doc["spec"]

def leaves(d, pre=""):
    """path -> value for every leaf; container paths are not leaves."""
    out = {}
    if isinstance(d, dict):
        for k, v in d.items():
            out.update(leaves(v, f"{pre}.{k}" if pre else str(k)))
    elif isinstance(d, list):
        for i, v in enumerate(d):
            out.update(leaves(v, f"{pre}[{i}]"))
    else:
        out[pre] = d
    return out

def parent(p):
    if "." in p:
        return p.rsplit(".", 1)[0]
    if "[" in p:
        return p.rsplit("[", 1)[0]
    return None

def under(p, n):
    return p == n or p.startswith(n + ".") or p.startswith(n + "[")

def missing_fields(base_leaves, fx_leaves, exempt):
    """Shallowest base nodes whose leaves are ALL absent from the fixture."""
    missing = {p for p in base_leaves if p not in fx_leaves and not exempt(p)}
    if not missing:
        return []
    nodes = set()
    for p in base_leaves:
        q = p
        while q:
            nodes.add(q)
            q = parent(q)
    def fully(n):
        subs = [x for x in base_leaves if under(x, n)]
        return bool(subs) and all(x in missing for x in subs)
    roots = []
    for n in nodes:
        if fully(n):
            par = parent(n)
            if par is None or not fully(par):
                roots.append(n)
    return sorted(roots)

fixture_files = []
for d in FIXTURE_DIRS:
    fixture_files += sorted(glob.glob(os.path.join(d, "*.yaml")))
if not fixture_files:
    fail(["no fixture CRDs found under internal/controller/testdata/crds-*/"])

bad = []
checked = 0
skipped = 0
for fx in fixture_files:
    base = os.path.join(BASE_DIR, os.path.basename(fx))
    if not os.path.isfile(base):
        # External CRD (agent-sandbox, KubeArmor, external-snapshotter): no
        # generated base in this repo, nothing to compare against.
        print(f"SKIP (external, no generated base in {BASE_DIR}/): {fx}")
        skipped += 1
        continue
    fx_spec = load_spec(fx)
    base_spec = load_spec(base)
    fxl = leaves(fx_spec)
    basel = leaves(base_spec)
    key = os.path.basename(os.path.dirname(fx)) + "/" + os.path.basename(fx)
    allowed = ALLOWLIST.get(key, {})

    def exempt(p):
        return p in allowed

    mf = missing_fields(basel, fxl, exempt)
    diverged = sorted(p for p in basel if p in fxl and basel[p] != fxl[p] and not exempt(p))
    extra = [p for p in fxl if p not in basel]

    if mf or diverged:
        for p in mf[:40]:
            print(f"FAIL: {key}: field present in {base} but absent from the fixture: {p}")
        if len(mf) > 40:
            print(f"FAIL: {key}: … and {len(mf) - 40} more missing field(s)")
        for p in diverged[:40]:
            print(f"FAIL: {key}: value diverges from {base}: {p}")
        if len(diverged) > 40:
            print(f"FAIL: {key}: … and {len(diverged) - 40} more divergent field(s)")
        bad.append(key)
    else:
        checked += 1
        note = f" ({len(allowed)} allowlisted)" if allowed else ""
        print(f"OK: {key} matches {base}{note}")
    if extra:
        print(f"WARN: {key}: {len(extra)} fixture-only field(s) absent from {base} "
              f"(not a failure; the spec'd direction is base -> fixture): {', '.join(sorted(extra)[:5])}")

summary = (f"crd-fixture-test: {checked} fixture(s) checked, {skipped} external skipped")
if ALLOWLIST:
    summary += f", {len(ALLOWLIST)} allowlisted fixture(s)"
print(summary)
if bad:
    fail([f"{len(bad)} fixture(s) drift from {BASE_DIR}: {', '.join(bad)} — refresh them "
          "from the generated CRDs (the T-34 shape) or document an allowlist entry"])
print("crd-fixture-test: OK")
PY
