package controller

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/engine"
)

// T-216 (PLAN §2 rule 5 and §1 part e): the posture windows are (1) the
// bounded F92-style re-check window while the Loop is held for its posture, so
// an annotation fix — which has no watch — is caught; (2) the retry pace while
// a posture read is transiently failing, so the grace minute's retries happen
// on a timer (this is what makes "the operator retries every 15 s" true); and
// (3) at least one pass a minute for a running enforcing Loop, so an
// annotation change is seen within a minute even without the ConfigMap watch.
// The windows take part in the trailing requeue comparison the same way the
// budget, memory and F92 CRD-missing windows do. A terminal Loop is excluded.
func TestPostureRequeueFor(t *testing.T) {
	held := func(phase coxv1alpha1.LoopPhase, reason string) *coxv1alpha1.Loop {
		l := &coxv1alpha1.Loop{Status: coxv1alpha1.LoopStatus{Phase: phase}}
		if reason != "" {
			setCondition(l, string(PolicyEnforcedCondition), metav1.ConditionFalse, reason, "held for posture")
		}
		return l
	}
	enforcing := &coxv1alpha1.Loop{Status: coxv1alpha1.LoopStatus{Phase: coxv1alpha1.LoopPhaseImplementing}}
	setCondition(enforcing, string(PolicyEnforcedCondition), metav1.ConditionTrue, "Enforcing", "enforcing")
	conditionless := &coxv1alpha1.Loop{Status: coxv1alpha1.LoopStatus{Phase: coxv1alpha1.LoopPhaseImplementing}}

	cases := []struct {
		name    string
		loop    *coxv1alpha1.Loop
		failing bool
		want    time.Duration
	}{
		{"a posture-held Loop gets the bounded window", held(coxv1alpha1.LoopPhaseImplementing, engine.ReasonPostureNotBlocking), false, postureHoldRequeue},
		{"every posture reason holds", held(coxv1alpha1.LoopPhaseImplementing, engine.ReasonNamespaceNotTracked), false, postureHoldRequeue},
		{"an unknown-posture Loop holds", held(coxv1alpha1.LoopPhaseImplementing, engine.ReasonPostureUnknown), false, postureHoldRequeue},
		{"a terminal Loop is excluded", held(coxv1alpha1.LoopPhaseSucceeded, engine.ReasonPostureNotBlocking), false, 0},
		{"a terminal Loop with a failing read is excluded", held(coxv1alpha1.LoopPhaseSucceeded, ""), true, 0},
		{"an enforcing Loop is not held but gets the per-minute floor", enforcing, false, postureHoldRequeue},
		{"a Loop with no PolicyEnforced condition is not held", held(coxv1alpha1.LoopPhaseImplementing, ""), false, 0},
		{"a failing read retries at the pace", held(coxv1alpha1.LoopPhaseImplementing, ""), true, postureRetryRequeue},
		{"a failing read on a conditionless Loop retries at the pace", conditionless, true, postureRetryRequeue},
		{"the hold window beats the retry pace", held(coxv1alpha1.LoopPhaseImplementing, engine.ReasonPostureUnknown), true, postureHoldRequeue},
		{"the retry pace beats the per-minute floor", enforcing, true, postureRetryRequeue},
	}
	for _, tc := range cases {
		if got := postureRequeueFor(tc.loop, tc.failing); got != tc.want {
			t.Errorf("%s: postureRequeueFor = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The posture window takes part in the trailing requeue comparison: alone it is
// the result, and the earliest of the budget and posture windows wins.
func TestReconcileRequeueAfterPostureWindow(t *testing.T) {
	r := &LoopReconciler{CNIProber: testCNIProber()}
	cases := []struct {
		name            string
		budget, posture time.Duration
		want            time.Duration
	}{
		{"the posture window alone is the result", 0, postureHoldRequeue, postureHoldRequeue},
		{"the retry pace alone is the result", 0, postureRetryRequeue, postureRetryRequeue},
		{"a sooner budget window beats the posture window", 30 * time.Second, postureHoldRequeue, 30 * time.Second},
		{"a sooner posture window beats a later budget window", postureHoldRequeue, 30 * time.Second, 30 * time.Second},
		{"no posture window keeps the budget window", 30 * time.Second, 0, 30 * time.Second},
	}
	for _, tc := range cases {
		got := r.reconcileRequeueAfter(true, false, false, false, false, tc.budget, 0, false, tc.posture)
		if got.RequeueAfter != tc.want {
			t.Errorf("%s: RequeueAfter = %v, want %v", tc.name, got.RequeueAfter, tc.want)
		}
	}
}
