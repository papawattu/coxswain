/*
Copyright 2026 papawattu.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// I284 / D146 (a): the first-clone gate. The clone gate holds the sandbox
// Suspended while the first clone is not done — the <loop>-clone Job is not
// Succeeded, or its pod still exists (the RWO workspace PVC). It releases on
// the recorded status.baseCommit (cloneJobNeeded false). A terminal clone
// failure (Job failed, or Succeeded-with-no-pod) is surfaced as
// WorkspaceCloneFailed=True + one Warning Event.
//
// The other gates are satisfied in these specs (no model endpoint -> no
// D35a hold; CNIProber = CNIEnforced -> no D38 hold; AllowUnenforced -> no
// D30 hold), so the sandbox mode is driven ONLY by the clone gate — the
// isolation the gate's mutation check needs (delete cloneGateSuspended's hold
// and spec 1 must FAIL: the sandbox would be Running with an unfinished clone
// holding the RWO workspace PVC).
package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

var _ = Describe("I284: the first-clone gate (D146 (a))", func() {
	ctx := context.Background()

	cgNS := func() string { return "cgate-" + nowSuffix() }

	cgLoop := func(name, ns string) *coxv1alpha1.Loop {
		return &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      "I284 clone gate spec",
				Workspace: testWorkspace(), // repo set -> a first clone is needed
				Agent:     coxv1alpha1.AgentConfig{Image: runnerImage},
			},
		}
	}

	cgReconcile := func(r *LoopReconciler, ns, name string) {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		Expect(err).NotTo(HaveOccurred(), "I284 clone gate: reconcile %s/%s", ns, name)
	}

	cgGetLoop := func(ns, name string) *coxv1alpha1.Loop {
		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, got)).To(Succeed())
		return got
	}

	cgSandboxMode := func(ns, name string) sandboxv1beta1.SandboxOperatingMode {
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: sandboxName(name)}, sb)).To(Succeed(),
			"I284 clone gate: the operator must have created the sandbox")
		return sb.Spec.OperatingMode
	}

	cgCloneJob := func(ns, name string) *batchv1.Job {
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone"}, job)).To(Succeed(),
			"I284 clone gate: the operator must have created the <loop>-clone Job")
		return job
	}

	// cgClonePodStandin creates a clone pod with the loop's clone-for label and
	// a 'clone' container in the given state (the envtest stand-in for the Job
	// pod; envtest has no Job controller). It carries the Job's owner ref, so
	// the gate's ownership check (the pod is held by the clone Job) sees it.
	cgClonePodStandin := func(ns, name, podName string, running bool, msg string) {
		var state corev1.ContainerState
		if running {
			state = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
		} else {
			state = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: msg}}
		}
		job := cgCloneJob(ns, name)
		controller := true
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: podName, Namespace: ns,
				Labels:          map[string]string{cloneForLabel: name},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: &controller}},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "clone", Image: s3StandinImage}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "clone", State: state}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	cgCond := func(l *coxv1alpha1.Loop, condType string) *metav1.Condition {
		for i := range l.Status.Conditions {
			if l.Status.Conditions[i].Type == condType {
				return &l.Status.Conditions[i]
			}
		}
		return nil
	}

	// cgReconciler wires the same gate environment as the other gate specs:
	// CNI enforced (no D38 hold), AllowUnenforced (no D30 hold), a real
	// apiReader (the baseCommit read-back path), and no model endpoint on the
	// Loop (no D35a hold).
	cgReconciler := func() *LoopReconciler {
		return &LoopReconciler{
			CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(),
			apiReader: k8sClient, AllowUnenforced: true, Recorder: record.NewFakeRecorder(64),
		}
	}

	It("holds the sandbox Suspended while the first clone is not done and releases it on the recorded baseCommit (I284)", func() {
		ns := cgNS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := cgReconciler()
		name := "cgate1"
		Expect(k8sClient.Create(ctx, cgLoop(name, ns))).To(Succeed())
		cgReconcile(r, ns, name)

		By("the clone is in progress (Job created, not Succeeded): the sandbox is held Suspended")
		job := cgCloneJob(ns, name)
		Expect(job.Status.Succeeded).To(BeNumerically("==", 0), "the clone Job is not yet Succeeded")
		Expect(cgSandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"the clone gate must hold the sandbox Suspended while the first clone is in progress")

		By("the Job Succeeds but its pod still exists: the sandbox stays held (the pod holds the RWO workspace PVC)")
		job = cgCloneJob(ns, name)
		job.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		cgClonePodStandin(ns, name, name+"-clone-pod", true, "")
		cgReconcile(r, ns, name)
		Expect(cgSandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"a Succeeded clone Job whose pod still exists must still hold the sandbox (RWO PVC)")

		By("the clone pod terminates with the resolved SHA: baseCommit is recorded and the sandbox releases")
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone-pod"}, pod)).To(Succeed())
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: "clone", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: s3BaseCommitSHA}}},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		cgReconcile(r, ns, name) // the read-back records status.baseCommit
		Expect(cgGetLoop(ns, name).Status.BaseCommit).To(Equal(s3BaseCommitSHA),
			"the operator must record the clone's SHA in status.baseCommit")
		cgReconcile(r, ns, name) // the gate re-reads: cloneJobNeeded is now false
		Expect(cgSandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning),
			"the clone gate must release the sandbox once the clone is done and baseCommit is recorded")

		By("the clone pod and the clone netpol are cleaned up; the Job is kept as evidence")
		pods := &corev1.PodList{}
		Expect(k8sClient.List(ctx, pods, client.InNamespace(ns), client.MatchingLabels{cloneForLabel: name})).To(Succeed())
		Expect(pods.Items).To(BeEmpty(), "the clone pod must be deleted once the clone is done (releases the RWO PVC)")
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone-netpol"}, np)).
			To(MatchError(SatisfyAll(ContainSubstring("not found"))), "the clone netpol must be deleted once the clone is done")
		cgCloneJob(ns, name) // still present (evidence, GC'd with the Loop via the owner ref)
	})

	It("surfaces WorkspaceCloneFailed=True and one Warning Event on a terminally failed clone Job, and keeps the sandbox held", func() {
		ns := cgNS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := cgReconciler()
		name := "cgate2"
		Expect(k8sClient.Create(ctx, cgLoop(name, ns))).To(Succeed())
		cgReconcile(r, ns, name)

		By("the clone Job fails terminally (failed >= backoffLimit)")
		job := cgCloneJob(ns, name)
		job.Status.Failed = 3 // backoffLimit is 3
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		cgReconcile(r, ns, name)

		l := cgGetLoop(ns, name)
		c := cgCond(l, coxv1alpha1.WorkspaceCloneFailedCondition)
		Expect(c).NotTo(BeNil(), "a terminal clone failure must set WorkspaceCloneFailed")
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(cgSandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"a failed clone must keep the sandbox held Suspended (the workspace is unusable)")
		events := drainEvents(r.Recorder.(*record.FakeRecorder))
		Expect(events).To(ContainElement(ContainSubstring("clone Job")), "a Warning Event must name the clone failure: %v", events)

		By("a re-reconcile keeps the condition and fires no second Event")
		cgReconcile(r, ns, name)
		l = cgGetLoop(ns, name)
		Expect(cgCond(l, coxv1alpha1.WorkspaceCloneFailedCondition).Status).To(Equal(metav1.ConditionTrue))
		Expect(drainEvents(r.Recorder.(*record.FakeRecorder))).To(BeEmpty(),
			"the Warning Event fires once on the transition, not on every reconcile")
	})

	It("surfaces WorkspaceCloneFailed when the clone Job Succeeded but its pod is gone and baseCommit was never recorded (the evidence is gone)", func() {
		ns := cgNS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := cgReconciler()
		name := "cgate3"
		Expect(k8sClient.Create(ctx, cgLoop(name, ns))).To(Succeed())
		cgReconcile(r, ns, name)

		By("the Job Succeeds and its pod disappears externally (the SHA can no longer be read back)")
		job := cgCloneJob(ns, name)
		job.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		cgReconcile(r, ns, name)

		l := cgGetLoop(ns, name)
		c := cgCond(l, coxv1alpha1.WorkspaceCloneFailedCondition)
		Expect(c).NotTo(BeNil(), "a Succeeded clone Job with a missing pod and no recorded baseCommit must set WorkspaceCloneFailed")
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(l.Status.BaseCommit).To(BeEmpty())
		Expect(cgSandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning),
			"the gate opens on a Succeeded Job with no live pod (the PVC is free and the workspace was cloned); the CloneFailed condition is about the lost baseCommit evidence, not the PVC")
	})
})
