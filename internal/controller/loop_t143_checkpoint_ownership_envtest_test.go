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

import (
	"context"
	"errors"
	"strings"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// t143SwapClient replaces one VolumeSnapshot at the last moment before the
// operator's delete of it reaches the apiserver: the object the operator
// checked is gone, and another object has its name.
type t143SwapClient struct {
	client.Client
	name   string    // the snapshot to replace, once
	newUID types.UID // the UID of the replacement; empty until the swap
}

func (c *t143SwapClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if isSnapshot(obj) && obj.GetName() == c.name && c.newUID == "" {
		old := t143Snapshot(obj.GetNamespace(), c.name)
		Expect(c.Client.Delete(ctx, old)).To(Succeed())
		repl := &unstructured.Unstructured{Object: map[string]any{
			unstructuredAPI:  snapshotGV,
			unstructuredKind: volumeSnapshotKind,
			"metadata":       map[string]any{"name": c.name, "namespace": obj.GetNamespace()},
			"spec":           map[string]any{"source": map[string]any{"persistentVolumeClaimName": "someone-elses-pvc"}},
		}}
		Expect(c.Create(ctx, repl)).To(Succeed())
		Expect(repl.GetUID()).NotTo(Equal(old.GetUID()))
		c.newUID = repl.GetUID()
	}
	return c.Client.Delete(ctx, obj, opts...)
}

// t143Snapshot reads a VolumeSnapshot that must exist.
func t143Snapshot(ns, name string) *unstructured.Unstructured {
	snap := &unstructured.Unstructured{}
	snap.SetGroupVersionKind(volumeSnapshotGVK)
	ExpectWithOffset(1, k8sClient.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, snap)).To(Succeed(),
		"the VolumeSnapshot %s must exist", name)
	return snap
}

func t143CheckpointNames(loop *coxv1alpha1.Loop) []string {
	names := make([]string, 0, len(loop.Status.Checkpoints))
	for _, cp := range loop.Status.Checkpoints {
		names = append(names, cp.Name)
	}
	return names
}

var _ = Describe("T-143: checkpoint cleanup deletes only the snapshot it checked (I123)", func() {
	ctx := context.Background()

	newLoop := func(name string) string {
		ns := "t143-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})
		b1CreateVSC()
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       b1LoopSpec(),
		})).To(Succeed())
		return ns
	}

	It("the retention cleanup leaves a snapshot that was replaced after the check, keeps the entry and tries again", func() {
		const name = "t143ret"
		ns := newLoop(name)
		r := b1NewReconciler(true, false)
		rec := record.NewFakeRecorder(64)
		r.Recorder = rec
		s5aDriveToVerifyingWithReconciler(r, ns, name)

		By("seeding iter-1, which the retention cleans up once iter-0 is taken")
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		at := metav1.Now()
		loop.Status.Checkpoints = []coxv1alpha1.CheckpointStatus{
			{Iteration: 1, Name: checkpointName(loop, 1), At: at},
			{Iteration: 5, Name: checkpointName(loop, 5), At: at, Milestone: true},
			{Iteration: 6, Name: checkpointName(loop, 6), At: at, Milestone: true},
		}
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		b1CreateLoopSnapshots(ctx, loop)
		iter1 := checkpointName(loop, 1)
		swap := &t143SwapClient{Client: k8sClient, name: iter1}
		r.Client = swap

		s5aVerifyPod(ctx, ns, name, verifyJobName(loop), 0)
		fresh := b1Reconcile(r, ns, name)

		Expect(swap.newUID).NotTo(BeEmpty(), "the cleanup tried to delete iter-1")
		Expect(t143Snapshot(ns, iter1).GetUID()).To(Equal(swap.newUID), "the new snapshot survives")
		Expect(t143CheckpointNames(fresh)).To(ContainElement(iter1), "the entry stays, so the cleanup can try again")
		_ = drainEvents(rec)

		By("reconciling the same Loop again: the cleanup looks at the snapshot again and finds it is not the Loop's")
		fresh = b1Reconcile(r, ns, name)
		Expect(t143CheckpointNames(fresh)).To(Equal([]string{
			checkpointName(loop, 5), checkpointName(loop, 6), checkpointName(loop, 0)}))
		Expect(t143Snapshot(ns, iter1).GetUID()).To(Equal(swap.newUID), "the new snapshot still survives")
		Expect(drainEvents(rec)).To(ContainElement(And(
			ContainSubstring("CheckpointEntryUntrusted"), ContainSubstring(iter1))))
	})

	It("the finalizer leaves a snapshot that was replaced after the check, deletes the others and lets the Loop go", func() {
		const name = "t143fin"
		ns := newLoop(name)
		r := b1NewReconciler(true, false)
		rec := record.NewFakeRecorder(64)
		r.Recorder = rec
		loop := b1Reconcile(r, ns, name)
		Expect(loop.Finalizers).To(ContainElement(loopCheckpointFinalizer))
		for _, it := range []int{1, 2} {
			Expect(k8sClient.Create(ctx, b1MakeSnapshotObj(name, ns, it))).To(Succeed())
		}
		iter1 := checkpointName(loop, 1)
		swap := &t143SwapClient{Client: k8sClient, name: iter1}
		r.Client = swap

		Expect(k8sClient.Delete(ctx, loop)).To(Succeed())
		key := types.NamespacedName{Name: name, Namespace: ns}
		By("keeping the finalizer in the pass with the UID conflict")
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0), "the cleanup tries again")
		Expect(swap.newUID).NotTo(BeEmpty(), "the finalizer tried to delete iter-1")
		Expect(b2ReconcileGet(ns, name).Finalizers).To(ContainElement(loopCheckpointFinalizer))
		Expect(t143Snapshot(ns, iter1).GetUID()).To(Equal(swap.newUID), "the new snapshot survives")
		Expect(b1SnapshotExists(ctx, ns, checkpointName(loop, 2))).To(BeFalse(), "the Loop's own snapshot is deleted")

		By("finishing in the next pass, which no longer lists the new snapshot")
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &coxv1alpha1.Loop{}))).To(BeTrue(),
			"the finalizer must not block on another owner's snapshot")
		Expect(t143Snapshot(ns, iter1).GetUID()).To(Equal(swap.newUID), "the new snapshot still survives")
		Expect(drainEvents(rec)).NotTo(ContainElement(ContainSubstring("CheckpointGCFailed")),
			"a replaced snapshot is not a failed cleanup")
	})
})

var _ = Describe("T-143: without the VolumeSnapshot CRD a reconcile drops no status entry (I123)", func() {
	It("keeps every entry, also those the retention would clean up", func() {
		ctx := context.Background()
		const name = "t143nocrd"
		ns := "t143-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: b1LoopSpec()})).To(Succeed())
		r := b1NewReconciler(false, true)
		s5aDriveToVerifyingWithReconciler(r, ns, name)

		loop := b2ReconcileGet(ns, name)
		for _, it := range []int{1, 2, 3, 4, 5} {
			loop.Status.Checkpoints = append(loop.Status.Checkpoints, coxv1alpha1.CheckpointStatus{
				Iteration: it, Name: checkpointName(loop, it), At: metav1.Now()})
		}
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		want := t143CheckpointNames(loop)
		Expect(keepCheckpoints(loop.Status.Checkpoints)).To(HaveLen(3), "the retention would clean up two of them")

		s5aVerifyPod(ctx, ns, name, verifyJobName(loop), 0)
		for range 2 {
			fresh := b1Reconcile(r, ns, name)
			Expect(fresh.Status.Verify).NotTo(BeNil(), "the pass reached the checkpoint step")
			Expect(t143CheckpointNames(fresh)).To(Equal(want))
			Expect(b1CheckpointCondition(fresh).Reason).To(Equal(CheckpointReasonCRDMissing))
		}
	})
})

var _ = Describe("T-143: a fork uses only a checkpoint that Coxswain took (I123)", func() {
	const srcName, forkName = "t143src", "t143fork"
	ctx := context.Background()

	// newFork creates a snapshot with the name of the source's checkpoint and the
	// given labels, and a fork of it. There is no source Loop: a fork does not
	// need one (decision 1).
	newFork := func(labels map[string]string, ready bool) (ns, snapName string) {
		ns = "t143-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})
		b1CreateVSC()
		snap := b1MakeSnapshotObj(srcName, ns, 2)
		snap.SetLabels(labels)
		snapName = snap.GetName()
		Expect(k8sClient.Create(ctx, snap)).To(Succeed())
		if ready {
			b2MakeSnapshotReady(ctx, ns, snapName)
		}
		spec := b2LoopSpec()
		spec.ForkOf = &coxv1alpha1.ForkOf{Loop: srcName, Iteration: 2}
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: forkName, Namespace: ns}, Spec: spec})).To(Succeed())
		b2EnsureSandbox(ns, forkName)
		return ns, snapName
	}
	// deleteFork deletes the fork and reconciles until it is gone.
	deleteFork := func(r *LoopReconciler, ns string) {
		GinkgoHelper()
		Expect(k8sClient.Delete(ctx, b2ReconcileGet(ns, forkName))).To(Succeed())
		Eventually(func(g Gomega) {
			b2ReconcileToleratingGone(r, ns, forkName)
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: forkName, Namespace: ns}, &coxv1alpha1.Loop{}))).To(BeTrue())
		}, "10s", "50ms").Should(Succeed())
	}

	DescribeTable("refuses another snapshot with the checkpoint's name and leaves it unchanged",
		func(labels map[string]string, ready bool) {
			ns, snapName := newFork(labels, ready)
			before := t143Snapshot(ns, snapName)
			r, rec := b2NewReconcilerWithRecorder()

			var events []string
			for pass := range 2 {
				fork := b2Reconcile(r, ns, forkName)
				cond := b2RestoreCondition(fork)
				Expect(cond).NotTo(BeNil())
				Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				Expect(cond.Reason).To(Equal(coxv1alpha1.RestoreReasonSourceUntrusted))
				Expect(cond.Message).To(And(ContainSubstring(snapName), ContainSubstring("Loop "+srcName)))
				_, err := b2GetPVC(ctx, ns, forkName)
				Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no workspace volume in pass %d", pass)
				for _, e := range drainEvents(rec) {
					if strings.Contains(e, "Restore=") {
						events = append(events, e)
					}
				}
			}
			Expect(events).To(HaveLen(1), "one Event, and none for the second pass")
			Expect(events[0]).To(And(HavePrefix("Warning"), ContainSubstring(coxv1alpha1.RestoreReasonSourceUntrusted)))

			deleteFork(r, ns)
			after := t143Snapshot(ns, snapName)
			Expect(after.GetLabels()).To(Equal(before.GetLabels()))
			Expect(after.GetResourceVersion()).To(Equal(before.GetResourceVersion()), "nothing wrote to the snapshot")
		},
		Entry("no Loop label", nil, true),
		Entry("the label of another Loop", map[string]string{loopLabelKey: "someone-else"}, true),
		Entry("no Loop label, and not ready", nil, false),
		Entry("the label of another Loop, and not ready", map[string]string{loopLabelKey: "someone-else"}, false),
	)

	It("restores from the source's checkpoint when the source Loop no longer exists", func() {
		ns, snapName := newFork(map[string]string{loopLabelKey: srcName}, true)
		r, _ := b2NewReconcilerWithRecorder()
		fork := b2Reconcile(r, ns, forkName)
		Expect(b2RestoreCondition(fork).Reason).To(Equal(coxv1alpha1.RestoreReasonRestored))
		pvc, err := b2GetPVC(ctx, ns, forkName)
		Expect(err).NotTo(HaveOccurred())
		Expect(pvc.Spec.DataSource).NotTo(BeNil())
		Expect(pvc.Spec.DataSource.Name).To(Equal(snapName))
	})

	It("removes only its own fork-of label, when it completes and when it is deleted", func() {
		ns, snapName := newFork(map[string]string{loopLabelKey: srcName}, true)
		r, _ := b2NewReconcilerWithRecorder()
		b2Reconcile(r, ns, forkName)
		snap := t143Snapshot(ns, snapName)
		Expect(snap.GetLabels()).To(HaveKeyWithValue(forkSnapshotLabelKey, forkName))

		By("another fork taking over the label")
		labels := snap.GetLabels()
		labels[forkSnapshotLabelKey] = "other-fork"
		snap.SetLabels(labels)
		Expect(k8sClient.Update(ctx, snap)).To(Succeed())

		fork := b2Reconcile(r, ns, forkName)
		Expect(b2RestoreCondition(fork).Reason).To(Equal(coxv1alpha1.RestoreReasonRestored), "this fork is complete")
		Expect(t143Snapshot(ns, snapName).GetLabels()).To(HaveKeyWithValue(forkSnapshotLabelKey, "other-fork"))

		deleteFork(r, ns)
		Expect(t143Snapshot(ns, snapName).GetLabels()).To(HaveKeyWithValue(forkSnapshotLabelKey, "other-fork"))
	})
})

var _ = Describe("T-143: a failed read of a checkpoint snapshot is logged and decides nothing (I123, I49)", func() {
	const (
		ns, name = "t143-read-ns", "t143read"
		readErr  = "injected snapshot read failure"
	)

	// newCase returns a Loop with four recorded checkpoints, a reconciler whose
	// VolumeSnapshot reads all fail, a context that records the log, and the log.
	newCase := func() (context.Context, *LoopReconciler, *coxv1alpha1.Loop, *[]string) {
		msgs := &[]string{}
		ctx := logf.IntoContext(context.Background(), logr.New(&f48hLogSink{msgs: msgs}))
		c := fake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if isSnapshot(obj) {
					return apierrors.NewInternalError(errors.New(readErr))
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
		loop := &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
		for _, it := range []int{1, 2, 3, 4} {
			loop.Status.Checkpoints = append(loop.Status.Checkpoints, coxv1alpha1.CheckpointStatus{
				Iteration: it, Name: checkpointName(loop, it), At: metav1.Now(), VerifiedCommit: strings.Repeat("a", 40)})
		}
		return ctx, &LoopReconciler{CNIProber: testCNIProber(), Client: c, Scheme: k8sClient.Scheme(), apiReader: c}, loop, msgs
	}
	expectLogged := func(msgs *[]string, snapshot string) {
		GinkgoHelper()
		Expect(*msgs).To(ContainElement(And(
			ContainSubstring("snapshot "+snapshot), ContainSubstring("loop "+name), ContainSubstring("err="), ContainSubstring(readErr))))
	}

	It("in the retention cleanup", func() {
		ctx, r, loop, msgs := newCase()
		_, requeue := r.applyCheckpointRetention(ctx, loop)
		Expect(requeue).To(BeTrue())
		Expect(loop.Status.Checkpoints).To(HaveLen(4), "no entry is dropped")
		expectLogged(msgs, checkpointName(loop, 1))
	})

	It("before a checkpoint is taken", func() {
		ctx, r, loop, msgs := newCase()
		kept, dropped, suppress, unknown := r.checkpointEntriesForCreate(ctx, loop, 4)
		Expect(unknown).To(BeTrue())
		Expect(dropped || suppress).To(BeFalse())
		Expect(kept).To(HaveLen(4))
		expectLogged(msgs, checkpointName(loop, 4))
	})

	It("when the workspace volume is lost", func() {
		ctx, r, loop, msgs := newCase()
		Expect(r.b2LostPVCTarget(ctx, loop)).To(BeNil())
		expectLogged(msgs, checkpointName(loop, 4))
	})

	It("before a rollback", func() {
		ctx, r, loop, msgs := newCase()
		commit, refusal, unknown := r.rollbackPin(ctx, loop, &b2RestoreTarget{
			loopName: name, iteration: 2, snapshot: checkpointName(loop, 2), kind: b2KindRollback})
		Expect(unknown).To(BeTrue())
		Expect(commit + refusal).To(BeEmpty())
		expectLogged(msgs, checkpointName(loop, 2))
	})

	It("when a fork looks for its source", func() {
		ctx, r, loop, msgs := newCase()
		loop.Status.Checkpoints = nil
		loop.Spec.ForkOf = &coxv1alpha1.ForkOf{Loop: "t143src", Iteration: 3}
		changed, requeue, hold, err := r.b2ApplyRestoreStep(ctx, loop)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(BeFalse())
		Expect(requeue && hold).To(BeTrue())
		Expect(loop.Status.Conditions).To(BeEmpty(), "a failed read is no decision")
		expectLogged(msgs, "checkpoint-t143src-iter-3")
	})
})
