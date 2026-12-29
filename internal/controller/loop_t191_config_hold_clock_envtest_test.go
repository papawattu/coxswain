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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/proxy"
)

// t191Hold is a configuration that the user breaks and repairs while the Loop runs.
type t191Hold struct {
	condition string
	use       func(*coxv1alpha1.LoopSpec)
	counted   time.Duration // the part of the hold in which the agent still runs
	create    func(ns string)
	breakIt   func(ns string)
	repair    func(ns string)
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
	hold.create(l.key.Namespace)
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
		create:    func(ns string) { Expect(k8sClient.Create(ctx, t191Policy(ns, runnerShellPath))).To(Succeed()) },
		breakIt:   func(ns string) { t191SetExec(ns, "/usr/bin/git") },
		repair:    func(ns string) { t191SetExec(ns, runnerShellPath) },
	}
	missingSecret := t191Hold{
		condition: coxv1alpha1.SecretsUsableCondition,
		use:       func(s *coxv1alpha1.LoopSpec) { s.Workspace.GitCredentialSecret = "t191" },
		counted:   time.Minute,
		create:    func(ns string) { Expect(k8sClient.Create(ctx, t191Secret(ns))).To(Succeed()) },
		breakIt:   func(ns string) { Expect(k8sClient.Delete(ctx, t191Secret(ns))).To(Succeed()) },
		repair:    func(ns string) { Expect(k8sClient.Create(ctx, t191Secret(ns))).To(Succeed()) },
	}

	DescribeTable("a running Loop goes on after the repair",
		func(name string, hold t191Hold, action coxv1alpha1.BudgetExceededAction, stopped coxv1alpha1.LoopPhase) {
			l := newT191Loop(name, hold, coxv1alpha1.BudgetConfig{MaxWallClock: "1h", OnExceeded: action})
			l.work()
			hold.breakIt(l.key.Namespace)
			l.pass("held", 0)
			l.pass("held", time.Minute)
			for range 3 {
				loop := l.pass("held", time.Hour)
				Expect(conditionFalseAny(loop, hold.condition)).To(BeTrue(), "control: the Loop is held")
			}
			hold.repair(l.key.Namespace)
			loop := l.pass("repaired", 0)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning), "the Loop goes on")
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
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: l.key.Namespace, Name: proxyPodName(l.key.Name)}, pod)).To(Succeed())
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
		pod.Status.PodIP = "127.0.0.1"
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		l.pass("start", 0)
		used = 900
		l.work()

		missingSecret.breakIt(l.key.Namespace)
		l.pass("held", 0)
		used = 5000 // the proxy counts what the agent uses during the hold
		l.pass("held", time.Minute)
		loop := l.pass("held", time.Hour)
		Expect(loop.Status.Budget.PromptTokens).To(BeEquivalentTo(900), "control: nothing reads the usage during the hold")
		Expect(conditionTruePresent(loop, coxv1alpha1.BudgetExceededCondition)).To(BeFalse(), "control: nothing checks the limit during the hold")
		duringHold := l.sandbox()

		missingSecret.repair(l.key.Namespace)
		loop = l.pass("repaired", 0)
		Expect(loop.Status.Budget.PromptTokens).To(BeEquivalentTo(5000), "control: the agent used more than its limit")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePaused), "control: the limit works again after the repair")
		Expect(duringHold).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended), "the agent must not run while its limit is not checked")
	})

	DescribeTable("the workaround for the release notes: pause, repair, resume",
		func(name string, hold t191Hold) {
			l := newT191Loop(name, hold, coxv1alpha1.BudgetConfig{MaxWallClock: "1h", OnExceeded: coxv1alpha1.BudgetExceededActionFail})
			l.work()
			hold.breakIt(l.key.Namespace)
			l.pass("held", 0)
			l.pass("held", 3*time.Hour)
			l.suspend(true)
			l.pass("held, cox pause", 0)
			l.pass("held, cox pause", time.Minute)
			hold.repair(l.key.Namespace)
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

			hold.breakIt(l.key.Namespace)
			for _, d := range []time.Duration{0, time.Minute, 3 * time.Hour} {
				loop = l.pass("paused and held", d)
				Expect(conditionFalseAny(loop, hold.condition)).To(BeTrue(), "control: the Loop is held")
				Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePaused))
				Expect(l.sandbox()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended), "the agent stays stopped")
			}
			hold.repair(l.key.Namespace)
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
