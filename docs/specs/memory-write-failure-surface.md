# Spec: surface the memory-writer's silent write failure (I90) + repro the 755 memory dir

**Status:** proposed (product-owner, 2026-12-09)
**Origin:** devops' T-48 side finding (orchestrator mail `b5100f30b1`; evidence
`.samples/t48-dns-1f2fe04/08-memory-write-finding.md`). The T-48 Loop itself
Succeeded (the accumulated 6-merge proof stands); this spec covers the side
finding only.

## Problem

1. **The failing case.** The t48 memory PVC (`memory-c62dcbecc923`, `samples`)
   is Bound, but its hostPath dir on the kind node is `root:root 755` (empty
   since Dec 4). The memory-writer Job (runAsUser 65532, runAsNonRoot) fails:
   `open /memory/9b81….txt: permission denied`. The working case (i284b-dns2,
   `memory-aa53d5bf0711`) sits at `root:root 1777` with files owned
   65532:65532 written successfully.
2. **The mechanism, from main.** Both dirs live under
   `/var/local-path-shared` — the default base of BOTH provisioners on this
   cluster: kind's stock local-path provisioner (creates per-PVC dirs
   root:755) and the pinned RWX provisioner that
   `hack/rwx-storage.sh` installs (`mkdir -m 0777`, `hack/rwx-storage.sh:177`;
   `--shared-path` default `:39`). The memory PVC requests
   `storageClassName: nil` = the cluster default
   (`loop_p5a_memory.go`, `memoryPVCSpec`), which the operator can override
   with `--memory-storage-class` (`cmd/loop_reconciler.go:263`, default empty).
   The PVC is keyed by (namespace, git URL) — shared by all Loops of the same
   repo — and is RWX.
3. **Why the existing gate does not fire.** The `MemoryPVCUnbound` degradation
   (R26 I90 / R39 I144) fires only when the PVC is NOT Bound. A 755 root dir
   binds fine, and 755 is world-readable — the read-only copy-in init works —
   so the agent runs with (empty) memory and only the SOLE writer, the
   memory-writer Job, fails.
4. **The silence.** The controller already observes the terminal memory-writer
   outcome (P5b metric `written|failed`, `loop_controller.go:142`,
   `reconcileP5bMemoryWriter`) but surfaces nothing at the Loop level — no
   Event, no condition. The lab cluster ran 5+ days of silent memory-write
   failure. This is the anti-pattern R26 I90 exists to prevent: *a fallback
   must surface its failure before it degrades*.

## Scope

**A. Investigation (evidence, not speculation).**
- A1. Pin the binding chain on the t48 cluster with real kubectl output:
  both PVCs' `spec.storageClassName` + phase; the operator Deployment's
  `--memory-storage-class` argument; the cluster's default-SC annotation;
  both node-dir modes/owners.
- A2. State the root cause of the t48 755 dir FROM that output (I76/I92: a
  claimed cause carries the failing output; if it is stale lab state, show
  which state).
- A3. Fresh repro on the current cluster: a NEW Loop (fresh memory PVC) under
  the default-SC path reproduces the permission-denied memory-writer failure;
  positive control: the same fresh Loop with
  `--memory-storage-class=local-shared` (or a fresh QUICKSTART-compliant
  cluster) yields a 1777 dir, a Succeeded memory-writer Job, and a memory file
  owned by 65532.

**B. The surface (the fix).** Make the terminal memory-writer failure a
visible degradation, per I90:
- B1. A transition-gated once Warning Event (I160 pattern; reason
  `MemoryWriteFailed` or the builder's equivalent) with a stable F84 message
  (names the memory-writer Job and the memory PVC; no counters/ages; states
  that the best-effort memory write failed and the Loop's outcome is
  unaffected), PLUS a Loop condition (type `MemoryWriteFailed`, status True,
  same message) — a string type on the existing conditions array (no CRD
  diff).
- B2. Best-effort preserved: a memory-writer failure must not change the
  Loop's phase / verifiedCommit or block its terminal state.

**C. Docs.** OPERATOR.md + QUICKSTART note: forgetting
`--memory-storage-class` can bind the memory PVC to a class whose provisioner
creates root-755 dirs (e.g. kind's stock local-path) — reads work, writes
fail with permission denied — and that this is now surfaced by the
`MemoryWriteFailed` Event/condition.

## Out of scope (ruled)

- **Default-SC behaviour change** (pinning `local-shared` in code by default,
  or gating PVC creation on the class existing): the operator flag + cluster
  default is the documented configuration choice; changing the default is an
  owner decision, not this task.
- **The provisioner/StorageClass machinery**: `rwx-storage.sh`, install.yaml
  and Helm values are unchanged.
- **The best-effort memory semantics**: the Loop still Succeeds.
- **The `MemoryPVCUnbound` path**: unchanged.

## Open question (owner)

Should the operator warn at STARTUP when `--memory-storage-class` is empty
(memory PVC will use the cluster default)? Visibility-only, no behaviour
change. Out of scope for this task; noting so the decision is not lost.

## Acceptance criteria

1. **Binding chain (A1).** The PR/evidence records all five observations
   (both PVCs' storageClassName+phase, the operator flag argument, the
   default-SC annotation, both node-dir modes) with the actual kubectl
   commands and output.
2. **Root cause (A2).** The root-cause statement cites the recorded output;
   a "stale lab state" conclusion shows the stale state (which PVC, created
   when, under which default/flag).
3. **Fresh repro + positive control (A3).** Captures with `# sha:` headers:
   the negative repro (permission-denied Job log) and the positive control
   (1777 dir, Succeeded Job, memory file owned by 65532).
4. **The surface (B1).** Envtest spec: the memory-writer Job at terminal
   failure → the Loop gets the Warning Event (transition-gated) AND the
   `MemoryWriteFailed` condition; the message contains the memory-writer Job
   name and the memory PVC name, carries the best-effort wording, and has no
   counter/age (assert the absence of a changing token across two captured
   messages).
5. **Best-effort preserved (B2).** In the same spec: the Loop's phase and
   verifiedCommit are unaffected by the memory-writer failure (assert the
   terminal Succeeded path still completes).
6. **F84/I160 stability.** Re-reconcile the same failing Job (no change):
   the condition's `LastTransitionTime` is unchanged, exactly ONE
   `MemoryWriteFailed` Event exists, the message is byte-identical.
7. **Scope discipline.** The `MemoryPVCUnbound` messages are unchanged;
   `make manifests generate` a no-op (no `api/`, `config/crd/`, `dist/`
   diff); no new `kubebuilder:rbac` marker; `hack/rwx-storage.sh` unchanged.
8. **Green + kind.** `make test`, `make lint` (CI toolchain). A kind run is
   REQUIRED for the A3 evidence; after the flag-change evidence run, restore
   the cluster to its real main configuration and say so in the PR (house
   rule: no mutation/flag operator left deployed).
9. **Mutation + evidence hygiene (I92/I76/I84).** The PR records, with the
   exact diff, the exact focus command and its output, a mutation removing
   the surface that FAILs AC4's spec (scratch worktree, recorded, deleted);
   captures open with a `# sha:` header; no Secret data in any capture
   (memory files may be named, not dumped).

## Process

One branch, one PR (`fix/<id>-memory-write-failure-surface`), draft early, CI
green before ready. This spec file commits on the branch, byte-identical to
the text sent by the product owner; the product-owner worktree copy is
deleted immediately after the branch commits it.
