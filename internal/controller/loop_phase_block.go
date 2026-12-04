package controller

// I47 follow-up (design note I47-COMMIT-BLOCK-SURFACE.md, PR #570): surface
// the blocked-claim hold (the runner's last claim is status=blocked and the
// phase advance waits for the next agent run's claim) as a PhaseBlocked
// condition + one Warning Event per transition (option A), and bound the
// hold: the blocked claims for the same phase+iteration episode are counted
// and, once the bound is exhausted, the Loop fails terminally with the
// distinct PhaseBlocked reason (option C — the F6/I65 bounded-failure
// pattern mirrored onto the hold). The motivating case is the I47
// commit-cap deadlock (a >1 MiB untracked file blocks the commit on every
// run), which otherwise holds the Loop forever with no visible reason.
//
// ADR-0005 is preserved: the phase machine advances only on a valid claim.
// The PhaseBlocked condition is a SURFACE (I90) and the input to the count;
// the terminal failure at the bound is a separate operator decision (like
// F6's SandboxFailed), not a new advance path.

import (
	"context"
	"fmt"
	"strings"
	"time"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// phaseBlockConditionReason is the condition reason for the PhaseBlocked
	// condition and for the terminal Failed condition the bound exhaustion
	// writes (the F6 convention: the Failed condition's reason names the
	// distinct failure class).
	phaseBlockConditionReason = "PhaseBlocked"

	// phaseBlockFailedEventReason is the Warning Event reason on the
	// terminal transition (I90: every state change has an Event; the
	// transition into the hold uses phaseBlockConditionReason).
	phaseBlockFailedEventReason = "PhaseBlockFailed"

	// phaseBlockMaxAttempts is the bound: the blocked claims counted for one
	// phase+iteration episode before the Loop fails terminally. Three, like
	// F6's sandbox-infra bound: enough to ride out a kubelet restart or a
	// transient, not a self-sustaining deadlock (the I47 case: every run
	// re-leaves the same too-big file and the commit keeps refusing).
	phaseBlockMaxAttempts = 3

	// phaseBlockCountInterval throttles the count: a blocked claim re-read on
	// every reconcile (the operator never acknowledges claims — advancePhase
	// FromClaim re-reads the same pod termination message on every pass) is
	// counted at most once per interval. An agent restart after a genuine
	// blocked run takes longer than the interval (model call + restart
	// backoff), so each genuine blocked run counts; the re-read of one stable
	// claim does not.
	phaseBlockCountInterval = 30 * time.Second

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
//   - ModelUnavailable (the I89 special case): untouched — returns no-op.
//   - PlanMismatch / PlanChanged (the I93/B3 special cases): their branches
//     ran above and keep their own handling; the handler never surfaces or
//     counts them, and a stale blocked-claim hold is cleared (the phase
//     re-holds for re-approval).
//   - a blocked claim (the general case, the I47 commit refusal included):
//     the PhaseBlocked condition is set (message = the capped blockedReason,
//     so `kubectl cox describe` names the offender) with one Warning Event
//     per transition into True (a re-queued claim on an already-True
//     condition does not re-emit — the PlanHashMismatch convention); the
//     episode's count advances (interval-throttled); at the bound the Loop
//     fails terminally (Failed phase + Failed condition reason PhaseBlocked
//   - the PhaseBlockFailed Warning Event + the PhaseBlocked condition
//     cleared, the Failed condition carrying the durable record — F6's
//     AgentFailed handling mirrored).
//   - any other (success) claim for the phase: the condition is cleared and
//     the episode count removed (the hold is resolved). The advance itself
//     is recordPhaseClaim's business, exactly as before.
func (r *LoopReconciler) applyPhaseBlockedSurfacing(ctx context.Context, loop *coxv1alpha1.Loop, claim *PhaseClaim, now metav1.Time) (terminal, changed bool) {
	// The I89 special case keeps its own handling (applyModelAvailableCondition
	// runs after recordPhaseClaim). Never surfaced, never counted.
	if isModelUnavailableClaim(claim) {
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

	// A blocked claim: surface it (A) and count it (C).
	episode := phaseBlockEpisode(claim)
	msg := phaseBlockMessage(claim.BlockedReason)

	// A: the condition + one Warning Event per transition into True. The
	// Event is emitted BEFORE the status write (the PlanHashMismatch
	// convention: if the status update conflicts, the requeue re-reads the
	// claim; the Event is a diagnostic, never a gate input).
	if !conditionTruePresent(loop, coxv1alpha1.PhaseBlockedCondition) {
		if r.Recorder != nil {
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, phaseBlockConditionReason,
				"phase %s blocked: %s", claim.ObservedPhase, msg)
		}
	}
	setCondition(loop, coxv1alpha1.PhaseBlockedCondition, metav1.ConditionTrue, phaseBlockConditionReason, msg)

	// C: the bounded count. Interval-throttled and keyed to the episode: a
	// re-read of the same stable claim (the operator never acknowledges
	// claims, so every reconcile sees the same termination message until the
	// pod is recycled) counts at most once per interval; a claim from a new
	// episode (iteration or phase) starts a fresh count.
	var pb *coxv1alpha1.PhaseBlockStatus
	if loop.Status.PhaseBlock == nil || loop.Status.PhaseBlock.Episode != episode {
		pb = &coxv1alpha1.PhaseBlockStatus{Episode: episode, Attempts: 1, LastCountedAt: now}
	} else {
		pb = loop.Status.PhaseBlock
		if now.Sub(pb.LastCountedAt.Time) >= phaseBlockCountInterval {
			pb.Attempts++
			pb.LastCountedAt = now
		}
	}
	loop.Status.PhaseBlock = pb

	if pb.Attempts >= phaseBlockMaxAttempts {
		// The bounded hold is exhausted. The remedy for a blocked claim is
		// agent or human action on the workspace — the operator cannot retry
		// it itself (unlike a sandbox infra failure, a blocked claim means
		// the RUNNER RAN and chose to hold; recreating the sandbox re-runs
		// the same work and re-produces the same refusal). Fail the Loop
		// terminally with the distinct reason (the F6/I65 pattern): a
		// Failed phase + the Failed condition (reason PhaseBlocked, the
		// offender in the message) + the PhaseBlockFailed Warning Event,
		// and clear the PhaseBlocked condition (the Failed condition is the
		// durable record, mirroring F6). The count itself is kept on the
		// status (status.phaseBlock) as the audit trail of the episode.
		if r.Recorder != nil {
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, phaseBlockFailedEventReason,
				"phase %s held by a blocked claim %d times; failing the Loop: %s",
				claim.ObservedPhase, pb.Attempts, msg)
		}
		setCondition(loop, string(coxv1alpha1.LoopPhaseFailed), metav1.ConditionTrue,
			phaseBlockConditionReason,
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
