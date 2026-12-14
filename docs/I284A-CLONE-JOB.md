# I284 (D146 (a), part 1): the first clone runs in its own Job with its own NetworkPolicy

**Status:** implemented in the PR of the same name. Owner decision:
`docs/REVIEW-PHASE1-R63.md:124-133` (D146, owner answer (a), 11-29). This is
part 1 of 2 closing I284; part 2 (recording the sandbox's DNS names and
answers) is a separate PR, and `ADR-0007:649-651` states what is actually
true once both are in.

## The problem (I284)

The sandbox pod's `init-workspace` init container (name constant at
`loop_controller.go:197`, built at `:6782-6840`, the credential volume
attached only while a first clone is needed at `:2526-2541`) runs the first `git clone`
of `spec.workspace.repo`. NetworkPolicy has no per-container scoping, so the
clone's egress rule is **pod-wide** (the agent's netpol carries a rule to the
repo's host and port for an in-cluster repo, or to the egress proxy for an
external one — the block at `loop_controller.go:5362-5399`, the repo-peer
rule at `:5382`, the egress-proxy rule at `:5395`). The init container runs to completion before the agent starts,
but the rule stays for the whole Loop's life: the **agent container** can
reach the git server too (an anonymous read of every repo there), and the
connection is audited at most at the connect level (the I284 finding: the
KubeArmor records carried neither the DNS names nor the git traffic).

## The design

The clone moves out of the sandbox pod into a separate, operator-owned
per-Loop **Job** `<loop>-clone` — the same machinery as the verify and
deliver Jobs (an operator-owned Job with its own NetworkPolicy and its own
fence-wait, not the agent's).

**Which step clones.**

- The Job is created only when `spec.workspace.repo != ""` and
  `status.baseCommit == ""` — the exact condition that pre-I284 made the
  sandbox pod carry the S3a `init-workspace` init container (that container
  is no longer built; the Job pod is the only clone runner).
- The Job pod runs the same pinned git image (`--workspace-git-image`,
  default a pinned alpine/git release — `loop_controller.go:540-545`) and the
  same script: the I73 wipe of an interrupted
  first run, the I77 skip of a completed clone (the `.coxswain/base-commit`
  marker, shape-validated, no git invocation while the credential is
  mounted), the Basic-auth `http.extraHeader` for the fetch (exported as
  `GIT_CONFIG_*` env just before it since T-83 — never a `-c` flag, which
  would put the token on the process argv),
  the SHA written to `.coxswain/base-commit` and to the termination log.
- The git credential Secret (`spec.workspace.gitCredentialSecret`) is
  mounted into the Job pod only (ADR-0006: zero credentials in the agent —
  the agent container never mounts it, as before).
- fence-wait (D38) is the Job pod's first init container: the CNI must have
  enforced the pod's own netpol before the clone dials out.
- `status.baseCommit` is read back from the Job pod's `clone` container
  termination message via the existing APIReader read-back. The read-back is
  ownership-aware and order-independent (R65 review P1-a/P1-b): it lists the
  clone pods by the `clone-for` label, reads only pods controlled by the
  CURRENT Job (after a repo/ref/cred drift the old Job is deleted and its pod
  lingers — the old pod's SHA is the old URL's clone), and pins a succeeded
  attempt (exit 0, a valid 40-hex SHA) regardless of any failed sibling pod
  (a retried clone leaves both). The SHA is then pinned immutable
  (ADR-0005 D10).

**How the workspace reaches the sandbox.**

The Job clones into the same per-Loop PVC `<loop>-workspace` the sandbox pod
mounts at `/workspace`. The PVC is RWO: one pod at a time. The sequence is:

1. the clone Job runs (the sandbox is held Suspended by the clone gate —
   the Job is not Succeeded, or the clone pod still exists);
2. the Job is Succeeded; the operator records `status.baseCommit`;
3. the operator deletes the Job's pod, releasing the PVC;
4. the clone gate opens and the sandbox pod mounts the PVC.

The gate reads the live objects (order-independent, the I42c-review-P2
pattern) and FAILS CLOSED on a read error. It holds the sandbox Suspended
while `status.baseCommit` is empty in ANY state — the Job not created yet,
the clone in progress, a terminal failure (surfaced as
`WorkspaceCloneFailed`), or the evidence-gone case (a Succeeded Job whose
pod was deleted before the SHA was read back: the agent must not run with
no pinned base) — and, once `status.baseCommit` is recorded, while a live
clone pod still exists (a clone pod that still exists holds the RWO PVC, so
the sandbox must not be scheduled onto it even once the baseCommit is
already recorded — e.g. the operator restarted between the record and the
delete).

**What happens on resume.**

Resume (spec.suspend cleared, or Paused → running) does not re-clone:
`status.baseCommit` is already pinned and the PVC already holds the repo
(exactly as before — the clone Job is created only while baseCommit was
empty). A Loop paused while the first clone is in progress: the clone Job
completes on its own (it is operator-owned — no model cost, no agent work),
and the resume starts the sandbox from the completed clone. A
`spec.workspace.repo` change while baseCommit is still empty deletes and
recreates the Job; the I73 wipe re-clones from the new URL.

**NetworkPolicy.**

- The sandbox pod's netpol (`<loop>-agent-netpol`) loses the repo egress
  entirely: the in-cluster repo-peer rule (`loop_controller.go:5382`) and the
  clone-via-egress-proxy rule (`:5395`). The agent container can no longer reach the
  repo host at any point in the Loop's life.
- The clone pod gets its own netpol `<loop>-clone-netpol` (the
  `ensureDeliverNetPolicies` shape): ingress deny-all; egress = DNS +
  (in-cluster repo: the repo-peer rule on the repo port; external repo: the
  egress proxy, through the proxy's existing SNI allowlist entry for the
  repo host — `workspaceInitProxyHost`).
- The egress proxy's netpol ingress admits the clone pod (a `clonePeer`,
  like the verify and deliver peers — the F8 fix), so the external-repo
  clone's git fetch reaches the proxy.
- The KubeArmorPolicy is unchanged: its selector is pod-level
  (`coxswain.io/loop` + `app.kubernetes.io/component=agent`), and the clone
  pod (like the verify/deliver Job pods) carries neither label, so the exec
  fence does not apply to the trusted operator-owned clone step. The clone
  pod is fenced by its own netpol instead.
- The clone netpol is cleaned up once `status.baseCommit` is pinned **and**
  the clone Job has recorded a terminal outcome (T-53) (the clone will never
  run again); the Job itself is left as evidence, like the deliver Job, until
  its TTL deletes it 24h after it finishes.

**Surfacing.**

A terminal clone failure (the Job's `JobFailed` condition is True — the Job
controller sets it only when retries are EXHAUSTED or the active deadline
passed; keying on `status.failed >= spec.backoffLimit` would declare
failure one attempt too early, R65 review P3-a) holds the sandbox and is
surfaced on the Loop as `WorkspaceCloneFailed=True` plus one Warning Event
on the transition (the F84 / R26 I90 pattern: the hold is visible on the
object, not silent). The condition clears when `status.baseCommit` is
recorded or the repo is removed.

## What this does not change

- The agent's other egress (model proxy, egress proxy for the AgentPolicy
  network allows, tool proxies, DNS to kube-dns) is untouched. The DNS
  route stays open pod-wide — that is I284's second route, closed in part 2
  by recording the DNS names and answers.
- The verify Job's clone-base fetch and the deliver Job's push keep their
  existing netpols (they are separate operator-owned steps with their own
  policies, as before).
- `status.baseCommit` semantics (immutable once set, ADR-0005 D10), the
  marker file, and the credential handling are unchanged; only the pod that
  runs the clone changes.
