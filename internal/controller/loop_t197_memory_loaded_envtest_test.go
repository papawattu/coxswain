package controller

// T-197 AC4: the MemoryLoaded condition — what the memory volume held at the
// last copy-in, told apart from "we could not read it".
//
// The count channel (product-owner 5dd31c302c, Q2 experiment
// .samples/t197/q2-run.txt): the copy-in init container reports the verified
// lesson count on the pod's termination log ("memory-files: <n>"); the
// kubelet surfaces it as the init container's state.terminated.message. A
// MISSING or unparseable count is Unknown (fail-loud: unverified is never
// zero). A verified 0 splits on the PVC-created marker:
//
//   - marker present  -> False/EmptyNewRepo (this Loop created the volume
//     and it holds nothing — expected, NO Event);
//   - marker absent   -> False/EmptyExistingMemory (suspect, one
//     MemoryStartedEmpty Event per quiet window).
//
// Specs (same-Loop norm: a changed input and a re-reconcile):
//  1. a verified non-zero count -> True/MemoryLoaded;
//  2. a verified zero + the marker -> EmptyNewRepo, no Event;
//  3. a verified zero without the marker -> EmptyExistingMemory + exactly
//     one Event, and the second reconcile does not repeat it (quiet window);
//  4. a copy-in that has not terminated -> no decision (in-progress norm);
//  5. a terminated copy-in with no count -> Unknown (fail-loud);
//  6. a FAILED copy-in -> Unknown, never an "Empty" reason.
//
// A repo-less Loop is NOT specced: the CRD requires spec.workspace.repo to be
// at least 1 char, so a Loop without a repo URL cannot exist to reconcile
// (the surface's empty-PVC-name guard is defensive, not reachable from the
// API).

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// t197MemoryLoadedCondition is the condition type the specs assert on (the
// controller's constant must match; the specs name the string so a rename is
// a spec failure, not a silent pass).
const t197MemoryLoadedCondition = "MemoryLoaded"

var _ = Describe("T-197 MemoryLoaded condition", func() {
	var (
		ctx context.Context
		ns  string
	)

	BeforeEach(func() {
		ctx = context.Background()
		ns = "t197-loaded-" + nowSuffix()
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

	// t197PodWithCopyIn creates the sandbox pod (<loop>-sandbox) whose
	// copy-in init container terminated with the given exit code and
	// termination message, then returns the fake recorder the reconciler
	// emits Events to.
	t197PodWithCopyIn := func(loopName string, exitCode int32, message string, terminated bool) *record.FakeRecorder {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: sandboxName(loopName), Namespace: ns},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "busybox:1.36"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		rec := record.NewFakeRecorder(64)
		if terminated {
			pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
				{Name: memoryCopyInContainerName, State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: exitCode, Message: message},
				}},
			}
		} else {
			pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
				{Name: memoryCopyInContainerName, State: corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"},
				}},
			}
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		return rec
	}

	// t197ReconcileLoaded runs the reconciler once on the Loop with the given
	// recorder (the Event surface needs one).
	t197ReconcileLoaded := func(name string, rec *record.FakeRecorder) {
		r := &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  rec,
		}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred(), "reconcile must not error")
	}

	// t197CountEventsOf drains the recorder and returns the events whose text
	// contains the reason.
	t197CountEventsOf := func(rec *record.FakeRecorder, reason string) int {
		n := 0
		for {
			select {
			case e := <-rec.Events:
				if strings.Contains(e, reason) {
					n++
				}
			default:
				return n
			}
		}
	}

	t197Condition := func(name string) *metav1.Condition {
		fresh := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, fresh)).To(Succeed())
		for i := range fresh.Status.Conditions {
			if fresh.Status.Conditions[i].Type == t197MemoryLoadedCondition {
				return &fresh.Status.Conditions[i]
			}
		}
		return nil
	}

	It("reports MemoryLoaded True when the copy-in pod verified a non-zero count", func() {
		loop := p5aMakeLoop("t197-l1", ns, p5aRepoA)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, loop) }()
		rec := t197PodWithCopyIn("t197-l1", 0, "memory-files: 3", true)
		t197ReconcileLoaded("t197-l1", rec)

		c := t197Condition("t197-l1")
		Expect(c).NotTo(BeNil(), "the MemoryLoaded condition must be written")
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Reason).To(Equal("MemoryLoaded"))
		Expect(c.Message).To(ContainSubstring("3"))
	})

	It("reports EmptyNewRepo without an Event when this Loop created the PVC and the pod verified zero", func() {
		loop := p5aMakeLoop("t197-l2", ns, p5aRepoA)
		// The marker: this Loop's reconcile created the PVC (pre-set here so
		// the surface, which runs before the PVC is created in the same pass,
		// reads it).
		loop.Annotations = map[string]string{t197MemoryPVCCreatedAnnotation: "2026-01-01T00:00:00Z"}
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, loop) }()
		rec := t197PodWithCopyIn("t197-l2", 0, "memory-files: 0", true)
		t197ReconcileLoaded("t197-l2", rec)

		c := t197Condition("t197-l2")
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal("EmptyNewRepo"))
		// A fresh repo has no memory yet: NO Event (product-owner 7220c0c06f).
		Expect(t197CountEventsOf(rec, "MemoryStartedEmpty")).To(Equal(0))
	})

	It("reports EmptyExistingMemory and one MemoryStartedEmpty Event when the PVC existed and the pod verified zero", func() {
		// No marker: the PVC was already there (another Loop, or the API).
		loop := p5aMakeLoop("t197-l3", ns, p5aRepoA)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, loop) }()
		rec := t197PodWithCopyIn("t197-l3", 0, "memory-files: 0", true)
		t197ReconcileLoaded("t197-l3", rec)

		c := t197Condition("t197-l3")
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal("EmptyExistingMemory"))
		Expect(t197CountEventsOf(rec, "MemoryStartedEmpty")).To(Equal(1), "a suspect zero gets exactly one Event")

		// Same-Loop norm: re-reconcile (the quiet window is open) — the Event
		// must NOT repeat.
		t197ReconcileLoaded("t197-l3", rec)
		Expect(t197CountEventsOf(rec, "MemoryStartedEmpty")).To(Equal(0), "the quiet window must mute the repeat Event")
	})

	It("makes no decision while the copy-in has not terminated", func() {
		loop := p5aMakeLoop("t197-l4", ns, p5aRepoA)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, loop) }()
		rec := t197PodWithCopyIn("t197-l4", 0, "", false)
		t197ReconcileLoaded("t197-l4", rec)

		Expect(t197Condition("t197-l4")).To(BeNil(), "an in-progress copy-in must make no decision (I49 norm)")
	})

	It("reports Unknown when the copy-in terminated without a count", func() {
		loop := p5aMakeLoop("t197-l5", ns, p5aRepoA)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, loop) }()
		rec := t197PodWithCopyIn("t197-l5", 0, "", true)
		t197ReconcileLoaded("t197-l5", rec)

		c := t197Condition("t197-l5")
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionUnknown))
		Expect(c.Reason).To(Equal("MemoryCountUnavailable"), "an unverified count is never zero")
	})

	It("reports Unknown when the copy-in failed, never an Empty reason", func() {
		loop := p5aMakeLoop("t197-l6", ns, p5aRepoA)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, loop) }()
		rec := t197PodWithCopyIn("t197-l6", 1, "read error", true)
		t197ReconcileLoaded("t197-l6", rec)

		c := t197Condition("t197-l6")
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionUnknown))
		Expect(c.Reason).NotTo(ContainSubstring("Empty"), "a failed read must never read as 'the memory is empty'")
	})
})
