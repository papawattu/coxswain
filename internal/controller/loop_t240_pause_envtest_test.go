// T-240 pause path: spec.suspend must still stop the agent while a part of the
// forwarder cannot be restored. qa's spec, copied byte-for-byte from
// .samples/t235/qa/qa_t240_pause_test.go.txt (only this header added).

package controller

// QA T-235: other ways to refuse the forwarder, the recovery, and the verify Job.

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

var _ = Describe("QA-T240-pause", func() {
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
	show := func(n string) {
		GinkgoWriter.Printf("  mode=%s\n  PolicyEnforced=%s\n  DNSForwarderNotReady=%s\n", mode(n),
			cond(n, PolicyEnforcedCondition), cond(n, coxv1alpha1.DNSForwarderNotReadyCondition))
	}
	start := func(n string) { // the Loop and its namespace have the same name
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
	limitRange := func(n string) client.Object {
		return &corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Name: "lr", Namespace: n},
			Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{Type: corev1.LimitTypeContainer,
				Min: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}}}}}
	}
	// envtest has no quota controller, so the spec writes status.hard itself.
	quota := func(n, res string) client.Object {
		return &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "rq", Namespace: n},
			Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceName(res): resource.MustParse("0")}}}
	}
	refuse := func(o client.Object) {
		Expect(k8sClient.Create(ctx, o)).To(Succeed())
		if q, ok := o.(*corev1.ResourceQuota); ok {
			zero := corev1.ResourceList{}
			for k := range q.Spec.Hard {
				zero[k] = resource.MustParse("0")
			}
			q.Status = corev1.ResourceQuotaStatus{Hard: q.Spec.Hard, Used: zero}
			Expect(k8sClient.Status().Update(ctx, q)).To(Succeed())
		}
	}
	pod := func(n string) client.Object {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: dnsForwarderPodName(n), Namespace: n}}
	}
	svc := func(n string) client.Object {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: dnsForwarderServiceName(n), Namespace: n}}
	}
	np := func(n string) client.Object {
		return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: dnsForwarderNetpolName(n), Namespace: n}}
	}

	DescribeTable("spec.suspend stops the agent", func(n, res string, gone func(string) client.Object, refused bool) {
		start(n)
		var o client.Object
		if refused {
			o = limitRange(n)
			if res != "" {
				o = quota(n, res)
			}
			refuse(o)
		}
		Expect(k8sClient.Delete(ctx, gone(n), client.GracePeriodSeconds(0))).To(Succeed())
		GinkgoWriter.Printf("before the pause, err: %v\n", rec(n))
		show(n)
		l := get(n)
		l.Spec.Suspend = true
		Expect(k8sClient.Update(ctx, l)).To(Succeed())
		var err error
		for range 5 {
			err = rec(n)
		}
		GinkgoWriter.Printf("paused, pass 5 err: %v\n phase=%s\n", err, get(n).Status.Phase)
		show(n)
		got := mode(n)
		if refused { // does the other advice work: allow it again
			Expect(k8sClient.Delete(ctx, o)).To(Succeed())
			for range 5 {
				err = rec(n)
			}
			GinkgoWriter.Printf("allowed again, err: %v mode=%s\n", err, mode(n))
		}
		Expect(got).NotTo(Equal("Running"))
	},
		Entry("control: pod gone, allowed", "qa240-ok", "", pod, false),
		Entry("pod refused", "qa240-pod", "", pod, true),
		Entry("Service refused", "qa240-svc", "services", svc, true),
		Entry("NetworkPolicy refused", "qa240-np", "count/networkpolicies.networking.k8s.io", np, true),
	)
})
