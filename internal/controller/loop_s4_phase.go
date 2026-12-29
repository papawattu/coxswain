/*
Copyright 2026 papawattu.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on the "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the code for the distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// S4 (TDD-PLAN A. "Runner as phase driver", operator side; R19 OS1/OS5/OS8):
// the ADR-0004 claim reader + the phase machine advance.
//
// The channel (ADR-0004, precisely): the runner (the reference agent) is
// ONE-SHOT per desired phase. It reads .coxswain/desired-phase (written by
// the operator's phase-init container), does that phase's work, and exits —
// writing its claim to /dev/termination-log (the kubelet-capped 40-char
// termination message), as a strict JSON object:
//
//	{"observedPhase":"Implementing","status":"success","blockedReason":""}
//
// Exit code 0 = the phase completed the operator's ask; exit code 1 = the
// phase ended blocked (the message still carries status:"blocked"). The agent
// container runs with the sandbox pod's restartPolicy (the agent-sandbox CR
// default), so the kubelet leaves the agent container Terminated when it
// exits (no in-place restart of the one-shot runner; a restarted container's
// last claim is carried in LastTerminationState, which the live reader falls
// back to) and the message stays readable until the operator recreates the
// pod (the per-phase recycle).
//
// Why one container run per phase (the handoff question): the termination
// message is ONE-SHOT per container run (it is written at exit, and a
// restart would replace it). A long-lived runner daemon could not signal
// each phase through it. The simplest status-surfaced mechanism is therefore
// ONE CONTAINER RUN PER PHASE: the operator writes the desired phase, the
// runner executes exactly that phase and exits with the claim, and the
// operator (reading the claim via the APIReader path) advances status.phase
// by one step (the existing nextPhase table, unchanged) and recreates the
// sandbox pod with the next phase (a new emptyDir per phase run — the
// model-context continuity across phases is the S3/S4 runner's in-pod
// conversation file, which a phase-boundary pod recycle discards: the
// reference runner re-plans/re-implements from the repo, not from a warm
// conversation, and the plan survives as PLAN.md in the workspace). This is
// the same D38 pattern as the S3 baseCommit read (init container termination
// message via the APIReader), with no exec, no kubelet ReadFile, and no new
// RBAC (pods/status get is covered by the existing pod verbs).
//
// ADR-0005: the claim is NEVER a gate input. It is size-limited (the kubelet
// caps the message; the reader bounds the read anyway), strict-parsed (a
// malformed message is rejected — logged, not acted on), and the ONLY thing
// the operator does with it is the pure nextPhase match (reported phase ==
// the immediate-next phase after status.phase). No gate reads the claim's
// status or blockedReason; those ride into status.progress (OS1) for
// observability only.
package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// agentContainerNameS4 is the sandbox pod's agent container name (the claim
// reader finds it by this name; the pod builder sets the same name). Kept
// local to this file so the reader has one named reference (the builder and
// the envtest fixture share the literal; goconst allows it to appear in
// three files).
const agentContainerNameS4 = "agent"

// s4ClaimMaxBytes bounds the claim read (ADR-0005 size hygiene). The kubelet
// already caps /dev/termination-log (4096 bytes; the status termination
// message is capped similarly), but the reader bounds its own parse so a
// future kubelet cap change cannot blow the operator's memory or feed a
// pathological string into strict parsing. The cap is generous for the
// strict-JSON claim shape: the observedPhase value is a fixed enum word, the
// status is success/blocked, and the blockedReason is a one-line summary the
// runner itself bounds.
const s4ClaimMaxBytes = 4096

// PhaseClaim is the operator's parsed view of the runner's ADR-0004 claim
// (the agent container's termination message, strict JSON).
type PhaseClaim struct {
	// ObservedPhase is the phase the runner reports having executed (the
	// input to the nextPhase match, B1). Validated against the operator's
	// LoopPhase enum on the advance path (a claim naming an unknown phase is
	// a no-op, not an error).
	ObservedPhase coxv1alpha1.LoopPhase `json:"observedPhase"`
	// Status is the runner's result status for the phase (success/blocked).
	// OS1 only — never a gate input.
	Status string `json:"status"`
	// BlockedReason is the runner's one-line reason when Status is blocked.
	// OS1 only — never a gate input.
	BlockedReason string `json:"blockedReason,omitempty"`
	// Iteration is the .coxswain/iteration the runner read (the operator's
	// iteration marker file). OS1 only.
	Iteration int `json:"iteration,omitempty"`
	// S5a (B3): the runner's committed-head SHA (40-hex) for a completed
	// Implementing run. The operator strictly validates the shape on the
	// advance path and pins it to status.currentVerify.verifiedCommit on the
	// Implementing -> Verifying advance (the verify Job checks out exactly
	// this SHA, D11). A missing/malformed headCommit blocks the advance
	// (ADR-0005: no evidence, no advance).
	HeadCommit string `json:"headCommit,omitempty"`
	// B3 (PLAN-BETA / PLAN.md Phase 4): true when the runner's Planning run
	// detected a PLAN CHANGE (the fresh PLAN.md's SHA-256 does not match the
	// approved hash the operator wrote to .coxswain/plan-hash). It is a CLAIM
	// (ADR-0005): the operator uses it as a SIGNAL to clear the PlanApproved
	// condition (re-enter the hold), not as an authoritative gate input (the
	// operator's own read of the condition + phase is the gate input). An
	// absent field (pre-B3 runners) is false (no plan change detected).
	PlanChanged bool `json:"planChanged,omitempty"`
	// I93 (R28 P1): planMismatch, when present, must be a boolean (the
	// runner's plan-hash-mismatch signal at Implementing start). An absent
	// field (pre-I93 runners) is false (no mismatch detected).
	PlanMismatch bool `json:"planMismatch,omitempty"`
	// planAttempt is the .coxswain/plan-attempt the runner read (the operator's
	// plan-attempt marker file). OS1 only — never a gate input. The guard in
	// advancePhaseFromClaim uses it to reject a stale Planning success claim
	// from a prior attempt (I42b). An absent field (pre-I42b runners) is 0,
	// which matches a fresh Loop's status.planAttempt (also 0) — the guard is
	// a no-op for runners that do not echo the marker.
	PlanAttempt int `json:"planAttempt,omitempty"`
	// P5b (PLAN-PHASE5.md: "the claim carries only a lessonsAvailable boolean
	// (present on disk)"): true when the runner wrote .coxswain/lessons.json on
	// the workspace volume for this run. The lessons FILE is the transport;
	// this boolean is the operator's gate input for the memory-writer Job (the
	// Job is created only for a terminal Loop whose claim says lessons are
	// present — no retroactive writes for old terminal Loops that produced no
	// lessons). An absent field (pre-P5b runners) is false: no lessons
	// proposed, no writer Job.
	LessonsAvailable bool `json:"lessonsAvailable,omitempty"`
	// HandoffAvailable: the handoff file is on the workspace. An absent field
	// (an older runner) is false: no handoff-read Job.
	HandoffAvailable bool `json:"handoffAvailable,omitempty"`
	// TerminationKey is the identity of the termination the live reader read
	// the claim from (I47 follow-up): "<pod UID>/<container name>/<the
	// termination's FinishedAt>". The key deliberately does NOT include a
	// RestartCount-derived "incarnation": the kubelet raises RestartCount only
	// when it starts a NEW container instance, so during the CrashLoopBackOff
	// Waiting after a run exits, RestartCount still equals the exited instance's
	// count, and a RestartCount-derived incarnation flips between the
	// State.Terminated read and the LastTerminationState fallback read of the
	// SAME termination (counting one termination twice). FinishedAt is stable
	// across the State.Terminated and LastTerminationState reads of the same
	// termination and changes for each new termination, so it is the dedupe key
	// of the PhaseBlocked bounded count (a re-read of the same termination is the
	// same claim — the live reader falls back to the agent container's
	// LastTerminationState while the restarted agent runs — and must not
	// count again; a new termination is a new attempt). Empty on claims that
	// did not come from the live reader (test fakes); an empty key compares
	// equal to a stored empty key, so such claims dedupe the same way.
	TerminationKey string
}

// pausedConditionResumeTime returns the LastTransitionTime of the Paused
// condition when it is False with reason "Resumed" (the resume time), or
// nil otherwise. Used by the claim reader to discard a stale claim whose
// FinishedAt predates the resume (I93 R30 P1: a resume must not advance
// on a claim from before the pause).
func pausedConditionResumeTime(loop *coxv1alpha1.Loop) *metav1.Time {
	for i := range loop.Status.Conditions {
		c := &loop.Status.Conditions[i]
		if c.Type == coxv1alpha1.PausedCondition &&
			c.Status == metav1.ConditionFalse &&
			c.Reason == "Resumed" {
			t := c.LastTransitionTime
			return &t
		}
	}
	return nil
}

// parsePhaseClaim strict-parses a termination message into a PhaseClaim
// (ADR-0005). It rejects: a nil/oversized message, a non-JSON message, a
// JSON non-object, and a claim with no observedPhase. A malformed claim is
// an error the caller LOGS (it is never acted on and never gates — ADR-0005);
// the caller requeues so a transient/truncated write is retried.
func parsePhaseClaim(msg string) (*PhaseClaim, error) {
	s := strings.TrimSpace(msg)
	if s == "" {
		return nil, fmt.Errorf("claim is empty")
	}
	if len(s) > s4ClaimMaxBytes {
		return nil, fmt.Errorf("claim exceeds %d bytes (got %d)", s4ClaimMaxBytes, len(s))
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return nil, fmt.Errorf("claim is not a strict JSON object: %w", err)
	}
	var claim PhaseClaim
	var op string
	if v, ok := raw["observedPhase"]; ok {
		if err := json.Unmarshal(v, &op); err != nil {
			return nil, fmt.Errorf("claim.observedPhase is not a string: %w", err)
		}
	}
	if v, ok := raw["status"]; ok {
		if err := json.Unmarshal(v, &claim.Status); err != nil {
			return nil, fmt.Errorf("claim.status is not a string: %w", err)
		}
	}
	if v, ok := raw["blockedReason"]; ok {
		if err := json.Unmarshal(v, &claim.BlockedReason); err != nil {
			return nil, fmt.Errorf("claim.blockedReason is not a string: %w", err)
		}
	}
	if v, ok := raw["iteration"]; ok {
		var it int
		if err := json.Unmarshal(v, &it); err != nil {
			return nil, fmt.Errorf("claim.iteration is not an integer: %w", err)
		}
		claim.Iteration = it
	}
	// S5a (B3): headCommit, when present, must be a strict 40-hex commit SHA
	// (the operator pins it to status.currentVerify.verifiedCommit on the
	// Implementing -> Verifying advance; a malformed value is a malformed
	// claim, not a pin). An absent headCommit is valid (pre-S5a runners and
	// non-Implementing phases carry none).
	if v, ok := raw["headCommit"]; ok {
		if err := json.Unmarshal(v, &claim.HeadCommit); err != nil {
			return nil, fmt.Errorf("claim.headCommit is not a string: %w", err)
		}
		if claim.HeadCommit != "" && !isCommitSHA(claim.HeadCommit) {
			return nil, fmt.Errorf("claim.headCommit %q is not a 40-hex commit SHA", claim.HeadCommit)
		}
	}
	// B3 (PLAN-BETA / PLAN.md Phase 4): planChanged, when present, must be a
	// boolean (the runner's plan-change signal). An absent field (pre-B3
	// runners) is false (no plan change detected).
	if v, ok := raw["planChanged"]; ok {
		if err := json.Unmarshal(v, &claim.PlanChanged); err != nil {
			return nil, fmt.Errorf("claim.planChanged is not a boolean: %w", err)
		}
	}
	// I93 (R28 P1): planMismatch, when present, must be a boolean (the
	// runner's plan-hash-mismatch signal at Implementing start). An absent
	// field (pre-I93 runners) is false (no mismatch detected).
	if v, ok := raw["planMismatch"]; ok {
		if err := json.Unmarshal(v, &claim.PlanMismatch); err != nil {
			return nil, fmt.Errorf("claim.planMismatch is not a boolean: %w", err)
		}
	}
	// I42b: planAttempt, when present, must be a non-negative integer (the
	// runner's echo of the .coxswain/plan-attempt marker). An absent field
	// (pre-I42b runners) is 0, which matches a fresh Loop's status.planAttempt.
	if v, ok := raw["planAttempt"]; ok {
		var pa int
		if err := json.Unmarshal(v, &pa); err != nil {
			return nil, fmt.Errorf("claim.planAttempt is not an integer: %w", err)
		}
		if pa < 0 {
			return nil, fmt.Errorf("claim.planAttempt is negative: %d", pa)
		}
		claim.PlanAttempt = pa
	}
	// P5b: lessonsAvailable, when present, must be a boolean (the runner's
	// no-lessons report: the .coxswain/lessons.json file's presence on the
	// workspace). An absent field (pre-P5b runners) is false — the SAME
	// shape as a current runner's honest no-lessons report (the operator
	// cannot distinguish the two; both are "no lessons file this run"),
	// which is exactly the gate's contract: the field rides the claim
	// (strict-JSON parse, like headCommit/planChanged), and the memory-writer
	// Job's eligibility reads the claim's field (persisted into
	// status.progress), not the operator's own inference.
	if v, ok := raw["lessonsAvailable"]; ok {
		if err := json.Unmarshal(v, &claim.LessonsAvailable); err != nil {
			return nil, fmt.Errorf("claim.lessonsAvailable is not a boolean: %w", err)
		}
	}
	if v, ok := raw["handoffAvailable"]; ok {
		if err := json.Unmarshal(v, &claim.HandoffAvailable); err != nil {
			return nil, fmt.Errorf("claim.handoffAvailable is not a boolean: %w", err)
		}
	}
	claim.ObservedPhase = coxv1alpha1.LoopPhase(op)
	// Review P3: the claimed phase must be one the runner can claim
	// (Planning / Implementing / Verifying). nextPhase maps (phase, claim) ->
	// next for every in-set pair, so an out-of-set claim would otherwise fall
	// through the default case and be silently ignored (a typo'd phase would
	// never surface as an error). Reject it at the parse boundary instead.
	switch claim.ObservedPhase {
	case coxv1alpha1.LoopPhasePlanning, coxv1alpha1.LoopPhaseImplementing, coxv1alpha1.LoopPhaseVerifying:
	default:
		return nil, fmt.Errorf("claim names an invalid observedPhase %q (must be Planning, Implementing, or Verifying)", op)
	}
	return &claim, nil
}

// readPhaseClaim reads the runner's ADR-0004 claim from the sandbox pod's
// AGENT container termination message, via the operator's APIReader path (a
// real, non-cached client — the sandbox pod is NOT in the manager's Pod
// cache, so a cached Get would return NotFound and the claim would be
// silently skipped; the same D38 pattern as the S3 baseCommit read).
//
// It returns:
//   - (*PhaseClaim, nil) when the agent container has terminated with a
//     valid claim message (the caller advances / records progress).
//   - (nil, nil) when the agent has not terminated yet (still running, no
//     status, no pod): the caller requeues. This is the normal path while a
//     phase is executing.
//   - (nil, err) when the agent terminated with a MALFORMED claim (a
//     one-shot runner that crashes without a valid termination message):
//     the caller logs and requeues (bounded: the container stays Terminated,
//     so the retry is cheap and the message will not change until the pod is
//     recreated). A malformed claim is NEVER treated as a phase completion
//     (ADR-0005 fail-closed).
//
// No exec, no kubelet ReadFile, no new RBAC (pods/status get is covered by
// the existing pod verbs).
func (r *LoopReconciler) resolvePhaseClaim(ctx context.Context, loop *coxv1alpha1.Loop) (*PhaseClaim, error) {
	if r.readPhaseClaim != nil {
		return r.readPhaseClaim(ctx, loop)
	}
	return r.readPhaseClaimFromTerminationMessage(ctx, loop)
}

// readPhaseClaimFromTerminationMessage is the default (live) claim read: it
// gets the sandbox pod via the APIReader and reads the agent container's
// terminated status. See readPhaseClaim for the contract.
func (r *LoopReconciler) readPhaseClaimFromTerminationMessage(ctx context.Context, loop *coxv1alpha1.Loop) (*PhaseClaim, error) {
	// I93 R30 P1 (redo4): a resume must not advance on a claim from before
	// the pause. The agent container's termination message survives the
	// Suspended -> Running transition (the pod is not recreated; the
	// container is restarted in place). If the Loop was just resumed (the
	// Paused condition is False/Resumed) and the agent's termination
	// FinishedAt predates the resume, the claim is from the pre-pause run
	// and must not be consumed (the operator would advance the phase on a
	// stale claim before the post-resume runner has even started).
	pausedResumeAt := pausedConditionResumeTime(loop)
	reader := r.apiReader
	if reader == nil {
		// No APIReader wired (a bare test reconciler without
		// SetupWithManager): fall back to the cached client. In a live
		// deployment SetupWithManager always wires the APIReader (the
		// mutation-check spec asserts the cache path is not silently used
		// when the APIReader is available).
		reader = r
	}
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil // the pod does not exist yet (or was deleted): no claim
		}
		return nil, fmt.Errorf("read sandbox pod for phase claim: %w", err)
	}
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name != agentContainerNameS4 {
			continue
		}
		// The claim lives in the agent's termination message. The live
		// state is the current one (the kubelet restarts the agent at most
		// N times under the RestartPolicy the agent-sandbox CR defaults to;
		// the reviewer's P2: fall back to the LAST termination state when the
		// current state is not Terminated — a container that was replaced by a
		// restart carries its last claim in LastTerminationState, and the
		// message is the stable read-back the S3 baseCommit pattern relies on).
		terminated := cs.State.Terminated
		if terminated == nil {
			terminated = cs.LastTerminationState.Terminated
		}
		if terminated == nil {
			// The agent is still running the phase (or has no status yet):
			// no claim yet. Requeue (the phase-init container has written the
			// desired phase and the runner is doing the work).
			return nil, nil
		}
		// I93 R30 P1 (redo4): a resume must not advance on a claim from before
		// the pause. If the Loop was just resumed (the Paused condition is
		// False/Resumed) and the agent's termination FinishedAt predates the
		// resume, the claim is from the pre-pause run and must not be consumed.
		if !terminated.FinishedAt.IsZero() && pausedResumeAt != nil &&
			terminated.FinishedAt.Before(pausedResumeAt) {
			logf.FromContext(ctx).Info("stale claim from before the pause ignored (FinishedAt predates resume)",
				"finishedAt", terminated.FinishedAt.String(),
				"resumeAt", pausedResumeAt.String())
			return nil, nil
		}
		claim, err := parsePhaseClaim(terminated.Message)
		if err != nil {
			// The agent terminated but wrote a malformed/empty claim (it
			// crashed, or the termination log was truncated/overwritten).
			// ADR-0005 fail-closed: this is NOT a phase completion. Return the
			// error so the caller logs + requeues; the container stays
			// Terminated so the retry is cheap and the message is stable.
			return nil, fmt.Errorf(malformedClaimText+": %w", err)
		}
		// The termination's identity (I47 follow-up P1, round 2): pod UID +
		// the agent container + the FinishedAt of the termination the claim was
		// read from. The key deliberately does NOT include a RestartCount-derived
		// "incarnation": the kubelet raises RestartCount only when it starts a NEW
		// container instance, so during the CrashLoopBackOff Waiting after a run
		// exits, RestartCount still equals the exited instance's count, and a
		// RestartCount-derived incarnation flips between the State.Terminated read
		// and the LastTerminationState fallback read of the SAME termination
		// (counting one termination twice). FinishedAt is stable across the
		// State.Terminated and LastTerminationState reads of the same termination
		// and changes for each new termination, so a re-read of this termination
		// (every reconcile while the restarted agent runs, a pod event, an
		// operator restart) is the SAME claim and counts at most once; a new
		// termination (a new FinishedAt, or a recreated pod with a new UID) is a
		// new attempt.
		claim.TerminationKey = string(pod.UID) + "/" + cs.Name + "/" +
			terminated.FinishedAt.UTC().Format(time.RFC3339Nano)
		return claim, nil
	}
	// No agent container status yet (pod created, agent not registered).
	return nil, nil
}

// malformedClaimText starts the claim reader's error and the Failed message.
const malformedClaimText = "agent container terminated with a malformed claim"

// agentTerminatedForClaim returns the agent container's termination when it is
// TERMINATED in the pod's live status (cs.State.Terminated — the same state
// readPhaseClaimFromTerminationMessage reads when the container is done) and
// left no valid claim, and nil otherwise. A runner that ended without an
// enforcement proof is nil too: the kubelet starts it again (ADR-0017). The
// gate uses the live state only: a restarted-and-RUNNING agent that still
// carries a stale empty LastTerminationState (the OOMKill -> restart ->
// recovering sequence seen on cox-builder-1-t-22-1) is NOT a terminated agent
// — it is mid-run and will write a fresh termination for the current phase —
// so the requeue stays. A live Terminated agent's malformed claim is STABLE
// (the container will not write a new one until the pod is recreated), so a
// claim read that errors here must fail the Loop closed (T-24) instead of
// requeueing forever. A pod the read cannot see (no reader, pod absent, a
// transient API error) is NOT evidence of termination: it returns nil and
// the caller keeps the requeue. So does a termination that carries a valid
// claim: this is a second read of the pod, and a restarted container can end
// properly after the first one (T-134). The next pass reads that claim.
func (r *LoopReconciler) agentTerminatedForClaim(ctx context.Context, loop *coxv1alpha1.Loop) (*corev1.ContainerStateTerminated, *corev1.Pod) {
	reader := r.apiReader
	if reader == nil {
		if r.Client == nil {
			return nil, nil
		}
		reader = r
	}
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, pod); err != nil {
		return nil, nil
	}
	cs := agentContainerStatus(pod)
	if cs == nil || cs.State.Terminated == nil {
		return nil, nil
	}
	if pod.DeletionTimestamp != nil {
		return nil, nil // deleted after deletedSandboxPodStep read it: the next pass decides
	}
	if hasPhaseClaim(cs.State.Terminated) || endedWithoutProof(cs.State.Terminated) {
		return nil, nil
	}
	return cs.State.Terminated, pod
}

// agentMemoryAdvice says what to do about an agent container that the kernel
// killed for its memory use, or "" for any other termination (T-134). Only the
// kubelet's reason tells: exit 137 is any SIGKILL. A pinned image that is not
// the runner keeps the default limits: agentPodSpec applies the flags' limits
// only when runnerRuns (T-157).
func (r *LoopReconciler) agentMemoryAdvice(loop *coxv1alpha1.Loop, reason string) string {
	if reason != tamperOOMKilledReason {
		return ""
	}
	if loop.Spec.Agent.Image != "" && !runnerRuns(r, loop) {
		return "the container ran out of memory: make the command use less memory. " +
			"No operator flag raises the memory limit of a Loop that pins spec.agent.image; " +
			"a new Loop with spec.agent.harness gets the limit from --agent-harness <name>=<image>,memory=<quantity>"
	}
	flag := "--runner-limits memory=<quantity>"
	if h := loop.Spec.Agent.Harness; h != "" {
		flag = "--agent-harness " + h + "=<image>,memory=<quantity>"
	}
	return "the container ran out of memory: raise the agent's memory limit (operator flag " + flag +
		"), or make the command use less memory"
}

// failClosedTerminatedClaim applies the T-24 fail-closed decision: the Loop
// is moved to the Failed phase with the SandboxFailed condition naming the
// kubelet's reason, the exit code and the claim error (so `kubectl cox retry` applies), the stale AgentFailed
// condition is cleared (the failure is an infrastructure failure, not an
// agent one), and a Warning Event is recorded. It returns true when the
// status was mutated (the caller folds this into its `changed` flag). It is a
// helper extracted from advancePhaseFromClaim to keep that function under the
// gocyclo 30 limit; the no-requeue terminal return stays in the caller.
func (r *LoopReconciler) failClosedTerminatedClaim(loop *coxv1alpha1.Loop, pod *corev1.Pod, term *corev1.ContainerStateTerminated, claimErr string) bool {
	msg := malformedClaimText + " ("
	if term.Reason != "" {
		msg += "reason " + term.Reason + ", "
	}
	msg += fmt.Sprintf("exit %d): ", term.ExitCode) +
		truncate(200, strings.TrimPrefix(claimErr, malformedClaimText+": "))
	if advice := cmp.Or(r.agentMemoryAdvice(loop, term.Reason), oldRunnerAdvice(pod, term.ExitCode)); advice != "" {
		msg += "; " + advice
	}
	return r.failLoopForSandbox(loop, msg)
}

// failLoopForSandbox ends the Loop as Failed with reason SandboxFailed, so that
// `kubectl cox retry` applies. The retry reads the phase to resume from the episode
// key, so the key is set here, as applySandboxFailure does.
func (r *LoopReconciler) failLoopForSandbox(loop *coxv1alpha1.Loop, msg string) bool {
	if loop.Status.Agent == nil {
		loop.Status.Agent = &coxv1alpha1.AgentStatus{}
	}
	loop.Status.Agent.InfraEpisode = sandboxRunKey(loop)
	setCondition(loop, string(coxv1alpha1.LoopPhaseFailed), metav1.ConditionTrue,
		sandboxInfraFailedCondition, msg)
	clearCondition(loop, sandboxFailedCondition)
	loop.Status.Phase = coxv1alpha1.LoopPhaseFailed
	loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseFailed
	bumpLoopCompletion("failed", "sandbox_infra")
	if r.Recorder != nil {
		r.Recorder.Event(loop, corev1.EventTypeWarning, sandboxInfraFinalEventReason, msg)
	}
	return true
}

// PhaseGate is the OS8 phase-gate seam: it decides whether the phase machine
// may advance from current to next. The S4 build ships exactly one
// implementation (autoApprovePhaseGate, option B — no approval gate); a
// future approval hold or observer-proposed hold plugs in here without
// rewriting nextPhase. A nil gate on the reconciler is treated as auto-
// approve (the advance proceeds), so a bare test reconciler without a wired
// gate keeps the existing B1 advance behaviour.
type PhaseGate interface {
	// Allow reports whether the transition current -> next may proceed.
	// allow=false holds the Loop in current (no Event, no advance); the
	// operator requeues and re-asks once the hold clears.
	Allow(loop *coxv1alpha1.Loop, current, next coxv1alpha1.LoopPhase) (allow bool, reason string)
}

// autoApprovePhaseGate is the S4 phase gate (option B: NO approval gate).
// The owner's bar is Planning -> Implementing -> Verifying with no Awaiting
// Approval hold, so every advance is allowed. It exists so (a) the gate
// seam is exercised and (b) a later hold (e.g. the Phase-4 approval gate,
// or an observer-proposed hold) replaces it without touching the advance
// code.
type autoApprovePhaseGate struct{}

// Allow always allows (option B). The reason is empty (an allow has no
// reason to record).
func (autoApprovePhaseGate) Allow(_ *coxv1alpha1.Loop, _, _ coxv1alpha1.LoopPhase) (bool, string) {
	return true, ""
}

// phaseAdvancedReason is the stable Event reason the operator emits on a
// FORWARD phase transition (OS5, R19: "stable reasons, e.g. PhaseAdvanced").
// The reason is a fixed string (documented as an API); the message carries
// the from/to phases. The verify ITERATE (Verifying -> Implementing) is
// distinct: it emits verifyIteratedReason (PhaseIterated, loop_verify_job.go)
// — an iterate is not a forward advance.
const phaseAdvancedReason = "PhaseAdvanced"

// claimPhaseForAdvance maps the runner's claim (ADR-0004) to the phase the
// B1 nextPhase match compares against. The runner reports the phase it
// EXECUTED (the current phase), never the next phase: a success claim for the
// current phase COMPLETES that phase, so the match runs against its
// successor (Planning -> Implementing, Implementing -> Verifying). A blocked
// claim (the phase did not complete) has NO successor mapping — it is the
// current phase, and nextPhase(current, current) == current (no advance).
// A success claim naming a phase that is not the current phase is returned
// unchanged (the pure B1 match: it names the immediate-next phase directly,
// or a no-op value).
func claimPhaseForAdvance(c *PhaseClaim) coxv1alpha1.LoopPhase {
	if c == nil || c.Status != claimSuccess {
		return c.ObservedPhase
	}
	switch c.ObservedPhase {
	case coxv1alpha1.LoopPhasePlanning:
		return coxv1alpha1.LoopPhaseImplementing
	case coxv1alpha1.LoopPhaseImplementing:
		return coxv1alpha1.LoopPhaseVerifying
	}
	return c.ObservedPhase
}

// claimSuccess is the runner's result status for a completed phase (the
// ADR-0004 claim's "status" field; the runner's statusSuccess constant —
// the runner cannot import the operator's types, so the string value is the
// contract, mirrored here).
const claimSuccess = "success"

// claimBlocked is the runner's result status for a blocked phase (the
// ADR-0004 claim's "status" field; the runner's statusBlocked constant).
const claimBlocked = "blocked"

// recordPhaseClaim runs the S4 advance: it advances status.phase/
// status.desiredPhase one step when the claim names the immediate-next phase
// (the existing nextPhase table, unchanged, gated by the OS8 PhaseGate), and
// it records the claim into status.progress (OS1). It returns changed
// (whether any status field was written) and advanced (whether the phase
// moved — the caller emits the OS5 Event when advanced).
//
// The advance is the ONLY thing the operator does with the claim's phase
// (B1, ADR-0004). A claim that does not name the immediate-next phase is a
// no-op (the runner reported a stale/skipped/unknown phase; the operator
// does not interpret runner output beyond this pure match). A blocked claim
// (status=blocked) does NOT advance: the pure match is on observedPhase
// only, and a runner that ends a phase blocked has not completed the
// operator's ask for that phase — it has reported the phase it was in, not
// the next one. (A blocked claim's observedPhase equals the CURRENT phase
// the runner was executing, never the next, so the nextPhase match
// naturally rejects it: nextPhase(current, current) == current.)
// planChangedReHoldReason is the Event reason emitted when a runner plan-change
// claim clears the approval and the plan must be re-approved (F38).
const planChangedReHoldReason = "PlanChangedReHold"

func (r *LoopReconciler) recordPhaseClaim(ctx context.Context, loop *coxv1alpha1.Loop, claim *PhaseClaim, now metav1.Time) (changed, advanced bool) {
	// B5a: bump the iteration metric on a NEW-phase transition (a re-claim of
	// the same phase does not bump). The claim's observedPhase is the phase
	// the runner reports having executed (the destination of this advance).
	if claim != nil && claim.ObservedPhase != "" && claim.ObservedPhase != loop.Status.Phase {
		loopPhaseTransitionsTotal.WithLabelValues(string(claim.ObservedPhase)).Inc()
	}
	// OS1: record the claim into status.progress. The pins (observed
	// generation / base commit) are the OPERATOR's, never the claim's (a
	// claim cannot set a pin for itself).
	// P2 (dogfood) + P1 (reviewer fix): include planAttempt in the progress
	// record so that a re-plan claim (same phase, iteration, status but a new
	// planAttempt) triggers a progress write, which refreshes lastActivityTime
	// on the claim-driven advance. This is the fix for the F4 gap: the
	// re-plan's advance did not refresh lastActivityTime because
	// progressEqual suppressed the write when the claim-derived fields were
	// the same (a re-plan claim has the same phase, iteration, and status as
	// the prior plan's claim, but a new planAttempt).
	p := &coxv1alpha1.ProgressStatus{
		Phase:            claim.ObservedPhase,
		LastActivityTime: &now,
		Iteration:        claim.Iteration,
		LastResultStatus: claim.Status,
		BlockedReason:    claim.BlockedReason,
		PlanAttempt:      claim.PlanAttempt,
		// P5b: the claim's lessonsAvailable boolean (the writer Job's gate
		// input) rides into progress like the other claim-derived fields. When
		// progress was NOT rewritten this advance (the claim-derived fields were
		// unchanged — e.g. a no-op Succeeded claim after the phase already moved,
		// which is all the lessonsAvailable-only claim does), the existing
		// progress record's field is updated in place: the gate reads the LATEST
		// claim's field, and a stale record (the Implementing claim's, which
		// never carried the field) must not mask a current claim's honest
		// no-lessons report (the retroactive-write protection depends on it).
		LessonsAvailable: claim.LessonsAvailable,
		HandoffAvailable: claim.HandoffAvailable,
	}
	if loop.Status.Progress == nil || !progressEqual(loop.Status.Progress, p) {
		// Copy the operator's pins onto the new progress record.
		p.ObservedGeneration = loop.Generation
		p.BaseCommit = loop.Status.BaseCommit
		loop.Status.Progress = p
		changed = true
	} else {
		// The claim-derived fields are unchanged (no progress rewrite) but the
		// lessonsAvailable gate input still has to reflect the latest claim
		// (the field rides the claim, and a stale record must not mask it).
		if loop.Status.Progress.LessonsAvailable != claim.LessonsAvailable {
			loop.Status.Progress.LessonsAvailable = claim.LessonsAvailable
			changed = true
		}
	}
	// B1 + OS8: advance one step when the claim names the immediate-next
	// phase AND the gate allows it (option B: the gate always allows).
	// S5a hot-loop guard: the advance requires the claim's ObservedPhase to
	// match the CURRENT phase (loop.Status.Phase). A stale claim from a
	// previous phase (e.g., an Implementing claim left on the pod after a
	// verify-iterate back to Implementing) must NOT re-advance: the runner
	// has not re-run that phase, so the claim is evidence for a phase that
	// is no longer current. Without this guard, the one-shot claim is
	// re-consumed forever (the kind hot-loop: verify-2..verify-9 flooding).
	claimPhaseIsCurrent := claim.ObservedPhase == loop.Status.Phase
	next := nextPhase(loop.Status.Phase, claimPhaseForAdvance(claim))
	if next != loop.Status.Phase && claimPhaseIsCurrent {
		// S5a (B3, ADR-0005): the Implementing -> Verifying advance pins the
		// runner's committed head to status.currentVerify.verifiedCommit. The
		// pin requires a VALID headCommit in the claim (40-hex, strict-parsed
		// by parsePhaseClaim); a success claim without one is NOT a valid
		// Implementing completion (no evidence to verify) — the advance is
		// held (the claim is still recorded into progress, OS1) and the Loop
		// stays in Implementing. A blocked claim never advances (nextPhase
		// returns the current phase for a non-success status).
		if next == coxv1alpha1.LoopPhaseVerifying && claim.HeadCommit == "" {
			if loop.Status.ObservedPhase != claim.ObservedPhase {
				loop.Status.ObservedPhase = claim.ObservedPhase
				changed = true
			}
			return changed, false
		}
		gate := r.phaseGate
		if gate == nil {
			gate = autoApprovePhaseGate{}
		}
		allow, _ := gate.Allow(loop, loop.Status.Phase, next)
		if allow {
			loop.Status.Phase = next
			loop.Status.DesiredPhase = next
			if next == coxv1alpha1.LoopPhaseVerifying {
				// Pin the CURRENT iteration's verified commit (D11): the
				// verify Job (ensureVerifyJob) checks out exactly this SHA and
				// the tamper check diffs baseCommit..this SHA. The pin is
				// written by the operator FROM THE CLAIM (shape-checked only:
				// the claim is agent-influenced, so the verify Job's import-agent
				// refuses a pin that is not a descendant of baseCommit, F43);
				// a verify Job naming a different commit is stale evidence
				// (D24 fail-closed).
				loop.Status.CurrentVerify = &coxv1alpha1.CurrentVerifyStatus{
					VerifiedCommit: claim.HeadCommit,
				}
				// I65 P1-B: a new pin resets the per-verified-commit verify
				// status fields (the attempt count and the counted-Job-UID
				// guard). infraAttempts is a per-verified-commit attempt count
				// (exactly like tamperExitCode and lastCheckResults): a new
				// pin is a new verifiedCommit, and the old pin's infra flakes
				// must not accumulate into the new pin's bound (three transient
				// flakes spread over a long Loop, in different iterations, must
				// not fail it as VerifyInfraFailed). The reset is the operator's
				// (the pin advance is the operator's decision, not the agent's),
				// and it clears both the counter and the UID guard (a new pin
				// means a new Job, so the old UID is stale).
				if loop.Status.Verify != nil {
					loop.Status.Verify.InfraAttempts = 0
					loop.Status.Verify.InfraJobUID = ""
					// F83d (P3-5): the tamper record is per-pin too — the pin has just
					// changed, so the old record describes a Job this iteration will
					// never run. clearTamperRecord is shared with the iterate/re-plan,
					// the other place a pin goes away (loop_verify_job.go).
					clearTamperRecord(loop.Status.Verify)
				}
			}
			advanced = true
			changed = true
		} else if next == coxv1alpha1.LoopPhaseImplementing && loop.Status.Phase == coxv1alpha1.LoopPhasePlanning && approvalMode(loop) == coxv1alpha1.ApprovalModeManual {
			// B3 (R1 P1, fourth round): the gate DENIED the Planning ->
			// Implementing advance (no approval — a Manual-mode Loop). The
			// runner COMPLETED the Planning phase (a success claim with a valid
			// headCommit), but the Loop must NOT advance to Implementing without
			// the user's approval. MOVE the phase to AwaitingApproval (the hold
			// re-enters; the user approves/rejects the plan, and the gate's
			// approved branch then advances to Implementing). The operator is the
			// sole writer of status (ADR-0004). This is the missing transition
			// that kept Manual Loops rerunning Planning forever (the gate denied
			// the advance, but nothing moved the Loop to the hold). The check is
			// on the Manual mode (the approval gate is active), so a generic
			// denying gate (e.g., the S4 mutation test's denyingPhaseGate) does NOT
			// trigger the move (it holds the advance at Planning, not AwaitingApproval).
			loop.Status.Phase = coxv1alpha1.LoopPhaseAwaitingApproval
			loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseAwaitingApproval
			advanced = true
			changed = true
		}
	}
	// I42b: Planning -> AwaitingApproval for Manual mode. When the runner
	// completes a Planning run (success claim, observedPhase=Planning, current
	// phase=Planning) in Manual mode, the Loop moves to AwaitingApproval (the
	// hold). This transition lives here (not in applyApprovalGate) so it only
	// happens when a FRESH claim is read (the agent actually ran). The gate's
	// Planning -> AwaitingApproval branch (applyApprovalGate) handles the case
	// where the Loop is ALREADY at AwaitingApproval (the hold) and the user
	// approves/rejects.
	if loop.Status.Phase == coxv1alpha1.LoopPhasePlanning &&
		claim.ObservedPhase == coxv1alpha1.LoopPhasePlanning &&
		claim.Status == claimSuccess &&
		approvalMode(loop) == coxv1alpha1.ApprovalModeManual {
		logf.FromContext(ctx).Info("advancing Planning -> AwaitingApproval on fresh Planning claim",
			"loop", loop.Name,
			"claimStatus", claim.Status,
			"observedPhase", claim.ObservedPhase,
			"planAttempt", claim.PlanAttempt,
			"currentPlanAttempt", loop.Status.PlanAttempt)
		loop.Status.Phase = coxv1alpha1.LoopPhaseAwaitingApproval
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseAwaitingApproval
		// I42b: refresh lastActivityTime on the advance (the agent just ran;
		// the claim is fresh). This is the evidence that the re-plan completed.
		// The no-churn spec (R17 P1) is preserved because this branch only
		// fires when the phase advances (a one-shot transition), not on every
		// reconcile where the same claim is re-read.
		if loop.Status.Progress == nil {
			loop.Status.Progress = &coxv1alpha1.ProgressStatus{}
		}
		loop.Status.Progress.LastActivityTime = &now
		if loop.Status.Progress.ObservedGeneration == 0 {
			loop.Status.Progress.ObservedGeneration = loop.Generation
		}
		if loop.Status.Progress.BaseCommit == "" {
			loop.Status.Progress.BaseCommit = loop.Status.BaseCommit
		}
		advanced = true
		changed = true
	}
	// Keep status.observedPhase in sync with the claim (the B1 field; the
	// progress block is the OS1 structured record).
	if loop.Status.ObservedPhase != claim.ObservedPhase {
		loop.Status.ObservedPhase = claim.ObservedPhase
		changed = true
	}
	return changed, advanced
}

// progressEqual reports whether two progress records carry the same
// CLAIM-DERIVED content (the advance path only writes progress when those
// fields changed, to avoid a status churn on every reconcile while a claim is
// stable). It compares ONLY the claim-derived fields (Phase,
// LastResultStatus, BlockedReason, Iteration). The operator-stamped fields
// (LastActivityTime, ObservedGeneration, BaseCommit) are EXCLUDED on purpose:
// the candidate record always gets a fresh LastActivityTime and does not yet
// carry the operator's pins, so comparing them would make the function report
// a change on every reconcile (the R17 P1 churn: ~20 status writes/min during
// a running phase on kind). The caller stamps those fields only when the
// claim-derived fields actually change.
func progressEqual(a, b *coxv1alpha1.ProgressStatus) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Phase == b.Phase && a.LastResultStatus == b.LastResultStatus &&
		a.BlockedReason == b.BlockedReason && a.Iteration == b.Iteration &&
		a.PlanAttempt == b.PlanAttempt && a.LessonsAvailable == b.LessonsAvailable &&
		a.HandoffAvailable == b.HandoffAvailable
}

// isStalePlanningClaim (I42b) detects a Planning claim from a previous plan
// attempt: a claim whose planAttempt differs from status.planAttempt, or a
// claim with planAttempt 0 after a rejection (the mixed-version case where
// the operator that processed the rejection did not increment
// planAttempt). Returns true when the claim must be discarded (the caller
// returns (false, changed, "")). The log calls are kept verbatim so the
// operator's log stream is unchanged (extracted from
// advancePhaseFromClaim for its gocyclo budget; no behavioural change).
func isStalePlanningClaim(ctx context.Context, claim *PhaseClaim, loop *coxv1alpha1.Loop) bool {
	if claim.ObservedPhase == coxv1alpha1.LoopPhasePlanning && claim.PlanAttempt != loop.Status.PlanAttempt {
		logf.FromContext(ctx).Info("stale claim from a previous plan attempt ignored",
			"claimPlanAttempt", claim.PlanAttempt,
			"statusPlanAttempt", loop.Status.PlanAttempt)
		return true
	}
	if claim.ObservedPhase == coxv1alpha1.LoopPhasePlanning && claim.PlanAttempt == 0 && loop.Status.Approval != nil && loop.Status.Approval.LastRejectionReason != "" {
		logf.FromContext(ctx).Info("stale claim from a previous plan attempt ignored (rejection reason present, planAttempt 0)",
			"claimPlanAttempt", claim.PlanAttempt)
		return true
	}
	return false
}

// advancePhaseFromClaim (S4) reads the runner's ADR-0004 claim from the
// sandbox pod's termination message and advances the phase machine. The claim
// reader is the ONLY claim source (the legacy B1 seam that fell back to
// status.observedPhase was deleted in R17 — it clobbered progress while a
// phase was running). Returns (claimReadPending, changed, advancedFrom):
// claimReadPending is true when the operator must requeue (the claim reader
// found nothing or a malformed claim); changed is true when the Loop's status
// was mutated (progress record or phase advance); advancedFrom is the phase
// the machine advanced FROM ("" when it did not advance — the caller emits
// the PhaseAdvanced Event only after the status update persists the advance,
// I83: a Conflict on the status update must not double-emit the event).
func (r *LoopReconciler) advancePhaseFromClaim(ctx context.Context, loop *coxv1alpha1.Loop) (bool, bool, coxv1alpha1.LoopPhase) {
	claimReadPending := false
	changed := false
	var advancedFrom coxv1alpha1.LoopPhase
	// P2f: the claim reader is INERT while paused (the agent container is
	// stopped; a claim that does arrive while paused — e.g. from a pod mid-run
	// at pause time — is ignored: the nextPhase gate is phase != Paused).
	// I279 (R61): those early returns also FROZE the sandbox-hold conditions:
	// SandboxFenceNotReady and SandboxNotStarting are applied only from
	// sandboxFailureStep below, so a condition that is True when the Loop
	// enters Paused or a terminal phase is never refreshed — it freezes
	// FOREVER on terminal (a Succeeded Loop asserting the agent was held by
	// the fence while it demonstrably ran to completion) and until resume
	// while Paused, where it is misleading anyway: the operator stops the
	// sandbox while Paused/terminal (loopSandboxStopped, P2f/I74), so the pod
	// the condition describes is gone/stopped and the agent is held by the
	// phase, not the fence. They are current-state explanations ("why is the
	// agent held RIGHT NOW" — unlike F6's AgentFailed, whose frozen-while-
	// Paused behaviour is documented and preserves terminal evidence below),
	// so clear them on these phases: level-based (the clear runs on every
	// reconcile in these phases and setCondition is a no-op when unchanged,
	// so there is no status churn once cleared — it touches only True
	// conditions), with the phase-driven reason SandboxStopped (NOT
	// FenceUp/PodGone/Started, which assert a fresh pod observation that did
	// not happen) and a message naming the phase. No pod read (the phase is
	// the trigger) and no Events (Events fire only on the True transition).
	if loop.Status.Phase == coxv1alpha1.LoopPhasePaused ||
		loop.Status.Phase == coxv1alpha1.LoopPhaseSucceeded ||
		loop.Status.Phase == coxv1alpha1.LoopPhaseFailed {
		holdClearMsg := "the Loop is " + string(loop.Status.Phase) + "; the sandbox is stopped, so this condition no longer applies"
		for _, hold := range []string{
			coxv1alpha1.SandboxFenceNotReadyCondition,
			coxv1alpha1.SandboxNotStartingCondition,
			coxv1alpha1.SandboxEnforcementNotProvenCondition,
		} {
			if conditionTruePresent(loop, hold) {
				setCondition(loop, hold, metav1.ConditionFalse, "SandboxStopped", holdClearMsg)
				changed = true
			}
		}
		return false, changed, ""
	}
	// F6 (review follow-up): the AgentFailed condition is cleared to
	// False/Recovered on the FIRST reconcile pass that reaches this point
	// after it went True (every pass except Paused/Succeeded/Failed, which
	// returned above) — whatever the pod is doing and whether or not any
	// claim exists: no claim is read before this line. The clear runs BEFORE
	// sandboxFailureStep below; if the failure is still detected there
	// (sandboxFailure), applySandboxFailure sets the condition True again in
	// the same pass, so the persisted state is True only while the failure is
	// detected. A False/Recovered condition therefore means "the sandbox
	// failure check found no failure on a pass" (the failed pod and Sandbox
	// may simply be gone after the retry delete, with no replacement pod
	// started or having done any work yet), NOT "the agent made progress".
	// A pass where the sandbox pod read FAILED also leaves it False/Recovered
	// (sandboxFailureStep logs "no decision" and returns, and the clear above
	// is still persisted): the check did not run to a result, and a later
	// pass sets it True again if it then detects the failure.
	// A no-op when the condition is absent (the common path: no failure ever
	// happened); it does NOT change the phase machine (ADR-0005: the claim
	// channel is the only thing that advances).
	if changedByClear := clearRecoveredCondition(loop, sandboxFailedCondition); changedByClear {
		changed = true
	}
	// F6: a sandbox pod that FAILED without a phase claim (evicted, OOMKilled,
	// or the agent container terminated without a claim — the dogfood F6:
	// the EmptyDir /tmp sizeLimit eviction left the Loop silently stuck in
	// Planning) is a sandbox INFRASTRUCTURE failure, not the agent's work
	// (ADR-0005: no claim means no advance). It must be SURFACED (I90: a
	// condition + a Warning Event) and retried in a bounded, visible way, or
	// the Loop fails with the distinct SandboxFailed reason once the bound is
	// exhausted — the I65 VerifyInfraFailed pattern mirrored onto the sandbox.
	var stop bool
	stop, changed, claimReadPending = r.sandboxFailureStep(ctx, loop, changed)
	if stop {
		return claimReadPending, changed, ""
	}
	if loop.Status.Phase == coxv1alpha1.LoopPhaseVerifying {
		// Verifying is evidence-gated (B3, S5): the runner does NOT execute
		// Verifying (ADR-0005 — verify evidence comes from the operator's
		// isolated Job, never the runner), so there is no runner claim to read
		// at this phase. Hold here until the verify Job's evidence drives the
		// transition (Verifying -> Succeeded | Implementing | Failed). Without
		// this hold the reader would see the pod's crash-loop churn: the runner
		// exits 1 with a blocked claim on every restart because desired-phase
		// is Verifying, and the OS1 progress record would flap on every 5s
		// requeue (a churn the kind run observed live).
		//
		// F48d: `changed` is NOT discarded here. sandboxFailureStep (and the F6
		// clearRecoveredCondition above) may have set a condition on this pass —
		// SandboxNotStarting in particular — and dropping the flag meant the
		// condition was never persisted at Verifying while its transition-gated
		// Event fired once per reconcile.
		return false, changed, ""
	}
	claim, cerr := r.resolvePhaseClaim(ctx, loop)
	if cerr != nil {
		// T-24: a TERMINATED agent whose termination message is absent or
		// malformed fails closed (ADR-0005) — the requeue below would loop
		// forever (the container stays Terminated, so the malformed claim is
		// stable; the bug seen on cox-builder-1-t-22-1: exit 0 with an empty
		// claim left the Loop in Implementing, requeueing every few seconds,
		// no condition, no retry path).
		if term, pod := r.agentTerminatedForClaim(ctx, loop); term != nil {
			r.failClosedTerminatedClaim(loop, pod, term, cerr.Error())
			// T-24: terminal. A Terminated agent's malformed claim is STABLE
			// (the container will not write a new one until the pod is
			// recreated), so there is nothing to requeue for — requeueing here
			// would loop forever (the F6 exhaustion precedent at the return
			// above returns false for the same terminal reason). The caller
			// persists the Failed phase + condition; `kubectl cox retry`
			// applies because the SandboxFailed condition is set.
			return false, true, ""
		}
		// The agent is still running (or the pod read failed transiently):
		// log and requeue. ADR-0005 fail-closed — a malformed claim is NOT a
		// phase completion and never gates.
		logf.FromContext(ctx).Error(cerr, "phase claim read failed; requeueing",
			"loop", loop.Name)
		claimReadPending = true
	} else if claim != nil {
		// S5a stale-iteration guard (ADR-0005 D11): a claim from an EARLIER
		// iteration is ignored — no advance, no progress write. The claim
		// carries the .coxswain/iteration the operator's phase-init wrote when
		// the pod was created (the runner reads it and echoes it into the
		// claim); loop.Status.Iteration is the operator's authoritative count.
		// After a verify iterate (a failed check -> Implementing,
		// iteration+1) the OLD pod — still holding the prior iteration's
		// success claim — is the one being reconciled until the desired-phase
		// recycle replaces it. Without this guard, the stale claim (observed
		// phase matches the current phase) would re-advance with the SAME old
		// headCommit, pinning a stale verify and hot-looping. A claim whose
		// iteration equals the current status iteration is CURRENT. An EMPTY
		// marker (claim.Iteration == 0, which phase-init never writes) is
		// current only while the Loop itself is on its first cycle
		// (status.iteration 0): the runner reads the missing marker as 0 and
		// echoes it into first-cycle claims. I48: once the first verify
		// iterate has bumped status.iteration (0 -> 2), an iteration-0 claim
		// left on the old pod is STALE and must be ignored like any other
		// prior-iteration claim. (The alternative fix — starting the phase-
		// init marker at 1 — was rejected: it would change the written
		// .coxswain/iteration value, the runner's read-back, and the
		// verifyJobName <=0 fallback for no behavioural gain.)
		// I63 (I48): the second clause is redundant — claim.Iteration != 0 ||
		// loop.Status.Iteration != 0 is true whenever claim.Iteration !=
		// loop.Status.Iteration (if they differ, at least one is non-zero). Dropped.
		if claim.Iteration != loop.Status.Iteration {
			logf.FromContext(ctx).Info("stale claim from a previous iteration ignored",
				"claimIteration", claim.Iteration,
				"statusIteration", loop.Status.Iteration)
			// P3-3 (the F48d class): a stale claim advances nothing, but the
			// F6 clearRecoveredCondition above may have cleared AgentFailed on
			// this pass, and dropping `changed` would lose that write. The
			// four stale/consumed guards below return `changed` for the same
			// reason. (The sandbox-failure count is unaffected: a counted
			// failure requires no valid claim, which is the same resolvePhaseClaim
			// these guards test.)
			return false, changed, ""
		}
		// I42b: a claim from a PREVIOUS plan attempt is ignored — no advance,
		// no progress write. The planAttempt counter is incremented on every
		// re-entry to Planning (a rejection re-plan or an onVerifyFail=Plan
		// re-plan); the phase-init writes it to .coxswain/plan-attempt and the
		// runner echoes it into its claim. A stale Planning success claim from
		// the prior attempt (same iteration, different planAttempt) would
		// otherwise pass the S5a consumed-guard (observedPhase matches the
		// current phase) and re-advance the new Planning phase at once (the
		// F4 dogfood finding: the reject -> Planning re-plan completed in 15s
		// with no new inference). An absent field (pre-I42b runners) is 0,
		// which matches a fresh Loop's status.planAttempt (also 0) — the guard
		// is a no-op for runners that do not echo the marker.
		// The guard applies to PLANNING claims only: the re-plan re-enters
		// Planning, so a stale Planning claim is the one that can re-advance
		// the new phase at once. An Implementing/Verifying claim's staleness
		// is the iteration guard's job (the planAttempt only changes on a
		// re-plan, which always re-enters Planning).
		// I42b kind finding: the planAttempt counter can be 0 even after a
		// rejection (an older operator that did not increment the field
		// processed the rejection; the field is new and defaults to 0). In
		// that case the planAttempt guard above is a no-op (0 == 0), and a
		// stale Planning claim with planAttempt 0 passes. The belt-and-
		// suspenders guard: a Planning claim with planAttempt 0 is STALE when
		// lastRejectionReason is non-empty (a rejection has occurred, so a
		// fresh claim with planAttempt > 0 is expected). This catches the
		// mixed-version case where the operator that processed the rejection
		// did not increment planAttempt.
		if isStalePlanningClaim(ctx, claim, loop) {
			return false, changed, ""
		}
		// S5a (OS5 P3): a CONSUMED claim is discarded, not re-consumed.
		// advancePhaseFromClaim runs every reconcile while the phase is not
		// terminal, and the operator never acknowledges a claim — so without
		// this guard a success claim is re-read on EVERY reconcile until the
		// pod is recycled. Two wrong behaviors follow: recordPhaseClaim
		// re-stamps progress with the same-second claim data (a 5s status
		// churn while a phase runs), and the advance path would RE-emit the
		// PhaseAdvanced Event with a WRONG from-phase (the kind event stream
		// showed a spurious 'Planning -> Implementing' at the verify iterate:
		// the prior cycle's Implementing success claim, still on the pod, was
		// re-consumed against the phase the Loop was in when that reconcile
		// ran, never the phase the claim had actually advanced). The guard:
		// a SUCCESS claim whose observedPhase no longer matches the CURRENT
		// phase has already been consumed (its advance happened in an earlier
		// reconcile and moved the phase away; the pod has not been recycled
		// yet) — log and discard: no progress write, no advance, no event.
		// A claim whose observedPhase matches the current phase is the one
		// this reconcile consumes; its advance (if any) moves the phase AWAY
		// from the claimed phase, so the same pod's claim is discarded on the
		// very next reconcile. A BLOCKED claim still rides into progress (OS1
		// observability of the runner's last word is unchanged) — a blocked
		// claim never advances, so re-stamping PROGRESS with it is idempotent
		// and it is the runner's status, not a stale advance. The re-read is
		// NOT a no-op elsewhere: the I47 PhaseBlocked count is keyed to the
		// claim's termination identity (loop_phase_block.go), so a re-read of
		// the SAME termination does not re-count, while a new termination
		// (the identity changes) does.
		if claim.Status == claimSuccess && claim.ObservedPhase != loop.Status.Phase {
			logf.FromContext(ctx).Info("claim already consumed (observedPhase no longer matches the current phase); discarding",
				"observedPhase", claim.ObservedPhase,
				"currentPhase", loop.Status.Phase)
			return false, changed, ""
		}
		// S4 review P2 (R18): the clock is injected (r.now, defaulting to
		// metav1.Now) so a test can advance it more than 1s between reconciles
		// (metav1.Time marshals at 1-second precision: two same-second
		// reconciles are byte-identical and the no-churn spec cannot fail).
		var now metav1.Time
		if r.now != nil {
			now = r.now()
		} else {
			now = metav1.Now()
		}
		fromPhase := loop.Status.Phase
		// I93 (R29): the runner's plan-hash-mismatch claim. The check now
		// runs at the START of the Implementing run, BEFORE any agent work
		// (R29 P1): a mismatch blocks the run (no agent call, no commit) and
		// the claim carries status=blocked + PlanMismatch=true + a
		// blockedReason naming both hashes. The operator re-enters the
		// AwaitingApproval hold (clear the PlanApproved condition), SURFACES
		// the mismatch as the PlanMismatch condition (I90: visible via
		// `kubectl cox describe`; the hashes ride in the message) and emits
		// the PlanHashMismatch Warning Event (every state change has an Event).
		// The handler keys on the claim alone (not the phase): a blocked claim
		// never advances, so the phase is Implementing whenever the operator
		// first sees it, and the guarded phase move below is idempotent for a
		// re-queued claim (a re-hold to AwaitingApproval has already happened).
		// The signal is a CLAIM (ADR-0005): it is the runner's evidence that
		// the plan on disk differs from the approved hash; the re-hold itself
		// is the approval gate's input (the cleared PlanApproved condition),
		// so the PlanMismatch condition is a SURFACE, never a gate input.
		// This runs BEFORE recordPhaseClaim (which would advance the phase to
		// Verifying on a success claim); the re-hold must happen before the
		// advance, otherwise the Loop would advance past the hold.
		if claim.PlanMismatch && approvedPlanHash(loop) != "" {
			approved := approvedPlanHash(loop)
			clearCondition(loop, coxv1alpha1.PlanApprovedCondition)
			changed = true
			if loop.Status.Phase == coxv1alpha1.LoopPhaseImplementing {
				loop.Status.Phase = coxv1alpha1.LoopPhaseAwaitingApproval
				loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseAwaitingApproval
			}
			// I93 (R29 P2): surface the mismatch as a condition + Event. The
			// blockedReason (from the runner) names the current plan's hash and
			// the approved hash; the Event is emitted only on the transition
			// into True (the condition's setCondition is a no-op when
			// unchanged, but a re-queued claim would otherwise re-emit the
			// Event on every reconcile while the condition is already True).
			msg := fmt.Sprintf("plan-hash mismatch at Implementing start: approved hash %s; %s", approved, claim.BlockedReason)
			if !conditionTruePresent(loop, coxv1alpha1.PlanMismatchCondition) {
				if r.Recorder != nil {
					r.Recorder.Eventf(loop, corev1.EventTypeWarning, "PlanHashMismatch", "%s", msg)
				}
			}
			setCondition(loop, coxv1alpha1.PlanMismatchCondition, metav1.ConditionTrue, "PlanHashMismatch", msg)
			logf.FromContext(ctx).Info("runner blocked Implementing on a plan-hash mismatch before any agent work; clearing the PlanApproved condition, surfacing the PlanMismatch condition and re-entering the AwaitingApproval hold",
				"loop", loop.Name, "approvedHash", approved)
		}
		// B3 (PLAN-BETA / PLAN.md Phase 4): the runner's plan-change signal.
		// When the runner's Planning run detected a PLAN CHANGE (the fresh
		// PLAN.md's SHA-256 does not match the approved hash the operator
		// wrote to .coxswain/plan-hash), the operator clears the PlanApproved
		// condition so the approval gate holds. F38 (gates P1-1): this MUST run
		// BEFORE recordPhaseClaim. recordPhaseClaim asks the gate whether
		// Planning -> Implementing may advance, and the gate reads the approved
		// hash; clearing it afterwards let the stale hash open the gate for an
		// unapproved plan. The signal is a CLAIM (ADR-0005), used only as the
		// trigger; the gate's input is the cleared condition. The clear is
		// idempotent (a no-op when the condition is absent) and the re-hold is
		// surfaced as an Event. The Event is emitted here, before the status
		// write, like PlanHashMismatch above (not queued like PhaseAdvanced,
		// I83, which is queued because it is emitted per advance): if the
		// status update conflicts, the requeue re-reads the claim and may emit
		// it again. Accepted: it is a diagnostic, never a gate input.
		if claim.PlanChanged && approvedPlanHash(loop) != "" {
			clearCondition(loop, coxv1alpha1.PlanApprovedCondition)
			changed = true
			if r.Recorder != nil {
				r.Recorder.Eventf(loop, corev1.EventTypeNormal, planChangedReHoldReason,
					"the re-plan differs from the approved plan; the approval was cleared and the plan must be re-approved")
			}
			logf.FromContext(ctx).Info("runner detected a plan change; clearing the PlanApproved condition (re-entering the hold)",
				"loop", loop.Name)
		}
		// I47 follow-up (PR #570): surface the blocked-claim hold as a
		// PhaseBlocked condition + one Warning Event per transition (A), and
		// bound it: the blocked claims for the same phase+iteration episode
		// are counted and, at the bound, the Loop fails terminally with the
		// distinct PhaseBlocked reason (C — the F6/I65 pattern) — or the
		// distinct StepBudgetExhausted reason for a step-budget episode (the
		// runner's maxSteps refusal, T-111). It runs
		// BEFORE recordPhaseClaim so the terminal path records no progress
		// and advances nothing, and AFTER the PlanMismatch/PlanChanged
		// branches so those special cases keep their own handling (their
		// blocked claims are never surfaced or counted). The ModelUnavailable
		// special case is excluded inside (I89 keeps its own handling after
		// recordPhaseClaim).
		if terminal, blockChanged := r.applyPhaseBlockedSurfacing(ctx, loop, claim); terminal {
			// Terminal: the Loop is Failed in place. No progress write, no
			// advance, no applyModelAvailableCondition — the Failed condition
			// and the terminal Event (PhaseBlockFailed, or StepBudgetExhausted
			// for a step-budget episode — T-111) are the record.
			return false, true, ""
		} else {
			changed = changed || blockChanged
		}
		// F48b (kind finding): a claim the operator accepts is the recovery
		// signal for a sandbox infra failure episode, so the attempt count the
		// episode accumulated ends here (a helper: the gocyclo budget).
		if clearSandboxInfraEpisode(loop) {
			changed = true
		}
		c, advanced := r.recordPhaseClaim(ctx, loop, claim, now)
		changed = changed || c
		// I89: map a ModelUnavailable claim to a Loop condition so
		// `kubectl cox describe` shows the model backend is down. The
		// condition is set to False (reason=ModelUnavailable) when the
		// claim carries ModelUnavailable in its blocked reason, and back
		// to True when a subsequent claim succeeds (the model recovered).
		// This is a diagnostic signal (infrastructure failure), not a gate
		// input (ADR-0005 anti-gaming is preserved: the condition does not
		// affect the phase machine or the verify decision).
		r.applyModelAvailableCondition(loop, claim)
		if advanced {
			// I83: the PhaseAdvanced Event is NOT emitted here. It is queued
			// (advancedFrom) and emitted by the caller only after the status
			// update persists the advance. Emitting here (before the status
			// update) is the race that double-emits the event when the status
			// update returns a Conflict and the requeue re-processes the claim.
			advancedFrom = fromPhase
		}
	} else {
		// claim == nil && cerr == nil: the agent has not terminated yet.
		claimReadPending = true
	}
	// B1 seam (R17, 2026-10-03): DELETED. The seam re-applied recordPhaseClaim
	// with {ObservedPhase: status.observedPhase} whenever the claim reader
	// found nothing, so while a phase was RUNNING (no terminated claim yet) it
	// rewrote progress on every reconcile with the PREVIOUS phase and an empty
	// status — OS1's progress was wrong for the whole duration of the running
	// phase. The seam existed only so the legacy B1 envtests could drive the
	// machine by writing status.observedPhase directly; those specs are now
	// ported to inject claims through the readPhaseClaim test seam instead
	// (loop_phase_transition_envtest_test.go). The claim reader is the ONLY
	// claim source: if it found nothing, the operator records nothing.
	return claimReadPending, changed, advancedFrom
}

// applyModelAvailableCondition (I89) maps the runner claim's model
// availability to a Loop condition. When the claim is blocked and its
// BlockedReason carries ModelUnavailable, the condition is set to False
// (reason=ModelUnavailable). When the claim succeeds, the condition is
// set back to True (reason=Recovered). The condition is purely
// diagnostic (visible via `kubectl cox describe`); it does not gate the
// phase machine or the verify decision (ADR-0005 anti-gaming preserved).
func (r *LoopReconciler) applyModelAvailableCondition(loop *coxv1alpha1.Loop, claim *PhaseClaim) {
	if claim.Status == claimBlocked && strings.Contains(claim.BlockedReason, "ModelUnavailable") {
		setCondition(loop, coxv1alpha1.ModelAvailableCondition, metav1.ConditionFalse,
			"ModelUnavailable", "model backend unavailable: "+claim.BlockedReason)
	} else if claim.Status == "success" {
		setCondition(loop, coxv1alpha1.ModelAvailableCondition, metav1.ConditionTrue,
			"Recovered", "model backend reachable")
	}
}

// F6 (dogfood finding): the sandbox pod's infrastructure failure. An evicted
// or otherwise-terminated agent pod that left NO phase claim (eviction, a
// non-claim exit, a crash with no termination message) leaves the phase
// machine stuck: the claim reader re-queues forever (no claim, no decision)
// and nothing is surfaced. The operator must NOTICE it, SURFACE it (I90:
// AgentFailed condition + Warning Event) and retry in a bounded, visible way
// (recreate the Sandbox; count attempts) — or fail the Loop after N, mirroring
// the I65 VerifyInfraFailed infra-retry pattern.
const (
	// sandboxInfraRetries is the bounded retry count for a sandbox pod that
	// failed without a claim: 1 original pod + 2 recreations = 3 total before
	// the Loop is Failed:SandboxFailed. The bound keeps a persistently broken
	// node (a node whose memory pressure evicts every sandbox pod) from
	// recreating the Sandbox forever, and the recreation does not burn a
	// maxIterations iteration (a pod failure says nothing about the agent's
	// work — the ADR-0005 claim channel is exactly why a failure without a
	// claim is infra, not work).
	sandboxInfraRetries = 2
	// sandboxFailedCondition is the Loop condition type that SURFACES a
	// sandbox pod failure without a claim (F6, I90): True with the pod's
	// termination reason (Evicted, Error, OOMKilled, …) and the kubelet
	// message ("Usage of EmptyDir volume tmp exceeds the limit 100Mi") while
	// the operator is deciding what to do. Set to False/Recovered by the next
	// reconcile pass (advancePhaseFromClaim, before the failure check) and
	// set True again in that pass if the failure is still detected; removed
	// when the bound is exhausted (the Failed condition carries the durable
	// record). It does not wait for a claim. A pass where the sandbox pod
	// read fails (no decision) also leaves it False/Recovered until a later
	// pass detects the failure again.
	sandboxFailedCondition = "AgentFailed"
	// sandboxInfraRetryEventReason / sandboxInfraFinalEventReason are the
	// stable Warning Event reasons for the sandbox infra retry and the final
	// failure (every state change has an Event — I90 observability).
	sandboxInfraRetryEventReason = "SandboxRetry"
	sandboxInfraFinalEventReason = "SandboxFailed"
	sandboxInfraFailedCondition  = "SandboxFailed"
	// sandboxNotStartingCondition (F48) is True while the sandbox pod has been
	// Pending for sandboxStartGrace without any container starting. It SURFACES
	// the wedge (e.g. a Secret volume whose Secret does not exist: the pod
	// stays Pending and the kubelet reports FailedMount only as an Event, never
	// in the pod status, so the pod itself says nothing). It does not fail the
	// Loop: a slow image pull looks the same from the pod status (I49).
	sandboxNotStartingCondition   = coxv1alpha1.SandboxNotStartingCondition
	sandboxNotStartingEventReason = "SandboxNotStarting"
	// sandboxStartGrace is how long a sandbox pod may stay Pending with no
	// container started before SandboxNotStarting is set.
	sandboxStartGrace = 5 * time.Minute
	// sandboxDeletionGrace is how long a Loop waits for a deleted sandbox pod to
	// go away (T-183). It runs from the pod's deletionTimestamp, which already
	// includes the time that the pod gets to stop.
	sandboxDeletionGrace = 5 * time.Minute
	// sandboxPodDeletedEventReason is the Normal Event for a sandbox pod that was
	// deleted before its phase was done, and deletedPodNotifiedAnnotation holds the
	// UID of the last pod that got one.
	sandboxPodDeletedEventReason = "SandboxPodDeleted"
	deletedPodNotifiedAnnotation = "coxswain.io/deleted-sandbox-pod-notified"
	// sandboxConfigErrorGrace is how long a container may report the
	// kubelet's CreateContainerConfigError before it counts as an infra
	// failure (bounded by sandboxInfraRetries); the kubelet retries it, so a
	// transient miss gets a short grace. It runs from the first time the
	// operator saw the error on this pod (status.agent.configErrorSince).
	sandboxConfigErrorGrace = 60 * time.Second
	// sandboxConfigErrorReason is the container Waiting reason the kubelet sets
	// when the container's config (an env Secret/ConfigMap, a bad key) cannot
	// be resolved. It is the kubelet's own word that the pod cannot start.
	sandboxConfigErrorReason = "CreateContainerConfigError"
	// sandboxInvalidImageNameReason (F48d, P3-1) is the kubelet's terminal
	// verdict that the image reference cannot be parsed: it never retries, so
	// zero grace is right (the pod will never start on this spec).
	sandboxInvalidImageNameReason = "InvalidImageName"
	// sandboxMountGrace (F48b) is how long a Pending pod with no container
	// started may exist before a kubelet mount failure Event counts as an infra
	// failure (bounded by sandboxInfraRetries). Measured on the POD's age (the
	// operator's clock, r.now), never on the event's timestamp: a slow CSI
	// attach that resolves in seconds must not burn an attempt, and the decision
	// clock must stay the operator's.
	sandboxMountGrace = 60 * time.Second
	// sandboxEventsUnreadableReason (F48b, F48f) is the Warning Event reason
	// when the operator's Events list fails: the mount-failure path is blind
	// while it does (no decision, never a failure), so the degradation must be
	// visible (R26 I90). It repeats once per sandboxEventsUnreadableQuiet for as
	// long as the read keeps failing — not once per Loop, because a persistent
	// failure would otherwise go silent when the Event expires.
	sandboxEventsUnreadableReason = "SandboxEventsUnreadable"
	// sandboxEventsUnreadableAnnotation is the operator-owned marker for that
	// Event (the memoryPVCUnboundNotified pattern, which it also adopted in
	// R39 I144 via the shared quiet-window helper): its
	// VALUE is the last Event's time (RFC3339), so a read that keeps failing
	// re-announces every sandboxEventsUnreadableQuiet and a read that recovers
	// simply stops. A permanent failure must not go silent when the Event
	// expires (--event-ttl, 1h), and a transient one must not mute the surface
	// for the Loop's life.
	sandboxEventsUnreadableAnnotation = "coxswain.io/sandbox-events-unreadable-notified"
	// sandboxEventsUnreadableQuiet (F48f) is how long the marker above mutes a
	// repeat Warning Event (the meteringEventQuiet precedent, F44).
	sandboxEventsUnreadableQuiet = 5 * time.Minute
)

// sandboxMountFailureReasons are the kubelet Event reasons that mean the pod
// cannot start because a volume cannot be mounted (F48b). The kubelet reports
// these ONLY as Events — never in the pod status — which is why the pod looks
// identical to a slow image pull (I49).
var sandboxMountFailureReasons = map[string]bool{
	"FailedMount":        true,
	"FailedAttachVolume": true,
	"FailedMapVolume":    true,
}

// sandboxFailure is the operator's read of the sandbox pod for the F6
// failure check: it reports the pod's failed-without-a-claim state (nil when
// there is no such failure, the error when the pod read failed — the caller
// makes NO decision on a read error, I49). It is reached only when the
// phase machine has no current claim (advancePhaseFromClaim's claim reader
// found nothing or a malformed claim), so it never mis-fires on a pod that is
// progressing (the I49 norm: an in-progress agent — Waiting or Running — is
// never a failure).
type sandboxFailure struct {
	sandboxUID types.UID
	container  string
	reason     string
	exitCode   int32
	message    string
	podFailed  bool
	// neverStarted is true for a container the kubelet could not create
	// (CreateContainerConfigError): nothing terminated, so the message must
	// not say it did.
	neverStarted bool
	// mountFailure is true when the pod is Pending because the kubelet cannot
	// mount its volumes (F48b): the reason and message come from the kubelet's
	// FailedMount/FailedAttachVolume Event, and no container was named (nothing
	// started), so the message says so.
	mountFailure bool
	// advice says what to do about the failure, when the reason tells (T-134).
	advice string
}

// The F6 claim-wins check: the agent's own claim (its termination message)
// is the ADR-0004 channel, and a VALID claim is evidence the phase advanced
// even when the pod also ended up Failed. The envtest race (reviewer,
// 13:04): the agent exited 0 with a valid claim at about the same moment the
// kubelet evicted the pod for the EmptyDir overrun — the pod is Failed
// (Evicted) AND the claim is valid. The claim WINS: this is not a sandbox
// infrastructure failure, the advance path proceeds. A malformed/absent
// claim does not win (the failure surfaces, ADR-0005 fail-closed).
func (r *LoopReconciler) hasValidSandboxClaim(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	claim, cerr := r.resolvePhaseClaim(ctx, loop)
	return cerr == nil && claim != nil
}

// sandboxFailureStep runs the F6 failure check and the F48 not-starting
// surfacing. stop is true when a failure was handled (the caller returns
// without reading the claim); changed reports a status mutation; pending
// asks for a requeue (a failed pod read, or a deleted pod that is not gone yet).
func (r *LoopReconciler) sandboxFailureStep(ctx context.Context, loop *coxv1alpha1.Loop, changedIn bool) (stop, changed, pending bool) {
	changed = changedIn
	deletedStop, deletedChanged, deletedPending := r.deletedSandboxPodStep(ctx, loop)
	changed = changed || deletedChanged
	if deletedStop {
		return true, changed, deletedPending
	}
	podBefore, sinceBefore := configErrorRecord(loop)
	f, serr := r.sandboxFailure(ctx, loop)
	if pod, since := configErrorRecord(loop); pod != podBefore || !since.Equal(sinceBefore) {
		changed = true
	}
	if serr != nil {
		// A transient read error (the sandbox pod read failed): no decision
		// (I49: a failed read is never a failure decision). Requeue.
		logf.FromContext(ctx).Error(serr, "sandbox pod read for the F6 failure check failed; no decision", "loop", loop.Name)
		return false, changed, true
	}
	if f != nil {
		return true, r.applySandboxFailure(ctx, loop, f) || changed, false
	}
	if r.applySandboxNotStarting(ctx, loop) {
		changed = true
	}
	if r.applySandboxFenceNotReady(ctx, loop) {
		changed = true
	}
	if r.applyEnforcementNotProven(ctx, loop) {
		changed = true
	}
	return false, changed, deletedPending
}

// deletedSandboxPodStep handles a sandbox pod that is being deleted (a node drain,
// kubectl delete pod) and whose agent ended without a claim that can still advance
// the Loop (T-183). The runner writes no claim when it is stopped, so this says
// nothing about the phase: the Loop waits until the pod is gone, and the next pod
// does the phase again. The wall-clock budget goes on in that time. A pod that the
// operator replaces after a phase is handled the same way: its claim is used.
//
// The wait has a limit, because a pod can stay for ever (a finalizer that nobody
// removes). After it the Loop fails. A sandbox retry would not help: the new pod
// needs the name of the old one.
//
// Only Planning and Implementing need this pod, so in no other phase does it fail
// the Loop. The results are those of sandboxFailureStep.
func (r *LoopReconciler) deletedSandboxPodStep(ctx context.Context, loop *coxv1alpha1.Loop) (stop, changed, pending bool) {
	reader := r.apiReader
	if reader == nil {
		if r.Client == nil {
			return false, false, false
		}
		reader = r
	}
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, pod); err != nil {
		return false, false, false // gone, or no decision on a failed read (I49)
	}
	if pod.DeletionTimestamp == nil {
		return false, false, false
	}
	end, leftClaim := "", false
	if cs := agentContainerStatus(pod); cs != nil && cs.State.Terminated != nil {
		_, err := parsePhaseClaim(cs.State.Terminated.Message)
		end, leftClaim = fmt.Sprintf(" (exit %d)", cs.State.Terminated.ExitCode), err == nil
	} else if pod.Status.Phase != corev1.PodFailed {
		return false, false, false // the agent has not ended yet
	}
	claim, cerr := r.resolvePhaseClaim(ctx, loop)
	if cerr != nil && leftClaim {
		return true, false, true // the second read of the pod failed: no decision (I49)
	}
	hasClaim := cerr == nil && claim != nil
	current := hasClaim && claim.Iteration == loop.Status.Iteration && !isStalePlanningClaim(ctx, claim, loop)
	if current && claim.Status == claimSuccess && claim.ObservedPhase == loop.Status.Phase {
		return false, false, false // the claim wins (ADR-0004)
	}
	if loop.Status.Phase != coxv1alpha1.LoopPhasePlanning && loop.Status.Phase != coxv1alpha1.LoopPhaseImplementing {
		return !hasClaim, false, false
	}
	if r.operatorNow().Sub(pod.DeletionTimestamp.Time) < sandboxDeletionGrace {
		logf.FromContext(ctx).Info("Waiting until the deleted sandbox pod is gone", "pod", pod.Name)
		if !leftClaim {
			r.surfaceDeletedSandboxPod(ctx, loop, pod)
		}
		// The caller still records a blocked claim of this run.
		return !current || claim.Status == claimSuccess, false, true
	}
	return true, r.failLoopForSandbox(loop, fmt.Sprintf(
		"the sandbox pod %s is stuck in deletion: its agent ended without a claim that completes the phase%s, and the pod is still there %s after its deletion time. "+
			"First find out why the pod does not go away, for example a finalizer (kubectl get pod %s -n %s -o yaml). Then run kubectl cox retry %s",
		pod.Name, end, sandboxDeletionGrace, pod.Name, pod.Namespace, loop.Name)), false
}

// surfaceDeletedSandboxPod emits one Normal Event for each sandbox pod that
// something else than the operator deleted before its phase was done (T-183).
// Nothing else shows such a delete: it uses no attempt and changes no condition.
func (r *LoopReconciler) surfaceDeletedSandboxPod(ctx context.Context, loop *coxv1alpha1.Loop, pod *corev1.Pod) {
	if r.Recorder == nil || loop.Annotations[deletedPodNotifiedAnnotation] == string(pod.UID) {
		return
	}
	// The operator replaces a pod by deleting its Sandbox, and stops one for a
	// restore or a pause. A suspended Sandbox alone does not show that: a node drain
	// also takes the proxies, and then the operator suspends the Sandbox.
	sb := &sandboxv1beta1.Sandbox{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, sb); err != nil {
		return
	}
	if !metav1.IsControlledBy(pod, sb) || sb.DeletionTimestamp != nil || r.b2RestoreHoldSuspended(loop) {
		return
	}
	// After a resume the Sandbox runs again, but the pod that the pause stopped can
	// still be there. The deletionTimestamp is the time of the delete plus the grace
	// period.
	if resumed := pausedConditionResumeTime(loop); resumed != nil {
		var grace int64
		if pod.DeletionGracePeriodSeconds != nil {
			grace = *pod.DeletionGracePeriodSeconds
		}
		if !pod.DeletionTimestamp.Add(-time.Duration(grace) * time.Second).After(resumed.Time) {
			return
		}
	}
	// The mark comes first: without it the Event would repeat on every pass.
	if err := r.markLoop(ctx, loop, deletedPodNotifiedAnnotation, string(pod.UID)); err != nil {
		logf.FromContext(ctx).Error(err, "Could not mark the deleted sandbox pod; the Event waits for the next pass", "pod", pod.Name)
		return
	}
	r.Recorder.Eventf(loop, corev1.EventTypeNormal, sandboxPodDeletedEventReason,
		"the sandbox pod %s was deleted before the phase %s was done; the phase starts again in a new pod, and no attempt was used",
		pod.Name, loop.Status.Phase)
}

// sandboxConfigErrorBounded reports whether a container the kubelet cannot
// start has been in that state long enough to count. CreateContainerConfigError
// may be transient (the kubelet retries), so it gets a grace from the first
// time the operator saw it on this pod (recordConfigError); InvalidImageName
// is terminal (the kubelet never retries a reference it cannot parse), so it
// counts at once.
func (r *LoopReconciler) sandboxConfigErrorBounded(loop *coxv1alpha1.Loop, w *waitingConfigError) bool {
	if w.reason == sandboxInvalidImageNameReason {
		return true
	}
	_, since := configErrorRecord(loop)
	return since != nil && r.operatorNow().Sub(since.Time) >= sandboxConfigErrorGrace
}

// configErrorRecord returns the pod UID and the first time of the config error
// in the Loop's status, or "" and nil when there is none.
func configErrorRecord(loop *coxv1alpha1.Loop) (string, *metav1.Time) {
	if loop.Status.Agent == nil {
		return "", nil
	}
	return loop.Status.Agent.ConfigErrorPodUID, loop.Status.Agent.ConfigErrorSince
}

// recordConfigError keeps the first time the operator saw
// CreateContainerConfigError on this pod (I120). The time is in the Loop's
// status, so it survives an operator restart. Another pod starts a new grace,
// and so does an error that went away (w is nil or has another reason). It
// does not touch the infra-attempt count.
func (r *LoopReconciler) recordConfigError(loop *coxv1alpha1.Loop, pod *corev1.Pod, w *waitingConfigError) {
	podUID, since := configErrorRecord(loop)
	if w == nil || w.reason != sandboxConfigErrorReason {
		if loop.Status.Agent != nil {
			loop.Status.Agent.ConfigErrorPodUID = ""
			loop.Status.Agent.ConfigErrorSince = nil
		}
		return
	}
	if since != nil && podUID == string(pod.UID) {
		return
	}
	if loop.Status.Agent == nil {
		loop.Status.Agent = &coxv1alpha1.AgentStatus{}
	}
	now := r.operatorNow()
	loop.Status.Agent.ConfigErrorPodUID = string(pod.UID)
	loop.Status.Agent.ConfigErrorSince = &now
}

// waitingConfigError names a container the kubelet reports as unable to be
// configured, with the kubelet's own reason and message.
type waitingConfigError struct{ container, message, reason string }

// configErrorWaiting returns the first (init or main) container whose Waiting
// reason is CreateContainerConfigError, or nil.
func configErrorWaiting(pod *corev1.Pod) *waitingConfigError {
	for _, list := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for i := range list {
			w := list[i].State.Waiting
			if w == nil {
				continue
			}
			if w.Reason == sandboxConfigErrorReason || w.Reason == sandboxInvalidImageNameReason {
				return &waitingConfigError{container: list[i].Name, message: w.Message, reason: w.Reason}
			}
		}
	}
	return nil
}

// sandboxMountFailureEvent (F48b, F48f) returns the kubelet's mount-failure
// Event for THIS sandbox pod, or nil when there is none. The kubelet reports a
// volume it cannot mount only as an Event (FailedMount / FailedAttachVolume /
// FailedMapVolume), never in the pod status. The read is the uncached apiReader
// (an Events informer would be a cluster-wide cache of the highest-churn type
// in the API for one namespaced list per Pending pod), and on that path the
// pod's UID goes to the apiserver as a fieldSelector — the direct client sends
// MatchingFields on the request, so no field index is involved (the index rule
// belongs to the CACHED client; readVerifyJobPod passes MatchingLabels through
// the same apiReader, loop_verify_job.go). The in-memory filter below stays
// either way: it is the correctness rule (the UID/kind/name match and the
// superseded-Event comparison), and on the cached fallback path it is the only
// filter. The UID is load-bearing: the retry deletes the Sandbox, so the
// previous attempt's Events still exist in the namespace (Events outlive the pod
// by up to --event-ttl), and without the UID filter the new pod would be failed
// on the old pod's evidence, burning all attempts in a few reconciles (the
// F14/I65 UID-dedup failure mode).
func (r *LoopReconciler) sandboxMountFailureEvent(ctx context.Context, loop *coxv1alpha1.Loop, pod *corev1.Pod) (*corev1.Event, error) {
	reader := r.apiReader
	// F48f: only the apiReader path can use the selector; the cached fallback
	// (r.Client, as in envtest) would need a registered field index for
	// involvedObject.uid, which it does not have.
	filtered := reader != nil
	if reader == nil {
		if r.Client == nil {
			return nil, nil
		}
		reader = r
	}
	opts := []client.ListOption{client.InNamespace(loop.Namespace)}
	if filtered {
		// F48f: a cost measure, not the correctness rule (below): one Loop's
		// namespace holds every previous attempt's Events for up to
		// --event-ttl.
		opts = append(opts, client.MatchingFields{"involvedObject.uid": string(pod.UID)})
	}
	var events corev1.EventList
	if err := reader.List(ctx, &events, opts...); err != nil {
		return nil, err
	}
	var mount, progress *corev1.Event
	for i := range events.Items {
		ev := &events.Items[i]
		if ev.InvolvedObject.Kind != eventKindPod || ev.InvolvedObject.Name != pod.Name || ev.InvolvedObject.UID != pod.UID {
			continue
		}
		switch {
		case ev.Type == corev1.EventTypeWarning && sandboxMountFailureReasons[ev.Reason]:
			if mount == nil || eventTimestamp(ev).After(eventTimestamp(mount)) {
				mount = ev
			}
		case ev.Type == corev1.EventTypeNormal && sandboxMountProgressReasons[ev.Reason]:
			if progress == nil || eventTimestamp(ev).After(eventTimestamp(progress)) {
				progress = ev
			}
		}
	}
	if mount == nil {
		return nil, nil
	}
	// The mount may have SUCCEEDED on a later kubelet retry (a slow CSI attach,
	// a Secret created a few seconds late): the old FailedMount then stays in
	// the namespace for --event-ttl and the pod is still Pending for an
	// unrelated reason (a slow image pull — the I49 case). A later Normal
	// event for the same pod UID (SuccessfulMountVolume, Pulled, Created,
	// Started) is the kubelet's own proof that the mount is history, so a
	// FailedMount the kubelet has superseded decides nothing.
	if progress != nil && eventTimestamp(progress).After(eventTimestamp(mount)) {
		return nil, nil
	}
	return mount, nil
}

// sandboxMountProgressReasons are the kubelet's Normal Events that prove the
// volumes mounted and the container lifecycle moved on (F48b): a FailedMount
// older than one of these is historical.
var sandboxMountProgressReasons = map[string]bool{
	"SuccessfulMountVolume": true,
	"Pulled":                true,
	"Created":               true,
	"Started":               true,
}

// eventTimestamp is the Event's own clock, newest field first (kubelet events
// set lastTimestamp; events.k8s.io-style writers set eventTime). It orders two
// Events for the same object; the DECISION clock stays the operator's (r.now,
// on the pod's age), never this one.
func eventTimestamp(ev *corev1.Event) time.Time {
	switch {
	case !ev.LastTimestamp.IsZero():
		return ev.LastTimestamp.Time
	case !ev.EventTime.IsZero():
		return ev.EventTime.Time
	case !ev.FirstTimestamp.IsZero():
		return ev.FirstTimestamp.Time
	default:
		return ev.CreationTimestamp.Time
	}
}

// surfaceEventsUnreadable (F48b, F48f) makes a failed Events read visible
// (R26 I90) with a Warning Event: the mount-failure bound is blind while the
// read fails, so the Loop falls back to F48's surfacing — that degradation must
// not be silent. The gate (one Event per sandboxEventsUnreadableQuiet, marked
// on the Loop as the last Event's time) is the shared quiet-window helper
// (F83f, markAndSurfaceQuietly): a repeat inside the window emits nothing, and
// a failure that persists past it announces again, so neither a transient nor
// a permanent read failure can mute the surface. Best-effort: a failed
// annotation patch never blocks the reconcile (the condition path is
// unaffected).
func (r *LoopReconciler) surfaceEventsUnreadable(ctx context.Context, loop *coxv1alpha1.Loop, cause error) {
	logf.FromContext(ctx).Error(cause, "sandbox pod Events read failed; no mount-failure decision (the Loop is back to surfacing only)", "loop", loop.Name)
	r.markAndSurfaceQuietly(ctx, loop, quietMarker{
		key:     sandboxEventsUnreadableAnnotation,
		quiet:   sandboxEventsUnreadableQuiet,
		reason:  sandboxEventsUnreadableReason,
		message: fmt.Sprintf("the sandbox pod's events could not be read (%v); a pod that cannot mount its volumes is not bounded until this works", cause),
	})
}

// clearSandboxInfraEpisode ends a sandbox infra failure episode early (F48b,
// F48g): the count belongs to a RUN (see sandboxRunKey), not to one Sandbox —
// the operator's own retry recreates the Sandbox and must NOT reset it. The
// boundaries that call this are: (1) a phase claim the operator accepts (the
// recovery signal — a fresh pod that succeeds must not carry the old count into
// the next failure's bound), and (2) a workspace REBUILD, which replaces the
// workspace the counted failures described without moving the run key: the two
// restore completions (loop_restore.go: b2ApplyLostPVCRestore and
// b2ApplyRestoreStep's rollback branch) and the A2 empty fallback (F48h, the
// same file's b2KindLostPVC arm). The other claim-free boundaries (the verify
// iterate/re-plan, an approval advance) need no call site: applySandboxFailure
// compares sandboxRunKey and restarts the count when the run changed. Returns
// whether it changed anything.
func clearSandboxInfraEpisode(loop *coxv1alpha1.Loop) bool {
	if loop.Status.Agent == nil || (loop.Status.Agent.InfraAttempts == 0 && loop.Status.Agent.InfraSandboxUID == "" && loop.Status.Agent.InfraEpisode == "") {
		return false
	}
	loop.Status.Agent.InfraAttempts = 0
	loop.Status.Agent.InfraSandboxUID = ""
	// F48g: an empty episode key means "no episode in progress", so a claim the
	// operator holds (no phase move) cannot be mistaken for a live episode.
	loop.Status.Agent.InfraEpisode = ""
	return true
}

// sandboxRunKey names the run an infra-failure count belongs to: one
// (iteration, desiredPhase) pair (F48g). It is a PROXY for "run", and it is
// complete only for the transitions that move one of those two fields — the
// verify iterate and the onVerifyFail=Plan re-plan move `iteration`
// (loop_verify_job.go), the approve and the Planning hold move `desiredPhase`
// (loop_approval.go, loop_s4_phase.go). The rejection re-plan is the case that
// moves desiredPhase WITHOUT moving `iteration`: it goes AwaitingApproval ->
// Planning (loop_approval.go, next to PlanAttempt++), so the key compare below
// starts a new episode at the next counted failure — AND the accepted PLANNING
// claim of the re-planned attempt ends it immediately, through the F48b
// accepted-claim clear in advancePhaseFromClaim. Both halves matter: the key
// compare alone would leave the old count standing until the next failure, and
// the claim clear is what actually fires in the normal path (the re-plan's
// first act is a Planning run whose claim is accepted). The rejection arm
// itself clears nothing; it only bumps PlanAttempt and moves the conditions. A
// workspace
// rebuild is cleared by the three clears in loop_restore.go (the two restore completions
// and the A2 empty fallback, F48h). If a new transition can start a run without
// a claim and without iteration or desiredPhase moving, it must clear
// explicitly — this key will not see it.
//
// desiredPhase, not phase: the count must survive a pause, and what makes that
// true is that nothing counts while Phase == Paused (advancePhaseFromClaim
// returns before sandboxFailureStep), not a property of desiredPhase. Two pause
// entry points DO move it — the budget and stall pauses set desiredPhase =
// Paused (loop_p2d_budget.go, loop_p2e_stall.go) and the resume restores it
// (loop_p2f_paused.go) — so keeping desiredPhase in the key is defensive: if
// counting is ever enabled at Paused, a pause still cannot look like a run
// boundary. (The suspend pause leaves desiredPhase untouched —
// loop_p2f_paused.go.) `iteration` is in the key because the verify iterate
// moves it even when the phase returns to one it has already been in. No spec
// can distinguish desiredPhase from phase here (nothing counts while
// phase != desiredPhase), so this comment, not a test, is the record.
func sandboxRunKey(loop *coxv1alpha1.Loop) string {
	return fmt.Sprintf("%d/%s", loop.Status.Iteration, loop.Status.DesiredPhase)
}

// applySandboxNotStarting (F48) surfaces a sandbox pod that has been Pending
// with no container started for sandboxStartGrace: condition SandboxNotStarting
// (True) plus ONE Warning Event on the transition; cleared (False/Started)
// once the pod is no longer Pending. It decides nothing about the Loop (a slow
// image pull is indistinguishable from the pod status, I49) and returns
// whether the Loop's status changed.
func (r *LoopReconciler) applySandboxNotStarting(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	reader := r.apiReader
	if reader == nil {
		if r.Client == nil {
			return false
		}
		reader = r
	}
	sb := &sandboxv1beta1.Sandbox{}
	pod := &corev1.Pod{}
	key := client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}
	sbErr := reader.Get(ctx, key, sb)
	podErr := reader.Get(ctx, key, pod)
	if sbErr != nil || podErr != nil {
		// F48c: the pod (or its Sandbox) is GONE — the failure the condition
		// describes no longer exists, so clear it instead of leaving a frozen
		// "Pending for over 5m" on a fresh pod. A genuine READ ERROR is no
		// decision (I49): the silent false is kept for that.
		if apierrors.IsNotFound(sbErr) || apierrors.IsNotFound(podErr) {
			if conditionTruePresent(loop, sandboxNotStartingCondition) {
				setCondition(loop, sandboxNotStartingCondition, metav1.ConditionFalse, "PodGone",
					"the sandbox pod this condition described is gone; a fresh Sandbox gets its own grace")
				return true
			}
		}
		return false
	}
	if !metav1.IsControlledBy(pod, sb) {
		return false // a stale pod from a previous Sandbox: no decision
	}
	if pod.Status.Phase == corev1.PodPending && noContainerStarted(pod) {
		age := r.operatorNow().Sub(pod.CreationTimestamp.Time)
		if age < sandboxStartGrace {
			return false
		}
		if conditionTruePresent(loop, sandboxNotStartingCondition) {
			return false // already surfaced: a fixed message, so no status write per pass
		}
		// The condition message is FIXED (an age in it would change every pass
		// and cost a status write each time); the age goes in the one-shot Event.
		msg := fmt.Sprintf("the sandbox pod has been Pending for over %s with no container started; run `kubectl describe pod %s` and read its events (a Secret that does not exist reports FailedMount there, not in the pod status)",
			sandboxStartGrace, pod.Name)
		setCondition(loop, sandboxNotStartingCondition, metav1.ConditionTrue, sandboxNotStartingEventReason, msg)
		if r.Recorder != nil {
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, sandboxNotStartingEventReason,
				"the sandbox pod %s has been Pending for %s with no container started; read `kubectl describe pod %s`",
				pod.Name, age.Round(time.Second), pod.Name)
		}
		return true
	}
	if conditionTruePresent(loop, sandboxNotStartingCondition) {
		setCondition(loop, sandboxNotStartingCondition, metav1.ConditionFalse, "Started", "the sandbox pod is no longer Pending without a started container")
		return true
	}
	return false
}

// noContainerStarted is true when no init or main container of the pod is
// Running or Terminated (nothing has started yet).
func noContainerStarted(pod *corev1.Pod) bool {
	for _, list := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for i := range list {
			if list[i].State.Running != nil || list[i].State.Terminated != nil {
				return false
			}
		}
	}
	return true
}

func (r *LoopReconciler) sandboxFailure(ctx context.Context, loop *coxv1alpha1.Loop) (*sandboxFailure, error) {
	reader := r.apiReader
	if reader == nil {
		// No APIReader wired (a bare test reconciler without
		// SetupWithManager): fall back to the cached client. If THAT is also
		// nil (the S5a discard spec builds the reconciler with no client at
		// all — only the readPhaseClaim seam), there is no reader: no
		// decision (the F6 check is a no-op for a bare reconciler).
		if r.Client == nil {
			return nil, nil
		}
		reader = r
	}
	sb := &sandboxv1beta1.Sandbox{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, sb); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil // no Sandbox yet (or it is being deleted): no decision
		}
		return nil, err
	}
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil // pod not created yet (or deleted): no decision
		}
		return nil, err
	}
	// F14 (P1): the pod must be controlled by the current Sandbox. A stale
	// Failed pod from a previous Sandbox generation (the GC has not run yet)
	// is still present with the same name; without this check, sandboxFailure
	// attributes its failure to the NEW Sandbox's UID, the dedup by UID fails
	// (different UID), and the same pod termination is counted as multiple
	// infra attempts (the F14 bug: 1→2→3 in one second, Loop Failed).
	if !metav1.IsControlledBy(pod, sb) {
		return nil, nil // the pod is not controlled by the current Sandbox (stale): no decision
	}
	// F48: a Pending pod whose container the kubelet says cannot be configured
	// (CreateContainerConfigError) for longer than the grace is an infra
	// failure (bounded retry, like a Failed pod). Any other Pending/Running pod
	// is in progress: no decision (I49).
	var configErr *waitingConfigError
	if pod.Status.Phase == corev1.PodPending {
		configErr = configErrorWaiting(pod)
	}
	r.recordConfigError(loop, pod, configErr)
	if pod.Status.Phase == corev1.PodPending {
		if w := configErr; w != nil {
			if !r.sandboxConfigErrorBounded(loop, w) {
				// Inside the grace: no decision. The mount check below must not
				// run either: the kubelet configures a container only after the
				// volumes are mounted, so a FailedMount Event is an old one.
				return nil, nil
			}
			// The claim wins (ADR-0004), as on the Failed path: a valid claim
			// means the phase finished, so this is not an infra failure.
			if r.hasValidSandboxClaim(ctx, loop) {
				return nil, nil
			}
			return &sandboxFailure{
				sandboxUID:   sb.UID,
				container:    w.container,
				reason:       w.reason,
				message:      w.message,
				neverStarted: true,
			}, nil
		}
		// F48b: a volume the kubelet cannot mount is an Event-only fact (the pod
		// status says nothing — it is Pending with ContainerCreating, exactly
		// like a slow image pull), so it needs its own grace: past
		// sandboxMountGrace, a matching Warning Event on THIS pod is an infra
		// failure, bounded by the same sandboxInfraRetries as any other.
		if r.operatorNow().Sub(pod.CreationTimestamp.Time) >= sandboxMountGrace {
			ev, eerr := r.sandboxMountFailureEvent(ctx, loop, pod)
			if eerr != nil {
				// A failed Events read is no decision (I49), never a failure —
				// but the blindness is surfaced (R26 I90: a fallback must show its
				// failure) with one Warning Event per sandboxEventsUnreadableQuiet
				// (F48f: the marker re-arms, so a persistent blindness keeps
				// announcing after the previous Event has expired).
				r.surfaceEventsUnreadable(ctx, loop, eerr)
				return nil, nil
			}
			if ev != nil {
				if r.hasValidSandboxClaim(ctx, loop) {
					return nil, nil // the claim wins (ADR-0004), as on the Failed path
				}
				return &sandboxFailure{
					sandboxUID:   sb.UID,
					container:    "<pod>",
					reason:       ev.Reason,
					message:      ev.Message,
					mountFailure: true,
				}, nil
			}
		}
		return nil, nil
	}
	// A pod that has not FAILED (Running): no decision (I49 — an in-progress
	// agent is never a failure).
	if pod.Status.Phase != corev1.PodFailed {
		return nil, nil
	}
	if pod.DeletionTimestamp != nil {
		return nil, nil // deleted after deletedSandboxPodStep read it: the next pass decides
	}
	agent := agentContainerStatus(pod)
	if agent == nil {
		// No agent container status yet (the pod failed before the agent
		// registered — e.g. a workspace init failure): still a failed pod with
		// no claim; the decision below is the same (surface + retry) but the
		// condition names the pod-level reason instead of a container's.
		podReason, podMsg := podStatusMessage(pod)
		podReason, podMsg = sandboxFailureReason(podReason, podMsg)
		return &sandboxFailure{
			sandboxUID: sb.UID,
			container:  "<pod>",
			reason:     podReason,
			message:    podMsg,
			podFailed:  true,
		}, nil
	}
	// The agent container has a live (non-terminated) state: the pod is in
	// progress (Running/Waiting), not a failure without a claim (I49: no
	// decision).
	if agent.State.Terminated == nil && agent.LastTerminationState.Terminated == nil {
		return nil, nil
	}
	// The agent container terminated: if the termination carried a VALID
	// claim, the claim wins (ADR-0004: the claim channel is the only thing
	// that advances) and this is NOT a sandbox infrastructure failure —
	// the evict-and-exit race the reviewer observed (the agent exited 0 at
	// about the same moment as the kubelet eviction) advances the Loop
	// instead of retrying the sandbox. A malformed or absent claim is no
	// claim: the F6 failure stands.
	if r.hasValidSandboxClaim(ctx, loop) {
		return nil, nil
	}
	// The agent container terminated WITHOUT a valid claim: this is the
	// failure the F6 check is for (the claim reader already returned nothing
	// or a malformed claim). Surface the container's termination evidence.
	term := lastEnd(agent)
	if endedWithoutProof(term) {
		return nil, nil // no harness ran: replaceEvictedHeldPod replaces the pod
	}
	// The pod-level status carries the KUBELET's word for the failure — on
	// an eviction the kubelet sets pod.status.reason="Evicted" and
	// pod.status.message ("Usage of EmptyDir volume tmp exceeds the limit
	// 100Mi") while the container's termination reason is the coarser
	// "Error" (exit 137). Prefer the pod status when set; fall back to the
	// container's (the doc promise on AgentFailedCondition — its reason is
	// the termination reason, its message the kubelet message). A
	// DisruptionTarget/TerminationByKubelet condition message is a secondary
	// source for the kubelet text (its Status=True marks the target, not a
	// failure condition, so it is never scanned as one).
	reason, message := term.Reason, term.Message
	if podReason, podMsg := podStatusMessage(pod); podReason != podFailedReason {
		reason = podReason
		if podMsg != "" {
			message = podMsg
		}
	}
	// F89/F89b: the reason handed to setCondition must be one the CONDITION
	// schema can store. An empty ContainerStateTerminated.Reason (F89) or a
	// free-text pod.status.reason the pattern rejects (F89b) would otherwise
	// reach the API server, which rejects the WHOLE status write: AgentFailed
	// never persists and neither does status.agent.infraAttempts (mutated by
	// applySandboxFailure just before the shared write), so the dedupe never
	// engages, the bounded retry never exhausts, and the Loop recreates the
	// sandbox forever.
	reason, message = sandboxFailureReason(reason, message)
	return &sandboxFailure{
		sandboxUID: sb.UID,
		container:  agent.Name,
		reason:     reason,
		exitCode:   term.ExitCode,
		message:    message,
		podFailed:  true,
		advice:     cmp.Or(r.agentMemoryAdvice(loop, reason), oldRunnerAdvice(pod, term.ExitCode)),
	}, nil
}

// applySandboxFailure is the F6 bounded-retry decision for a sandbox pod that
// failed without a claim. It mirrors applyVerifyInfraFailure (I65):
//
//  1. it SURFACES the failure (I90): the AgentFailed condition (True, the
//     container's reason + the kubelet message) and a Warning Event per retry
//     and on the final failure — the wedge F6 fixes (a silent Planning) is
//     made visible;
//  2. it counts the failure into status.agent.infraAttempts (the
//     per-Sandbox-UID guard, infraSandboxUID — a re-read of the same failing
//     Sandbox does not double-count, the I65 P1-A pattern);
//  3. while within the bound (sandboxInfraRetries recreations) it DELETES the
//     Sandbox so the next reconcile recreates a fresh one (a NEW Sandbox —
//     the operator never mutates a running one; the workspace survives on
//     the per-Loop PVC) and requeues; and
//  4. once exhausted it fails the Loop with the distinct SandboxFailed
//     reason (the Failed condition, phase Failed, the Warning Event).
//
// It returns changed (whether the Loop's status was mutated this call — the
// caller ORs it in and persists in the shared Status().Update). A failed
// delete is returned as an error (the reconcile retries; the attempt count is
// already persisted, so a re-reconcile does not double-count — the same
// failed-delete handling as applyVerifyInfraFailure).
func (r *LoopReconciler) applySandboxFailure(ctx context.Context, loop *coxv1alpha1.Loop, f *sandboxFailure) bool {
	log := logf.FromContext(ctx)
	msg := sandboxFailureMessage(f)
	// I90: surface the failure. The condition carries the reason + the kubelet
	// message ("Usage of EmptyDir volume tmp exceeds the limit 100Mi"); the
	// message is kubelet-recorded (not the runner's clock, not the agent's
	// claim — there is no claim, which is the whole point).
	setCondition(loop, sandboxFailedCondition, metav1.ConditionTrue, f.reason, msg)
	if loop.Status.Agent == nil {
		loop.Status.Agent = &coxv1alpha1.AgentStatus{}
	}
	// I65 P1-A (mirrored): count at most ONE infra attempt per Sandbox UID. A
	// re-read of the same failing Sandbox (the reconcile re-ran before the
	// delete completed, or the stale pod still owned by the old Sandbox) must
	// not burn another attempt. A NEW UID may add an attempt; it never clears
	// the count (F48e): this guarded increment is not a reset site. The reset
	// sites are an accepted claim (clearSandboxInfraEpisode, called from
	// advancePhaseFromClaim), a completed restore — the lost-PVC/fork rebuild
	// and the rollback — and the A2 empty-workspace rebuild (all three in
	// loop_restore.go), and a change of run (the key compare below).
	if loop.Status.Agent.InfraSandboxUID != "" && string(f.sandboxUID) == loop.Status.Agent.InfraSandboxUID {
		// Already counted: re-issue the delete if the Sandbox is still present
		// and not Terminating (a transient delete failure left it in place),
		// and keep the condition + Event visible. Never a controller error,
		// never a double-count.
		if r.ReissueSandboxDelete(ctx, loop) {
			return true
		}
		log.Info("sandbox failure re-read (same UID); skipping (already counted)", "loop", loop.Name, "attempt", loop.Status.Agent.InfraAttempts)
		return false
	}
	// F48g: a different RUN starts a different episode. The count's key is the
	// run (iteration + desiredPhase), not the Sandbox: the transitions that
	// start a new run without a phase claim (the verify iterate/re-plan, an
	// approval advance, a rollback) cannot be cleared by the claim clear, and
	// at Verifying that clear is unreachable while a mount failure can still be
	// counted — so the old count would make the new run's first failure look
	// like attempt 3 and fail the Loop terminally. The UID dedupe above stays
	// FIRST: during the recycle window the outgoing run's Terminating pod is
	// still readable, and the UID match is what stops it being counted again.
	if ep := sandboxRunKey(loop); loop.Status.Agent.InfraEpisode != ep {
		// P3-7 (review-postmerge-10): the reset is a state change with a
		// source, so it is recorded — an operator watching the Loop sees the
		// count start again with no trace of why otherwise. A log line, not a
		// condition/Event: this happens once per run boundary, not per pod.
		if n := loop.Status.Agent.InfraAttempts; n > 0 {
			log.Info("sandbox failure episode reset (the run changed); the previous count does not carry into the new run",
				"loop", loop.Name, "from", loop.Status.Agent.InfraEpisode, "to", ep, "discardedAttempts", n)
		}
		loop.Status.Agent.InfraAttempts = 0
		loop.Status.Agent.InfraEpisode = ep
	}
	loop.Status.Agent.InfraAttempts++
	loop.Status.Agent.InfraSandboxUID = string(f.sandboxUID)
	attempt := loop.Status.Agent.InfraAttempts
	if attempt > sandboxInfraRetries {
		// Exhausted: fail the Loop with the distinct reason. The Failed
		// condition carries the durable record; the AgentFailed condition is
		// cleared (the Failed condition supersedes it).
		setCondition(loop, string(coxv1alpha1.LoopPhaseFailed), metav1.ConditionTrue,
			sandboxInfraFailedCondition,
			fmt.Sprintf("sandbox failed without a phase claim after %d attempts (%s)", attempt, msg))
		clearCondition(loop, sandboxFailedCondition)
		loop.Status.Phase = coxv1alpha1.LoopPhaseFailed
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseFailed
		bumpLoopCompletion("failed", "sandbox_infra")
		if r.Recorder != nil {
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, sandboxInfraFinalEventReason,
				"sandbox failed without a phase claim after %d attempts: %s", attempt, msg)
		}
		return true
	}
	// Within the bound: surface + recreate the Sandbox and requeue.
	if r.Recorder != nil {
		r.Recorder.Eventf(loop, corev1.EventTypeWarning, sandboxInfraRetryEventReason,
			"sandbox pod failed without a phase claim (attempt %d of %d); recreating the sandbox: %s",
			attempt, sandboxInfraRetries+1, msg)
	}
	if r.DeleteSandboxForRetry(ctx, loop) {
		// A failed delete: the attempt count is already persisted, so the next
		// reconcile sees the same failing Sandbox and the same count and
		// retries the delete (never a controller error, never a wedge).
		log.Error(nil, "failed to delete sandbox for recreate; requeueing (will retry)", "loop", loop.Name, "attempt", attempt)
		return true
	}
	log.Info("sandbox pod failed without a claim; recreating the sandbox", "loop", loop.Name, "attempt", attempt)
	return true
}

// DeleteSandboxForRetry deletes the Loop's Sandbox so the next reconcile
// recreates it fresh (the F6 sandbox infra-retry, the I65 verify-Job-recreate
// pattern). It returns true when the delete FAILED (the caller requeues and
// retries on the next reconcile) and false when it succeeded or the Sandbox
// is already gone (nothing to delete — the recreate is the next reconcile's
// ensureSandbox work).
func (r *LoopReconciler) DeleteSandboxForRetry(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	sb := &sandboxv1beta1.Sandbox{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, sb); err != nil {
		if apierrors.IsNotFound(err) {
			return false // already gone
		}
		// A failed read is treated as "delete unknown" — the caller requeues
		// and retries; it is NOT a controller error (never a wedge).
		return true
	}
	if sb.DeletionTimestamp != nil {
		return false // already Terminating: the GC is handling it
	}
	// Background propagation deletes the pod with the Sandbox (the D27
	// pattern: the apiserver's default ORPHAN propagation leaves the stale
	// pod in place without a GC, and the pod would carry the failed agent
	// statuses into the new Sandbox's read-back). The fresh Sandbox is
	// created on the next reconcile (the name is still taken until the
	// apiserver deletes async — the same requeue dance the D27 stale-guard
	// uses).
	if err := r.Delete(ctx, sb, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
		return true
	}
	return false
}

// ReissueSandboxDelete re-issues the background delete of the Loop's Sandbox
// when it is still present and NOT yet Terminating (a transient delete
// failure left it in place — the I65 P1-A re-read path). It returns true
// when it re-issued (the caller requeues) and false when the Sandbox is gone
// or already Terminating (the GC is handling it).
func (r *LoopReconciler) ReissueSandboxDelete(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	sb := &sandboxv1beta1.Sandbox{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, sb); err != nil {
		if apierrors.IsNotFound(err) {
			return false // gone: nothing to re-issue
		}
		return false // a read failure: no decision (I49)
	}
	if sb.DeletionTimestamp != nil {
		return false // already Terminating
	}
	if err := r.Delete(ctx, sb, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
		return true
	}
	return true
}

// sandboxFailureMessage builds the human-readable failure message for the
// AgentFailed condition / Events / the SandboxFailed Failed-condition:
// it names the failed container and its termination reason + exit code, plus
// the kubelet message (the eviction reason, "Usage of EmptyDir volume tmp
// exceeds the limit 100Mi") when the status carries one. A failed pod with
// no agent container status names the pod-level condition instead.
func sandboxFailureMessage(f *sandboxFailure) string {
	if f == nil {
		return "sandbox pod failed without a phase claim"
	}
	if f.mountFailure {
		s := "the sandbox pod cannot start: the kubelet cannot mount its volumes (" + f.reason + ")"
		if f.message != "" {
			s += ": " + truncate(s4ClaimMaxBytes, f.message)
		}
		return s
	}
	if f.neverStarted {
		s := "the sandbox pod's " + f.container + " container has not started (waiting: " + f.reason + ")"
		if f.message != "" {
			s += ": " + truncate(s4ClaimMaxBytes, f.message)
		}
		return s
	}
	s := "the sandbox pod's " + f.container + " container terminated without a phase claim"
	if f.reason != "" {
		s += " (reason " + f.reason
		if f.exitCode != 0 {
			s += ", exit " + strconv.FormatInt(int64(f.exitCode), 10)
		}
		s += ")"
	} else if f.exitCode != 0 {
		s += fmt.Sprintf(" (exit %d)", f.exitCode)
	}
	if f.advice != "" {
		s += "; " + f.advice
	}
	if f.message != "" {
		s += ": " + truncate(s4ClaimMaxBytes, f.message)
	}
	return s
}

// clearRecoveredCondition is the operator's "recovered" clear for a SURFACE
// condition the operator itself sets (AgentFailed — F6): it upserts the
// condition to False / Recovered, and returns false (a no-op) when the
// condition is absent or already False. Unlike clearCondition (which removes
// a user-set condition), the recovered state is left in place as the audit
// record that the Loop recovered (the I90 visibility: the condition's
// LastTransitionTime is when the recovery was observed).
func clearRecoveredCondition(loop *coxv1alpha1.Loop, condType string) bool {
	for i := range loop.Status.Conditions {
		if loop.Status.Conditions[i].Type == condType {
			if loop.Status.Conditions[i].Status != metav1.ConditionTrue {
				return false // absent or already False: no change
			}
			loop.Status.Conditions[i].Status = metav1.ConditionFalse
			loop.Status.Conditions[i].Reason = "Recovered"
			loop.Status.Conditions[i].Message = "the sandbox failure is no longer detected"
			loop.Status.Conditions[i].LastTransitionTime = metav1.Now()
			return true
		}
	}
	return false // absent: a no-op
}

// agentContainerStatus returns the agent container's status (nil when the
// pod has no agent container status yet).
func agentContainerStatus(pod *corev1.Pod) *corev1.ContainerStatus {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == agentContainerNameS4 {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}

const podFailedReason = "PodFailed"

// sandboxFailureReason turns the kubelet's failure reason into one the
// CONDITION schema can store, keeping the kubelet's own words in the message
// (pod.status.reason and ContainerStateTerminated.Reason are both free text —
// see podStatusMessage, which copies the pod-level one verbatim — so a value
// like "Low on ephemeral-storage" fails the condition's
// ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$ and the API server rejects the whole
// status write: F89's chain).
//
// Both fallbacks — "the kubelet recorded no reason" and "a reason this schema
// cannot store" — land on podFailedReason because that is the value the other
// sandbox-failure paths already use (podStatusMessage's default, so a reader
// keeps one vocabulary), and the two cases are told apart in the MESSAGE, not
// in the reason: that is where the kubelet's evidence belongs, and where it is
// preserved. The setCondition guard substitutes conditionReasonUnknown instead,
// deliberately: that one flags a caller's bug, not a pod failure, and it must
// not look like a plausible cause.
//
// Do NOT normalise inside podStatusMessage: its "reason != podFailedReason"
// return is a sentinel for "the pod status has a reason of its own", and
// normalising there would make a free-text pod reason look like "no pod reason",
// so the container's coarser reason would win while the pod text quietly moved
// into the message.
func sandboxFailureReason(reason, message string) (string, string) {
	if reason == "" {
		return podFailedReason, message
	}
	if storableConditionReason(reason) {
		return reason, message
	}
	raw := "the kubelet recorded the failure reason " + strconv.Quote(reason) +
		", which the condition schema cannot store"
	if message != "" {
		raw += ": " + message
	}
	return podFailedReason, raw
}

// podStatusMessage returns the pod-level failure evidence from the POD
// STATUS (the kubelet's own words): pod.status.reason ("Evicted", "Low
// on ephemeral-storage", ...) and pod.status.message ("Usage of EmptyDir
// volume tmp exceeds the limit 100Mi") when set. A DisruptionTarget
// condition set to TerminationByKubelet (Status=True — it marks the pod as
// a disruption target, not a failure condition) is a SECONDARY source for
// the message only; the generic failure conditions (Ready=False/PodFailed,
// ContainersReady=False) carry no message and are deliberately NOT scanned
// (a real failed pod's Ready condition is reason PodFailed with an empty
// message — scanning it would hide the kubelet text). The caller still
// treats the pod as failed — pod.Status.Phase is the primary signal.
func podStatusMessage(pod *corev1.Pod) (string, string) {
	reason := podFailedReason
	if pod.Status.Reason != "" {
		reason = pod.Status.Reason
	}
	message := pod.Status.Message
	if message == "" {
		for i := range pod.Status.Conditions {
			c := &pod.Status.Conditions[i]
			if c.Type == corev1.DisruptionTarget && c.Status == corev1.ConditionTrue && c.Reason == "TerminationByKubelet" {
				message = c.Message
				if reason == podFailedReason {
					reason = "Evicted"
				}
			}
		}
	}
	return reason, message
}

// truncate caps s to n bytes (the I90 condition/Event messages must stay
// readable; a kubelet message that grows past the cap is truncated, not
// silently dropped).
func truncate(n int, s string) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
