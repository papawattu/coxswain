package controller

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// T-190: the operator removes a redeliver annotation that it cannot act on.
// Before T-190 only a log line said so, and the user waited for a delivery
// that never came. Now one Warning Event gives the reason.
var _ = Describe("T-190: an ignored redeliver annotation gives one Event with the reason", func() {
	ctx := context.Background()

	newNS := func(prefix string) string {
		ns := prefix + "-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		return ns
	}
	requestRedeliver := func(ns, name string) {
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		if loop.Annotations == nil {
			loop.Annotations = map[string]string{}
		}
		loop.Annotations[redeliverAnnotation] = "true"
		Expect(k8sClient.Update(ctx, loop)).To(Succeed())
	}
	ignoredEvents := func(rec *record.FakeRecorder) []string {
		var out []string
		for _, e := range drainEvents(rec) {
			if strings.Contains(e, redeliverIgnoredEventReason) {
				out = append(out, e)
			}
		}
		return out
	}

	It("for a Loop that is already delivered", func() {
		ns, name := newNS("t190-dlv"), "redel"
		r := s6Succeeded(name, ns, "")
		rec := record.NewFakeRecorder(100)
		r.Recorder = rec
		loop := s6Reconcile(r, ns, name)
		uid := s6GetJob(ns, name).UID
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: s6ValidTermination(loop)},
		})
		loop = s6Reconcile(r, ns, name)
		Expect(loop.Status.Delivery).NotTo(BeNil(), "the operator must record the delivery first")
		Expect(ignoredEvents(rec)).To(BeEmpty(), "no Event without the annotation")

		requestRedeliver(ns, name)
		loop = s6Reconcile(r, ns, name)
		Expect(loop.Annotations).NotTo(HaveKey(redeliverAnnotation))
		events := ignoredEvents(rec)
		Expect(events).To(HaveLen(1))
		Expect(events[0]).To(HavePrefix(corev1.EventTypeWarning))
		Expect(events[0]).To(ContainSubstring("already delivered"))
		Expect(events[0]).To(ContainSubstring("new Loop with the same name"))
		Expect(s6GetJob(ns, name).UID).To(Equal(uid), "the deliver Job must stay the same")

		s6Reconcile(r, ns, name)
		Expect(ignoredEvents(rec)).To(BeEmpty(), "a second reconcile must give no second Event")
	})

	It("for a Loop that is Failed (T-188, row 13)", func() {
		ns, name := newNS("t190-fail"), "redel"
		spec := s5aLoopSpec()
		spec.Loop.MaxIterations = 1
		spec.Delivery = &coxv1alpha1.DeliveryConfig{Mode: coxv1alpha1.DeliveryModePullRequest}
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: spec,
		})).To(Succeed())
		r := s5aDriveToVerifying(ns, name)
		rec := record.NewFakeRecorder(100)
		r.Recorder = rec
		s5aVerifyPod(ctx, ns, name, name+"-verify-1", 1)
		loop := s5aReconcile(r, ns, name)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed), "the operator itself must fail the Loop")

		requestRedeliver(ns, name)
		loop = s5aReconcile(r, ns, name)
		Expect(loop.Annotations).NotTo(HaveKey(redeliverAnnotation))
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
		events := ignoredEvents(rec)
		Expect(events).To(HaveLen(1))
		Expect(events[0]).To(ContainSubstring("the Loop is Failed"))
		jobs := &batchv1.JobList{}
		Expect(k8sClient.List(ctx, jobs)).To(Succeed())
		for i := range jobs.Items {
			if jobs.Items[i].Namespace == ns {
				Expect(jobs.Items[i].Name).NotTo(Equal(deliverJobName(name)), "no deliver Job may start")
			}
		}

		s5aReconcile(r, ns, name)
		Expect(ignoredEvents(rec)).To(BeEmpty(), "a second reconcile must give no second Event")
	})

	It("but not for a failed delivery, where the operator acts on it", func() {
		ns, name := newNS("t190-act"), "redel"
		r := s6Succeeded(name, ns, "")
		rec := record.NewFakeRecorder(100)
		r.Recorder = rec
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		job.Status.Failed = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		loop := s6Reconcile(r, ns, name)
		_, _, reason := s6Cond(loop)
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryFailed))

		requestRedeliver(ns, name)
		loop = s6Reconcile(r, ns, name)
		Expect(loop.Annotations).NotTo(HaveKey(redeliverAnnotation))
		Expect(ignoredEvents(rec)).To(BeEmpty())
	})
})
