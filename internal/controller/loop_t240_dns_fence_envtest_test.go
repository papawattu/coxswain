// T-240 (bug against T-210): the forwarder's Service or NetworkPolicy gone and
// its recreation refused must stop the agent fail-closed, exactly as T-235's
// gone-pod case does. The specs are qa's, copied byte-for-byte from
// .samples/t235/qa/qa_t235_test.go.txt (only this header added), so the
// acceptance check stays the one qa wrote.

package controller

// QA T-235: other ways to refuse the forwarder, the recovery, and the verify Job.

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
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

var _ = Describe("QA-T235", func() {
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

	DescribeTable("enforcement goes away while a part of the forwarder cannot be made", func(n, res string, gone func(string) client.Object, refused bool) {
		start(n)
		if refused {
			o := limitRange(n)
			if res != "" {
				o = quota(n, res)
			}
			refuse(o)
		}
		Expect(k8sClient.Delete(ctx, gone(n), client.GracePeriodSeconds(0))).To(Succeed())
		enf.enforcing, enf.reason = false, "NotEnforcing"
		err := rec(n)
		GinkgoWriter.Printf("pass 1 err: %v\n", err)
		show(n)
		if refused {
			Expect(err).To(MatchError(ContainSubstring("forbidden")), "control: it is refused")
		}
		for range 4 {
			err = rec(n)
		}
		GinkgoWriter.Printf("pass 5 err: %v\n", err)
		show(n)
		Expect(mode(n)).To(Equal("Suspended"))
		Expect(cond(n, PolicyEnforcedCondition)).To(HavePrefix("False/NotEnforcing"))
	},
		Entry("pod, LimitRange", "qa235-lr", "", pod, true),
		Entry("pod, ResourceQuota pods=0", "qa235-rq", "pods", pod, true),
		Entry("control: Service gone, allowed", "qa235-svcok", "", svc, false),
		Entry("Service, ResourceQuota services=0", "qa235-svc", "services", svc, true),
		Entry("control: NetworkPolicy gone, allowed", "qa235-npok", "", np, false),
		Entry("NetworkPolicy, ResourceQuota", "qa235-np", "count/networkpolicies.networking.k8s.io", np, true),
	)

	It("recovers by itself when the refusal ends", func() {
		n := "qa235-back"
		start(n)
		o := limitRange(n)
		refuse(o)
		Expect(k8sClient.Delete(ctx, pod(n), client.GracePeriodSeconds(0))).To(Succeed())
		for range 5 {
			Expect(rec(n)).To(HaveOccurred())
		}
		show(n)
		Expect(mode(n)).To(Equal("Suspended"))
		Expect(k8sClient.Delete(ctx, o)).To(Succeed())
		Eventually(func() string { _ = rec(n); return mode(n) }, "20s", "300ms").Should(Equal("Running"))
		show(n)
		Expect(cond(n, coxv1alpha1.DNSForwarderNotReadyCondition)).NotTo(HavePrefix("True"))
		Expect(get(n).Status.Phase).NotTo(Equal(coxv1alpha1.LoopPhaseFailed))
	})

	It("stops an own verify Job and keeps a foreign one", func() {
		for _, own := range []bool{true, false} {
			n := map[bool]string{true: "qa235-job", false: "qa235-fjob"}[own]
			start(n)
			l := get(n)
			Expect(r.suspendSandboxIfRunning(ctx, l)).To(Succeed()) // only the Job uses the forwarder
			j := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: verifyJobName(l), Namespace: n},
				Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{{Name: "check", Image: "x"}}}}}}
			if own {
				j.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(l, coxv1alpha1.GroupVersion.WithKind("Loop"))}
			}
			Expect(k8sClient.Create(ctx, j)).To(Succeed())
			refuse(limitRange(n))
			Expect(k8sClient.Delete(ctx, pod(n), client.GracePeriodSeconds(0))).To(Succeed())
			err := r.fenceDNS(ctx, l)
			got := &batchv1.Job{}
			gone := k8sClient.Get(ctx, client.ObjectKeyFromObject(j), got) != nil || got.DeletionTimestamp != nil
			GinkgoWriter.Printf("own=%v err=%v gone=%v\n", own, err, gone)
			Expect(gone).To(Equal(own))
		}
	})
})
