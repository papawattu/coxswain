// Copyright 2026 papawattu.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"context"
	"errors"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/proxy"
)

// t191Hold is a configuration that the user breaks and repairs while the Loop runs.
type t191Hold struct {
	condition string
	use       func(*coxv1alpha1.LoopSpec)
	counted   time.Duration // the part of the hold in which the agent still runs
	create    func(l *t191Loop)
	breakIt   func(l *t191Loop)
	repair    func(l *t191Loop)
}

func t191Policy(ns string, exec ...string) *coxv1alpha1.AgentPolicy {
	return &coxv1alpha1.AgentPolicy{ObjectMeta: metav1.ObjectMeta{Name: "t191", Namespace: ns}, Spec: coxv1alpha1.AgentPolicySpec{Exec: exec}}
}

func t191SetExec(ns string, exec ...string) {
	GinkgoHelper()
	p := &coxv1alpha1.AgentPolicy{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "t191"}, p)).To(Succeed())
	p.Spec.Exec = exec
	Expect(k8sClient.Update(ctx, p)).To(Succeed())
}

func t191Secret(ns string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "t191", Namespace: ns, Labels: map[string]string{secretUsableLabel: "true"}}}
}

// t191Loop is a Loop that the operator itself moves; the spec moves the clock.
type t191Loop struct {
	r     *LoopReconciler
	key   types.NamespacedName
	name  string // for the output
	clock time.Time
}

func newT191Loop(name string, hold t191Hold, budget coxv1alpha1.BudgetConfig, mutate ...func(*coxv1alpha1.LoopSpec)) *t191Loop {
	GinkgoHelper()
	l := &t191Loop{key: types.NamespacedName{Namespace: "t191-" + nowSuffix(), Name: "held"}, name: name, clock: time.Now().Truncate(time.Second)}
	l.r, _ = b2NewReconcilerWithRecorder()
	l.r.Recorder = nil
	l.r.SecretOptInRequired = true
	l.r.AllowUnenforced = true // envtest has no engine; without this the sandbox never runs
	l.r.now = func() metav1.Time { return metav1.NewTime(l.clock) }
	Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: l.key.Namespace}})).To(Succeed())
	hold.create(l)
	spec := coxv1alpha1.LoopSpec{Goal: loopGoal, Workspace: testWorkspace(), Budget: &budget}
	hold.use(&spec)
	for _, m := range mutate {
		m(&spec)
	}
	Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: l.key.Name, Namespace: l.key.Namespace}, Spec: spec})).To(Succeed())
	seedLoopBaseCommit(ctx, k8sClient, l.key.Name, l.key.Namespace)
	return l
}

func (l *t191Loop) sandbox() sandboxv1beta1.SandboxOperatingMode {
	sb := &sandboxv1beta1.Sandbox{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: l.key.Namespace, Name: sandboxName(l.key.Name)}, sb); err != nil {
		return "none"
	}
	return sb.Spec.OperatingMode
}

// pass moves the clock and runs one reconcile.
func (l *t191Loop) pass(step string, d time.Duration) *coxv1alpha1.Loop {
	GinkgoHelper()
	l.clock = l.clock.Add(d)
	_, err := l.r.Reconcile(ctx, reconcile.Request{NamespacedName: l.key})
	Expect(err).NotTo(HaveOccurred())
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, l.key, loop)).To(Succeed())
	GinkgoWriter.Printf("T191 %s: %s +%s phase=%s activeSeconds=%d tokens=%d sandbox=%s\n", l.name, step, d,
		loop.Status.Phase, loop.Status.Budget.ActiveSeconds, loop.Status.Budget.PromptTokens, l.sandbox())
	return loop
}

// work lets the Loop work for 50 minutes.
func (l *t191Loop) work() {
	GinkgoHelper()
	l.pass("start", 0)
	l.pass("start", 0)
	loop := l.pass("works", 50*time.Minute)
	Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
	Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3000), "control")
	Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning), "control: the agent runs")
}

// proxyReady plays the kubelet for the model proxy, which the sandbox waits for.
func (l *t191Loop) proxyReady() {
	GinkgoHelper()
	pod := &corev1.Pod{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: l.key.Namespace, Name: proxyPodName(l.key.Name)}, pod)).To(Succeed())
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
	pod.Status.PodIP = "127.0.0.1"
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

func (l *t191Loop) condition(conditionType string) metav1.Condition {
	GinkgoHelper()
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, l.key, loop)).To(Succeed())
	c := meta.FindStatusCondition(loop.Status.Conditions, conditionType)
	Expect(c).NotTo(BeNil())
	return *c
}

func (l *t191Loop) message(conditionType string) string {
	GinkgoHelper()
	return l.condition(conditionType).Message
}

func (l *t191Loop) suspend(on bool) {
	GinkgoHelper()
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, l.key, loop)).To(Succeed())
	loop.Spec.Suspend = on // what cox pause and cox resume set
	Expect(k8sClient.Update(ctx, loop)).To(Succeed())
}

var _ = Describe("T-191: the time of a hold for a wrong configuration is not active time", func() {
	invalidPolicy := t191Hold{
		condition: "PolicyValid",
		use:       func(s *coxv1alpha1.LoopSpec) { s.PolicyRefs = []string{"t191"} },
		create: func(l *t191Loop) {
			Expect(k8sClient.Create(ctx, t191Policy(l.key.Namespace, runnerShellPath))).To(Succeed())
		},
		breakIt: func(l *t191Loop) { t191SetExec(l.key.Namespace, "/usr/bin/git") },
		repair:  func(l *t191Loop) { t191SetExec(l.key.Namespace, runnerShellPath) },
	}
	missingSecret := t191Hold{
		condition: coxv1alpha1.SecretsUsableCondition,
		use:       func(s *coxv1alpha1.LoopSpec) { s.Workspace.GitCredentialSecret = "t191" },
		counted:   time.Minute,
		create:    func(l *t191Loop) { Expect(k8sClient.Create(ctx, t191Secret(l.key.Namespace))).To(Succeed()) },
		breakIt:   func(l *t191Loop) { Expect(k8sClient.Delete(ctx, t191Secret(l.key.Namespace))).To(Succeed()) },
		repair:    func(l *t191Loop) { Expect(k8sClient.Create(ctx, t191Secret(l.key.Namespace))).To(Succeed()) },
	}

	nothing := func(*t191Loop) {}
	unknownHarness := t191Hold{
		condition: coxv1alpha1.RunnerAvailableCondition,
		use: func(s *coxv1alpha1.LoopSpec) {
			s.Agent.Harness = "t191"
			s.Agent.EndpointSecretRef = "t191-model"
			s.Agent.ModelEndpoint = p2dModelEndpoint
		},
		counted: time.Minute,
		create: func(l *t191Loop) {
			model := t191Secret(l.key.Namespace)
			model.Name = "t191-model"
			Expect(k8sClient.Create(ctx, model)).To(Succeed())
			l.r.AgentHarnesses = map[string]string{"t191": runnerImage}
		},
		breakIt: func(l *t191Loop) { l.r.AgentHarnesses = nil },
		repair:  func(l *t191Loop) { l.r.AgentHarnesses = map[string]string{"t191": runnerImage} },
	}
	noModel := t191Hold{
		condition: "ModelConfigValid",
		use:       func(s *coxv1alpha1.LoopSpec) { s.Agent.Image = runnerImage },
		counted:   time.Minute,
		create:    nothing,
		breakIt:   func(l *t191Loop) { l.r.RunnerImage = runnerImage },
		repair:    func(l *t191Loop) { l.r.RunnerImage = "" },
	}
	setScratchLimit := func(limit string) func(l *t191Loop) {
		return func(l *t191Loop) {
			GinkgoHelper()
			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, l.key, loop)).To(Succeed())
			loop.Spec.Verify.Resources = &corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse(limit)}}
			Expect(k8sClient.Update(ctx, loop)).To(Succeed())
		}
	}
	scratchTooLarge := t191Hold{
		condition: coxv1alpha1.VerifyScratchValidCondition,
		use:       func(s *coxv1alpha1.LoopSpec) { s.Verify.TmpSizeLimit = "1Gi" },
		counted:   time.Minute,
		create:    nothing,
		breakIt:   setScratchLimit("512Mi"),
		repair:    setScratchLimit("2Gi"),
	}

	DescribeTable("a running Loop goes on after the repair",
		func(name string, hold t191Hold, action coxv1alpha1.BudgetExceededAction, stopped coxv1alpha1.LoopPhase) {
			l := newT191Loop(name, hold, coxv1alpha1.BudgetConfig{MaxWallClock: "1h", OnExceeded: action})
			if hold.condition == coxv1alpha1.RunnerAvailableCondition {
				l.pass("start", 0)
				l.proxyReady()
			}
			l.work()
			hold.breakIt(l)
			l.pass("held", 0)
			loop := l.pass("held", time.Minute)
			Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended), "the operator stops the agent")
			Expect(l.message(hold.condition)).To(HaveSuffix(". The operator stopped the agent; the phase Planning starts again after the repair"))
			version := loop.ResourceVersion
			for range 3 {
				loop := l.pass("held", time.Hour)
				Expect(conditionFalseAny(loop, hold.condition)).To(BeTrue(), "control: the Loop is held")
				Expect(loop.ResourceVersion).To(Equal(version), "a pass without news writes nothing")
			}
			hold.repair(l)
			loop = l.pass("repaired", 5*time.Minute)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning), "the Loop goes on")
			Expect(loop.Status.ConfigurationHold).To(BeNil())
			Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning))
			Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3000+hold.counted.Seconds()), "without the time after the agent was stopped")

			// The budget still ends the Loop at one hour of active time.
			loop = l.pass("works", 9*time.Minute-hold.counted)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning), "59 of 60 minutes used")
			loop = l.pass("works", time.Minute)
			Expect(loop.Status.Phase).To(Equal(stopped), "the budget is used up")
		},
		Entry("invalid policy, onExceeded Pause", "policy/Pause", invalidPolicy, coxv1alpha1.BudgetExceededActionPause, coxv1alpha1.LoopPhasePaused),
		Entry("invalid policy, onExceeded Fail", "policy/Fail", invalidPolicy, coxv1alpha1.BudgetExceededActionFail, coxv1alpha1.LoopPhaseFailed),
		Entry("missing Secret, onExceeded Pause", "Secret/Pause", missingSecret, coxv1alpha1.BudgetExceededActionPause, coxv1alpha1.LoopPhasePaused),
		Entry("missing Secret, onExceeded Fail", "Secret/Fail", missingSecret, coxv1alpha1.BudgetExceededActionFail, coxv1alpha1.LoopPhaseFailed),
		Entry("unknown harness", "harness", unknownHarness, coxv1alpha1.BudgetExceededActionPause, coxv1alpha1.LoopPhasePaused),
		Entry("no model endpoint", "model", noModel, coxv1alpha1.BudgetExceededActionPause, coxv1alpha1.LoopPhasePaused),
		Entry("scratch size above the limit", "scratch", scratchTooLarge, coxv1alpha1.BudgetExceededActionPause, coxv1alpha1.LoopPhasePaused),
	)

	It("the agent does not run on without its token limit", func() {
		limit := int64(1000)
		used := int64(0) // the first reading is the baseline
		l := newT191Loop("Secret/tokens", missingSecret, coxv1alpha1.BudgetConfig{MaxTokens: &limit, OnExceeded: coxv1alpha1.BudgetExceededActionPause},
			func(s *coxv1alpha1.LoopSpec) {
				s.Agent.EndpointSecretRef = "t191-model"
				s.Agent.ModelEndpoint = p2dModelEndpoint
			})
		model := t191Secret(l.key.Namespace)
		model.Name = "t191-model"
		model.StringData = map[string]string{modelAPIKey: "t191-dummy", modelBaseURL: p2dModelEndpoint}
		Expect(k8sClient.Create(ctx, model)).To(Succeed())
		l.r.readProxyUsage = func(context.Context, *coxv1alpha1.Loop) (proxy.Reading, error) {
			return proxy.Reading{BootID: "t191", PromptTokens: used, Requests: 1}, nil
		}
		l.pass("start", 0)
		l.proxyReady()
		l.pass("start", 0)
		used = 900
		l.work()

		missingSecret.breakIt(l)
		l.pass("held", 0)
		used = 5000 // the proxy counts what the agent uses during the hold
		l.pass("held", time.Minute)
		loop := l.pass("held", time.Hour)
		Expect(loop.Status.Budget.PromptTokens).To(BeEquivalentTo(900), "control: nothing reads the usage during the hold")
		Expect(conditionTruePresent(loop, coxv1alpha1.BudgetExceededCondition)).To(BeFalse(), "control: nothing checks the limit during the hold")
		duringHold := l.sandbox()

		missingSecret.repair(l)
		loop = l.pass("repaired", 0)
		Expect(loop.Status.Budget.PromptTokens).To(BeEquivalentTo(5000), "control: the agent used more than its limit")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePaused), "control: the limit works again after the repair")
		Expect(duringHold).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended), "the agent must not run while its limit is not checked")
	})

	DescribeTable("the workaround for the release notes: pause, repair, resume",
		func(name string, hold t191Hold) {
			l := newT191Loop(name, hold, coxv1alpha1.BudgetConfig{MaxWallClock: "1h", OnExceeded: coxv1alpha1.BudgetExceededActionFail})
			l.work()
			hold.breakIt(l)
			l.pass("held", 0)
			l.pass("held", time.Minute)
			l.pass("held", 3*time.Hour)
			l.suspend(true)
			l.pass("held, cox pause", 0)
			l.pass("held, cox pause", time.Minute)
			hold.repair(l)
			loop := l.pass("repaired", 0)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePaused))
			l.suspend(false)
			loop = l.pass("cox resume", time.Minute)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning), "the Loop goes on")
			Expect(loop.Status.Budget.ActiveSeconds).To(BeNumerically("<=", 3060), "without the hold")
		},
		Entry("invalid policy", "policy/cox pause", invalidPolicy),
		Entry("missing Secret", "Secret/cox pause", missingSecret),
	)

	DescribeTable("the advice for users: pause the Loop before the configuration changes",
		func(name string, hold t191Hold) {
			l := newT191Loop(name, hold, coxv1alpha1.BudgetConfig{MaxWallClock: "1h", OnExceeded: coxv1alpha1.BudgetExceededActionFail})
			l.work()
			l.suspend(true)
			loop := l.pass("cox pause", 0)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePaused))
			Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))

			hold.breakIt(l)
			for _, d := range []time.Duration{0, time.Minute, 3 * time.Hour} {
				loop = l.pass("paused and held", d)
				Expect(loop.Status.ConfigurationHold).To(BeNil(), "the clock is stopped by the pause")
				Expect(conditionFalseAny(loop, hold.condition)).To(BeTrue(), "control: the Loop is held")
				Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePaused))
				Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended), "the agent stays stopped")
			}
			hold.repair(l)
			loop = l.pass("repaired", time.Minute)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePaused))
			Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))

			l.suspend(false)
			loop = l.pass("cox resume", 0)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning), "the Loop goes on")
			Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning))
			Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3000), "without the hold")
			loop = l.pass("works", 9*time.Minute)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
			Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3540), "the clock runs again")
		},
		Entry("invalid policy", "policy/pause first", invalidPolicy),
		Entry("missing Secret", "Secret/pause first", missingSecret),
	)

	pauseAtOneHour := coxv1alpha1.BudgetConfig{MaxWallClock: "1h", OnExceeded: coxv1alpha1.BudgetExceededActionPause}

	It("a Secret that is replaced within a minute does not stop the agent", func() {
		l := newT191Loop("Secret/replaced", missingSecret, pauseAtOneHour)
		l.work()
		missingSecret.breakIt(l)
		l.pass("held", 0)
		Expect(l.message(missingSecret.condition)).To(HaveSuffix(". The operator stops the agent when this lasts longer than 1m0s"))
		l.clock = l.clock.Add(20 * time.Second)
		res, err := l.r.Reconcile(ctx, reconcile.Request{NamespacedName: l.key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(40*time.Second), "the operator comes back when the minute ends")
		l.pass("held", 39*time.Second)
		Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning))
		missingSecret.repair(l)
		loop := l.pass("repaired", 0)
		Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning))
		Expect(loop.Status.ConfigurationHold).To(BeNil())
		Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3059), "the agent worked all the time")
	})

	It("one cause after the other is one hold", func() {
		both := invalidPolicy
		both.use = func(s *coxv1alpha1.LoopSpec) { invalidPolicy.use(s); missingSecret.use(s) }
		both.create = func(l *t191Loop) { invalidPolicy.create(l); missingSecret.create(l) }
		l := newT191Loop("policy, then Secret", both, pauseAtOneHour)
		l.work()
		invalidPolicy.breakIt(l)
		missingSecret.breakIt(l)
		l.pass("held for the policy", 0)
		l.pass("held for the policy", time.Hour)
		invalidPolicy.repair(l)
		l.pass("held for the Secret", time.Hour)
		Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))
		missingSecret.repair(l)
		loop := l.pass("repaired", time.Hour)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
		Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3000))
	})

	DescribeTable("the API server gives an error: the agent goes on, the time counts, and the condition says so",
		func(name string, hold t191Hold, reason string, fails func(client.Object) bool) {
			l := newT191Loop(name, hold, pauseAtOneHour)
			l.work()
			good := l.r.Client
			broken, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			l.r.Client = interceptor.NewClient(broken, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if fails(obj) {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return c.Get(ctx, key, obj, opts...)
			}})
			l.r.apiReader = l.r.Client
			l.pass("API error", 0)
			l.pass("API error", 5*time.Minute)
			Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning), "the agent goes on")
			c := l.condition(hold.condition)
			Expect(c.Status).To(Equal(metav1.ConditionUnknown))
			Expect(c.Reason).To(Equal(reason))
			Expect(c.Message).To(ContainSubstring("boom"))

			l.r.Client, l.r.apiReader = good, good
			loop := l.pass("API works", 0)
			Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3300), "the time counts")
			Expect(l.condition(hold.condition).Status).To(Equal(metav1.ConditionTrue))
		},
		Entry("policy", "policy/API error", invalidPolicy, policyReadFailedReason, func(o client.Object) bool { _, ok := o.(*coxv1alpha1.AgentPolicy); return ok }),
		Entry("Secret", "Secret/API error", missingSecret, coxv1alpha1.SecretsUsableReasonSecretReadFailed, func(o client.Object) bool { return o.GetObjectKind().GroupVersionKind().Kind == "Secret" }),
	)

	It("a failed suspend and a failed status write are repeated, and no time is lost", func() {
		l := newT191Loop("Secret/failed writes", missingSecret, pauseAtOneHour)
		l.work()
		good := l.r.Client
		direct, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		failSuspend, failStatus := false, false
		l.r.Client = interceptor.NewClient(direct, interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*sandboxv1beta1.Sandbox); ok && failSuspend {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return c.Update(ctx, obj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if failStatus {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
		})
		missingSecret.breakIt(l)
		l.pass("held", 0)
		failStatus = true
		l.pass("status write fails", time.Minute)
		Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning), "nothing is recorded, so the agent goes on")
		failStatus, failSuspend = false, true
		l.pass("suspend fails", 10*time.Second)
		Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning), "control")
		failSuspend = false
		l.pass("suspend works", 0)
		Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))
		l.r.Client = good
		missingSecret.repair(l)
		loop := l.pass("repaired", time.Hour)
		Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3070))
	})

	DescribeTable("a failed status write at the end of the hold does not count the hold",
		func(name string, hold t191Hold) {
			l := newT191Loop(name, hold, coxv1alpha1.BudgetConfig{MaxWallClock: "1h", OnExceeded: coxv1alpha1.BudgetExceededActionFail})
			l.work()
			hold.breakIt(l)
			l.pass("held", 0)
			l.pass("held", time.Minute)
			Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended), "control")
			good := l.r.Client
			direct, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			failAll, failed := true, 0
			l.r.Client = interceptor.NewClient(direct, interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if _, ok := obj.(*coxv1alpha1.Loop); ok && (failAll || l.sandbox() == sandboxv1beta1.SandboxOperatingModeRunning) {
						failed++
						return apierrors.NewInternalError(errors.New("boom"))
					}
					return c.SubResource(sub).Update(ctx, obj, opts...)
				},
			})
			brokenPass := func(d time.Duration) {
				l.clock = l.clock.Add(d)
				_, err := l.r.Reconcile(ctx, reconcile.Request{NamespacedName: l.key})
				GinkgoWriter.Printf("T191 %s: pass with failed writes: %v, %d failed, sandbox=%s\n", name, err, failed, l.sandbox())
			}
			hold.repair(l)
			brokenPass(3 * time.Hour)
			Expect(failed).To(BeNumerically(">", 0), "control")
			Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended), "the end of the hold is not recorded, so the agent does not start")

			failAll, failed = false, 0
			brokenPass(0)
			Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning), "control: the agent starts")
			Expect(failed).To(BeNumerically(">", 0), "control: the last status write of the pass fails")

			l.r.Client = good
			loop := l.pass("repaired", 0)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning), "the Loop goes on")
			Expect(loop.Status.ConfigurationHold).To(BeNil())
			Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3000+hold.counted.Seconds()), "without the hold")
		},
		Entry("invalid policy", "policy/failed end", invalidPolicy),
		Entry("missing Secret", "Secret/failed end", missingSecret),
	)

	DescribeTable("an API error after the stop keeps the hold",
		func(name string, hold t191Hold, reason string, fails func(client.Object) bool) {
			l := newT191Loop(name, hold, pauseAtOneHour)
			l.work()
			hold.breakIt(l)
			l.pass("held", 0)
			l.pass("held", time.Minute)
			Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended), "control")
			good := l.r.Client
			broken, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			l.r.Client = interceptor.NewClient(broken, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if fails(obj) {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return c.Get(ctx, key, obj, opts...)
			}})
			l.r.apiReader = l.r.Client
			l.pass("API error", time.Hour)
			l.pass("API error", time.Hour)
			Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))
			c := l.condition(hold.condition)
			Expect(c.Reason).To(Equal(reason), "control")
			Expect(c.Message).To(HaveSuffix(". The operator stopped the agent; the phase Planning starts again after the repair"))

			l.r.Client, l.r.apiReader = good, good
			hold.repair(l)
			loop := l.pass("repaired", time.Hour)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning), "the Loop goes on")
			Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3000+hold.counted.Seconds()), "the agent did not work")
		},
		Entry("policy", "policy/error after stop", invalidPolicy, policyReadFailedReason, func(o client.Object) bool { _, ok := o.(*coxv1alpha1.AgentPolicy); return ok }),
		Entry("Secret", "Secret/error after stop", missingSecret, coxv1alpha1.SecretsUsableReasonSecretReadFailed, func(o client.Object) bool { return o.GetObjectKind().GroupVersionKind().Kind == "Secret" }),
	)

	It("an invalid policy stops the agent also when the status write fails", func() {
		l := newT191Loop("policy/failed write", invalidPolicy, pauseAtOneHour)
		l.work()
		direct, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		l.r.Client = interceptor.NewClient(direct, interceptor.Funcs{
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return apierrors.NewInternalError(errors.New("boom"))
			},
		})
		invalidPolicy.breakIt(l)
		l.pass("status write fails", 0)
		Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))
	})

	It("the time before the hold counts when a cluster gate had stopped the agent already", func() {
		l := newT191Loop("Secret/gate", missingSecret, pauseAtOneHour)
		l.work()
		l.r.AllowUnenforced = false
		l.pass("gate", 0)
		Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended), "control")
		missingSecret.breakIt(l)
		loop := l.pass("held", 5*time.Minute)
		Expect(l.message(missingSecret.condition)).NotTo(ContainSubstring("The operator stop"), "the hold did not stop the agent")
		Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3300), "the wait for the cluster counts")
		l.pass("held", time.Hour)
		missingSecret.repair(l)
		loop = l.pass("repaired", 0)
		Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3300), "the hold does not")
	})

	It("a finished Loop records no hold and gains no time", func() {
		l := newT191Loop("Secret/finished", missingSecret, pauseAtOneHour)
		l.work()
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, l.key, loop)).To(Succeed())
		loop.Status.Phase = coxv1alpha1.LoopPhaseFailed
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		missingSecret.breakIt(l)
		l.pass("held", time.Hour)
		loop = l.pass("held", time.Hour)
		Expect(l.condition(missingSecret.condition).Status).To(Equal(metav1.ConditionFalse), "control")
		Expect(loop.Status.ConfigurationHold).To(BeNil())
		Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3000))
	})

	It("a Secret that is missing after a read error still gives its Warning", func() {
		l := newT191Loop("Secret/Warning", missingSecret, pauseAtOneHour)
		l.work()
		recorder := record.NewFakeRecorder(64)
		l.r.Recorder = recorder
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, l.key, loop)).To(Succeed())
		setCondition(loop, coxv1alpha1.SecretsUsableCondition, metav1.ConditionUnknown, coxv1alpha1.SecretsUsableReasonSecretReadFailed, "boom")
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		missingSecret.breakIt(l)
		l.pass("held", 0)
		l.pass("held", time.Second)
		warnings := 0
		for len(recorder.Events) > 0 {
			if strings.Contains(<-recorder.Events, coxv1alpha1.SecretsUsableReasonSecretNotFound) {
				warnings++
			}
		}
		Expect(warnings).To(Equal(1))
	})

	DescribeTable("the pod that the operator stops gives no Event and uses no attempt",
		func(name string, hold t191Hold) {
			l := newT191Loop(name, hold, pauseAtOneHour)
			l.clock = l.clock.Add(-51 * time.Minute) // the pod is deleted in real time
			l.work()
			recorder := record.NewFakeRecorder(64)
			l.r.Recorder = recorder
			key := types.NamespacedName{Namespace: l.key.Namespace, Name: sandboxName(l.key.Name)}
			sb := &sandboxv1beta1.Sandbox{}
			Expect(k8sClient.Get(ctx, key, sb)).To(Succeed())
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Finalizers: []string{"coxswain.io/t191"},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sb, sandboxv1beta1.GroupVersion.WithKind("Sandbox"))}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: agentContainerName, Image: s3StandinImage}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Get(ctx, key, pod)).To(Succeed())
				pod.Finalizers = nil
				Expect(k8sClient.Update(ctx, pod)).To(Succeed())
			})
			hold.breakIt(l)
			l.pass("held", 0)
			l.pass("held", time.Minute)
			Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended), "control")
			// The agent-sandbox controller deletes the pod, and the agent ends without a claim.
			Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
			Expect(k8sClient.Get(ctx, key, pod)).To(Succeed())
			pod.Status.Phase = corev1.PodFailed
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: agentContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 143}}}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			hold.repair(l)
			loop := l.pass("repaired, the old pod is still there", 0)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
			if loop.Status.Agent != nil {
				Expect(loop.Status.Agent.InfraAttempts).To(BeZero())
			}
			for len(recorder.Events) > 0 {
				Expect(<-recorder.Events).NotTo(ContainSubstring(sandboxPodDeletedEventReason))
			}
		},
		Entry("invalid policy", "policy/pod", invalidPolicy),
		Entry("missing Secret", "Secret/pod", missingSecret),
	)

	DescribeTable("a hold in a phase without an agent run",
		func(name string, phase coxv1alpha1.LoopPhase, reason string, active int) {
			l := newT191Loop(name, missingSecret, pauseAtOneHour)
			l.work()
			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, l.key, loop)).To(Succeed())
			loop.Status.Phase = phase
			if reason != "" {
				setCondition(loop, string(phase), metav1.ConditionTrue, reason, "held")
			}
			Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
			job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "check", Namespace: l.key.Namespace}, Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "check", Image: s3StandinImage}}}}}}
			Expect(controllerutil.SetControllerReference(loop, job, k8sClient.Scheme())).To(Succeed())
			Expect(k8sClient.Create(ctx, job)).To(Succeed())

			missingSecret.breakIt(l)
			l.pass("held", time.Minute)
			l.pass("held", time.Minute)
			loop = l.pass("held", time.Hour)
			Expect(loop.Status.Phase).To(Equal(phase))
			Expect(l.message(missingSecret.condition)).To(HaveSuffix(". The operator stopped the agent"))
			Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(active))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(Succeed())
			Expect(job.DeletionTimestamp).To(BeNil(), "the Job goes on")
		},
		Entry("Verifying", "Secret/Verifying", coxv1alpha1.LoopPhaseVerifying, "", 3120),
		Entry("AwaitingApproval", "Secret/AwaitingApproval", coxv1alpha1.LoopPhaseAwaitingApproval, "", 3000),
		Entry("held for the Judge", "Secret/Judge", coxv1alpha1.LoopPhaseVerifying, coxv1alpha1.ReasonVerifyingJudging, 3000),
	)
})

// conditionFalseAny reports whether the condition is False, for any reason.
func conditionFalseAny(loop *coxv1alpha1.Loop, conditionType string) bool {
	for i := range loop.Status.Conditions {
		if loop.Status.Conditions[i].Type == conditionType {
			return loop.Status.Conditions[i].Status == metav1.ConditionFalse
		}
	}
	return false
}
