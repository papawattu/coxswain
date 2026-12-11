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

// T-53: the clone Job race (devops' T-52 kind run, .samples/t52-lab-061b94f/
// run1-failed/06-root-cause.md). The clone pod exits 0 and the operator pins
// status.baseCommit from its termination message; the cleanup pass that then
// runs with the pinned view deleted the pod. The Job controller, not yet
// having counted the pod's success, counted the attempt FAILED and spawned
// retry pods on its backoff (10s/20s/40s). Each live retry re-armed
// cloneGateSuspended (the RWO PVC hold), which suspended the sandbox and
// SIGTERMed the in-flight agent.
//
// The fix: cleanupCloneJob must not delete a clone pod (or remove the clone
// netpol / clear the stale condition) while the clone Job can still spawn a
// retry pod. The Job controller spawns only while the Job has neither
// recorded success (status.succeeded) nor a terminal JobFailed condition —
// so cleanup waits for the recorded outcome, and the Owns(Job) watch
// re-triggers the pass that proceeds.
var _ = Describe("T-53: cleanupCloneJob must not delete a clone pod the Job has not yet recorded", func() {
	ctx := context.Background()

	t53NS := func() string { return "t53-" + nowSuffix() }

	t53Loop := func(name, ns string) *coxv1alpha1.Loop {
		return &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      "T-53 clone Job race spec",
				Workspace: testWorkspace(), // repo set -> a first clone is needed
				Agent:     coxv1alpha1.AgentConfig{Image: runnerImage},
			},
		}
	}

	t53Reconcile := func(r *LoopReconciler, ns, name string) {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		Expect(err).NotTo(HaveOccurred(), "T-53: reconcile %s/%s", ns, name)
	}

	t53GetLoop := func(ns, name string) *coxv1alpha1.Loop {
		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, got)).To(Succeed())
		return got
	}

	t53SandboxMode := func(ns, name string) sandboxv1beta1.SandboxOperatingMode {
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: sandboxName(name)}, sb)).To(Succeed(),
			"T-53: the operator must have created the sandbox")
		return sb.Spec.OperatingMode
	}

	t53CloneJob := func(ns, name string) *batchv1.Job {
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone"}, job)).To(Succeed(),
			"T-53: the operator must have created the <loop>-clone Job")
		return job
	}

	t53CloneNetpolGone := func(ns, name string) {
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone-netpol"}, np)).
			To(MatchError(SatisfyAll(ContainSubstring("not found"))), "the clone netpol must be deleted")
	}

	t53CloneNetpolPresent := func(ns, name string) {
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone-netpol"}, np)).To(Succeed(),
			"the clone netpol must still be present")
	}

	t53ListClonePods := func(ns, name string) []corev1.Pod {
		pods := &corev1.PodList{}
		Expect(k8sClient.List(ctx, pods, client.InNamespace(ns), client.MatchingLabels{cloneForLabel: name})).To(Succeed())
		return pods.Items
	}

	// t53ClonePodStandin is the envtest stand-in for a Job clone pod (envtest
	// has no Job controller): the clone-for label, the Job's owner ref, and a
	// 'clone' container in the given state (the shape of the I284 specs).
	t53ClonePodStandin := func(ns, name, podName string, running bool, msg string) {
		var state corev1.ContainerState
		if running {
			state = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
		} else {
			state = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: msg}}
		}
		job := t53CloneJob(ns, name)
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

	t53Cond := func(l *coxv1alpha1.Loop) *metav1.Condition {
		for i := range l.Status.Conditions {
			if l.Status.Conditions[i].Type == coxv1alpha1.WorkspaceCloneFailedCondition {
				return &l.Status.Conditions[i]
			}
		}
		return nil
	}

	// t53Reconciler wires the same gate environment as the I284 specs: a real
	// apiReader (the baseCommit read-back), AllowUnenforced (no D30 hold), CNI
	// enforced (no D38 hold), no model endpoint (no D35a hold).
	t53Reconciler := func() *LoopReconciler {
		return &LoopReconciler{
			CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(),
			apiReader: k8sClient, AllowUnenforced: true, Recorder: record.NewFakeRecorder(64),
		}
	}

	// AC1: the exact T-52 ordering — the clone pod is Succeeded (exit 0, SHA in
	// the termination message) but the Job has NOT yet recorded success
	// (status.succeeded == 0). The pin pass records baseCommit; the NEXT pass
	// (the cleanup path, now that the pinned view is in the API) must NOT
	// delete the pod (the Job controller would count the deletion as a failed
	// attempt and spawn retry pods). Cleanup proceeds once the Job records
	// success.
	It("does not delete a Succeeded clone pod while the Job has not recorded success, and cleans up once the Job does (AC1)", func() {
		ns := t53NS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := t53Reconciler()
		name := "t53a"
		Expect(k8sClient.Create(ctx, t53Loop(name, ns))).To(Succeed())
		t53Reconcile(r, ns, name) // the clone Job is created; the sandbox is held Suspended (clone in progress)

		By("the clone pod exits 0 with the SHA, but the Job has not yet recorded it (succeeded=0)")
		Expect(t53CloneJob(ns, name).Status.Succeeded).To(BeNumerically("==", 0), "the Job has not recorded success yet")
		t53ClonePodStandin(ns, name, name+"-clone-pod", false, s3BaseCommitSHA)
		t53Reconcile(r, ns, name) // the read-back pins baseCommit (the cleanup path runs on the NEXT pass)
		Expect(t53GetLoop(ns, name).Status.BaseCommit).To(Equal(s3BaseCommitSHA),
			"the operator records the clone's SHA in status.baseCommit")

		By("the cleanup pass (pinned view, Job still unrecorded) must hold: no delete, no decision")
		t53Reconcile(r, ns, name)
		Expect(t53ListClonePods(ns, name)).To(HaveLen(1),
			"the Succeeded clone pod must NOT be deleted while the Job has not recorded success (deleting it makes the Job count the attempt failed and spawn retry pods — the T-52 race)")
		t53CloneNetpolPresent(ns, name) // the clone fence stays up while the pod is live
		Expect(t53SandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"a live clone pod holds the RWO workspace PVC: the gate must hold")
		Expect(t53Cond(t53GetLoop(ns, name))).To(BeNil(),
			"no WorkspaceCloneFailed decision: the clone succeeded, the Job just has not counted it yet")

		By("the Job records success (succeeded=1): the next pass deletes the pod and the netpol")
		job := t53CloneJob(ns, name)
		job.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		t53Reconcile(r, ns, name)
		Expect(t53ListClonePods(ns, name)).To(BeEmpty(),
			"once the Job has recorded success it cannot spawn a retry, so the pod delete is safe (releases the RWO PVC)")
		t53CloneNetpolGone(ns, name)

		By("the gate releases: the sandbox runs")
		t53Reconcile(r, ns, name)
		Expect(t53SandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning),
			"the clone is done and the pod is gone: the sandbox must run")
	})

	// AC1 (in-progress state): the clone pod is RUNNING and the Job has
	// recorded neither success nor a terminal failure (it could still spawn a
	// retry): no deletion, no decision. The gate holds (pinned + live pod).
	It("does not delete or decide while the clone pod is Running and the Job is neither Failed nor Succeeded (AC1 in-progress)", func() {
		ns := t53NS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := t53Reconciler()
		name := "t53b"
		Expect(k8sClient.Create(ctx, t53Loop(name, ns))).To(Succeed())
		t53Reconcile(r, ns, name)

		By("baseCommit is pinned while a RUNNING clone pod exists and the Job has recorded nothing")
		l := t53GetLoop(ns, name)
		l.Status.BaseCommit = s3BaseCommitSHA // pinned (the read-back already ran)
		Expect(k8sClient.Status().Update(ctx, l)).To(Succeed())
		t53ClonePodStandin(ns, name, name+"-clone-pod", true, "")
		job := t53CloneJob(ns, name)
		Expect(job.Status.Succeeded).To(BeNumerically("==", 0), "the Job has not recorded success")
		Expect(r.cloneJobFailed(job)).To(BeFalse(), "the Job is not terminally failed (it could still spawn a retry)")
		t53Reconcile(r, ns, name)

		Expect(t53ListClonePods(ns, name)).To(HaveLen(1),
			"a live clone pod must not be deleted while the Job can still spawn a retry pod")
		Expect(t53Cond(t53GetLoop(ns, name))).To(BeNil(), "no decision while the Job is in progress")
		Expect(t53SandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended),
			"a live clone pod holds the RWO workspace PVC: the gate must hold")

		By("the Job records success: the cleanup deletes the pod (a Succeeded Job cannot spawn, so the delete is safe)")
		job = t53CloneJob(ns, name)
		job.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		t53Reconcile(r, ns, name)
		Expect(t53ListClonePods(ns, name)).To(BeEmpty(), "the pod is deleted once the Job has recorded success")
	})

	// AC2: once baseCommit is pinned and the Job has recorded success, the
	// steady state is stable: no new clone pod can re-arm the gate (a
	// Succeeded Job is terminal — it cannot spawn), the Job is kept as
	// evidence, and the sandbox runs.
	It("keeps the pinned + succeeded steady state stable: no new clone pod re-arms the gate, the Job is kept (AC2)", func() {
		ns := t53NS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := t53Reconciler()
		name := "t53c"
		Expect(k8sClient.Create(ctx, t53Loop(name, ns))).To(Succeed())
		t53Reconcile(r, ns, name)

		By("the Job records success BEFORE the cleanup deletes the pod (the fixed ordering), then the pin pass runs")
		t53ClonePodStandin(ns, name, name+"-clone-pod", false, s3BaseCommitSHA)
		job := t53CloneJob(ns, name)
		job.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		t53Reconcile(r, ns, name) // the read-back pins baseCommit (the cleanup path runs on the NEXT pass)
		Expect(t53GetLoop(ns, name).Status.BaseCommit).To(Equal(s3BaseCommitSHA))
		t53Reconcile(r, ns, name) // the cleanup path: the Job already recorded, so the delete is safe
		Expect(t53ListClonePods(ns, name)).To(BeEmpty())
		t53CloneNetpolGone(ns, name)

		By("the gate releases: the sandbox runs")
		t53Reconcile(r, ns, name)
		Expect(t53SandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning),
			"the clone is done and the pod is gone: the sandbox must run")

		By("re-reconciles do not re-create the clone Job, spawn a retry pod, or re-arm the gate")
		for i := 0; i < 3; i++ {
			t53Reconcile(r, ns, name)
			Expect(t53ListClonePods(ns, name)).To(BeEmpty(),
				"no new clone pod: the Succeeded Job is terminal and the operator does not re-create the Job after the pin")
			t53CloneJob(ns, name) // still present (evidence, GC'd with the Loop via the owner ref)
			Expect(t53SandboxMode(ns, name)).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning),
				"the gate stays open across re-reconciles (no flap)")
		}
	})
})
