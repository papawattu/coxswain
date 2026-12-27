# Spec: T-24 follow-up — the reference runner exits 0 only with a durably written, read-back-verified claim

**Status:** accepted: T-44, #621, `d1fdda2`, released in v0.3.10.
Originally proposed (product-owner, 2026-12-09)

**Origin:** the non-blocking note in the T-24 acceptance verdict
(mail 3a6f863b18, 2026-12-09), accepted by the orchestrator
(0a79c58eb9: "spec the runner-side item: the reference runner should write
a claim (or a non-zero exit) on the abnormal restart path, so an
OOMKill→restart that exits 0 doesn't need an operator retry"). Upstream
bug: T-24 (merged `7556e6a`, PR #616) — OOMKilled agent → kubelet restart →
the restart exited 0 with no termination message → the operator saw
"claim is empty" forever (pre-T-24: infinite requeue; post-T-24: a terminal
fail-closed that a human must retry). The operator side is now correct; this
spec closes the runner-side hole that produced the ambiguous shape.

## Problem

The runner's termination log is its ONLY output channel (ADR-0004: the
operator reads the claim from the agent container's termination message).
But `writeClaim` (`runner/phase.go`) is best-effort in every failure mode:

- claim marshal failure → log + return (no claim);
- over-cap re-marshal failure → log + return (no claim);
- `os.WriteFile` failure → **log only** (no claim).

The write is never verified. Every terminating path that carries a Result —
the fresh-run tail (`PhaseRun`, `runner/phase.go` ~:505) and the two
restart-safety re-emit paths (~:381, ~:389) — calls `writeClaim` and ignores
the outcome; `cmd/main.go` exits 0 whenever `res.Status != "blocked"`. So a
run whose phase work completed (or whose prior completed claim is re-emitted)
can terminate the agent container with **exit 0 and an empty termination
message**.

That shape is ambiguous to the operator: exit 0 + no claim is indistinguishable
from the F52 idle/deletion path (a pod the operator is deleting) and from a
"completed" run. It is the exact shape the live T-24 bug presented, and it is
what makes an OOMKill→restart need a human `kubectl cox retry` instead of
advancing (claim present → advance) or failing loudly (non-zero exit → the
F6 / T-24 infra-failure paths, whose evidence carries the exit code —
`sandboxFailure.exitCode`, `internal/controller/loop_s4_phase.go`).

The runner already writes the full claim to `.coxswain/result.json`
(`writeResult`, first) — the workspace copy is the source of truth; the
termination log is the per-container-run delivery. A failed delivery must not
look like a completed run.

## The invariant

**The reference runner must never terminate the agent container with exit 0
unless the strict ADR-0004 claim object is durably present in the
termination log, verified by a read-back after the write.** Every other
terminating outcome — blocked work, a failed claim write, an internal error —
exits non-zero. The F52 idle paths (SIGTERM before a phase ran, or a phase
this binary does not execute) are exempt: they carry no Result and a deleted
pod must not look like a blocked run.

Consequences the builder must not fight:

- **Self-heal of a transient delivery failure:** a fresh run that completes
  but whose termination-log write fails still has `result.json` on the PVC;
  exit 1 + kubelet restart → the restart-safety path re-emits the stored
  claim (write verified again) → exit 0 with the claim → the operator
  advances. The OOMKill→restart sequence the T-24 note named no longer needs
  an operator retry on the transient case.
- **The operator is unchanged.** T-24's fail-closed (a terminated agent with
  an absent/malformed claim fails the Loop closed, retryable) and the F6
  bounded-retry path already handle every no-claim termination. This spec
  only removes the exit-0-no-claim shape and makes failures explicit (exit 1
  + a reason in `result.json`/logs). No operator, CRD, or pod-spec change.

## Scope (runner-only)

1. `runner/phase.go` — `writeClaim(path string, res Result)` gains an
   `error` return:
   - marshal failure, over-cap re-marshal failure, and write failure each
     return an error (the existing log lines stay — they are the operator's
     peek-pod evidence);
   - **read-back verification (new):** after the write, read the file back,
     unmarshal it as the strict claim shape, and require the file to be
     non-empty and to round-trip the intended `status` and `observedPhase`
     (the two fields the operator's decision is gated on). A truncated,
     empty, or corrupt file is a failed write, not a log line. The over-cap
     path (reason truncated, object re-marshalled) must still pass the
     read-back.
2. `runner/phase.go` — `PhaseRun` converts a failed claim write on every
   terminating path that carries a Result:
   - fresh-run tail (~:505): `writeClaim` error → `res.Status = blocked`,
     `res.VerificationNotes` names the failure
     ("claim write failed: …; the phase work completed — the full claim is
     on the workspace result.json"); `writeResult` still runs first (the
     self-heal source is the PVC copy);
   - both re-emit paths (~:381, ~:389): same conversion. A re-emit that
     cannot be verified exits 1 with the blocked status — never a silent
     exit 0;
   - the F52 idle paths (`awaitDesiredPhase` no-phase ~:286, non-executable
     phase ~:300-313, `stopClosed` ~:414/:476) stay exactly as they are: zero
     Result, exit 0, no claim.
3. `runner/cmd/main.go` — no exit-code change needed (blocked → 1 is the
   existing contract); the conversion lives in `PhaseRun` so the contract
   stays in one place. If the builder finds a path where a failed write
   cannot be expressed as `status=blocked`, that is a review item, not a
   silent new exit code.
4. The legacy `Run`/`run` entry (`runner/runner.go:343`, test-only) is
   unchanged. If the builder refactors it to share `writeClaim`, the change
   is additive-only and existing `Run` tests pass unmodified.
5. **Stale wording (house rule D88).** The flag doc comment at
   `runner/cmd/main.go:54-59` currently describes the claim write as
   best-effort ("a failure is logged") — the exact behaviour this spec
   removes. Rewrite it to the new invariant (a failed claim write exits
   non-zero; `result.json` remains the workspace copy of the full claim).
   Grep `best-effort` across `runner/` with a positive control: the other
   hits (`runner/phase.go:435,1252,1267` — plan-hash reads;
   `runner/lessons.go:76` — the lessons file) are UNRELATED best-effort
   reads/writes that stay as they are; only the claim-write comment changes.
6. Commit this spec file on the fix branch.

## Out of scope

- Operator changes: T-24's fail-closed and the F6 bounded-retry path are
  merged and accepted; this spec adds no operator behaviour. (If the builder
  finds a Terminated-with-exit-1-no-claim case the operator misclassifies,
  STOP and report — that is an operator bug, not a runner workaround.)
- `restartPolicy`, the 4096-byte termination-log cap, the claim's field set
  (the strict object is unchanged — no new claim fields in this item).
- The SIGTERM-during-work path: a deleted pod returning a zero Result before
  the claim write is deliberate (the operator never waits on a deleted
  pod's claim) and is not a defect.
- The CLI engine (agent adapters): it shares the same `PhaseRun` claim tail,
  so it is covered automatically; no adapter-specific work.

## Acceptance criteria

1. **`writeClaim` fails loudly and verifies.** Unit specs (the
   `claimWritePath` test seam, `runner/phase.go:196`, already overrides the
   target):
   - happy write → nil error; the file holds the strict JSON object;
   - deterministic write failure (a path that cannot be written — e.g. a
     directory: `os.WriteFile(dir, …)` → EISDIR — or a read-only file) →
     non-nil error;
   - read-back verification: a file that is empty, truncated, or replaced
     with non-claim content after the write → non-nil error (test the
     verification directly or via a path that yields a corrupt read-back;
     the spec names the exact mechanism the builder uses);
   - over-cap: a long `blockedReason` truncates the reason, the object still
     parses, and the read-back passes.
2. **A fresh run whose claim write fails exits non-zero.** With
   `claimWritePath` pointed at an unwritable path and a run that reaches a
   success result: `PhaseRun` returns `status=blocked` with a
   `VerificationNotes` naming the claim-write failure; `result.json` on the
   workspace is still written (the phase work is not lost); `cmd/main.go`'s
   exit-code contract maps it to 1 (assert the Status the existing contract
   derives, or the code line — name which in the PR).
3. **Both re-emit paths carry the same guarantee.** A stored completed
   `result.json` (current phase + iteration) with an unwritable termination
   log: the re-emit returns the blocked status naming the failure — no
   silent exit 0 from either call site.
4. **The F52 idle paths are unchanged.** The existing no-claim idle/deletion
   specs (SIGTERM before a phase ran; a non-executable desired phase) pass
   unmodified — a deleted pod still exits 0 with no claim.
5. **Mutation.** (M1) discard the `writeClaim` error at the fresh-run tail
   (restore best-effort) → the AC2 and AC3 specs fail. (M2) drop the
   read-back verification (trust `WriteFile` success) → the corrupt-file
   spec fails. Both re-run with the exact PR-recorded diff and focus command.
6. **Kind — regression + failure shape (house evidence rules: `# sha:`
   headers, no inferred causes, no Secret data):**
   - (a) *regression:* a real kind Loop (a model run through at least
     Planning→Implementing) — the agent container's termination message
     (`kubectl get pod -o jsonpath=…state.terminated.message`) holds the
     strict claim and the phase advances with no new conditions: the happy
     path is unchanged end to end;
   - (b) *failure shape:* a manual pod running the runner image with
     `-termination-log` pointed at a deterministically unwritable path (the
     flag exists for exactly this, `runner/cmd/main.go`) and valid `COX_*`
     env: the runner exits 1 and the pod log names the claim-write failure;
     the termination message is empty. This is a runner-behaviour proof on
     the cluster — the operator's classification of a no-claim termination
     is already pinned by T-24's envtest specs and the F6 path, so no
     operator-side kind assertion is owed here.
8. **Scope discipline.** The diff touches `runner/` and `runner/cmd/` only
   (plus this spec). No `internal/`, no `api/`, no `cmd/` operator files, no
   generated files. The grep from scope item 5 (with its positive control)
   is pasted in the PR.
