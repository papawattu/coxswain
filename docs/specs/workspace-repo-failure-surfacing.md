# Spec: name the workspace.repo host in the clone/verify/delivery failure surfaces

**Status:** accepted: T-50, #626, `f758f71`, released in v0.3.10.
Originally proposed (product-owner, 2026-12-09; amended same day to add the
verify path, per orchestrator mail `2e5b4cb590` — the human's ask)
**Origin:** the #562/T-47 out-of-scope ruling — the `workspace.repo` CEL rule
permits unresolvable `.svc` short names, so a Loop with such a URL fails with
"Could not resolve host"; the audit side (the per-Loop DNS forwarder recording
the NXDOMAIN chain) landed in T-47 (`1f2fe04`). The remaining gap is the
Loop-level failure surface. Queue mail `f488f67196`.

## Problem

When the `spec.workspace.repo` host does not resolve (misspelt service name,
deleted service, an unresolvable `.svc` short name), the Jobs that talk to it
fail terminally, and the Loop-level surfaces carry a generic message:

- First clone (`internal/controller/loop_clone_job.go:319`):
  `WorkspaceCloneFailed=True`, reason `CloneFailed`, plus a Warning Event:
  "the clone Job <n> failed (the git clone did not complete within its
  retries); the sandbox is held Suspended; delete the clone Job to re-run the
  clone"
- Verify, pre-check failure (`internal/controller/loop_verify_job.go:2895-2896`,
  the `failedCheck == ""` branch): "the verify Job failed before the
  acceptance checks ran (no check init terminated; the Job condition is
  Failed) — the verify infrastructure failed, not the agent's work". The
  verify Job's **trusted clone-base init fetches `baseCommit` from origin**
  (`loop_verify_job.go:1385-1390`, the only container that touches
  credentials), so a repo DNS failure lands exactly in this branch; after the
  I65 retry bound it exhausts into `Failed` / reason `VerifyInfraFailed`:
  "verify infrastructure failed after <n> attempts (<msg>)" — the host is
  never named.
- Delivery (`internal/controller/loop_deliver_job.go:936-939`):
  `Delivered=False`, reason `DeliveryFailed`: "deliver Job <n> failed (no
  retry: one Job per verifiedCommit; re-run delivery with the
  coxswain.io/redeliver annotation — I52)"

None of them names the host the operation targeted, and none points at where
the outcome is observable. The user who typed the URL must find the Job, dump
the pod log, and read the git error to learn the URL does not resolve.

## Users

The operator who created the Loop — typically someone new, who typed a wrong
service name. The surfaces are the Loop conditions and the `CloneFailed` /
verify-infra Warning Events (the `kubectl cox describe`-class surface).

## Scope

1. **First clone** (the git-clone-did-not-complete branch,
   `loop_clone_job.go:319`): the message names the `spec.workspace.repo` host
   and points at the evidence: the clone Job's pod log (the git error) and
   the per-Loop DNS forwarder's audit record (the resolution outcome / rcode
   for that host).
2. **Verify pre-check failure** (the `failedCheck == ""` branch,
   `loop_verify_job.go:2895-2896`): the message names the host and points at
   the verify Job's pod log (the clone-base init's git error) and the same
   audit record. The per-attempt Warning Event carries it, and the
   `VerifyInfraFailed` exhaustion condition inherits it via the embedded
   message (`loop_verify_job.go:3059-3060`; the exhaustion Warning
   Event at `:3068` carries the same msg).
3. **Delivery** (`loop_deliver_job.go:936-939`): the message names the host
   and points at the delivery Job's pod log and the same audit record; the I52
   redeliver guidance is retained.
4. **No cause claim.** A git failure with the host already resolved (auth,
   TLS, wrong path) is terminal in the same shape. The message names the host
   as the *target* of the failed operation and points at the evidence; it must
   not assert "could not be resolved" / "unresolvable".
5. **No repo, no host.** When `spec.workspace.repo == ""` the messages keep
   their current generic text (there is no host to name).
6. **The audit pointer never dangles.** The forwarder is unconditional on every
   operator build since T-47 (`--dns-forwarder-image` empty = the operator
   image; `cmd/loop_reconciler.go:83-88`). The resolution outcome itself lives
   in the audit record (the forwarder exposes only logs, no query API), so the
   message points at the record rather than embedding the rcode.
7. **F84 stability preserved.** Each message is stable for a given shape (no
   counters, no ages); the repo host is spec-stable, so embedding it is safe.
   The transition-only Event guards are unchanged.
8. **Remediation stays in the messages.** Delete the clone Job to re-run the
   clone; if the URL itself is wrong, fix `spec.workspace.repo` — the field is
   mutable and the clone Job's spec stamp includes the repo
   (`loop_clone_job.go:173`), so the correction re-stamps.
9. **No API change.** No new condition type, no new field, no CRD diff, no new
   `kubebuilder:rbac` marker, no pod-script change, no new Event plumbing
   (the existing clone / verify-infra Events carry the new wording for free;
   delivery stays condition-only).

## Out of scope (ruled)

- **Admission tightening** (a CEL shape/FQDN mandate on `workspace.repo`):
  it would reject working configurations that resolve via the `ndots:1`
  search list, and CEL cannot test resolvability at admission time. The
  existing rule (`loop_types.go:2156`: plain `http://` restricted to
  in-cluster hosts) is unchanged.
- **The other verify infra branches** (eviction,
  `loop_verify_job.go:2877-2879`; deadline, `:2888-2894`; a named failed
  check): their causes are already specifically named (the pod's own eviction
  message; the Job's own deadline value), and a failed *check* is the agent's
  work, not an infra failure — the host is not their target.
- **The audit side**: T-47 already records every query — including the
  NXDOMAIN chain — per Loop.
- **The second clone call site** (`loop_clone_job.go:332`, pod gone after
  success with `baseCommit` never recorded): a different failure class
  (evidence loss), not repo-targeted; its message is unchanged.

## Acceptance criteria

1. **Clone message names host + evidence pointers.** Envtest spec: a Loop
   with `spec.workspace.repo` set to a CEL-legal in-cluster URL (`http://` +
   a host ending in `.svc` or `.svc.cluster.local`, per
   `loop_types.go:2156`); drive the clone Job to terminal failure (JobFailed
   condition true). Assert the `WorkspaceCloneFailed` condition message
   contains the host string and both pointers (the clone Job's pod log — the
   git error; the DNS forwarder's audit record — the resolution outcome).
   Assert the transition `CloneFailed` Warning Event carries the same
   message.
2. **Verify pre-check message names host + pointer; `VerifyInfraFailed`
   inherits it.** Envtest spec: the verify Job fails before any check init
   terminates (JobFailed, `failedCheck == ""`); assert the per-attempt
   Warning Event message contains the host and the pod-log/audit pointers.
   Same-Loop re-reconcile the failure past the I65 retry bound
   (`status.verify.infraAttempts` beyond `verifyInfraRetries`); assert the
   terminal `Failed` condition, reason `VerifyInfraFailed`, carries a message
   that contains the host (the embedded pre-check message).
3. **Delivery message names host + evidence pointer.** Envtest spec: a Loop
   with delivery mode `PullRequest`; the delivery Job at `status.Failed > 0`.
   Assert the `Delivered=False`/`DeliveryFailed` condition message contains
   the host and the delivery Job's pod-log pointer, and retains the I52
   `coxswain.io/redeliver` annotation guidance.
4. **No repo, no host.** With `spec.workspace.repo == ""`, the three messages
   are byte-identical to the current text (assert against the recorded
   pre-change strings).
5. **F84 stability.** Re-reconcile the same failing clone Job (no change):
   the condition's `LastTransitionTime` is unchanged, exactly ONE
   `CloneFailed` Warning Event exists, and the message is byte-identical
   across reconciles (R16 I43 same-Loop re-reconcile shape).
6. **No cause claim.** The messages name the host as the target of the failed
   operation; they contain no "could not be resolved" / "unresolvable" claim
   (assert the absence of the pinned phrase).
7. **Scope discipline.** The `loop_clone_job.go:332` message, the verify
   eviction / deadline / named-check messages, and the deliver success-path
   termination-message validation are unchanged; `git diff` over `api/`,
   `config/crd/` and `dist/` is empty; no new `kubebuilder:rbac` marker; no
   Event is newly emitted on the delivery failure path.
8. **Green.** `make test`, `make lint` (CI toolchain), and
   `make manifests generate` a no-op (no CRD diff).
9. **Mutation claim (I92).** The PR records, with the exact diff, the exact
   focus command and its output, a mutation that removes the host from the
   clone message and FAILs AC1's spec (scratch worktree, recorded, deleted).
10. **Kind: not required.** A message-only controller change — no pod-script,
    shared-volume, or RBAC change; the enforcement surfaces (the condition +
    Event emission paths) are directly exercised by the envtest specs. The PR
    states the reason.
11. **Evidence (I76/I84/I92).** The PR quotes each pre-change message for the
    surfaces it changes; focus-run output in the PR; captures open with a
    `# sha:` header; no Secret data in any capture.

## Process

One branch, one PR (`slice/<id>-workspace-repo-failure-surfacing`), draft
early, CI green before ready. This spec file commits on the branch,
byte-identical to the amended text sent by the product owner; the
product-owner worktree copy is deleted immediately after the branch commits
it. This text supersedes the first send (`e99a82486c`), which omitted the
verify path on a state-check error: the verify Job's clone-base init *does*
fetch `baseCommit` from origin (`loop_verify_job.go:1385-1390`).
