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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

const (
	t189Used = 50 * time.Minute // active time before the Loop ends; the budget is 1h
	t189Wait = 3 * time.Hour    // how long the Loop is finished
)

// t189Loop is a Loop that the operator itself moves through its phases. The spec
// plays the kubelet and the agent-sandbox controller, and moves the clock.
type t189Loop struct {
	r     *LoopReconciler
	key   types.NamespacedName
	clock time.Time
}

func newT189Loop(spec coxv1alpha1.LoopSpec, action coxv1alpha1.BudgetExceededAction) *t189Loop {
	GinkgoHelper()
	l := &t189Loop{key: types.NamespacedName{Namespace: "t189-" + nowSuffix(), Name: "again"}, clock: time.Now().Truncate(time.Second)}
	l.r, _ = b2NewReconcilerWithRecorder()
	l.r.Recorder = nil
	l.r.now = func() metav1.Time { return metav1.NewTime(l.clock) }
	Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: l.key.Namespace}})).To(Succeed())
	spec.Budget = &coxv1alpha1.BudgetConfig{MaxWallClock: "1h", OnExceeded: action}
	Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: l.key.Name, Namespace: l.key.Namespace}, Spec: spec})).To(Succeed())
	return l
}

func (l *t189Loop) get() *coxv1alpha1.Loop {
	GinkgoHelper()
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, l.key, loop)).To(Succeed())
	return loop
}

// pass moves the clock and runs one reconcile.
func (l *t189Loop) pass(d time.Duration) *coxv1alpha1.Loop {
	GinkgoHelper()
	l.clock = l.clock.Add(d)
	_, err := l.r.Reconcile(ctx, reconcile.Request{NamespacedName: l.key})
	Expect(err).NotTo(HaveOccurred())
	loop := l.get()
	GinkgoWriter.Printf("T189 +%s phase=%s activeSeconds=%d\n", d, loop.Status.Phase, loop.Status.Budget.ActiveSeconds)
	return loop
}

// failSandbox lets the operator fail the Loop: the kubelet refuses the image name of
// each sandbox pod until the operator has used all its attempts.
func (l *t189Loop) failSandbox() {
	GinkgoHelper()
	key := types.NamespacedName{Namespace: l.key.Namespace, Name: sandboxName(l.key.Name)}
	for range sandboxInfraRetries + 1 {
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx,
			&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}, client.GracePeriodSeconds(0)))).To(Succeed())
		sb := &sandboxv1beta1.Sandbox{}
		for i := 0; k8sClient.Get(ctx, key, sb) != nil; i++ {
			Expect(i).To(BeNumerically("<", 3), "the operator creates the Sandbox again")
			l.pass(0)
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sb, sandboxv1beta1.GroupVersion.WithKind("Sandbox"))}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: agentContainerName, Image: s3StandinImage}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.Phase = corev1.PodPending
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: agentContainerName, State: corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: sandboxInvalidImageNameReason, Message: "couldn't parse image name"}}}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		l.pass(0)
	}
	Expect(client.IgnoreNotFound(k8sClient.Delete(ctx,
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}, client.GracePeriodSeconds(0)))).To(Succeed())
}

// expectClockGoesOn checks that the Loop works again in phase with the active time
// from before, and that its budget still ends it at one hour of active time.
func (l *t189Loop) expectClockGoesOn(phase, stopped coxv1alpha1.LoopPhase) {
	GinkgoHelper()
	loop := l.get()
	Expect(loop.Status.Phase).To(Equal(phase), "the Loop works again")
	Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(t189Used.Seconds()), "the time from before, without the wait")
	Expect(conditionTruePresent(loop, coxv1alpha1.BudgetExceededCondition)).To(BeFalse())

	loop = l.pass(9 * time.Minute)
	Expect(loop.Status.Phase).To(Equal(phase), "59 of 60 minutes used")
	Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo((t189Used + 9*time.Minute).Seconds()))

	loop = l.pass(time.Minute)
	Expect(loop.Status.Phase).To(Equal(stopped), "the budget is used up")
	Expect(conditionTruePresent(loop, coxv1alpha1.BudgetExceededCondition)).To(BeTrue())
}

var _ = Describe("T-189: the time that a Loop was finished is not active time", func() {
	stops := []TableEntry{
		Entry("onExceeded Pause", coxv1alpha1.BudgetExceededActionPause, coxv1alpha1.LoopPhasePaused),
		Entry("onExceeded Fail", coxv1alpha1.BudgetExceededActionFail, coxv1alpha1.LoopPhaseFailed),
	}

	DescribeTable("after cox retry", func(action coxv1alpha1.BudgetExceededAction, stopped coxv1alpha1.LoopPhase) {
		l := newT189Loop(coxv1alpha1.LoopSpec{Goal: loopGoal, Workspace: testWorkspace()}, action)
		l.pass(0)
		l.pass(t189Used)
		l.failSandbox()
		loop := l.pass(t189Wait)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
		Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(t189Used.Seconds()), "control")

		base := loop.DeepCopy()
		metav1.SetMetaDataAnnotation(&loop.ObjectMeta, retryAnnotation, "true")
		Expect(k8sClient.Patch(ctx, loop, client.MergeFrom(base))).To(Succeed())
		l.pass(0)
		l.expectClockGoesOn(coxv1alpha1.LoopPhasePlanning, stopped)
	}, stops)

	DescribeTable("after a rollback", func(action coxv1alpha1.BudgetExceededAction, stopped coxv1alpha1.LoopPhase) {
		vsc := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": snapshotGV, "kind": volumeSnapshotClassKind,
			"metadata": map[string]any{"name": "b1-test-vsc"}, "driver": b1Driver, "deletionPolicy": "Delete",
		}}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, vsc))).To(Succeed())
		l := newT189Loop(b2LoopSpec(), action)
		b2EnsureSandbox(l.key.Namespace, l.key.Name)
		b2EnsureSandboxPod(l.key.Namespace, l.key.Name)
		l.pass(0)
		l.pass(t189Used)
		b1DriveToSucceeded(ctx, l.r, l.key.Namespace, l.key.Name)
		b2MakeSnapshotReady(ctx, l.key.Namespace, checkpointName(l.get(), 0))
		loop := l.pass(t189Wait)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseSucceeded))
		Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(t189Used.Seconds()), "control")

		loop.Spec.RestoreFrom = "iter-0"
		Expect(k8sClient.Update(ctx, loop)).To(Succeed())
		d84bCompleteRollback(l.r, l.key.Namespace, l.key.Name)
		l.expectClockGoesOn(coxv1alpha1.LoopPhaseVerifying, stopped)
	}, stops)

	DescribeTable("a finished Loop with a delivery gains no active time",
		func(redeliver bool) {
			ns := "t189-deliver-" + nowSuffix()
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
			r := s6Succeeded("again", ns, inClusterRepoURL)
			key := types.NamespacedName{Namespace: ns, Name: "again"}
			loop := &coxv1alpha1.Loop{}
			if redeliver {
				job := s6GetJob(ns, "again")
				job.Status.Failed = 1
				Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
				s6Reconcile(r, ns, "again")
			}
			Expect(k8sClient.Get(ctx, key, loop)).To(Succeed())
			if redeliver {
				Expect(deliveryFailed(loop)).To(BeTrue(), "control: the operator recorded the failed delivery")
			} else {
				loop.Status.Delivery = &coxv1alpha1.DeliverStatus{Commit: loop.Status.CurrentVerify.VerifiedCommit}
				setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionTrue, "Delivered", "delivered")
			}
			// Nothing has changed for three hours.
			stamp := metav1.NewTime(time.Now().Add(-t189Wait))
			loop.Status.Budget = &coxv1alpha1.BudgetStatus{ActiveSeconds: 600, LastActiveStamp: &stamp}
			Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
			if redeliver {
				metav1.SetMetaDataAnnotation(&loop.ObjectMeta, redeliverAnnotation, "true")
				Expect(k8sClient.Update(ctx, loop)).To(Succeed())
			}
			for range 3 {
				s6Reconcile(r, ns, "again")
			}
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: deliverDescriptionConfigName("again")}, cm)).To(Succeed())
			line, _ := activeTimeLine(cm.Data[deliverDescriptionDataKey])
			Expect(line).To(HavePrefix("- **Budget (active time):** 10m"), "the text of the PR")
			Expect(k8sClient.Get(ctx, key, loop)).To(Succeed())
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseSucceeded))
			Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(600))
		},
		Entry("delivered", false),
		Entry("cox redeliver after a failed delivery", true),
	)

	DescribeTable("the clock starts again only for a Loop whose clock was stopped",
		func(set func(*coxv1alpha1.Loop), restarted bool) {
			old := metav1.NewTime(time.Now().Add(-t189Wait))
			now := metav1.Now()
			loop := &coxv1alpha1.Loop{}
			loop.Status.Budget = &coxv1alpha1.BudgetStatus{ActiveSeconds: 600, LastActiveStamp: &old}
			set(loop)
			restartWallClock(loop, now)
			Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(600))
			want := old
			if restarted {
				want = now
			}
			Expect(loop.Status.Budget.LastActiveStamp.Time).To(BeTemporally("==", want.Time))
		},
		Entry("Failed", t189Phase(coxv1alpha1.LoopPhaseFailed), true),
		Entry("Succeeded", t189Phase(coxv1alpha1.LoopPhaseSucceeded), true),
		Entry("Paused", t189Phase(coxv1alpha1.LoopPhasePaused), true),
		Entry("held for its delivery", func(l *coxv1alpha1.Loop) {
			l.Status.Phase = coxv1alpha1.LoopPhaseVerifying
			setCondition(l, string(coxv1alpha1.LoopPhaseVerifying), metav1.ConditionTrue, coxv1alpha1.ReasonVerifyingDelivering, "held")
		}, true),
		Entry("Implementing: the time since the last pass is active time", t189Phase(coxv1alpha1.LoopPhaseImplementing), false),
		Entry("Verifying", t189Phase(coxv1alpha1.LoopPhaseVerifying), false),
	)

	It("a Loop without budget numbers has no clock to start", func() {
		loop := &coxv1alpha1.Loop{}
		loop.Status.Phase = coxv1alpha1.LoopPhaseFailed
		restartWallClock(loop, metav1.Now())
		Expect(loop.Status.Budget).To(BeNil())
	})
})

func t189Phase(phase coxv1alpha1.LoopPhase) func(*coxv1alpha1.Loop) {
	return func(l *coxv1alpha1.Loop) { l.Status.Phase = phase }
}
