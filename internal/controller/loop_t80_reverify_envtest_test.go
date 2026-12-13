package controller

// T-80 (D84b): a completed rollback moved the Loop to Verifying but cleared the
// verify pin (F77) and nothing wrote it again, so no verify Job was ever
// created. The pin is now recorded on the checkpoint entry at snapshot time
// (status.checkpoints[].verifiedCommit) and re-set from the TRUSTED entry when
// the rollback completes. An entry without one fails closed: the rollback is
// Rejected before anything is stopped or deleted.

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

const (
	// t80OtherPin is the pin of a LATER iteration than the checkpoint: the
	// re-pin must come from the entry, never from what status held.
	t80OtherPin = "0ddba110ddba110ddba110ddba110ddba110dd00"
	// t80Hold is a finalizer that keeps a deleted Job in Terminating (envtest
	// runs no garbage collector).
	t80Hold = "coxswain.test/hold"
)

// t80VerifyJob returns the Loop's current verify Job (nil when absent).
func t80VerifyJob(ctx context.Context, ns, name string) *batchv1.Job {
	job := &batchv1.Job{}
	err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: verifyJobName(d84bGetLoop(ctx, ns, name))}, job)
	if apierrors.IsNotFound(err) {
		return nil
	}
	Expect(err).NotTo(HaveOccurred())
	return job
}

// t80SeedCheckpoint records the iter-0 checkpoint entry a rollback fixture
// needs: since T-80 a rollback with no recorded commit is Rejected.
func t80SeedCheckpoint(ctx context.Context, ns, name string) {
	d84bStatusUpdate(ctx, ns, name, func(l *coxv1alpha1.Loop) {
		l.Status.Checkpoints = []coxv1alpha1.CheckpointStatus{{
			Name: checkpointName(l, 0), Iteration: 0, VerifiedCommit: s5aHeadCommit, At: metav1.Now(),
		}}
	})
}

// t80Setup is d84bSetupRollback plus the namespace cleanup and a status that
// looks like a Loop which has moved on since the checkpoint: another pin, spent
// infra attempts and a counted Job UID.
func t80Setup(ctx context.Context) (string, string, *LoopReconciler) {
	ns, name, r := d84bSetupRollback(ctx)
	DeferCleanup(func() {
		_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	})
	d84bStatusUpdate(ctx, ns, name, func(l *coxv1alpha1.Loop) {
		l.Status.CurrentVerify = &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: t80OtherPin}
		l.Status.Verify = &coxv1alpha1.VerifyStatus{InfraAttempts: 2, InfraJobUID: "old-pin-job-uid"}
	})
	return ns, name, r
}

// t80Reverifying completes the rollback and reconciles until the re-verify Job
// exists.
func t80Reverifying(ctx context.Context) (string, string, *LoopReconciler) {
	ns, name, r := t80Setup(ctx)
	d84bCompleteRollback(r, ns, name)
	d61ReadyDNSForwarder(ctx, ns, name)
	d61ReadyVerifyProxy(r, ns, name)
	b2Reconcile(r, ns, name)
	Expect(t80VerifyJob(ctx, ns, name)).NotTo(BeNil(), "precondition: the re-verify Job exists")
	// envtest runs no garbage collector: remove the pre-rollback Job's pod, as
	// the cluster's GC would.
	_ = k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name + "-verify-pod", Namespace: ns}},
		client.GracePeriodSeconds(0))
	return ns, name, r
}

var _ = Describe("T-80: a completed rollback re-verifies the restored commit", func() {
	ctx := context.Background()

	BeforeEach(func() {
		vsc := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion":     snapshotGV,
			"kind":           volumeSnapshotClassKind,
			"metadata":       map[string]any{"name": "b1-test-vsc"},
			"driver":         b1Driver,
			"deletionPolicy": "Delete",
		}}
		if err := k8sClient.Create(ctx, vsc); err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	})

	It("records the verified commit on the checkpoint entry", func() {
		ns, name, _ := t80Setup(ctx)
		cps := d84bGetLoop(ctx, ns, name).Status.Checkpoints
		Expect(cps).To(HaveLen(1))
		Expect(cps[0].VerifiedCommit).To(Equal(s5aHeadCommit))
	})

	It("re-pins the checkpoint's commit, resets the per-pin counters and creates a fresh verify Job", func() {
		ns, name, r := t80Setup(ctx)
		old := t80VerifyJob(ctx, ns, name)
		Expect(old).NotTo(BeNil(), "precondition: the pre-rollback verify Job")

		d84bCompleteRollback(r, ns, name)
		d61ReadyDNSForwarder(ctx, ns, name)
		d61ReadyVerifyProxy(r, ns, name)
		after := b2Reconcile(r, ns, name)

		Expect(after.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying))
		Expect(after.Status.CurrentVerify).NotTo(BeNil(), "no pin, no verify Job")
		Expect(after.Status.CurrentVerify.VerifiedCommit).To(Equal(s5aHeadCommit))
		job := t80VerifyJob(ctx, ns, name)
		Expect(job).NotTo(BeNil())
		if v := after.Status.Verify; v != nil {
			Expect(v.InfraAttempts).To(BeZero(), "the old pin's infra attempts must not carry over")
			Expect(v.InfraJobUID).To(BeEmpty())
			// The tamper record restarts for the new pin and the new Job.
			Expect(v.TamperExitCode).To(BeNil())
			Expect(v.TamperJobUID).To(BeElementOf("", string(job.UID)))
			Expect(v.CheckOutputs).To(BeEmpty())
		}
		Expect(job.UID).NotTo(Equal(old.UID), "a FRESH Job, not the pre-rollback one")
		Expect(job.Annotations[verifyCommitAnnotation]).To(Equal(s5aHeadCommit))
	})

	It("says the pin was re-set in the Restored Event, and never that no delivery is made", func() {
		Expect(restoredEventMessage("snap", s5aHeadCommit, true)).To(And(
			ContainSubstring("verify pin"), ContainSubstring(s5aHeadCommit),
			Not(ContainSubstring("no delivery"))))
		Expect(restoredEventMessage("snap", "", true)).To(ContainSubstring("no delivery is made"),
			"fork / lost-PVC keep the old text")
	})

	It("takes the normal flow when the re-verify passes", func() {
		ns, name, r := t80Reverifying(ctx)
		s5aVerifyPod(ctx, ns, name, t80VerifyJob(ctx, ns, name).Name, 0)
		after := b2Reconcile(r, ns, name)
		Expect(after.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseSucceeded))
		Expect(after.Status.CurrentVerify.VerifiedCommit).To(Equal(s5aHeadCommit))
		delivering := after.DeepCopy()
		delivering.Spec.Delivery = &coxv1alpha1.DeliveryConfig{Mode: coxv1alpha1.DeliveryModePullRequest}
		requested, why := deliveryRequested(delivering)
		Expect(requested).To(BeTrue(), why)
	})

	It("iterates when the re-verify fails", func() {
		ns, name, r := t80Reverifying(ctx)
		Expect(d84bGetLoop(ctx, ns, name).Status.Iteration).To(Equal(0), "precondition: the restored position")
		s5aVerifyPod(ctx, ns, name, t80VerifyJob(ctx, ns, name).Name, 1)
		after := b2Reconcile(r, ns, name)
		Expect(after.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		// The normal iterate from iteration 0: max(0+1, 2).
		Expect(after.Status.Iteration).To(Equal(2), "iterate from the restored position")
	})

	It("writes no pin and creates no verify Job while the restore is still running", func() {
		ns, name, r := t80Setup(ctx)
		for _, step := range []func(){
			func() {},
			func() { b2DeleteSandboxPod(ctx, ns, name) },
		} {
			step()
			l := b2Reconcile(r, ns, name)
			Expect(b2RestoreCondition(l).Status).To(Equal(metav1.ConditionFalse), "precondition: in progress")
			Expect(l.Status.CurrentVerify.VerifiedCommit).To(Equal(t80OtherPin))
			Expect(t80VerifyJob(ctx, ns, name)).To(BeNil())
		}
	})

	// t80ExpectRejected: the rollback is refused and nothing was destroyed.
	t80ExpectRejected := func(ns, name string, r *LoopReconciler) {
		before := d84bGetLoop(ctx, ns, name)
		var l *coxv1alpha1.Loop
		for range 2 {
			l = b2Reconcile(r, ns, name)
		}
		c := b2RestoreCondition(l)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(coxv1alpha1.RestoreReasonNoVerifiedCommit))
		Expect(l.Status.Phase).To(Equal(before.Status.Phase), "no Verifying-with-no-pin")
		Expect(l.Status.CurrentVerify).To(Equal(before.Status.CurrentVerify))
		pvc, err := b2GetPVC(ctx, ns, name)
		Expect(err).NotTo(HaveOccurred())
		Expect(pvc.DeletionTimestamp).To(BeNil(), "the workspace must not be destroyed")
		Expect(t80VerifyJob(ctx, ns, name)).NotTo(BeNil(), "no workload was stopped")
	}

	DescribeTable("rejects a rollback whose checkpoint gives no trustworthy commit",
		func(spoil func(ns, name string)) {
			ns, name, r := t80Setup(ctx)
			spoil(ns, name)
			t80ExpectRejected(ns, name, r)
		},
		Entry("a legacy entry with no commit", func(ns, name string) {
			d84bStatusUpdate(ctx, ns, name, func(l *coxv1alpha1.Loop) { l.Status.Checkpoints[0].VerifiedCommit = "" })
		}),
		Entry("a commit that is not a 40-hex SHA", func(ns, name string) {
			d84bStatusUpdate(ctx, ns, name, func(l *coxv1alpha1.Loop) { l.Status.Checkpoints[0].VerifiedCommit = "$(id)" })
		}),
		Entry("no entry for the snapshot", func(ns, name string) {
			d84bStatusUpdate(ctx, ns, name, func(l *coxv1alpha1.Loop) { l.Status.Checkpoints = nil })
		}),
		Entry("an untrusted entry (the snapshot is not this Loop's)", func(ns, name string) {
			snap := &unstructured.Unstructured{}
			snap.SetGroupVersionKind(volumeSnapshotGVK)
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: d84bGetLoop(ctx, ns, name).Status.Checkpoints[0].Name}, snap)).To(Succeed())
			snap.SetLabels(map[string]string{loopLabelKey: "someone-else"})
			Expect(k8sClient.Update(ctx, snap)).To(Succeed())
		}),
	)

	It("does not create an empty or restored PVC when the PVC is already gone and the entry is legacy", func() {
		ns, name, r := t80Setup(ctx)
		d84bStatusUpdate(ctx, ns, name, func(l *coxv1alpha1.Loop) { l.Status.Checkpoints[0].VerifiedCommit = "" })
		pvc, err := b2GetPVC(ctx, ns, name)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Delete(ctx, pvc)).To(Succeed())
		b2RemovePVCProtectionFinalizer(ctx, ns, name)

		l := b2Reconcile(r, ns, name)
		Expect(b2RestoreCondition(l).Reason).To(Equal(coxv1alpha1.RestoreReasonNoVerifiedCommit))
		_, err = b2GetPVC(ctx, ns, name)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no PVC: %v", err)
	})

	It("makes no decision on a Terminating verify Job, then creates a fresh one", func() {
		ns, name, r := t80Reverifying(ctx)
		job := t80VerifyJob(ctx, ns, name)
		// The Job's pod passed, but the Job is being deleted: its evidence is
		// stale.
		s5aVerifyPod(ctx, ns, name, job.Name, 0)
		controllerutil.AddFinalizer(job, t80Hold)
		Expect(k8sClient.Update(ctx, job)).To(Succeed())
		// Background: the default for a Job adds an "orphan" finalizer that
		// envtest (no garbage collector) would never remove.
		Expect(k8sClient.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))).To(Succeed())

		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0), "requeue until the Job is gone")
		l := d84bGetLoop(ctx, ns, name)
		Expect(l.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying), "no decision from a Terminating Job")
		Expect(t80VerifyJob(ctx, ns, name).UID).To(Equal(job.UID))

		held := t80VerifyJob(ctx, ns, name)
		controllerutil.RemoveFinalizer(held, t80Hold)
		Expect(k8sClient.Update(ctx, held)).To(Succeed())
		b2Reconcile(r, ns, name)
		fresh := t80VerifyJob(ctx, ns, name)
		Expect(fresh).NotTo(BeNil())
		Expect(fresh.UID).NotTo(Equal(job.UID))
	})

	// The re-verify's iteration maps to the same <loop>-judge-<n> name as a
	// pre-rollback judge Job, so the restore's delete is what stops a verdict on
	// another commit from being reused.
	It("deletes a pre-rollback judge Job when it stops the workloads", func() {
		ns, name, r := t80Setup(ctx)
		judge := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      judgeJobName(d84bGetLoop(ctx, ns, name)),
				Namespace: ns,
				Labels:    judgeJobLabels(name),
			},
			Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers:    []corev1.Container{{Name: "judge", Image: "busybox"}},
			}}},
		}
		Expect(k8sClient.Create(ctx, judge)).To(Succeed())

		b2Reconcile(r, ns, name)

		got := &batchv1.Job{}
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(judge), got)
		// envtest has no garbage collector, so a delete may leave the Job
		// Terminating on a finalizer.
		Expect(apierrors.IsNotFound(err) || (err == nil && got.DeletionTimestamp != nil)).To(BeTrue(),
			"the pre-rollback judge Job must be deleted: %v", err)
	})

	// A rollback can be asked for while the Loop is held for delivery, or after
	// one: neither record may stand for the restored commit's re-verify.
	It("does not open delivery before the re-verify, whatever the old conditions said", func() {
		ns, name, r := t80Setup(ctx)
		l0 := d84bGetLoop(ctx, ns, name)
		l0.Spec.Delivery = &coxv1alpha1.DeliveryConfig{Mode: coxv1alpha1.DeliveryModePullRequest}
		Expect(k8sClient.Update(ctx, l0)).To(Succeed())
		d84bStatusUpdate(ctx, ns, name, func(l *coxv1alpha1.Loop) {
			setCondition(l, string(coxv1alpha1.LoopPhaseVerifying), metav1.ConditionTrue,
				coxv1alpha1.ReasonVerifyingDelivering, "held for delivery")
			setCondition(l, coxv1alpha1.DeliveredCondition, metav1.ConditionTrue,
				coxv1alpha1.ReasonDelivered, "delivered the discarded commit")
			l.Status.Delivery = &coxv1alpha1.DeliverStatus{Commit: t80OtherPin}
		})

		d84bCompleteRollback(r, ns, name)
		after := d84bGetLoop(ctx, ns, name)
		requested, why := deliveryRequested(after)
		Expect(requested).To(BeFalse(), why)
		Expect(apimeta.FindStatusCondition(after.Status.Conditions, coxv1alpha1.DeliveredCondition)).To(BeNil(),
			"the record is for another commit")
	})

	It("keeps the Delivered condition when the restored commit is the delivered one", func() {
		loop := &coxv1alpha1.Loop{}
		setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionTrue, coxv1alpha1.ReasonDelivered, "x")
		loop.Status.Delivery = &coxv1alpha1.DeliverStatus{Commit: s5aHeadCommit}
		resetAfterRollback(loop, 0, s5aHeadCommit)
		Expect(apimeta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.DeliveredCondition)).NotTo(BeNil())
	})

	It("holds the re-verify Job until the egress proxy is Ready", func() {
		ns, name, r := t80Setup(ctx)
		// An external repo, so the verify Job's clone needs the egress proxy.
		l0 := d84bGetLoop(ctx, ns, name)
		l0.Spec.Workspace.Repo = "https://github.com/org/repo.git"
		Expect(k8sClient.Update(ctx, l0)).To(Succeed())
		Expect(r.verifyNeedsProxy(l0)).To(BeTrue(), "precondition")
		d61EgressPod(ctx, ns, name, false)
		d84bCompleteRollback(r, ns, name)
		d61ReadyDNSForwarder(ctx, ns, name)
		l := b2Reconcile(r, ns, name)
		Expect(l.Status.CurrentVerify.VerifiedCommit).To(Equal(s5aHeadCommit))
		Expect(t80VerifyJob(ctx, ns, name)).To(BeNil(), "D61: no Job while the proxy is not Ready")
	})
})
