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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

const t155Fork = "t155fork"

// t155PatchClient counts the patches of VolumeSnapshots, and fails them while
// fail is set.
type t155PatchClient struct {
	client.Client
	fail    bool
	patches int
}

func (c *t155PatchClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if isSnapshot(obj) {
		c.patches++
		if c.fail {
			return errors.New("injected snapshot patch failure")
		}
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

var _ = Describe("T-155: a waiting fork protects its checkpoint", func() {
	ctx := context.Background()

	// newWaitingFork creates a fork of the source's iter-1, whose snapshot is not
	// ready yet, and reconciles the fork once.
	newWaitingFork := func(r *LoopReconciler, src *coxv1alpha1.Loop, checkpoints coxv1alpha1.CheckpointPolicy) (snapName string) {
		GinkgoHelper()
		spec := b2LoopSpec()
		spec.Checkpoints = checkpoints
		spec.ForkOf = &coxv1alpha1.ForkOf{Loop: src.Name, Iteration: 1}
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: t155Fork, Namespace: src.Namespace}, Spec: spec})).To(Succeed())
		b2EnsureSandbox(src.Namespace, t155Fork)
		fork := b2Reconcile(r, src.Namespace, t155Fork)
		Expect(b2RestoreCondition(fork).Reason).To(Equal(coxv1alpha1.RestoreReasonSourceNotReady), "the fork waits")
		return checkpointName(src, 1)
	}
	forkLabel := func(ns, snapName string) string {
		GinkgoHelper()
		return t143Snapshot(ns, snapName).GetLabels()[forkSnapshotLabelKey]
	}
	// deleteLoop deletes a Loop and reconciles until it is gone.
	deleteLoop := func(r *LoopReconciler, ns, name string) {
		GinkgoHelper()
		Expect(k8sClient.Delete(ctx, b2ReconcileGet(ns, name))).To(Succeed())
		Eventually(func(g Gomega) {
			b2ReconcileToleratingGone(r, ns, name)
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, &coxv1alpha1.Loop{}))).To(BeTrue())
		}, "10s", "50ms").Should(Succeed())
	}

	DescribeTable("no cleanup of the source Loop deletes the snapshot, and the fork restores from it",
		func(name string, cleanup func(r *LoopReconciler, src *coxv1alpha1.Loop)) {
			srcR, src := t148NewCase(name)
			ns := src.Namespace
			r, _ := b2NewReconcilerWithRecorder()
			snapName := newWaitingFork(r, src, "")
			uid := t143Snapshot(ns, snapName).GetUID()

			cleanup(srcR, src)
			Expect(b1SnapshotExists(ctx, ns, checkpointName(src, 2))).To(BeFalse(), "the cleanup ran: it deleted iter-2")
			Expect(t143Snapshot(ns, snapName).GetUID()).To(Equal(uid), "the fork's snapshot stays")

			By("restoring once the snapshot is ready")
			b2MakeSnapshotReady(ctx, ns, snapName)
			fork := b2Reconcile(r, ns, t155Fork)
			Expect(b2RestoreCondition(fork).Reason).To(Equal(coxv1alpha1.RestoreReasonRestored))
			pvc, err := b2GetPVC(ctx, ns, t155Fork)
			Expect(err).NotTo(HaveOccurred())
			Expect(pvc.Spec.DataSource.Name).To(Equal(snapName))

			By("removing the label in the next pass")
			b2Reconcile(r, ns, t155Fork)
			Expect(t143Snapshot(ns, snapName).GetLabels()).NotTo(HaveKey(forkSnapshotLabelKey))
		},
		Entry("the retention cleanup", "t155ret", func(r *LoopReconciler, src *coxv1alpha1.Loop) {
			fresh := b1Reconcile(r, src.Namespace, src.Name)
			Expect(t143CheckpointNames(fresh)).To(ContainElement(checkpointName(src, 1)), "the entry stays")
		}),
		Entry("the deletion of the source Loop", "t155del", func(r *LoopReconciler, src *coxv1alpha1.Loop) {
			b1Reconcile(r, src.Namespace, src.Name) // adds the finalizer if it is not there yet
			deleteLoop(r, src.Namespace, src.Name)
		}),
	)

	It("writes the label once, in the first pass", func() {
		_, src := t148NewCase("t155once")
		c := &t155PatchClient{Client: k8sClient}
		r, _ := b2NewReconcilerWithRecorder()
		r.Client = c
		snapName := newWaitingFork(r, src, "")
		Expect(forkLabel(src.Namespace, snapName)).To(Equal(t155Fork))
		Expect(c.patches).To(Equal(1))
		version := t143Snapshot(src.Namespace, snapName).GetResourceVersion()

		b2Reconcile(r, src.Namespace, t155Fork)
		Expect(c.patches).To(Equal(1), "the second waiting pass writes nothing")
		Expect(t143Snapshot(src.Namespace, snapName).GetResourceVersion()).To(Equal(version))
	})

	It("warns when the label cannot be written, keeps waiting, and tries again", func() {
		_, src := t148NewCase("t155warn")
		c := &t155PatchClient{Client: k8sClient, fail: true}
		r, rec := b2NewReconcilerWithRecorder()
		r.Client = c
		snapName := newWaitingFork(r, src, "") // it expects that the fork waits
		Expect(drainEvents(rec)).To(ContainElement(And(
			HavePrefix("Warning"), ContainSubstring("ForkRetentionLabelFailed"), ContainSubstring(snapName))))
		Expect(forkLabel(src.Namespace, snapName)).To(BeEmpty())

		c.fail = false
		b2Reconcile(r, src.Namespace, t155Fork)
		Expect(forkLabel(src.Namespace, snapName)).To(Equal(t155Fork))
	})

	// The fork gives up while it waits. Its own label goes away, the label of
	// another fork stays.
	giveUp := map[string]func(ns string){
		"is deleted": func(ns string) {
			r, _ := b2NewReconcilerWithRecorder()
			deleteLoop(r, ns, t155Fork)
		},
		"reaches a terminal phase": func(ns string) {
			// spec.checkpoints is Required and the volume's driver has no
			// snapshot class, so the pass that sets the label also fails the Loop.
			Expect(b2ReconcileGet(ns, t155Fork).Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
			r, _ := b2NewReconcilerWithRecorder()
			for range 2 { // the second pass must not set the label again
				fork := b2Reconcile(r, ns, t155Fork)
				Expect(fork.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
			}
		},
	}
	DescribeTable("a waiting fork that gives up removes only its own label",
		func(name, how, other string) {
			_, src := t148NewCase(name)
			r, _ := b2NewReconcilerWithRecorder()
			var mode coxv1alpha1.CheckpointPolicy
			if how == "reaches a terminal phase" {
				mode = coxv1alpha1.CheckpointPolicyRequired
				r.workspaceDriverSeam = func(context.Context, *coxv1alpha1.Loop) (string, bool) { return "no-class.csi.example.com", true }
			}
			snapName := newWaitingFork(r, src, mode)
			Expect(forkLabel(src.Namespace, snapName)).To(Equal(t155Fork))
			if other != "" {
				t148SetForkLabel(src.Namespace, snapName, &other)
			}
			giveUp[how](src.Namespace)
			Expect(forkLabel(src.Namespace, snapName)).To(Equal(other))
		},
		Entry("deleted", "t155gone", "is deleted", ""),
		Entry("deleted, another fork has the label", "t155goneo", "is deleted", "other-fork"),
		Entry("terminal phase", "t155term", "reaches a terminal phase", ""),
		Entry("terminal phase, another fork has the label", "t155termo", "reaches a terminal phase", "other-fork"),
	)
})
