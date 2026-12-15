// T-90 (Verify Job: surface dying check's stderr tail; size
// activeDeadlineSeconds for cold build+test): envtest specs.
//
//   - the operator's configured activeDeadlineSeconds is stamped on the
//     verify Job's spec (the --verify-deadline-seconds value reaches the
//     pod; the default is the shipped VerifyJobActiveDeadlineDefault),
//   - when the deadline kills the Job mid-check, the final
//     Failed:VerifyInfraFailed condition AND Event record the dying
//     check's name and its stderr tail (AC1: the cause survives pod
//     deletion — T-89: five hermes cases died with no surviving record),
//   - a pod log that cannot be read degrades the tail to "not available"
//     (best effort; the read never blocks the decision).
package controller

import (
	"context"
	stderrors "errors"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("T-90 verify deadline sizing + dying check tail", func() {
	ctx := context.Background()

	// t90Ns is a fresh namespace per spec.
	t90Ns := func(prefix string) string {
		ns := prefix + "-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		return ns
	}

	// t90GetJob returns the named Job (nil when it was deleted by the
	// operator's infra-retry).
	t90GetJob := func(ns, jobName string) *batchv1.Job {
		job := &batchv1.Job{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: ns}, job); err != nil {
			if errors.IsNotFound(err) {
				return nil
			}
			Fail("get verify job: " + err.Error())
		}
		return job
	}

	// t90PlantPod plants a stand-in verify Job pod for jobName with the
	// given init statuses, owned by the Job (the i65PlantPod idiom:
	// delete-then-create so a re-plant on a fresh Job's UID is clean).
	t90PlantPod := func(ns, name, jobName string, job *batchv1.Job, inits []corev1.ContainerStatus) {
		nn := types.NamespacedName{Name: name + "-verify-pod", Namespace: ns}
		existing := &corev1.Pod{}
		if !errors.IsNotFound(k8sClient.Get(ctx, nn, existing)) {
			Expect(k8sClient.Delete(ctx, existing)).To(Succeed())
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name + "-verify-pod",
				Namespace: ns,
				Labels:    map[string]string{s5aJobNameLabel: jobName, verifyForLabel: name},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: batchv1.SchemeGroupVersion.String(),
					Kind:       "Job",
					Name:       jobName,
					UID:        job.UID,
				}},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: verifyNoopContainer, Image: verifyBusybox}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.InitContainerStatuses = inits
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	// t90PlantTerminatingPod plants a verify Job pod for jobName with the
	// given init statuses, owned by the Job, then makes it TERMINATING (a
	// finalizer + delete sets deletionTimestamp and keeps the pod readable).
	// This models the deadline-kill race the kind run exposed: the batch
	// controller deletes the Job's pod, readVerifyJobPod skips it (I65), so
	// the dying check must come from readVerifyDyingPod. A unique podName per
	// attempt avoids the delete-then-create collision (the finalizer keeps a
	// same-named pod from being re-created).
	t90PlantTerminatingPod := func(ns, loopName, podName, jobName string, job *batchv1.Job, inits []corev1.ContainerStatus) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      podName,
				Namespace: ns,
				Labels:    map[string]string{s5aJobNameLabel: jobName, verifyForLabel: loopName},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: batchv1.SchemeGroupVersion.String(),
					Kind:       "Job",
					Name:       jobName,
					UID:        job.UID,
				}},
				Finalizers: []string{"t90.test/keep-terminating"},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: verifyNoopContainer, Image: verifyBusybox}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.InitContainerStatuses = inits
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		// Delete with the finalizer in place: the pod stays, terminating.
		Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: podName, Namespace: ns}, pod)).To(Succeed())
		Expect(pod.DeletionTimestamp).NotTo(BeNil(), "the pod is terminating (the deadline-kill shape)")
	}

	// t90JobDeadlineNS marks the named Job Failed with the deadline reason
	// (the Job-level evidence the operator reads for a deadline kill;
	// envtest has no batch Job controller). K8s 1.34+ requires the paired
	// FailureTarget condition.
	t90JobDeadlineNS := func(ns, jobName string) {
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: ns}, job)).To(Succeed())
		if job.Status.StartTime == nil {
			now := metav1.Now()
			job.Status.StartTime = &now
		}
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue,
				Reason: batchv1.JobReasonDeadlineExceeded, LastProbeTime: metav1.Now()},
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
				Reason: batchv1.JobReasonDeadlineExceeded, Message: "deadline exceeded",
				LastProbeTime: metav1.Now()},
		}
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
	}

	// t90DrainEvents drains the FakeRecorder's channel.
	t90DrainEvents := func(recorder *record.FakeRecorder) []string {
		out := []string{}
		for {
			select {
			case e := <-recorder.Events:
				out = append(out, e)
			default:
				return out
			}
		}
	}

	// t90Condition returns the Loop's Failed condition (absent = nil).
	t90Condition := func(loop *coxv1alpha1.Loop) *metav1.Condition {
		for i := range loop.Status.Conditions {
			c := &loop.Status.Conditions[i]
			if c.Type == string(coxv1alpha1.LoopPhaseFailed) {
				return c
			}
		}
		return nil
	}

	// t90DeadlineInits is the T-89 shape: every trusted init succeeded and
	// the deadline killed the Job while check-0 was still running.
	t90DeadlineInits := []corev1.ContainerStatus{
		{Name: s5aCloneBase, State: t90Term(0)},
		{Name: s5aImportAgent, State: t90Term(0)},
		{Name: verifyTamperInit, State: t90Term(0)},
		{Name: verifyArtifactInit, State: t90Term(0)},
		{Name: "check-0", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
	}

	It("stamps the configured activeDeadlineSeconds on the verify Job spec (AC2: the --verify-deadline-seconds value reaches the pod)", func() {
		ns := t90Ns("t90-spec")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t90spec"
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       s5aLoopSpec(),
		})).To(Succeed())

		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(),
			apiReader: k8sClient, VerifyDeadlineSeconds: 1234}
		s5aDriveToVerifyingWithReconciler(r, ns, name)
		job := t90GetJob(ns, verifyJobName(&coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: name}}))
		Expect(job).NotTo(BeNil(), "the verify Job exists after the drive")
		Expect(job.Spec.ActiveDeadlineSeconds).NotTo(BeNil())
		Expect(*job.Spec.ActiveDeadlineSeconds).To(Equal(int64(1234)),
			"the operator's configured deadline is stamped on the Job spec, not the build's constant")
	})

	It("stamps the shipped default on the verify Job spec when no deadline is configured (AC2: the default is 1800s, sized for a cold build+test)", func() {
		ns := t90Ns("t90-def")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t90def"
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       s5aLoopSpec(),
		})).To(Succeed())

		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(),
			apiReader: k8sClient}
		s5aDriveToVerifyingWithReconciler(r, ns, name)
		job := t90GetJob(ns, verifyJobName(&coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: name}}))
		Expect(job).NotTo(BeNil())
		Expect(job.Spec.ActiveDeadlineSeconds).NotTo(BeNil())
		Expect(*job.Spec.ActiveDeadlineSeconds).To(Equal(VerifyJobActiveDeadlineDefault),
			"the default reconciler stamps the shipped default (1800s; the old 900s was tight — T-89)")
	})

	It("records the dying check's name and stderr tail on the final Failed condition and Event (AC1: the cause survives pod deletion)", func() {
		ns := t90Ns("t90-tail")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t90tail"
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       s5aLoopSpec(),
		})).To(Succeed())

		recorder := record.NewFakeRecorder(64)
		seenContainer := ""
		r := &LoopReconciler{
			CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(),
			apiReader: k8sClient, Recorder: recorder,
			VerifyPodLogTail: func(_ context.Context, _ *corev1.Pod, c string) (string, error) {
				seenContainer = c
				return "go test ./pkg/loop\n--- FAIL: TestVerify (0.00s)\nt90-envtest-tail-marker\n", nil
			},
		}
		s5aDriveToVerifyingWithReconciler(r, ns, name)
		jobName := verifyJobName(&coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: name}})
		job := t90GetJob(ns, jobName)
		Expect(job).NotTo(BeNil(), "the verify Job exists after the drive")

		// The deadline kills the Job mid-check (the T-89 shape) on all three
		// attempts (1 original + 2 recreations): the final failure writes the
		// condition.
		var final *coxv1alpha1.Loop
		for attempt := 1; attempt <= 3; attempt++ {
			if attempt > 1 {
				// A reconcile recreates the fresh Job (the previous retry's
				// delete + recreate).
				s5aReconcile(r, ns, name)
			}
			job = t90GetJob(ns, jobName)
			Expect(job).NotTo(BeNil(), "attempt %d: the verify Job exists", attempt)
			t90PlantPod(ns, name, jobName, job, t90DeadlineInits)
			t90JobDeadlineNS(ns, jobName)

			final = s5aReconcile(r, ns, name)
			if attempt < 3 {
				Expect(final.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying),
					"attempt %d: a within-bound deadline kill is a retry, not a terminal failure", attempt)
				Expect(final.Status.Verify).NotTo(BeNil())
				Expect(final.Status.Verify.InfraAttempts).To(Equal(int32(attempt)),
					"attempt %d is counted", attempt)
				Expect(t90GetJob(ns, jobName)).To(BeNil(),
					"attempt %d: the deadline-killed Job is deleted for a fresh recreate", attempt)
			}
		}

		Expect(final.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed),
			"the exhausted retries fail the Loop with the distinct VerifyInfraFailed reason")
		cond := t90Condition(final)
		Expect(cond).NotTo(BeNil(), "the Failed condition exists")
		Expect(cond.Reason).To(Equal(verifyInfraFailedReason))
		Expect(cond.Message).To(ContainSubstring("check-0"),
			"AC1: the dying check is named, so the operator knows WHICH check was running")
		Expect(cond.Message).To(ContainSubstring("t90-envtest-tail-marker"),
			"AC1: the dying check's stderr tail is recorded in status")
		Expect(cond.Message).To(ContainSubstring("activeDeadlineSeconds"),
			"the deadline is named (the F53 clause: the operator knows a check hung)")
		Expect(seenContainer).To(Equal("check-0"),
			"the log read targets the dying check's own container")
		events := t90DrainEvents(recorder)
		Expect(events).To(ContainElement(ContainSubstring(verifyInfraFinalEventReason)))
		Expect(events).To(ContainElement(ContainSubstring("t90-envtest-tail-marker")),
			"the final Event carries the tail too (Events outlive the pod as well)")
	})

	It("says the tail is not available when the pod log cannot be read (AC1: best effort, the read never blocks the decision)", func() {
		ns := t90Ns("t90-gone")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t90gone"
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       s5aLoopSpec(),
		})).To(Succeed())

		recorder := record.NewFakeRecorder(64)
		r := &LoopReconciler{
			CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(),
			apiReader: k8sClient, Recorder: recorder,
			VerifyPodLogTail: func(context.Context, *corev1.Pod, string) (string, error) {
				return "", stderrors.New("pods \"x\" not found") // the pod is gone (the read raced the Job deletion)
			},
		}
		s5aDriveToVerifyingWithReconciler(r, ns, name)
		jobName := verifyJobName(&coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: name}})
		job := t90GetJob(ns, jobName)
		Expect(job).NotTo(BeNil())

		var final *coxv1alpha1.Loop
		for attempt := 1; attempt <= 3; attempt++ {
			if attempt > 1 {
				s5aReconcile(r, ns, name)
			}
			job = t90GetJob(ns, jobName)
			Expect(job).NotTo(BeNil())
			t90PlantPod(ns, name, jobName, job, t90DeadlineInits)
			t90JobDeadlineNS(ns, jobName)
			final = s5aReconcile(r, ns, name)
		}

		Expect(final.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed),
			"a failed log read must not block the decision (the Loop still fails, cleanly)")
		cond := t90Condition(final)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Message).To(ContainSubstring("check-0"),
			"the dying check is still named (the pod's STATUS is readable even when its log is not)")
		Expect(cond.Message).To(ContainSubstring("not available"),
			"the unreadable tail is reported as not available, not silently dropped")
	})

	It("records the dying check from the TERMINATING pod when the live read skips it (AC1: the deadline kill deletes the Job's pod — the race the kind run exposed)", func() {
		ns := t90Ns("t90-term")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t90term"
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       s5aLoopSpec(),
		})).To(Succeed())

		recorder := record.NewFakeRecorder(64)
		r := &LoopReconciler{
			CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(),
			apiReader: k8sClient, Recorder: recorder,
			VerifyPodLogTail: func(_ context.Context, _ *corev1.Pod, c string) (string, error) {
				return "t90-terminating-tail-marker\n", nil
			},
		}
		s5aDriveToVerifyingWithReconciler(r, ns, name)
		jobName := verifyJobName(&coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: name}})
		job := t90GetJob(ns, jobName)
		Expect(job).NotTo(BeNil(), "the verify Job exists after the drive")

		var final *coxv1alpha1.Loop
		for attempt := 1; attempt <= 3; attempt++ {
			if attempt > 1 {
				// A reconcile recreates the fresh Job (a NEW Job, fresh UID).
				s5aReconcile(r, ns, name)
			}
			job = t90GetJob(ns, jobName)
			Expect(job).NotTo(BeNil(), "attempt %d: the verify Job exists", attempt)
			// Plant a TERMINATING pod owned by the current Job's UID (the
			// deadline-kill shape: readVerifyJobPod skips it, so the dying
			// check must come from readVerifyDyingPod).
			t90PlantTerminatingPod(ns, name, fmt.Sprintf("%s-verify-pod-a%d", name, attempt), jobName, job, t90DeadlineInits)
			t90JobDeadlineNS(ns, jobName)

			final = s5aReconcile(r, ns, name)
			if attempt < 3 {
				Expect(final.Status.Verify).NotTo(BeNil())
				Expect(final.Status.Verify.InfraAttempts).To(Equal(int32(attempt)),
					"attempt %d is counted (a within-bound deadline kill is a retry)", attempt)
			}
		}

		Expect(final.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed),
			"the exhausted retries fail the Loop with the distinct VerifyInfraFailed reason")
		cond := t90Condition(final)
		Expect(cond).NotTo(BeNil(), "the Failed condition exists")
		Expect(cond.Reason).To(Equal(verifyInfraFailedReason))
		Expect(cond.Message).To(ContainSubstring("check-0"),
			"AC1: the dying check is named even though the live read skipped the terminating pod (readVerifyDyingPod found it)")
		Expect(cond.Message).To(ContainSubstring("t90-terminating-tail-marker"),
			"the tail is read from the terminating pod (best effort)")
		Expect(cond.Message).To(ContainSubstring("activeDeadlineSeconds"),
			"the deadline is named (the F53 clause)")
		_ = recorder // the Event carries the same message; the condition is the durable record
	})

	It("records the dying check from the DURATION status record when the pod is already deleted (AC1: the kind race — the deadline kill's GC beat the operator's read, so no live or terminating pod exists)", func() {
		ns := t90Ns("t90-dur")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t90dur"
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       s5aLoopSpec(),
		})).To(Succeed())

		recorder := record.NewFakeRecorder(64)
		r := &LoopReconciler{
			CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(),
			apiReader: k8sClient, Recorder: recorder,
			VerifyPodLogTail: func(_ context.Context, _ *corev1.Pod, c string) (string, error) {
				return "t90-durable-tail-marker\n", nil
			},
		}
		s5aDriveToVerifyingWithReconciler(r, ns, name)
		jobName := verifyJobName(&coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: name}})
		job := t90GetJob(ns, jobName)
		Expect(job).NotTo(BeNil(), "the verify Job exists after the drive")

		// Attempt 1: plant a LIVE pod (check-0 running) and reconcile while it
		// is alive — the still-running (requeue) path durably records the
		// running check (recordDyingCheck). Then the deadline kill: the pod is
		// DELETED (fully gone, no terminating pod) and the Job goes
		// DeadlineExceeded — the kind race where the GC beat the operator's
		// read, so the decision must use the durable record.
		t90PlantPod(ns, name, jobName, job, t90DeadlineInits)
		live := s5aReconcile(r, ns, name)
		Expect(live.Status.Verify).NotTo(BeNil())
		Expect(live.Status.Verify.DyingCheck).To(Equal("check-0"),
			"the running check is durably recorded in status while the pod is alive")
		Expect(live.Status.Verify.DyingCheckTail).To(ContainSubstring("t90-durable-tail-marker"),
			"the running check's tail is durably recorded too")
		// The deadline kill removes the pod BEFORE the operator's decision read.
		podNN := types.NamespacedName{Name: name + "-verify-pod", Namespace: ns}
		p := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podNN, p)).To(Succeed())
		Expect(k8sClient.Delete(ctx, p)).To(Succeed())
		t90JobDeadlineNS(ns, jobName)

		var final *coxv1alpha1.Loop
		final = s5aReconcile(r, ns, name)
		for attempt := 2; attempt <= 3; attempt++ {
			// A reconcile recreates the fresh Job (a NEW Job, fresh UID); it has
			// no pod (the kill deleted it), so the durable record carries the
			// cause on every attempt.
			s5aReconcile(r, ns, name)
			job = t90GetJob(ns, jobName)
			Expect(job).NotTo(BeNil(), "attempt %d: the verify Job exists", attempt)
			t90JobDeadlineNS(ns, jobName)
			final = s5aReconcile(r, ns, name)
			if attempt < 3 {
				Expect(final.Status.Verify).NotTo(BeNil())
				Expect(final.Status.Verify.InfraAttempts).To(Equal(int32(attempt)),
					"attempt %d is counted", attempt)
			}
		}

		Expect(final.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed),
			"the exhausted retries fail the Loop with the distinct VerifyInfraFailed reason")
		cond := t90Condition(final)
		Expect(cond).NotTo(BeNil(), "the Failed condition exists")
		Expect(cond.Reason).To(Equal(verifyInfraFailedReason))
		Expect(cond.Message).To(ContainSubstring("check-0"),
			"AC1: the dying check is named from the DURATION record — the pod was already deleted, so the live and terminating reads found nothing")
		Expect(cond.Message).To(ContainSubstring("t90-durable-tail-marker"),
			"AC1: the tail survives pod deletion via the durable record")
		Expect(cond.Message).To(ContainSubstring("activeDeadlineSeconds"),
			"the deadline is named (the F53 clause)")
		_ = recorder // the Event carries the same message; the condition is the durable record
	})
})
