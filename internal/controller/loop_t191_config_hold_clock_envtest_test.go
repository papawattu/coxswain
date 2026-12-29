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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// t191Hold is a configuration that the user breaks and repairs while the Loop runs.
type t191Hold struct {
	condition string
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

var _ = Describe("T-191: the time of a hold for a wrong configuration is not active time", func() {
	invalidPolicy := t191Hold{
		condition: "PolicyValid",
		create:    func(ns string) { Expect(k8sClient.Create(ctx, t191Policy(ns, runnerShellPath))).To(Succeed()) },
		breakIt:   func(ns string) { t191SetExec(ns, "/usr/bin/git") },
		repair:    func(ns string) { t191SetExec(ns, runnerShellPath) },
	}
	missingSecret := t191Hold{
		condition: coxv1alpha1.SecretsUsableCondition,
		create:    func(ns string) { Expect(k8sClient.Create(ctx, t191Secret(ns))).To(Succeed()) },
		breakIt:   func(ns string) { Expect(k8sClient.Delete(ctx, t191Secret(ns))).To(Succeed()) },
		repair:    func(ns string) { Expect(k8sClient.Create(ctx, t191Secret(ns))).To(Succeed()) },
	}

	DescribeTable("a running Loop goes on after the repair",
		func(hold t191Hold, action coxv1alpha1.BudgetExceededAction, stopped coxv1alpha1.LoopPhase) {
			key := types.NamespacedName{Namespace: "t191-" + nowSuffix(), Name: "held"}
			clock := time.Now().Truncate(time.Second)
			r, _ := b2NewReconcilerWithRecorder()
			r.Recorder = nil
			r.SecretOptInRequired = true
			r.AllowUnenforced = true // envtest has no engine; without this the sandbox never runs
			r.now = func() metav1.Time { return metav1.NewTime(clock) }
			sandboxMode := func() sandboxv1beta1.SandboxOperatingMode {
				sb := &sandboxv1beta1.Sandbox{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: key.Namespace, Name: sandboxName(key.Name)}, sb); err != nil {
					return "none"
				}
				return sb.Spec.OperatingMode
			}
			pass := func(step string, d time.Duration) *coxv1alpha1.Loop {
				GinkgoHelper()
				clock = clock.Add(d)
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
				loop := &coxv1alpha1.Loop{}
				Expect(k8sClient.Get(ctx, key, loop)).To(Succeed())
				GinkgoWriter.Printf("T191 %s %s: %s +%s phase=%s activeSeconds=%d sandbox=%s\n",
					hold.condition, action, step, d, loop.Status.Phase, loop.Status.Budget.ActiveSeconds, sandboxMode())
				return loop
			}

			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: key.Namespace}})).To(Succeed())
			hold.create(key.Namespace)
			spec := coxv1alpha1.LoopSpec{Goal: loopGoal, Workspace: testWorkspace(),
				Budget: &coxv1alpha1.BudgetConfig{MaxWallClock: "1h", OnExceeded: action}}
			if hold.condition == "PolicyValid" {
				spec.PolicyRefs = []string{"t191"}
			} else {
				spec.Workspace.GitCredentialSecret = "t191"
			}
			Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}, Spec: spec})).To(Succeed())
			seedLoopBaseCommit(ctx, k8sClient, key.Name, key.Namespace)

			// The Loop works for 50 minutes.
			pass("start", 0)
			pass("start", 0)
			loop := pass("works", 50*time.Minute)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
			Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3000), "control")
			Expect(sandboxMode()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning), "control: the agent runs")

			// The configuration is wrong for three hours.
			hold.breakIt(key.Namespace)
			pass("held", 0)
			for range 3 {
				loop = pass("held", time.Hour)
				Expect(conditionFalseAny(loop, hold.condition)).To(BeTrue(), "control: the Loop is held")
			}
			hold.repair(key.Namespace)
			loop = pass("repaired", 0)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning), "the Loop goes on")
			Expect(loop.Status.Budget.ActiveSeconds).To(BeEquivalentTo(3000), "the time before the hold, without the hold")

			// The budget still ends the Loop at one hour of active time.
			loop = pass("works", 9*time.Minute)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning), "59 of 60 minutes used")
			loop = pass("works", time.Minute)
			Expect(loop.Status.Phase).To(Equal(stopped), "the budget is used up")
		},
		Entry("invalid policy, onExceeded Pause", invalidPolicy, coxv1alpha1.BudgetExceededActionPause, coxv1alpha1.LoopPhasePaused),
		Entry("invalid policy, onExceeded Fail", invalidPolicy, coxv1alpha1.BudgetExceededActionFail, coxv1alpha1.LoopPhaseFailed),
		Entry("missing Secret, onExceeded Pause", missingSecret, coxv1alpha1.BudgetExceededActionPause, coxv1alpha1.LoopPhasePaused),
		Entry("missing Secret, onExceeded Fail", missingSecret, coxv1alpha1.BudgetExceededActionFail, coxv1alpha1.LoopPhaseFailed),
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
