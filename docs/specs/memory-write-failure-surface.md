# Spec: root-cause the memory-writer permission-denied (755 vs 1777 memory dir)

**Status:** accepted: T-51, #627, `061b94f`, released in v0.3.10.
Originally proposed (product-owner, 2026-12-09; amended same day — Part B of the
first draft (spec `c5edcf0f65`) dropped, see below).
**Origin:** devops' T-48 side finding (orchestrator mails `b5100f30b1`,
`29180a48c2`; evidence `.samples/t48-dns-1f2fe04/` files 05 and 08).

## Correction to the first draft (supersedes spec `c5edcf0f65`)

The first draft's Part B — "add a `MemoryWriteFailed` Event + condition per
I90" — is **dropped: that surface already exists at `1f2fe04`**.
`internal/controller/loop_memory_writer_job.go:129`
(`memoryWriteFailedReason = "MemoryWriteFailed"`) emits the Warning Event and
the condition, with an F73 envtest spec
(`loop_f73_memory_writer_decision_envtest_test.go:55`: "decides
MemoryWriteFailed from a Failed/DeadlineExceeded Job while its pod is still
Running, and emits ONE Warning Event"). The T-48 run itself proves it fires:
`.samples/t48-dns-1f2fe04/05-events.txt` line 15 —
`60s Warning MemoryWriteFailed loop/t48-accum memory write failed: the
memory-writer Job's pod failed (t48-accum-memory-write-1)`. The product-owner
state check that claimed "the controller surfaces nothing" was wrong (it found
the P5b metric and missed the Event/condition). The message is stable and names
the Job; diagnosis details live in the Job's log — the same pattern as
`VerifyInfraFailed`. No message change is required.

## Problem (what remains)

1. **The failure.** The t48 memory-writer Job (runAsUser 65532, runAsNonRoot)
   fails: `open /memory/9b81….txt: permission denied` (evidence 08). Its PVC
   (`memory-c62dcbecc923`, `samples`) is Bound, but its hostPath dir on the
   kind node is `root:root 755` (empty since Dec 4). A working Loop's memory
   dir (i284b-dns2, `memory-aa53d5bf0711`) is `root:root 1777` with files
   owned 65532:65532.
2. **The mechanism, from main.** Both dirs sit under
   `/var/local-path-shared` — the default base of BOTH provisioners on the
   cluster: kind's stock local-path provisioner (per-PVC dirs root:755) and
   the pinned RWX provisioner installed by `hack/rwx-storage.sh`
   (`mkdir -m 0777`, `:177`; `--shared-path` default `:39`). The memory PVC
   requests `storageClassName: nil` = the cluster default
   (`loop_p5a_memory.go`, `memoryPVCSpec`), overridable per operator via
   `--memory-storage-class` (`cmd/loop_reconciler.go:263`, default empty). The
   PVC is keyed by (namespace, git URL) — shared by all Loops of the same
   repo.
3. **The gap.** The 755 root dir BOUNDS and is world-readable, so the
   `MemoryPVCUnbound` gate (fires only when NOT Bound) never fires and the
   read-only copy-in works — only the sole writer fails. The failure now
   surfaces (above), but the ROOT CAUSE is not demonstrated: which class each
   PVC actually bound to, and why the t48 PVC's dir is 755 while the
   i284b PVC's is 1777. The docs say "point the operator at the class"
   (QUICKSTART, RWX memory step) without stating the consequence of
   forgetting it.

## Scope

**A. Investigation (evidence, not speculation).**
- A1. Pin the binding chain on the t48 cluster with real kubectl output:
  both PVCs' `spec.storageClassName` + phase; the operator Deployment's
  `--memory-storage-class` argument; the cluster's default-SC annotation;
  both node-dir modes/owners.
- A2. State the root cause of the t48 755 dir FROM that output (I76/I92: a
  claimed cause carries the output; if it is stale lab state, show which
  state — note the T-48 run already reproduced the failure on the REUSED
  Dec-4 PVC, so the fresh repro below must show a brand-new PVC fails the
  same way).
- A3. Fresh repro + positive control: a NEW Loop (fresh memory PVC) under the
  default-SC path reproduces the permission-denied failure; with
  `--memory-storage-class=local-shared` (or a fresh QUICKSTART-compliant
  cluster) a fresh Loop yields a 1777 dir, a Succeeded memory-writer Job, and
  a memory file owned by 65532.

**B. Docs.** OPERATOR.md + QUICKSTART note: forgetting
`--memory-storage-class` can bind the memory PVC to a class whose provisioner
creates root-755 dirs (e.g. kind's stock local-path) — reads work, writes
fail with permission denied — surfaced by the existing `MemoryWriteFailed`
Event/condition; remediation: set the flag (or the cluster default) to a
class that gives non-root-writable dirs and rebind (delete the Loop/PVC).

## Out of scope (ruled)

- **Any controller change.** The `MemoryWriteFailed` surface is accepted as
  adequate (stable message, names the Job; details in the Job log — the
  `VerifyInfraFailed` pattern). No message edits.
- **Default-SC behaviour change** (pinning `local-shared` in code by default,
  or gating PVC creation on the class existing): the operator flag + cluster
  default is the documented configuration choice; changing the default is an
  owner decision.
- **The provisioner/StorageClass machinery**: `rwx-storage.sh`, install.yaml
  and Helm values unchanged.
- **The `MemoryPVCUnbound` path**: unchanged.

## Acceptance criteria

1. **Binding chain (A1).** The PR/evidence records all five observations with
   the actual kubectl commands and output.
2. **Root cause (A2).** The root-cause statement cites the recorded output; a
   "stale lab state" conclusion shows the stale state (which PVC, created
   when, under which default/flag).
3. **Fresh repro + positive control (A3).** Captures with `# sha:` headers:
   the negative repro (a FRESH memory PVC — name it, show its age — failing
   with permission denied in the memory-writer Job log) and the positive
   control (1777 dir, Succeeded Job, memory file owned by 65532).
4. **No controller change.** No `internal/`, `api/`, `cmd/` diff; the
   `MemoryWriteFailed` messages at
   `loop_memory_writer_job.go:129`-era lines are byte-identical.
5. **Docs (B).** The note lands in both docs, naming the flag, the 755
   consequence, the `MemoryWriteFailed` surface, and the rebind remediation.
6. **Kind run.** A kind run is REQUIRED for the A3 evidence; after the
   flag-change evidence run, restore the cluster to its real main
   configuration and say so in the PR (house rule: no flag operator left
   deployed).
7. **Evidence hygiene (I76/I84/I92).** Captures open with a `# sha:` header;
   no Secret data; memory files may be named, not dumped.

## Process

One branch, one PR, draft early, CI green before ready. This spec file commits
on the branch, byte-identical to the text sent by the product owner; the
product-owner worktree copy is deleted immediately after the branch commits
it.
