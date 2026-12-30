package controller

// T-235 (P1, v0.3.12 cut gate): the DNS forwarder pod is gone and the API
// server refuses a new one, but the agent runs on.
//
// The bug: fenceDNS's pod-gone path returned the ensure error and ended the
// pass BEFORE any gate was examined and before the PolicyEnforced condition
// was rewritten. With the forwarder pod deleted (T-204 replaces it on every
// name-list change; a node drain does the same) and its create refused (a
// namespace LimitRange demands a minimum memory the pod's 16Mi request does
// not meet), five whole Reconcile passes left: the sandbox Running,
// PolicyEnforced=True/Enforcing (stale — the engine had stopped enforcing),
// and DNSForwarderNotReady absent. QA found it as entry "qa210-rc" of the
// T-210 enforcement table (the forwarder pod deleted, creation refused).
//
// The fix routes the create error through the gate mechanism: the gone-and-
// unreplaceable forwarder stops the sandbox and the verify Job and surfaces
// the hold (the same treatment the foreign-pod and answers-every-name
// branches give), and the pass CONTINUES so PolicyEnforced is rewritten from
// the live engine observation instead of ending the pass on the stale True.
// The retry signal still reaches the caller: phaseBootstrap's
// ensureDNSForwarder refuses the create again and ends the pass with the
// same error. These specs assert the sandbox mode AND PolicyEnforced (not
// just the mode), so a regression that suspends while leaving
// PolicyEnforced=True fails, and the "sandbox held Suspended" message is
// checked against the sandbox's actual mode (the v0.3.11 wrong-reason
// defect: a condition whose message claimed a suspension the sandbox never
// saw).
//
// Evidence is envtest with a fake enforcer, NOT a kind run: the failure is
// a pure operator-logic path (the refused create comes from the envtest API
// server's LimitRange admission; KubeArmor is the fake enforcer). The PR
// says so.

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("T-235: the forwarder pod gone and its create refused stops the agent", func() {
	var ctx context.Context
	var r *LoopReconciler
	var enf *fakeEnforcer
	var recorder *record.FakeRecorder

	const t235Image = "docker.io/library/golang:1.26"

	BeforeEach(func() {
		ctx = context.Background()
		enf = &fakeEnforcer{enforcing: true, reason: "Enforcing"}
		recorder = record.NewFakeRecorder(64)
		r = &LoopReconciler{
			CNIProber:        testCNIProber(),
			Client:           k8sClient,
			Scheme:           k8sClient.Scheme(),
			Enforcer:         enf,
			Recorder:         recorder,
			PodCIDR:          d41cPodCIDR,
			ServiceCIDR:      d41cServiceCIDR,
			ToolProxyImage:   d41cToolProxyImg,
			EgressProxyImage: "egress:x",
		}
	})

	rec := func(name, ns string) error {
		_, err := r.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: name, Namespace: ns},
		})
		return err
	}

	// driveToRunning creates the Loop, pins its baseCommit (the clone gate),
	// and runs four whole Reconcile passes so the sandbox is built and
	// Running with the forwarder Ready (the suite's background marker marks
	// the forwarder pod Ready in every namespace but forwarderGateNamespace).
	// It ends with the sandbox Running — the state the bug leaves running on.
	driveToRunning := func(name, ns string) {
		l := &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      "t235 forwarder create refused",
				Workspace: coxv1alpha1.Workspace{Repo: "http://gitea.samples.svc:3000/samples/gocli.git", Ref: loopRef},
				Agent:     coxv1alpha1.AgentConfig{Image: t235Image, Model: "test-model"},
			},
		}
		Expect(k8sClient.Create(ctx, l)).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, ns)
		for i := 0; i < 4; i++ {
			Expect(rec(name, ns)).To(Succeed(), "setup pass %d", i)
		}
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sandboxName(name), Namespace: ns}, sb)).To(Succeed())
		Expect(sb.Spec.OperatingMode).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning),
			"setup: the sandbox must be Running before the bug is provoked")
	}

	// refuseForwarderCreate adds a namespace LimitRange whose minimum memory
	// (1Gi) the forwarder pod's 16Mi request does not meet, then deletes the
	// Loop's forwarder pod (T-204 replaces it on every name-list change; a
	// node drain does the same), so the API server refuses the recreation.
	refuseForwarderCreate := func(name, ns string) {
		Expect(k8sClient.Create(ctx, &corev1.LimitRange{
			ObjectMeta: metav1.ObjectMeta{Name: "lr", Namespace: ns},
			Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
				Type: corev1.LimitTypeContainer,
				Min:  corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
			}}},
		})).To(Succeed())
		// Grace 0: envtest has no kubelet, so a graceful deletion would leave
		// the pod Terminating forever and the Gone branch would never run.
		Expect(k8sClient.Delete(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: dnsForwarderPodName(name), Namespace: ns},
		}, client.GracePeriodSeconds(0))).To(Succeed())
	}

	It("suspends the sandbox and reports PolicyEnforced=False when the forwarder is gone and unreplaceable (T-235 reproduction)", func() {
		ns := "t235-refused-ns"
		name := "t235-refused"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		driveToRunning(name, ns)

		refuseForwarderCreate(name, ns)

		// KubeArmor stops enforcing while the forwarder is unreachable.
		enf.enforcing, enf.reason = false, "NotEnforcing"

		// The pass that FINDS the enforcement gone rewrites the condition on
		// THAT pass: one Reconcile after the flip must already leave the
		// sandbox Suspended, PolicyEnforced=False and the hold surfaced (the
		// pass ends on the create error — the retry signal — but every
		// decision is on the objects when it does).
		//
		// One pass, not five: a variant that ends the pass on the create error
		// BEFORE rewriting PolicyEnforced would still pass a five-pass check
		// (the fence stops the sandbox on pass 1, dnsForwarderInUse goes false
		// from pass 2 on, and the later passes rewrite the condition), so the
		// first-pass assertion is what pins the design.
		lastErr := rec(name, ns)
		Expect(lastErr).To(HaveOccurred(),
			"the refused create must still reach the caller as the retry signal")
		Expect(lastErr.Error()).To(ContainSubstring("forbidden"),
			"the error must be the refused create, not a different failure")

		// Acceptance 1: the sandbox is Suspended — the agent is stopped.
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sandboxName(name), Namespace: ns}, sb)).To(Succeed())
		Expect(sb.Spec.OperatingMode).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"T-235: a forwarder pod that cannot be created must stop the sandbox, "+
				"not leave the agent running (QA T-210 entry qa210-rc)")

		// Acceptance 2: PolicyEnforced is False — rewritten on the pass that
		// finds the enforcement gone, not left True from before.
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		pol := apimeta.FindStatusCondition(loop.Status.Conditions, PolicyEnforcedCondition)
		Expect(pol).NotTo(BeNil(), "PolicyEnforced must be shown")
		Expect(pol.Status).To(Equal(metav1.ConditionFalse),
			"T-235: PolicyEnforced must be False when the engine stopped enforcing, "+
				"even though the pass ended on the forwarder's create error")
		Expect(pol.Reason).To(Equal("NotEnforcing"))

		// The v0.3.11 wrong-reason defect: the not-enforcing message claims
		// "sandbox held Suspended (D30 fail-closed)". That claim must be true
		// of the sandbox's actual mode — here the suspension comes from the
		// forwarder fence, and the message must not overstate or understate.
		Expect(pol.Message).To(ContainSubstring("sandbox held Suspended"))
		Expect(sb.Spec.OperatingMode).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"the message claims the sandbox is held Suspended; the mode must say so too")

		// Acceptance 3: the Loop says the forwarder is not Ready, naming the
		// refused create — not a stale Ready, not silence.
		fwd := apimeta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.DNSForwarderNotReadyCondition)
		Expect(fwd).NotTo(BeNil(), "T-235: DNSForwarderNotReady must be shown")
		Expect(fwd.Status).To(Equal(metav1.ConditionTrue))
		Expect(fwd.Message).To(ContainSubstring("forbidden"),
			"the condition must name the refused create, not report the forwarder Ready")

		// Stability: four more passes hold the same state — the hold does not
		// flap back to Running or True while the create stays refused, and the
		// retry signal keeps reaching the caller.
		for i := 0; i < 4; i++ {
			Expect(rec(name, ns)).To(HaveOccurred(), "stability pass %d", i)
		}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sandboxName(name), Namespace: ns}, sb)).To(Succeed())
		Expect(sb.Spec.OperatingMode).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"the sandbox must stay Suspended while the forwarder stays unreplaceable")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		pol = apimeta.FindStatusCondition(loop.Status.Conditions, PolicyEnforcedCondition)
		Expect(pol.Status).To(Equal(metav1.ConditionFalse), "PolicyEnforced must stay False")
		fwd = apimeta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.DNSForwarderNotReadyCondition)
		Expect(fwd.Status).To(Equal(metav1.ConditionTrue), "the hold must stay surfaced")
	})

	It("stops the sandbox even when the engine is still enforcing (the DNS fence is gone)", func() {
		// The fence, not a gate, decides here: with the forwarder gone and
		// unreplaceable the sandbox's only DNS route is dead, so the agent is
		// stopped fail-closed like the foreign-pod and answers-every-name
		// branches — even while every other gate is open. PolicyEnforced stays
		// True (honest: the engine IS enforcing; I46 — the condition describes
		// the observation), but no agent is running.
		ns := "t235-refused-enf-ns"
		name := "t235-refused-enf"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		driveToRunning(name, ns)

		refuseForwarderCreate(name, ns)
		// enf stays enforcing=true.

		var lastErr error
		for i := 0; i < 5; i++ {
			lastErr = rec(name, ns)
		}
		Expect(lastErr).To(HaveOccurred())
		Expect(lastErr.Error()).To(ContainSubstring("forbidden"))

		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sandboxName(name), Namespace: ns}, sb)).To(Succeed())
		Expect(sb.Spec.OperatingMode).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"T-235: a gone-and-unreplaceable DNS fence stops the sandbox fail-closed, "+
				"whatever the other gates say")

		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		pol := apimeta.FindStatusCondition(loop.Status.Conditions, PolicyEnforcedCondition)
		Expect(pol).NotTo(BeNil())
		Expect(pol.Status).To(Equal(metav1.ConditionTrue),
			"the engine is enforcing; PolicyEnforced must stay True (the condition describes the observation)")

		fwd := apimeta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.DNSForwarderNotReadyCondition)
		Expect(fwd).NotTo(BeNil(), "T-235: DNSForwarderNotReady must be shown")
		Expect(fwd.Status).To(Equal(metav1.ConditionTrue))
		Expect(fwd.Message).To(ContainSubstring("forbidden"))
	})
})