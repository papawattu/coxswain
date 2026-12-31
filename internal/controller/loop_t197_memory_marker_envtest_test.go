package controller

// T-197 AC4: the PVC-created marker. The controller marks the Loop (an
// operator-owned annotation, the quiet-marker pattern) when ITS reconcile
// creates the memory PVC, so a later zero-lesson read can be told apart:
//
//   - "this Loop created the volume and it holds nothing"  -> EmptyNewRepo
//     (expected, no Event);
//   - "the volume was already here and holds nothing"      -> EmptyExistingMemory
//     (suspect, one Event).
//
// The marker is set once (the creation time is never re-stamped) and only by
// the reconcile that created the PVC; a Loop that found the PVC already
// present never carries it. The cross-Loop false positive (another Loop
// created the PVC and wrote no lessons) is ACCEPTED (product-owner, T-197
// design 7220c0c06f): it still means "this repo's memory has been around and
// holds nothing now".
//
// Specs (same-Loop norm: a changed input and a re-reconcile, not just a
// create):
//  1. the reconcile that creates the PVC marks the Loop (RFC3339 time);
//  2. a later reconcile with a changed input does NOT re-stamp the marker;
//  3. a Loop whose PVC already existed is NOT marked.

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// t197MemoryPVCCreatedAnnotation is the marker the specs assert on (the
// controller's constant must match; the specs name the string so a rename is
// a spec failure, not a silent pass).
const t197MemoryPVCCreatedAnnotation = "coxswain.io/memory-pvc-created"

var _ = Describe("T-197 memory PVC-created marker", func() {
	var (
		ctx context.Context
		ns  string
	)

	BeforeEach(func() {
		ctx = context.Background()
		ns = "t197-marker-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		var nsObj corev1.Namespace
		Eventually(func() bool {
			_ = k8sClient.Get(ctx, types.NamespacedName{Name: ns}, &nsObj)
			return nsObj.Status.Phase == corev1.NamespaceActive
		}, 30*time.Second, time.Second).Should(BeTrue(), "the test namespace must be Active before the Loop is created into it")
	})

	AfterEach(func() {
		_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	})

	// t197Reconcile runs the reconciler once on the Loop (the marker is set in
	// the same pass that creates the PVC: ensureLoopArtifacts runs in
	// phaseBootstrap, before any early return).
	t197Reconcile := func(name string) {
		ctrlReconciler := &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
		}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}
		_, err := ctrlReconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred(), "reconcile must not error")
	}

	It("marks the Loop when its reconcile creates the memory PVC", func() {
		loop := p5aMakeLoop("t197-m1", ns, p5aRepoA)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, loop) }()
		t197Reconcile("t197-m1")

		// the PVC exists (the marker's precondition).
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: memkeyPVCName(p5aRepoA)}, pvc)).To(Succeed())

		// the Loop carries the marker, and it parses as an RFC3339 time.
		fresh := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "t197-m1"}, fresh)).To(Succeed())
		v, ok := fresh.Annotations[t197MemoryPVCCreatedAnnotation]
		Expect(ok).To(BeTrue(), "the Loop that created the memory PVC must carry the PVC-created marker")
		_, perr := time.Parse(time.RFC3339, v)
		Expect(perr).NotTo(HaveOccurred(), "the marker must be an RFC3339 time, got %q", v)
	})

	It("does not re-stamp the marker on a later reconcile with a changed input", func() {
		loop := p5aMakeLoop("t197-m2", ns, p5aRepoA)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, loop) }()
		t197Reconcile("t197-m2")

		fresh := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "t197-m2"}, fresh)).To(Succeed())
		first := fresh.Annotations[t197MemoryPVCCreatedAnnotation]
		Expect(first).NotTo(BeEmpty(), "the first reconcile must set the marker")

		// Change an input (the goal) and re-reconcile: the PVC now exists, so
		// the create branch does not run and the marker must keep its time.
		fresh.Spec.Goal = "t197 changed input"
		Expect(k8sClient.Update(ctx, fresh)).To(Succeed())
		t197Reconcile("t197-m2")

		second := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "t197-m2"}, second)).To(Succeed())
		Expect(second.Annotations[t197MemoryPVCCreatedAnnotation]).To(Equal(first), "the marker must keep the creation time (no re-stamp churn)")
	})

	It("does not mark a Loop whose PVC already existed", func() {
		// "Another Loop" (or the API directly) created the PVC first.
		pre := p5aMakeLoop("t197-m3-pre", ns, p5aRepoA)
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: memkeyPVCName(p5aRepoA), Namespace: ns},
			Spec:       memoryPVCSpec(pre).Spec,
		}
		Expect(k8sClient.Create(ctx, pvc)).To(Succeed())

		loop := p5aMakeLoop("t197-m3", ns, p5aRepoA)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, loop) }()
		t197Reconcile("t197-m3")

		fresh := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "t197-m3"}, fresh)).To(Succeed())
		_, ok := fresh.Annotations[t197MemoryPVCCreatedAnnotation]
		Expect(ok).To(BeFalse(), "a Loop that did not create the PVC must not carry the marker (it would read as EmptyNewRepo)")
	})
})
