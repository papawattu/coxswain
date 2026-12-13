package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// T-79: a finished Job is deleted by its TTL after 24h. The operator sees that
// as NotFound, so a step that only looks at the Job would run finished work
// again; and the re-entry paths (redeliver, rollback) must still work on a
// finished Loop whose Jobs and helper pods are gone.
var _ = Describe("T-79: a finished Job deleted by its TTL", func() {
	ctx := context.Background()

	t79Ns := func(prefix string) string {
		ns := prefix + "-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})
		return ns
	}
	exists := func(ns, name string, obj client.Object) bool {
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, obj)
		if apierrors.IsNotFound(err) {
			return false
		}
		Expect(err).NotTo(HaveOccurred())
		return true
	}
	// expire removes a finished Job the way the TTL controller does (envtest
	// runs none).
	expire := func(ns, name string) {
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
		Expect(k8sClient.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))).To(Succeed())
		Expect(exists(ns, name, &batchv1.Job{})).To(BeFalse(), "precondition: the Job is gone")
	}
	get := func(ns, name string) *coxv1alpha1.Loop {
		l := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, l)).To(Succeed())
		return l
	}
	memReason := func(l *coxv1alpha1.Loop) string {
		c := meta.FindStatusCondition(l.Status.Conditions, memoryWriterConditionType)
		if c == nil {
			return ""
		}
		return c.Reason
	}

	DescribeTable("the memory write is not run again once its outcome is recorded",
		func(phase corev1.PodPhase, reason string) {
			ns := t79Ns("t79-mem")
			const name = "t79-mem"
			r := s6SucceededLessonsAvailable(name, ns)
			job := p5bGetMemoryJob(ns, name)
			p5bFabricateJobPod(ns, job, phase)
			s6Reconcile(r, ns, name)
			Expect(memReason(get(ns, name))).To(Equal(reason), "precondition: the outcome is recorded")

			expire(ns, job.Name)
			s6Reconcile(r, ns, name)
			s6Reconcile(r, ns, name)

			Expect(exists(ns, job.Name, &batchv1.Job{})).To(BeFalse(), "the memory-writer Job must not be recreated")
			Expect(memReason(get(ns, name))).To(Equal(reason), "the recorded outcome stands")
		},
		Entry("written", corev1.PodSucceeded, memoryWrittenReason),
		Entry("failed", corev1.PodFailed, memoryWriteFailedReason),
	)

	// The guard is "an outcome is recorded", whatever the reason (architect
	// ruling on T-79): after the teardown the writer has no helpers to dial.
	DescribeTable("no memory-writer Job is created while any outcome is recorded",
		func(reason string) {
			ns := t79Ns("t79-memr")
			const name = "t79-memr"
			r := s6SucceededLessonsAvailable(name, ns)
			job := p5bGetMemoryJob(ns, name)
			expire(ns, job.Name)
			loop := get(ns, name)
			setCondition(loop, memoryWriterConditionType, metav1.ConditionFalse, reason, "recorded earlier")
			Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())

			s6Reconcile(r, ns, name)

			Expect(exists(ns, job.Name, &batchv1.Job{})).To(BeFalse())
		},
		Entry("skipped", memoryWriteSkippedReason),
		Entry("withheld", lessonsWithheldReason),
	)

	// A just-deleted stale Job can still be served by the cache: its pod must
	// not be read while the Job there is stamped for another commit.
	It("does not read a deliver pod while the Job is stamped for another commit", func() {
		ns := t79Ns("t79-readback")
		const name = "t79-readback"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		s6GetJob(ns, name)
		loop := get(ns, name)
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: s6ValidTermination(loop)},
		})

		loop.Status.CurrentVerify.VerifiedCommit = s6OtherCommit
		changed, err := r.deliverReadbackChanged(ctx, loop)

		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(BeFalse(), "the old pin's pod records nothing for the new pin")
	})

	// failedDelivery drives a Loop to a terminal, quiescent Succeeded with a
	// FAILED delivery: no helper pods, no deliver Job after the TTL.
	failedDelivery := func(ns, name string) *LoopReconciler {
		r := s6Succeeded(name, ns, "https://github.com/papawattu/coxswain.git")
		s6ReadyEgressProxy(r, ns, name)
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		job.Status.Failed = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		for range 3 {
			s6Reconcile(r, ns, name)
		}
		Expect(terminalQuiescent(get(ns, name))).To(BeTrue(), "precondition: the Loop is finished and quiet")
		Expect(exists(ns, egressProxyPodName(name), &corev1.Pod{})).To(BeFalse(), "precondition: the helpers are torn down")
		expire(ns, deliverJobName(name))
		return r
	}

	It("does not retry a failed delivery on its own", func() {
		ns := t79Ns("t79-deliver")
		const name = "t79-deliver"
		r := failedDelivery(ns, name)

		s6Reconcile(r, ns, name)
		loop := s6Reconcile(r, ns, name)

		s6RequireNoJob(ns, name)
		_, status, reason := s6Cond(loop)
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryFailed))
	})

	// A DeliveryFailed belongs to the commit it failed for: it must not
	// suppress the delivery of the commit verified after a rollback.
	It("delivers the new commit after a rollback of a failed delivery", func() {
		ns := t79Ns("t79-newpin")
		const name = "t79-newpin"
		const newCommit = "2222222222222222222222222222222222222222"
		r := failedDelivery(ns, name)

		loop := get(ns, name)
		resetAfterRollback(loop, 0)
		loop.Status.Phase = coxv1alpha1.LoopPhaseSucceeded
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseSucceeded
		loop.Status.CurrentVerify = &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: newCommit}
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		s6Reconcile(r, ns, name)
		s6ReadyEgressProxy(r, ns, name)
		s6Reconcile(r, ns, name)

		Expect(s6GetJob(ns, name).Annotations).To(HaveKeyWithValue(verifyCommitAnnotation, newCommit))
	})

	It("recreates the egress proxy and runs a deliver Job on the redeliver annotation", func() {
		ns := t79Ns("t79-redeliver")
		const name = "t79-redeliver"
		r := failedDelivery(ns, name)

		loop := get(ns, name)
		loop.Annotations = map[string]string{redeliverAnnotation: "1"}
		Expect(k8sClient.Update(ctx, loop)).To(Succeed())
		s6ReadyEgressProxy(r, ns, name)
		s6Reconcile(r, ns, name)

		Expect(exists(ns, egressProxyPodName(name), &corev1.Pod{})).To(BeTrue())
		Expect(s6GetJob(ns, name).Annotations).To(HaveKeyWithValue(verifyCommitAnnotation, s6HeadCommit))
	})

	// No assertion on the verify Job: a rollback clears the verify pin
	// (loop_restore.go, clearVerifyPinAtRestore) and nothing pins it again at
	// Verifying, so no verify Job is created, with or without a TTL.
	It("recreates the helpers on a rollback (spec.restoreFrom)", func() {
		ns := t79Ns("t79-rollback")
		const name = "t79-rollback"
		vsc := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": snapshotGV, "kind": volumeSnapshotClassKind,
			"metadata": map[string]any{"name": "b1-test-vsc"}, "driver": b1Driver, "deletionPolicy": "Delete",
		}}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, vsc))).To(Succeed())
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       b2LoopSpec(),
		})).To(Succeed())
		r, _ := b2NewReconcilerWithRecorder()
		b2EnsureSandbox(ns, name)
		b2EnsureSandboxPod(ns, name)
		b1DriveToSucceeded(ctx, r, ns, name)
		b2MakeSnapshotReady(ctx, ns, checkpointName(&coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}, 0))
		for range 2 {
			b2Reconcile(r, ns, name)
		}
		Expect(terminalQuiescent(get(ns, name))).To(BeTrue(), "precondition: the Loop is finished and quiet")
		Expect(exists(ns, dnsForwarderPodName(name), &corev1.Pod{})).To(BeFalse(), "precondition: the helpers are torn down")
		expire(ns, name+"-verify-1")

		loop := get(ns, name)
		loop.Spec.RestoreFrom = "iter-0"
		Expect(k8sClient.Update(ctx, loop)).To(Succeed())
		d84bCompleteRollback(r, ns, name)
		for range 3 {
			loop = b2Reconcile(r, ns, name)
		}

		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying))
		Expect(exists(ns, dnsForwarderPodName(name), &corev1.Pod{})).To(BeTrue(), "the helpers are recreated")
	})

	It("keeps the helpers of a Paused Loop", func() {
		ns := t79Ns("t79-paused")
		const name = "t79-paused"
		r, _ := b2NewReconcilerWithRecorder()
		b2EnsureSandbox(ns, name)
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       b2LoopSpec(),
		})).To(Succeed())
		b2Reconcile(r, ns, name)
		loop := get(ns, name)
		loop.Spec.Suspend = true
		Expect(k8sClient.Update(ctx, loop)).To(Succeed())
		for range 3 {
			loop = b2Reconcile(r, ns, name)
		}

		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePaused))
		Expect(exists(ns, dnsForwarderPodName(name), &corev1.Pod{})).To(BeTrue())
	})

	// A clone that failed for good is the one case that runs again by itself:
	// nothing has run on the workspace yet, and deleting the Job is the
	// documented way to retry it (docs/OPERATOR.md, "Component logs").
	It("creates the clone Job again after a failed one expires", func() {
		ns := t79Ns("t79-clone")
		const name = "t79-clone"
		r, _ := b2NewReconcilerWithRecorder()
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      loopGoal,
				Workspace: coxv1alpha1.Workspace{Repo: inClusterRepoURL},
				Verify:    coxv1alpha1.VerifyConfig{AcceptanceChecks: []string{loopCheckCmd}},
			},
		})).To(Succeed())
		b2Reconcile(r, ns, name)
		b2Reconcile(r, ns, name)
		Expect(exists(ns, cloneJobName(name), &batchv1.Job{})).To(BeTrue(), "precondition: the clone Job exists")

		expire(ns, cloneJobName(name))
		b2Reconcile(r, ns, name)

		Expect(exists(ns, cloneJobName(name), &batchv1.Job{})).To(BeTrue())
	})

	// The retry runs through the same I72 gate as the first attempt: no clone
	// Job until the egress proxy it fetches through is Ready.
	It("holds the clone retry until the egress proxy is Ready", func() {
		ns := t79Ns("t79-clonegate")
		const name = "t79-clonegate"
		r, _ := b2NewReconcilerWithRecorder()
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      loopGoal,
				Workspace: coxv1alpha1.Workspace{Repo: "https://github.com/papawattu/coxswain.git"},
				Verify:    coxv1alpha1.VerifyConfig{AcceptanceChecks: []string{loopCheckCmd}},
			},
		})).To(Succeed())
		s6ReadyEgressProxy(r, ns, name)
		b2Reconcile(r, ns, name)
		expire(ns, cloneJobName(name))
		proxy := &corev1.Pod{}
		Expect(exists(ns, egressProxyPodName(name), proxy)).To(BeTrue())
		proxy.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
		Expect(k8sClient.Status().Update(ctx, proxy)).To(Succeed())

		b2Reconcile(r, ns, name)
		Expect(exists(ns, cloneJobName(name), &batchv1.Job{})).To(BeFalse(), "held while the proxy is not Ready")

		s6ReadyEgressProxy(r, ns, name)
		b2Reconcile(r, ns, name)
		Expect(exists(ns, cloneJobName(name), &batchv1.Job{})).To(BeTrue())
	})
})
