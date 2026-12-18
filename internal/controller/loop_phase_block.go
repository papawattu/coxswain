package controller

import (
	"context"
	"fmt"
	"strings"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// clearStalePhaseBlockSurface (I47 follow-up, P3) clears the PhaseBlocked
// hold surface (the condition AND the episode count together) when the Loop
// is terminal and the surface has gone stale: the Loop failed by ANOTHER
// path while held (a budget or stall failure, a reject, an unschedulable
// sandbox) or advanced to Succeeded while the condition lingered. The
// surface is only set while the Loop is non-terminal, so on a terminal Loop
// it is by definition stale.
//
// The exception is the bound's own terminal transition (the Failed
// condition's reason is PhaseBlocked): that path clears the condition
// itself and KEEPS status.phaseBlock as the audit trail of the episode,
// so it is left untouched.
//
// It runs in the Reconcile's early clear pass (before every terminal-phase
// short-circuit that would skip a Failed Loop, the f84cF56Surfaces pattern);
// the condsBefore snapshot (taken just before it) makes the condition-only
// change persist. It returns true when it cleared something.
func (r *LoopReconciler) clearStalePhaseBlockSurface(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	if !isTerminalPhase(loop.Status.Phase) {
		return false
	}
	if loop.Status.Phase == coxv1alpha1.LoopPhaseFailed {
		for i := range loop.Status.Conditions {
			c := &loop.Status.Conditions[i]
			if c.Type == string(coxv1alpha1.LoopPhaseFailed) &&
				c.Status == metav1.ConditionTrue &&
				isPhaseBlockTerminalReason(c.Reason) {
				// The bound's own terminal record (the general PhaseBlocked
				// reason or the T-111 StepBudgetExhausted one): the count is
				// the audit trail, and the condition is already cleared.
				return false
			}
		}
	}
	if !conditionTruePresent(loop, coxv1alpha1.PhaseBlockedCondition) && loop.Status.PhaseBlock == nil {
		return false
	}
	clearCondition(loop, coxv1alpha1.PhaseBlockedCondition)
	loop.Status.PhaseBlock = nil
	logf.FromContext(ctx).V(1).Info("cleared the stale PhaseBlocked surface", "loop", loop.Name, "phase", loop.Status.Phase)
	return true
}

// I47 follow-up (design note I47-COMMIT-BLOCK-SURFACE.md, PR #570): surface
// the blocked-claim hold (the runner's last claim is status=blocked and the
// phase advance waits for the next agent run's claim) as a PhaseBlocked
// condition + one Warning Event per transition (option A), and bound the
// hold: the DISTINCT blocked terminations for the same phase+iteration
// episode are counted and, once the bound is exhausted, the Loop fails
// terminally with the distinct PhaseBlocked reason (option C — the F6/I65
// bounded-failure pattern mirrored onto the hold, with the F6/I65
// identity-dedupe: the count is keyed to the termination's identity, not to
// a time interval). The motivating case is the I47 commit-cap deadlock (a
// >1 MiB untracked file blocks the commit on every run), which otherwise
// holds the Loop forever with no visible reason.
//
// ADR-0005 is preserved: the phase machine advances only on a valid claim.
// The PhaseBlocked condition is a SURFACE (I90) and the input to the count;
// the terminal failure at the bound is a separate operator decision (like
// F6's SandboxFailed), not a new advance path.

const (
	// phaseBlockConditionReason is the condition reason for the PhaseBlocked
	// condition and for the terminal Failed condition the bound exhaustion
	// writes (the F6 convention: the Failed condition's reason names the
	// distinct failure class) — for a general blocked episode. A step-budget
	// episode carries stepBudgetExhaustedReason instead (T-111).
	phaseBlockConditionReason = "PhaseBlocked"

	// phaseBlockFailedEventReason is the Warning Event reason on the
	// terminal transition (I90: every state change has an Event; the
	// transition into the hold uses phaseBlockConditionReason, or
	// stepBudgetExhaustedReason for a step-budget episode — T-111).
	phaseBlockFailedEventReason = "PhaseBlockFailed"

	// stepBudgetExhaustedReason (T-111) is the distinct condition reason for
	// the runner's step-budget exhaustion: when the episode's blocked claims
	// carry the runner's one-line maxSteps refusal, the PhaseBlocked hold
	// condition (below the bound), the hold Warning Event, the terminal
	// Failed condition (in place of phaseBlockConditionReason) and the
	// terminal Warning Event (in place of phaseBlockFailedEventReason) all
	// carry it. A consumer reading status.conditions[].reason then tells
	// "raise spec.loop.maxSteps or shrink the goal" (the remedy documented
	// in docs/OPERATOR.md) apart from "fix the workspace" (the I47
	// commit-cap case) without parsing the message, which keeps the
	// runner's one-line reason in either case.
	stepBudgetExhaustedReason = "StepBudgetExhausted"

	// stepBudgetBlockedReason is the runner's one-line blockedReason for a
	// run that reaches its model-round budget (COX_MAX_STEPS) without a
	// final answer (the literal at runner/runner.go:764; documented at
	// runner/cmd/main.go:35). Matching it on the claim is what gives the
	// exhaustion its own reason (T-111, option 1: the runner's stable reason
	// string, no claim schema change).
	stepBudgetBlockedReason = "maxSteps reached without a final answer"

	// phaseBlockMaxAttempts is the bound: the DISTINCT blocked terminations
	// counted for one phase+iteration episode before the Loop fails
	// terminally. Three, like F6's sandbox-infra bound: enough to ride out a
	// kubelet restart or a transient, not a self-sustaining deadlock (the
	// I47 case: every run re-leaves the same too-big file and the commit
	// keeps refusing). The count is keyed to the termination's identity, not
	// to time: a re-read of the same termination (the reader's
	// LastTerminationState fallback while the restarted agent runs) never
	// counts again, whatever the clock does.
	phaseBlockMaxAttempts = 3

	// phaseBlockMessageMax caps the blockedReason carried in the condition
	// message and the terminal Event (the condition schema allows more, but
	// `kubectl cox describe` prints the message on one line — keep the
	// offender visible without a wall of text).
	phaseBlockMessageMax = 512
)

// isModelUnavailableClaim is the I89 predicate (loop_s4_phase.go): a blocked
// claim whose reason carries ModelUnavailable keeps its own handling (the
// ModelAvailable condition) and is never counted or surfaced by the
// PhaseBlocked machinery.
func isModelUnavailableClaim(claim *PhaseClaim) bool {
	return claim.Status == claimBlocked && strings.Contains(claim.BlockedReason, "ModelUnavailable")
}

// isStepBudgetBlockedClaim (T-111) reports whether the claim is the
// runner's step-budget exhaustion: a blocked claim whose reason carries
// the runner's one-line maxSteps refusal. Such an episode is handled by the
// same bounded hold (count, bound, terminal failure) but carries the
// distinct stepBudgetExhaustedReason on the hold condition and the terminal
// Failed condition (in place of phaseBlockConditionReason) and on the
// terminal Warning Event (in place of phaseBlockFailedEventReason).
func isStepBudgetBlockedClaim(claim *PhaseClaim) bool {
	return claim.Status == claimBlocked &&
		strings.Contains(claim.BlockedReason, stepBudgetBlockedReason)
}

// isPhaseBlockTerminalReason (T-111) reports whether a terminal Failed
// condition's reason is one of the bounded-hold terminal records: the
// general phaseBlockConditionReason or the stepBudgetExhaustedReason. It
// keeps clearStalePhaseBlockSurface from clearing the bound's own terminal
// record (and its phaseBlock audit trail) for either reason.
func isPhaseBlockTerminalReason(reason string) bool {
	return reason == phaseBlockConditionReason || reason == stepBudgetExhaustedReason
}

// phaseBlockEpisode is the count's key: the blocked-claim episode the
// operator is holding. A claim from a different episode (a new
// status.iteration or a different observed phase — a verify-iterate, a
// re-plan, a phase recycled by a reject) starts a fresh count: the bound is
// for one failure, not the Loop's whole life.
func phaseBlockEpisode(claim *PhaseClaim) string {
	return fmt.Sprintf("%d/%s", claim.Iteration, claim.ObservedPhase)
}

// phaseBlockMessage caps the runner's blockedReason for the condition
// message and the Events.
func phaseBlockMessage(reason string) string {
	if len(reason) <= phaseBlockMessageMax {
		return reason
	}
	return reason[:phaseBlockMessageMax] + "…"
}

// applyPhaseBlockedSurfacing (I47 follow-up, PR #570) runs at the point
// advancePhaseFromClaim has accepted a claim (stale-iteration, stale-
// planAttempt, consumed-claim and PlanMismatch/PlanChanged handled) and is
// about to record it. It returns (terminal, changed): terminal means the
// bounded count exhausted and the Loop was set to Failed in place (the
// caller must stop the rest of the claim handling — no progress write, no
// advance); changed means the Loop's status was mutated on this pass and
// the caller must persist it.
//
// Treatment by claim kind:
//   - ModelUnavailable (the I89 special case): untouched — it keeps its own
//     handling (the ModelAvailable condition). A PhaseBlocked hold surfaced
//     by an EARLIER general blocked claim is stale the moment the
//     ModelUnavailable claim takes over and is cleared (the ModelAvailable
//     surface is the active one).
//   - PlanMismatch / PlanChanged (the I93/B3 special cases): their branches
//     ran above and keep their own handling; the handler never surfaces or
//     counts them, and a stale blocked-claim hold is cleared (the phase
//     re-holds for re-approval).
//   - a blocked claim (the general case, the I47 commit refusal included):
//     the PhaseBlocked condition is set (message = the capped blockedReason,
//     so `kubectl cox describe` names the offender) with one Warning Event
//     per transition into True (a re-queued claim on an already-True
//     condition does not re-emit — the PlanHashMismatch convention); the
//     episode's count advances only when the TERMINATION'S IDENTITY changes
//     (the reader's TerminationKey — a re-read of the same termination,
//     whatever the clock does, and a new reconciler seeing the same pod
//     state, never count); at the bound the Loop fails terminally (Failed
//     phase + Failed condition reason PhaseBlocked + the PhaseBlockFailed
//     Warning Event + the PhaseBlocked condition cleared, the Failed
//     condition carrying the durable record — F6's AgentFailed handling
//     mirrored). T-111: a step-budget episode (isStepBudgetBlockedClaim —
//     the runner's one-line maxSteps refusal) gets the distinct
//     StepBudgetExhausted reason on the hold condition, the hold Event, the
//     terminal Failed condition and the terminal Event instead; every other
//     blocked reason keeps PhaseBlocked / PhaseBlockFailed exactly as
//     before, and the runner's one-line reason stays in the message in both
//     cases.
//   - any other (success) claim for the phase: the condition is cleared and
//     the episode count removed (the hold is resolved). The advance itself
//     is recordPhaseClaim's business, exactly as before.
func (r *LoopReconciler) applyPhaseBlockedSurfacing(ctx context.Context, loop *coxv1alpha1.Loop, claim *PhaseClaim) (terminal, changed bool) {
	// The I89 special case keeps its own handling (applyModelAvailableCondition
	// runs after recordPhaseClaim). Never surfaced, never counted. A
	// PhaseBlocked hold surfaced by an earlier general blocked claim is stale
	// once the ModelUnavailable claim takes over (the ModelAvailable
	// condition is the active surface): clear it, like the PlanMismatch /
	// PlanChanged guard below.
	if isModelUnavailableClaim(claim) {
		if conditionTruePresent(loop, coxv1alpha1.PhaseBlockedCondition) || loop.Status.PhaseBlock != nil {
			clearCondition(loop, coxv1alpha1.PhaseBlockedCondition)
			loop.Status.PhaseBlock = nil
			return false, true
		}
		return false, false
	}
	// The I93/B3 special cases keep their own handling: the PlanMismatch and
	// PlanChanged branches above run FIRST and fall through to here, so the
	// handler must not surface or count those claims. The guard keys on the
	// claim signal alone (NOT on the approved hash): the branches have already
	// cleared the PlanApproved condition from the loop, so the hash is gone by
	// the time this runs. If a blocked-claim hold was already surfaced for the
	// phase, it is stale once the phase re-holds for re-approval: clear it (the
	// AwaitingApproval hold is the active one).
	if claim.PlanMismatch || claim.PlanChanged {
		if conditionTruePresent(loop, coxv1alpha1.PhaseBlockedCondition) || loop.Status.PhaseBlock != nil {
			clearCondition(loop, coxv1alpha1.PhaseBlockedCondition)
			loop.Status.PhaseBlock = nil
			return false, true
		}
		return false, false
	}
	log := logf.FromContext(ctx)

	if claim.Status != claimBlocked {
		// A non-blocked claim for the current phase resolves the hold: clear
		// the surface and drop the episode count. (recordPhaseClaim then
		// records the claim and advances as usual.)
		if conditionTruePresent(loop, coxv1alpha1.PhaseBlockedCondition) || loop.Status.PhaseBlock != nil {
			clearCondition(loop, coxv1alpha1.PhaseBlockedCondition)
			loop.Status.PhaseBlock = nil
			log.Info("blocked-claim hold resolved; clearing the PhaseBlocked condition",
				"loop", loop.Name, "phase", loop.Status.Phase, "status", claim.Status)
			return false, true
		}
		return false, false
	}

	// C: the bounded count, keyed to the TERMINATION'S IDENTITY (the F6/I65
	// identity-dedupe pattern, not a time throttle). The operator never
	// acknowledges claims, and the live reader falls back to the agent
	// container's LastTerminationState while the restarted agent runs — so
	// the SAME blocked claim is re-read on every reconcile (a pod event, an
	// operator restart, the next backoff wake) until a new termination
	// replaces it. The count advances only when the termination identity
	// changes: a re-read of one stable termination, whatever the clock does,
	// never counts; each genuine new blocked run (a new FinishedAt, or a
	// recreated pod with a new UID) counts. A claim from a
	// new episode (iteration or phase) starts a fresh count.
	episode := phaseBlockEpisode(claim)
	key := claim.TerminationKey
	pb := loop.Status.PhaseBlock
	switch {
	case pb == nil || pb.Episode != episode:
		loop.Status.PhaseBlock = &coxv1alpha1.PhaseBlockStatus{Episode: episode, Attempts: 1, LastCountedClaim: key}
	case pb.LastCountedClaim != key:
		// A new termination for the same episode: a new attempt.
		pb.Attempts++
		pb.LastCountedClaim = key
	default:
		// The same termination re-read: no count (the surface handling above
		// is idempotent — no condition re-set, no Event re-emit).
	}
	pb = loop.Status.PhaseBlock
	msg := phaseBlockMessage(claim.BlockedReason)

	// T-111: the reason the episode's surfaces carry. A step-budget
	// episode (the runner's one-line maxSteps refusal) gets the distinct
	// StepBudgetExhausted reason on the hold condition and the terminal
	// Failed condition (in place of PhaseBlocked) and on the terminal
	// Event (in place of PhaseBlockFailed); every other blocked reason
	// keeps the general reasons (the I47 commit-cap behaviour, unchanged).
	condReason := phaseBlockConditionReason
	termEventReason := phaseBlockFailedEventReason
	if isStepBudgetBlockedClaim(claim) {
		condReason = stepBudgetExhaustedReason
		termEventReason = stepBudgetExhaustedReason
	}

	// A: the condition + one Warning Event per transition into True. The
	// Event is emitted BEFORE the status write (the PlanHashMismatch
	// convention: if the status update conflicts, the requeue re-reads the
	// claim; the Event is a diagnostic, never a gate input).
	if !conditionTruePresent(loop, coxv1alpha1.PhaseBlockedCondition) {
		if r.Recorder != nil {
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, condReason,
				"phase %s blocked: %s", claim.ObservedPhase, msg)
		}
	}
	setCondition(loop, coxv1alpha1.PhaseBlockedCondition, metav1.ConditionTrue, condReason, msg)

	if pb.Attempts >= phaseBlockMaxAttempts {
		// The bounded hold is exhausted. The remedy for a blocked claim is
		// agent or human action on the workspace — the operator cannot retry
		// it itself (unlike a sandbox infra failure, a blocked claim means
		// the RUNNER RAN and chose to hold; recreating the sandbox re-runs
		// the same work and re-produces the same refusal). Fail the Loop
		// terminally with the distinct reason (the F6/I65 pattern: PhaseBlocked
		// for a general episode, StepBudgetExhausted for a step-budget one,
		// T-111 — the offender in the message either way) + the terminal
		// Warning Event (PhaseBlockFailed / StepBudgetExhausted), and clear
		// the PhaseBlocked condition (the Failed condition is the durable
		// record, mirroring F6). The count itself is kept on the status
		// (status.phaseBlock) as the audit trail of the episode.
		if r.Recorder != nil {
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, termEventReason,
				"phase %s held by a blocked claim %d times; failing the Loop: %s",
				claim.ObservedPhase, pb.Attempts, msg)
		}
		setCondition(loop, string(coxv1alpha1.LoopPhaseFailed), metav1.ConditionTrue,
			condReason,
			fmt.Sprintf("phase %s held by a blocked claim %d times: %s", claim.ObservedPhase, pb.Attempts, msg))
		clearCondition(loop, coxv1alpha1.PhaseBlockedCondition)
		loop.Status.Phase = coxv1alpha1.LoopPhaseFailed
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseFailed
		bumpLoopCompletion("failed", "phase_block")
		log.Info("blocked-claim hold exhausted the bounded count; failing the Loop",
			"loop", loop.Name, "phase", claim.ObservedPhase, "attempts", pb.Attempts,
			"reason", msg)
		return true, true
	}

	log.Info("blocked claim recorded; phase held",
		"loop", loop.Name, "phase", claim.ObservedPhase,
		"attempts", pb.Attempts, "maxAttempts", phaseBlockMaxAttempts,
		"reason", msg)
	return false, true
}
