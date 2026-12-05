package controller

// I284B (review round 1 P1-2): the DNS forwarder readiness GATE.
//
// The gate holds the sandbox (and the verify Job) until the forwarder is
// Ready: the Service has a ClusterIP AND the forwarder pod exists, is owned
// by the Loop, and is Ready (dnsForwarderReadiness — the single fact the
// gates and the condition share). Waiting on the ClusterIP alone would route
// the resolver through kube-proxy DNAT at query time while the pod is absent
// or restarting.
//
// The DNSForwarderNotReady condition is written ONLY by ensureDNSForwarder
// (the single write site): the gates hold on the fact and never write the
// condition. The round-1 defect was the flap — ensureDNSForwarder set True,
// the sandbox gate cleared it, and the second ensureDNSForwarder call (inside
// ensureProxyAndPolicies) set it True again, so the False->True transition
// check re-fired a Warning Event on EVERY reconcile; the event-drain helpers
// filtered the event out and hid it. These specs assert the fix directly:
// the hold, the single event, and the stability (no re-surface after Ready).

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("I284b: the forwarder readiness gate (owned + Ready pod)", func() {
	var ctx context.Context
	var r *LoopReconciler
	var recorder *record.FakeRecorder

	const (
		i284bGateRepo   = "http://gitea.samples.svc:3000/samples/gocli.git"
		i284bGateModel  = "test-model"
		i284bGateEndpt  = "fake-model:8000"
		i284bGateRunner = "docker.io/library/golang:1.26"
		i284bGateSecret = "i284b-gate-creds"
		i284bGateNS     = "i284b-gate-ns"
	)

	buildLoop := func(name, ns string) *coxv1alpha1.Loop {
		return &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal: "i284b gate test",
				Workspace: coxv1alpha1.Workspace{
					Repo: i284bGateRepo,
					Ref:  loopRef,
				},
				Agent: coxv1alpha1.AgentConfig{
					Image:             i284bGateRunner,
					Model:             i284bGateModel,
					EndpointSecretRef: i284bGateSecret,
					ModelEndpoint:     i284bGateEndpt,
				},
			},
		}
	}

	reconcileLoop := func(name, ns string) {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).ToNot(HaveOccurred())
	}

	// dnsNotReadyEvents returns the DNSForwarderNotReady events the recorder
	// has seen (no filter: this spec IS the flap assertion).
	dnsNotReadyEvents := func() []string {
		var out []string
		for {
			select {
			case e := <-recorder.Events:
				if strings.Contains(e, "DNSForwarderNotReady") {
					out = append(out, e)
				}
			default:
				return out
			}
		}
	}

	markForwarderReady := func(loopName, ns string) {
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: dnsForwarderPodName(loopName), Namespace: ns,
		}, pod)).To(Succeed(), "the forwarder pod must exist after a reconcile")
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
			Type:    corev1.PodReady,
			Status:  corev1.ConditionTrue,
			Reason:  "ContainersReady",
			Message: "all containers ready",
		})
		if len(pod.Status.ContainerStatuses) == 0 {
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: dnsForwarderComponent, Ready: true}}
		} else {
			for i := range pod.Status.ContainerStatuses {
				pod.Status.ContainerStatuses[i].Ready = true
			}
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		recorder = record.NewFakeRecorder(64)
		r = &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Enforcer:  &fakeEnforcer{enforcing: true, reason: "Enforcing"},
			Recorder:  recorder,
		}
		_ = k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: i284bGateNS}})
		_ = k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: i284bGateSecret, Namespace: i284bGateNS},
			StringData: map[string]string{
				modelAPIKey:  "key",
				modelBaseURL: "http://" + i284bGateEndpt,
			},
		})
	})

	// i284bGateCondition returns the status of the named Loop condition
	// (and whether it is present); the helper keeps the asserts readable.
	i284bGateCondition := func(name, ns, condType string) (metav1.ConditionStatus, bool) {
		loop := &coxv1alpha1.Loop{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop); err != nil {
			Fail(fmt.Sprintf("read loop %s: %v", name, err))
		}
		for _, c := range loop.Status.Conditions {
			if c.Type == condType {
				return c.Status, true
			}
		}
		return "", false
	}

	It("holds the sandbox until the forwarder pod is owned and Ready, with exactly ONE DNSForwarderNotReady event for the whole hold", func() {
		loop := buildLoop("i284b-gate-a", i284bGateNS)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, "i284b-gate-a", i284bGateNS)

		// First reconcile: the forwarder Service + pod are created; the pod is
		// not Ready (envtest pods never run their readiness probe), so the
		// condition is True and the sandbox is held (not created).
		reconcileLoop("i284b-gate-a", i284bGateNS)

		status, present := i284bGateCondition("i284b-gate-a", i284bGateNS, coxv1alpha1.DNSForwarderNotReadyCondition)
		Expect(present).To(BeTrue(), "the DNSForwarderNotReady condition must be present while the forwarder pod is not Ready")
		Expect(status).To(Equal(metav1.ConditionTrue),
			"the DNSForwarderNotReady condition must be True while the forwarder pod is not Ready")
		Expect(dnsNotReadyEvents()).To(HaveLen(1),
			"the single False->True transition must emit exactly one Warning Event")

		// The sandbox is held: it is not created while the gate holds.
		sbx := &sandboxv1beta1.Sandbox{}
		sbxErr := k8sClient.Get(ctx, types.NamespacedName{Name: "i284b-gate-a-sandbox", Namespace: i284bGateNS}, sbx)
		Expect(apierrors.IsNotFound(sbxErr)).To(BeTrue(),
			"the sandbox must not be created while the forwarder gate holds")

		// Mark the forwarder pod Ready; the next reconcile releases the hold.
		markForwarderReady("i284b-gate-a", i284bGateNS)
		reconcileLoop("i284b-gate-a", i284bGateNS)
		status, present = i284bGateCondition("i284b-gate-a", i284bGateNS, coxv1alpha1.DNSForwarderNotReadyCondition)
		if present {
			Expect(status).To(Equal(metav1.ConditionFalse),
				"the condition must be False once the forwarder is owned + Ready")
		}

		// A third reconcile: no re-surface, no second event (the round-1 flap
		// re-emitted the event on every reconcile).
		reconcileLoop("i284b-gate-a", i284bGateNS)
		Expect(dnsNotReadyEvents()).To(BeEmpty(),
			"no further DNSForwarderNotReady event after the condition cleared (the flap is gone)")
	})

	It("holds on a foreign forwarder pod and does not delete it", func() {
		loop := buildLoop("i284b-gate-b", i284bGateNS)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, "i284b-gate-b", i284bGateNS)

		// A foreign pod occupies the forwarder's name (no owner reference to
		// the Loop): the D35b / EgressProxyConflict pattern — hold, do not
		// delete.
		foreign := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      dnsForwarderPodName("i284b-gate-b"),
				Namespace: i284bGateNS,
				Labels:    map[string]string{"some-other": "controller"},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "foreign", Image: "docker.io/library/busybox:1.36"}},
			},
		}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())

		reconcileLoop("i284b-gate-b", i284bGateNS)

		status, present := i284bGateCondition("i284b-gate-b", i284bGateNS, coxv1alpha1.DNSForwarderNotReadyCondition)
		Expect(present).To(BeTrue(), "the DNSForwarderNotReady condition must be present on a foreign forwarder pod")
		Expect(status).To(Equal(metav1.ConditionTrue),
			"a foreign forwarder pod must hold the Loop (DNSForwarderNotReady=True)")

		got := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: dnsForwarderPodName("i284b-gate-b"), Namespace: i284bGateNS,
		}, got)).To(Succeed(), "the foreign pod must NOT be deleted")
	})
})
