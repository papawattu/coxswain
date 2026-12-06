/*
Copyright 2026 papawattu.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

// T-29: the runner cuts PLAN.md at the plan cap with no marker, so a long
// plan can reach approval with its end missing. The fix has two operator
// halves (the runner half — marker + configurable cap + claim field — is in
// the runner package):
//
//  1. spec.loop.planMaxBytes (1024-16384, CRD-validated; absent keeps the
//     runner default 4096) -> COX_PLAN_MAX_BYTES on the agent container
//     (the F46 COX_MODEL_TIMEOUT / T-28 COX_MAX_STEPS pattern).
//  2. the runner's planTruncated claim field (a planning run cut its
//     answer) surfaces as the PlanTruncated condition (+ one Warning Event
//     per transition to True) so `kubectl cox describe` says the approved
//     plan is cut, and a FRESH uncut Planning success claim (the re-plan)
//     clears it.

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("T-29: spec.loop.planMaxBytes becomes COX_PLAN_MAX_BYTES on the agent", func() {
	ctx := context.Background()

	buildLoop := func(name, ns string) *coxv1alpha1.Loop {
		return &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      loopGoal,
				Workspace: testWorkspace(),
				Agent: coxv1alpha1.AgentConfig{
					Image:             runnerImage,
					Model:             testModel,
					EndpointSecretRef: d33ModelCredsSecret,
					ModelEndpoint:     d34ModelEndpoint,
				},
			},
		}
	}

	reconcile := func(name, ns string) {
		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
	}

	getSandbox := func(name, ns string) *sandboxv1beta1.Sandbox {
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, sb)).To(Succeed())
		return sb
	}

	envByName := func(c *corev1.Container) map[string]corev1.EnvVar {
		m := map[string]corev1.EnvVar{}
		for _, e := range c.Env {
			m[e.Name] = e
		}
		return m
	}

	It("sets COX_PLAN_MAX_BYTES on the agent when spec.loop.planMaxBytes is set; absent sets nothing", func() {
		ns := "t29-cap-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		with := buildLoop("t29with", ns)
		with.Spec.Loop.PlanMaxBytes = new(int32)
		*with.Spec.Loop.PlanMaxBytes = 16384
		Expect(k8sClient.Create(ctx, with)).To(Succeed())
		Expect(k8sClient.Create(ctx, buildLoop("t29without", ns))).To(Succeed())
		reconcile("t29with", ns)
		reconcile("t29without", ns)

		By("passing the cap to the agent as COX_PLAN_MAX_BYTES")
		withEnv := envByName(&getSandbox("t29with", ns).Spec.PodTemplate.Spec.Containers[0])
		Expect(withEnv).To(HaveKey(coxPlanMaxBytes))
		Expect(withEnv[coxPlanMaxBytes].Value).To(Equal("16384"))

		By("leaving the runner's compiled-in default when the field is absent")
		withoutEnv := envByName(&getSandbox("t29without", ns).Spec.PodTemplate.Spec.Containers[0])
		Expect(withoutEnv).NotTo(HaveKey(coxPlanMaxBytes))

		By("updating the env when the field is edited (same-Loop, re-reconcile)")
		live := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "t29with", Namespace: ns}, live)).To(Succeed())
		*live.Spec.Loop.PlanMaxBytes = 8192
		Expect(k8sClient.Update(ctx, live)).To(Succeed())
		reconcile("t29with", ns)
		Expect(envByName(&getSandbox("t29with", ns).Spec.PodTemplate.Spec.Containers[0])[coxPlanMaxBytes].Value).To(Equal("8192"))

		By("dropping the env when the field is removed")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "t29with", Namespace: ns}, live)).To(Succeed())
		live.Spec.Loop.PlanMaxBytes = nil
		Expect(k8sClient.Update(ctx, live)).To(Succeed())
		reconcile("t29with", ns)
		Expect(envByName(&getSandbox("t29with", ns).Spec.PodTemplate.Spec.Containers[0])).NotTo(HaveKey(coxPlanMaxBytes))
	})

	It("rejects a planMaxBytes outside the 1024-16384 range (CRD validation)", func() {
		ns := "t29-crd-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		tooSmall := buildLoop("t29small", ns)
		vSmall := new(int32)
		*vSmall = 512
		tooSmall.Spec.Loop.PlanMaxBytes = vSmall
		err := k8sClient.Create(ctx, tooSmall)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "512 is under the 1024 minimum: %v", err)

		tooBig := buildLoop("t29big", ns)
		v2 := new(int32)
		*v2 = 32768
		tooBig.Spec.Loop.PlanMaxBytes = v2
		err = k8sClient.Create(ctx, tooBig)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "32768 is over the 16384 maximum: %v", err)

		atMin := buildLoop("t29min", ns)
		vMin := new(int32)
		*vMin = 1024
		atMin.Spec.Loop.PlanMaxBytes = vMin
		Expect(k8sClient.Create(ctx, atMin)).To(Succeed())

		atMax := buildLoop("t29max", ns)
		vMax := new(int32)
		*vMax = 16384
		atMax.Spec.Loop.PlanMaxBytes = vMax
		Expect(k8sClient.Create(ctx, atMax)).To(Succeed())
	})
})

var _ = Describe("T-29: the PlanTruncated condition", func() {
	ctx := context.Background()

	// planTruncatedConditionReconciler builds the reconciler the specs use:
	// the live reader (apiReader = the plain client — a real, non-cached
	// Get), the FakeRecorder (the specs assert the PlanTruncated Event).
	planTruncatedConditionReconciler := func(recorder *record.FakeRecorder) *LoopReconciler {
		r := &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			apiReader: k8sClient,
			Recorder:  recorder,
		}
		// The Manual-mode hold (Planning -> AwaitingApproval on a fresh
		// Planning success claim) is gated by the approval gate; without it
		// the reconciler keeps the auto-approve default and the advance to
		// Implementing is never denied (the I42b hold transition never fires).
		r.wireApprovalGate()
		return r
	}

	// buildManualLoop is the T-29 Loop: a model agent (so the phase machine
	// is the real one) in MANUAL approval mode (a fresh Planning success
	// claim moves the Loop to the AwaitingApproval hold, I42b).
	buildManualLoop := func(name, ns string) *coxv1alpha1.Loop {
		return &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      loopGoal,
				Workspace: testWorkspace(),
				Agent: coxv1alpha1.AgentConfig{
					Image:             runnerImage,
					Model:             testModel,
					EndpointSecretRef: d33ModelCredsSecret,
					ModelEndpoint:     d34ModelEndpoint,
				},
				Approval: &coxv1alpha1.Approval{Mode: coxv1alpha1.ApprovalModeManual},
			},
		}
	}

	primeReconcile := func(r *LoopReconciler, ns, name string) (*coxv1alpha1.Loop, types.NamespacedName) {
		nn := types.NamespacedName{Name: name, Namespace: ns}
		Expect(k8sClient.Create(ctx, buildManualLoop(name, ns))).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		return loop, nn
	}

	ensureSandboxObject := func(ns, name string) {
		sb := &sandboxv1beta1.Sandbox{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, sb); apierrors.IsNotFound(err) {
			_ = k8sClient.Create(ctx, &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-sandbox", Namespace: ns},
			})
		}
	}

	// oneShotPlanningRun stands in for ONE one-shot runner run of Planning:
	// stand-in sandbox + pod, the agent's terminated status carrying the
	// strict claim JSON (exactly what the live runner writes to
	// /dev/termination-log), and a reconcile.
	oneShotPlanningRun := func(r *LoopReconciler, nn types.NamespacedName, claimJSON string) *coxv1alpha1.Loop {
		podNN := types.NamespacedName{Name: nn.Name + "-sandbox", Namespace: nn.Namespace}
		ensureSandboxObject(nn.Namespace, nn.Name)
		_ = k8sClient.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: podNN.Name, Namespace: nn.Namespace},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: agentContainerName, Image: s3StandinImage}}},
		})
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podNN, pod)).To(Succeed())
		terminated := int32(0)
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: agentContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: terminated, Message: claimJSON,
			}}},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		return loop
	}

	drainEvents := func(recorder *record.FakeRecorder) []string {
		var out []string
	Loop:
		for {
			select {
			case e, ok := <-recorder.Events:
				if !ok {
					break Loop
				}
				out = append(out, e)
			default:
				break Loop
			}
		}
		return out
	}

	It("sets PlanTruncated=True (+ a Warning Event) when a fresh Planning success claim is cut, and the re-plan clears it", func() {
		ns := "t29-cond-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		recorder := record.NewFakeRecorder(64)
		r := planTruncatedConditionReconciler(recorder)
		loop, nn := primeReconcile(r, ns, "t29loop")

		By("priming the fresh Manual Loop to Planning (option B bootstrap)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))

		By("standing in for the runner: a cut planning run (planTruncated=true, attempt 0)")
		loop = oneShotPlanningRun(r, nn,
			`{"observedPhase":"Planning","status":"success","blockedReason":"","iteration":0,"planAttempt":0,"planTruncated":true}`)

		By("surfacing the PlanTruncated condition with the cap named in the message")
		cond := meta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.PlanTruncatedCondition)
		Expect(cond).NotTo(BeNil(), "a cut plan must surface as the PlanTruncated condition")
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal("PlanTruncated"))
		Expect(cond.Message).To(ContainSubstring("4096"), "the condition must name the cap the plan was cut to: %q", cond.Message)

		By("advancing the Manual Loop to the AwaitingApproval hold (the cut plan still reaches approval — that is the bug the condition makes visible)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseAwaitingApproval))

		By("emitting one Warning Event on the transition")
		events := drainEvents(recorder)
		Expect(events).To(ContainElement(ContainSubstring("PlanTruncated")))

		By("rejecting the plan and re-planning (status back to Planning, attempt 1, the rejection reason set)")
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		loop.Status.Phase = coxv1alpha1.LoopPhasePlanning
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhasePlanning
		loop.Status.PlanAttempt = 1
		loop.Status.Approval = &coxv1alpha1.ApprovalStatus{LastRejectionReason: "the plan is too long; shorten it"}
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		ensureSandboxObject(ns, "t29loop")

		By("standing in for the re-plan: a FRESH uncut run (no planTruncated key, attempt 1)")
		loop = oneShotPlanningRun(r, nn,
			`{"observedPhase":"Planning","status":"success","blockedReason":"","iteration":0,"planAttempt":1}`)

		By("clearing the PlanTruncated condition (the re-plan fit the cap)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseAwaitingApproval), "the re-plan must advance to the hold")
		cond = meta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.PlanTruncatedCondition)
		Expect(cond).NotTo(BeNil(), "the condition is set to False (not deleted): the re-plan result is observable")
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	})

	It("does not set the condition when the planning run fits the cap", func() {
		ns := "t29-nocut-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		recorder := record.NewFakeRecorder(64)
		r := planTruncatedConditionReconciler(recorder)
		_, nn := primeReconcile(r, ns, "t29plain")

		loop := oneShotPlanningRun(r, nn,
			`{"observedPhase":"Planning","status":"success","blockedReason":"","iteration":0,"planAttempt":0}`)

		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseAwaitingApproval))
		cond := meta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.PlanTruncatedCondition)
		if cond != nil {
			Expect(cond.Status).To(Equal(metav1.ConditionFalse), "an uncut plan must not carry a True PlanTruncated condition")
		}
	})
})

var _ = Describe("T-29: parsePhaseClaim strictness for planTruncated", func() {
	// The claim field is a strict boolean like planChanged/planMismatch: an
	// absent key parses as false (pre-T-29 runners), a present non-boolean is
	// a malformed claim (the operator must not guess).
	claimBase := `{"observedPhase":"Planning","status":"success","iteration":0,"planAttempt":0`

	It("parses planTruncated=true and leaves absent as false", func() {
		c, err := parsePhaseClaim(claimBase + `,"planTruncated":true}`)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.PlanTruncated).To(BeTrue())

		c2, err := parsePhaseClaim(claimBase + `}`)
		Expect(err).NotTo(HaveOccurred())
		Expect(c2.PlanTruncated).To(BeFalse())
	})

	It("rejects a non-boolean planTruncated", func() {
		for _, v := range []string{`"planTruncated":"true"`, `"planTruncated":1`} {
			_, err := parsePhaseClaim(fmt.Sprintf(`{"observedPhase":"Planning","status":"success",%s}`, v))
			Expect(err).To(HaveOccurred(), "planTruncated=%s must be a malformed claim", v)
			Expect(err.Error()).To(ContainSubstring("planTruncated"))
		}
	})
})
