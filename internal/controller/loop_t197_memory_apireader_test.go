package controller

// T-197 (kind run 5, .samples/t197/kind-run-20270102-123442.txt): the
// MemoryLoaded condition never appeared in-cluster even though the copy-in
// init container terminated exit 0 with "memory-files: 5" and the Loop's
// phases advanced inside the pod's lifetime (so reconciles demonstrably ran
// while the copy-in was decidable).
//
// Root cause (verified in code): the manager's Pod cache is scoped to the
// five operator proxy components (cmd/main.go:472, policy.ProxyComponent-
// Selector). The sandbox pod is not a proxy — it is owned by the Sandbox CR
// (sigs.k8s.io/agent-sandbox@v1.0.4 controllers/sandbox_controller.go:1391)
// — so it is never in the cache. The hook read the pod with r.Get
// (loop_t197_memory_loaded.go), which the manager's client serves from that
// scoped cache: a cache miss is NotFound, so the hook silently returned with
// NO decision, on every reconcile, for the life of the pod. This is the same
// failure class the I284B/D146(a) comment at internal/policy/effective.go
// documents ("absent, the cached Get misses"), and the I45 note there
// (effective.go:302-307) pins the cache as proxies-only: the agent component
// is deliberately EXCLUDED. Widening the cache would break that decision;
// the fix is the reconciler's non-cached reader (r.apiReader, wired by
// SetupWithManager's fallback at loop_controller.go:7217 and already used
// for this class of read at loop_controller.go:3869,
// internal/controller/loop_clone_job.go:125,
// internal/controller/loop_dns_forwarder.go:284).
//
// These specs are the RED for that read path: the sandbox pod exists ONLY in
// the non-cached reader — the cluster client (which in production stands in
// for the scoped cache) does not have it. A hook that reads through the
// cached client sees NotFound and decides nothing; a hook that reads through
// the non-cached reader decides. The end-to-end proof is kind run 6.

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// t197ApiReaderPod builds the production ownership shape of the sandbox pod:
// its controller owner is the Sandbox CR (agents.x-k8s.io/v1beta1, Kind
// Sandbox), never the Loop, and the copy-in init container has terminated
// with a count.
func t197ApiReaderPod(name, ns string) *corev1.Pod {
	isController := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "agents.x-k8s.io/v1beta1",
				Kind:       "Sandbox",
				Name:       name,
				UID:        types.UID("t197-apireader-sandbox"),
				Controller: &isController,
			}},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "busybox:1.36"}}},
		Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
			{Name: memoryCopyInContainerName, State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: "memory-files: 7"},
			}},
		}},
	}
}

var _ = Describe("T-197 MemoryLoaded reads the sandbox pod through the non-cached reader", func() {
	var (
		ctx context.Context
		ns  string
	)

	BeforeEach(func() {
		ctx = context.Background()
		ns = "t197-ar-" + nowSuffix()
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

	It("decides MemoryLoaded from a pod only the non-cached reader can see", func() {
		// The production shape: the sandbox pod is NOT in the scoped Pod
		// cache, so the cluster client does not have it. It exists only in
		// the non-cached reader (the fake client below stands in for
		// mgr.GetAPIReader()).
		loop := p5aMakeLoop("t197-ar1", ns, p5aRepoA)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, loop) }()

		pod := t197ApiReaderPod(sandboxName("t197-ar1"), ns)
		// The non-cached reader must also hold the Loop itself: the
		// baseCommit clobber guard (loop_clone_job.go) re-reads the Loop
		// through apiReader.
		apiReader := fake.NewClientBuilder().
			WithScheme(k8sClient.Scheme()).
			WithObjects(pod.DeepCopy(), loop.DeepCopy()).
			Build()

		rec := record.NewFakeRecorder(16)
		r := &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  rec,
			apiReader: apiReader,
		}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "t197-ar1"}})
		Expect(err).NotTo(HaveOccurred(), "reconcile must not error")

		fresh := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "t197-ar1"}, fresh)).To(Succeed())
		var c *metav1.Condition
		for i := range fresh.Status.Conditions {
			if fresh.Status.Conditions[i].Type == t197MemoryLoadedCondition {
				c = &fresh.Status.Conditions[i]
			}
		}
		Expect(c).NotTo(BeNil(), "the MemoryLoaded condition must be written from the non-cached reader "+
			"when the scoped Pod cache does not hold the sandbox pod")
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Reason).To(Equal("MemoryLoaded"))
		Expect(c.Message).To(ContainSubstring("7"))
	})

	It("makes no decision when neither reader can see the pod", func() {
		// Guard against fabricating a verdict: no pod anywhere means the
		// hook has nothing to decide from and must write no condition.
		loop := p5aMakeLoop("t197-ar2", ns, p5aRepoA)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, loop) }()

		apiReader := fake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(loop.DeepCopy()).Build()
		rec := record.NewFakeRecorder(16)
		r := &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  rec,
			apiReader: apiReader,
		}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "t197-ar2"}})
		Expect(err).NotTo(HaveOccurred(), "reconcile must not error")

		fresh := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "t197-ar2"}, fresh)).To(Succeed())
		for i := range fresh.Status.Conditions {
			Expect(fresh.Status.Conditions[i].Type).NotTo(Equal(t197MemoryLoadedCondition),
				"an absent sandbox pod must not produce a MemoryLoaded decision")
		}
	})
})
