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
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/workqueue"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/engine"
)

// t212Loop is a Loop in Planning whose agent runs on a node with KubeArmor. The
// enforcer is the real one. KubeArmor started a minute before the agent.
type t212Loop struct {
	*t183Loop
	enforcer *engine.KubeArmorEnforcer
	node     string
	restarts []string // the Events for a restart of KubeArmor
}

func newT212Loop() *t212Loop {
	GinkgoHelper()
	l := &t212Loop{t183Loop: newT183Loop(nil)}
	seedLoopBaseCommit(ctx, k8sClient, l.loop.Name, l.loop.Namespace) // the clone is not the gate under test
	l.node = "node-" + l.loop.Namespace
	pool := map[string]string{"t212.test/pool": l.loop.Namespace}
	labels := map[string]string{"t212.test/pool": l.loop.Namespace, "kubearmor.io/enforcer": "bpf"}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: l.node, Labels: labels}}
	Expect(k8sClient.Create(ctx, node)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })
	// The posture check (T-216) reads the cluster posture ConfigMap by name in
	// the agent namespace; a real KubeArmor install always ships it, so the
	// harness seeds the production default (file and network posture block)
	// and the restart specs below test the restart logic, not the posture.
	Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: engine.KubearmorConfigName, Namespace: l.loop.Namespace},
		Data: map[string]string{
			"defaultFilePosture":    "block",
			"defaultNetworkPosture": "block",
		},
	})).To(Succeed())
	l.enforcer = &engine.KubeArmorEnforcer{Client: k8sClient, ProxyFQDN: ProxyServiceFQDN, EgressProxyFQDN: EgressProxyServiceFQDN,
		ToolProxyFQDN: ToolProxyServiceFQDN, AgentNamespace: l.loop.Namespace, PoolNodeSelector: pool}
	l.r.Enforcer = l.enforcer
	l.removePod()
	l.kubeArmor("ka", l.started(-time.Minute))
	l.startAgent(l.started(0))
	l.pass() // applies the KubeArmorPolicy
	l.expectRuns(l.pass())
	l.restarts, l.warnings, l.deleted = nil, nil, nil
	return l
}

// learn puts the Loop in learn mode. Its agent runs, and its condition is AuditOnly.
func (l *t212Loop) learn() {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, &coxv1alpha1.AgentPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "learn", Namespace: l.loop.Namespace},
		Spec:       coxv1alpha1.AgentPolicySpec{AuditOnly: true},
	})).To(Succeed())
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
	loop.Spec.PolicyRefs = []string{"learn"}
	Expect(k8sClient.Update(ctx, loop)).To(Succeed())
	l.pass() // applies the changed KubeArmorPolicy
	// Learn mode needs the egress proxy, and envtest starts no pod.
	proxies := &corev1.PodList{}
	Expect(k8sClient.List(ctx, proxies, client.InNamespace(l.loop.Namespace), client.MatchingLabels(egressProxyLabels(l.loop.Name)))).To(Succeed())
	Expect(proxies.Items).To(HaveLen(1))
	proxies.Items[0].Status.Phase = corev1.PodRunning
	proxies.Items[0].Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	Expect(k8sClient.Status().Update(ctx, &proxies.Items[0])).To(Succeed())
	cond := findCondition(l.pass(), PolicyEnforcedCondition)
	Expect(cond.Reason).To(Equal(engine.ReasonAuditOnly))
	Expect(l.mode()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning))
}

// failingReader fails the next lists.
type failingReader struct {
	client.Reader
	failures int
}

func (f *failingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if f.failures > 0 {
		f.failures--
		return errors.New("t212: the list fails")
	}
	return f.Reader.List(ctx, list, opts...)
}

// started is a running container that started some time after the clock of the spec.
func (l *t212Loop) started(after time.Duration) *corev1.ContainerState {
	return &corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(l.clock.Add(after))}}
}

// kubeArmor creates or changes a Ready KubeArmor pod on the node. A nil state means
// that the pod has no container status.
func (l *t212Loop) kubeArmor(name string, state *corev1.ContainerState) {
	GinkgoHelper()
	isController := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: l.loop.Namespace, Labels: map[string]string{"kubearmor-app": "kubearmor"},
			OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet", Name: "kubearmor", APIVersion: "apps/v1", Controller: &isController, UID: "t212"}}},
		Spec: corev1.PodSpec{NodeName: l.node, Containers: []corev1.Container{{Name: "kubearmor", Image: s3StandinImage}}},
	}
	key := l.pod
	key.Name = name
	if err := k8sClient.Get(ctx, key, pod); err != nil {
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	pod.Status.ContainerStatuses = nil
	if state != nil {
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "kubearmor", State: *state}}
	}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

// startAgent plays the agent-sandbox controller and the kubelet: a pod with the
// labels of the sandbox template on the node of KubeArmor.
func (l *t212Loop) startAgent(state *corev1.ContainerState) {
	GinkgoHelper()
	sb := &sandboxv1beta1.Sandbox{}
	Expect(k8sClient.Get(ctx, l.pod, sb)).To(Succeed())
	Expect(k8sClient.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: l.pod.Name, Namespace: l.pod.Namespace, Finalizers: []string{"t183.test/deleting"},
			Labels:          sb.Spec.PodTemplate.ObjectMeta.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sb, sandboxv1beta1.GroupVersion.WithKind("Sandbox"))}},
		Spec: corev1.PodSpec{NodeName: l.node, Containers: []corev1.Container{{Name: agentContainerName, Image: s3StandinImage}}},
	})).To(Succeed())
	l.setAgent(corev1.PodRunning, state)
}

func (l *t212Loop) pass() *coxv1alpha1.Loop {
	GinkgoHelper()
	loop := l.reconcile()
	var other []string
	for _, e := range l.warnings {
		if strings.HasPrefix(e, "Warning KubeArmorRestarted ") {
			l.restarts = append(l.restarts, e)
		} else {
			other = append(other, e)
		}
	}
	l.warnings = other
	return loop
}

func (l *t212Loop) mode() sandboxv1beta1.SandboxOperatingMode {
	GinkgoHelper()
	sb := &sandboxv1beta1.Sandbox{}
	Expect(k8sClient.Get(ctx, l.pod, sb)).To(Succeed())
	return sb.Spec.OperatingMode
}

func (l *t212Loop) expectRuns(loop *coxv1alpha1.Loop) {
	GinkgoHelper()
	cond := findCondition(loop, PolicyEnforcedCondition)
	Expect(cond).NotTo(BeNil())
	Expect(cond.Reason).To(Equal("Enforcing"), cond.Message)
	Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	Expect(l.mode()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning))
}

func (l *t212Loop) expectStopped(loop *coxv1alpha1.Loop) {
	GinkgoHelper()
	cond := findCondition(loop, PolicyEnforcedCondition)
	Expect(cond).NotTo(BeNil())
	Expect(cond.Reason).To(Equal(engine.ReasonKubeArmorRestarted))
	Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	Expect(l.mode()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))
}

// T-212: KubeArmor can restart in 2 to 3 seconds. No pass of the operator then sees
// it not Ready, but the agent ran for a time without its lists.
var _ = Describe("T-212: KubeArmor restarts while the agent runs", func() {
	DescribeTable("the operator compares the start times",
		func(change func(l *t212Loop), stopped bool) {
			l := newT212Loop()
			change(l)
			loop := l.pass()
			if stopped {
				l.expectStopped(loop)
				Expect(l.restarts).To(HaveLen(1))
			} else {
				l.expectRuns(loop)
				Expect(l.restarts).To(BeEmpty())
			}
			l.expectNoDecision(loop)
		},
		Entry("KubeArmor is one second older: no stop", func(l *t212Loop) { l.kubeArmor("ka", l.started(-time.Second)) }, false),
		Entry("KubeArmor is newer: stop", func(l *t212Loop) { l.kubeArmor("ka", l.started(time.Second)) }, true),
		Entry("the same second: stop", func(l *t212Loop) { l.kubeArmor("ka", l.started(0)) }, true),
		Entry("the agent container has not started: no stop", func(l *t212Loop) {
			l.setAgent(corev1.PodPending, &corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}})
			l.kubeArmor("ka", l.started(time.Second))
		}, false),
		Entry("the agent pod has no container status: no stop", func(l *t212Loop) {
			l.setAgent(corev1.PodPending, nil)
			l.kubeArmor("ka", l.started(time.Second))
		}, false),
		Entry("two KubeArmor pods, the second one is newer than the agent: stop", func(l *t212Loop) {
			l.kubeArmor("ka-2", l.started(time.Second))
		}, true),
		Entry("two KubeArmor pods, both older: no stop", func(l *t212Loop) {
			l.kubeArmor("ka-2", l.started(-time.Second))
		}, false),
		Entry("two KubeArmor pods, one has ended: no stop", func(l *t212Loop) {
			l.kubeArmor("ka-2", &corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}})
		}, false),
		Entry("a newer pod with the label that no DaemonSet owns: no stop", func(l *t212Loop) {
			l.kubeArmor("other", l.started(time.Second))
			key := l.pod
			key.Name = "other"
			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, key, pod)).To(Succeed())
			pod.OwnerReferences = nil
			Expect(k8sClient.Update(ctx, pod)).To(Succeed())
		}, false),
		Entry("KubeArmor runs without a start time: stop", func(l *t212Loop) {
			l.kubeArmor("ka", &corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
		}, true),
		Entry("two KubeArmor pods, one without a start time: stop", func(l *t212Loop) {
			l.kubeArmor("ka-2", &corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
		}, true),
		Entry("KubeArmor has no container status: stop", func(l *t212Loop) { l.kubeArmor("ka", nil) }, true),
		Entry("the agent runs without a start time: stop", func(l *t212Loop) {
			l.setAgent(corev1.PodRunning, &corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
		}, true),
		Entry("with --allow-unenforced: no stop", func(l *t212Loop) {
			l.enforcer.AllowUnenforced = true
			l.r.AllowUnenforced = true
			l.kubeArmor("ka", l.started(time.Second))
		}, false),
	)

	It("gives one Event for several passes, uses no attempt, and the next agent runs", func() {
		l := newT212Loop()
		l.kubeArmor("ka", l.started(time.Second))
		for range 3 {
			loop := l.pass()
			l.expectStopped(loop)
			l.expectNoDecision(loop)
		}
		Expect(l.restarts).To(HaveLen(1), "one Event for three passes")

		// The agent-sandbox controller deletes the pod of a suspended Sandbox. The
		// agent still runs until its grace period ends.
		l.deletePod()
		l.expectStopped(l.pass())
		l.setAgent(corev1.PodRunning, t183Ended(0, ""))
		l.expectNoDecision(l.pass())
		l.removePod()

		l.expectRuns(l.pass())
		l.startAgent(l.started(2 * time.Second))
		for range 3 {
			loop := l.pass()
			l.expectRuns(loop)
			l.expectNoDecision(loop)
		}
		Expect(l.restarts).To(HaveLen(1))

		l.kubeArmor("ka", l.started(3*time.Second))
		l.expectStopped(l.pass())
		Expect(l.restarts).To(HaveLen(2), "one Event for each restart")
	})

	It("does not stop a Loop in learn mode, where nothing is refused", func() {
		l := newT212Loop()
		l.learn()
		l.kubeArmor("ka", l.started(time.Second))
		cond := findCondition(l.pass(), PolicyEnforcedCondition)
		Expect(cond.Reason).To(Equal("AuditOnly"))
		Expect(l.mode()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning))
		Expect(l.restarts).To(BeEmpty())
	})

	It("a change of the KubeArmor pod starts a pass for the Loops that it concerns", func() {
		here, held, elsewhere, finished := newT212Loop(), newT212Loop(), newT212Loop(), newT212Loop()
		learning, heldLearning := newT212Loop(), newT212Loop()
		learning.learn()
		heldLearning.learn()
		held.kubeArmor("ka", held.started(time.Second))
		held.expectStopped(held.pass())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, finished.loop, loop)).To(Succeed())
		loop.Status.Phase = coxv1alpha1.LoopPhaseFailed
		meta.SetStatusCondition(&loop.Status.Conditions, metav1.Condition{Type: PolicyEnforcedCondition, Status: metav1.ConditionFalse, Reason: "NodeNotEnforcing"})
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		loop = &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, heldLearning.loop, loop)).To(Succeed())
		meta.SetStatusCondition(&loop.Status.Conditions, metav1.Condition{Type: PolicyEnforcedCondition, Status: metav1.ConditionFalse, Reason: engine.ReasonNodeNotEnforcing})
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())

		pods, err := NewKubeArmorPods(cfg, k8sClient.Scheme(), here.loop.Namespace, "kubearmor-app=kubearmor")
		Expect(err).NotTo(HaveOccurred())
		watchCtx, cancel := context.WithCancel(ctx)
		DeferCleanup(cancel)
		go func() {
			defer GinkgoRecover()
			Expect(pods.Start(watchCtx)).To(Succeed())
		}()
		queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
		DeferCleanup(queue.ShutDown)
		src := here.r.kubeArmorPodSource(pods.GetCache())
		Expect(src.Start(watchCtx, queue)).To(Succeed())
		Expect(src.(source.SyncingSource).WaitForSync(watchCtx)).To(Succeed())
		// seen collects the Loops of this spec that were in the queue.
		got := sets.New[types.NamespacedName]()
		seen := func() []types.NamespacedName {
			for queue.Len() > 0 {
				req, _ := queue.Get()
				queue.Done(req)
				if slices.Contains([]types.NamespacedName{here.loop, held.loop, elsewhere.loop, finished.loop, learning.loop, heldLearning.loop}, req.NamespacedName) {
					got.Insert(req.NamespacedName)
				}
			}
			return got.UnsortedList()
		}
		Eventually(seen, "10s", "200ms").Should(ConsistOf(here.loop, held.loop, heldLearning.loop), "the pod that is there at the start")
		Consistently(seen, "1s", "200ms").Should(HaveLen(3))
		got.Clear()

		here.setAgent(corev1.PodRunning, here.started(0)) // another pod in that namespace
		Consistently(seen, "1s", "200ms").Should(BeEmpty())

		here.kubeArmor("ka", here.started(time.Second))
		Eventually(seen, "10s", "200ms").Should(ConsistOf(here.loop, held.loop, heldLearning.loop), "KubeArmor restarted")
		Consistently(seen, "1s", "200ms").Should(HaveLen(3))
	})

	It("lists the sandbox pods again when the first list fails", func() {
		l := newT212Loop()
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ka", Namespace: l.loop.Namespace}, Spec: corev1.PodSpec{NodeName: l.node}}
		request := reconcile.Request{NamespacedName: l.loop}
		l.r.apiReader = &failingReader{Reader: k8sClient, failures: 1}
		Expect(l.r.kubeArmorPodToLoopRequests(ctx, pod)).To(ContainElement(request))
		l.r.apiReader = &failingReader{Reader: k8sClient, failures: 2}
		Expect(l.r.kubeArmorPodToLoopRequests(ctx, pod)).NotTo(ContainElement(request), "control: the reader makes the list fail")
	})

	It("changes nothing when the KubeArmorPolicy is missing", func() {
		l := newT212Loop()
		l.kubeArmor("ka", l.started(time.Second))
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
		loop.Name = "no-policy"
		enforcing, reason := l.enforcer.Enforcing(ctx, loop)
		Expect(enforcing).To(BeFalse())
		Expect(reason).To(Equal(engine.ReasonEnforcementUnverified))
	})
})
