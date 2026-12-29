// Copyright 2026 papawattu.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// T-191: a Loop that waits for the user to repair its configuration. The budget step
// does not run in such a hold, so nothing checks the limits of the agent. The operator
// therefore stops the agent, and the time after that is not active time.
// status.configurationHold records the hold.

// configHoldGrace is how long a hold lasts before the operator stops the agent. A
// Secret that is replaced must not cost the agent its phase. An invalid policy has no
// grace: it is a security limit.
const configHoldGrace = time.Minute

// holdForConfiguration records why the Loop is held, stops the agent when the hold has
// lasted for the grace, and writes the status.
func (r *LoopReconciler) holdForConfiguration(ctx context.Context, loop *coxv1alpha1.Loop, condition, reason, message string, grace time.Duration) error {
	if loopPaused(loop) || isTerminalPhase(loop.Status.Phase) {
		// No agent works and the clock is stopped, so there is no hold to record.
		setCondition(loop, condition, metav1.ConditionFalse, reason, message)
		if grace == 0 {
			if err := r.suspendSandboxIfRunning(ctx, loop); err != nil {
				return err
			}
		}
		return r.Status().Update(ctx, loop)
	}

	now := r.operatorNow()
	hold := loop.Status.ConfigurationHold
	if hold == nil {
		countHeldTime(loop, now) // the time before the hold
		hold = &coxv1alpha1.ConfigurationHoldStatus{Since: now}
		loop.Status.ConfigurationHold = hold
	}
	running, err := r.sandboxRunning(ctx, loop)
	if err != nil {
		return err
	}
	stop := running && now.Sub(hold.Since.Time) >= grace
	if stop && hold.AgentStoppedAt == nil {
		countHeldTime(loop, now) // the agent worked until now
		hold.AgentStoppedAt = &now
		r.markStoppedSandboxPod(ctx, loop)
	}
	switch {
	case hold.AgentStoppedAt == nil && running:
		message += fmt.Sprintf(". The operator stops the agent when this lasts longer than %s", grace)
	case hold.AgentStoppedAt != nil:
		message += stoppedAgentMessage(loop)
	}
	setCondition(loop, condition, metav1.ConditionFalse, reason, message)
	// The status comes first, so that a failed write does not lose the time. The next
	// pass repeats a suspend that failed. An invalid policy stops the agent in any case.
	werr := r.Status().Update(ctx, loop)
	if stop && (werr == nil || grace == 0) {
		if err := r.suspendSandboxIfRunning(ctx, loop); err != nil {
			return err
		}
	}
	return werr
}

// stoppedAgentMessage is the end of the condition message after the hold stopped the agent.
func stoppedAgentMessage(loop *coxv1alpha1.Loop) string {
	message := ". The operator stopped the agent"
	if loop.Status.Phase == coxv1alpha1.LoopPhasePlanning || loop.Status.Phase == coxv1alpha1.LoopPhaseImplementing {
		message += fmt.Sprintf("; the phase %s starts again after the repair", loop.Status.Phase)
	}
	return message
}

// configurationUnreadable records that a read failed, so that the operator does not know
// whether the configuration is right. An agent that works goes on. A hold that has
// stopped the agent stays, so that the time without an agent is not counted.
func (r *LoopReconciler) configurationUnreadable(ctx context.Context, loop *coxv1alpha1.Loop, condition, reason, message string) {
	if hold := loop.Status.ConfigurationHold; hold != nil && hold.AgentStoppedAt != nil {
		setCondition(loop, condition, metav1.ConditionUnknown, reason, message+stoppedAgentMessage(loop))
		r.logHoldError(ctx, loop, r.suspendSandboxIfRunning(ctx, loop)) // repeats a suspend that failed
	} else {
		setCondition(loop, condition, metav1.ConditionUnknown, reason, message)
		r.logHoldError(ctx, loop, r.endConfigurationHold(ctx, loop))
	}
	r.logHoldError(ctx, loop, r.Status().Update(ctx, loop))
}

// endConfigurationHold is called when the configuration is right again, or when a read
// failed before the hold stopped the agent. The time without an agent is not counted. It
// writes the status before the caller starts the agent again: if only a later write
// recorded the end and that write failed, the next pass would count the whole hold.
func (r *LoopReconciler) endConfigurationHold(ctx context.Context, loop *coxv1alpha1.Loop) error {
	if loop.Status.ConfigurationHold == nil {
		return nil
	}
	running, err := r.sandboxRunning(ctx, loop)
	if err != nil {
		return err
	}
	if b := loop.Status.Budget; !running && b != nil && b.LastActiveStamp != nil {
		now := r.operatorNow()
		b.LastActiveStamp = &now
	}
	loop.Status.ConfigurationHold = nil
	return r.Status().Update(ctx, loop)
}

// holdRequeue makes the operator come back when the grace of the hold ends.
func (r *LoopReconciler) holdRequeue(loop *coxv1alpha1.Loop, res ctrl.Result) ctrl.Result {
	hold := loop.Status.ConfigurationHold
	if hold == nil || hold.AgentStoppedAt != nil {
		return res
	}
	if left := configHoldGrace - r.operatorNow().Sub(hold.Since.Time); left > 0 && left < res.RequeueAfter {
		res.RequeueAfter = left
	}
	return res
}

// countHeldTime adds the time since the last stamp to the active time, as applyBudget
// does. The wait for an approval and for the Judge is not active time.
func countHeldTime(loop *coxv1alpha1.Loop, now metav1.Time) {
	b := loop.Status.Budget
	if b == nil || b.LastActiveStamp == nil {
		return
	}
	if loop.Status.Phase != coxv1alpha1.LoopPhaseAwaitingApproval && !loopHoldingForJudge(loop) {
		b.ActiveSeconds += max(0, int64(now.Sub(b.LastActiveStamp.Time).Seconds()))
	}
	b.LastActiveStamp = &now
}

// sandboxRunning reports whether the Loop has a Sandbox that is not suspended.
func (r *LoopReconciler) sandboxRunning(ctx context.Context, loop *coxv1alpha1.Loop) (bool, error) {
	sb := &sandboxv1beta1.Sandbox{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, sb); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get sandbox of the held Loop: %w", err)
	}
	return sb.Spec.OperatingMode != sandboxv1beta1.SandboxOperatingModeSuspended, nil
}

// markStoppedSandboxPod marks the pod that the operator stops, so that no Event says
// that something else deleted it (T-183). Without the mark there is one Event too many,
// so a failure does not stop the caller.
func (r *LoopReconciler) markStoppedSandboxPod(ctx context.Context, loop *coxv1alpha1.Loop) {
	pod := &corev1.Pod{}
	err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, pod)
	if apierrors.IsNotFound(err) {
		return
	}
	if err == nil {
		err = r.markLoop(ctx, loop, deletedPodNotifiedAnnotation, string(pod.UID))
	}
	if err != nil {
		logf.FromContext(ctx).Error(err, "Could not mark the sandbox pod that the operator stops", "loop", loop.Name)
	}
}

// policyReadFailedReason is the PolicyValid=Unknown reason for a policy that the
// operator could not read.
const policyReadFailedReason = "PolicyReadFailed"

// logHoldError logs a failed step of a hold. The Loop stays held, and the next pass
// tries again.
func (r *LoopReconciler) logHoldError(ctx context.Context, loop *coxv1alpha1.Loop, err error) {
	if err != nil {
		logf.FromContext(ctx).Error(err, "Could not record or act on the configuration hold; the next pass tries again", "loop", loop.Name)
	}
}
