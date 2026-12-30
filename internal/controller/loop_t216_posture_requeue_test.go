package controller

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/engine"
)

// T-216 (PLAN §4 item 14, the annotation-fix re-check): a Loop held because its
// KubeArmor posture does not enforce its lists gets a bounded re-check window,
// so an annotation fix — which has no watch — is caught. The window takes part
// in the trailing requeue comparison the same way the budget, memory and F92
// CRD-missing windows do. A terminal Loop is excluded (it is never held by the
// posture gate), and a Loop that is not held has no posture window.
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

	cases := []struct {
		name string
		loop *coxv1alpha1.Loop
		want time.Duration
	}{
		{"a posture-held Loop gets the bounded window", held(coxv1alpha1.LoopPhaseImplementing, engine.ReasonPostureNotBlocking), postureHoldRequeue},
		{"every posture reason holds", held(coxv1alpha1.LoopPhaseImplementing, engine.ReasonNamespaceNotTracked), postureHoldRequeue},
		{"an unknown-posture Loop holds", held(coxv1alpha1.LoopPhaseImplementing, engine.ReasonPostureUnknown), postureHoldRequeue},
		{"a terminal Loop is excluded", held(coxv1alpha1.LoopPhaseSucceeded, engine.ReasonPostureNotBlocking), 0},
		{"an enforcing Loop is not held", enforcing, 0},
		{"a Loop with no PolicyEnforced condition is not held", held(coxv1alpha1.LoopPhaseImplementing, ""), 0},
	}
	for _, tc := range cases {
		if got := postureRequeueFor(tc.loop); got != tc.want {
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
