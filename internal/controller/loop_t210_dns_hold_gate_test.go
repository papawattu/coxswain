package controller

// T-210: a running agent must not be stopped by other gates while the DNS
// forwarder is not Ready.
//
// The bug: ensureSandbox's DNS hold returned (requeue 1s) BEFORE the
// CreateOrUpdate that evaluates sandboxSuspendedByGate, so during a hold NO
// gate was examined and a running sandbox was never suspended — even when the
// enforcement engine (or any other gate) had gone away. T-204 makes this more
// common: it replaces the forwarder on every name-list change, so the
// forwarder is transiently not Ready and the hold fires while the agent runs.
//
// The fix examines the gates inside the hold and suspends a running sandbox
// when a gate is closed, so the agent is stopped fail-closed even while the
// forwarder is not Ready.
//
// These specs run in forwarderGateNamespace, where nothing marks the forwarder
// pod Ready (suite_test.go: the create interceptor and the background marker
// both skip it), so the hold is active for the whole spec. The two specs
// together isolate the enforcement gate (D30): with the engine enforcing the
// running sandbox is left alone (a hold with open gates does not stop the
// agent — criterion 3), and with enforcement gone it is suspended (criterion 2).
// The Loop carries no endpointSecretRef, so the model/egress/tool proxy gates
// do not apply; ensureAgentNetPolBeforeSandbox runs before the hold, so the
// agent netpol exists and that gate is open. Enforcement is the only closed
// gate, so a suspension can only come from it.

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/cni"
)

var _ = Describe("T-210: the DNS hold does not blind the other gates", func() {
	var ctx context.Context
	var r *LoopReconciler
	var recorder *record.FakeRecorder

	const (
		t210NS         = forwarderGateNamespace
		t210Repo       = "http://gitea.samples.svc:3000/samples/gocli.git"
		t210Model      = "test-model"
		t210Image      = "docker.io/library/golang:1.26"
		t210SecretName = "t210-creds"
	)

	buildLoop := func(name string) *coxv1alpha1.Loop {
		return &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: t210NS},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      "t210 dns hold gate",
				Workspace: coxv1alpha1.Workspace{Repo: t210Repo, Ref: loopRef},
				Agent: coxv1alpha1.AgentConfig{
					Image: t210Image,
					Model: t210Model,
					// No endpointSecretRef / ModelEndpoint: no model, so the
					// D35a / I42b / D41c proxy gates do not apply and the
					// enforcement gate is the only one under test.
				},
			},
		}
	}

	// buildLoopWithEndpoint is buildLoop plus a model endpoint, so the D35a
	// model-proxy gate applies. Criterion 4 needs a second closed gate whose
	// reason the old short-circuit hid behind the enforcement gate.
	buildLoopWithEndpoint := func(name string) *coxv1alpha1.Loop {
		l := buildLoop(name)
		l.Spec.Agent.EndpointSecretRef = t210SecretName
		l.Spec.Agent.ModelEndpoint = "fake-model:8000"
		return l
	}

	// seedRunningSandbox pre-creates the Loop's sandbox as Running, the shape a
	// live agent leaves behind (the adoption spec's pattern). It carries no
	// desired-phase annotation, so the S4 recycle step does not delete it.
	seedRunningSandbox := func(name string) {
		sb := &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: sandboxName(name), Namespace: t210NS},
			Spec: sandboxv1beta1.SandboxSpec{
				OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					PodTemplate: sandboxv1beta1.PodTemplate{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: agentContainerName, Image: t210Image, Command: []string{"sh", "-c", sleepInfinity}},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, sb)).To(Succeed())
	}

	sandboxMode := func(name string) sandboxv1beta1.SandboxOperatingMode {
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: sandboxName(name), Namespace: t210NS,
		}, sb)).To(Succeed())
		return sb.Spec.OperatingMode
	}

	reconcileLoop := func(name string) {
		_, err := r.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: name, Namespace: t210NS},
		})
		Expect(err).ToNot(HaveOccurred())
	}

	BeforeEach(func() {
		ctx = context.Background()
		recorder = record.NewFakeRecorder(64)
		r = &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  recorder,
		}
		_ = k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: t210NS}})
	})

	It("suspends a running sandbox when enforcement goes away during the hold (T-210 criterion 2)", func() {
		// Enforcement is GONE: the engine is not enforcing and AllowUnenforced
		// is not set, so the D30 gate is closed.
		r.Enforcer = &fakeEnforcer{enforcing: false, reason: "NotEnforcing"}

		name := "t210-enforce-gone"
		Expect(k8sClient.Create(ctx, buildLoop(name))).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, t210NS)
		seedRunningSandbox(name)

		// The forwarder pod is created not Ready (nothing marks it Ready in
		// forwarderGateNamespace), so the DNS hold is active. The hold must
		// still examine the gates and suspend the running sandbox.
		reconcileLoop(name)

		Expect(sandboxMode(name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"T-210: a running sandbox must be suspended when a gate closes during the DNS hold, "+
				"not left Running because the hold returned before the gates were examined")
	})

	It("leaves a running sandbox Running when every gate is open during the hold (T-210 criterion 3)", func() {
		// Enforcement is present: every gate is open, so the hold must NOT
		// stop the agent. A short hold with open gates is not a suspension.
		r.Enforcer = &fakeEnforcer{enforcing: true, reason: "Enforcing"}

		name := "t210-gates-open"
		Expect(k8sClient.Create(ctx, buildLoop(name))).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, t210NS)
		seedRunningSandbox(name)

		reconcileLoop(name)

		Expect(sandboxMode(name)).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning),
			"T-210: a hold with every gate open must not stop a running agent (no needless suspension)")
	})

	It("shows both reasons when enforcement and the model proxy fail together (T-210 criterion 4)", func() {
		// Two gates are closed at once: enforcement is gone (D30) AND the model
		// proxy never came up (D35a). Before T-210 the gate evaluation
		// short-circuited on the first closed gate, so the model-proxy reason
		// behind enforcement was never surfaced — the Loop showed only
		// PolicyEnforced. The fix evaluates every gate, so both reasons show.
		r.Enforcer = &fakeEnforcer{enforcing: false, reason: "NotEnforcing"}

		name := "t210-two-gates"
		// The model-proxy shape: an endpoint secret, and a proxy that never comes
		// up (no Ready proxy pod exists in this namespace), so D35a is closed.
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: t210SecretName, Namespace: t210NS},
			StringData: map[string]string{
				modelAPIKey:  "key",
				modelBaseURL: "http://fake-model:8000",
			},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, buildLoopWithEndpoint(name))).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, t210NS)
		seedRunningSandbox(name)

		reconcileLoop(name)

		// The sandbox is suspended (a gate is closed during the hold) ...
		Expect(sandboxMode(name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"a closed gate during the hold must suspend the running sandbox")

		// ... and the Loop shows BOTH reasons, not only the first.
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: t210NS}, loop)).To(Succeed())

		pol := apimeta.FindStatusCondition(loop.Status.Conditions, PolicyEnforcedCondition)
		Expect(pol).NotTo(BeNil(), "PolicyEnforced must be shown")
		Expect(pol.Status).To(Equal(metav1.ConditionFalse),
			"enforcement is gone, so PolicyEnforced must be False")

		proxy := apimeta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.ModelProxyNotReadyCondition)
		Expect(proxy).NotTo(BeNil(),
			"T-210 criterion 4: the model-proxy reason must be shown even though enforcement ")
		Expect(proxy.Status).To(Equal(metav1.ConditionTrue),
			"the model proxy never came up, so ModelProxyNotReady must be True")
	})

	It("suspends a running sandbox when the clone gate is closed during the hold (T-210 AC1, gate 11)", func() {
		// The clone gate is closed: baseCommit is not yet pinned (the clone has
		// not completed), so cloneGateSuspended holds fail-closed. Enforcement
		// is enforcing and every other gate is open, so this suspension can
		// only come from the clone gate.
		r.Enforcer = &fakeEnforcer{enforcing: true, reason: "Enforcing"}

		name := "t210-clone-gate"
		Expect(k8sClient.Create(ctx, buildLoop(name))).To(Succeed())
		// baseCommit is deliberately NOT seeded: an empty baseCommit is the
		// "clone not pinned" state the clone gate holds on (fail-closed).
		seedRunningSandbox(name)

		reconcileLoop(name)

		Expect(sandboxMode(name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"T-210 AC1: the clone gate must be examined during the DNS hold; a running "+
				"sandbox with an unpinned clone is suspended fail-closed, not left Running")
	})

	It("suspends a running sandbox when the CNI gate is closed during the hold (T-210 AC1, gate 12)", func() {
		// The CNI gate is closed: the prober reports CNIUnenforced, so the
		// network layer does not police egress and the sandbox is held
		// Suspended (fail-closed). Enforcement is enforcing, the clone is
		// pinned, and every other gate is open, so this suspension can only
		// come from the CNI gate.
		r.Enforcer = &fakeEnforcer{enforcing: true, reason: "Enforcing"}
		prober := cni.NewFakeProber()
		prober.SetResult(cni.CNIProbeResult{Reason: cni.ReasonCNIUnenforced})
		r.CNIProber = prober

		name := "t210-cni-gate"
		Expect(k8sClient.Create(ctx, buildLoop(name))).To(Succeed())
		seedLoopBaseCommit(ctx, k8sClient, name, t210NS)
		seedRunningSandbox(name)

		reconcileLoop(name)

		Expect(sandboxMode(name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"T-210 AC1: the CNI gate must be examined during the DNS hold; a running "+
				"sandbox with a non-enforcing CNI is suspended fail-closed, not left Running")
	})
})
