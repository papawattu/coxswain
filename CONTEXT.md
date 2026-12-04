# Coxswain

A Kubernetes operator that runs long-lived plan → implement → verify loops for agents. Each loop runs in an isolated workspace and stops on success, budget, or stall.

Agent isolation is the goal, so they can only do what is allowed by policy.  Network isolation, command white lists and auditing.

## Language

**Operator**:
The control plane. A deterministic state machine for phase transitions, budgets, stalls, and approvals. It reads exit codes, result files, hashes, and counters. It does not judge *quality* of agent output. The one exception: it triggers the Memory Curator (an LLM) on rule-gated events. All auditability comes from what the operator *does* (events, conditions, transitions), not what it *inspects*.
_Avoid_: controller, brain, judge

**Memory Curator**:
An LLM invocation, run by the operator, that decides whether a lesson is worth writing to shared memory. Triggered only when static rules pass (Loop ended, lessons[] present, no secrets, dedup check clear). Its output is a boolean plus a one-line reason, written to the audit trail. It never rewrites or modifies the lesson text.
_Avoid_: curation, reviewer, filter

**Runner**:
The in-sandbox one-shot phase driver: one container run per phase. The operator writes the desired phase to `.coxswain/desired-phase` (the phase-init container); the runner executes that phase once, writes result.json plus a strict claim mirrored to `/dev/termination-log`, and exits (`runner/phase.go:1-27`; the ADR-0004 claim channel is `runner/phase.go:15-27`). `status.observedPhase` is the operator's record of that claim (`api/v1alpha1/loop_types.go:966-971`); the runner never writes the field itself. The operator reads the claim, advances `status.phase`, and recreates the sandbox pod for the next phase. Model context: within one iteration the Planning and Implementing runs share the model conversation; the conversation is discarded when the pod is recycled. If no claim arrives within `spec.loop.phaseTimeout` (default 30 min), the operator sets `Failed:PhaseTimeout` and restarts the sandbox from the last checkpoint.
_Avoid_: worker, executor, bot

**AgentPolicy**:
A default-deny allowlist of what an agent may do, its own CRD (`AgentPolicy`,
group `coxswain.wattu.com`; optional cluster-scoped `ClusterAgentPolicy`). With
no policy, an agent may only do the platform minimum (run its entrypoint,
read/write its own workspace, talk to the model proxy on localhost); every other
capability — command/process exec, file access, network egress hosts+ports — is
granted by **adding allow rules** (rules are only ever allows; multiple policies
combine as the union of allows). Enforced by an **eBPF/LSM engine outside the
agent** (reviewer rec: KubeArmor in BPF-LSM mode; the operator translates each
Loop's effective allows into an engine policy owned by the Loop) plus a
generated `NetworkPolicy`. A violation is **blocked and recorded** in the
activity audit — it does not fail or pause the Loop (no terminal reason). Who
may create policies is a different RBAC role from who may create Loops.
_Avoid_: policy (ambiguous), RBAC, profile

**Judge**:
An optional model verdict (`spec.verify.judge`), run as a Job through the Loop's model proxy after the acceptance checks pass: does the change game the tests? It is advisory: a false verdict makes the delivery PR a draft, and it never changes whether the Loop succeeded (ADR-0011).
_Avoid_: reviewer, evaluator, critic, LLM judge

**Plan**:
The runner's written proposal for what it will do, at `/workspace/.coxswain/PLAN.md`. A ≤4KB summary lives in `status.plan.summary`. With `spec.approval.mode: Manual`, the Loop stops at `AwaitingApproval` until a human runs `cox approve`, which writes the one-shot `coxswain.io/approve` annotation, and the operator sets `PlanApproved` carrying the SHA-256 of PLAN.md. If PLAN.md changes after approval, the condition clears and the Loop re-enters `AwaitingApproval`. Rejection feeds the reason into the next plan prompt (configurable: `Replan` or `Fail`).
_Avoid_: proposal, design, spec

**Version target**:
Development targets k8s 1.32 (kind stable). Production requires k8s ≥1.37 (agent-sandbox requirement). Go 1.26, controller-runtime v0.25, kubebuilder v4.16. The Phase 0 runner image is a Go binary that calls the model API, exposes shell/fs/git tools, and writes result.json — no phase-driver state machine yet.
_Avoid_: target, stack

**kubectl-cox**:
A kubectl plugin that talks directly to the CRD (no operator HTTP API). Commands: `approve`, `reject --reason`, `pause`, `resume`, `logs`, `history`, `diff`, `plan`, `describe`, `fork --from iter-N`, `memory <repo-url>`, `redeliver`. Every command is a CRD mutation or a `kubectl exec`.
_Avoid_: CLI, tool, kubectl plugin

**PR**:
Opened by the operator-owned deliver Job on delivery (`internal/controller/loop_deliver_job.go:230` creates the Job; `:1494-1501` posts to `api.github.com`), using the Secret named by `spec.workspace.gitCredentialSecret` in the Loop's namespace (`api/v1alpha1/loop_types.go:215-224`). Draft by default; `spec.delivery.draft: false` opts out (`loop_deliver_job.go:443-448`). Description includes: goal, iteration count, the history, the plan, and a link to the Loop object. The operator records the result in `status.delivery` + the `Delivered` condition; Succeeded is set only after delivery is terminal (`api/v1alpha1/loop_types.go:143-145`). A failed delivery is `Delivered=False reason=DeliveryFailed`, retried via `cox redeliver`.
_Avoid_: pull request, merge request, branch

**Failure reason**:
The string attached to `Failed` or a warning. Terminal reasons: `TamperedVerify`, `SubvertedVerify` (the canary control passed, i.e. a test binary that exits 0 regardless of tests — ADR-0005 round 8, D17), `CheckpointUnavailable`, `MaxIterations`, `PlanRejected` (onReject=Fail), `BudgetExceeded` (onExceeded=Fail), `Stalled` (stallAction=Fail). Resumable reasons: `RunnerNoResult`, `PhaseTimeout`, `SandboxCrash`, `VerifyInfraFailed` (recreate the verify Job up to 2 times — 3 total runs — then terminal), `GitPushFailed`. `BudgetExceeded` and `Stalled` go to Paused instead of Failed when their configured action is Pause.
_Avoid_: error, fault, exception

**VerifySuspicious condition**:
The advisory, non-terminal flag the verify diff scan records on `status` (D135, ADR-0005 D17.2): the verify Job's `scan-prep` + `scan` init containers AST-grep the base→verified diff of *non-protected* `.go` files for subversion patterns the verified file has MORE of than its base (`testing.Testing()`, `os.Exit` in `init`, `//go:linkname`, `flag.Lookup("test.`, `zzz_canary` — `internal/subvert/subvert.go`). Three reasons: `SubversionPatternInDiff` (True, a pattern hit), `NoSubversionPattern` (False, clean), `ScanUnavailable` (Unknown — the report is missing or unreadable, or a file did not parse; a garbled scan is never read as clean). It is **advisory only** — the scan never blocks or fails the acceptance checks and the Loop can still reach `Succeeded` — but a True hit forces delivery into a draft PR, reads `Suspicious` in the `Judge` column (beating every Judge signal, even with no Judge), and withholds the Loop's shared-memory lessons. A Warning Event fires when the status or reason changes to True or Unknown; the condition never writes `spec` (user-owned). The scan is a deterministic tripwire, not a boundary: an indirect exit such as `e := os.Exit; e(0)` inside `init` is not caught.
_Avoid_: failure, block, reject

**Phase**:
One of: Pending, Planning, AwaitingApproval, Implementing, Verifying, Succeeded, Failed, Paused, CleaningUp. Succeeded and Failed are terminal. Paused stores `status.pausedFrom` and resumes to that exact phase. CleaningUp is where finalizers delete the sandbox and GC old checkpoints; the Loop object is deleted only after CleaningUp completes.
_Avoid_: state, stage, step

**Result file**:
`/workspace/.coxswain/result.json` — the only output the operator reads from the runner. Schema: `status` (success|blocked), `summary`, `filesChanged[]`, `verificationNotes`, `nextIterationPlan?`, `lessons[]`. If the runner crashes without writing it, the iteration is `Failed:RunnerNoResult`. `AwaitingApproval` is the Manual plan gate's hold, reached on a fresh Planning success claim — not a result-file status.
_Avoid_: output, report, response

**Prompt**:
The operator-built input to the runner: goal + iteration number + previous verify output + memory file + approved plan. A single text block. The runner has no other channel to the operator.
_Avoid_: instruction, task, input

**Checkpoint**:
A VolumeSnapshot of the workspace PVC taken after each successful verify. Named `checkpoint-<loop-name>-iter-<N>`. Retention: last 3 + all milestone (successful verify) checkpoints; older non-milestones are GC'd. The git branch is the recovery mechanism; the checkpoint is the durability mechanism. Best-effort by default: when the cluster cannot take snapshots (no VolumeSnapshot CRD, or no VolumeSnapshotClass for the PVC's CSI driver), the operator sets `CheckpointsAvailable=False` and carries on (`api/v1alpha1/loop_types.go:160-165`). `spec.checkpoints: Required` opts into fail-at-start with `Failed:CheckpointUnavailable` (`:170-175`). Checkpoints are what forks and rollbacks restore from.
_Avoid_: save point, backup, restore point

**Stall**:
N consecutive iterations with the same normalised failure hash. Default N=3. On stall, the operator applies the configured action: `Fail` (stop, reason `Stalled`), `Pause` (stop, resumable), or `Continue` (log a warning, keep going). The action is set at `spec.loop.stallAction` (per-Loop) or `spec.loop.stallAction` defaulted from a cluster-wide ConfigMap. A stall can also trigger a Memory Curator write (configurable, default on for Fail and Pause, off for Continue).
_Avoid_: deadlock, loop, spin

**Budget**:
A set of caps (tokens, wall clock, cost) on a Loop. The operator reads usage from the model proxy's `/coxswain/usage` endpoint (`internal/controller/loop_controller.go:558-559` — the `readProxyUsage` seam; the budget decision at `:1085`) and applies `spec.budget.onExceeded` (Pause | Fail) when any cap is hit. Hitting a cap gives `Failed:BudgetExceeded` or `Paused=True reason=Budget` (`api/v1alpha1/loop_types.go:596-601`, `:1254-1256`); usage is folded into `status.budget` (`:1029`). Cost is derived (tokens × price from a ConfigMap), not measured. Caps and policy are per-Loop; price table is cluster-wide with per-Loop override.
_Avoid_: limit, cap, quota

**Metering**:
The model proxy's report-only token accounting (prompt/completion tokens). The proxy is an operator-owned pod per Loop, outside the agent (`internal/controller/loop_controller.go:577` — "the operator owns the per-Loop proxy pod + Service"); the operator reads the cumulative usage from the proxy pod's `/coxswain/usage` endpoint (`loop_controller.go:558-564`). Reports only — the operator makes the pause/fail decision.
_Avoid_: sidecar, gateway, interceptor

**Workspace**:
The git clone inside the sandbox. Created at Loop start from `spec.workspace.repo` + `spec.workspace.ref`. One branch per Loop (`coxswain/<loop-name>`), pushed after each iteration. Credentials via `spec.workspace.gitCredentialSecret`.
_Avoid_: repo, code, sandbox fs

**Shared memory**:
A persistent per-repo store of lessons that survive across Loops. Keyed by git URL. **Cluster-local**: backed by a PVC mounted into sandboxes, so "shared" means shared within one cluster. A new cluster starts with empty memory. Written only when the Memory Curator approves. Read at Loop start into the workspace at `.coxswain/memory/`. The operator triggers writes; the runner reads. Cross-cluster sharing is manual and explicit: `cox memory export` / `cox memory import` (a tarball of the memory dir), added in a later phase. Never automatic or distributed.
_Avoid_: knowledge base, RAG, vector store

**Lesson**:
A single entry in shared memory: ≤500 chars, references at least one concrete file path or error signature, produced by the runner in its `result.json.lessons[]` field. Deduplicated by hash.
_Avoid_: note, insight, tip

**Iteration**:
One plan→implement→verify cycle. Each iteration produces a commit on the Loop's branch. `status.iteration` is the 1-based count.
_Avoid_: round, step, pass

**Acceptance checks**:
User-authored verify commands in the Loop spec. The only *automated* gate that can flip a Loop to Succeeded; a human reviewing the draft PR (Phase 6, draft by default) is the final gate (ADR-0005 round 8, D17 — the code under test can subvert the test process in-process, which no automated check fully rules out). Their source files are protected paths. Per ADR-0005 (round 4, D10), the operator pins `status.baseCommit` (resolved from the workspace ref at Loop start) and protected paths come from `spec.verify.preset` + globs; the verify Job runs `git diff --name-only <baseCommit> <verifiedCommit> -- <globs>` in a trusted tamper-check init container before any check runs — the agent never reports the hashes, and the diff catches added/modified/deleted/renamed protected files.
_Avoid_: tests, verify, gates

**Agent checks**:
Tests the runner writes in the workspace during implement. Useful signal fed back into the next prompt, but never the final gate.
_Avoid_: unit tests, self-tests

**Loop**:
A one-shot object with a single goal. It ends Succeeded or Failed — or Paused when a budget cap or stall fires with a `Pause` action (`api/v1alpha1/loop_types.go:123` lists Paused as a first-class phase; `:596-601` and `:583-584` confirm `onExceeded`/`stallAction` can be Pause). New goal = new Loop, optionally forked from a checkpoint. "Long-lived" means many iterations within one Loop, not re-tasking across goals.
_Avoid_: task, job, run

**TamperedVerify**:
A failure reason set when the verify Job's `git diff --name-only <baseCommit> <verifiedCommit> -- <protected globs>` is non-empty — i.e. a protected acceptance-check file was added, modified, deleted, or renamed relative to the operator-pinned base commit (ADR-0005 round 4, D10; the agent never reports these). The iteration fails before any check runs.
_Avoid_: tamper, sabotage, game

**Decision audit** (audit trail):
The append-only record of every **operator** decision: phase transitions, budget checks, stall hashes, verify results, approvals. Stored in Kubernetes events plus a `status.history[]` on the Loop. Never in logs alone.
_Avoid_: logs, trace, telemetry

**Activity audit**:
The streamed record of **agent activity** (distinct from decision audit). Coxswain **emits** it as a structured JSON-lines stream on each trusted source's stdout and does **not** store it — capture is the cluster's choice (e.g. Alloy/Loki). Sources are trusted components only: the model proxy (each request/response + token counts), the eBPF engine (KubeArmor: process exec, file access, and the network events its BPF agent emits — lab-verified scope limit (I285): the BPF agent emits no network events for short-lived user processes in the sandbox, to any destination (the runner's model-proxy connects are one instance), so such connects are not recorded there; the model proxy itself audits every model request and the egress proxy every tunnel it carries), and the operator (its own decisions). The agent's own traces are not audit. Common envelope: `{time, loop, namespace, iteration, source, action, target, verdict, detail}`. A policy block is recorded here (and counted in `status.policy.blockedCount` + a `PolicyBlocked` condition).
_Avoid_: logging, telemetry, trace
