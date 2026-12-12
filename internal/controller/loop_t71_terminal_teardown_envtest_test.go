// Copyright 2026.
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

	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/cni"
)

// T-71: a finished Loop must not be reconciled forever and must not keep its
// proxy pods. Seen live: every terminal Loop re-reconciled every ~3s (the
// still-running model proxy kept answering the usage read, so applyBudget
// re-stamped status.budget.lastUsageReadAt and every pass wrote the Loop
// status, which the Loop watch re-enqueued) and kept its -proxy, -egress-proxy
// and -dns pods Running for days.
var _ = Describe("T-71: a terminal Loop is torn down and goes quiet", func() {
	ctx := context.Background()

	podExists := func(ns, name string) bool {
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &corev1.Pod{})
		if apierrors.IsNotFound(err) {
			return false
		}
		Expect(err).NotTo(HaveOccurred())
		return true
	}

	setup := func(ns, name string) (*LoopReconciler, *coxv1alpha1.Loop) {
		rec := record.NewFakeRecorder(64)
		r := &LoopReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient,
			AllowUnenforced: true, Recorder: rec, CNIProber: cni.NewFakeProber()}
		r.CNIProber.(*cni.FakeProber).SetResult(cni.CNIProbeResult{Reason: cni.ReasonCNIEnforced})
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})
		loop := &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      "T-71 terminal teardown",
				Workspace: testWorkspace(),
				Agent: coxv1alpha1.AgentConfig{
					Image:             runnerImage,
					Model:             testModel,
					EndpointSecretRef: f84ModelSecret,
					ModelEndpoint:     "model.example.com:443",
				},
			},
		}
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		return r, loop
	}
	reconcileOnce := func(r *LoopReconciler, ns string) reconcile.Result {
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "t71loop"}})
		Expect(err).NotTo(HaveOccurred())
		return res
	}

	DescribeTable("a Failed or Succeeded Loop loses its proxy, egress-proxy and DNS pods, and stays quiet",
		func(phase coxv1alpha1.LoopPhase) {
			ns := "t71-" + nowSuffix()
			name := "t71loop"
			r, loop := setup(ns, name)

			By("an in-progress Loop still gets its model proxy and DNS forwarder pods (control)")
			reconcileOnce(r, ns)
			Expect(podExists(ns, proxyPodName(name))).To(BeTrue(), "in-progress phases are still ensured")
			Expect(podExists(ns, dnsForwarderPodName(name))).To(BeTrue(), "in-progress phases are still ensured")

			By("an egress proxy pod the Loop controls exists too")
			egress := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: egressProxyPodName(name)},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "x"}}}}
			got := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, got)).To(Succeed())
			Expect(controllerutil.SetControllerReference(got, egress, k8sClient.Scheme())).To(Succeed())
			Expect(k8sClient.Create(ctx, egress)).To(Succeed())

			By("the Loop reaches " + string(phase))
			got.Status.Phase = phase
			got.Status.DesiredPhase = phase
			Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())
			_ = loop

			By("the first terminal pass records the post-terminal outcome (MemoryWriteDone); the next is quiescent")
			reconcileOnce(r, ns)
			res := reconcileOnce(r, ns)
			Expect(res.RequeueAfter).To(BeZero(), "a quiescent terminal Loop gets no timer requeue")
			Expect(podExists(ns, proxyPodName(name))).To(BeFalse(), "model proxy pod deleted")
			Expect(podExists(ns, egressProxyPodName(name))).To(BeFalse(), "egress proxy pod deleted")
			Expect(podExists(ns, dnsForwarderPodName(name))).To(BeFalse(), "DNS forwarder pod deleted")
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: workspacePVCName(name)}, &corev1.PersistentVolumeClaim{})).
				NotTo(HaveOccurred(), "the workspace PVC stays for inspection")

			By("further passes recreate nothing, write nothing and requeue nothing")
			before := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, before)).To(Succeed())
			for range 3 {
				Expect(reconcileOnce(r, ns).RequeueAfter).To(BeZero())
			}
			after := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, after)).To(Succeed())
			Expect(after.ResourceVersion).To(Equal(before.ResourceVersion),
				"a quiet terminal pass must not write the Loop (a write re-enqueues it: the ~3s loop)")
			Expect(podExists(ns, proxyPodName(name))).To(BeFalse())
			Expect(podExists(ns, dnsForwarderPodName(name))).To(BeFalse())
		},
		Entry("Failed", coxv1alpha1.LoopPhaseFailed),
		Entry("Succeeded", coxv1alpha1.LoopPhaseSucceeded),
	)
})

// terminalQuiescent gates the teardown: post-terminal work (delivery, a
// redeliver, the memory-writer outcome) still needs the proxies.
var _ = Describe("T-71: terminalQuiescent", func() {
	mk := func(phase coxv1alpha1.LoopPhase, mem bool) *coxv1alpha1.Loop {
		l := &coxv1alpha1.Loop{}
		l.Status.Phase = phase
		if mem {
			setCondition(l, memoryWriterConditionType, metav1.ConditionTrue, memoryWriteSkippedReason, "x")
		}
		return l
	}
	It("is true for a terminal Loop with its memory outcome recorded", func() {
		Expect(terminalQuiescent(mk(coxv1alpha1.LoopPhaseFailed, true))).To(BeTrue())
		Expect(terminalQuiescent(mk(coxv1alpha1.LoopPhaseSucceeded, true))).To(BeTrue())
	})
	It("is false for non-terminal phases", func() {
		Expect(terminalQuiescent(mk(coxv1alpha1.LoopPhaseImplementing, true))).To(BeFalse())
		Expect(terminalQuiescent(mk(coxv1alpha1.LoopPhasePaused, true))).To(BeFalse())
	})
	It("is false until the memory-writer outcome is recorded", func() {
		Expect(terminalQuiescent(mk(coxv1alpha1.LoopPhaseSucceeded, false))).To(BeFalse())
	})
	It("is false while a delivery is pending (the deliver Job needs the egress proxy)", func() {
		l := mk(coxv1alpha1.LoopPhaseSucceeded, true)
		l.Spec.Delivery = &coxv1alpha1.DeliveryConfig{Mode: coxv1alpha1.DeliveryModePullRequest}
		l.Spec.Workspace.Repo = "https://github.com/o/r"
		l.Status.CurrentVerify = &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: "abc"}
		Expect(terminalQuiescent(l)).To(BeFalse())
		l.Status.Delivery = &coxv1alpha1.DeliverStatus{Commit: "abc"}
		Expect(terminalQuiescent(l)).To(BeTrue(), "a recorded delivery settles it")
	})
	It("is false while a redeliver is requested", func() {
		l := mk(coxv1alpha1.LoopPhaseSucceeded, true)
		l.Annotations = map[string]string{redeliverAnnotation: "true"}
		Expect(terminalQuiescent(l)).To(BeFalse())
	})
})

// The self-trigger: a successful usage read re-stamped lastUsageReadAt on every
// pass, so a finished Loop whose proxy still answered rewrote its own status.
var _ = Describe("T-71: noteUsageReadOK on a terminal Loop", func() {
	r := &LoopReconciler{}
	t0 := metav1.NewTime(time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC))
	t1 := metav1.NewTime(t0.Add(time.Minute))
	stamped := func(phase coxv1alpha1.LoopPhase) *coxv1alpha1.Loop {
		l := &coxv1alpha1.Loop{}
		l.Status.Phase = phase
		l.Status.Budget = &coxv1alpha1.BudgetStatus{LastUsageReadAt: &t0}
		return l
	}
	It("keeps an existing stamp on a terminal Loop (no status churn)", func() {
		for _, ph := range []coxv1alpha1.LoopPhase{coxv1alpha1.LoopPhaseFailed, coxv1alpha1.LoopPhaseSucceeded} {
			l := stamped(ph)
			r.noteUsageReadOK(l, t1)
			Expect(l.Status.Budget.LastUsageReadAt.Time).To(Equal(t0.Time))
		}
	})
	It("still stamps the first read of a terminal Loop", func() {
		l := &coxv1alpha1.Loop{}
		l.Status.Phase = coxv1alpha1.LoopPhaseFailed
		r.noteUsageReadOK(l, t1)
		Expect(l.Status.Budget.LastUsageReadAt.Time).To(Equal(t1.Time))
	})
	It("refreshes the stamp on a running Loop (the freshness signal the budget hold reads)", func() {
		l := stamped(coxv1alpha1.LoopPhaseImplementing)
		r.noteUsageReadOK(l, t1)
		Expect(l.Status.Budget.LastUsageReadAt.Time).To(Equal(t1.Time))
	})
})

// Seen on kind-coxswain after the first T-71 rollout: two finished Loops kept
// their pods because a validateStep hold (an AgentPolicy that no longer
// validates; a Loop with no model endpoint) returns before the budget step that
// tears them down, and the hold requeued them every 10s.
var _ = Describe("T-71: a terminal Loop held by a validation gate is still torn down and goes quiet", func() {
	ctx := context.Background()

	DescribeTable("the hold neither keeps the pods nor requeues on a timer",
		func(mutate func(r *LoopReconciler, l *coxv1alpha1.Loop)) {
			ns := "t71h-" + nowSuffix()
			name := "t71held"
			r := &LoopReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient,
				AllowUnenforced: true, Recorder: record.NewFakeRecorder(64), CNIProber: cni.NewFakeProber()}
			r.CNIProber.(*cni.FakeProber).SetResult(cni.CNIProbeResult{Reason: cni.ReasonCNIEnforced})
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
			DeferCleanup(func() {
				_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
			})
			loop := &coxv1alpha1.Loop{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
				Spec: coxv1alpha1.LoopSpec{
					Goal:      "T-71 held terminal teardown",
					Workspace: testWorkspace(),
					Agent: coxv1alpha1.AgentConfig{
						Image:             runnerImage,
						Model:             testModel,
						EndpointSecretRef: f84ModelSecret,
						ModelEndpoint:     "model.example.com:443",
					},
				},
			}
			mutate(r, loop)
			Expect(k8sClient.Create(ctx, loop)).To(Succeed())

			By("the finished Loop still owns its proxy, egress-proxy and DNS pods")
			for _, pn := range []string{proxyPodName(name), egressProxyPodName(name), dnsForwarderPodName(name)} {
				p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: pn},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "x"}}}}
				Expect(controllerutil.SetControllerReference(loop, p, k8sClient.Scheme())).To(Succeed())
				Expect(k8sClient.Create(ctx, p)).To(Succeed())
			}
			loop.Status.Phase = coxv1alpha1.LoopPhaseFailed
			loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseFailed
			setCondition(loop, memoryWriterConditionType, metav1.ConditionTrue, memoryWriteSkippedReason, "x")
			Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())

			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeZero(), "a held, quiescent terminal Loop gets no timer requeue")
			for _, pn := range []string{proxyPodName(name), egressProxyPodName(name), dnsForwarderPodName(name)} {
				err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: pn}, &corev1.Pod{})
				Expect(apierrors.IsNotFound(err)).To(BeTrue(), "pod %s must be deleted, got err=%v", pn, err)
			}
		},
		Entry("an AgentPolicy that does not validate (PolicyValid=False)", func(_ *LoopReconciler, l *coxv1alpha1.Loop) {
			l.Spec.PolicyRefs = []string{"t71-missing-policy"}
		}),
		Entry("no model endpoint (ModelConfigValid=False)", func(r *LoopReconciler, l *coxv1alpha1.Loop) {
			r.RunnerImage = runnerImage
			l.Spec.Agent.EndpointSecretRef = ""
			l.Spec.Agent.ModelEndpoint = ""
		}),
	)
})
