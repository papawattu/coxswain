package controller

// T-197 AC8 (kind runs 3 and 4, .samples/t197/kind-run-20261231-163459.txt
// and kind-run-20270101-130326.txt): the MemoryLoaded condition never
// appeared in-cluster although the copy-in init terminated exit 0 on a
// Running pod. Root cause (verified in code): the sandbox pod is owned by
// the Sandbox CR (sigs.k8s.io/agent-sandbox@v1.0.4
// controllers/sandbox_controller.go:1391), NOT by the Loop, so the Loop
// controller's Owns(&corev1.Pod{}) never maps a sandbox-pod event to a Loop.
// The copy-in termination — the only moment the memory count is observable —
// therefore never enqueues a Loop reconcile, and once the pod is deleted the
// count is gone with no durable fallback.
//
// The fix maps sandbox pods to their Loop by the sandboxName convention so
// the pod's own events enqueue the Loop. These specs are the RED for that
// mapping; the end-to-end proof is kind run 5.

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// TestSandboxPodToLoopMapping is the RED for the name-convention watch
// mapping: a sandbox pod (<loop>-sandbox) must enqueue exactly its Loop; any
// other pod must enqueue nothing. It does not need the API server: the
// handler enqueues on the name convention alone and the reconcile decides
// whether the Loop exists.
func TestSandboxPodToLoopMapping(t *testing.T) {
	r := &LoopReconciler{}
	cases := []struct {
		name string
		obj  client.Object
		want []reconcile.Request
	}{
		{
			name: "a sandbox pod maps to its Loop",
			obj: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "t197-w-sandbox", Namespace: "t197-ns",
			}},
			want: []reconcile.Request{{NamespacedName: types.NamespacedName{
				Namespace: "t197-ns", Name: "t197-w",
			}}},
		},
		{
			name: "a pod without the -sandbox suffix maps to nothing",
			obj: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "t197-w-proxy", Namespace: "t197-ns",
			}},
			want: nil,
		},
		{
			name: "a non-pod object maps to nothing",
			obj: &corev1.Service{ObjectMeta: metav1.ObjectMeta{
				Name: "t197-w-sandbox", Namespace: "t197-ns",
			}},
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := r.sandboxPodToLoop(context.Background(), tc.obj)
			if len(got) != len(tc.want) {
				t.Fatalf("sandboxPodToLoop(%s) = %v, want %v", tc.obj.GetName(), got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("sandboxPodToLoop(%s) = %v, want %v", tc.obj.GetName(), got, tc.want)
				}
			}
		})
	}
}

// The production-graph guard: the hook's decision path must work when the
// sandbox pod is owned by the Sandbox CR (the production shape that
// Owns(&corev1.Pod{}) cannot map), not by the Loop. This spec passes before
// and after the fix — the fix is the watch mapping above; this guards the
// decision path against the object graph kind actually runs.
var _ = Describe("T-197 MemoryLoaded on the production object graph", func() {
	var (
		ctx context.Context
		ns  string
	)

	BeforeEach(func() {
		ctx = context.Background()
		ns = "t197-graph-" + nowSuffix()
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

	It("decides MemoryLoaded for a sandbox pod owned by the Sandbox CR, not the Loop", func() {
		loop := p5aMakeLoop("t197-g1", ns, p5aRepoA)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, loop) }()

		// The production ownership shape: the pod's controller owner is the
		// Sandbox CR (agents.x-k8s.io/v1beta1, Kind Sandbox), never the Loop.
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      sandboxName("t197-g1"),
				Namespace: ns,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "agents.x-k8s.io/v1beta1",
					Kind:       "Sandbox",
					Name:       sandboxName("t197-g1"),
					UID:        types.UID("t197-guard-sandbox"),
					Controller: boolPtr(true),
				}},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "busybox:1.36"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
			{Name: memoryCopyInContainerName, State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: "memory-files: 7"},
			}},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		rec := record.NewFakeRecorder(16)
		r := &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  rec,
		}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "t197-g1"}})
		Expect(err).NotTo(HaveOccurred(), "reconcile must not error")

		fresh := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "t197-g1"}, fresh)).To(Succeed())
		var c *metav1.Condition
		for i := range fresh.Status.Conditions {
			if fresh.Status.Conditions[i].Type == t197MemoryLoadedCondition {
				c = &fresh.Status.Conditions[i]
			}
		}
		Expect(c).NotTo(BeNil(), "the MemoryLoaded condition must be written for a Sandbox-CR-owned pod")
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Reason).To(Equal("MemoryLoaded"))
		Expect(c.Message).To(ContainSubstring("7"))
	})
})

func boolPtr(b bool) *bool { return &b }
