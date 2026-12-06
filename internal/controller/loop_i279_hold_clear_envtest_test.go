// Copyright 2026 papawattu.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed in the License.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

// I279 (R61): SandboxFenceNotReady and SandboxNotStarting are applied only
// from sandboxFailureStep, which the Paused/terminal early returns in
// advancePhaseFromClaim never reach — so a condition that is True when the
// Loop enters Paused or a terminal phase freezes there (forever, on
// terminal). The product owner's decision: clear both on the Paused and
// terminal paths, phase-driven (reason SandboxStopped, the message naming
// the phase), level-based, no pod read and no Events on the clear path.
//
// These specs are the spec's AC1-AC3 and AC5 (docs/specs/
// i279-sandbox-conditions-paused-terminal.md). AC1 MUST fail on the pre-fix
// code (the early return discards the clear): the PR records that run.

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/cni"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

var _ = Describe("I279: the sandbox-hold conditions clear on the Paused and terminal paths", func() {
	ctx := context.Background()

	const (
		i279ModelSecret   = "i279-model-creds"
		i279ModelEndpoint = "10.0.0.9:9201" // IP-literal: the D35a proxy gate peer is an ipBlock
	)

	// i279Reconciler builds a reconciler whose gates are all satisfied (the
	// P2f fixture pattern: D30 AllowUnenforced, CNI enforced, readPhaseClaim
	// inert) so a fresh Loop reaches a Running sandbox and the Paused/terminal
	// paths under test are reached by the phase machinery, not a gate hold.
	i279Reconciler := func(recorder *record.FakeRecorder) *LoopReconciler {
		r := &LoopReconciler{
			Client:          k8sClient,
			Scheme:          k8sClient.Scheme(),
			AllowUnenforced: true,
			CNIProber:       cni.NewFakeProber(),
			Recorder:        recorder,
			readPhaseClaim:  func(context.Context, *coxv1alpha1.Loop) (*PhaseClaim, error) { return nil, nil },
		}
		r.CNIProber.(*cni.FakeProber).SetResult(cni.CNIProbeResult{Reason: cni.ReasonCNIEnforced})
		return r
	}

	nsFor := func(prefix string) string {
		ns := prefix + "-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		return ns
	}

	createLoop := func(ns, name string) *coxv1alpha1.Loop {
		loop := &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      "I279 hold-condition clear spec",
				Workspace: testWorkspace(),
				Agent: coxv1alpha1.AgentConfig{
					Image:             runnerImage,
					Model:             testModel,
					EndpointSecretRef: i279ModelSecret,
					ModelEndpoint:     i279ModelEndpoint,
				},
			},
		}
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		return loop
	}

	primeProxy := func(r *LoopReconciler, loop *coxv1alpha1.Loop) {
		_ = k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: i279ModelSecret, Namespace: loop.Namespace},
			StringData: map[string]string{modelAPIKey: "i279-dummy", modelBaseURL: i279ModelEndpoint},
		})
		Expect(r.ensureProxy(ctx, loop)).To(Succeed())
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: proxyPodName(loop.Name)}, pod)).To(Succeed(),
			"the operator's ensureProxy must have created the proxy pod")
		now := metav1.Now()
		pod.Status.Conditions = []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: now},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	reconcile := func(r *LoopReconciler, ns, name string) {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		Expect(err).NotTo(HaveOccurred(), "reconcile %s/%s", ns, name)
	}

	getLoop := func(ns, name string) *coxv1alpha1.Loop {
		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, got)).To(Succeed())
		return got
	}

	setPhase := func(loop *coxv1alpha1.Loop, phase coxv1alpha1.LoopPhase) {
		loop.Status.Phase = phase
		loop.Status.DesiredPhase = phase
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
	}

	setSuspend := func(ns, name string, suspend bool) {
		l := getLoop(ns, name)
		l.Spec.Suspend = suspend
		Expect(k8sClient.Update(ctx, l)).To(Succeed())
	}

	// setTrueCondition pre-sets a hold condition True in the Loop's status
	// (an envtest status write — the R61 sketch: "condition True, Loop
	// suspended, pod gone, reconcile"). reason/msg are the set-path values so
	// the fixture is what the set path itself would have written.
	setTrueCondition := func(l *coxv1alpha1.Loop, condType, reason, msg string) {
		l.Status.Conditions = append(l.Status.Conditions, metav1.Condition{
			Type: condType, Status: metav1.ConditionTrue, Reason: reason,
			Message: msg, LastTransitionTime: metav1.Now(),
		})
		Expect(k8sClient.Status().Update(ctx, l)).To(Succeed())
	}

	// runToImplementing drives a fresh Loop to Implementing with its sandbox
	// Running (the P2f spec 1 pattern): bootstrap, then the phase write the
	// S4 claim machine would have made. The base commit is seeded (I284: the
	// clone is not the gate under test), so the sandbox is not held for an
	// unrelated reason.
	runToImplementing := func(r *LoopReconciler, ns, name string) {
		loop := createLoop(ns, name)
		seedLoopBaseCommit(ctx, k8sClient, name, ns) // I284: the clone is not the gate under test
		primeProxy(r, loop)
		reconcile(r, ns, name) // bootstrap Pending -> Planning
		setPhase(getLoop(ns, name), coxv1alpha1.LoopPhaseImplementing)
		reconcile(r, ns, name) // the S4 phase-advance recycle deletes the stale-annotation Sandbox and requeues
		reconcile(r, ns, name) // recreates the Sandbox CR (annotation=Implementing, Running)
		// envtest has no agent-sandbox controller: the operator's
		// ensureSandbox creates the Sandbox CR, but the pod itself is never
		// created. A spec that needs the pod (AC5) plants one the R51 way.
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: sandboxName(name)}, sb)).To(Succeed(),
			"runToImplementing must leave the operator's Sandbox CR")
	}

	// pauseViaSuspend flips spec.suspend=true and reconciles until the P2f
	// entry has taken the Loop to Paused.
	pauseViaSuspend := func(r *LoopReconciler, ns, name string) {
		setSuspend(ns, name, true)
		reconcile(r, ns, name)
		Expect(getLoop(ns, name).Status.Phase).To(Equal(coxv1alpha1.LoopPhasePaused),
			"spec.suspend=true on a non-terminal phase must reach Paused")
	}

	holdCond := func(l *coxv1alpha1.Loop, condType string) *metav1.Condition {
		return findCondition(l, condType)
	}

	It("I279 AC1: a Paused Loop clears a True SandboxFenceNotReady (SandboxStopped, the phase named)", func() {
		ns := nsFor("i279-ac1-fence")
		defer deleteNS(ctx, ns)
		recorder := record.NewFakeRecorder(64)
		r := i279Reconciler(recorder)
		runToImplementing(r, ns, "i279-p")

		setTrueCondition(getLoop(ns, "i279-p"), coxv1alpha1.SandboxFenceNotReadyCondition,
			"FenceNotReady", "the sandbox pod's fence-wait ran out of budget")
		pauseViaSuspend(r, ns, "i279-p")
		reconcile(r, ns, "i279-p") // the clear pass

		c := holdCond(getLoop(ns, "i279-p"), coxv1alpha1.SandboxFenceNotReadyCondition)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse),
			"I279: a True SandboxFenceNotReady must not freeze while the Loop is Paused")
		Expect(c.Reason).To(Equal("SandboxStopped"), "the clear is phase-driven, not a pod observation (FenceUp/PodGone would assert a read that did not happen)")
		Expect(c.Message).To(Equal("the Loop is Paused; the sandbox is stopped, so this condition no longer applies"),
			"the message must name the phase")
	})

	It("I279 AC1: a Paused Loop clears a True SandboxNotStarting (SandboxStopped, the phase named)", func() {
		ns := nsFor("i279-ac1-start")
		defer deleteNS(ctx, ns)
		recorder := record.NewFakeRecorder(64)
		r := i279Reconciler(recorder)
		runToImplementing(r, ns, "i279-p")

		setTrueCondition(getLoop(ns, "i279-p"), coxv1alpha1.SandboxNotStartingCondition,
			"SandboxNotStarting", "the sandbox pod has been Pending for over 5m with no container started")
		pauseViaSuspend(r, ns, "i279-p")
		reconcile(r, ns, "i279-p") // the clear pass

		c := holdCond(getLoop(ns, "i279-p"), coxv1alpha1.SandboxNotStartingCondition)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse),
			"I279: a True SandboxNotStarting must not freeze while the Loop is Paused")
		Expect(c.Reason).To(Equal("SandboxStopped"))
		Expect(c.Message).To(Equal("the Loop is Paused; the sandbox is stopped, so this condition no longer applies"))
	})

	It("I279 AC2: a terminal (Succeeded) Loop clears a True hold condition (SandboxStopped)", func() {
		ns := nsFor("i279-ac2-succ")
		defer deleteNS(ctx, ns)
		recorder := record.NewFakeRecorder(64)
		r := i279Reconciler(recorder)
		createLoopAndProxy := func(name string) {
			loop := createLoop(ns, name)
			primeProxy(r, loop)
			reconcile(r, ns, name) // bootstrap
		}

		createLoopAndProxy("i279-t")
		setTrueCondition(getLoop(ns, "i279-t"), coxv1alpha1.SandboxFenceNotReadyCondition,
			"FenceNotReady", "the sandbox pod's fence-wait ran out of budget")
		setPhase(getLoop(ns, "i279-t"), coxv1alpha1.LoopPhaseSucceeded)
		reconcile(r, ns, "i279-t")

		c := holdCond(getLoop(ns, "i279-t"), coxv1alpha1.SandboxFenceNotReadyCondition)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse),
			"I279: a True condition must not freeze forever on a Succeeded Loop")
		Expect(c.Reason).To(Equal("SandboxStopped"))
		Expect(c.Message).To(Equal("the Loop is Succeeded; the sandbox is stopped, so this condition no longer applies"))
	})

	It("I279 AC2: a terminal (Failed) Loop clears a True hold condition (SandboxStopped)", func() {
		ns := nsFor("i279-ac2-fail")
		defer deleteNS(ctx, ns)
		recorder := record.NewFakeRecorder(64)
		r := i279Reconciler(recorder)
		loop := createLoop(ns, "i279-t")
		primeProxy(r, loop)
		reconcile(r, ns, "i279-t") // bootstrap

		setTrueCondition(getLoop(ns, "i279-t"), coxv1alpha1.SandboxNotStartingCondition,
			"SandboxNotStarting", "the sandbox pod has been Pending for over 5m with no container started")
		setPhase(getLoop(ns, "i279-t"), coxv1alpha1.LoopPhaseFailed)
		reconcile(r, ns, "i279-t")

		c := holdCond(getLoop(ns, "i279-t"), coxv1alpha1.SandboxNotStartingCondition)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse),
			"I279: a True condition must not freeze forever on a Failed Loop")
		Expect(c.Reason).To(Equal("SandboxStopped"))
		Expect(c.Message).To(Equal("the Loop is Failed; the sandbox is stopped, so this condition no longer applies"))
	})

	It("I279 AC3: a Paused Loop with the hold conditions absent makes no status write", func() {
		ns := nsFor("i279-ac3-absent")
		defer deleteNS(ctx, ns)
		recorder := record.NewFakeRecorder(64)
		r := i279Reconciler(recorder)
		runToImplementing(r, ns, "i279-p")
		pauseViaSuspend(r, ns, "i279-p")

		l := getLoop(ns, "i279-p")
		rv := l.ResourceVersion
		reconcile(r, ns, "i279-p")
		reconcile(r, ns, "i279-p")
		again := getLoop(ns, "i279-p")
		Expect(again.ResourceVersion).To(Equal(rv),
			"the level-based clear must be a no-op (no status write) on a Paused Loop with no hold condition")
		Expect(holdCond(again, coxv1alpha1.SandboxFenceNotReadyCondition)).To(BeNil())
		Expect(holdCond(again, coxv1alpha1.SandboxNotStartingCondition)).To(BeNil())
	})

	It("I279 AC3: a Paused Loop with the hold conditions already False makes no status write", func() {
		ns := nsFor("i279-ac3-false")
		defer deleteNS(ctx, ns)
		recorder := record.NewFakeRecorder(64)
		r := i279Reconciler(recorder)
		runToImplementing(r, ns, "i279-p")

		// Already cleared by the set-path reasons (the common shape: the
		// condition fired and cleared while active, then the Loop was paused).
		l := getLoop(ns, "i279-p")
		l.Status.Conditions = append(l.Status.Conditions,
			metav1.Condition{Type: coxv1alpha1.SandboxFenceNotReadyCondition, Status: metav1.ConditionFalse,
				Reason: "FenceUp", Message: "the sandbox pod's fence-wait no longer reports a timeout", LastTransitionTime: metav1.Now()},
			metav1.Condition{Type: coxv1alpha1.SandboxNotStartingCondition, Status: metav1.ConditionFalse,
				Reason: "Started", Message: "the sandbox pod is no longer Pending without a started container", LastTransitionTime: metav1.Now()},
		)
		Expect(k8sClient.Status().Update(ctx, l)).To(Succeed())
		pauseViaSuspend(r, ns, "i279-p")

		l = getLoop(ns, "i279-p")
		rv := l.ResourceVersion
		fenceBefore := *holdCond(l, coxv1alpha1.SandboxFenceNotReadyCondition)
		startBefore := *holdCond(l, coxv1alpha1.SandboxNotStartingCondition)
		reconcile(r, ns, "i279-p")
		reconcile(r, ns, "i279-p")
		again := getLoop(ns, "i279-p")
		Expect(again.ResourceVersion).To(Equal(rv),
			"the level-based clear must be a no-op (no status write) once the hold conditions are already False")
		Expect(*holdCond(again, coxv1alpha1.SandboxFenceNotReadyCondition)).To(Equal(fenceBefore),
			"an already-False condition must not be rewritten (the phase-driven clear touches only True conditions)")
		Expect(*holdCond(again, coxv1alpha1.SandboxNotStartingCondition)).To(Equal(startBefore))
	})

	It("I279 AC3: a terminal (Failed) Loop with the hold conditions already False makes no status write", func() {
		ns := nsFor("i279-ac3-term")
		defer deleteNS(ctx, ns)
		recorder := record.NewFakeRecorder(64)
		r := i279Reconciler(recorder)
		loop := createLoop(ns, "i279-t")
		primeProxy(r, loop)
		reconcile(r, ns, "i279-t") // bootstrap

		l := getLoop(ns, "i279-t")
		l.Status.Conditions = []metav1.Condition{{
			Type: coxv1alpha1.SandboxFenceNotReadyCondition, Status: metav1.ConditionFalse,
			Reason: "FenceUp", Message: "the sandbox pod's fence-wait no longer reports a timeout", LastTransitionTime: metav1.Now(),
		}}
		setPhase(l, coxv1alpha1.LoopPhaseFailed)
		reconcile(r, ns, "i279-t")

		l = getLoop(ns, "i279-t")
		rv := l.ResourceVersion
		fenceBefore := *holdCond(l, coxv1alpha1.SandboxFenceNotReadyCondition)
		reconcile(r, ns, "i279-t")
		reconcile(r, ns, "i279-t")
		again := getLoop(ns, "i279-t")
		Expect(again.ResourceVersion).To(Equal(rv),
			"the level-based clear must be a no-op (no status write) on a terminal Loop with the condition already False")
		Expect(*holdCond(again, coxv1alpha1.SandboxFenceNotReadyCondition)).To(Equal(fenceBefore))
	})

	It("I279 AC5: a cleared-while-Paused Loop re-sets the condition on resume when fence-wait times out", func() {
		ns := nsFor("i279-ac5-resume")
		defer deleteNS(ctx, ns)
		recorder := record.NewFakeRecorder(64)
		r := i279Reconciler(recorder)
		runToImplementing(r, ns, "i279-p")

		setTrueCondition(getLoop(ns, "i279-p"), coxv1alpha1.SandboxFenceNotReadyCondition,
			"FenceNotReady", "the sandbox pod's fence-wait ran out of budget")
		pauseViaSuspend(r, ns, "i279-p")
		reconcile(r, ns, "i279-p") // the clear pass
		c := holdCond(getLoop(ns, "i279-p"), coxv1alpha1.SandboxFenceNotReadyCondition)
		Expect(c.Status).To(Equal(metav1.ConditionFalse), "precondition: cleared while Paused")

		By("resuming (spec.suspend=false) and timing the fresh sandbox pod's fence-wait out")
		setSuspend(ns, "i279-p", false)
		reconcile(r, ns, "i279-p")
		Expect(getLoop(ns, "i279-p").Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"a Suspend pause resumes to its pausedFrom phase")

		// The R51 spec's pod construction: the fresh sandbox pod the real
		// cluster would create after the resume is planted here, because
		// envtest has no agent-sandbox controller (the operator's
		// ensureSandbox creates only the Sandbox CR). Its fence-wait init
		// container ran out of budget (the timeout is in
		// LastTerminationState while the kubelet re-runs it).
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: sandboxName("i279-p")}, sb)).To(Succeed(),
			"the operator's ensureSandbox must have created the Sandbox CR")
		controller := true
		timeout := &corev1.ContainerStateTerminated{ExitCode: cni.FenceWaitTimeoutExit, Message: "FENCE_TIMEOUT elapsed=30.0"}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: sandboxName("i279-p"), Namespace: ns,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox",
					Name: sb.Name, UID: sb.UID, Controller: &controller,
				}},
			},
			Spec: corev1.PodSpec{
				// A real pod needs at least one container (the API server
				// rejects a container-less spec); the fence-wait lives in the
				// init container (below), not here.
				Containers: []corev1.Container{{Name: "agent", Image: "example.com/cox-agent:v1"}},
			},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status = corev1.PodStatus{Phase: corev1.PodPending, InitContainerStatuses: []corev1.ContainerStatus{
			fenceStatus(nil, timeout, false),
		}}
		Expect(k8sClient.SubResource("status").Update(ctx, pod)).To(Succeed())
		reconcile(r, ns, "i279-p")

		c = holdCond(getLoop(ns, "i279-p"), coxv1alpha1.SandboxFenceNotReadyCondition)
		Expect(c.Status).To(Equal(metav1.ConditionTrue),
			"I279: the phase-driven clear must not disable the condition while the Loop runs — a timed-out fence-wait after resume re-sets it")
		Expect(c.Reason).To(Equal("FenceNotReady"))
	})
})
