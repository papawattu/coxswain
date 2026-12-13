# Spec: KubeArmor enforcer — cleanup/create branch tests (test-only, internal/engine)

**Dogfood run 2 item (cox-builder-1, hermes aw-coxswain).** Behaviour-preserving,
test-only. Provable by `go test ./internal/engine` (fake client — NO envtest,
no kind run, no .github/workflows).

## Problem

The KubeArmor enforcer's object-lifecycle branches are under-tested
(coverage measured on main 6b65dda):

| Function (internal/engine/kubearmor_enforcer.go) | Coverage |
| --- | --- |
| `cleanupModelProxyKapt` | 0.0% |
| `cleanupStaleToolKapt` | 11.8% |
| `cleanupEgressProxyKapt` | 64.3% |
| `cleanupJudgeProxyKapt` | 78.6% |
| `createOrUpdateKapt` | 68.2% |
| `BPFNodeAffinity` | 0.0% |
| `KaptSpecHash` | 0.0% |

These branches carry load-bearing behaviours — the I2 "never take over a
foreign object" rule, the D38 `--allow-unenforced` tolerance (KubeArmor CRD
absent is a no-op ONLY under the flag; a loud error otherwise), and the
foreign-KAP conflict sentinel — and today none of them is pinned by a direct
spec.

## Scope

Add unit specs (fake client, following the existing
`kubearmor_jproxy_apply_test.go` harness — `newJproxyTestClient` /
`fake.NewClientBuilder`) to `internal/engine` pinning:

1. **cleanupModelProxyKapt** (0% → all branches):
   - KAP absent (NotFound) → no error, no delete.
   - Get returns a no-match error (CRD absent) + `AllowUnenforced=true` →
     tolerated, nil.
   - no-match + `AllowUnenforced=false` → error (loud).
   - other Get error → wrapped error.
   - KAP exists but is NOT controlled by the Loop → left alone (I2), nil.
   - KAP controlled by the Loop → deleted; Delete error (non-NotFound) →
     wrapped error; Delete NotFound → tolerated.
2. **cleanupStaleToolKapt** (11.8%): a stale tool KAP (listed by
   `listToolKaptNames`, not in the expected map): controlled → deleted;
   foreign → left alone; Get NotFound → skipped; Get no-match +
   AllowUnenforced → skipped.
3. **cleanupEgressProxyKapt / cleanupJudgeProxyKapt**: the missing branches
   (foreign-left-alone, Get/Delete error wrapping, no-match tolerance) —
   whichever are not already covered.
4. **createOrUpdateKapt** (68.2%):
   - Get no-match (CRD absent): `AllowUnenforced=true` → nil no-op;
     `false` → loud error naming the missing CRD.
   - existing foreign object → `ErrForeignKapt` sentinel (the
     KubeArmorPolicyConflict path).
   - create path sets the controller reference (owner ref on a fresh KAP).
5. **BPFNodeAffinity / KaptSpecHash** (0%): small table specs — the
   BPF-LSM node-affinity shape (required nodeSelectorTerms with the
   `io.kubearmor.bpf-lsm` label) and the spec-hash wrapper (same spec in →
   same hash; changed spec → different hash).

## Out of scope

Any behaviour change (test-only); the `Apply` orchestration beyond what the
branch specs need; envtest or kind.

## Acceptance criteria

- **AC1** — New specs as above, in `internal/engine`, using the existing
  fake-client harness. No production code changed (`git diff` is
  test-files only).
- **AC2** — `go test ./internal/engine` green. Paste the BEFORE→AFTER
  per-function coverage for the seven named functions (`go tool cover -func`
  on a `-coverprofile` run) in the PR.
- **AC3** — Mutation (scratch worktree, exact diff + exact focus command +
  output): make `cleanupModelProxyKapt` delete a KAP it does NOT control
  (remove the `IsControlledBy` guard); the foreign-left-alone spec FAILs.
  A second mutation is welcome (e.g. `createOrUpdateKapt` treats a Get
  no-match as a silent no-op without `AllowUnenforced`) with the spec that
  catches it.
- **AC4** — `make lint` green; no new dependencies.
