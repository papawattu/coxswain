package controller

// I284B (review round 1 P2-1): object-level specs for the per-Loop DNS
// forwarder — the pod (labels, ownerRef, hardening), the Service (labels,
// ownerRef, per-Loop selector, 53 -> 5353), the forwarder's own NetworkPolicy
// (per-Loop selector, ingress ONLY the agent + verify pods, egress ONLY
// kube-dns), and a same-Loop update spec (delete the pod -> recreated).
//
// The round-1 gap: `grep DNSNone|DNSPolicy *_test.go` found nothing, and
// there were no specs for the forwarder objects at all, so mutations (b1)
// remove sandbox DNSPolicy=DNSNone, (b2) empty the sandbox Nameservers and
// (c) remove the verify DNSPolicy=DNSNone had no spec to fail (they now fail
// the dnsConfig specs in loop_i284b_dns_config_test.go, and the forwarder
// objects below pin the rest).

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
	"github.com/papawattu/coxswain/internal/policy"
)

var _ = Describe("I284b: the forwarder pod, Service and netpol (per-Loop objects)", func() {
	var ctx context.Context
	var r *LoopReconciler
	var loopName string

	const (
		i284bObjRepo   = "http://gitea.samples.svc:3000/samples/gocli.git"
		i284bObjModel  = "test-model"
		i284bObjEndpt  = "fake-model:8000"
		i284bObjRunner = "docker.io/library/golang:1.26"
		i284bObjSecret = "i284b-obj-creds"
		i284bObjNS     = "i284b-obj-ns"
	)

	BeforeEach(func() {
		ctx = context.Background()
		r = &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Enforcer:  &fakeEnforcer{enforcing: true, reason: "Enforcing"},
			Recorder:  record.NewFakeRecorder(64),
		}
		_ = k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: i284bObjNS}})
		_ = k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: i284bObjSecret, Namespace: i284bObjNS},
			StringData: map[string]string{
				modelAPIKey:  "key",
				modelBaseURL: "http://" + i284bObjEndpt,
			},
		})
	})

	// mkLoop builds a Loop named name in the spec namespace (each spec uses
	// its own Loop name: the envtest namespace persists across specs, and the
	// Loops leak).
	mkLoop := func(name string) *coxv1alpha1.Loop {
		return &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: i284bObjNS},
			Spec: coxv1alpha1.LoopSpec{
				Goal: "i284b objects test",
				Workspace: coxv1alpha1.Workspace{
					Repo: i284bObjRepo,
					Ref:  loopRef,
				},
				Agent: coxv1alpha1.AgentConfig{
					Image:             i284bObjRunner,
					Model:             i284bObjModel,
					EndpointSecretRef: i284bObjSecret,
					ModelEndpoint:     i284bObjEndpt,
				},
			},
		}
	}

	seedAndReconcile := func(name string) {
		Expect(k8sClient.Create(ctx, mkLoop(name))).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, i284bObjNS)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: i284bObjNS}})
		Expect(err).ToNot(HaveOccurred())
	}

	getPod := func() *corev1.Pod {
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: dnsForwarderPodName(loopName), Namespace: i284bObjNS,
		}, pod)).To(Succeed())
		return pod
	}

	getLoop := func() *coxv1alpha1.Loop {
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: loopName, Namespace: i284bObjNS}, loop)).To(Succeed())
		return loop
	}

	It("builds a per-Loop, owned, hardened forwarder pod (drop ALL + runtime seccomp)", func() {
		loopName = "i284b-obj-a"
		seedAndReconcile(loopName)
		pod := getPod()

		// Per-Loop identity: the component label AND the per-Loop label (the
		// selector the forwarder's own netpol uses — the component label alone
		// matches every Loop's forwarder in the namespace, round-1 P3).
		Expect(pod.Labels).To(HaveKeyWithValue(policy.ComponentLabelKey, dnsForwarderComponent))
		Expect(pod.Labels).To(HaveKeyWithValue(alerts.DNSForwarderLabel, loopName),
			"the pod must carry the per-Loop forwarder label")
		Expect(metav1.IsControlledBy(pod, getLoop())).To(BeTrue(),
			"the forwarder pod must be owned by the Loop")

		// No credentials, non-root 65534, the forwarder binary as the command.
		Expect(pod.Spec.AutomountServiceAccountToken).ToNot(BeNil())
		Expect(*pod.Spec.AutomountServiceAccountToken).To(BeFalse())
		Expect(pod.Spec.SecurityContext).ToNot(BeNil())
		Expect(*pod.Spec.SecurityContext.RunAsUser).To(Equal(int64(65534)))
		Expect(*pod.Spec.SecurityContext.RunAsGroup).To(Equal(int64(65534)))

		Expect(pod.Spec.Containers).To(HaveLen(1))
		c := pod.Spec.Containers[0]
		Expect(c.Name).To(Equal(dnsForwarderComponent))
		Expect(c.Command).To(Equal([]string{dnsForwarderBinaryPath}))
		// P2-4 hardening (PSA restricted): drop ALL capabilities, runtime
		// default seccomp, no escalation, non-root, read-only rootfs.
		Expect(c.SecurityContext).ToNot(BeNil())
		Expect(c.SecurityContext.Capabilities).ToNot(BeNil())
		Expect(c.SecurityContext.Capabilities.Drop).To(ContainElement(corev1.Capability("ALL")))
		Expect(c.SecurityContext.SeccompProfile).ToNot(BeNil())
		Expect(c.SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))
		Expect(*c.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
		Expect(*c.SecurityContext.RunAsNonRoot).To(BeTrue())
		Expect(*c.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue())
		Expect(c.Resources.Limits[corev1.ResourceCPU]).To(Equal(resource.MustParse("50m")))
		Expect(c.Resources.Limits[corev1.ResourceMemory]).To(Equal(resource.MustParse("64Mi")))
	})

	It("exposes the forwarder Service on 53 UDP+TCP -> 5353 with the per-Loop selector", func() {
		loopName = "i284b-obj-b"
		seedAndReconcile(loopName)

		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: dnsForwarderServiceName(loopName), Namespace: i284bObjNS}, svc)).To(Succeed())

		Expect(svc.Labels).To(HaveKeyWithValue(policy.ComponentLabelKey, dnsForwarderComponent))
		Expect(svc.Labels).To(HaveKeyWithValue(alerts.DNSForwarderLabel, loopName))
		Expect(metav1.IsControlledBy(svc, getLoop())).To(BeTrue(), "the Service must be owned by the Loop")
		Expect(svc.Spec.Selector).To(HaveKeyWithValue(alerts.DNSForwarderLabel, loopName),
			"the selector must be per-Loop (not every forwarder in the namespace)")
		Expect(svc.Spec.ClusterIP).ToNot(BeEmpty(), "the apiserver assigns a ClusterIP")
		Expect(svc.Spec.Ports).To(HaveLen(2))
		for _, p := range svc.Spec.Ports {
			Expect(p.Port).To(Equal(int32(53)))
			Expect(p.TargetPort.IntValue()).To(Equal(int(5353)))
		}
	})

	It("fences the forwarder netpol: per-Loop selector, ingress agent+verify only, egress kube-dns only", func() {
		loopName = "i284b-obj-c"
		seedAndReconcile(loopName)

		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: dnsForwarderNetpolName(loopName), Namespace: i284bObjNS}, np)).To(Succeed())

		Expect(metav1.IsControlledBy(np, getLoop())).To(BeTrue())
		// Per-Loop selector (round-1 P3: the component label alone matched
		// every Loop's forwarder).
		Expect(np.Spec.PodSelector.MatchLabels).To(HaveKeyWithValue(policy.ComponentLabelKey, dnsForwarderComponent))
		Expect(np.Spec.PodSelector.MatchLabels).To(HaveKeyWithValue(alerts.DNSForwarderLabel, loopName))

		// Ingress: exactly one rule, from the agent pod (full label set —
		// coxswain.io/loop alone also matches judge/memory-writer) and the
		// verify pod, on 5353 UDP+TCP only.
		Expect(np.Spec.Ingress).To(HaveLen(1))
		from := np.Spec.Ingress[0].From
		Expect(from).To(HaveLen(2))
		Expect(from[0].PodSelector.MatchLabels).To(Equal(agentPodLabels(loopName)))
		Expect(from[1].PodSelector.MatchLabels).To(HaveKeyWithValue(verifyForLabel, loopName))
		Expect(np.Spec.Ingress[0].Ports).To(HaveLen(2))
		for _, p := range np.Spec.Ingress[0].Ports {
			Expect(p.Port.IntValue()).To(Equal(5353))
		}

		// Egress: exactly one rule, to kube-dns (kube-system) on 53 — nothing
		// else (no repo, no internet, no other namespace).
		Expect(np.Spec.Egress).To(HaveLen(1))
		Expect(np.Spec.Egress[0].To).To(HaveLen(1))
		Expect(np.Spec.Egress[0].To[0].NamespaceSelector.MatchLabels).To(HaveKeyWithValue("kubernetes.io/metadata.name", "kube-system"))
		Expect(np.Spec.Egress[0].To[0].PodSelector.MatchLabels).To(HaveKeyWithValue("k8s-app", "kube-dns"))
		Expect(np.Spec.Egress[0].Ports).To(HaveLen(2))
		for _, p := range np.Spec.Egress[0].Ports {
			Expect(p.Port.IntValue()).To(Equal(53))
		}
	})

	It("recreates a deleted forwarder pod (same-Loop update: delete the input, the object comes back)", func() {
		loopName = "i284b-obj-d"
		seedAndReconcile(loopName)

		first := getPod()
		Expect(k8sClient.Delete(ctx, first)).To(Succeed())

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: loopName, Namespace: i284bObjNS}})
		Expect(err).ToNot(HaveOccurred())
		second := getPod()
		Expect(second.UID).ToNot(BeEmpty())
		Expect(string(second.UID)).ToNot(Equal(string(first.UID)),
			"the forwarder pod must be recreated after deletion, not left gone")

		Expect(metav1.IsControlledBy(second, getLoop())).To(BeTrue(), "the recreated pod must be owned by the Loop")
		Expect(second.Labels).To(HaveKeyWithValue(alerts.DNSForwarderLabel, loopName))
	})
})
