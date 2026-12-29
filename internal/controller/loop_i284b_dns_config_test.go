package controller

// I284B (review round 1 P1-1): the sandbox and verify pods' dnsConfig must
// carry the WHOLE ClusterFirst-equivalent config, because dnsPolicy is None
// and the kubelet therefore injects nothing:
//
//   - nameservers: the forwarder Service's ClusterIP (the only DNS route),
//   - searches:    <ns>.svc.cluster.local, svc.cluster.local, cluster.local
//     (the ClusterFirst defaults the kubelet would otherwise inject),
//   - ndots:       1 (the stable absolute-name query sequence).
//
// Without the searches, a short in-cluster name such as the shipped sample's
// repo host gitea.samples.svc has no resolvable suffixed expansion and comes
// back NXDOMAIN (the I284B kind finding: the shipped sample failed DNS
// resolution exactly this way).

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/policy"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

var _ = Describe("I284b: the forwarder-routed dnsConfig (sandbox + verify)", func() {
	var ctx context.Context
	var r *LoopReconciler

	const (
		i284bDNSRepo   = "http://gitea.samples.svc:3000/samples/gocli.git"
		i284bDNSModel  = "test-model"
		i284bDNSEndpt  = "fake-model:8000"
		i284bDNSRunner = "docker.io/library/golang:1.26"
		i284bDNSSecret = "i284b-dns-creds"
	)

	buildLoop := func(name, ns string) *coxv1alpha1.Loop {
		return &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal: "i284b dns config test",
				Workspace: coxv1alpha1.Workspace{
					Repo: i284bDNSRepo,
					Ref:  loopRef,
				},
				Agent: coxv1alpha1.AgentConfig{
					Image:             i284bDNSRunner,
					Model:             i284bDNSModel,
					EndpointSecretRef: i284bDNSSecret,
					ModelEndpoint:     i284bDNSEndpt,
				},
			},
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		r = &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(),
			Enforcer: &fakeEnforcer{enforcing: true, reason: "Enforcing"}}
		_ = k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "i284b-dns-ns"}})
		_ = k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: i284bDNSSecret, Namespace: "i284b-dns-ns"},
			StringData: map[string]string{
				modelAPIKey:  "key",
				modelBaseURL: "http://" + i284bDNSEndpt,
			},
		})
	})

	// markDNSForwarderReady marks the Loop's forwarder pod Ready (envtest pods
	// never run their readiness probe, so the simulation flips the condition
	// + container status the same way the D35 proxy-gate spec does).
	markDNSForwarderReady := func(loopName, ns string) {
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: dnsForwarderPodName(loopName), Namespace: ns,
		}, pod)).To(Succeed(), "the forwarder pod must exist after a reconcile")
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
			Type:   corev1.PodReady,
			Status: corev1.ConditionTrue,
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

	reconcileLoop := func(name, ns string) {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).ToNot(HaveOccurred())
	}

	It("stamps the sandbox dnsConfig with the forwarder nameserver, the ClusterFirst searches and ndots:1", func() {
		ns := "i284b-dns-ns"
		loop := buildLoop("i284b-dns-a", ns)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, "i284b-dns-a", ns)

		// First reconcile: the forwarder Service + pod are created (the
		// sandbox is held until the forwarder is Ready — the pod is not
		// Ready yet in envtest).
		reconcileLoop("i284b-dns-a", ns)
		markDNSForwarderReady("i284b-dns-a", ns)
		// Second reconcile: the gate passes and the sandbox's dnsConfig is
		// stamped from the forwarder Service's ClusterIP.
		reconcileLoop("i284b-dns-a", ns)

		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: dnsForwarderServiceName("i284b-dns-a"), Namespace: ns}, svc)).To(Succeed())
		Expect(svc.Spec.ClusterIP).ToNot(BeEmpty(), "the apiserver assigns the ClusterIP at Service create")

		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "i284b-dns-a-sandbox", Namespace: ns}, sb)).To(Succeed())

		podSpec := sb.Spec.PodTemplate.Spec
		Expect(podSpec.DNSPolicy).To(Equal(corev1.DNSNone),
			"dnsPolicy must be None so the forwarder is the ONLY DNS route")
		Expect(podSpec.DNSConfig).ToNot(BeNil())
		Expect(podSpec.DNSConfig.Nameservers).To(Equal([]string{svc.Spec.ClusterIP}),
			"the only nameserver is the forwarder Service's ClusterIP")
		Expect(podSpec.DNSConfig.Searches).To(Equal(dnsSearchesClusterFirst(ns, policy.DefaultClusterDomain)),
			"the ClusterFirst search domains must be stamped explicitly (dnsPolicy None injects none)")
		Expect(podSpec.DNSConfig.Options).To(ConsistOf([]corev1.PodDNSConfigOption{
			{Name: "ndots", Value: new("1")},
		}), "ndots must be 1")
	})

	It("builds the verify Job's dnsConfig with the same nameserver, searches and ndots:1", func() {
		loop := buildLoop("i284b-dns-b", "i284b-dns-ns")
		// buildVerifyJobSpec reads the current-iteration pin (a pointer field);
		// a zero Loop would panic on nil.CurrentVerify, so set it.
		loop.Status.BaseCommit = "1111111111111111111111111111111111111111"
		loop.Status.CurrentVerify = &coxv1alpha1.CurrentVerifyStatus{
			VerifiedCommit: "2222222222222222222222222222222222222222",
		}
		jobSpec := r.buildVerifyJobSpec(loop, "10.96.200.10")

		podSpec := jobSpec.Template.Spec
		Expect(podSpec.DNSPolicy).To(Equal(corev1.DNSNone))
		Expect(podSpec.DNSConfig).ToNot(BeNil())
		Expect(podSpec.DNSConfig.Nameservers).To(Equal([]string{"10.96.200.10"}))
		Expect(podSpec.DNSConfig.Searches).To(Equal(dnsSearchesClusterFirst("i284b-dns-ns", policy.DefaultClusterDomain)))
		Expect(podSpec.DNSConfig.Options).To(ConsistOf([]corev1.PodDNSConfigOption{
			{Name: "ndots", Value: new("1")},
		}))
	})
})
