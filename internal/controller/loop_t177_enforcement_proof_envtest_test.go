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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

const (
	t177Policy = "short-list"
	t177Image  = "registry.example/harness:old"
	t177Claim  = `{"observedPhase":"Planning","status":"success"}`
)

// t177Loop is a Loop in Planning whose policy has an exec list and whose pod asks
// the runner for a proof.
type t177Loop struct {
	*t183Loop
	notProven []string // the Warning Events
	budget    []string // the Events of the budget
	replaced  []string // the Warning Events for a replaced pod
}

func newT177Loop(budget *coxv1alpha1.BudgetConfig, flags ...string) *t177Loop {
	GinkgoHelper()
	l := &t177Loop{t183Loop: newT183Loop(budget)}
	Expect(k8sClient.Create(ctx, &coxv1alpha1.AgentPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: t177Policy, Namespace: l.loop.Namespace},
		Spec:       coxv1alpha1.AgentPolicySpec{Exec: []string{runnerShellPath, c6aGitBin}},
	})).To(Succeed())
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
	loop.Spec.PolicyRefs = []string{t177Policy}
	Expect(k8sClient.Update(ctx, loop)).To(Succeed())
	if flags == nil {
		flags = []string{"-prove-enforcement=exec", "-prove-enforcement-timeout=120s"}
	}
	l.replacePod(flags...)
	Expect(l.pass().Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
	l.notProven = nil
	return l
}

// replacePod removes the pod without a pass of the operator and creates the next one.
func (l *t177Loop) replacePod(flags ...string) {
	GinkgoHelper()
	l.removePod()
	l.createHeldPod(flags...)
}

// createHeldPod is createPod with the flags of the runner.
func (l *t177Loop) createHeldPod(flags ...string) {
	GinkgoHelper()
	sb := &sandboxv1beta1.Sandbox{}
	Expect(k8sClient.Get(ctx, l.pod, sb)).To(Succeed())
	Expect(k8sClient.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: l.pod.Name, Namespace: l.pod.Namespace, Finalizers: []string{"t183.test/deleting"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sb, sandboxv1beta1.GroupVersion.WithKind("Sandbox"))}},
		Spec: corev1.PodSpec{NodeName: "t183-node", Containers: []corev1.Container{{Name: agentContainerName, Image: t177Image,
			Command: append([]string{"/usr/local/bin/runner"}, flags...)}}},
	})).To(Succeed())
	l.setAgent(corev1.PodRunning, l.running(0))
}

// running is a container that the kubelet started some time ago.
func (l *t177Loop) running(ago time.Duration) *corev1.ContainerState {
	return &corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(l.clock.Add(-ago))}}
}

// restarted sets the state of the agent container after one that ended before.
func (l *t177Loop) restarted(state, last *corev1.ContainerState) {
	GinkgoHelper()
	l.setAgent(corev1.PodRunning, state)
	pod := l.getPod()
	pod.Status.ContainerStatuses[0].LastTerminationState = *last
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

// kubeletEnd gives the pod the final status that a real kubelet v1.34.0 wrote for a
// pod whose agent container had ended with exit code 75. The files are pods of a kind
// cluster (.samples/t177/kubelet-status), copied byte for byte.
func (l *t177Loop) kubeletEnd(file string) {
	GinkgoHelper()
	data, err := os.ReadFile(filepath.Join("testdata", "t177-"+file+".json"))
	Expect(err).NotTo(HaveOccurred())
	captured := &corev1.Pod{}
	Expect(json.Unmarshal(data, captured)).To(Succeed())
	Expect(captured.Status.Phase).To(Equal(corev1.PodFailed))
	cs := agentContainerStatus(captured)
	Expect(cs).NotTo(BeNil())
	Expect(cs.State.Terminated.ExitCode).To(BeEquivalentTo(137))
	pod := l.getPod()
	pod.Status.Phase, pod.Status.Reason, pod.Status.Message = captured.Status.Phase, captured.Status.Reason, captured.Status.Message
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{*cs}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

// pass is one reconcile. Without KubeArmor, envtest gives other Warning Events too.
func (l *t177Loop) pass() *coxv1alpha1.Loop {
	GinkgoHelper()
	_, err := l.r.Reconcile(ctx, reconcile.Request{NamespacedName: l.loop})
	Expect(err).NotTo(HaveOccurred())
	for len(l.rec.Events) > 0 {
		e := <-l.rec.Events
		if strings.Contains(e, " EnforcementNotProven ") {
			l.notProven = append(l.notProven, e)
		}
		if strings.HasPrefix(e, "Warning HeldSandboxReplaced ") {
			l.replaced = append(l.replaced, e)
		}
		if strings.Contains(e, "budget cap") {
			l.budget = append(l.budget, e)
		}
	}
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
	return loop
}

func t177Cond(loop *coxv1alpha1.Loop) *metav1.Condition {
	return findCondition(loop, coxv1alpha1.SandboxEnforcementNotProvenCondition)
}

// expectHeld checks that the Loop waits with the condition and has not failed.
func (l *t177Loop) expectHeld(loop *coxv1alpha1.Loop) {
	GinkgoHelper()
	l.expectNotFailed(loop)
	cond := t177Cond(loop)
	Expect(cond).NotTo(BeNil())
	Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	Expect(cond.Reason).To(Equal("NoRefusal"))
}

func (l *t177Loop) expectNotFailed(loop *coxv1alpha1.Loop) {
	GinkgoHelper()
	Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
	Expect(sandboxFailedCond(loop)).To(BeNil())
	Expect(conditionTruePresent(loop, sandboxFailedCondition)).To(BeFalse())
	if loop.Status.Agent != nil {
		Expect(loop.Status.Agent.InfraAttempts).To(BeZero(), "failed attempts")
	}
}

func (l *t177Loop) expectCleared(loop *coxv1alpha1.Loop, reason string) {
	GinkgoHelper()
	cond := t177Cond(loop)
	Expect(cond).NotTo(BeNil())
	Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	Expect(cond.Reason).To(Equal(reason))
	Expect(cond.Message).NotTo(BeEmpty())
}

// hold lets the runner end without a proof.
func (l *t177Loop) hold() {
	GinkgoHelper()
	l.setAgent(corev1.PodRunning, t183Ended(75, t177RunnerMessage("exec")))
	l.expectHeld(l.pass())
}

// t177RunnerMessage is the termination message that the real runner wrote on a
// machine without the proof files, where no try is a refusal.
func t177RunnerMessage(lists string) string {
	GinkgoHelper()
	msg, err := os.ReadFile(filepath.Join("testdata", "t177-no-proof-"+lists+".txt"))
	Expect(err).NotTo(HaveOccurred())
	Expect(string(msg)).To(HavePrefix("EnforcementNotProven: "))
	return string(msg)
}

func t177Waiting() *corev1.ContainerState {
	return &corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
}

var _ = Describe("T-177: the runner has no proof that KubeArmor enforces the policy", func() {
	It("the operator and the runner use the same exit code, flags and default limit", func() {
		// The runner is another Go module, so the spec reads its source.
		src, err := os.ReadFile("../../runner/enforcement_proof.go")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(src)).To(ContainSubstring(fmt.Sprintf("\nconst ExitNoEnforcementProof = %d\n", noEnforcementProofExit)))
		main, err := os.ReadFile("../../runner/cmd/main.go")
		Expect(err).NotTo(HaveOccurred())
		for _, flag := range []string{proveEnforcementFlag, proveEnforcementTimeoutFlag} {
			Expect(string(main)).To(ContainSubstring(fmt.Sprintf("flag.Func(%q,", strings.TrimPrefix(flag, "-"))))
		}
		Expect(string(main)).To(ContainSubstring(fmt.Sprintf("defaultProofLimit = %d * time.Second", DefaultEnforcementProofTimeout/time.Second)))
	})

	It("holds the Loop with a condition and one Warning Event, also while the kubelet waits", func() {
		l := newT177Loop(nil)
		l.hold()
		l.expectHeld(l.pass())
		l.restarted(t177Waiting(), t183Ended(75, t177RunnerMessage("exec")))
		loop := l.pass()
		l.expectHeld(loop)
		Expect(t177Cond(loop).Message).To(And(
			ContainSubstring("KubeArmorPolicy coxswain-gone"),
			ContainSubstring("without a proof: exec"),
			ContainSubstring("2m0s"),
			ContainSubstring("KubeArmor pod on the node t183-node"),
		))
		Expect(l.notProven).To(ConsistOf(And(HavePrefix("Warning EnforcementNotProven "),
			ContainSubstring("KubeArmorPolicy coxswain-gone"), ContainSubstring("KubeArmor pod"))), "one Event for three passes")

		uid := l.getPod().OwnerReferences[0].UID
		l.clock = l.clock.Add(time.Hour)
		l.expectHeld(l.pass())
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, l.pod, sb)).To(Succeed())
		Expect(sb.UID).To(Equal(uid), "the kubelet starts this pod again, so nothing replaces it")
		Expect(l.replaced).To(BeEmpty())
	})

	It("asks for a next pass while the Loop is held", func() {
		l := newT177Loop(nil)
		l.hold()
		loop := l.pass()
		pending, _, _ := l.r.advancePhaseFromClaim(ctx, loop)
		Expect(pending).To(BeTrue())
	})

	It("sees the hold when it reads the pod for the first time during the restart delay", func() {
		l := newT177Loop(nil)
		l.restarted(t177Waiting(), t183Ended(75, t177RunnerMessage("exec")))
		l.expectHeld(l.pass())
	})

	It("names only the lists without a proof, and updates them", func() {
		l := newT177Loop(nil, "-prove-enforcement=exec,files", "-prove-enforcement-timeout=120s")
		ap := &coxv1alpha1.AgentPolicy{}
		key := l.loop
		key.Name = t177Policy
		Expect(k8sClient.Get(ctx, key, ap)).To(Succeed())
		ap.Spec.Files = []string{"/etc/hostname"}
		Expect(k8sClient.Update(ctx, ap)).To(Succeed())

		l.setAgent(corev1.PodRunning, t183Ended(75, t177RunnerMessage("both")))
		Expect(t177Cond(l.pass()).Message).To(ContainSubstring("without a proof: exec, files"))
		l.setAgent(corev1.PodRunning, t183Ended(75, t177RunnerMessage("files")))
		loop := l.pass()
		l.expectHeld(loop)
		Expect(t177Cond(loop).Message).To(ContainSubstring("without a proof: files"))
		l.setAgent(corev1.PodRunning, t183Ended(75, ""))
		Expect(t177Cond(l.pass()).Message).To(ContainSubstring("without a proof: exec, files"), "no message: every list of the flag")
		Expect(l.notProven).To(HaveLen(1))
	})

	DescribeTable("a running container is a proof only after the limit of its own flag and the margin",
		func(flag string, limit time.Duration) {
			flags := []string{"-prove-enforcement=exec"}
			if flag != "" {
				flags = append(flags, "-prove-enforcement-timeout="+flag)
			}
			l := newT177Loop(nil, flags...)
			l.hold()
			for _, ran := range []time.Duration{0, limit - time.Second, limit + time.Second, limit + 30*time.Second} {
				l.restarted(l.running(ran), t183Ended(75, ""))
				l.expectHeld(l.pass())
			}
			l.restarted(l.running(limit+31*time.Second), t183Ended(75, ""))
			loop := l.pass()
			l.expectCleared(loop, "Proven")
			l.expectNotFailed(loop)

			// The same Loop is held again.
			l.setAgent(corev1.PodRunning, t183Ended(75, t177RunnerMessage("exec")))
			l.expectHeld(l.pass())
			Expect(l.notProven).To(HaveLen(2), "one Event each time")
		},
		Entry("the default of the operator", "120s", 120*time.Second),
		Entry("a shorter limit", "45s", 45*time.Second),
		Entry("a longer limit", "10m", 10*time.Minute),
		Entry("no flag for the limit: the default of the runner", "", 120*time.Second),
	)

	It("a container that never ended without a proof gets no condition", func() {
		l := newT177Loop(nil)
		for _, ran := range []time.Duration{0, 121 * time.Second, time.Hour} {
			l.setAgent(corev1.PodRunning, l.running(ran))
			loop := l.pass()
			l.expectNotFailed(loop)
			Expect(t177Cond(loop)).To(BeNil())
		}
		l.setAgent(corev1.PodRunning, t177Waiting())
		Expect(t177Cond(l.pass())).To(BeNil())
		Expect(l.notProven).To(BeEmpty())
	})

	DescribeTable("a valid phase claim is a proof",
		func(exit int32) {
			l := newT177Loop(nil)
			l.hold()
			l.setAgent(corev1.PodRunning, t183Ended(exit, t177Claim))
			loop := l.pass()
			l.expectCleared(loop, "Proven")
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		},
		Entry("exit 0", int32(0)),
		Entry("the claim wins over the exit code", int32(75)),
	)

	It("clears the condition when the pod is gone", func() {
		l := newT177Loop(nil)
		l.hold()
		l.removePod()
		loop := l.pass()
		l.expectCleared(loop, "PodGone")
		l.expectNotFailed(loop)
	})

	It("clears the condition when another pod took the place", func() {
		l := newT177Loop(nil)
		l.hold()
		loop := l.pass()
		// The times of the API server have whole seconds.
		for i := range loop.Status.Conditions {
			if c := &loop.Status.Conditions[i]; c.Type == coxv1alpha1.SandboxEnforcementNotProvenCondition {
				c.LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Minute))
			}
		}
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		l.replacePod("-prove-enforcement=exec", "-prove-enforcement-timeout=120s")
		l.expectCleared(l.pass(), "PodGone")
	})

	DescribeTable("clears the condition when the policy no longer has the lists that the pod must prove",
		func(change func(l *t177Loop, ap *coxv1alpha1.AgentPolicy)) {
			l := newT177Loop(nil)
			l.hold()
			ap := &coxv1alpha1.AgentPolicy{}
			key := l.loop
			key.Name = t177Policy
			Expect(k8sClient.Get(ctx, key, ap)).To(Succeed())
			change(l, ap)
			Expect(k8sClient.Update(ctx, ap)).To(Succeed())
			for range 2 {
				loop := l.pass()
				l.expectCleared(loop, "PolicyChanged")
				l.expectNotFailed(loop)
			}
			Expect(l.notProven).To(HaveLen(1), "no second Event")
		},
		Entry("no list", func(_ *t177Loop, ap *coxv1alpha1.AgentPolicy) { ap.Spec.Exec = nil }),
		Entry("another list", func(_ *t177Loop, ap *coxv1alpha1.AgentPolicy) {
			ap.Spec.Exec, ap.Spec.Files = nil, []string{"/etc/hostname"}
		}),
		Entry("learn mode", func(_ *t177Loop, ap *coxv1alpha1.AgentPolicy) { ap.Spec.AuditOnly = true }),
		Entry("--allow-unenforced", func(l *t177Loop, _ *coxv1alpha1.AgentPolicy) { l.r.AllowUnenforced = true }),
	)

	It("keeps the condition when the policy cannot be read", func() {
		l := newT177Loop(nil)
		l.hold()
		loop := l.pass()
		loop.Spec.PolicyRefs = []string{"missing"}
		_, _, _ = l.r.advancePhaseFromClaim(ctx, loop)
		l.expectHeld(loop)
	})

	DescribeTable("clears the condition when the Loop stops, for each reason",
		func(phase coxv1alpha1.LoopPhase, reason string) {
			l := newT177Loop(nil)
			loop := l.pass()
			setCondition(loop, coxv1alpha1.SandboxEnforcementNotProvenCondition, metav1.ConditionTrue, reason, "held")
			loop.Status.Phase = phase
			_, changed, _ := l.r.advancePhaseFromClaim(ctx, loop)
			Expect(changed).To(BeTrue(), "the caller must save it")
			l.expectCleared(loop, "SandboxStopped")
		},
		Entry("Paused", coxv1alpha1.LoopPhasePaused, "NoRefusal"),
		Entry("Succeeded", coxv1alpha1.LoopPhaseSucceeded, "NoRefusal"),
		Entry("Failed", coxv1alpha1.LoopPhaseFailed, "NoRefusal"),
		Entry("Paused, the proof path is allowed", coxv1alpha1.LoopPhasePaused, "ProofPathAllowed"),
	)

	It("leaves a hold for an allowed proof path alone: such a Loop has no pod", func() {
		l := newT177Loop(nil)
		loop := l.pass()
		setCondition(loop, coxv1alpha1.SandboxEnforcementNotProvenCondition, metav1.ConditionTrue, "ProofPathAllowed", "held")
		l.removePod()
		_, _, _ = l.r.advancePhaseFromClaim(ctx, loop)
		Expect(t177Cond(loop).Status).To(Equal(metav1.ConditionTrue))
		Expect(t177Cond(loop).Reason).To(Equal("ProofPathAllowed"))
	})

	DescribeTable("a pod that is being deleted is no decision",
		func(state *corev1.ContainerState) {
			l := newT177Loop(nil)
			l.deletePod()
			l.setAgent(corev1.PodRunning, state)
			for range 2 {
				loop := l.pass()
				l.expectNotFailed(loop)
				Expect(t177Cond(loop)).To(BeNil())
			}
			Expect(l.notProven).To(BeEmpty())
		},
		Entry("stopped during the proof: exit 0, no message", t183Ended(0, "")),
		Entry("no proof just before the delete", t183Ended(75, "")),
	)

	It("a pod that is deleted during the restart delay is no decision", func() {
		l := newT177Loop(nil)
		l.deletePod()
		l.restarted(t177Waiting(), t183Ended(75, ""))
		loop := l.pass()
		l.expectNotFailed(loop)
		Expect(t177Cond(loop)).To(BeNil())
		Expect(l.notProven).To(BeEmpty())
	})

	It("the pod of an earlier Sandbox is no decision, and does not fail the Loop", func() {
		l := newT177Loop(nil)
		pod := l.getPod()
		pod.OwnerReferences[0].UID = "an-earlier-sandbox"
		Expect(k8sClient.Update(ctx, pod)).To(Succeed())
		l.setAgent(corev1.PodRunning, t183Ended(75, ""))
		loop := l.pass()
		l.expectNotFailed(loop)
		Expect(t177Cond(loop)).To(BeNil())
	})

	It("exit 0 without a claim still fails the Loop when nobody deletes the pod", func() {
		l := newT177Loop(nil)
		l.setAgent(corev1.PodRunning, t183Ended(0, ""))
		Expect(l.pass().Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
	})

	DescribeTable("the budget message names the missing proof",
		func(action coxv1alpha1.BudgetExceededAction, phase coxv1alpha1.LoopPhase, condition string, held bool) {
			l := newT177Loop(&coxv1alpha1.BudgetConfig{MaxWallClock: "10m", OnExceeded: action})
			names := ContainSubstring("SandboxEnforcementNotProven")
			kubeArmor := ContainSubstring("KubeArmor")
			want := And(names, kubeArmor)
			if held {
				l.hold()
			} else {
				want = And(Not(names), Not(kubeArmor))
			}
			l.clock = l.clock.Add(11 * time.Minute)
			loop := l.pass()
			Expect(loop.Status.Phase).To(Equal(phase))
			Expect(findCondition(loop, coxv1alpha1.BudgetExceededCondition).Message).To(want)
			Expect(findCondition(loop, condition).Message).To(want)
			Expect(l.budget).NotTo(BeEmpty())
			Expect(l.budget).To(HaveEach(want))
		},
		Entry("Fail", coxv1alpha1.BudgetExceededActionFail, coxv1alpha1.LoopPhaseFailed, string(coxv1alpha1.LoopPhaseFailed), true),
		Entry("Pause", coxv1alpha1.BudgetExceededActionPause, coxv1alpha1.LoopPhasePaused, coxv1alpha1.PausedCondition, true),
		Entry("Fail, not held", coxv1alpha1.BudgetExceededActionFail, coxv1alpha1.LoopPhaseFailed, string(coxv1alpha1.LoopPhaseFailed), false),
		Entry("Pause, not held", coxv1alpha1.BudgetExceededActionPause, coxv1alpha1.LoopPhasePaused, coxv1alpha1.PausedCondition, false),
	)

	It("a held Loop does not change the stall count", func() {
		l := newT177Loop(nil)
		before := l.pass().Status
		l.hold()
		for range 3 {
			l.clock = l.clock.Add(time.Hour)
			loop := l.pass()
			l.expectHeld(loop)
			Expect(loop.Status.Iteration).To(Equal(before.Iteration))
			Expect(loop.Status.StallHistory).To(Equal(before.StallHistory))
		}
	})

	Describe("the kubelet evicts a held pod, and never starts its container again", func() {
		sandboxUID := func(l *t177Loop) types.UID {
			GinkgoHelper()
			sb := &sandboxv1beta1.Sandbox{}
			Expect(k8sClient.Get(ctx, l.pod, sb)).To(Succeed())
			return sb.UID
		}
		sandboxGone := func(l *t177Loop, uid types.UID) bool {
			GinkgoHelper()
			sb := &sandboxv1beta1.Sandbox{}
			err := k8sClient.Get(ctx, l.pod, sb)
			Expect(client.IgnoreNotFound(err)).NotTo(HaveOccurred())
			return err != nil || sb.UID != uid || sb.DeletionTimestamp != nil
		}
		evict := func(l *t177Loop) {
			GinkgoHelper()
			pod := l.getPod()
			pod.Status.Phase = corev1.PodFailed
			pod.Status.Reason = "Evicted"
			pod.Status.Message = "The node was low on resource: ephemeral-storage."
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		}
		noProof := func(l *t177Loop) { l.setAgent(corev1.PodRunning, t183Ended(75, t177RunnerMessage("exec"))) }
		waiting := func(l *t177Loop) {
			l.restarted(t177Waiting(), t183Ended(75, t177RunnerMessage("exec")))
		}

		DescribeTable("replaces the pod, counts no attempt and says why",
			func(end, evict func(*t177Loop), why string) {
				l := newT177Loop(nil)
				end(l)
				l.expectHeld(l.pass())
				evict(l)
				uid := sandboxUID(l)
				l.clock = l.clock.Add(5 * time.Minute)
				loop := l.pass()
				l.expectHeld(loop)
				Expect(sandboxGone(l, uid)).To(BeTrue())
				Expect(l.replaced).To(ConsistOf(And(
					ContainSubstring("gone-sandbox"), ContainSubstring("Evicted"),
					ContainSubstring(why), ContainSubstring("no attempt was used"))))
				Expect(l.notProven).To(HaveLen(1))

				// The old pod is still there for some time.
				l.expectNotFailed(l.pass())
				Expect(l.replaced).To(HaveLen(1), "one Event for each replaced pod")

				l.removePod()
				l.expectNotFailed(l.pass())
				Expect(sandboxUID(l)).NotTo(Equal(uid), "a new Sandbox")
			},
			Entry("the end stands in State", noProof, evict, "The node was low on resource: ephemeral-storage."),
			Entry("the end stands in LastTerminationState", waiting, evict, "The node was low on resource: ephemeral-storage."),
			// The kubelet gives a container that waits for its restart a new end: 137,
			// ContainerStatusUnknown.
			Entry("the real status after an eviction during the restart delay", waiting,
				func(l *t177Loop) { l.kubeletEnd("evicted-waiting") }, "Usage of EmptyDir volume \"tmp\" exceeds the limit"),
		)

		It("replaces at most one pod per minute", func() {
			l := newT177Loop(nil)
			for i := 1; i <= 3; i++ {
				noProof(l)
				evict(l)
				uid := sandboxUID(l)
				created := l.getPod().CreationTimestamp.Time
				l.clock = created
				for _, age := range []time.Duration{0, 30 * time.Second, 59 * time.Second} {
					l.clock = created.Add(age)
					loop := l.pass()
					l.expectHeld(loop)
					pending, _, _ := l.r.advancePhaseFromClaim(ctx, loop)
					Expect(pending).To(BeTrue(), "the operator comes back for it")
					Expect(sandboxGone(l, uid)).To(BeFalse(), "after %s", age)
				}
				l.clock = created.Add(time.Minute)
				l.expectNotFailed(l.pass())
				Expect(sandboxGone(l, uid)).To(BeTrue())
				Expect(l.replaced).To(HaveLen(i))
				l.removePod()
				l.expectNotFailed(l.pass())
				l.createHeldPod("-prove-enforcement=exec", "-prove-enforcement-timeout=120s")
			}
		})

		It("gives one Event for a Sandbox that does not go away at once", func() {
			l := newT177Loop(nil)
			sb := &sandboxv1beta1.Sandbox{}
			Expect(k8sClient.Get(ctx, l.pod, sb)).To(Succeed())
			sb.Finalizers = append(sb.Finalizers, "t177.test/slow")
			Expect(k8sClient.Update(ctx, sb)).To(Succeed())
			noProof(l)
			evict(l)
			l.clock = l.clock.Add(5 * time.Minute)
			for range 3 {
				l.expectHeld(l.pass())
			}
			Expect(k8sClient.Get(ctx, l.pod, sb)).To(Succeed())
			Expect(sb.DeletionTimestamp).NotTo(BeNil(), "control: the Sandbox is being deleted")
			Expect(l.replaced).To(HaveLen(1))
			sb.Finalizers = nil
			Expect(k8sClient.Update(ctx, sb)).To(Succeed())
		})

		It("says nothing and tries again when the delete fails", func() {
			l := newT177Loop(nil)
			noProof(l)
			evict(l)
			uid := sandboxUID(l)
			l.clock = l.clock.Add(5 * time.Minute)
			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
			l.r.Client = interceptor.NewClient(k8sClient.(client.WithWatch), interceptor.Funcs{
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					return errors.New("the API server did not answer")
				}})
			pending, _, _ := l.r.advancePhaseFromClaim(ctx, loop)
			Expect(pending).To(BeTrue())
			Expect(sandboxGone(l, uid)).To(BeFalse())
			l.r.Client = k8sClient
			l.pass()
			Expect(sandboxGone(l, uid)).To(BeTrue())
			Expect(l.replaced).To(HaveLen(1))
		})

		DescribeTable("anything else is a failed attempt, as before",
			func(set func(*t177Loop)) {
				l := newT177Loop(nil)
				set(l)
				if l.getPod().Status.Phase != corev1.PodFailed {
					evict(l)
				}
				l.clock = l.clock.Add(5 * time.Minute)
				loop := l.pass()
				Expect(loop.Status.Agent).NotTo(BeNil())
				Expect(loop.Status.Agent.InfraAttempts).To(BeEquivalentTo(1))
				Expect(l.replaced).To(BeEmpty())
				Expect(t177Cond(loop)).To(BeNil())
			},
			Entry("evicted during the first proof", func(l *t177Loop) { l.setAgent(corev1.PodRunning, t183Ended(0, "")) }),
			Entry("evicted while a later proof runs, the real status", func(l *t177Loop) { l.kubeletEnd("evicted-running") }),
			Entry("stopped by a deadline while a later proof runs, the real status", func(l *t177Loop) { l.kubeletEnd("deadline-running") }),
			Entry("the kubelet lost the first container", func(l *t177Loop) {
				l.setAgent(corev1.PodRunning, &corev1.ContainerState{Terminated: t134Terminated("ContainerStatusUnknown", 137, "")})
			}),
		)

		It("a valid claim wins", func() {
			l := newT177Loop(nil)
			l.setAgent(corev1.PodRunning, t183Ended(75, t177Claim))
			evict(l)
			uid := sandboxUID(l)
			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
			l.clock = l.clock.Add(5 * time.Minute)
			_, _, from := l.r.advancePhaseFromClaim(ctx, loop)
			Expect(from).To(Equal(coxv1alpha1.LoopPhasePlanning))
			Expect(sandboxGone(l, uid)).To(BeFalse())
		})
	})

	Describe("exit code 2, which a runner without the flag gives", func() {
		advice := And(ContainSubstring(t177Image), ContainSubstring("can be older than the operator"))

		It("fails the Loop, and the message names the image", func() {
			l := newT177Loop(nil)
			l.setAgent(corev1.PodRunning, t183Ended(2, ""))
			loop := l.pass()
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
			Expect(sandboxFailedCond(loop).Message).To(advice)
			Expect(t177Cond(loop)).To(BeNil())
		})

		It("says the same for a failed pod", func() {
			l := newT177Loop(nil)
			l.setAgent(corev1.PodFailed, t183Ended(2, ""))
			Expect(findCondition(l.pass(), sandboxFailedCondition).Message).To(advice)
		})

		It("says nothing about the image when the pod asks for no proof, or for another exit code", func() {
			l := newT177Loop(nil, "-extra-body")
			l.setAgent(corev1.PodRunning, t183Ended(2, ""))
			Expect(sandboxFailedCond(l.pass()).Message).NotTo(ContainSubstring("older"))
			l = newT177Loop(nil)
			l.setAgent(corev1.PodRunning, t183Ended(1, ""))
			Expect(sandboxFailedCond(l.pass()).Message).NotTo(ContainSubstring("older"))
		})
	})
})
