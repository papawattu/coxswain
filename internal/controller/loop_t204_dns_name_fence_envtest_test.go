package controller

import (
	"context"
	"encoding/json"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/dnsforwarder"
)

// t204Loop is a Loop in Planning with a sandbox and a DNS forwarder.
type t204Loop struct{ *t183Loop }

func (l *t204Loop) get() *coxv1alpha1.Loop {
	GinkgoHelper()
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
	return loop
}

func (l *t204Loop) forwarderKey() types.NamespacedName {
	return types.NamespacedName{Namespace: l.loop.Namespace, Name: dnsForwarderPodName(l.loop.Name)}
}

func (l *t204Loop) forwarder() *corev1.Pod {
	GinkgoHelper()
	pod := &corev1.Pod{}
	Expect(k8sClient.Get(ctx, l.forwarderKey(), pod)).To(Succeed())
	return pod
}

func t204Env(pod *corev1.Pod) string {
	for _, e := range pod.Spec.Containers[0].Env {
		if e.Name == dnsforwarder.EnvAllow {
			return e.Value
		}
	}
	return ""
}

// list reads the list as the forwarder does.
func (l *t204Loop) list() dnsforwarder.AllowConfig {
	GinkgoHelper()
	env := t204Env(l.forwarder())
	_, err := dnsforwarder.ParseAllowList(env)
	Expect(err).NotTo(HaveOccurred(), "the forwarder can read its list")
	cfg := dnsforwarder.AllowConfig{}
	Expect(json.Unmarshal([]byte(env), &cfg)).To(Succeed())
	return cfg
}

// settle runs passes until a replaced forwarder is there again.
func (l *t204Loop) settle() {
	GinkgoHelper()
	for range 4 {
		l.reconcile()
	}
}

func (l *t204Loop) usePolicy(spec coxv1alpha1.AgentPolicySpec) {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, &coxv1alpha1.AgentPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: l.loop.Namespace}, Spec: spec,
	})).To(Succeed())
	loop := l.get()
	loop.Spec.PolicyRefs = []string{"p"}
	Expect(k8sClient.Update(ctx, loop)).To(Succeed())
}

func (l *t204Loop) changePolicy(change func(*coxv1alpha1.AgentPolicySpec)) {
	GinkgoHelper()
	p := &coxv1alpha1.AgentPolicy{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: l.loop.Namespace, Name: "p"}, p)).To(Succeed())
	change(&p.Spec)
	Expect(k8sClient.Update(ctx, p)).To(Succeed())
}

// oldForwarder puts the Ready pod of an operator without this change in the place of the
// forwarder.
func (l *t204Loop) oldForwarder() types.UID {
	GinkgoHelper()
	pod := l.forwarder()
	Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
	old := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace, Labels: pod.Labels, OwnerReferences: pod.OwnerReferences},
		Spec:       l.r.buildDNSForwarderPod(l.loop.Name, l.loop.Namespace).Spec,
	}
	var env []corev1.EnvVar
	for _, e := range old.Spec.Containers[0].Env {
		if e.Name != dnsforwarder.EnvAllow {
			env = append(env, e)
		}
	}
	old.Spec.Containers[0].Env = env
	old.Annotations = map[string]string{proxySpecHashAnnotation: dnsForwarderPodSpecHash(old)}
	Expect(k8sClient.Create(ctx, old)).To(Succeed()) // the client of the suite marks it Ready
	return old.UID
}

func (l *t204Loop) sandboxMode() sandboxv1beta1.SandboxOperatingMode {
	GinkgoHelper()
	sb := &sandboxv1beta1.Sandbox{}
	Expect(k8sClient.Get(ctx, l.pod, sb)).To(Succeed())
	return sb.Spec.OperatingMode
}

func (l *t204Loop) createVerifyJob() {
	GinkgoHelper()
	loop := l.get()
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: verifyJobName(loop), Namespace: loop.Namespace, Labels: verifyJobLabels(loop.Name),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(loop, coxv1alpha1.GroupVersion.WithKind("Loop"))}},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "check", Image: s3StandinImage}}}}},
	}
	Expect(k8sClient.Create(ctx, job)).To(Succeed())
}

func (l *t204Loop) verifyJobRuns() bool {
	GinkgoHelper()
	job := &batchv1.Job{}
	err := k8sClient.Get(ctx, types.NamespacedName{Namespace: l.loop.Namespace, Name: verifyJobName(l.get())}, job)
	Expect(client.IgnoreNotFound(err)).To(Succeed())
	return err == nil && job.DeletionTimestamp == nil
}

func (l *t204Loop) notReady() string {
	GinkgoHelper()
	for _, c := range l.get().Status.Conditions {
		if c.Type == coxv1alpha1.DNSForwarderNotReadyCondition && c.Status == metav1.ConditionTrue {
			return c.Message
		}
	}
	return ""
}

var _ = Describe("T-204: the DNS forwarder has a list of allowed names", func() {
	var l *t204Loop
	BeforeEach(func() {
		l = &t204Loop{newT183Loop(nil)}
		loop := l.get()
		loop.Spec.Workspace.Repo = "http://git.example-ns.svc:3000/a/b.git"
		Expect(k8sClient.Update(ctx, loop)).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, l.loop.Name, l.loop.Namespace)
		l.settle()
	})

	name := func(short string) string { return short + "." + l.loop.Namespace + ".svc.cluster.local" }
	repo := "git.example-ns.svc.cluster.local"
	setRepo := func(loop *coxv1alpha1.Loop, url string) *coxv1alpha1.Loop {
		loop.Spec.Workspace.Repo = url
		return loop
	}
	listFor := func(loop *coxv1alpha1.Loop) dnsforwarder.AllowConfig {
		GinkgoHelper()
		env, err := l.r.dnsForwarderAllow(ctx, loop)
		Expect(err).NotTo(HaveOccurred())
		cfg := dnsforwarder.AllowConfig{}
		Expect(json.Unmarshal([]byte(env), &cfg)).To(Succeed())
		return cfg
	}

	Describe("the names", func() {
		It("are those that the operator puts into the pods, and no host of spec.network", func() {
			l.usePolicy(coxv1alpha1.AgentPolicySpec{Network: []string{"api.example.com:443"},
				Tools: []coxv1alpha1.ToolSpec{d41cToolGH("https://api.github.com")}})
			loop := setRepo(l.get(), "http://git.example-ns.svc:3000/a/b.git")
			loop.Spec.Agent.EndpointSecretRef = "model"
			cfg := listFor(loop)
			Expect(cfg.Names).To(ConsistOf(name(proxyServiceName(loop.Name)), name(egressProxyServiceName(loop.Name)),
				name(toolProxyServiceName(loop.Name, d41cToolGH("").Name)), repo))
			Expect(cfg.Searches).To(Equal(dnsSearchesClusterFirst(loop.Namespace, "cluster.local")))
		})
		It("are the same for learn mode", func() {
			l.usePolicy(coxv1alpha1.AgentPolicySpec{Network: []string{"api.example.com:443"}})
			enforcing := listFor(l.get())
			l.changePolicy(func(p *coxv1alpha1.AgentPolicySpec) { p.AuditOnly = true })
			Expect(listFor(l.get())).To(Equal(enforcing))
			Expect(enforcing.Names).To(ContainElement(name(egressProxyServiceName(l.loop.Name))), "control")
		})
		DescribeTable("of the repository",
			func(url string, external bool, want ...string) {
				if external {
					want = []string{name(egressProxyServiceName(l.loop.Name))}
				}
				Expect(listFor(setRepo(l.get(), url)).Names).To(And(Not(BeNil()), ConsistOf(want)))
			},
			Entry("short in-cluster name", "http://git.example-ns.svc:3000/a/b.git", false, repo),
			Entry("complete in-cluster name", "http://git.example-ns.svc.cluster.local/a/b.git", false, repo),
			Entry("external: only the egress proxy", "https://github.com/a/b.git", true),
			Entry("no repository: an empty list is a list", "", false),
		)
		It("use the cluster domain of the operator, and so does the search list of the pods", func() {
			l.r.ClusterDomain = "corp.example"
			cfg := listFor(setRepo(l.get(), "http://git.example-ns.svc/a/b.git"))
			Expect(cfg.Names).To(ConsistOf("git.example-ns.svc.corp.example"))
			ns := l.loop.Namespace
			want := []string{ns + ".svc.corp.example", "svc.corp.example", "corp.example"}
			Expect(cfg.Searches).To(Equal(want))
			loop := l.get()
			loop.Status.CurrentVerify = &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: loop.Status.BaseCommit}
			Expect(l.r.buildVerifyJobSpec(loop, "10.96.0.1").Template.Spec.DNSConfig.Searches).To(Equal(want))
			l.settle()
			sb := &sandboxv1beta1.Sandbox{}
			Expect(k8sClient.Get(ctx, l.pod, sb)).To(Succeed())
			Expect(sb.Spec.PodTemplate.Spec.DNSConfig.Searches).To(Equal(want))
		})
	})

	It("follows the policy in the same Loop", func() {
		Expect(l.list().Names).NotTo(ContainElement(ContainSubstring("egress")), "control")
		before := l.forwarder().UID
		l.usePolicy(coxv1alpha1.AgentPolicySpec{Network: []string{"api.example.com:443"}})
		l.settle()
		Expect(l.list().Names).To(ContainElement(name(egressProxyServiceName(l.loop.Name))))
		Expect(l.forwarder().UID).NotTo(Equal(before))

		tool := d41cToolGH("https://api.github.com")
		l.changePolicy(func(p *coxv1alpha1.AgentPolicySpec) { p.Network, p.Tools = nil, []coxv1alpha1.ToolSpec{tool} })
		l.settle()
		Expect(l.list().Names).To(ContainElement(name(toolProxyServiceName(l.loop.Name, tool.Name))))
		Expect(l.list().Names).NotTo(ContainElement(name(egressProxyServiceName(l.loop.Name))))

		loop := l.get()
		loop.Spec.Workspace.Repo = "http://other.example-ns.svc:3000/a/b.git"
		Expect(k8sClient.Update(ctx, loop)).To(Succeed())
		l.settle()
		Expect(l.list().Names).To(ContainElement("other.example-ns.svc.cluster.local"))
		Expect(l.list().Names).NotTo(ContainElement(repo))

		same := l.forwarder().UID
		l.settle()
		Expect(l.forwarder().UID).To(Equal(same), "without a change the pod stays")
	})

	Describe("the gates", func() {
		readiness := func() (bool, string) {
			GinkgoHelper()
			_, notReady, why, err := l.r.dnsForwarderReadiness(ctx, l.get())
			Expect(err).NotTo(HaveOccurred())
			return notReady, why
		}
		BeforeEach(func() {
			notReady, _ := readiness()
			Expect(notReady).To(BeFalse(), "control: the forwarder is Ready")
		})
		It("do not accept a Ready forwarder of an older operator", func() {
			l.oldForwarder()
			notReady, why := readiness()
			Expect(notReady).To(BeTrue())
			Expect(why).To(ContainSubstring("older"))
		})
		It("do not accept a Ready forwarder that is being deleted", func() {
			pod := l.forwarder()
			pod.Finalizers = []string{"t204.test/deleting"}
			Expect(k8sClient.Update(ctx, pod)).To(Succeed())
			Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
			notReady, why := readiness()
			Expect(notReady).To(BeTrue())
			Expect(why).To(ContainSubstring("deleted"))
			pod = l.forwarder()
			pod.Finalizers = nil
			Expect(k8sClient.Update(ctx, pod)).To(Succeed())
		})
		DescribeTable("report a deleted forwarder only while the Loop needs it",
			func(phase coxv1alpha1.LoopPhase, reported bool) {
				pod := l.forwarder()
				pod.Finalizers = []string{"t204.test/deleting"}
				Expect(k8sClient.Update(ctx, pod)).To(Succeed())
				Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
				for len(l.rec.Events) > 0 {
					<-l.rec.Events
				}
				loop := l.get()
				loop.Status.Phase = phase
				Expect(l.r.ensureDNSForwarder(ctx, loop)).To(Succeed())
				Expect(conditionTruePresent(loop, coxv1alpha1.DNSForwarderNotReadyCondition)).To(Equal(reported))
				Expect(l.rec.Events).To(HaveLen(map[bool]int{true: 1}[reported]))
				pod = l.forwarder()
				pod.Finalizers = nil
				Expect(k8sClient.Update(ctx, pod)).To(Succeed())
			},
			Entry("Implementing", coxv1alpha1.LoopPhaseImplementing, true),
			Entry("Succeeded: the operator cleans up", coxv1alpha1.LoopPhaseSucceeded, false),
			Entry("Failed", coxv1alpha1.LoopPhaseFailed, false),
		)
		It("say why a forwarder does not start", func() {
			c, ok := l.r.Client.(client.WithWatch)
			Expect(ok).To(BeTrue())
			// The suite marks each forwarder Ready, so the reader changes the status.
			l.r.Client = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				err := c.Get(ctx, key, obj, opts...)
				if pod, isPod := obj.(*corev1.Pod); isPod && key == l.forwarderKey() {
					pod.Status = corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: dnsForwarderComponent, LastTerminationState: corev1.ContainerState{
						Terminated: t134Terminated("Error", 1, "dns-forwarder: DNS_FORWARDER_ALLOW: read the list of allowed names: EOF")}}}}
				}
				return err
			}})
			notReady, why := readiness()
			Expect(notReady).To(BeTrue())
			Expect(why).To(ContainSubstring("read the list of allowed names: EOF"))
			pod := l.forwarder()
			Expect(pod.Spec.Containers[0].TerminationMessagePolicy).To(Equal(corev1.TerminationMessageFallbackToLogsOnError))
		})
	})

	Describe("after an upgrade, an old forwarder", func() {
		reconcileWith := func(funcs interceptor.Funcs) error {
			c, ok := l.r.Client.(client.WithWatch)
			Expect(ok).To(BeTrue())
			l.r.Client = interceptor.NewClient(c, funcs)
			_, err := l.r.Reconcile(ctx, reconcile.Request{NamespacedName: l.loop})
			return err
		}
		missingPolicy := func() {
			GinkgoHelper()
			loop := l.get()
			loop.Spec.PolicyRefs = []string{"no-such-policy"}
			Expect(k8sClient.Update(ctx, loop)).To(Succeed())
		}
		holdForSecret := func() {
			GinkgoHelper()
			l.r.SecretOptInRequired = true
			loop := l.get()
			loop.Spec.Workspace.GitCredentialSecret = "not-there"
			Expect(k8sClient.Update(ctx, loop)).To(Succeed())
		}
		BeforeEach(func() {
			l.r.AllowUnenforced = true
			l.settle()
			Expect(l.sandboxMode()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning), "control: the agent runs")
			l.createVerifyJob()
		})

		It("is replaced", func() {
			old := l.oldForwarder()
			l.settle()
			Expect(l.forwarder().UID).NotTo(Equal(old))
			Expect(l.list().Names).NotTo(BeNil())
			Expect(l.verifyJobRuns()).To(BeTrue(), "nothing is stopped")
		})
		It("is replaced also when the Loop is held", func() {
			old := l.oldForwarder()
			holdForSecret()
			l.settle()
			Expect(conditionTruePresent(l.get(), coxv1alpha1.SecretsUsableCondition)).To(BeFalse(), "control: the Loop is held")
			Expect(l.forwarder().UID).NotTo(Equal(old))
			Expect(l.list().Names).NotTo(BeNil())
			Expect(l.verifyJobRuns()).To(BeTrue())
		})
		It("stops the sandbox and the verify Job when there is no list for a new one", func() {
			l.oldForwarder()
			missingPolicy()
			l.reconcile()
			Expect(l.sandboxMode()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))
			Expect(l.verifyJobRuns()).To(BeFalse())
			Expect(l.notReady()).To(And(ContainSubstring("no-such-policy"), ContainSubstring("stopped")))
			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, l.pod, pod)).To(Succeed())
			Expect(l.get().Annotations).To(HaveKeyWithValue(deletedPodNotifiedAnnotation, string(pod.UID)),
				"no Event says that something else deleted the pod")
		})
		DescribeTable("stops the sandbox and the verify Job when it cannot be deleted",
			func(hold func()) {
				old := l.oldForwarder()
				hold()
				_ = reconcileWith(interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if obj.GetName() == l.forwarderKey().Name {
						return errors.New("the API server refused")
					}
					return c.Delete(ctx, obj, opts...)
				}})
				Expect(l.forwarder().UID).To(Equal(old), "control: the old one is still there")
				Expect(l.sandboxMode()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))
				Expect(l.verifyJobRuns()).To(BeFalse())
				Expect(l.notReady()).To(And(ContainSubstring("the API server refused"), ContainSubstring("stopped")))
			},
			Entry("in a Loop that is held", holdForSecret),
			Entry("in a Loop that is not held", func() {}),
		)
		It("stops them also when a pod of somebody else has the name", func() {
			pod := l.forwarder()
			Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
			Expect(k8sClient.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace, Labels: pod.Labels},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "x", Image: s3StandinImage}}}})).To(Succeed())
			holdForSecret()
			l.reconcile()
			Expect(l.sandboxMode()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))
			Expect(l.verifyJobRuns()).To(BeFalse())
		})
		It("is not the case for a forwarder with a list: a policy that is gone stops no verify Job", func() {
			before := l.forwarder().UID
			missingPolicy()
			l.reconcile()
			Expect(l.forwarder().UID).To(Equal(before))
			Expect(l.verifyJobRuns()).To(BeTrue())
		})
	})

	It("makes no forwarder for a Loop that was held from the start", func() {
		loop := &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: "held", Namespace: l.loop.Namespace},
			Spec: coxv1alpha1.LoopSpec{Goal: loopGoal, Workspace: testWorkspace()}}
		loop.Spec.Workspace.GitCredentialSecret = "not-there"
		l.r.SecretOptInRequired = true
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		for range 3 {
			_, err := l.r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(loop)})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(loop), loop)).To(Succeed())
		held := meta.IsStatusConditionFalse(loop.Status.Conditions, coxv1alpha1.SecretsUsableCondition)
		Expect(held).To(BeTrue(), "control")
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: loop.Namespace, Name: dnsForwarderPodName(loop.Name)}, &corev1.Pod{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	// T-217 (point 1 of T-204): the upgrade path of dnsForwarderInUse when only the
	// verify Job uses the forwarder (the sandbox is suspended). Mutation: the last
	// "return err == nil, nil" of dnsForwarderInUse -> "return false, nil" makes this
	// spec fail (fenceDNS then does nothing and the old forwarder keeps its UID).
	It("replaces an old forwarder that only a verify Job uses", func() {
		Expect(l.r.suspendSandboxIfRunning(ctx, l.get())).To(Succeed())
		old := l.oldForwarder()
		Expect(l.r.fenceDNS(ctx, l.get())).To(Succeed())
		Expect(l.forwarder().UID).To(Equal(old), "control: nothing uses it, so it stays")
		l.createVerifyJob()
		Expect(l.r.fenceDNS(ctx, l.get())).To(Succeed())
		pod := &corev1.Pod{}
		err := k8sClient.Get(ctx, l.forwarderKey(), pod)
		Expect(client.IgnoreNotFound(err)).To(Succeed())
		if err == nil {
			Expect(pod.UID).NotTo(Equal(old))
		}
	})
})
