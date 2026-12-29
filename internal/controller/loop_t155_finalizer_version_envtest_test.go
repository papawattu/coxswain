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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// t155AnnotateClient changes one VolumeSnapshot, without a label, at the last
// moment before the operator's delete of it reaches the apiserver.
type t155AnnotateClient struct {
	client.Client
	name  string
	fired bool
}

func (c *t155AnnotateClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if isSnapshot(obj) && obj.GetName() == c.name && !c.fired {
		c.fired = true
		snap := t143Snapshot(obj.GetNamespace(), c.name)
		snap.SetAnnotations(map[string]string{"example.com/changed": "yes"})
		Expect(k8sClient.Update(ctx, snap)).To(Succeed())
	}
	return c.Client.Delete(ctx, obj, opts...)
}

var _ = Describe("T-155: the finalizer deletes only the snapshot version that it read", func() {
	ctx := context.Background()

	DescribeTable("a snapshot that changes after the list is looked at again",
		func(name string, wrap func(snapName string) (client.Client, *bool), kept bool) {
			r, src := t148NewCase(name)
			ns, iter1 := src.Namespace, checkpointName(src, 1)
			key := types.NamespacedName{Name: name, Namespace: ns}
			Expect(b2ReconcileGet(ns, name).Finalizers).To(ContainElement(loopCheckpointFinalizer))
			var fired *bool
			r.Client, fired = wrap(iter1)

			Expect(k8sClient.Delete(ctx, b2ReconcileGet(ns, name))).To(Succeed())
			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(*fired).To(BeTrue(), "the finalizer tried to delete iter-1")
			Expect(b1SnapshotExists(ctx, ns, iter1)).To(BeTrue(), "the changed snapshot is not deleted in this pass")
			Expect(res.RequeueAfter).To(BeNumerically(">", 0), "the cleanup tries again")
			Expect(b2ReconcileGet(ns, name).Finalizers).To(ContainElement(loopCheckpointFinalizer))

			By("deciding again in the next pass, which finishes the deletion")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &coxv1alpha1.Loop{}))).To(BeTrue())
			Expect(b1SnapshotExists(ctx, ns, iter1)).To(Equal(kept))
			Expect(b1SnapshotExists(ctx, ns, checkpointName(src, 2))).To(BeFalse(), "the others are deleted")
		},
		Entry("a fork's label protects it", "t155late", func(snapName string) (client.Client, *bool) {
			c := &t148LabelClient{Client: k8sClient, name: snapName}
			return c, &c.fired
		}, true),
		Entry("any other change only delays the delete", "t155other", func(snapName string) (client.Client, *bool) {
			c := &t155AnnotateClient{Client: k8sClient, name: snapName}
			return c, &c.fired
		}, false),
	)
})
