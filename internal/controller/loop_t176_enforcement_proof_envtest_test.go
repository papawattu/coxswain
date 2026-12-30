// Copyright 2026 papawattu.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package controller

import (
	"os"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

const (
	t176Policy   = "lists"
	t176FileList = "/etc/hostname"
)

// t176Loop is a Loop that runs the runner, with one AgentPolicy. KubeArmor
// enforces, and every gate of the sandbox is open.
type t176Loop struct {
	r      *LoopReconciler
	rec    *record.FakeRecorder
	key    types.NamespacedName
	events []string // the Warning Events EnforcementNotProven
}

func newT176Loop(pol coxv1alpha1.AgentPolicySpec, change ...func(*LoopReconciler, *coxv1alpha1.Loop)) *t176Loop {
	GinkgoHelper()
	ns := "t176-" + nowSuffix()
	l := &t176Loop{rec: record.NewFakeRecorder(64), key: types.NamespacedName{Namespace: ns, Name: "proof"}}
	l.r = &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient,
		Recorder: l.rec, RunnerImage: s3RunnerImg, Enforcer: &fakeEnforcer{enforcing: true}}
	loop := &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: l.key.Name, Namespace: ns},
		Spec: coxv1alpha1.LoopSpec{Goal: loopGoal, Workspace: testWorkspace(), PolicyRefs: []string{t176Policy},
			Agent: coxv1alpha1.AgentConfig{EndpointSecretRef: "samples-model-cred", ModelEndpoint: s3ModelEndpoint}},
	}
	for _, c := range change {
		c(l.r, loop)
	}
	Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
	Expect(k8sClient.Create(ctx, &coxv1alpha1.AgentPolicy{ObjectMeta: metav1.ObjectMeta{Name: t176Policy, Namespace: ns}, Spec: pol})).To(Succeed())
	Expect(k8sClient.Create(ctx, loop)).To(Succeed())
	seedLoopBaseCommit(ctx, k8sClient, l.key.Name, ns)
	l.pass()
	l.startProxies()
	l.pass()
	return l
}

// startProxies plays the kubelet for the proxy pods. In learn mode there is an egress
// proxy too.
func (l *t176Loop) startProxies() {
	GinkgoHelper()
	pods := &corev1.PodList{}
	Expect(k8sClient.List(ctx, pods, client.InNamespace(l.key.Namespace))).To(Succeed())
	Expect(pods.Items).NotTo(BeEmpty())
	for i := range pods.Items {
		pods.Items[i].Status.Phase = corev1.PodRunning
		pods.Items[i].Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, &pods.Items[i])).To(Succeed())
	}
}

func (l *t176Loop) pass() *coxv1alpha1.Loop {
	GinkgoHelper()
	_, err := l.r.Reconcile(ctx, reconcile.Request{NamespacedName: l.key})
	Expect(err).NotTo(HaveOccurred())
	for len(l.rec.Events) > 0 {
		if e := <-l.rec.Events; strings.HasPrefix(e, "Warning EnforcementNotProven ") {
			l.events = append(l.events, e)
		}
	}
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, l.key, loop)).To(Succeed())
	return loop
}

func (l *t176Loop) sandbox() *sandboxv1beta1.Sandbox {
	GinkgoHelper()
	sb := &sandboxv1beta1.Sandbox{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: l.key.Namespace, Name: sandboxName(l.key.Name)}, sb)).To(Succeed())
	return sb
}

func (l *t176Loop) setPolicy(change func(*coxv1alpha1.AgentPolicySpec)) {
	GinkgoHelper()
	ap := &coxv1alpha1.AgentPolicy{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: l.key.Namespace, Name: t176Policy}, ap)).To(Succeed())
	change(&ap.Spec)
	Expect(k8sClient.Update(ctx, ap)).To(Succeed())
}

// startPod plays the agent-sandbox controller and the kubelet: a pod with the
// template of the Sandbox, whose runner ended without a proof.
func (l *t176Loop) startPod() {
	GinkgoHelper()
	sb := l.sandbox()
	agent := t176Agent(sb.Spec.PodTemplate.Spec)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: sb.Name, Namespace: sb.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sb, sandboxv1beta1.GroupVersion.WithKind("Sandbox"))}},
		Spec: corev1.PodSpec{NodeName: "t176-node", Containers: []corev1.Container{{Name: agent.Name, Image: agent.Image, Command: agent.Command}}},
	}
	Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: agent.Name, State: *t183Ended(75, t177RunnerMessage("exec"))}}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

func t176Agent(spec corev1.PodSpec) corev1.Container {
	GinkgoHelper()
	i := slices.IndexFunc(spec.Containers, func(c corev1.Container) bool { return c.Name == agentContainerNameS4 })
	Expect(i).To(BeNumerically(">=", 0))
	return spec.Containers[i]
}

// expectProof checks the flags, the volume and the two mounts of the agent. An
// empty value of the flag means that the pod has none of them.
func expectProof(spec corev1.PodSpec, lists, limit string) {
	GinkgoHelper()
	agent := t176Agent(spec)
	isProofVolume := func(v corev1.Volume) bool { return v.DownwardAPI != nil }
	if lists == "" {
		Expect(agent.Command).NotTo(ContainElement(HavePrefix("-prove-enforcement")))
		Expect(slices.ContainsFunc(spec.Volumes, isProofVolume)).To(BeFalse())
		Expect(agent.VolumeMounts).NotTo(ContainElement(HaveField("MountPath", HavePrefix("/coxswain-proof"))))
		return
	}
	Expect(agent.Command).To(Equal(append(slices.Clone(s3RunnerCommand),
		"-prove-enforcement="+lists, "-prove-enforcement-timeout="+limit)))
	i := slices.IndexFunc(spec.Volumes, isProofVolume)
	Expect(i).To(BeNumerically(">=", 0))
	name := &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.name"}
	modes := map[string]int32{}
	for _, item := range spec.Volumes[i].DownwardAPI.Items {
		Expect(item.FieldRef).To(Equal(name))
		modes[item.Path] = *item.Mode
	}
	Expect(modes).To(Equal(map[string]int32{"exec": 0o555, "file": 0o444}))
	mounts := map[string]corev1.VolumeMount{}
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		for _, m := range c.VolumeMounts {
			if m.Name == spec.Volumes[i].Name {
				Expect(c.Name).To(Equal(agent.Name), "only the agent container has the files")
				mounts[m.MountPath] = m
			}
		}
	}
	Expect(mounts).To(HaveLen(2))
	for _, file := range []string{"exec", "file"} {
		Expect(mounts["/coxswain-proof/"+file]).To(And(HaveField("SubPath", file), HaveField("ReadOnly", true)))
	}
}

func expectReason(loop *coxv1alpha1.Loop, reason string) {
	GinkgoHelper()
	Expect(t177Cond(loop)).To(And(Not(BeNil()), HaveField("Reason", reason)))
}

var _ = Describe("T-176: the runner must prove that KubeArmor enforces the policy", func() {
	execList := []string{runnerShellPath, c6aGitBin}
	fileList := []string{t176FileList}

	It("uses the files that the runner tries", func() {
		// The runner is another Go module, so the spec reads its source.
		src, err := os.ReadFile("../../runner/enforcement_proof.go")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(src)).To(And(ContainSubstring(`= "/coxswain-proof/exec"`), ContainSubstring(`= "/coxswain-proof/file"`)))
	})

	DescribeTable("the pod asks for a proof only when KubeArmor will refuse something",
		func(pol coxv1alpha1.AgentPolicySpec, change func(*LoopReconciler, *coxv1alpha1.Loop), lists string) {
			l := newT176Loop(pol, change)
			sb := l.sandbox()
			expectProof(sb.Spec.PodTemplate.Spec, lists, "2m0s")
			Expect(sb.Spec.OperatingMode).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning))
			Expect(t177Cond(l.pass())).To(BeNil())
		},
		Entry("an exec list", coxv1alpha1.AgentPolicySpec{Exec: execList}, func(*LoopReconciler, *coxv1alpha1.Loop) {}, "exec"),
		Entry("a files list", coxv1alpha1.AgentPolicySpec{Files: fileList}, func(*LoopReconciler, *coxv1alpha1.Loop) {}, "files"),
		Entry("both lists", coxv1alpha1.AgentPolicySpec{Exec: execList, Files: fileList}, func(*LoopReconciler, *coxv1alpha1.Loop) {}, "exec,files"),
		Entry("a harness", coxv1alpha1.AgentPolicySpec{Exec: execList}, func(r *LoopReconciler, loop *coxv1alpha1.Loop) {
			r.AgentHarnesses = map[string]string{"pi": s3OtherImg}
			loop.Spec.Agent.Harness = "pi"
		}, "exec"),
		Entry("no list", coxv1alpha1.AgentPolicySpec{}, func(*LoopReconciler, *coxv1alpha1.Loop) {}, ""),
		Entry("learn mode", coxv1alpha1.AgentPolicySpec{Exec: execList, Files: fileList, AuditOnly: true}, func(*LoopReconciler, *coxv1alpha1.Loop) {}, ""),
		Entry("--allow-unenforced", coxv1alpha1.AgentPolicySpec{Exec: execList, Files: fileList},
			func(r *LoopReconciler, _ *coxv1alpha1.Loop) { r.AllowUnenforced = true }, ""),
		Entry("an image that is not a runner", coxv1alpha1.AgentPolicySpec{Exec: execList, Files: fileList},
			func(_ *LoopReconciler, loop *coxv1alpha1.Loop) { loop.Spec.Agent.Image = s3OtherImg }, ""),
	)

	It("the pod gets the limit of the operator", func() {
		l := newT176Loop(coxv1alpha1.AgentPolicySpec{Exec: execList},
			func(r *LoopReconciler, _ *coxv1alpha1.Loop) { r.EnforcementProofTimeout = 5 * time.Minute })
		expectProof(l.sandbox().Spec.PodTemplate.Spec, "exec", "5m0s")
	})

	It("the Sandbox of the same Loop follows a change of the lists", func() {
		l := newT176Loop(coxv1alpha1.AgentPolicySpec{Exec: execList})
		for _, step := range []struct {
			exec, files []string
			lists       string
		}{{execList, fileList, "exec,files"}, {nil, fileList, "files"}, {nil, nil, ""}, {execList, nil, "exec"}} {
			l.setPolicy(func(p *coxv1alpha1.AgentPolicySpec) { p.Exec, p.Files = step.exec, step.files })
			l.pass()
			expectProof(l.sandbox().Spec.PodTemplate.Spec, step.lists, "2m0s")
		}
	})

	It("a policy that cannot be read holds the Loop, and its pod asks for both proofs", func() {
		l := newT176Loop(coxv1alpha1.AgentPolicySpec{})
		loop := l.pass()
		Expect(l.r.sandboxSuspendedByGate(ctx, loop)).To(BeFalse(), "control")
		loop.Spec.PolicyRefs = []string{"missing"}
		Expect(l.r.proofPathHold(ctx, loop)).To(BeTrue())
		containers, _, volumes := agentPodSpec(ctx, l.r, loop, true)
		expectProof(corev1.PodSpec{Containers: containers, Volumes: volumes}, "exec,files", "2m0s")
	})

	DescribeTable("a list that covers the proof path holds the Loop until the entry is gone",
		func(add func(*coxv1alpha1.AgentPolicySpec), entry string) {
			l := newT176Loop(coxv1alpha1.AgentPolicySpec{Exec: execList, Files: fileList})
			Expect(l.sandbox().Spec.OperatingMode).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning), "control")
			l.setPolicy(add)
			for range 3 {
				loop := l.pass()
				cond := t177Cond(loop)
				Expect(cond).NotTo(BeNil())
				Expect(cond.Status).To(Equal(metav1.ConditionTrue))
				Expect(cond.Reason).To(Equal("ProofPathAllowed"))
				Expect(cond.Message).To(And(ContainSubstring("AgentPolicy "+t176Policy+" "), ContainSubstring(entry)))
				Expect(loop.Status.Phase).NotTo(Equal(coxv1alpha1.LoopPhaseFailed))
				Expect(l.sandbox().Spec.OperatingMode).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended))
			}
			Expect(l.events).To(ConsistOf(And(ContainSubstring(t176Policy), ContainSubstring(entry))), "one Event for three passes")

			l.setPolicy(func(p *coxv1alpha1.AgentPolicySpec) { p.Exec, p.Files = execList, fileList })
			loop := l.pass()
			expectReason(loop, "PolicyChanged")
			Expect(t177Cond(loop).Status).To(Equal(metav1.ConditionFalse))
			Expect(l.sandbox().Spec.OperatingMode).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning))
			Expect(l.events).To(HaveLen(1))
		},
		Entry("file entry", func(p *coxv1alpha1.AgentPolicySpec) { p.Files = append(p.Files, "/coxswain-proof/file") }, "/coxswain-proof/file"),
		Entry("directory entry", func(p *coxv1alpha1.AgentPolicySpec) { p.Files = append(p.Files, "/coxswain-proof/") }, "/coxswain-proof/"),
		Entry("exec entry", func(p *coxv1alpha1.AgentPolicySpec) { p.Exec = append(p.Exec, "/coxswain-proof/exec") }, "/coxswain-proof/exec"),
	)

	It("the hold ends when KubeArmor has nothing to refuse any more", func() {
		l := newT176Loop(coxv1alpha1.AgentPolicySpec{Files: []string{"/coxswain-proof/"}})
		Expect(conditionTruePresent(l.pass(), coxv1alpha1.SandboxEnforcementNotProvenCondition)).To(BeTrue())
		l.setPolicy(func(p *coxv1alpha1.AgentPolicySpec) { p.AuditOnly = true })
		// Learn mode brings an egress proxy and another DNS forwarder. No gate is looked
		// at before that forwarder is Ready.
		l.pass()
		l.startProxies()
		expectReason(l.pass(), "PolicyChanged")
		Expect(l.sandbox().Spec.OperatingMode).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning))
	})

	DescribeTable("an entry that does not cover the proof path holds nothing",
		func(entry string) {
			l := newT176Loop(coxv1alpha1.AgentPolicySpec{Files: []string{entry}})
			Expect(t177Cond(l.pass())).To(BeNil())
			Expect(l.sandbox().Spec.OperatingMode).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning))
		},
		Entry("the root directory only (I287)", "/"),
		Entry("the directory itself, as a file", "/coxswain-proof"),
		Entry("another directory with the same beginning", "/coxswain-proof2/"),
	)

	It("a list that covers the proof path does not hold an image that is not a runner", func() {
		l := newT176Loop(coxv1alpha1.AgentPolicySpec{Files: []string{"/coxswain-proof/"}},
			func(_ *LoopReconciler, loop *coxv1alpha1.Loop) { loop.Spec.Agent.Image = s3OtherImg })
		Expect(t177Cond(l.pass())).To(BeNil())
		Expect(l.sandbox().Spec.OperatingMode).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning))
	})

	It("a paused Loop has no such condition, also when a list covers the proof path", func() {
		l := newT176Loop(coxv1alpha1.AgentPolicySpec{Files: []string{"/coxswain-proof/"}})
		loop := l.pass()
		loop.Status.Phase = coxv1alpha1.LoopPhasePaused
		setCondition(loop, coxv1alpha1.SandboxEnforcementNotProvenCondition, metav1.ConditionFalse, "SandboxStopped", "paused")
		_ = l.r.sandboxSuspendedByGate(ctx, loop)
		expectReason(loop, "SandboxStopped")
	})

	It("both holds show their reason: the proof path and the model proxy", func() {
		l := newT176Loop(coxv1alpha1.AgentPolicySpec{Files: fileList})
		l.setPolicy(func(p *coxv1alpha1.AgentPolicySpec) { p.Files = []string{"/coxswain-proof/"} })
		loop := l.pass()
		loop.Status.Conditions = nil
		proxy := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: l.key.Namespace, Name: proxyPodName(l.key.Name)}, proxy)).To(Succeed())
		proxy.Status.Conditions = nil
		Expect(k8sClient.Status().Update(ctx, proxy)).To(Succeed())
		Expect(l.r.sandboxSuspendedByGate(ctx, loop)).To(BeTrue())
		Expect(conditionTruePresent(loop, coxv1alpha1.SandboxEnforcementNotProvenCondition)).To(BeTrue())
		Expect(conditionTruePresent(loop, coxv1alpha1.ModelProxyNotReadyCondition)).To(BeTrue())
	})

	It("a pod without a proof does not change the reason ProofPathAllowed", func() {
		l := newT176Loop(coxv1alpha1.AgentPolicySpec{Exec: execList})
		l.startPod()
		expectReason(l.pass(), "NoRefusal")
		l.setPolicy(func(p *coxv1alpha1.AgentPolicySpec) { p.Exec = append(p.Exec, "/coxswain-proof/exec") })
		for range 3 {
			expectReason(l.pass(), "ProofPathAllowed")
		}
		Expect(l.events).To(HaveLen(2), "one Event for each reason")
	})

	DescribeTable("a pod whose flag is outdated is replaced after its runner had no proof",
		func(change func(*coxv1alpha1.AgentPolicySpec), lists string) {
			l := newT176Loop(coxv1alpha1.AgentPolicySpec{Exec: execList})
			l.startPod()
			uid := l.sandbox().UID
			expectReason(l.pass(), "NoRefusal")
			Expect(l.sandbox().UID).To(Equal(uid), "the flag fits the policy: the kubelet starts the runner again")

			l.setPolicy(change)
			loop := l.pass()
			expectReason(loop, "PolicyChanged")
			sb := &sandboxv1beta1.Sandbox{}
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: l.key.Namespace, Name: sandboxName(l.key.Name)}, sb)
			Expect(client.IgnoreNotFound(err)).To(Succeed())
			Expect(err != nil || sb.UID != uid || sb.DeletionTimestamp != nil).To(BeTrue(), "the old Sandbox is deleted")

			loop = l.pass()
			next := l.sandbox()
			Expect(next.UID).NotTo(Equal(uid))
			expectProof(next.Spec.PodTemplate.Spec, lists, "2m0s")
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
			if loop.Status.Agent != nil {
				Expect(loop.Status.Agent.InfraAttempts).To(BeZero(), "no harness ran, so no attempt was used")
			}
		},
		Entry("the list went away", func(p *coxv1alpha1.AgentPolicySpec) { p.Exec = nil }, ""),
		Entry("another list", func(p *coxv1alpha1.AgentPolicySpec) { p.Exec, p.Files = nil, fileList }, "files"),
		Entry("one list more", func(p *coxv1alpha1.AgentPolicySpec) { p.Files = fileList }, "exec,files"),
		Entry("learn mode", func(p *coxv1alpha1.AgentPolicySpec) { p.AuditOnly = true }, ""),
	)

	It("a pod whose runner works keeps its Sandbox after a change of the lists", func() {
		l := newT176Loop(coxv1alpha1.AgentPolicySpec{Exec: execList})
		l.startPod()
		pod := &corev1.Pod{}
		key := types.NamespacedName{Namespace: l.key.Namespace, Name: sandboxName(l.key.Name)}
		Expect(k8sClient.Get(ctx, key, pod)).To(Succeed())
		pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		uid := l.sandbox().UID
		l.setPolicy(func(p *coxv1alpha1.AgentPolicySpec) { p.Exec = nil })
		l.pass()
		l.pass()
		Expect(l.sandbox().UID).To(Equal(uid))
	})
})
