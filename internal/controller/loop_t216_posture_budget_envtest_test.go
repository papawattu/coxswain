package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/engine"
)

// T-216 (reviewer point 2 / PO condition 7): a Loop held because its KubeArmor
// posture does not enforce its lists spends no active time and no maxWallClock.
// This is the D79(b) treatment applied to the posture hold: the wall clock adds
// nothing while held, but the stamp is still refreshed, so the hold is never
// counted once the posture clears. Attempts need no code here (a posture-held
// Loop starts no sandbox pod, so infraAttempts never moves — that is the
// sandbox-gating spec, not this budget spec).
var _ = Describe("T-216: the wall clock is held while a Loop's KubeArmor posture does not enforce its lists", func() {
	// newLoop builds a Loop that is mid-Implementing with a posture hold: the
	// PolicyEnforced condition is False with the given posture reason. The
	// budget stamp is 10s old at t0.
	newLoop := func(reason string) (*LoopReconciler, *coxv1alpha1.Loop, *time.Time) {
		ns := "t216b-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})
		loop := &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "t216b"},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      "T-216 posture budget hold",
				Workspace: testWorkspace(),
				Agent:     coxv1alpha1.AgentConfig{Image: runnerImage, Model: testModel},
			},
		}
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		t0 := time.Now().Truncate(time.Second)
		clock := t0
		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient,
			now: func() metav1.Time { return metav1.NewTime(clock) }}
		loop.Status.Phase = coxv1alpha1.LoopPhaseImplementing
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseImplementing
		stamp := metav1.NewTime(t0)
		loop.Status.Budget = &coxv1alpha1.BudgetStatus{ActiveSeconds: 10, LastActiveStamp: &stamp}
		// The posture hold: PolicyEnforced is False with a posture reason.
		setCondition(loop, string(PolicyEnforcedCondition), metav1.ConditionFalse, reason,
			"the posture does not enforce the lists; sandbox held Suspended")
		return r, loop, &clock
	}

	It("(a) 600s while held adds nothing, and the stamp is refreshed so the hold never counts later", func() {
		r, loop, clock := newLoop(engine.ReasonPostureNotBlocking)
		*clock = clock.Add(600 * time.Second)
		r.applyBudget(ctx, loop)
		Expect(loop.Status.Budget.ActiveSeconds).To(Equal(int64(10)), "the posture hold must not count")
		By("when the posture clears the Loop enforces; 60s later only those 60s are added")
		setCondition(loop, string(PolicyEnforcedCondition), metav1.ConditionTrue, "Enforcing", "enforcing")
		*clock = clock.Add(60 * time.Second)
		r.applyBudget(ctx, loop)
		Expect(loop.Status.Budget.ActiveSeconds).To(Equal(int64(70)), "only the post-hold time counts")
	})

	It("(b) each posture reason holds the clock", func() {
		for _, reason := range []string{
			engine.ReasonNamespaceNotTracked,
			engine.ReasonPostureNotBlocking,
			engine.ReasonPostureUnknown,
		} {
			r, loop, clock := newLoop(reason)
			*clock = clock.Add(600 * time.Second)
			r.applyBudget(ctx, loop)
			Expect(loop.Status.Budget.ActiveSeconds).To(Equal(int64(10)), "reason %s must hold the clock", reason)
		}
	})

	It("(c) control: 600s while PolicyEnforced is True IS counted", func() {
		r, loop, clock := newLoop(engine.ReasonPostureNotBlocking)
		// Clear the hold: the posture is fine, the Loop enforces.
		setCondition(loop, string(PolicyEnforcedCondition), metav1.ConditionTrue, "Enforcing", "enforcing")
		*clock = clock.Add(600 * time.Second)
		r.applyBudget(ctx, loop)
		Expect(loop.Status.Budget.ActiveSeconds).To(Equal(int64(610)))
	})

	It("(d) maxWallClock is not spent while held", func() {
		r, loop, clock := newLoop(engine.ReasonPostureUnknown)
		loop.Spec.Budget = &coxv1alpha1.BudgetConfig{MaxWallClock: "10m"}
		*clock = clock.Add(600 * time.Second)
		// Held: activeSeconds stays 10, so 590s of the 10m cap remain and the
		// wall-clock requeue is the remaining time (the cap is NOT spent).
		requeue := r.applyBudget(ctx, loop)
		Expect(loop.Status.Budget.ActiveSeconds).To(Equal(int64(10)), "the cap must not advance while held")
		Expect(requeue).To(Equal(590*time.Second), "the cap still has 590s left while held")
	})
})
