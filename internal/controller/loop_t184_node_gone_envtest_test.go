/*
Copyright 2026.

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

import (
	"fmt"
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

// t184Loop is a Loop in Planning whose sandbox pod runs on a node of its own. Its
// reconciler has a clock that the spec moves.
type t184Loop struct {
	r      *LoopReconciler
	rec    *record.FakeRecorder
	loop   types.NamespacedName
	pod    types.NamespacedName
	node   string
	clock  time.Time
	events []string
	again  time.Duration // RequeueAfter of the last pass
}

func newT184Loop(budget *coxv1alpha1.BudgetConfig) *t184Loop {
	GinkgoHelper()
	ns := "t184-" + nowSuffix()
	l := &t184Loop{
		rec:   record.NewFakeRecorder(256),
		loop:  types.NamespacedName{Name: "lost", Namespace: ns},
		pod:   types.NamespacedName{Name: sandboxName("lost"), Namespace: ns},
		node:  ns,
		clock: time.Now().Truncate(time.Second),
	}
	l.r = &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient,
		Recorder: l.rec, now: func() metav1.Time { return metav1.NewTime(l.clock) }}
	Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: l.node}}
	Expect(k8sClient.Create(ctx, node)).To(Succeed())
	DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed()) })
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

	Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: l.loop.Name, Namespace: ns},
		Spec:       coxv1alpha1.LoopSpec{Goal: loopGoal, Workspace: testWorkspace(), Budget: budget},
	})).To(Succeed())
	l.reconcile()

	// The part of the agent-sandbox controller: a pod that the Sandbox controls.
	sb := &sandboxv1beta1.Sandbox{}
	Expect(k8sClient.Get(ctx, l.pod, sb)).To(Succeed())
	Expect(k8sClient.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: l.pod.Name, Namespace: l.pod.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sb, sandboxv1beta1.GroupVersion.WithKind("Sandbox"))}},
		Spec: corev1.PodSpec{NodeName: l.node, Containers: []corev1.Container{{Name: agentContainerName, Image: s3StandinImage}}},
	})).To(Succeed())
	pod := l.getPod()
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: agentContainerName, Ready: true,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(l.clock)}}}}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	Expect(l.reconcile().Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
	return l
}

func (l *t184Loop) getPod() *corev1.Pod {
	GinkgoHelper()
	pod := &corev1.Pod{}
	Expect(k8sClient.Get(ctx, l.pod, pod)).To(Succeed())
	return pod
}

// loseNode does what the node lifecycle controller does when the kubelet stops to
// report: the node gets Ready=Unknown and the unreachable taints, and its pods get
// Ready=False. Nobody changes the phase or the containers of the pod.
func (l *t184Loop) loseNode() {
	GinkgoHelper()
	node := &corev1.Node{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: l.node}, node)).To(Succeed())
	node.Spec.Taints = []corev1.Taint{
		{Key: corev1.TaintNodeUnreachable, Effect: corev1.TaintEffectNoSchedule},
		{Key: corev1.TaintNodeUnreachable, Effect: corev1.TaintEffectNoExecute},
	}
	Expect(k8sClient.Update(ctx, node)).To(Succeed())
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown, Reason: "NodeStatusUnknown"}}
	Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
	pod := l.getPod()
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

// reconcile runs one pass, collects its Events and returns the Loop.
func (l *t184Loop) reconcile() *coxv1alpha1.Loop {
	GinkgoHelper()
	res, err := l.r.Reconcile(ctx, reconcile.Request{NamespacedName: l.loop})
	Expect(err).NotTo(HaveOccurred())
	l.again = res.RequeueAfter
	for len(l.rec.Events) > 0 {
		l.events = append(l.events, <-l.rec.Events)
	}
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
	return loop
}

// passAfter moves the clock and reports what a user can see of the Loop then.
func (l *t184Loop) passAfter(d time.Duration) *coxv1alpha1.Loop {
	GinkgoHelper()
	l.clock = l.clock.Add(d)
	l.events = nil
	loop := l.reconcile()
	conds := make([]string, 0, len(loop.Status.Conditions))
	for _, c := range loop.Status.Conditions {
		conds = append(conds, fmt.Sprintf("%s=%s(%s)", c.Type, c.Status, c.Reason))
	}
	pod := &corev1.Pod{}
	podState := "gone"
	if err := k8sClient.Get(ctx, l.pod, pod); err == nil {
		podState = fmt.Sprintf("%s, in deletion: %t", pod.Status.Phase, pod.DeletionTimestamp != nil)
	}
	GinkgoWriter.Printf("T184 +%s phase=%s pod=[%s] next pass=%s\n  conditions: %s\n  events: %q\n",
		d, loop.Status.Phase, podState, l.again, strings.Join(conds, " "), l.events)
	return loop
}

// sandboxNews are the Events that are not about the memory volume, which envtest
// never binds.
func (l *t184Loop) sandboxNews() []string {
	var out []string
	for _, e := range l.events {
		if !strings.HasPrefix(e, "Warning MemoryPVCUnbound ") {
			out = append(out, e)
		}
	}
	return out
}

// T-184: these specs show what the operator does today. They do not say that it is
// right: the product-owner decides that.
var _ = Describe("T-184: the node of a sandbox pod is gone", func() {
	// expectSilence checks that a pass after d shows the user nothing new.
	expectSilence := func(l *t184Loop, d time.Duration) {
		GinkgoHelper()
		loop := l.passAfter(d)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
		Expect(l.sandboxNews()).To(BeEmpty())
		Expect(sandboxFailedCond(loop)).To(BeNil())
		Expect(conditionTruePresent(loop, coxv1alpha1.SandboxNotStartingCondition)).To(BeFalse())
		Expect(conditionTruePresent(loop, coxv1alpha1.StalledCondition)).To(BeFalse())
	}

	It("waits for days without a sign, before and after Kubernetes deletes the pod", func() {
		l := newT184Loop(nil)
		l.passAfter(0)
		l.loseNode()
		expectSilence(l, 5*time.Minute)

		// The pod tolerates the taint for 300 s. Then Kubernetes deletes it, but only
		// the kubelet of the lost node can confirm that.
		Expect(k8sClient.Delete(ctx, l.getPod())).To(Succeed())
		pod := l.getPod()
		Expect(pod.DeletionTimestamp).NotTo(BeNil(), "control: the pod is in deletion")
		Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "control: the pod still says Running")
		for _, d := range []time.Duration{time.Hour, 24 * time.Hour, 7 * 24 * time.Hour} {
			expectSilence(l, d)
		}

		// Control: when a person or Kubernetes removes the pod, the Loop does not fail.
		Expect(k8sClient.Delete(ctx, l.getPod(), client.GracePeriodSeconds(0))).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, l.pod, &corev1.Pod{}))).To(BeTrue(), "control: the pod is gone")
		expectSilence(l, time.Minute)
	})

	It("ends at spec.budget.maxWallClock when the Loop has one", func() {
		l := newT184Loop(&coxv1alpha1.BudgetConfig{MaxWallClock: "1h"})
		l.passAfter(0)
		l.loseNode()
		expectSilence(l, 30*time.Minute)
		loop := l.passAfter(31 * time.Minute)
		Expect(conditionTruePresent(loop, coxv1alpha1.BudgetExceededCondition)).To(BeTrue())
		l.passAfter(time.Minute)
	})
})
