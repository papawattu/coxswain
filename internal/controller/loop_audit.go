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
	"fmt"
	"time"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
)

// PolicyBlockedCondition is the non-phase condition type recording the
// operator's count of the actions the enforcement engine BLOCKED for the Loop
// (F62, ADR-0007 Q5/C8).
//
// The four states mean four different things, and none of them is silent:
//
//   - True (reason BlocksObserved): at least one action was blocked AND
//     attributed; the message names the count, the latest target and how
//     many alerts the operator could not attribute to any Loop.
//     status.policy.blockedCount carries the number. True does NOT require a
//     fully healthy stream (ADR-0016 layer 2): when the stream is degraded
//     (Gap/Unavailable) the count is a proven LOWER BOUND — a gap can only
//     under-count — and the message says "at least N" and names the gap.
//   - False (reason NoBlocksObserved): the audit stream was healthy and nothing
//     was blocked. status.policy.blockedCount is a trustworthy 0.
//   - Unknown (reason AuditStreamUnavailable / AuditStreamGap /
//     AuditStreamUndecodable): the count is 0, or the snapshot has no count at
//     all, and there is NO trustworthy number — the stream never attached, the
//     engine is absent, a rotation window cannot be ruled out, or the lines
//     stopped parsing. status.policy.blockedCount is cleared (nil), never 0:
//     a relay outage must not read as "nothing was blocked" (I32). A
//     degraded stream with >0 blocks is NOT Unknown — it is a True lower bound
//     (ADR-0016 layer 2).
//   - Absent: the relay has no news for this Loop yet (no sandbox pod, no
//     stream). That is "none yet", not "zero" and not "unknown".
//
// It is a SURFACE, not a gate input (Q5): blocks never fail or pause the Loop.
const PolicyBlockedCondition = "PolicyBlocked"

// policyBlocksObservedReason is the PolicyBlocked=True reason. The Unknown
// reasons are the relay's own (alerts.Reason*), so the condition and the log
// name the same cause.
const policyBlocksObservedReason = "BlocksObserved"

// policyNoBlocksObservedReason is the PolicyBlocked=False reason: the audit
// stream is healthy and the engine has blocked nothing for the Loop. The count
// is a trustworthy 0, so it is published, but the condition is not True.
const policyNoBlocksObservedReason = "NoBlocksObserved"

// AuditReader is the alert relay's read seam (F62): the reconcile reads the
// relay's in-memory view of one Loop. The relay never writes status and the
// reconcile never writes the relay's state — the holder is the whole seam.
// A nil seam means the relay is not installed (a bare test reconciler, or a
// deliberately silent install): NOTHING is written, so blockedCount stays nil
// (never 0).
type AuditReader interface {
	Snapshot(uid types.UID) (alerts.Snapshot, bool)
	// LearnSummary returns the Loop's bounded set of learns-relevant records
	// (D119 step 1, R51 I236), the dropped count, and ok — false when nothing
	// learns-relevant has been observed for the Loop.
	LearnSummary(uid types.UID) ([]alerts.Record, int64, bool)
	// Forget deletes BOTH the Loop's learn summary and its F62 snapshot from
	// the relay's in-memory state (R52 I249: neither was ever pruned; D119
	// step 2 calls it on a deleting Loop so the state does not leak past the
	// Loop's deletion). No-op when the UID was never recorded.
	Forget(uid types.UID)
	// SetLearnMode says whether the relay keeps a learn summary for the Loop
	// (T-136). The stopped and deleted modes free the records it holds.
	SetLearnMode(uid types.UID, mode alerts.LearnMode)
}

// recordBlockedActions writes status.policy.blockedCount and the PolicyBlocked
// condition from the relay's snapshot. It reports the change through *changed so
// Reconcile gains no branch of its own (it is at its gocyclo budget: an `if` or
// a new `||` there fails `make lint`).
func (r *LoopReconciler) recordBlockedActions(loop *coxv1alpha1.Loop, changed *bool) {
	if r.Audit == nil {
		return
	}
	snap, ok := r.Audit.Snapshot(loop.UID)
	if !ok {
		// No news for this Loop: write nothing. blockedCount stays nil and the
		// condition stays absent — "none yet" is not a number (I32).
		return
	}
	var before metav1.Condition
	hadCond := false
	if c := loopCondition(loop, PolicyBlockedCondition); c != nil {
		before = *c
		hadCond = true
	}
	var countBefore int64
	hadCount := false
	if loop.Status.Policy != nil && loop.Status.Policy.BlockedCount != nil {
		countBefore = *loop.Status.Policy.BlockedCount
		hadCount = true
	}

	switch snap.Health {
	case alerts.HealthHealthy:
		if loop.Status.Policy == nil {
			loop.Status.Policy = &coxv1alpha1.PolicyStatus{}
		}
		count := snap.Count
		loop.Status.Policy.BlockedCount = &count
		status, reason := metav1.ConditionTrue, policyBlocksObservedReason
		if count == 0 {
			// A healthy stream with no block: the 0 is trustworthy, but
			// PolicyBlocked=True would say a block happened.
			status, reason = metav1.ConditionFalse, policyNoBlocksObservedReason
		}
		setCondition(loop, PolicyBlockedCondition, status, reason, blockedActionsMessage(snap))
	case alerts.HealthGap, alerts.HealthUnavailable:
		reason := snap.Reason
		if reason == "" {
			reason = alerts.ReasonStreamUnavailable
		}
		if snap.Count > 0 {
			// ADR-0016 layer 2: a degraded count is a proven LOWER BOUND — a
			// gap or outage can only UNDER-count (re-read dedup prevents
			// double-counting; attribution is per-line and independent of the
			// gap), so the observed blocks are real. True claims exactly what
			// the lower bound proves — "at least one block" — and the message
			// surfaces the gap instead of hiding it behind Unknown (the T-65
			// fail-dead case: block counted, condition stuck Unknown).
			if loop.Status.Policy == nil {
				loop.Status.Policy = &coxv1alpha1.PolicyStatus{}
			}
			count := snap.Count
			loop.Status.Policy.BlockedCount = &count
			setCondition(loop, PolicyBlockedCondition, metav1.ConditionTrue, policyBlocksObservedReason,
				blockedLowerBoundMessage(snap, reason))
		} else {
			// Count == 0: Unknown, the count CLEARED, never left at the last
			// number and never 0 (I32): the window evicted across the gap or
			// outage cannot be ruled out, so a "trustworthy 0" would be false.
			if loop.Status.Policy != nil {
				loop.Status.Policy.BlockedCount = nil
			}
			setCondition(loop, PolicyBlockedCondition, metav1.ConditionUnknown, reason,
				blockedUnknownMessage(snap, reason))
		}
	default:
		// HealthUnknown with a snapshot (the relay has seen the Loop's pod but
		// not decided): do not guess a number.
		return
	}

	conditionChanged := hadCond != (loopCondition(loop, PolicyBlockedCondition) != nil)
	if !conditionChanged {
		if after := loopCondition(loop, PolicyBlockedCondition); after != nil {
			conditionChanged = !equality.Semantic.DeepEqual(before, *after)
		}
	}
	now := loop.Status.Policy != nil && loop.Status.Policy.BlockedCount != nil
	countChanged := now != hadCount
	if now && hadCount {
		countChanged = *loop.Status.Policy.BlockedCount != countBefore
	}
	if conditionChanged || countChanged {
		*changed = true
	}
}

const (
	// shownTargetMaxBytes is the most a condition message shows of a target,
	// shownTargetCutMarker included. The agent chooses the target, and the API
	// server rejects the whole status update when a condition message is longer
	// than 32768 bytes.
	shownTargetMaxBytes = 512
	// shownTargetCutMarker ends a target that was cut.
	shownTargetCutMarker = "...[cut]"
)

// shownTarget limits a target to what a condition message may show, cut
// between characters. The operator's audit line keeps the whole target.
func shownTarget(target string) string {
	if len(target) <= shownTargetMaxBytes {
		return target
	}
	end := shownTargetMaxBytes - len(shownTargetCutMarker)
	for end > 0 && !utf8.RuneStart(target[end]) {
		end--
	}
	return target[:end] + shownTargetCutMarker
}

// blockedActionsMessage renders the healthy-stream PolicyBlocked message: the
// number (or, at 0, that nothing was blocked), the latest target (what was
// bounced, not only how often) and the process-wide unattributed count when the
// relay has one.
func blockedActionsMessage(snap alerts.Snapshot) string {
	msg := fmt.Sprintf("%d action(s) blocked", snap.Count)
	if snap.Count == 0 {
		msg = "no action has been blocked for this Loop; the engine's audit stream is healthy"
	}
	if snap.LatestTarget != "" && !snap.LatestAt.IsZero() {
		msg += fmt.Sprintf("; latest target %s at %s", shownTarget(snap.LatestTarget), snap.LatestAt.UTC().Format(time.RFC3339))
	}
	if snap.Unattributed > 0 {
		msg += fmt.Sprintf("; %d audit alert(s) in this operator could not be attributed to any Loop", snap.Unattributed)
	}
	return msg
}

// blockedLowerBoundMessage renders the ADR-0016 layer 2 PolicyBlocked=True
// message for a degraded stream (Gap/Unavailable) with a non-zero count: the
// count is a proven LOWER BOUND — the degraded window can only hide blocks,
// never create them — so the message says "at least N" and names the degraded
// state's reason. The gap is surfaced, not hidden.
func blockedLowerBoundMessage(snap alerts.Snapshot, reason string) string {
	msg := fmt.Sprintf("at least %d action(s) blocked, and the count is a LOWER BOUND because the audit stream is degraded: ", snap.Count)
	switch reason {
	case alerts.ReasonStreamGap:
		msg += "the stream re-attached and cannot prove it saw every alert in between (a rotation window)"
	case alerts.ReasonUndecodable:
		msg += "the stream stopped producing lines this operator can decode"
	case alerts.ReasonNoAlerts:
		msg += "no KubeArmor alert line has arrived from the engine on this Loop's node yet; KubeArmor must run with logPath=stdout (QUICKSTART Step 3)"
	default:
		msg += "the audit stream is unavailable (the engine or its pod log cannot be read)"
	}
	if snap.LatestTarget != "" && !snap.LatestAt.IsZero() {
		msg += fmt.Sprintf("; latest target %s at %s", shownTarget(snap.LatestTarget), snap.LatestAt.UTC().Format(time.RFC3339))
	}
	if snap.Unattributed > 0 {
		msg += fmt.Sprintf("; %d audit alert(s) in this operator could not be attributed to any Loop", snap.Unattributed)
	}
	msg += ". No action is taken: a blocked action never fails or pauses the Loop"
	return msg
}

// blockedUnknownMessage renders the PolicyBlocked=Unknown message: why the count
// cannot be trusted, and what the operator does about it (nothing — Q5: a block
// never fails or pauses the Loop).
func blockedUnknownMessage(snap alerts.Snapshot, reason string) string {
	msg := "the engine's blocked-action count is UNKNOWN, not zero: "
	switch reason {
	case alerts.ReasonStreamGap:
		msg += "the audit stream re-attached and cannot prove it saw every alert in between (a rotation window)"
	case alerts.ReasonUndecodable:
		msg += "the audit stream stopped producing lines this operator can decode"
	case alerts.ReasonNoAlerts:
		msg += "no KubeArmor alert line has arrived from the engine on this Loop's node yet; KubeArmor must run with logPath=stdout (QUICKSTART Step 3)"
	default:
		msg += "the audit stream is unavailable (the engine or its pod log cannot be read)"
	}
	if snap.Count > 0 {
		msg += fmt.Sprintf("; the last number seen was %d", snap.Count)
	}
	if snap.Unattributed > 0 {
		msg += fmt.Sprintf("; %d audit alert(s) in this operator could not be attributed to any Loop", snap.Unattributed)
	}
	msg += ". No action is taken: a blocked action never fails or pauses the Loop"
	return msg
}

// loopCondition returns the named condition of the Loop (nil when absent).
func loopCondition(loop *coxv1alpha1.Loop, condType string) *metav1.Condition {
	for i := range loop.Status.Conditions {
		if loop.Status.Conditions[i].Type == condType {
			return &loop.Status.Conditions[i]
		}
	}
	return nil
}
