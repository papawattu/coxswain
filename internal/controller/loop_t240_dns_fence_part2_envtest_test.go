package controller

// T-240 PART 2 (the T-235 PART 2 principle applied to the pod-present half of
// the class): a stopped agent must not keep claiming PolicyEnforced=True on the
// SAME pass that stopped it. qa's table asserts only after pass 5, by which a
// later pass would rewrite the condition even if fenceDNS ended the pass with
// the error; this spec asserts after pass 1, which is what tells "the pass
// continues and the gates rewrite the condition" (the fix) apart from "the pass
// ends on the stale True" (the defect). The refusal comes from the real API
// server (envtest), the engine is the fake enforcer.

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("T-240 part 2", func() {
	var ctx context.Context
	var r *LoopReconciler
	var enf *fakeEnforcer
	BeforeEach(func() {
		ctx = context.Background()
		enf = &fakeEnforcer{enforcing: true, reason: "Enforcing"}
		r = &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(),
			Recorder: record.NewFakeRecorder(200), Enforcer: enf, PodCIDR: d41cPodCIDR, ServiceCIDR: d41cServiceCIDR,
			ToolProxyImage: d41cToolProxyImg, EgressProxyImage: "egress:x"}
	})
	rec := func(n string) error {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: n, Namespace: n}})
		return err
	}
	get := func(n string) *coxv1alpha1.Loop {
		l := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: n, Namespace: n}, l)).To(Succeed())
		return l
	}
	mode := func(n string) string {
		sb := &sandboxv1beta1.Sandbox{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: sandboxName(n), Namespace: n}, sb); err != nil {
			return "absent"
		}
		return string(sb.Spec.OperatingMode)
	}
	cond := func(n, typ string) string {
		c := apimeta.FindStatusCondition(get(n).Status.Conditions, typ)
		if c == nil {
			return "none"
		}
		return string(c.Status) + "/" + c.Reason + ": " + c.Message
	}
	start := func(n string) {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: n}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: n},
			Spec: coxv1alpha1.LoopSpec{Goal: "qa",
				Workspace: coxv1alpha1.Workspace{Repo: "http://gitea.samples.svc:3000/samples/gocli.git", Ref: loopRef},
				Agent:     coxv1alpha1.AgentConfig{Image: "docker.io/library/golang:1.26", Model: "m"}}})).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, n, n)
		for range 4 {
			Expect(rec(n)).To(Succeed())
		}
		Expect(mode(n)).To(Equal("Running"), "the start state")
	}
	// envtest has no quota controller, so the spec writes status.hard itself.
	refuseSvc := func(n string) {
		q := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "rq", Namespace: n},
			Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"services": resource.MustParse("0")}}}
		Expect(k8sClient.Create(ctx, q)).To(Succeed())
		q.Status = corev1.ResourceQuotaStatus{Hard: q.Spec.Hard, Used: corev1.ResourceList{"services": resource.MustParse("0")}}
		Expect(k8sClient.Status().Update(ctx, q)).To(Succeed())
	}
	refuseNP := func(n string) {
		q := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "rq", Namespace: n},
			Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"count/networkpolicies.networking.k8s.io": resource.MustParse("0")}}}
		Expect(k8sClient.Create(ctx, q)).To(Succeed())
		q.Status = corev1.ResourceQuotaStatus{Hard: q.Spec.Hard,
			Used: corev1.ResourceList{"count/networkpolicies.networking.k8s.io": resource.MustParse("0")}}
		Expect(k8sClient.Status().Update(ctx, q)).To(Succeed())
	}

	DescribeTable("the pass that stops the agent also rewrites PolicyEnforced",
		func(n, part string, refuse func(string), gone func(string) client.Object) {
			start(n)
			refuse(n)
			Expect(k8sClient.Delete(ctx, gone(n), client.GracePeriodSeconds(0))).To(Succeed())
			enf.enforcing, enf.reason = false, "NotEnforcing"
			err := rec(n) // pass 1 — the pass that must stop the agent AND rewrite the condition
			Expect(err).To(MatchError(ContainSubstring("forbidden")), "the retry signal still reaches the caller")
			Expect(mode(n)).To(Equal("Suspended"), "the agent is stopped on the same pass")
			Expect(cond(n, PolicyEnforcedCondition)).To(HavePrefix("False/NotEnforcing"),
				"a stopped agent must not keep claiming PolicyEnforced=True (T-235 PART 2)")
			Expect(cond(n, coxv1alpha1.DNSForwarderNotReadyCondition)).To(HavePrefix("True"),
				"the hold names why the forwarder cannot be used")
		},
		Entry("Service refused", "t240p2-svc", "service", refuseSvc,
			func(n string) client.Object {
				return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: dnsForwarderServiceName(n), Namespace: n}}
			}),
		Entry("NetworkPolicy refused", "t240p2-np", "networkpolicy", refuseNP,
			func(n string) client.Object {
				return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: dnsForwarderNetpolName(n), Namespace: n}}
			}),
	)
})
