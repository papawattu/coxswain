// T-246 acceptance gate: qa's QA-T240-more spec, copied byte-for-byte from
// .samples/t240/qa/qa_t240_more_test.go.txt (only this header added). The four
// "not ours or not repairable" entries are the T-246 criterion; the foreign-NP
// controls and the two recovery entries are T-240's, kept here unchanged.
// T-240 (bug against T-210): the forwarder's Service or NetworkPolicy gone and
// its recreation refused must stop the agent fail-closed, exactly as T-235's
// gone-pod case does. The specs are qa's, copied byte-for-byte from
// .samples/t235/qa/qa_t235_test.go.txt (only this header added), so the
// acceptance check stays the one qa wrote.

package controller

// QA T-235: other ways to refuse the forwarder, the recovery, and the verify Job.

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admv1 "k8s.io/api/admissionregistration/v1"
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

var _ = Describe("QA-T240-more", func() {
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

	yes := true
	other := []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "someone", UID: "11111111-1111-1111-1111-111111111111", Controller: &yes}}
	foreignSvc := func(n string) {
		Expect(k8sClient.Delete(ctx, svc(n))).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: dnsForwarderServiceName(n), Namespace: n, OwnerReferences: other},
			Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 53, Protocol: corev1.ProtocolUDP}}}})).To(Succeed())
	}
	foreignNP := func(n string) {
		Expect(k8sClient.Delete(ctx, np(n))).To(Succeed())
		Expect(k8sClient.Create(ctx, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: dnsForwarderNetpolName(n), Namespace: n, OwnerReferences: other}})).To(Succeed())
	}
	driftNP := func(n string) { // the NetworkPolicy is opened by hand and an admission policy refuses the repair
		o := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(np(n)), o)).To(Succeed())
		o.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{}}
		Expect(k8sClient.Update(ctx, o)).To(Succeed())
		fail := admv1.Fail
		vap := &admv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: n}, Spec: admv1.ValidatingAdmissionPolicySpec{FailurePolicy: &fail,
			MatchConstraints: &admv1.MatchResources{ResourceRules: []admv1.NamedRuleWithOperations{{RuleWithOperations: admv1.RuleWithOperations{
				Operations: []admv1.OperationType{admv1.Update}, Rule: admv1.Rule{APIGroups: []string{"networking.k8s.io"}, APIVersions: []string{"v1"}, Resources: []string{"networkpolicies"}}}}}},
			Validations: []admv1.Validation{{Expression: "object.metadata.namespace != '" + n + "' || object.metadata.name != '" + dnsForwarderNetpolName(n) + "'", Message: "frozen by qa"}}}}
		Expect(k8sClient.Create(ctx, vap)).To(Succeed())
		b := &admv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: n}, Spec: admv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: n, ValidationActions: []admv1.ValidationAction{admv1.Deny}}}
		Expect(k8sClient.Create(ctx, b)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, b); _ = k8sClient.Delete(ctx, vap) })
		Eventually(func() error {
			c := o.DeepCopy()
			c.Labels = map[string]string{"qa": time.Now().Format("150405.000")}
			if err := k8sClient.Update(ctx, c); err != nil {
				return err
			}
			o = c
			return nil
		}, "20s", "300ms").Should(MatchError(ContainSubstring("frozen by qa")))
	}
	DescribeTable("a part is there but not ours or not repairable", func(n string, broken func(string), pause bool) {
		start(n)
		broken(n)
		err := rec(n)
		GinkgoWriter.Printf("engine good, pass 1 err: %v\n", err)
		show(n)
		if !strings.Contains(n, "fnp") { // a foreign NetworkPolicy gives no error
			Expect(err).To(HaveOccurred(), "control: the operator cannot repair it")
		}
		if pause {
			l := get(n)
			l.Spec.Suspend = true
			Expect(k8sClient.Update(ctx, l)).To(Succeed())
		} else {
			enf.enforcing, enf.reason = false, "NotEnforcing"
		}
		for range 5 {
			err = rec(n)
		}
		GinkgoWriter.Printf("pause=%v, 5 passes later err: %v phase=%s\n", pause, err, get(n).Status.Phase)
		show(n)
		Expect(mode(n)).To(Equal("Suspended"))
	},
		Entry("foreign Service, enforcement gone", "qa240m-fsvc", foreignSvc, false),
		Entry("foreign Service, pause", "qa240m-fsvcp", foreignSvc, true),
		Entry("foreign NetworkPolicy, enforcement gone", "qa240m-fnp", foreignNP, false),
		Entry("foreign NetworkPolicy, pause", "qa240m-fnpp", foreignNP, true),
		Entry("NetworkPolicy opened, repair refused, enforcement gone", "qa240m-dnp", driftNP, false),
		Entry("NetworkPolicy opened, repair refused, pause", "qa240m-dnpp", driftNP, true),
	)
	DescribeTable("comes back by itself when the refusal ends", func(n, res string, gone func(string) client.Object) {
		start(n)
		o := quota(n, res)
		refuse(o)
		Expect(k8sClient.Delete(ctx, gone(n), client.GracePeriodSeconds(0))).To(Succeed())
		err := rec(n)
		GinkgoWriter.Printf("engine good, pass 1 err: %v\n", err)
		show(n)
		Expect(err).To(MatchError(ContainSubstring("forbidden")))
		Expect(mode(n)).To(Equal("Suspended"), "stopped in the first pass")
		Expect(cond(n, coxv1alpha1.DNSForwarderNotReadyCondition)).To(HavePrefix("True"))
		Expect(k8sClient.Delete(ctx, o)).To(Succeed())
		Eventually(func() string { _ = rec(n); return mode(n) }, "20s", "300ms").Should(Equal("Running"))
		show(n)
		Expect(cond(n, coxv1alpha1.DNSForwarderNotReadyCondition)).NotTo(HavePrefix("True"))
		Expect(get(n).Status.Phase).NotTo(Equal(coxv1alpha1.LoopPhaseFailed))
	},
		Entry("Service", "qa240m-bsvc", "services", svc),
		Entry("NetworkPolicy", "qa240m-bnp", "count/networkpolicies.networking.k8s.io", np),
	)
	_ = pod
	_ = limitRange
})
