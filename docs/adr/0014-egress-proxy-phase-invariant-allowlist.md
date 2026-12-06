# ADR-0014: Egress proxy allowlist is phase-invariant; deliver Job retries
# the proxy

**Status:** accepted (2026-12-06, product-owner — option (a): part 1 +
part 2 in the same T-21 PR; the egress-timing delta is recorded in
`OPERATOR.md`, as part 1's decision requires). Committed by the first T-21
builder PR (the T-1 spec-file / ADR-0012 pattern) — left uncommitted in
the shared tree on purpose; do not commit from the shared tree.

**Sequencing:** touches `internal/controller/loop_controller.go` +
`internal/controller/loop_deliver_job.go` — disjoint from T-19 and T-20
(both `loop_verify_job.go`-centred). Cleared to start immediately
(builder-2).

## Context

T-21 (human-filed, T-18 homelab run): the deliver Job started while the
Loop's egress proxy was being recreated. `clone-base` (init #1) dialed the
proxy and died on connection refused (one 12ms attempt, exit 128, Job
`backoffLimit=0`). Timeline:

```
11:32:14  verify Job Succeeded (phase -> Succeeded)
11:32:28  deliver Job created
11:32:29.349  operator deleted the egress proxy pod ("spec drift detected,
              deleting for recreation")
11:32:30  deliver pod's fence-wait init passed (netpol applied; the OLD
          proxy was Ready)
11:32:44  clone-base: connection refused via the proxy (14.9s after the
          delete) -> Job failed
```

Root-cause chain (verified in code, operator v0.3.9):

1. The proxy pod is recreated when its **pod-spec hash** drifts
   (`egressProxyPodSpecHash`, `loop_controller.go:4390`; delete+recreate at
   `:4669-4680`). The spec carries the SNI allowlist as
   `EGRESS_POLICY_JSON`.
2. The allowlist (`egressProxyAllows`, `loop_controller.go:4556`) =
   AgentPolicy network allows + workspace-init host + **verify host**
   (`verifyProxyHost`, phase-independent) + **deliver hosts**
   (`deliverEgressProxyHosts` → `deliverNeedsProxyHosts` →
   `deliveryExpected` = `deliveryPhaseActive && deliveryEnabled`,
   `loop_deliver_job.go:708`/`:745`).
3. `deliveryPhaseActive` is true only in Succeeded (or the P5f
   Verifying+Delivering hold). So for a PullRequest-delivery Loop on an
   external repo, the allowlist **gains** `github.com:443` +
   `api.github.com:443` exactly when the phase flips to Succeeded —
   `EGRESS_POLICY_JSON` changes → spec-hash drift → **the operator deletes
   the proxy at the one moment the deliver Job needs it**. The
   fence-wait (D38) passed because the *old* proxy was still Ready when
   the gate was evaluated; nothing holds the proxy up for the Job that
   just started.

The same churn fires for any real spec change mid-delivery (T-18's first
Loop: a `policyRefs` patch recreated the proxy).

**Question posed by the owner: is the egress proxy supposed to be
recreated on a phase change at all?** Answer: **no.** A phase change is
not a spec change. The spec-hash handler exists to apply real changes to
the proxy's configuration (policy refs, placement flags, image);
deterministically deleting it at the verify→succeeded transition is a
side effect of a phase-dependent allowlist term.

## Decision

### 1. The allowlist is a function of Loop configuration, not phase

`egressProxyAllows` includes the deliver hosts whenever delivery is
**configured** — `spec.delivery.mode == PullRequest` + an external repo
host (`repoPeer == nil`) — from the proxy's first creation, adding
`api.github.com:443` for a GitHub-provider repo. Phase terms
(`deliveryPhaseActive`/`deliveryExpected`) are dropped **only from the
allowlist computation**; `deliveryExpected` keeps its phase term for
everything it actually gates (deliver Job creation, the P5f hold, the
suspend-refusal flag) — unchanged.

This mirrors the existing treatment of the **verify** host (D61: "the
host is in the allowlist whenever verify needs the proxy" —
phase-independent from Loop creation). The allowlist then depends only on
`(spec.delivery, spec.workspace.repo, policyRefs)` — all immutable during
a run, or a real spec change when edited (which justifies recreation, and
see part 2).

**Security delta (explicit, D88):** the agent sandbox can then CONNECT to
the provider API host (e.g. `api.github.com:443`) through the egress
proxy during implement/verify. The delta is one trust domain the design
already accepts: D61 already puts the **repo host** in the shared
allowlist from implement onward, so the agent can already CONNECT to
`github.com:443` via the proxy. The provider API is the same operator,
and the delivery **credential** stays out of the sandbox (mounted only in
the deliver Job pod, `deliverCredItems`) — the agent's API access is the
unauthenticated public surface, the same exposure class as its existing
repo-host reachability. Recorded in `OPERATOR.md` next to the egress
proxy's allowlist description. **Fallback if the owner rejects the
delta:** ship part 2 only (retry); the proxy still churns per delivery
and the Job rides it out — works, but the deterministic churn remains.
The ADR records that choice if it is made.

**Rejected: rolling proxy update (new pod Ready, then delete old).**
During the overlap the OLD pod keeps serving with the OLD allowlist: a
policy *narrowing* (a removed allow) stays live until the old pod dies —
a stale-allow window. The current delete-first form is fail-closed
(nothing egresses while the proxy is down); its failure mode is
availability, which part 2 fixes. No change to the update semantics.

**Rejected: per-consumer allowlists in the proxy.** A proxy redesign
(source-pod-keyed SNI lists); the per-consumer NetworkPolicies already
decide which consumers can reach the proxy at all.

### 2. The deliver Job retries its proxy-dialed steps (bounded)

In `deliverCloneBaseContainer` (the `git fetch origin BASE`) and
`deliverPushContainer` (the `git push` and the provider API call), wrap
the network step in a bounded retry: on connection failure
(refused/reset — the proxy-down signature), retry up to **~120s total**
(e.g. 24 attempts × 5s backoff) before failing the Job with a clear
termination message: `egress proxy unavailable for 120s (proxy may be
restarting; check the operator log)`. This makes the deliver Job robust
to ANY proxy churn: a real `policyRefs` patch mid-delivery (the T-18
first-Loop case), an operator restart, a slow image pull on the
recreated pod — not just the phase-transition case that part 1 removes.

Retry safety:

- **fetch:** idempotent — the script wipes and re-inits the scratch `.git`
  on every run; a retried fetch re-runs the whole step.
- **push:** a retry after a mid-transfer reset re-sends the pack; after
  the retry loop the script **verifies the remote ref carries the pinned
  commit** (`git ls-remote` before reporting success) — a push that
  neither applied nor retried into success fails the Job, never reports
  delivered (D27: the deliver Job pushes only the verified commit; the
  same fail-closed posture). (If the existing push script already carries
  a remote-ref verification, the retry reuses it — the builder confirms
  and keeps it on the retry path.)
- **provider API:** the existing 422/"already exists" handling (branch
  already created) applies to retried calls; the builder confirms the
  existing handling and keeps it.
- **import-agent** is untouched (no network: it reads the agent PVC).

### Files

| Part | File(s) |
|---|---|
| Allowlist phase-invariance | `internal/controller/loop_controller.go` (`egressProxyAllows` `:4556`; new phase-independent predicate, e.g. `deliverAllowlistHosts`, reusing `deliverProviderForRepo` + `workspaceRepoHost`) |
| Deliver script retries | `internal/controller/loop_deliver_job.go` (`deliverCloneBaseContainer` `:1119`, `deliverPushContainer` `:1304`) |
| Tests | execution tests for the changed deliver scripts (stubbed `git`: refused×3→success; never-success → bounded failure with the message); envtest specs: allowlist-exact sets (the S6 `ConsistOf` specs updated: a PullRequest+external Loop's allowlist carries the api host **from implement**); **pod-stability spec: the verify→succeeded transition does not delete the egress proxy pod** (assert the pod's UID/annotation hash unchanged across the phase flip); admission unchanged (no new field) |
| ADR (this file) | committed by the first T-21 PR |
| Doc wording | D88 pass: any comment/doc asserting the deliver hosts join the allowlist "when delivery is active/expected" (phase wording); `OPERATOR.md` allowlist description + the security delta |

## Acceptance

**Unit/envtest (gate specs mutated in a scratch worktree, result recorded):**

1. Allowlist for a PullRequest-delivery Loop on an external GitHub repo:
   contains the repo host AND `api.github.com:443` **during Implement and
   Verifying** (not only Succeeded); an in-cluster repo adds nothing
   (regression guard); a non-PullRequest Loop adds the deliver hosts
   never.
2. Phase-flip stability: a Loop in Verifying flips to Succeeded → the
   egress proxy pod is **not** deleted (UID unchanged, spec-hash
   annotation stable), Service unchanged. Mutation: revert to the
   phase-dependent allowlist → this spec fails.
3. Deliver scripts (execution tests, real generated script, stubbed
   `git`/`curl`): (a) connection refused twice then success → step
   succeeds; (b) refused throughout → bounded (~120s-equivalent in the
   test: stub the sleep) failure naming the egress proxy + operator log;
   (c) push retry path: first push "resets", retry + remote-ref check
   confirms the pinned commit → success; (d) push never applies → Job
   fails, never reports delivered.
4. `make test`, `make lint` green; the existing S6/I72/F70 egress-proxy
   specs updated where the exact-set changes are the intended behaviour.

**Kind proof (external-repo PullRequest delivery Loop — the T-18 shape;
evidence with `# sha:` headers):**

1. Run to delivery: the egress proxy pod's **UID is unchanged** across
   the verify→succeeded transition (before/after `kubectl get pod -o
   jsonpath='{.metadata.uid}'`, positive control: a deliberate
   spec-drift recreation elsewhere in the run DOES change the UID —
   e.g. a policyRefs patch — proving the UID assertion is sensitive);
   `clone-base` succeeds on its first attempt (no refused/retry lines in
   the Job log); delivery completes.
2. Churn resilience: manually `kubectl delete` the egress proxy pod
   during the clone-base window (simulates a mid-delivery policy patch)
   → the deliver Job's retry rides it out → delivery completes; the
   script log shows the retry attempts and the proxy audit log shows the
   resumed connects. (This is the proof the retry — not just part 1 —
   works.)
3. Negative: a non-GitHub external provider (or in-cluster repo) Loop:
   allowlist unchanged by this ADR (regression).

## D88

Before the verdict: grep `internal/` and `docs/` for the old wording —
deliver hosts joining the allowlist when delivery is "expected"/
"active"/phase-dependent — and paste the grep with a positive control.
The D61 comment ("the host is in the allowlist whenever verify needs the
proxy") gains its deliver twin in the same sentence family.
