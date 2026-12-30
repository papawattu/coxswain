# Adoption defects (A1 running log)

The Phase 9 A1 defect log: one section per dogfood run, each defect with
symptom, root cause, slice, proposed fix, and status (the A1 intake
template). Defects are the raw material for the A1-defects slices; a status
moves as the fix progresses and is annotated when it changes.

## Run 2026-12-06: aw remote builder on the homelab cluster

agent-watch's remote builder (cox-builder-1 — a coxswain Loop per task on the
homelab cluster, namespace `aw-coxswain`) ran real-repo dogfood tasks against
this repo: T-18 (smoke test, PR #593), T-22 (stuck), and T-23
(deliverytitle, merged as PR #596). Each defect below was found by that run
and became its own fix task (the slice with the same ID).

### T-19 — verify canary: no network, overruns the 15m verify Job deadline

- **Symptom:** the go verify preset's canary step overruns the 15m verify
  Job deadline on this repo, giving `VerifyInfraFailed`.
- **Root cause:** the go verify preset's canary step has no network, and the
  work it needs on this repo exceeds the fixed 15m verify Job deadline.
- **Slice:** T-19.
- **Proposed fix:** give the canary what it needs (network/egress or a
  warmed module cache) and/or size the deadline to the repo, so a
  real-repo verify does not fail on infra.
- **Status:** fixed (2026-12-07): T-19 merged as #598 (`3279013`) — the
  verify canary gets the egress proxy; `GOPROXY=off` when none
  (ADR-0012). Re-run: the 12-12 A0.2 probe's verify checks passed on this
  repo (see Run 2026-12-12 below).

### T-20 — verify scratch is a fixed 1Gi; `go build ./...` is evicted

- **Symptom:** `go build ./...` of this repo is evicted during verify
  (disk-pressure eviction in the verify Job).
- **Root cause:** each verify check's scratch `emptyDir` is a fixed 1Gi.
- **Slice:** T-20.
- **Proposed fix:** size the verify scratch (a size limit on the emptyDir /
  a larger default) to the workload, or move the build to a volume with a
  real limit.
- **Status:** fixed (2026-12-08): T-20 merged as #604 (`b13fe75`) — the
  verify scratch is sized by `spec.verify.tmpSizeLimit`, and an evicted
  verify pod is classified infra (ADR-0013). Re-run: the 12-12 A0.2 probe
  ran its verify checks on sized scratch (`probe-a02-compile-2` Succeeded).

### T-21 — deliver Job can start before the egress proxy is listening

- **Symptom:** `DeliveryFailed` — the deliver Job starts before the Loop's
  egress proxy is listening. It hit T-18 and T-23 and was fixed by a
  redeliver.
- **Root cause:** no readiness gate between the egress proxy becoming
  listening and the deliver Job starting.
- **Slice:** T-21.
- **Proposed fix:** gate the deliver Job on the egress proxy being ready
  (readiness check before start), so a fresh Loop's first delivery does not
  race the proxy.
- **Status:** fixed (2026-12-06): T-21 merged as #594 (`56f6676`) —
  phase-invariant deliver allowlist (part 1) + bounded deliver retries of
  the proxy (part 2, ADR-0014). The verified root cause was deeper than
  the original symptom line: the allowlist gained the deliver hosts exactly
  at the Succeeded phase flip, whose spec-hash drift recreated the proxy at
  the moment the deliver Job needed it; the retries absorb the recreation
  window.

### T-24 — agent exits 0 with an empty claim; the Loop never leaves Implementing

- **Symptom:** a Loop sits in Implementing forever: the agent pod is
  Terminated, the claim is empty, the controller requeues every few seconds
  with no condition and no retry path (seen on T-22, after an OOMKill
  restart).
- **Root cause:** an agent that exits 0 with an absent or malformed claim is
  not treated as terminal — the claim-read error path requeues instead of
  failing the Loop closed (ADR-0005).
- **Slice:** T-24.
- **Proposed fix:** fail the Loop closed on a Terminated agent's absent or
  malformed claim (terminal `Failed` with `Reason: SandboxFailed`, no
  requeue), so `kubectl cox retry` applies.
- **Status:** open (cox-builder-1) as of dispatch — update 2026-12-08: in
  progress (builder-2); the fail-closed fix (PR #616, `d8fd272`) is
  approved and with devops for merge. Update 2026-12-17: merged as
  `7556e6a` (PR #616, 2026-12-08).

### T-26 — Go build/module caches fill the 350Mi scratch volume

- **Symptom:** building more than a small package fills the agent's scratch
  volume.
- **Root cause:** the agent's Go build and module caches live in the 350Mi
  scratch volume (`HOME=/scratch`).
- **Slice:** T-26.
- **Proposed fix:** give the build/module caches their own (larger) volume
  or persist them outside scratch, so the working scratch stays usable.
- **Status:** open (cox-builder-1) as of dispatch — update 2026-12-08: the
  fix is merged (PR #618, `6cf0b61`, Go build/module caches moved to the
  sized /tmp); closed pending the homelab operator upgrade (A0.2 step 3).
  Update 2026-12-17: closed — the homelab operator upgrade happened
  2026-12-12 (homelab#173, A0.2 step 3) and the A0.2 probe run on the
  upgraded operator Succeeded.
  Update 2026-12-29: confirmed on v0.3.11 (T-126, run below).

### T-27 — agent memory fixed at 512Mi; compiling the controller is OOMKilled

- **Symptom:** compiling the `internal/controller` package is OOMKilled
  inside a Loop.
- **Root cause:** the reference runner's agent memory is a fixed 512Mi with
  no override.
- **Slice:** T-27.
- **Proposed fix:** an override for the agent's memory (and CPU) limit, so
  a compile-heavy task can request more.
- **Status:** open (cox-builder-1) as of dispatch — update 2026-12-08: the
  fix is merged (PR #614, `61b27f3`, `--runner-limits memory=,cpu=` adds the
  override); closed pending the homelab operator upgrade (A0.2 step 3).
  Update 2026-12-17: closed — the homelab operator upgrade happened
  2026-12-12 (homelab#173, `--runner-limits=memory=2Gi,cpu=1`); the
  controller compiled in-Loop without OOMKill on the A0.2 probe.
  Update 2026-12-29: confirmed on v0.3.11 with
  `--runner-limits=memory=4Gi,cpu=1` (T-126, run below).

### T-28 — a planning run at the 25-step limit restarts forever, no attempt cap

- **Symptom:** a planning run that hits the runner's 25-step limit exits 1
  and is restarted by the kubelet forever, with no attempt cap (T-20's
  first Loop: 615k tokens, no plan).
- **Root cause:** no attempt cap / no terminal outcome for a planning run
  that exhausts the runner's step limit — the container's exit 1 is
  restarted indefinitely.
- **Slice:** T-28.
- **Proposed fix:** cap the attempts (and/or a distinct terminal outcome for
  step-limit exhaustion), so a plan that cannot be produced in budget fails
  the Loop instead of burning tokens forever.
- **Status:** open — update 2026-12-17: the restart-forever burn is bounded:
  the F48 episode attempt cap takes a failing agent episode to a terminal
  `Failed:SandboxFailed` (the 3-attempts-then-terminal spec in
  `loop_f48b_mount_envtest_test.go`), T-24's fail-closed
  (`7556e6a`, #616) ends a Terminated agent with an absent or malformed
  claim, and the step budget is a per-Loop knob (T-28, `982ba15`, #599,
  `spec.loop.maxSteps`). Residual (P3, not sliced): step-limit exhaustion
  is not a distinct condition reason; a re-run proving the token burn is
  gone is owed with the next dogfood run that hits the limit. Update
  2026-12-18: the "no distinct condition reason" residual is sliced by
  T-111 (the distinct `StepBudgetExhausted` condition reason on the hold
  condition, the terminal Failed condition and the terminal Warning Event
  for the runner's step-budget exhaustion). The "re-run owed" residual
  stays, owed with the next dogfood run that hits the limit. Update
  2026-12-18 (T-113 run 2, kind-ref, todo-app goal 1): the owed re-run did
  NOT hit the limit — the Loop terminated `Failed reason=Stalled` (stall
  detector, 3 identical verify failures; root cause T-113-D7) before any
  step-budget exhaustion, and no `StepBudgetExhausted` condition appeared.
  Budget consumed before termination: 1493 activeSeconds / 72 requests /
  367897 prompt tokens / 13234 completion tokens (capture
  loop-r2-final.json, `dogfood-todo-20261218-123228`). The re-run debt
  stays with the next dogfood run that hits the limit.

### T-29 — PLAN.md cut at 4 KiB with no marker

- **Symptom:** a plan is truncated mid-document with no indication it was
  cut (T-20's second plan reached approval missing its tests section).
- **Root cause:** the runner cuts PLAN.md at 4 KiB with no marker.
- **Slice:** T-29.
- **Proposed fix:** mark a truncated plan (and/or raise or make configurable
  the 4 KiB cut), so an approved plan is never silently incomplete.
- **Status:** fixed (2026-12-07): T-29 merged as `7987717` (architect
  ruling `04f2193`: marker + per-Loop configurable cap, not a silent raise)
  plus the T-33 doc follow-up (`a120e26`); QUICKSTART documents the marker.
  Re-run: the 12-12 A0.2 probe's plans carried the cap/marker path without
  a truncation defect.

## Run 2026-12-12: A0.2 step 4 probe (compile the controller in a Loop)

After the homelab operator was given `--runner-limits=memory=2Gi,cpu=1`
(homelab#173, A0.2 step 3), the aw Loop templates turned the `go-toolchain`
policy back on. Two probe Loops in `aw-coxswain` built `main` (`b3ef8bb`)
with the checks `go build ./...` and `go vet ./internal/controller/`.
`probe-a02-compile` was evicted: the agent's `/tmp` passed the 1Gi default
with the Go caches, and the templates now set `spec.agent.tmpSizeLimit` and
`spec.verify.tmpSizeLimit` to 4Gi. `probe-a02-compile-2` Succeeded (both
checks exit 0), and found the defect below.

### T-68 — the workspace PVC is a fixed 1Gi; compiling the controller fills it

- **Symptom:** mid-Implementing, `probe-a02-compile-2` was blocked with
  `commit failed: git reset failed: fatal: sha1 file
  '/workspace/.git/index.lock' write error. Out of diskspace`. It recovered
  after an agent restart and Succeeded, but a task with a larger change can
  fill the workspace and stall.
- **Root cause:** `workspacePVCSpec` (`internal/controller/loop_controller.go`)
  requests a fixed 1Gi with no override. The agent's `/tmp` (T-26) and each
  check's `/tmp` (T-20) are already configurable (`tmpSizeLimit`); the
  workspace is the last fixed scratch.
- **Slice:** T-68.
- **Proposed fix:** a Loop field for the workspace PVC's size (e.g.
  `spec.workspace.sizeLimit`; unset keeps 1Gi), immutable like
  `tmpSizeLimit`, used by `workspacePVCSpec` and so by the checkpoint
  restore path.
- **Status:** fixed by T-68 (#639, `8d00dc9`; `spec.workspace.sizeLimit`),
  released in v0.3.10. Confirmed on v0.3.11 (2026-12-29, T-126, run below):
  the workspace held 1.2 GiB of build files alone, with `sizeLimit: 4Gi`.

### Each Loop round opens a new PR instead of updating the open one

- **Symptom:** when a task redelivers after a review round, a NEW PR appears
  instead of the round landing in the task's existing PR, so one task
  accumulates parallel PRs and the old one lingers open. T-72: round 1
  delivered as PR #642, round 2 as PR #649 — same task, two PRs; the
  reviewer's record and the merge target fragment.
- **Root cause:** delivery is idempotent PER BRANCH — the deliver Job looks up
  the open PR whose head is the delivery branch and reuses it (the "reusing
  open PR" unit in `loop_deliver_job.go`), and the branch is
  `<prefix><loop-name>-<uid8>` (I81): stable within one Loop instance, unique
  per instance. If round 2 runs on a NEW Loop instance (recreated after a
  failed round), the new branch's lookup finds nothing, a second PR is
  opened, and the first PR — on the old-UID branch — is left open: nothing
  closes the superseded PR. (Which case T-72 was — determined 2026-12-17:
  the new-instance case; the round's deliver Job log is not obtainable,
  I84 — see the T-72 case determination below.)
- **T-72 case determination (I84, 2026-12-17):** the NEW-INSTANCE case.
  The round-2 deliver Job log itself is not obtainable (the dogfood ran on
  the hermes cluster, which is not reachable from the devbox, and the
  2026-12-12/13 Job pods are long since GC'd); the case is determined from
  the evidence still on record:
  - PR #642 (round 1): head ref `aw/cox-builder-1/cox-builder-1-t-72-1-d646e413`,
    delivery body "**Loop:** aw-coxswain/cox-builder-1-t-72-1".
  - PR #649 (round 2): head ref `aw/cox-builder-1/cox-builder-1-t-72-2-6faa20c4`,
    delivery body "**Loop:** aw-coxswain/cox-builder-1-t-72-2".
  Round 2 delivered from a DIFFERENT Loop instance (different name and UID,
  hence a different delivery branch), so the per-branch open-PR lookup for
  the new branch could not match #642 — even a perfectly healthy lookup
  would have found nothing and opened the second PR. This is the expected
  new-instance case; it does not indict the fail-closed-lookup ruling's
  premise (T-72 was not a same-branch lookup miss on a healthy API). Note
  the dogfood flow named a NEW Loop per round (`-1`, `-2`, `-3`): the
  same-name close-superseded ruling does not fire across differently-named
  Loops (the invariant is per Loop name); the ruling-3 flow guidance
  (redeliver the existing instance) is what keeps that flow from
  accumulating PRs.
- **Slice:** T-104 (2026-12-17).
- **Proposed fix:** decide the intended behaviour. If a new instance per
  round is the norm: either (a) the deliver Job (or the orchestrator) closes
  the previous open PR of the same-named Loop when a new instance delivers,
  or (b) the dogfood flow redelivers the EXISTING Loop instance (the
  redeliver-annotation path) so the branch — and the PR — carries over and
  the existing per-branch reuse already does the rest. If instead T-72 was a
  same-branch lookup miss, fix the lookup's failure mode (it fails open to
  `EXISTING=""` on any curl error).
- **Status:** fixed (2026-12-18): T-104 merged as #683 (`695c280`) —
  product decision made (PO, 2026-12-17) and implemented by the slice:
  (1) the deliver lookup is fail-closed — a lookup error is a bounded
  deliver retry (ADR-0014 shape), never a new PR; (2) a new instance of
  the same-named Loop closes the previous open PR(s) of that Loop
  (invariant: at most one open PR per Loop name after a successful
  delivery; closure recorded in a Loop Event and the new PR body); (3)
  flow preference: redeliver the EXISTING instance (redeliver-annotation
  path) — `docs/OPERATOR.md`, "Redeliver". Spec:
  `docs/specs/pr-carryover-one-pr-per-loop.md`. Point (3) is withdrawn
  (product-owner, 2026-12-29, T-188): the operator ignores redeliver on a
  delivered Loop. For a new review round, start a new Loop with the same name.

### T-73 — a check's output never reaches the PR (the T-64 evidence gap)

- **Symptom:** T-64's AC2 asked for a grep sweep pasted in the PR. Three
  Loop deliveries (#630, #633, #640) had the right content and no paste, and
  the Loop reached `max_rounds`; the paste was added by hand.
- **Root cause:** the deliver body is built from the Loop's spec and status
  only, and a passing verify recorded no check output (the operator read it
  only on failure).
- **Found while fixing:** the kubelet keeps only the first 12 KiB/containers
  of the last 4 KiB of a termination message, so in a verify pod with several
  containers a long check's recorded output lost its end, on the failure path
  too.
- **Slice:** T-73.
- **Proposed fix:** record each check's output on a passing verify and show
  it in the PR body; each check bounds its own termination message to its
  end.
- **Status:** fixed by T-73 (#645, `4c53409`, 2026-12-13), released in v0.3.10.
## Run 2026-12-13: lint findings only in post-delivery CI (T-72, T-76)

The remote builder's Loops declare their checks in the task body's checks
block, and none of them runs the project lint: tasks declared `make lint`
out of verify (T-76's AC4: "prove host-side and paste"). Lint findings then
appeared in GitHub CI only after delivery: T-72 spent its round 1 on a lint
finding (#642), and its round-2 fix moved the unparam finding to `delFn`
(#649); T-76 repeated it. A probe Loop then ran `make lint` as a declared
check on the homelab cluster (operator `b76e09c`, `main` `e0bb3c7`; T-78's
BEFORE capture).

### T-78 — the project lint cannot run as a verify check

- **Symptom:** `make lint` as a declared check fails before linting:
  `mkdir: cannot create directory '/verify/bin': Read-only file system`
  (`make: *** [Makefile:722: /verify/bin] Error 1`). No module fetch was
  attempted, so lint findings are seen only in post-delivery CI. (Reported
  first as "read-only `/go/pkg`, sumdb blocked"; the BEFORE capture
  corrected that: the run fails before any fetch, and `GOMODCACHE` is the
  writable `/tmp/gopath/pkg/mod`.)
- **Root cause:** the Makefile's tool directory is `LOCALBIN ?= $(shell
  pwd)/bin` (`Makefile:720`), under the checkout, which every check container
  mounts read-only by design (F53, `internal/controller/loop_verify_job.go`).
  `make lint` also runs a container (`standard-agent-runtime-lint`) and
  `shellcheck`, which no verify pod has, and the default verify image has no
  golangci-lint. Separately, `.custom-gcl.yml` built the logcheck plugin at
  `version: latest`, so even CI's linter bytes were not pinned by the tree.
- **Slice:** T-78.
- **Proposed fix:** an operator-built verify-go check image
  (`Dockerfile.verify`, files in `images/verify-go/`) ships the project's
  custom golangci-lint (built by `make golangci-lint`, smoke-run over the
  tree at image build) and warm module/build caches; the standard dogfood
  checks block (`docs/QUICKSTART.md`) declares a version guard (the image's
  linter == the worktree's `GOLANGCI_LINT_VERSION`) and `golangci-lint run`
  for the root module and `runner/`. The logcheck plugin is pinned
  (`v0.11.0`). The container lint and `shellcheck` stay in CI. The Loop
  sets `spec.verify.tmpSizeLimit: 3Gi` and `resources.limits.memory: 3Gi`
  (measured: ~1.9G of `/tmp` and a ~1.8G memory peak per lint check). A
  modules-only image (no warm build cache) was measured and rejected: the
  build cache regrows to the same ~1.4G in the same scratch, and the root
  lint took 595s instead of 66s.
- **Status:** fixed by T-78 (#655, 457c642, 2026-12-14), released in v0.3.10.

## Run 2026-12-18: A0.1 first live-homelab dogfood run (T-113, kind-ref, papawattu/todo-app)

First run that consumes the T-110 procedure (`docs/DOGFOOD.md`) + guardrailed
sample (`config/samples/dogfood-homelab.yaml`) end to end, on kind-ref (lab VM
192.168.1.62), owner-opted (PO stood in for the owner). Goal: A0 goal 1 (the
basic CRUD todo app). Two runs, one capture directory (the AC3 shape): run 1
Failed (`TamperedVerify`, root-caused below, D5) and run 2 re-run with the
corrections (Manual plan gate armed, `verify.preset: none`). The full evidence
capture (operator logs, verify pod init statuses, quota before/after, fence
resolution, the run-2 plan text and the pinned acceptance checks) lives in the
builder's capture dir and is cited in the T-113 done-mail.

### T-113-D1 — the T-110 procedure and guardrailed sample omit the D102 per-namespace Secret opt-in

- **Symptom:** a run following `docs/DOGFOOD.md` + `config/samples/dogfood-homelab.yaml`
  verbatim holds the Loop Pending: `SecretsUsable=False reason=NamespaceNotEnabled`
  ('the operator may not read Secrets in namespace <run-ns>; the D102
  per-namespace opt-in is missing'). Demonstrated on kind-ref at ~12:59 UTC: the
  run held at Pending until the opt-in was applied by hand.
- **Root cause:** the D102 opt-in (a per-run-namespace RoleBinding
  `coxswain-secret-reader` → `coxswain-coxswain-secret-reader` plus the
  `coxswain.io/usable=true` label on each Secret the Loop names) is not in the
  procedure or the sample; the sample ships the Secrets and references them, but
  nothing enables the operator to read them in the run namespace.
- **Slice:** `docs/specs/dogfood-guardrail-defects.md`, slice 2 (2026-12-27).
- **Proposed fix:** add the D102 opt-in to the T-110 procedure and the
  guardrailed sample (or render the RoleBinding/labels from the install), so a
  guarded run following the documented procedure does not hold at Pending.
- **Status:** fixed on `main` (2026-12-28): T-130 merged as #714
  (`9af4ee9`), released in v0.3.11. The
  sample has the RoleBinding, and `docs/DOGFOOD.md` §1.1 has the step for the Secret labels.
  As filed on 2026-12-18: open —
  workaround applied in the run (RoleBinding + labels,
  recorded in the capture); the procedure/sample still omit the step.

### T-113-D2 — operator-managed clone/deliver Jobs declare no resources; the sample quota counts them (P1)

- **Symptom:** the `todo-clone` Job's pods were never created under the
  guardrailed sample's ResourceQuota (8+ FailedCreate events over ~13 min, then
  DeadlineExceeded; Job failed): `failed quota: dogfood-quota: must specify
  limits.cpu for: clone; limits.memory for: clone; requests.cpu; requests.memory`.
- **Root cause (shown, not inferred):** at 0c2f172
  `internal/controller/loop_clone_job.go` declares no
  `corev1.ResourceRequirements` on the clone container (nor the fence-wait
  init); `loop_deliver_job.go` is the same — while `loop_controller.go`,
  `loop_dns_forwarder.go`, `loop_sandbox_fence_wait.go` and
  `loop_verify_job.go` do declare resources. The sample's quota (guardrail 2)
  counts requests/limits cpu+memory, so every resource-less pod in the run
  namespace is Forbidden.
- **Slice:** `docs/specs/dogfood-guardrail-defects.md`, slice 1 (2026-12-27).
- **Proposed fix:** declare default resources on the operator-managed Job pods
  (clone, deliver), or ship a count-only quota in the sample — owner decision.
- **Status:** fixed on `main` (2026-12-27): T-129 merged as #711 (`a200649`),
  released in v0.3.11. Every container that the operator and the `cox` CLI
  create declares CPU and memory; `docs/UPGRADE.md` lists the values.
  As filed on 2026-12-18: open (P1) — workaround applied in the run (quota merge-patched to
  drop the four cpu/mem keys; quota before/after in the capture); the operator
  and the sample are unchanged.

### T-113-D3 — KubeArmor agent DaemonSet cannot schedule on the tainted control plane (P1)

- **Symptom:** `PolicyEnforced=False reason=NodeNotEnforcing` held the sandbox
  Suspended (D30 fail-closed) for ~18 min; the KubeArmor bpf DaemonSet reported
  DESIRED=2 of 3 nodes — no agent pod on the control plane.
- **Root cause (shown, not inferred):** all 3 kind-ref nodes carry the full
  `kubearmor.io/*` label set (incl. `enforcer=bpf`), but the KubeArmor bpf
  DaemonSet has a nodeSelector on that set and NO tolerations, so it cannot
  schedule on the `node-role.kubernetes.io/control-plane:NoSchedule`-tainted
  control plane. As installed, kind-ref can never pass the D30 gate for any
  Loop whose sandbox lands on the control plane (and the labels are identical on
  all nodes, so there is no worker-only pin to fall back to).
- **Slice:** `docs/specs/dogfood-guardrail-defects.md`, slice 2 (2026-12-27).
- **Proposed fix:** add the control-plane toleration to the KubeArmor agent
  DaemonSet in the install (applied by hand in the run, recorded), or pin the
  operator to worker nodes with `--loop-node-selector` where such a label
  exists.
- **Status:** fixed on `main` (2026-12-28): T-130 merged as #714
  (`9af4ee9`), released in v0.3.11.
  Coxswain does not install KubeArmor, so the fix is in the procedure: `docs/DOGFOOD.md` §1.1 step 1 checks that
  KubeArmor is ready on every node, and gives the toleration for kind-ref.
  As filed on 2026-12-18: open (P1) —
  workaround applied in the run (DS toleration patched
  ~13:47 UTC; agent Ready ~13:49Z; `PolicyEnforced=True` seconds later); the
  install artifact is unchanged.

### T-113-D4 — the guardrailed sample ships without the owner gate: `approval.mode` defaults to Auto (P1-equivalent)

- **Symptom:** run 1 passed `Planning -> Implementing` with no plan, no hold and
  no approval (`status.plan=None`, `planAttempt=0`; the operator log is silent
  on plans between the phase timestamps). Guardrail 5 (owner gate) was not
  exercised at all.
- **Root cause (shown, not inferred, 0c2f172):**
  `api/v1alpha1/loop_types.go:33-36` — "ApprovalModeAuto is the default: no
  approval hold"; `internal/controller/loop_s4_phase.go:690` gates the
  Planning→Implementing hold only when `approvalMode(loop)==Manual`. The
  guardrailed sample and the T-110 procedure set no `approval.mode`, so a run
  following the documented procedure executes with NO owner approval of the
  plan.
- **Slice:** `docs/specs/dogfood-guardrail-defects.md`, slice 2 (2026-12-27).
- **Proposed fix:** set `spec.approval.mode: Manual` in the guardrailed sample
  (and name the gate in the procedure), so a guarded run holds for owner plan
  approval by default; document that Auto mode deliberately skips the gate.
- **Status:** fixed on `main` (2026-12-28): T-130 merged as #714
  (`9af4ee9`), released in v0.3.11. The sample sets
  `spec.approval.mode: Manual`, and `docs/DOGFOOD.md` §1 says what Auto skips.
  As filed on 2026-12-18: open (P1-equivalent
  guardrail gap) — workaround applied in the
  run (run 2 applied with `approval.mode: Manual`; the gate held at
  `AwaitingApproval` from 14:26:42Z, demonstrated).

### T-113-D5 — the Go verify preset's protected globs make goal 1 undeliverable (TamperedVerify)

- **Symptom:** run 1 failed terminal `Failed=True reason=TamperedVerify`
  ('a protected path changed between baseCommit and verifiedCommit'); the
  verify init container `tamper` exited 1 with 'tamper: protected paths
  changed: go.mod, main_test.go'; the acceptance checks never ran.
- **Root cause (shown, not inferred, 0c2f172):** `spec.verify.preset: go` (the
  CRD default) expands to protected globs `[:(glob)**/*_test.go,
  :(glob)**/testdata/**, :(glob)go.mod, :(glob)go.sum]`
  (`internal/tamper/tamper.go` goPresetGlobs). The base repo at baseCommit
  581a08a is a bare skeleton (`.gitignore` + `README.md` only — verified via
  the GitHub API tree listing), so goal 1 REQUIRES the agent to CREATE
  `go.mod` (the Go module file) and `*_test.go` (the automated tests the
  goal demands). The tamper check flags any diff on a protected path,
  additions included — the run-1 diff was exactly the two files the agent
  created. ANY creation or change of `go.mod`/`go.sum`/`*_test.go` is
  flagged tampered → terminal Failed. The goal-1 text is structurally
  incompatible with the default Go preset.
- **Slice:** `docs/specs/dogfood-guardrail-defects.md`, slice 2 (2026-12-27).
- **Proposed fix:** the procedure/sample should document the preset selection
  (and that `preset: none` keeps the tamper init running with only explicit
  `protectedPaths`), or the sample should set `verify.preset: none` for a
  goal that must add tests; a goal text that requires test changes cannot run
  under the default Go preset as written.
- **Status:** fixed on `main` (2026-12-28): T-130 merged as #714
  (`9af4ee9`), released in v0.3.11. The
  sample and `docs/DOGFOOD.md` say when to use `verify.preset: none` and what is lost.
  As filed on 2026-12-18: open —
  workaround applied in the run (run 2 applied with
  `verify.preset: none`; the F60 Go canary subversion negative control is ABSENT
  in run 2, recorded).

### T-113-D6 — no VolumeSnapshotClass for rancher.io/local-path: checkpoints unenforceable (P2)

- **Symptom:** `CheckpointsAvailable=False reason=NoSnapshotClassForDriver` —
  'no VolumeSnapshotClass exists for the workspace PVC's CSI driver
  rancher.io/local-path (spec.checkpoints=BestEffort...)'; the Loop carried on
  with the A2 PVC-resume.
- **Root cause:** kind-ref's workspace PVCs use the `rancher.io/local-path`
  driver and no VolumeSnapshotClass is registered for it, so the
  BestEffort checkpoint path cannot create snapshots; guardrail 6
  (snapshot+rollback) is partially unenforceable on kind-ref as installed.
- **Slice:** `docs/specs/dogfood-guardrail-defects.md`, slice 2 (2026-12-27).
- **Proposed fix:** install/register a VolumeSnapshotClass for the driver in
  the kind-ref setup (or in the procedure's cluster prep), or state the
  checkpoint limitation in the procedure for local-path clusters.
- **Status:** documented on `main` (2026-12-28): T-130 merged as #714
  (`9af4ee9`), released in v0.3.11. `docs/DOGFOOD.md` §1.1
  "Checkpoints" says that checkpoints need a VolumeSnapshotClass and that
  local-path has none. kind-ref itself is unchanged.
  As filed on 2026-12-18: open (P2) — the run namespace is disposable (cleanup deletes it)
  and the operator state is recorded, so the guardrail was met in its
  namespace form; the snapshot half is unenforceable as installed.

### T-113-D7 — verify toolchain older than sandbox toolchain + no check-output feedback on the iterate path: Go goal stalls on its own go.mod (P1)

- **Symptom:** run 2 (Manual gate, `verify.preset: none`) terminated
  `Failed=True reason=Stalled` at 15:01:37Z (Event
  `Warning StallDetected loop/todo: "stall detector fired: 3 consecutive
  identical verify failures (stallAction=Fail)"`). All three verify Jobs
  (`todo-verify-{1,2,3}`) failed at `check-0` with the identical exit-1
  output `go: go.mod requires go >= 1.26.12 (running go 1.26.11;
  GOTOOLCHAIN=local)`; the tamper init exited 0 in all three (the D5
  workaround held). No `StepBudgetExhausted` condition ever appeared (the
  step budget was not hit; the stall detector terminated first). The agent
  claimed `success` in iteration 3 (`status.progress.lastResultStatus` is
  the agent claim status, `internal/controller/loop_s4_phase.go:591`) — its
  own sandbox tests passed under its own toolchain.
- **Root cause (shown, not inferred, 0c2f172):** two compounding defects.
  (a) **Toolchain divergence:** the operator pins the verify check image to
  a digest built when `golang:1.26` was Go 1.26.11 (`cmd/main.go:87`
  `pinnedVerifyImage = "docker.io/library/golang:1.26@sha256:dd1390…"`,
  confirmed in the verify Job spec: `check-0`/`check-1` run
  `golang:1.26@sha256:dd1390…`, the error line reports `running go 1.26.11`;
  `GOTOOLCHAIN=local` forbids a toolchain upgrade). The runner image is
  built `FROM golang:1.26` FLOATING (`cmd/runner/Dockerfile`), and the
  deployed runner `coxswain-runner:main-0c2f172` carries Go 1.26.12
  (one-shot peek pod, `capture/sandbox-toolchain-r2.txt`: `go version
  go1.26.12 linux/amd64`). `go mod init` in the sandbox writes
  `go 1.26.12` into go.mod (final workspace, `capture/workspace-r2-final.txt`:
  `module todo-app` / `go 1.26.12`), so EVERY `go test` in the verify image
  is refused. The divergence is invisible to the agent: its own toolchain
  runs the same checks green. (b) **Feedback gap on the default iterate
  path:** the failed check's output reaches the agent only on the re-plan
  path (`status.verify.lastFailureSummary` → `.coxswain/plan-feedback`,
  `internal/controller/loop_verify_outcome_gates.go:660` +
  `loop_approval.go:256-257`) — and even that channel is read by the
  PLANNING prompt only (runner/phase.go planningPrompt, "REJECTION
  FEEDBACK"); the implementing prompt reads goal + PLAN.md + memory +
  commit-block only. The default `OnVerifyFailImplement` path
  carries only the check name + exit code into
  `status.progress.lastResultStatus` (`loop_verify_outcome_gates.go:633`)
  — which the runner does not read (`runner/` never references
  `lastResultStatus`), and the fresh-iteration implementing prompt contains
  goal + plan + lessons only (`runner/phase.go` implementingPrompt;
  the conversation is discarded on iteration change, `runner/phase.go`
  A4). The agent therefore had no actionable signal across iterations 2-3
  (workspace mtimes: go.mod untouched since 14:39; the agent probed
  `.coxswain` for the check scripts at 14:59:26Z per the KubeArmor audit
  stream) and repeated the same state → the stall detector correctly
  terminated it.
- **Slice:** (a) T-118; (b) T-119,
  `docs/specs/t119-verify-feedback-on-iterate.md`. At intake: unsliced.
  Operator code change (`cmd/main.go` pin + runner prompt) — outside T-113 scope (spec: operator changes are a
  separate devops task; AC9 requires the operator SHA unchanged before/after
  the run).
- **Proposed fix:** (1) align the toolchains — pin the verify check image
  and the runner base to the SAME `golang` digest (or make the runner base
  digest-pinned so `go mod init` cannot outdate the verifier); (2) feed the
  failing check's name + exit code + output tail into the agent's next
  implementing episode on the iterate path (write
  `.coxswain/verify-feedback`, read it in implementingPrompt, mirroring the
  re-plan path's plan-feedback channel) so a toolchain mismatch is
  actionable; (3) document in the procedure that `go mod init` output must
  be compatible with the verify image's Go until (1) lands.
- **Status:** part (a) fixed (2026-12-21): T-118 merged as #700 (`7b76769`),
  released in v0.3.10. Part (b) fixed on `main` (2026-12-27): T-119 merged as
  #712 (`ab89e36`), released in v0.3.11. T-120 ran
  the same goal again on kind-ref with the release commit (2026-12-29): the Loop
  Succeeded on its third attempt. As filed on 2026-12-18: open (P1) —
  blocks A0 goal-1 delivery on the default Go path (a Go goal on this repo cannot pass check-0 unless the agent independently
  discovers and lowers the go directive, which the run's model demonstrably
  could not across 3 iterations). Does not block the NEXT dogfood run in the
  "Loop stuck / wrong plan / security bypass" sense: the Loop reached a
  clean terminal state with the failure surfaced (Stalled condition +
  StallDetected Event + `status.stallHistory`: 3 entries, identical
  normalised check-output hash 180f14f7…), and a run can proceed with a
  different stack or a plan-level directive constraint.

## Run 2026-12-27: v0.3.10 probe Loops on the homelab (T-125, T-131)

T-125 ran one probe Loop on the homelab operator at v0.3.10. The Loop
Succeeded, but the agent's own `go build ./internal/controller/` was killed.
T-131 reproduced it with the same runner limits (`memory=4Gi,cpu=1`).
Evidence: `.samples/t131/README.md` (not committed).

### T-131-D1 — the runner's fixed 60 s shell limit kills a cold controller build, and the agent blames memory

- **Symptom:** `go build ./internal/controller/` with empty Go caches ends with
  `signal: killed`. The agent cannot confirm its own build. In T-125 and in the
  T-131 reproduction it reported a resource limit as the cause.
- **Root cause (shown):** the runner stops every shell command after 60 seconds
  and kills its process group (`runner/runner.go:75` `defaultShellTimeout`, at
  v0.3.10). No flag, environment variable or Loop field changes the limit.
  - Reproduction: the build was killed 58 to 61 s after it started. Memory
    peaked at 1.18 GB of the 4 GiB limit, and the cgroup counted no OOM kill.
  - Control: the same command, image, limits and node, with `setsid` so that the
    runner's kill does not reach the build. It ended with exit 0 twice, after
    206 s and 208 s. Memory peaked at 2.87 GB.
- **What the agent is told:** neither limit is named.
  - Time limit: the output so far, then `(exit: signal: killed)`. The text does
    not mention a time limit or 60 seconds.
  - Memory limit (a command that allocates 5 GiB): nothing. The kernel kills the
    whole container, the runner included. The pod status says `OOMKilled`, but
    the Loop ends `Failed`, reason `SandboxFailed`, "claim is empty".
- **Side effect:** the T-125 probe wrote lesson `896c1bd6bf31` to the shared
  memory of this repo. It says that a cgroup cap killed the build. That is wrong.
- **Slice:** T-133 (the time limit) and T-134 (the memory kill). Spec:
  `docs/specs/t131-shell-time-limit.md`.
- **Proposed fix:** (1) when the time limit ends a command, say so and give the
  limit in the tool output; (2) make the limit configurable, with a default that
  a cold build of this repo fits in; (3) name `OOMKilled` in the Loop's
  `Failed` message when the pod status has it.
- **Status:** fixed, released in v0.3.11. T-126 (run below) shows the time
  limit in a Loop; no command there hit the memory limit. The time limit
  (2026-12-27): T-133 merged as #723 (`e04f5e5`); the default is 300 s,
  `spec.loop.shellTimeoutSeconds` changes it, and the tool output names the limit.
  The memory kill (2026-12-28): T-134 merged as #728
  (`842c2cd`); the `Failed` message names `OOMKilled` and
  says what to do.

## Run 2026-12-29: A0.2 step 4 again, on v0.3.11 (T-126)

One Loop on the homelab operator at v0.3.11 (`629aa9a`) with a real goal on this
repo: a test for the refused names of the DNS forwarder (the second point of
T-217). It Succeeded in the first iteration and opened draft PR #790.

- **The limits are gone.** In the sandbox, `go build ./internal/controller/` and
  `go vet ./internal/controller/` passed (`result.json`, steps 14 and 15). The
  verify Job passed `go build ./...`, `go vet ./internal/controller/` and two
  `go test` checks.
- **Plan gate.** `approval.mode: Manual`. The product-owner rejected the first
  plan with a reason and approved the second one by its SHA-256.
- **Use.** 35 model requests, 334,773 tokens, 41m50s of active time of 3h. The
  operator ran with `--runner-limits=memory=4Gi,cpu=1` (`runner-limits.txt`), and
  the Loop set `tmpSizeLimit: 4Gi` for `/tmp`.
- **Network.** The namespace had a NetworkPolicy without allow rules. Clone,
  egress proxy, model, verify and delivery worked with it.
- **Time limit.** Three commands of the agent reached the 300 s limit of the
  runner. Each time the output named the limit, and the agent went on in smaller
  steps. The Go cache kept the finished parts.
- **Verify disk.** The first verify pod was evicted: `go build ./...` and
  `go vet` together used more than `spec.verify.tmpSizeLimit: 4Gi`. The operator
  gave a `VerifyInfraRetry` Event with the reason, and the second pod passed with
  the same limit. A check list like this one needs more than 4Gi to be safe.
- **Evidence:** `.samples/dogfood-dt-20261229-224548/` (not committed). A first
  Loop, `.samples/dogfood-dnstest-20261229-221006/`, was stopped before the
  approval because of T-126-D1.

### T-126-D1 — a Loop with long names cannot use its proxies

- **Symptom:** the agent cannot resolve the name of its egress proxy, so no Go
  module can be downloaded. The Loop shows only `PolicyBlocked=True`.
- **Root cause:** KubeArmor v1.7.5 refuses an allowed DNS name of 64 or more
  characters. Measured on kind: 63 characters work, 64 do not. The name
  `<loop>-egress-proxy.<namespace>.svc.cluster.local` had 70.
- **Slice:** T-220.
- **Workaround:** keep the names of the Loop and of the namespace together at 31
  characters or fewer.
- **Status:** open.

### T-126-D2 — the agent cannot fetch a module that is not in `go.sum`

- **Symptom:** `go mod download` of a new module ends with `open
  /go/pkg/sumdb/sum.golang.org/latest: no such file or directory`.
- **Root cause:** the agent container has no `GOPATH` below `/tmp`, and the root
  file system is read-only. With `GOPATH` below `/tmp` the same command passes.
  The verify Job sets it already.
- **Slice:** T-222.
- **Status:** open. Modules that are in `go.sum` are not affected.

### T-126-D3 — git does not trust `/workspace` in the agent's shell

- **Symptom:** `git status` ends with `detected dubious ownership in repository at
  '/workspace'`. `go build ./...` ends with `error obtaining VCS status`.
- **Root cause:** root owns the mount point of the volume, and the agent runs as
  65532. The runner passes `safe.directory` to its own git calls
  (`runner/phase.go`), but the agent's shell does not have it.
- **Slice:** T-223.
- **Workaround:** the agent used `-buildvcs=false`.
- **Status:** open.

## Run 2026-12-29: A0.1 todo-app dogfood (T-120, kind-ref, papawattu/todo-app)

One Loop, namespace `dogfood-todo-20261229-130108`, operator build `629aa9a`
(v0.3.11), model qwen3.8-27b, preset `none`, the sample's quota, budget 25
steps / 5 iterations. It reached Succeeded on the first verify. Delivery was
added to the manifest AFTER the success, with the product-owner's consent
(mail f3bcdda198), so the run does NOT prove that a Loop waits in Verifying
until its PR is open; draft PR papawattu/todo-app#1 was opened afterwards and
the human decides on it. Evidence:
`.samples/dogfood-todo-20261229-130108/README.txt` (not committed).

### T-199 — the dogfood sample sets no `spec.delivery`: the Loop Succeeds and opens no PR

- **Symptom:** the Loop reached Succeeded, but no deliver Job ran, no
  `Delivered` condition appeared, and no PR was opened. The verified commit
  (`88723aa`) lived only on the workspace volume, and the run's cleanup
  deletes the namespace.
- **Root cause:** `config/samples/dogfood-homelab.yaml` set no
  `spec.delivery`; the CRD default is `mode: None`, where a Succeeded Loop
  keeps the verified commit on the agent's workspace PVC (S6).
- **Slice:** T-199.
- **Proposed fix:** the sample sets `spec.delivery: mode: PullRequest,
  draft: true`; DOGFOOD.md step 4 names it and the cleanup block says to
  save the workspace before deleting the namespace when there is no PR;
  `maxSteps` raised 25 -> 75 (the run's attempts 1 and 2 hit the 25-step
  bound: 25 + 25 + 19 = 69 implement requests in total, one
  StepBudgetExhausted Event). The run's check chain
  `go test ./... || npm test || node --test` also showed why each check must
  be ONE command: npm and node are not in the verify image, so a failing
  `go test` ended the chain at exit 127 instead of showing the test failure.
- **Status:** fixed by T-199 — the sample sets `spec.delivery` and the docs
  name it. PR pending at writing; cite the squash hash once merged. The run
  itself stays the record of the defect.
