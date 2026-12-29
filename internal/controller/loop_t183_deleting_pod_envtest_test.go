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
	"errors"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// t183Loop is a Loop in Planning whose sandbox pod runs. Its reconciler has a
// clock that the spec moves.
type t183Loop struct {
	r        *LoopReconciler
	rec      *record.FakeRecorder
	loop     types.NamespacedName
	pod      types.NamespacedName
	clock    time.Time
	warnings []string
	deleted  []string // the Events for a deleted pod
}

func newT183Loop(budget *coxv1alpha1.BudgetConfig) *t183Loop {
	GinkgoHelper()
	ns := "t183-" + nowSuffix()
	l := &t183Loop{
		rec:   record.NewFakeRecorder(64),
		loop:  types.NamespacedName{Name: "gone", Namespace: ns},
		pod:   types.NamespacedName{Name: "gone-sandbox", Namespace: ns},
		clock: time.Now().Truncate(time.Second),
	}
	l.r = &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient,
		Recorder: l.rec, now: func() metav1.Time { return metav1.NewTime(l.clock) }}
	Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
	Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: l.loop.Name, Namespace: ns},
		Spec:       coxv1alpha1.LoopSpec{Goal: loopGoal, Workspace: testWorkspace(), Budget: budget},
	})).To(Succeed())
	l.reconcile()
	l.createPod()
	Expect(l.reconcile().Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
	l.warnings = nil
	return l
}

// createPod plays the agent-sandbox controller: a running pod that the Sandbox
// controls. The finalizer keeps a deleted pod readable, as the kubelet does until
// the containers have ended.
func (l *t183Loop) createPod() {
	GinkgoHelper()
	sb := &sandboxv1beta1.Sandbox{}
	Expect(k8sClient.Get(ctx, l.pod, sb)).To(Succeed())
	Expect(k8sClient.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: l.pod.Name, Namespace: l.pod.Namespace, Finalizers: []string{"t183.test/deleting"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sb, sandboxv1beta1.GroupVersion.WithKind("Sandbox"))}},
		// Without a node, the API server deletes a pod with no grace period.
		Spec: corev1.PodSpec{NodeName: "t183-node", Containers: []corev1.Container{{Name: agentContainerName, Image: s3StandinImage}}},
	})).To(Succeed())
	l.setAgent(corev1.PodRunning, &corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
}

func (l *t183Loop) getPod() *corev1.Pod {
	GinkgoHelper()
	pod := &corev1.Pod{}
	Expect(k8sClient.Get(ctx, l.pod, pod)).To(Succeed())
	return pod
}

// setAgent sets the pod phase and the state of the agent container. A nil state
// means that the container has no status.
func (l *t183Loop) setAgent(phase corev1.PodPhase, state *corev1.ContainerState) {
	GinkgoHelper()
	pod := l.getPod()
	pod.Status.Phase = phase
	pod.Status.ContainerStatuses = nil
	if state != nil {
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: agentContainerName, State: *state}}
	}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

func (l *t183Loop) deletePod() {
	GinkgoHelper()
	Expect(k8sClient.Delete(ctx, l.getPod())).To(Succeed())
	Expect(l.getPod().DeletionTimestamp).NotTo(BeNil(), "control: the pod is being deleted")
}

// removePod lets the pod go away.
func (l *t183Loop) removePod() {
	GinkgoHelper()
	pod := l.getPod()
	pod.Finalizers = nil
	Expect(k8sClient.Update(ctx, pod)).To(Succeed())
	Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))).To(Succeed())
	Expect(apierrors.IsNotFound(k8sClient.Get(ctx, l.pod, pod))).To(BeTrue(), "control: the pod is gone")
}

// reconcile runs one pass, collects its Warning Events and returns the Loop.
func (l *t183Loop) reconcile() *coxv1alpha1.Loop {
	GinkgoHelper()
	_, err := l.r.Reconcile(ctx, reconcile.Request{NamespacedName: l.loop})
	Expect(err).NotTo(HaveOccurred())
	for len(l.rec.Events) > 0 {
		// The clock of a spec can pass the limit of the memory volume, which envtest
		// never binds.
		e := <-l.rec.Events
		if strings.HasPrefix(e, "Warning ") && !strings.HasPrefix(e, "Warning MemoryPVCUnbound ") {
			l.warnings = append(l.warnings, e)
		}
		if strings.HasPrefix(e, "Normal SandboxPodDeleted ") {
			l.deleted = append(l.deleted, e)
		}
	}
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
	return loop
}

// expectNoDecision checks that the pass left no trace of a failure.
func (l *t183Loop) expectNoDecision(loop *coxv1alpha1.Loop) {
	GinkgoHelper()
	Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
	Expect(l.warnings).To(BeEmpty())
	Expect(sandboxFailedCond(loop)).To(BeNil())
	Expect(conditionTruePresent(loop, sandboxFailedCondition)).To(BeFalse())
	if loop.Status.Agent != nil {
		Expect(loop.Status.Agent.InfraAttempts).To(BeZero(), "failed attempts")
	}
}

// expectRetryResumesPlanning does what cox retry does. The operator drops the
// request without an Event when it cannot tell which phase to resume.
func (l *t183Loop) expectRetryResumesPlanning() {
	GinkgoHelper()
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
	if loop.Annotations == nil {
		loop.Annotations = map[string]string{}
	}
	loop.Annotations[retryAnnotation] = "true"
	Expect(k8sClient.Update(ctx, loop)).To(Succeed())
	loop = l.reconcile()
	Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
	Expect(sandboxFailedCond(loop)).To(BeNil())
}

// t183LateDelete hides the deletion of the pod from the first reads.
type t183LateDelete struct {
	client.Reader
	hidden int
}

func (d *t183LateDelete) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := d.Reader.Get(ctx, key, obj, opts...)
	if pod, ok := obj.(*corev1.Pod); ok && d.hidden > 0 {
		d.hidden--
		pod.DeletionTimestamp = nil
	}
	return err
}

// t183FailedRead fails the second read of the pod.
type t183FailedRead struct {
	client.Reader
	reads int
}

func (f *t183FailedRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Pod); ok {
		if f.reads++; f.reads == 2 {
			return errors.New("the API server did not answer")
		}
	}
	return f.Reader.Get(ctx, key, obj, opts...)
}

func t183Ended(exit int32, message string) *corev1.ContainerState {
	return &corev1.ContainerState{Terminated: t134Terminated("", exit, message)}
}

// T-183: the runner writes no claim when its pod is deleted during a phase (a node
// drain, kubectl delete pod). Until the pod is gone, the operator can read a pod
// that is being deleted and whose agent container ended without a claim. That is
// not a failure of the phase: the next pod does it again.
var _ = Describe("T-183: a sandbox pod that is deleted during a phase", func() {
	const claim = `{"observedPhase":"Planning","status":"success"}`

	DescribeTable("without a claim it is no decision, and the next pod does the phase",
		func(phase corev1.PodPhase, state *corev1.ContainerState) {
			l := newT183Loop(nil)
			l.deletePod()
			l.setAgent(phase, state)
			for range 3 {
				l.expectNoDecision(l.reconcile())
			}
			Expect(l.deleted).To(ConsistOf("Normal SandboxPodDeleted the sandbox pod gone-sandbox was deleted before the phase Planning was done; "+
				"the phase starts again in a new pod, and no attempt was used"), "one Event for three passes")

			l.removePod()
			l.expectNoDecision(l.reconcile())
			l.createPod()
			l.expectNoDecision(l.reconcile())
			l.setAgent(corev1.PodRunning, t183Ended(0, claim))
			Expect(l.reconcile().Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "the claim of the next pod")
			Expect(l.deleted).To(HaveLen(1))
		},
		Entry("the runner stopped: exit 0, pod Running", corev1.PodRunning, t183Ended(0, "")),
		Entry("the runner stopped: exit 0, pod Succeeded", corev1.PodSucceeded, t183Ended(0, "")),
		Entry("the kubelet killed it: exit 137, pod Running", corev1.PodRunning, t183Ended(137, "")),
		Entry("the kubelet killed it: exit 137, pod Failed", corev1.PodFailed, t183Ended(137, "")),
		Entry("half a claim, pod Failed", corev1.PodFailed, t183Ended(137, `{"observedPhase":`)),
		Entry("the agent container never started, pod Failed", corev1.PodFailed, nil),
	)

	DescribeTable("a valid claim still advances the Loop",
		func(phase corev1.PodPhase, exit int32) {
			l := newT183Loop(nil)
			l.deletePod()
			l.setAgent(phase, t183Ended(exit, claim))
			Expect(l.reconcile().Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		},
		Entry("pod Running", corev1.PodRunning, int32(0)),
		Entry("pod Succeeded", corev1.PodSucceeded, int32(0)),
		Entry("pod Failed", corev1.PodFailed, int32(137)),
	)

	It("a pod that is not being deleted still fails the Loop at once (T-24)", func() {
		l := newT183Loop(nil)
		l.setAgent(corev1.PodSucceeded, t183Ended(0, ""))
		loop := l.reconcile()
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
		Expect(l.warnings).To(ConsistOf(HavePrefix("Warning SandboxFailed ")))
		Expect(l.deleted).To(BeEmpty())
		l.removePod() // the operator suspends the Sandbox of a failed Loop
		l.expectRetryResumesPlanning()
	})

	It("a Failed pod that is not being deleted still uses one attempt (F6)", func() {
		l := newT183Loop(nil)
		l.setAgent(corev1.PodFailed, t183Ended(137, ""))
		loop := l.reconcile()
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
		Expect(loop.Status.Agent.InfraAttempts).To(BeEquivalentTo(1))
		Expect(l.warnings).To(ConsistOf(HavePrefix("Warning SandboxRetry ")))
	})

	// A pod that never goes away must not hold the Loop for ever.
	DescribeTable("a pod that is stuck in deletion fails the Loop after 5 minutes",
		func(phase corev1.PodPhase, state *corev1.ContainerState, end string) {
			l := newT183Loop(nil)
			l.deletePod()
			l.setAgent(phase, state)
			deleted := l.getPod().DeletionTimestamp.Time

			l.clock = deleted.Add(5*time.Minute - time.Second)
			loop := l.reconcile()
			l.expectNoDecision(loop)
			pending, _, _ := l.r.advancePhaseFromClaim(ctx, loop)
			Expect(pending).To(BeTrue(), "the operator comes back by itself: a stuck pod sends no event")
			l.expectNoDecision(loop)

			l.clock = deleted.Add(5 * time.Minute)
			_, changed, _ := l.r.advancePhaseFromClaim(ctx, loop.DeepCopy())
			Expect(changed).To(BeTrue(), "the caller saves the status")
			Expect(<-l.rec.Events).To(HavePrefix("Warning SandboxFailed "))
			loop = l.reconcile()
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
			cond := sandboxFailedCond(loop)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal(sandboxInfraFailedCondition), "cox retry accepts this reason")
			Expect(cond.Message).To(Equal("the sandbox pod gone-sandbox is stuck in deletion: its agent ended without a claim that completes the phase" + end +
				", and the pod is still there 5m0s after its deletion time. First find out why the pod does not go away, for example a finalizer " +
				"(kubectl get pod gone-sandbox -n " + l.loop.Namespace + " -o yaml). Then run kubectl cox retry gone"))
			Expect(l.warnings).To(ConsistOf("Warning SandboxFailed " + cond.Message))

			loop = l.reconcile()
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
			Expect(l.warnings).To(HaveLen(1), "one Event")
			l.removePod()
			l.expectRetryResumesPlanning()
		},
		Entry("exit 0, pod Succeeded", corev1.PodSucceeded, t183Ended(0, ""), " (exit 0)"),
		Entry("exit 137, pod Failed", corev1.PodFailed, t183Ended(137, ""), " (exit 137)"),
		Entry("no agent container, pod Failed", corev1.PodFailed, nil, ""),
	)

	It("a valid claim advances the Loop also after the 5 minutes", func() {
		l := newT183Loop(nil)
		l.deletePod()
		l.setAgent(corev1.PodFailed, t183Ended(137, claim))
		l.clock = l.getPod().DeletionTimestamp.Add(time.Hour)
		Expect(l.reconcile().Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
	})

	It("an agent that still runs in a deleted pod is no decision, however long it takes", func() {
		l := newT183Loop(nil)
		l.deletePod()
		l.clock = l.getPod().DeletionTimestamp.Add(time.Hour)
		l.expectNoDecision(l.reconcile())
	})

	// The verify Job does the work of this phase, so a stuck sandbox pod is no reason
	// to fail the Loop.
	DescribeTable("at Verifying a deleted pod never fails the Loop",
		func(phase corev1.PodPhase, exit int32) {
			l := newT183Loop(nil)
			l.deletePod()
			l.setAgent(phase, t183Ended(exit, ""))
			l.clock = l.getPod().DeletionTimestamp.Add(time.Hour)
			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
			loop.Status.Phase = coxv1alpha1.LoopPhaseVerifying
			loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseVerifying
			_, _, _ = l.r.advancePhaseFromClaim(ctx, loop)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying))
			Expect(l.rec.Events).To(BeEmpty())
		},
		Entry("pod Succeeded", corev1.PodSucceeded, int32(0)),
		Entry("pod Failed", corev1.PodFailed, int32(137)),
	)

	// One pass reads the pod several times. The delete can come between two reads.
	DescribeTable("a delete between two reads of one pass is no decision",
		func(phase corev1.PodPhase, exit int32) {
			l := newT183Loop(nil)
			l.deletePod()
			l.setAgent(phase, t183Ended(exit, ""))
			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
			l.r.apiReader = &t183LateDelete{Reader: k8sClient, hidden: 1}
			pending, _, _ := l.r.advancePhaseFromClaim(ctx, loop)
			Expect(pending).To(BeTrue())
			Expect(l.rec.Events).To(BeEmpty())
			l.expectNoDecision(loop)
		},
		Entry("pod Succeeded", corev1.PodSucceeded, int32(0)),
		Entry("pod Failed", corev1.PodFailed, int32(137)),
	)

	It("a second deleted pod gives a second Event", func() {
		l := newT183Loop(nil)
		for i := 1; i <= 2; i++ {
			l.deletePod()
			l.setAgent(corev1.PodSucceeded, t183Ended(0, ""))
			l.expectNoDecision(l.reconcile())
			Expect(l.deleted).To(HaveLen(i))
			l.removePod()
			l.reconcile()
			l.createPod()
		}
	})

	// The operator replaces a pod by deleting its Sandbox, and stops one for a restore.
	DescribeTable("a pod that the operator itself stopped gives no Event",
		func(stop func(loop *coxv1alpha1.Loop, sb *sandboxv1beta1.Sandbox), events int) {
			l := newT183Loop(nil)
			l.deletePod()
			l.setAgent(corev1.PodSucceeded, t183Ended(0, ""))
			sb := &sandboxv1beta1.Sandbox{}
			Expect(k8sClient.Get(ctx, l.pod, sb)).To(Succeed())
			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
			stop(loop, sb)
			pending, _, _ := l.r.advancePhaseFromClaim(ctx, loop)
			Expect(pending).To(BeTrue(), "it still waits for the pod")
			Expect(l.rec.Events).To(HaveLen(events))
			l.expectNoDecision(loop)
		},
		Entry("control: the Sandbox is only held, because the model proxy is gone too (a drain)", func(_ *coxv1alpha1.Loop, sb *sandboxv1beta1.Sandbox) {
			Expect(sb.Spec.OperatingMode).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))
		}, 1),
		Entry("a restore stops the sandbox", func(loop *coxv1alpha1.Loop, _ *sandboxv1beta1.Sandbox) {
			setCondition(loop, coxv1alpha1.RestoreCondition, metav1.ConditionFalse, coxv1alpha1.RestoreReasonStoppingSandbox, "stopping")
		}, 0),
		Entry("the Sandbox is being deleted", func(_ *coxv1alpha1.Loop, sb *sandboxv1beta1.Sandbox) {
			sb.Finalizers = append(sb.Finalizers, "t183.test/deleting")
			Expect(k8sClient.Update(ctx, sb)).To(Succeed())
			Expect(k8sClient.Delete(ctx, sb)).To(Succeed())
		}, 0),
		Entry("another Sandbox took its place", func(_ *coxv1alpha1.Loop, sb *sandboxv1beta1.Sandbox) {
			next := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: sb.Name, Namespace: sb.Namespace}, Spec: *sb.Spec.DeepCopy()}
			Expect(k8sClient.Delete(ctx, sb)).To(Succeed())
			Expect(k8sClient.Create(ctx, next)).To(Succeed())
		}, 0),
	)

	DescribeTable("after a resume",
		func(sinceResume time.Duration, events int) {
			l := newT183Loop(nil)
			l.deletePod()
			l.setAgent(corev1.PodSucceeded, t183Ended(0, ""))
			pod := l.getPod()
			Expect(pod.DeletionGracePeriodSeconds).To(HaveValue(BeEquivalentTo(30)), "control: the deletionTimestamp is 30 s after the delete")
			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
			loop.Status.Conditions = append(loop.Status.Conditions, metav1.Condition{Type: coxv1alpha1.PausedCondition, Status: metav1.ConditionFalse,
				Reason: resumedCondReason, LastTransitionTime: metav1.NewTime(pod.DeletionTimestamp.Add(-30*time.Second - sinceResume))})
			_, _, _ = l.r.advancePhaseFromClaim(ctx, loop)
			Expect(l.rec.Events).To(HaveLen(events))
			l.expectNoDecision(loop)
		},
		Entry("a pod that was deleted before it gives no Event: the pause stopped it", -10*time.Second, 0),
		Entry("a pod that was deleted after it gives an Event", time.Second, 1),
	)

	// A pod can also get stuck when the operator replaces it after a phase. Its claim
	// is valid, but it cannot advance the Loop again.
	DescribeTable("a stuck pod with a claim that is used or old fails the Loop after 5 minutes",
		func(oldClaim string, change func(*coxv1alpha1.LoopStatus)) {
			l := newT183Loop(nil)
			l.deletePod()
			l.setAgent(corev1.PodSucceeded, t183Ended(0, oldClaim))
			deleted := l.getPod().DeletionTimestamp.Time
			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
			loop.Status.Phase, loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseImplementing, coxv1alpha1.LoopPhaseImplementing
			change(&loop.Status)
			phase := loop.Status.Phase

			l.clock = deleted.Add(5*time.Minute - time.Second)
			pending, _, _ := l.r.advancePhaseFromClaim(ctx, loop)
			Expect(pending).To(BeTrue(), "the operator comes back by itself")
			Expect(loop.Status.Phase).To(Equal(phase))
			for len(l.rec.Events) > 0 {
				Expect(<-l.rec.Events).To(HavePrefix("Warning PhaseBlocked "), "only a blocked claim gives an Event")
			}

			l.clock = deleted.Add(5 * time.Minute)
			_, changed, _ := l.r.advancePhaseFromClaim(ctx, loop)
			Expect(changed).To(BeTrue())
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
			Expect(sandboxFailedCond(loop).Message).To(ContainSubstring("is stuck in deletion"))
		},
		Entry("used: the phase is done", claim, func(*coxv1alpha1.LoopStatus) {}),
		Entry("from an earlier iteration", `{"observedPhase":"Implementing","status":"success"}`, func(s *coxv1alpha1.LoopStatus) { s.Iteration = 2 }),
		Entry("from an earlier plan", claim, func(s *coxv1alpha1.LoopStatus) {
			s.Phase, s.DesiredPhase, s.PlanAttempt = coxv1alpha1.LoopPhasePlanning, coxv1alpha1.LoopPhasePlanning, 1
		}),
		Entry("blocked", `{"observedPhase":"Implementing","status":"blocked","blockedReason":"no key"}`, func(*coxv1alpha1.LoopStatus) {}),
	)

	It("a blocked claim is still recorded while the pod goes away", func() {
		l := newT183Loop(nil)
		l.deletePod()
		l.setAgent(corev1.PodSucceeded, t183Ended(1, `{"observedPhase":"Planning","status":"blocked","blockedReason":"no key"}`))
		loop := l.reconcile()
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
		Expect(l.warnings).To(ConsistOf(HavePrefix("Warning PhaseBlocked ")))
		Expect(l.deleted).To(BeEmpty())
	})

	DescribeTable("while the Loop waits for a user, a stuck pod never fails it",
		func(message string) {
			l := newT183Loop(nil)
			l.deletePod()
			l.setAgent(corev1.PodSucceeded, t183Ended(0, message))
			l.clock = l.getPod().DeletionTimestamp.Add(time.Hour)
			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
			loop.Status.Phase, loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseAwaitingApproval, coxv1alpha1.LoopPhaseAwaitingApproval
			pending, _, _ := l.r.advancePhaseFromClaim(ctx, loop)
			Expect(pending).To(BeFalse(), "nothing to come back for: the user decides")
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseAwaitingApproval))
			Expect(l.rec.Events).To(BeEmpty())
		},
		Entry("its claim is used", claim),
		Entry("without a claim", ""),
	)

	It("a failed read of the claim does not fail the Loop after the 5 minutes", func() {
		l := newT183Loop(nil)
		l.deletePod()
		l.setAgent(corev1.PodSucceeded, t183Ended(0, claim))
		l.clock = l.getPod().DeletionTimestamp.Add(time.Hour)
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
		l.r.apiReader = &t183FailedRead{Reader: k8sClient}
		pending, _, _ := l.r.advancePhaseFromClaim(ctx, loop)
		Expect(pending).To(BeTrue())
		Expect(l.rec.Events).To(BeEmpty())
		l.expectNoDecision(loop)
	})

	It("the wait for a pod that stays counts for the wall-clock budget", func() {
		l := newT183Loop(&coxv1alpha1.BudgetConfig{MaxWallClock: "2m", OnExceeded: coxv1alpha1.BudgetExceededActionFail})
		l.deletePod()
		l.setAgent(corev1.PodSucceeded, t183Ended(0, ""))
		l.clock = l.clock.Add(time.Minute)
		loop := l.reconcile()
		l.expectNoDecision(loop)
		Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(60))
		l.clock = l.clock.Add(time.Minute)
		loop = l.reconcile()
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
		Expect(conditionTruePresent(loop, coxv1alpha1.BudgetExceededCondition)).To(BeTrue(), "the budget ended the wait")
	})
})
