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
// Suspended fail-closed while the FIRST clone is not done — status.baseCommit
// is empty in any state (the Job not created yet, the clone in progress, a
// terminal failure surfaced as WorkspaceCloneFailed, or the evidence-gone
// case: a Succeeded Job whose pod was deleted before the SHA was read back —
// the agent must not run with no pinned base) — and, once baseCommit is
// recorded, while a live clone pod still exists (the RWO workspace PVC
// holder; the operator-restart race between the record and the pod delete).
// A terminal clone failure (the JobFailed condition, or Succeeded-with-no-pod
// for the lost evidence) is surfaced as WorkspaceCloneFailed=True + one
// Warning Event.
//
// The other gates are satisfied in these specs (no model endpoint -> no
// D35a hold; CNIProber = CNIEnforced -> no D38 hold; AllowUnenforced -> no
// D30 hold), so the sandbox mode is driven ONLY by the clone gate — the
// isolation the gate's mutation check needs (delete cloneGateSuspended's hold
// and spec 1 must FAIL: the sandbox would be Running with an unfinished clone
// holding the RWO workspace PVC; delete the pinned-branch hold and the
// operator-restart-race spec must FAIL; restore the old "Succeeded + no live
// pod -> open" tail and the evidence-gone spec must FAIL with the sandbox
// Running).
package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

	cgCond := func(l *coxv1alpha1.Loop) *metav1.Condition {
		for i := range l.Status.Conditions {
			if l.Status.Conditions[i].Type == coxv1alpha1.WorkspaceCloneFailedCondition {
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

		By("the clone pod terminates with the resolved SHA: baseCommit is recorded")
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone-pod"}, pod)).To(Succeed())
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: "clone", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: s3BaseCommitSHA}}},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		cgReconcile(r, ns, name) // the read-back records status.baseCommit
		Expect(cgGetLoop(ns, name).Status.BaseCommit).To(Equal(s3BaseCommitSHA),
			"the operator must record the clone's SHA in status.baseCommit")

		By("the sandbox stays held while the clone pod still exists (the operator-restart race: the record is in, the pod delete is pending)")
		Expect(cgSandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"even once baseCommit is recorded, a live clone pod holds the RWO workspace PVC")
		cgReconcile(r, ns, name) // the cleanup pass deletes the clone pod + netpol

		By("the clone pod is gone: the gate releases and the sandbox runs")
		cgReconcile(r, ns, name)
		Expect(cgSandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning),
			"the clone gate must release the sandbox once the clone is done, baseCommit is recorded, and the clone pod is gone")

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

		By("the clone Job fails terminally (the Job controller set the JobFailed condition: retries exhausted)")
		job := cgCloneJob(ns, name)
		now := metav1.Now()
		job.Status.StartTime = &now // the 1.34+ status validation requires startTime on a finished Job
		job.Status.Failed = 4       // backoffLimit is 3; the Job controller fails the Job when failed > backoffLimit
		job.Status.Conditions = []batchv1.JobCondition{{
			Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue,
			LastTransitionTime: now, Reason: "BackoffLimitExceeded",
			Message: "Job has reached the specified backoff limit",
		}, {
			Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
			LastTransitionTime: now, Reason: "BackoffLimitExceeded",
			Message: "Job has reached the specified backoff limit",
		}} // the 1.34+ status validation rejects JobFailed=True without JobFailureTarget=True
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		cgReconcile(r, ns, name)

		l := cgGetLoop(ns, name)
		c := cgCond(l)
		Expect(c).NotTo(BeNil(), "a terminal clone failure must set WorkspaceCloneFailed")
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(cgSandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"a failed clone must keep the sandbox held Suspended (the workspace is unusable)")
		events := drainEvents(r.Recorder.(*record.FakeRecorder))
		Expect(events).To(ContainElement(ContainSubstring("clone Job")), "a Warning Event must name the clone failure: %v", events)

		By("a re-reconcile keeps the condition and fires no second Event")
		cgReconcile(r, ns, name)
		l = cgGetLoop(ns, name)
		Expect(cgCond(l).Status).To(Equal(metav1.ConditionTrue))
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
		c := cgCond(l)
		Expect(c).NotTo(BeNil(), "a Succeeded clone Job with a missing pod and no recorded baseCommit must set WorkspaceCloneFailed")
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(l.Status.BaseCommit).To(BeEmpty())
		Expect(cgSandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"the agent must not run with no pinned baseCommit — the evidence is gone, and WorkspaceCloneFailed holds the sandbox until the clone Job is deleted and the clone re-runs (P2-b)")
	})
	It("holds the sandbox Suspended while the clone pod still exists, even once baseCommit is recorded (the operator-restart race, P2-b)", func() {
		ns := cgNS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := cgReconciler()
		name := "cgate4"
		Expect(k8sClient.Create(ctx, cgLoop(name, ns))).To(Succeed())
		cgReconcile(r, ns, name)

		By("the clone completes and the read-back records the baseCommit")
		job := cgCloneJob(ns, name)
		job.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		cgClonePodStandin(ns, name, name+"-clone-pod", false, s3BaseCommitSHA)
		cgReconcile(r, ns, name)
		Expect(cgGetLoop(ns, name).Status.BaseCommit).To(Equal(s3BaseCommitSHA), "the read-back must pin the SHA")

		By("a live clone pod still exists (the operator restarted between the record and the pod delete)")
		cgClonePodStandin(ns, name, name+"-clone-pod2", false, s3BaseCommitSHA)
		cgReconcile(r, ns, name)
		Expect(cgSandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"the sandbox must stay held while a live clone pod holds the RWO workspace PVC, even once baseCommit is recorded")

		By("the clone pod is gone (the cleanup deleted it): the sandbox releases")
		cgReconcile(r, ns, name) // the cleanup pass deletes the leftover clone pod
		Expect(cgSandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning),
			"with no live clone pod and a pinned baseCommit the gate opens")
	})

	It("does not raise WorkspaceCloneFailed while a retry is in progress (failed == backoffLimit, no JobFailed condition yet, P2-d/P3-a)", func() {
		ns := cgNS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := cgReconciler()
		name := "cgate5"
		Expect(k8sClient.Create(ctx, cgLoop(name, ns))).To(Succeed())
		cgReconcile(r, ns, name)

		By("three attempts failed (== backoffLimit 3) and a fourth is running - the Job controller has NOT set JobFailed")
		job := cgCloneJob(ns, name)
		job.Status.Failed = 3
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		cgClonePodStandin(ns, name, name+"-clone-failed1", false, "fatal: repository not found")
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone-failed1"}, pod)).To(Succeed())
		// The standin's terminated state is exit 0; make it a failed attempt (exit 128).
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "clone", State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 128, Message: "fatal: repository not found"}}}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		cgClonePodStandin(ns, name, name+"-clone-running4", true, "")
		cgReconcile(r, ns, name)

		l := cgGetLoop(ns, name)
		Expect(cgCond(l)).To(BeNil(),
			"a retry in progress (failed == backoffLimit, no JobFailed condition) is NOT terminal - the Job is still entitled to its fourth pod")
		Expect(cgSandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"the sandbox stays held while the baseCommit is still empty")
	})

	It("makes no decision while the clone container is Waiting (P2-d)", func() {
		ns := cgNS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := cgReconciler()
		name := "cgate6"
		Expect(k8sClient.Create(ctx, cgLoop(name, ns))).To(Succeed())
		cgReconcile(r, ns, name)

		By("the clone pod's clone container is Waiting (image pull / not started) - in progress, no decision")
		job := cgCloneJob(ns, name)
		Expect(job.Status.Succeeded).To(BeZero(), "no attempt has succeeded yet")
		cgClonePodStandin(ns, name, name+"-clone-waiting", true, "")
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone-waiting"}, pod)).To(Succeed())
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "clone", State: corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullInProgress"}}}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		cgReconcile(r, ns, name)

		l := cgGetLoop(ns, name)
		Expect(cgCond(l)).To(BeNil(),
			"a Waiting clone container is in progress - no decision (no WorkspaceCloneFailed)")
		Expect(l.Status.BaseCommit).To(BeEmpty())
		Expect(cgSandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"the sandbox stays held while the clone has not finished")
	})

	It("records baseCommit from a retried clone (one failed pod, one succeeded pod) regardless of list order (P1-a)", func() {
		ns := cgNS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := cgReconciler()
		name := "cgate7"
		const shaRetry = "1111111111111111111111111111111111111111"
		Expect(k8sClient.Create(ctx, cgLoop(name, ns))).To(Succeed())
		cgReconcile(r, ns, name)

		By("the Job's first attempt failed (exit 128) and its retry succeeded - the Job controller reports Succeeded=1, Failed=1")
		job := cgCloneJob(ns, name)
		job.Status.Succeeded = 1
		job.Status.Failed = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		cgClonePodStandin(ns, name, name+"-clone-aaaaa", false, "fatal: unable to access")
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone-aaaaa"}, pod)).To(Succeed())
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "clone", State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 128, Message: "fatal: unable to access"}}}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		cgClonePodStandin(ns, name, name+"-clone-zzzzz", false, shaRetry)

		for range 3 {
			cgReconcile(r, ns, name)
		}
		l := cgGetLoop(ns, name)
		GinkgoWriter.Printf("RV-A: baseCommit=%q\n", l.Status.BaseCommit)
		Expect(l.Status.BaseCommit).To(Equal(shaRetry),
			"the succeeded retry's SHA must be recorded even though the failed pod is listed first")
		Expect(cgCond(l)).To(BeNil(),
			"a retried clone that succeeded is not a failure - no WorkspaceCloneFailed")
		cgReconcile(r, ns, name) // the pin releases the gate (the cleanup deletes both pods)
		Expect(cgSandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning))
	})

	It("does not read a pod of the DELETED (old) clone Job as the new baseCommit after a repo change (P1-b), and holds the new Job while the old pod lingers (P2)", func() {
		ns := cgNS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := cgReconciler()
		name := "cgate8"
		const shaNew = "1111111111111111111111111111111111111111"
		const shaOld = "2222222222222222222222222222222222222222"
		Expect(k8sClient.Create(ctx, cgLoop(name, ns))).To(Succeed())
		cgReconcile(r, ns, name)

		oldJob := cgCloneJob(ns, name)
		By("the old Job's pod is still running the clone of the OLD URL")
		cgClonePodStandin(ns, name, name+"-clone-old", true, "")

		By("the user edits spec.workspace.repo while baseCommit is still empty: the drift deletes the old Job (its pod lingers until GC)")
		l := cgGetLoop(ns, name)
		l.Spec.Workspace.Repo = "http://gitlab.tools.svc:3000/tools/proj.git"
		Expect(k8sClient.Update(ctx, l)).To(Succeed())
		cgReconcile(r, ns, name) // drift: old Job deleted (background propagation); its pod lingers

		By("the drift deleted the old Job (the new Job's creation is deferred to a later pass)")
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone"}, job)).
			To(MatchError(ContainSubstring("not found")),
				"the drifted old clone Job is deleted; the new Job is not created in the same pass")

		By("the P2 hold: a further reconcile, while the old pod still lingers, must NOT create the new Job (two pods would run the I73 wipe + clone on the same RWO workspace PVC)")
		cgReconcile(r, ns, name) // Job NotFound, old pod lingers -> the P2 hold fires
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone"}, job)).
			To(MatchError(ContainSubstring("not found")),
				"the new clone Job must not be created while the old Job's pod still holds the RWO workspace PVC")

		By("the old pod is GC'd: the P2 hold releases and the new Job is created for the new URL")
		oldPod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone-old"}, oldPod)).To(Succeed())
		Expect(k8sClient.Delete(ctx, oldPod)).To(Succeed())
		cgReconcile(r, ns, name) // the P2 hold releases; the new Job is created
		newJob := cgCloneJob(ns, name)
		Expect(newJob.UID).NotTo(Equal(oldJob.UID), "a new clone Job was created for the new URL")

		By("a lingering pod owned by the DELETED old Job finishes with the OLD URL's SHA - it must not be pinned (the read-back reads only the current Job's pods)")
		ctrl := true
		lingering := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-clone-old2", Namespace: ns,
				Labels:          map[string]string{cloneForLabel: name},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: oldJob.Name, UID: oldJob.UID, Controller: &ctrl}}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "clone", Image: s3StandinImage}}},
		}
		Expect(k8sClient.Create(ctx, lingering)).To(Succeed())
		lingering.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "clone", State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: shaOld}}}}
		Expect(k8sClient.Status().Update(ctx, lingering)).To(Succeed())

		By("the NEW Job's pod completes - only its SHA is pinned (the lingering old-Job pod is skipped)")
		cgClonePodStandin(ns, name, name+"-clone-new", false, shaNew)
		newJob = cgCloneJob(ns, name)
		newJob.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, newJob)).To(Succeed())
		cgReconcile(r, ns, name)
		Expect(cgGetLoop(ns, name).Status.BaseCommit).To(Equal(shaNew),
			"only the current Job's pod's SHA may be pinned; the lingering old-Job pod is skipped")
	})

	It("does not pin a finished old-Job pod's SHA while the new Job is absent (the drift window: Job NotFound, P1-b / RV-C)", func() {
		ns := cgNS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := cgReconciler()
		name := "cgate10"
		const shaOld = "2222222222222222222222222222222222222222"
		const shaNew = "1111111111111111111111111111111111111111"
		Expect(k8sClient.Create(ctx, cgLoop(name, ns))).To(Succeed())
		cgReconcile(r, ns, name)

		By("the old Job's pod finishes the OLD URL's clone (exit 0 + SHA) just before the user edits the repo")
		cgClonePodStandin(ns, name, name+"-clone-old", false, shaOld)

		By("the user edits spec.workspace.repo: the drift deletes the old Job, and the read-back runs in the same pass with the new Job still absent (the Job NotFound window)")
		l := cgGetLoop(ns, name)
		l.Spec.Workspace.Repo = "http://gitlab.tools.svc:3000/tools/proj.git"
		Expect(k8sClient.Update(ctx, l)).To(Succeed())
		cgReconcile(r, ns, name) // drift: old Job deleted (P2 hold: the old pod lingers, so the new Job is not created); read-back sees the Job NotFound + the old pod

		By("the old pod's SHA must NOT be pinned (the Job is absent, so no pod's ownership can be verified - the read-back falls through to the requeue return)")
		Expect(cgGetLoop(ns, name).Status.BaseCommit).To(BeEmpty(),
			"with the clone Job absent (the drift window), no pod may be read - the old URL's SHA must not be pinned")
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone"}, job)).
			To(MatchError(ContainSubstring("not found")), "the P2 hold keeps the new Job absent while the old pod lingers")

		By("the old pod is GC'd and the new Job runs: the NEW URL's SHA is pinned (not the old one)")
		oldPod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone-old"}, oldPod)).To(Succeed())
		Expect(k8sClient.Delete(ctx, oldPod)).To(Succeed())
		cgReconcile(r, ns, name) // new Job created
		cgClonePodStandin(ns, name, name+"-clone-new", false, shaNew)
		nj := cgCloneJob(ns, name)
		nj.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, nj)).To(Succeed())
		cgReconcile(r, ns, name)
		Expect(cgGetLoop(ns, name).Status.BaseCommit).To(Equal(shaNew),
			"only the new URL's clone SHA may be pinned")
	})

	It("stamps the clone pod with the pod-level fsGroup 65532 (P2-a)", func() {
		ns := cgNS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := cgReconciler()
		name := "cgate11"
		Expect(k8sClient.Create(ctx, cgLoop(name, ns))).To(Succeed())
		cgReconcile(r, ns, name)

		job := cgCloneJob(ns, name)
		sc := job.Spec.Template.Spec.SecurityContext
		Expect(sc).NotTo(BeNil(), "the clone pod must set a pod-level SecurityContext (the FRESH root-owned workspace PVC needs a fsGroup for the 65532 clone container)")
		Expect(sc.FSGroup).NotTo(BeNil(), "the clone pod must set a pod-level FSGroup (a fresh PVC is root-owned; without it the 65532 clone container's writes could fail)")
		Expect(*sc.FSGroup).To(Equal(int64(65532)), "the clone pod's fsGroup must match the clone container's uid (65532)")
	})

	It("holds the external-repo clone Job until the egress proxy is Ready, and creates it without the proxy for a completed-restore fork (N1, F70 exemption)", func() {
		ns := cgNS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := cgReconciler()
		name := "cgate12"
		// An EXTERNAL repo: the first clone dials the repo THROUGH the egress
		// proxy (workspaceInitNeedsProxy), so the Job must wait for the proxy.
		l := cgLoop(name, ns)
		l.Spec.Workspace.Repo = "https://github.com/example/repo.git"
		Expect(k8sClient.Create(ctx, l)).To(Succeed())
		cgReconcile(r, ns, name) // the egress proxy pod is created (not Ready); the clone Job is HELD

		By("the egress proxy pod exists but is not Ready: the clone Job is held (the clone script does not retry a refused connect)")
		egPod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: egressProxyPodName(name)}, egPod)).To(Succeed(),
			"the egress proxy pod must be created for the external-repo init clone")
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone"}, job)).
			To(MatchError(ContainSubstring("not found")),
				"the clone Job must not be created until the egress proxy pod is owned+Ready")

		By("the egress proxy pod becomes Ready: the clone Job is created")
		egPod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, egPod)).To(Succeed())
		cgReconcile(r, ns, name)
		cgCloneJob(ns, name) // now present
	})

	It("creates the clone Job WITHOUT waiting for the egress proxy for a completed-restore fork (N1, the F70 marker-path exemption)", func() {
		ns := cgNS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := cgReconciler()
		name := "cgate13"
		// A fork (external repo) whose restore is completed for the current target:
		// its clone takes the marker path (no repo dial), so it must not wait for
		// the egress proxy (F70).
		l := cgLoop(name, ns)
		l.Spec.Workspace.Repo = "https://github.com/example/repo.git"
		l.Spec.ForkOf = &coxv1alpha1.ForkOf{Loop: "src", Iteration: 0}
		Expect(k8sClient.Create(ctx, l)).To(Succeed())
		// The restore marker is set via the status subresource AFTER create (envtest
		// strips status on Create), so the completed-restore fork is recognised.
		l = cgGetLoop(ns, name)
		f70MarkForkRestored(l)
		Expect(k8sClient.Status().Update(ctx, l)).To(Succeed())
		cgReconcile(r, ns, name)

		By("the egress proxy pod exists but is not Ready: the clone Job is still created (the completed-restore fork's clone takes the marker path and never dials the repo)")
		cgCloneJob(ns, name) // present despite the proxy not being Ready
	})

	It("updates the clone netpol in place when the repo moves namespaces, and recreates the Job on drift (P2-c, R16 same-Loop update)", func() {
		ns := cgNS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := cgReconciler()
		name := "cgate9"
		Expect(k8sClient.Create(ctx, cgLoop(name, ns))).To(Succeed()) // repo: gitea.samples.svc -> ns samples
		cgReconcile(r, ns, name)

		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone-netpol"}, np)).To(Succeed())
		oldRV := np.ResourceVersion
		var oldNS string
		for i := range np.Spec.Egress {
			for j := range np.Spec.Egress[i].To {
				if s := np.Spec.Egress[i].To[j].NamespaceSelector; s != nil {
					oldNS = s.MatchLabels["kubernetes.io/metadata.name"]
				}
			}
		}
		Expect(oldNS).To(Equal("samples"), "the repo peer selects the repo's namespace")

		By("the repo moves to a different namespace: the Job is recreated (new stamp) and the netpol is UPDATED in place (new NamespaceSelector)")
		l := cgGetLoop(ns, name)
		l.Spec.Workspace.Repo = "http://gitlab.tools.svc:3000/tools/proj.git"
		Expect(k8sClient.Update(ctx, l)).To(Succeed())
		cgReconcile(r, ns, name) // drift: old Job deleted; the netpol is updated to the new repo's peer
		cgReconcile(r, ns, name) // the recreated Job settles
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone-netpol"}, np)).To(Succeed())
		Expect(np.ResourceVersion).NotTo(Equal(oldRV), "the netpol must be updated in place, not left stale")
		var newNS string
		for i := range np.Spec.Egress {
			for j := range np.Spec.Egress[i].To {
				if s := np.Spec.Egress[i].To[j].NamespaceSelector; s != nil {
					newNS = s.MatchLabels["kubernetes.io/metadata.name"]
				}
			}
		}
		Expect(newNS).To(Equal("tools"), "the netpol's repo peer must follow the repo to its new namespace")
	})

	// I284 follow-up (after-pin re-create guard): the cached `loop` handed to
	// ensureCloneJob can hold a STALE empty baseCommit (a lost-update /
	// cache-lag race) while the API server already has it pinned. Without the
	// guard, the NotFound creation branch would re-create the clone Job +
	// netpol on that stale view, re-fencing the workspace AFTER the clone had
	// already completed (observed live: <loop>-clone-netpol re-created ~10 min
	// after the baseCommit was pinned). The guard re-reads baseCommit through
	// the non-cached apiReader before the creation side-effect; if it is
	// pinned in etcd, creation is skipped and the cleanup path runs instead.
	It("does NOT re-create the clone Job + netpol when the cached baseCommit is stale-empty but the API server has it pinned (after-pin re-create guard)", func() {
		ns := cgNS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "cg-apin"
		Expect(k8sClient.Create(ctx, cgLoop(name, ns))).To(Succeed())
		// The clone has completed: baseCommit is pinned in the API server.
		seedLoopBaseCommit(ctx, k8sClient, name, ns)

		// Precondition: no clone Job exists (deleted, or the operator restarted
		// after the pin) — this is the NotFound creation branch.
		job := &batchv1.Job{}
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone"}, job)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "precondition: the clone Job is absent")

		// The stale cached view this pass would have: baseCommit EMPTY, while the
		// API server has it pinned. The reconciler's apiReader reads the real
		// (pinned) Loop; r.Client drives the Job/pod/netpol lookups.
		r := cgReconciler()
		stale := cgGetLoop(ns, name)
		stale.Status.BaseCommit = ""

		// The guard must re-read baseCommit from the API server (pinned) and
		// NOT create the clone Job + netpol (that would re-fence the workspace
		// after the clone completed).
		Expect(r.ensureCloneJob(ctx, stale)).To(Succeed())

		job = &batchv1.Job{}
		err = k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone"}, job)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the guard skipped creation: no clone Job was re-created")
		np := &networkingv1.NetworkPolicy{}
		err = k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone-netpol"}, np)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the guard skipped creation: no clone netpol was re-created")
	})
})
