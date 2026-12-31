package controller

// T-233: the egress proxy (I42b) and the tool proxies (D41c) gates held the
// sandbox Suspended with NO condition and NO Event — a Loop whose egress image
// could not pull looked exactly like a healthy one in `kubectl get loop` and
// `cox describe`. T-233 surfaces the hold as ONE ProxyNotReady condition
// naming every not-Ready proxy, with ONE Warning Event on the escalation into
// a fault shape (a merely-starting proxy is the normal first start, not a
// fault — item 2). The hold's semantics are unchanged: same reads, same
// fail-closed direction.
//
// The specs run in a normal namespace (the suite's Ready marker only readies
// dns-forwarder pods, so the proxy pods' state is fully controlled here) with
// a fake enforcing enforcer, a seeded baseCommit (the clone gate open) and the
// default CNI prober, so the proxy gates are the only closed gates and the
// suspension — and the condition — can only come from them. S7 runs in
// forwarderGateNamespace, where the DNS hold is active for the whole spec, to
// show the new condition beside DNSForwarderNotReady (T-210's amended
// criterion 4: two gates failing together must both show).

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("T-233: the egress and tool proxy gates surface their hold", func() {
	var ctx context.Context
	var r *LoopReconciler
	var recorder *record.FakeRecorder

	const (
		t233NS      = "t233-ns"
		t233Repo    = "http://gitea.samples.svc:3000/samples/gocli.git"
		t233Model   = "test-model"
		t233Image   = "docker.io/library/golang:1.26"
		t233ToolImg = "coxswain-tool-proxy:standin"
		t233Allow   = "api.github.com"
	)

	buildLoop := func(name, ns string, policyRefs []string) *coxv1alpha1.Loop {
		return &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      "t233 proxy hold surfaced",
				Workspace: coxv1alpha1.Workspace{Repo: t233Repo, Ref: loopRef},
				Agent: coxv1alpha1.AgentConfig{
					Image: t233Image,
					Model: t233Model,
					// No endpointSecretRef / ModelEndpoint: the model proxy gate
					// (D35a) does not apply, so the egress/tool gates are the
					// only proxy gates in play.
				},
				PolicyRefs: policyRefs,
			},
		}
	}

	buildPolicy := func(name, ns string, network []string, tools []coxv1alpha1.ToolSpec) *coxv1alpha1.AgentPolicy {
		return &coxv1alpha1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       coxv1alpha1.AgentPolicySpec{Network: network, Tools: tools},
		}
	}

	t233Tool := coxv1alpha1.ToolSpec{
		Name:     "gh",
		Upstream: "https://api.github.com",
		CredentialSecretRef: coxv1alpha1.CredentialSecretRef{
			Name: "gh-cred",
			Key:  "token",
		},
		Rules: []coxv1alpha1.ToolRule{
			{Methods: []string{"GET"}, Paths: []string{"/repos/acme/*"}},
		},
	}

	seedRunningSandbox := func(name, ns string) {
		sb := &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: sandboxName(name), Namespace: ns},
			Spec: sandboxv1beta1.SandboxSpec{
				OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					PodTemplate: sandboxv1beta1.PodTemplate{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: agentContainerName, Image: t233Image, Command: []string{"sh", "-c", sleepInfinity}},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, sb)).To(Succeed())
	}

	sandboxMode := func(name, ns string) sandboxv1beta1.SandboxOperatingMode {
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: sandboxName(name), Namespace: ns,
		}, sb)).To(Succeed())
		return sb.Spec.OperatingMode
	}

	reconcileLoop := func(name, ns string) {
		_, err := r.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: name, Namespace: ns},
		})
		Expect(err).ToNot(HaveOccurred())
	}

	getPod := func(name string) *corev1.Pod {
		p := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: t233NS}, p)).To(Succeed())
		return p
	}

	// setWaiting drives the pod's first container into a Waiting shape (the
	// kubelet's ImagePullBackOff / CrashLoopBackOff report).
	setWaiting := func(pod *corev1.Pod, reason, message string) {
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: pod.Spec.Containers[0].Name,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason:  reason,
				Message: message,
			}},
		}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	markPodReady := func(pod *corev1.Pod) {
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	// warningProxyEvents drains the recorder and returns the ProxyNotReady
	// Warning Events (the FakeRecorder line is "<type> <reason> <message>").
	warningProxyEvents := func() []string {
		var out []string
		for {
			select {
			case e := <-recorder.Events:
				if strings.Contains(e, "Warning ProxyNotReady ") {
					out = append(out, e)
				}
			default:
				return out
			}
		}
	}

	proxyCondition := func(name string) *metav1.Condition {
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: t233NS}, loop)).To(Succeed())
		return apimeta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.ProxyNotReadyCondition)
	}

	BeforeEach(func() {
		ctx = context.Background()
		recorder = record.NewFakeRecorder(64)
		r = &LoopReconciler{
			CNIProber:      testCNIProber(),
			Client:         k8sClient,
			Scheme:         k8sClient.Scheme(),
			Recorder:       recorder,
			PodCIDR:        d41cPodCIDR,
			ServiceCIDR:    d41cServiceCIDR,
			ToolProxyImage: t233ToolImg,
		}
		_ = k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: t233NS}})
	})

	It("surfaces an egress proxy that cannot pull its image (criterion 1: gate 6 named)", func() {
		r.Enforcer = &fakeEnforcer{enforcing: true, reason: "Enforcing"}
		name := "t233-egress-pull"
		Expect(k8sClient.Create(ctx, buildPolicy("t233-pol-pull", t233NS, []string{t233Allow}, nil))).To(Succeed())
		Expect(k8sClient.Create(ctx, buildLoop(name, t233NS, []string{"t233-pol-pull"}))).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, t233NS)

		// First pass: the egress proxy pod is created, not Ready, and carries
		// no failure record — the normal first start. The condition is True
		// with reason Starting and NO Event (item 2: a starting proxy is not
		// a fault), and the sandbox is held Suspended exactly as before T-233.
		reconcileLoop(name, t233NS)
		Expect(sandboxMode(name, t233NS)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"the egress proxy gate holds the sandbox Suspended (the hold itself is unchanged)")
		cond := proxyCondition(name)
		Expect(cond).NotTo(BeNil(), "the egress proxy hold must be surfaced")
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal("Starting"),
			"a proxy with no failure record is merely starting: reason Starting, not a fault")
		Expect(cond.Message).To(ContainSubstring(egressProxyPodName(name)),
			"the condition must name the not-Ready proxy")
		Expect(warningProxyEvents()).To(BeEmpty(),
			"item 2: the normal first start is not a fault — no Warning Event")

		// The kubelet reports the image cannot be pulled: the fault shape.
		setWaiting(getPod(egressProxyPodName(name)), "ImagePullBackOff",
			"Back-off pulling image \"coxswain-egress-proxy:missing\"")
		reconcileLoop(name, t233NS)

		cond = proxyCondition(name)
		Expect(cond.Reason).To(Equal("ProxyNotReady"),
			"the shape escalated into a fault: reason ProxyNotReady")
		Expect(cond.Message).To(ContainSubstring("cannot pull its image"),
			"the condition states the stable reason phrase")
		Expect(cond.Message).NotTo(ContainSubstring("Back-off"),
			"the raw kubelet message rides on the Event only, never the condition (F84c)")
		events := warningProxyEvents()
		Expect(events).To(HaveLen(1), "exactly ONE Warning Event on the escalation into the fault shape")
		Expect(events[0]).To(ContainSubstring("Back-off"),
			"the raw detail rides on the Event")
		Expect(sandboxMode(name, t233NS)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))
	})

	It("surfaces a tool proxy that is starting, then escalating (criterion 1: gate 7 named; item 2)", func() {
		r.Enforcer = &fakeEnforcer{enforcing: true, reason: "Enforcing"}
		name := "t233-tool-start"
		Expect(k8sClient.Create(ctx, buildPolicy("t233-pol-tool", t233NS, nil,
			[]coxv1alpha1.ToolSpec{t233Tool}))).To(Succeed())
		Expect(k8sClient.Create(ctx, buildLoop(name, t233NS, []string{"t233-pol-tool"}))).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, t233NS)

		// First pass: the gate runs BEFORE ensureToolProxies creates the pod
		// (same reconcile), so the condition already shows the hold with the
		// pod not yet created — "does not exist yet" is NOT a fault (item 2):
		// reason Starting, no Event, sandbox held Suspended.
		reconcileLoop(name, t233NS)
		cond := proxyCondition(name)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal("Starting"))
		Expect(cond.Message).To(ContainSubstring(toolProxyPodName(name, "gh")),
			"the condition must name the not-Ready tool proxy")
		Expect(cond.Message).To(ContainSubstring("it does not exist yet"))
		Expect(warningProxyEvents()).To(BeEmpty(),
			"item 2: the pod not existing on the gate's first read is the normal first start — no Warning Event")
		Expect(sandboxMode(name, t233NS)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))

		// Second pass: the pod exists (ensureToolProxies created it later in
		// the first pass), still not Ready and with no failure record — the
		// normal first start: "it is starting", still no Event.
		reconcileLoop(name, t233NS)
		cond = proxyCondition(name)
		Expect(cond.Reason).To(Equal("Starting"))
		Expect(cond.Message).To(ContainSubstring("it is starting"))
		Expect(warningProxyEvents()).To(BeEmpty(),
			"item 2: a starting tool proxy is the normal first start — no Warning Event")
		Expect(sandboxMode(name, t233NS)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))

		// The container crashes: the fault shape.
		setWaiting(getPod(toolProxyPodName(name, "gh")), "CrashLoopBackOff",
			"Back-off restarting failed container")
		reconcileLoop(name, t233NS)
		cond = proxyCondition(name)
		Expect(cond.Reason).To(Equal("ProxyNotReady"))
		Expect(cond.Message).To(ContainSubstring("its container is crashing"))
		Expect(warningProxyEvents()).To(HaveLen(1),
			"exactly ONE Warning Event on the escalation into the fault shape")
	})

	It("names every not-Ready proxy in ONE condition when both gates fail together (T-210 amended criterion 4)", func() {
		r.Enforcer = &fakeEnforcer{enforcing: true, reason: "Enforcing"}
		name := "t233-both"
		Expect(k8sClient.Create(ctx, buildPolicy("t233-pol-both", t233NS,
			[]string{t233Allow}, []coxv1alpha1.ToolSpec{t233Tool}))).To(Succeed())
		Expect(k8sClient.Create(ctx, buildLoop(name, t233NS, []string{"t233-pol-both"}))).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, t233NS)

		reconcileLoop(name, t233NS) // both pods created, starting, no fault yet
		setWaiting(getPod(egressProxyPodName(name)), "ImagePullBackOff", "Back-off pulling image")
		setWaiting(getPod(toolProxyPodName(name, "gh")), "CrashLoopBackOff", "Back-off restarting")
		reconcileLoop(name, t233NS)

		cond := proxyCondition(name)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal("ProxyNotReady"))
		Expect(cond.Message).To(ContainSubstring(egressProxyPodName(name)),
			"the egress proxy must be named")
		Expect(cond.Message).To(ContainSubstring(toolProxyPodName(name, "gh")),
			"the tool proxy must be named — every not-Ready proxy, not just the first")
		Expect(warningProxyEvents()).To(HaveLen(1),
			"ONE condition, ONE Event — the two gates share the surfaced hold")
		Expect(sandboxMode(name, t233NS)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))
	})

	It("clears to Ready when the proxy becomes Ready, and the sandbox runs again (criterion 3)", func() {
		r.Enforcer = &fakeEnforcer{enforcing: true, reason: "Enforcing"}
		name := "t233-clear"
		Expect(k8sClient.Create(ctx, buildPolicy("t233-pol-clear", t233NS, []string{t233Allow}, nil))).To(Succeed())
		Expect(k8sClient.Create(ctx, buildLoop(name, t233NS, []string{"t233-pol-clear"}))).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, t233NS)

		reconcileLoop(name, t233NS)
		setWaiting(getPod(egressProxyPodName(name)), "ImagePullBackOff", "Back-off pulling image")
		reconcileLoop(name, t233NS)
		Expect(proxyCondition(name).Reason).To(Equal("ProxyNotReady"))
		Expect(warningProxyEvents()).To(HaveLen(1))

		// The pod comes up: the hold clears and the sandbox is no longer held.
		markPodReady(getPod(egressProxyPodName(name)))
		reconcileLoop(name, t233NS)

		cond := proxyCondition(name)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("Ready"))
		Expect(sandboxMode(name, t233NS)).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning),
			"with every gate open the sandbox must run — the surfaced hold must not outlive the fault")
		Expect(warningProxyEvents()).To(BeEmpty(),
			"clearing the hold sends no further Event (no churn; the escalation Event was drained above)")
	})

	It("never sets the condition for a Loop that needs no egress or tool proxy (criterion 4)", func() {
		r.Enforcer = &fakeEnforcer{enforcing: true, reason: "Enforcing"}
		name := "t233-no-proxy"
		Expect(k8sClient.Create(ctx, buildLoop(name, t233NS, nil))).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, t233NS)

		reconcileLoop(name, t233NS)
		reconcileLoop(name, t233NS)

		Expect(proxyCondition(name)).To(BeNil(),
			"a Loop with no network allows and no tools never gets the condition")
		Expect(warningProxyEvents()).To(BeEmpty())
	})

	It("clears to NotRequired when the Loop no longer needs the proxies (criterion 3)", func() {
		r.Enforcer = &fakeEnforcer{enforcing: true, reason: "Enforcing"}
		name := "t233-notrequired"
		Expect(k8sClient.Create(ctx, buildPolicy("t233-pol-nr", t233NS, []string{t233Allow}, nil))).To(Succeed())
		Expect(k8sClient.Create(ctx, buildLoop(name, t233NS, []string{"t233-pol-nr"}))).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, t233NS)

		reconcileLoop(name, t233NS)
		Expect(proxyCondition(name).Status).To(Equal(metav1.ConditionTrue))

		// The allow list goes away: the egress gate no longer applies and the
		// hold must clear as NotRequired, not stay True for a gate that is gone.
		pol := &coxv1alpha1.AgentPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "t233-pol-nr", Namespace: t233NS}, pol)).To(Succeed())
		pol.Spec.Network = nil
		Expect(k8sClient.Update(ctx, pol)).To(Succeed())
		reconcileLoop(name, t233NS)

		cond := proxyCondition(name)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("NotRequired"))
	})

	It("clears to Ready — not NotRequired — for a tool-only Loop whose tool proxy is Ready (review P2)", func() {
		r.Enforcer = &fakeEnforcer{enforcing: true, reason: "Enforcing"}
		name := "t233-toolonly"
		// No network allows: the egress gate does not apply. One tool: the D41c
		// gate applies for as long as the tool exists, even when its pod is
		// Ready — the clear must then say Ready, not NotRequired, because the
		// Loop has NOT stopped requiring its tool proxies (the gate re-holds if
		// one dies again).
		Expect(k8sClient.Create(ctx, buildPolicy("t233-pol-toolonly", t233NS, nil,
			[]coxv1alpha1.ToolSpec{t233Tool}))).To(Succeed())
		Expect(k8sClient.Create(ctx, buildLoop(name, t233NS, []string{"t233-pol-toolonly"}))).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, t233NS)

		reconcileLoop(name, t233NS)
		Expect(proxyCondition(name).Reason).To(Equal("Starting"))

		markPodReady(getPod(toolProxyPodName(name, "gh")))
		reconcileLoop(name, t233NS)

		cond := proxyCondition(name)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("Ready"),
			"the Loop still requires its tool proxy — the clear is Ready, not NotRequired")
		Expect(cond.Message).To(ContainSubstring("every required proxy is Ready"))
		Expect(sandboxMode(name, t233NS)).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning),
			"a Ready tool proxy is not a hold — the sandbox must run")
		Expect(warningProxyEvents()).To(BeEmpty())
	})

	It("shows ProxyNotReady beside DNSForwarderNotReady when both gates fail during the DNS hold (T-210 amended criterion 4)", func() {
		r.Enforcer = &fakeEnforcer{enforcing: true, reason: "Enforcing"}
		name := "t233-dns-hold"
		// The dedicated gate namespace belongs to the i284b/T-210 specs' own
		// fixture; create it here so this spec is self-contained under a
		// focused run (tolerate an existing namespace).
		if err := k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: forwarderGateNamespace},
		}); err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).ToNot(HaveOccurred())
		}
		Expect(k8sClient.Create(ctx, buildPolicy("t233-pol-dns", forwarderGateNamespace,
			[]string{t233Allow}, nil))).To(Succeed())
		Expect(k8sClient.Create(ctx, buildLoop(name, forwarderGateNamespace,
			[]string{"t233-pol-dns"}))).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, forwarderGateNamespace)
		seedRunningSandbox(name, forwarderGateNamespace)

		// forwarderGateNamespace: nothing marks the forwarder Ready, so the DNS
		// hold is active; the hold must examine the gates (T-210) and surface
		// the egress hold (T-233) — both reasons show.
		reconcileLoop(name, forwarderGateNamespace)

		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: name, Namespace: forwarderGateNamespace,
		}, loop)).To(Succeed())

		dns := apimeta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.DNSForwarderNotReadyCondition)
		Expect(dns).NotTo(BeNil(), "DNSForwarderNotReady must be shown")
		Expect(dns.Status).To(Equal(metav1.ConditionTrue))

		proxy := apimeta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.ProxyNotReadyCondition)
		Expect(proxy).NotTo(BeNil(),
			"T-233: the egress proxy hold must be shown during the DNS hold, not only DNSForwarderNotReady")
		Expect(proxy.Status).To(Equal(metav1.ConditionTrue))
		Expect(proxy.Message).To(ContainSubstring(egressProxyPodName(name)))

		Expect(sandboxMode(name, forwarderGateNamespace)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"a closed gate during the hold must suspend the running sandbox")
	})

	It("clears the condition when the Loop is terminal (F84c: the condition must not outlive the work)", func() {
		r.Enforcer = &fakeEnforcer{enforcing: true, reason: "Enforcing"}
		name := "t233-terminal"
		Expect(k8sClient.Create(ctx, buildPolicy("t233-pol-term", t233NS, []string{t233Allow}, nil))).To(Succeed())
		loop := buildLoop(name, t233NS, []string{"t233-pol-term"})
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, t233NS)

		// A finished Loop with the condition recorded (the shape a Succeeded
		// Loop would leave behind if the terminal clear were missing). Re-Get
		// first: seedLoopBaseCommit bumped the Loop's resourceVersion.
		loop = &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: t233NS}, loop)).To(Succeed())
		loop.Status.Phase = "Succeeded"
		loop.Status.Conditions = []metav1.Condition{{
			Type:               coxv1alpha1.ProxyNotReadyCondition,
			Status:             metav1.ConditionTrue,
			Reason:             "ProxyNotReady",
			Message:            "the sandbox is held Suspended until every required proxy is Ready",
			LastTransitionTime: metav1.Now(),
		}}
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())

		fresh := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: t233NS}, fresh)).To(Succeed())

		r.sandboxProxyHold(ctx, fresh)

		cond := apimeta.FindStatusCondition(fresh.Status.Conditions, coxv1alpha1.ProxyNotReadyCondition)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("LoopTerminal"))
		Expect(warningProxyEvents()).To(BeEmpty(),
			"the terminal clear sends no Event")
	})
})
