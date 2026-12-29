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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// t148SetForkLabel sets the fork-of label on a snapshot, or removes it when
// value is nil. The snapshot keeps its UID and gets a new resourceVersion.
func t148SetForkLabel(ns, name string, value *string) {
	GinkgoHelper()
	snap := t143Snapshot(ns, name)
	labels := snap.GetLabels()
	if value == nil {
		delete(labels, forkSnapshotLabelKey)
	} else {
		labels[forkSnapshotLabelKey] = *value
	}
	snap.SetLabels(labels)
	Expect(k8sClient.Update(context.Background(), snap)).To(Succeed())
}

// t148LabelClient labels one VolumeSnapshot for a fork at the last moment
// before the operator's delete of it reaches the apiserver.
type t148LabelClient struct {
	client.Client
	name  string // the snapshot to label, once
	fired bool
}

func (c *t148LabelClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if isSnapshot(obj) && obj.GetName() == c.name && !c.fired {
		c.fired = true
		fork := "late-fork"
		t148SetForkLabel(obj.GetNamespace(), c.name, &fork)
	}
	return c.Client.Delete(ctx, obj, opts...)
}

// t148NewCase returns a Loop that is about to record its verify at iteration 0.
// Its status lists iter-1 and iter-2 (not milestones), then the milestones
// 3, 5 and 6. The pass that takes iter-0 therefore cleans up iter-1 and iter-2.
func t148NewCase(name string) (*LoopReconciler, *coxv1alpha1.Loop) {
	GinkgoHelper()
	ctx := context.Background()
	ns := "t148-" + nowSuffix()
	Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
	DeferCleanup(func() {
		_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	})
	b1CreateVSC()
	Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       b1LoopSpec(),
	})).To(Succeed())
	r := b1NewReconciler(true, false)
	s5aDriveToVerifyingWithReconciler(r, ns, name)

	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
	for _, it := range []int{1, 2, 3, 5, 6} {
		loop.Status.Checkpoints = append(loop.Status.Checkpoints, coxv1alpha1.CheckpointStatus{
			Iteration: it, Name: checkpointName(loop, it), At: metav1.Now(), Milestone: it >= 3})
	}
	Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
	b1CreateLoopSnapshots(ctx, loop)
	s5aVerifyPod(ctx, ns, name, verifyJobName(loop), 0)
	return r, loop
}

var _ = Describe("T-148: the retention cleanup keeps a checkpoint that a fork still needs", func() {
	ctx := context.Background()

	names := func(loop *coxv1alpha1.Loop, iterations ...int) []string {
		out := make([]string, 0, len(iterations))
		for _, it := range iterations {
			out = append(out, checkpointName(loop, it))
		}
		return out
	}
	// expectReleased removes the label and reconciles: iter-1 is cleaned up.
	expectReleased := func(r *LoopReconciler, loop *coxv1alpha1.Loop) {
		GinkgoHelper()
		iter1 := checkpointName(loop, 1)
		t148SetForkLabel(loop.Namespace, iter1, nil)
		fresh := b1Reconcile(r, loop.Namespace, loop.Name)
		Expect(t143CheckpointNames(fresh)).To(Equal(names(loop, 3, 5, 6, 0)))
		Expect(b1SnapshotExists(ctx, loop.Namespace, iter1)).To(BeFalse(), "the cleanup deletes the snapshot once the label is gone")
		for _, kept := range names(loop, 3, 5, 6, 0) {
			Expect(b1SnapshotExists(ctx, loop.Namespace, kept)).To(BeTrue(), "%s is one of the last three or a milestone", kept)
		}
	}

	DescribeTable("a labelled snapshot and its entry stay until the label is gone",
		func(name, value string) {
			r, loop := t148NewCase(name)
			iter1 := checkpointName(loop, 1)
			t148SetForkLabel(loop.Namespace, iter1, &value)
			uid := t143Snapshot(loop.Namespace, iter1).GetUID()

			fresh := b1Reconcile(r, loop.Namespace, name)
			Expect(t143Snapshot(loop.Namespace, iter1).GetUID()).To(Equal(uid))
			Expect(t143CheckpointNames(fresh)).To(Equal(names(loop, 1, 3, 5, 6, 0)))
			Expect(b1SnapshotExists(ctx, loop.Namespace, checkpointName(loop, 2))).To(BeFalse(),
				"a snapshot without the label is cleaned up as before")

			By("asking for no status write and no requeue while only the label holds the snapshot")
			changed, requeue := r.applyCheckpointRetention(ctx, fresh)
			Expect(changed).To(BeFalse())
			Expect(requeue).To(BeFalse())

			expectReleased(r, loop)
		},
		Entry("the name of a fork", "t148label", "some-fork"),
		Entry("an empty value", "t148empty", ""),
	)

	It("a label that is set between the check and the delete protects the snapshot", func() {
		const name = "t148race"
		r, loop := t148NewCase(name)
		iter1 := checkpointName(loop, 1)
		uid := t143Snapshot(loop.Namespace, iter1).GetUID()
		late := &t148LabelClient{Client: k8sClient, name: iter1}
		r.Client = late

		fresh := b1Reconcile(r, loop.Namespace, name)
		Expect(late.fired).To(BeTrue(), "the cleanup tried to delete iter-1")
		Expect(t143Snapshot(loop.Namespace, iter1).GetUID()).To(Equal(uid), "the snapshot survives")
		Expect(t143CheckpointNames(fresh)).To(Equal(names(loop, 1, 3, 5, 6, 0)), "the entry stays")

		By("deciding again in the next pass, which sees the label")
		fresh = b1Reconcile(r, loop.Namespace, name)
		Expect(t143Snapshot(loop.Namespace, iter1).GetUID()).To(Equal(uid))
		Expect(t143CheckpointNames(fresh)).To(Equal(names(loop, 1, 3, 5, 6, 0)))

		expectReleased(r, loop)
	})
})
