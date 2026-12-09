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
- **Status:** in progress (builder-1).

### T-20 — verify scratch is a fixed 1Gi; `go build ./...` is evicted

- **Symptom:** `go build ./...` of this repo is evicted during verify
  (disk-pressure eviction in the verify Job).
- **Root cause:** each verify check's scratch `emptyDir` is a fixed 1Gi.
- **Slice:** T-20.
- **Proposed fix:** size the verify scratch (a size limit on the emptyDir /
  a larger default) to the workload, or move the build to a volume with a
  real limit.
- **Status:** open (cox-builder-1).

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
- **Status:** in progress (builder-2).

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
  approved and with devops for merge.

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
- **Status:** open.

### T-29 — PLAN.md cut at 4 KiB with no marker

- **Symptom:** a plan is truncated mid-document with no indication it was
  cut (T-20's second plan reached approval missing its tests section).
- **Root cause:** the runner cuts PLAN.md at 4 KiB with no marker.
- **Slice:** T-29.
- **Proposed fix:** mark a truncated plan (and/or raise or make configurable
  the 4 KiB cut), so an approved plan is never silently incomplete.
- **Status:** open.
