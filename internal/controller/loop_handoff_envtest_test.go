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
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// The handoff (docs/PLAN-VOYAGES.md M2): a finished Loop's handoff is read once
// by the handoff-read Job and recorded as the agent's claim. envtest has no Job
// controller, so the specs stamp the Job's conditions and its pod.
var _ = Describe("Handoff claims", func() {
	ctx := context.Background()
	const name = "handoff"
	var ns string

	key := func(n string) types.NamespacedName { return types.NamespacedName{Namespace: ns, Name: n} }
	get := func() *coxv1alpha1.Loop {
		l := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, key(name), l)).To(Succeed())
		return l
	}
	job := func() (*batchv1.Job, error) {
		j := &batchv1.Job{}
		err := k8sClient.Get(ctx, key(name+"-handoff-1"), j)
		return j, err
	}
	deleteJob := func() {
		j, err := job()
		Expect(err).NotTo(HaveOccurred())
		background := metav1.DeletePropagationBackground
		Expect(k8sClient.Delete(ctx, j, &client.DeleteOptions{PropagationPolicy: &background})).To(Succeed())
	}
	// finished returns a reconciler and a Loop that has just reached phase; the
	// handoff step has not seen it yet.
	finished := func(phase coxv1alpha1.LoopPhase, available bool) (*LoopReconciler, *record.FakeRecorder) {
		rec := record.NewFakeRecorder(64)
		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(),
			apiReader: k8sClient, Recorder: rec}
		s5aEnsureSandbox(ns, name)
		Expect(k8sClient.Create(ctx, s6Loop(name, ns, inClusterRepoURL))).To(Succeed())
		s6Reconcile(r, ns, name) // creates the workspace PVC
		l := get()
		l.Status.BaseCommit = s5aBaseCommit
		l.Status.Phase, l.Status.DesiredPhase = phase, phase
		l.Status.Progress = &coxv1alpha1.ProgressStatus{Phase: coxv1alpha1.LoopPhaseImplementing, HandoffAvailable: available}
		Expect(k8sClient.Status().Update(ctx, l)).To(Succeed())
		return r, rec
	}
	stamp := func(cond batchv1.JobConditionType) {
		j, err := job()
		Expect(err).NotTo(HaveOccurred())
		now := metav1.Now()
		j.Status.StartTime = &now
		pre := batchv1.JobFailureTarget
		if cond == batchv1.JobComplete {
			pre = batchv1.JobSuccessCriteriaMet
			j.Status.CompletionTime = &now
			j.Status.Succeeded = 1
		}
		for _, t := range []batchv1.JobConditionType{pre, cond} {
			j.Status.Conditions = append(j.Status.Conditions, batchv1.JobCondition{Type: t, Status: corev1.ConditionTrue,
				Reason: "Stamped", LastTransitionTime: now, LastProbeTime: now})
		}
		Expect(k8sClient.Status().Update(ctx, j)).To(Succeed())
	}
	finish := func(cond batchv1.JobConditionType, message string) {
		j, err := job()
		Expect(err).NotTo(HaveOccurred())
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: j.Name + "-pod", Namespace: ns, Labels: handoffJobLabels(name),
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: j.Name, UID: j.UID}}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: handoffContainer, Image: "x"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: handoffContainer,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message}}}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		stamp(cond)
	}
	events := func(rec *record.FakeRecorder, reason string) int {
		n := 0
		for {
			select {
			case e := <-rec.Events:
				if strings.Contains(e, reason) {
					n++
				}
			default:
				return n
			}
		}
	}

	BeforeEach(func() {
		ns = "handoff-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})
	})

	DescribeTable("records a finished Loop's claims and changes nothing else",
		func(phase coxv1alpha1.LoopPhase) {
			r, _ := finished(phase, true)
			res := p5bMemoryWriterReconcile(r, ns, name)

			By("deciding nothing while the Job has no condition")
			Expect(res.RequeueAfter).To(BeNumerically(">", 0))
			for range 2 {
				l := get()
				Expect(handoffCondition(l).Status).To(Equal(metav1.ConditionUnknown))
				Expect(handoffCondition(l).Reason).To(Equal(handoffReadingReason))
				Expect(l.Status.Handoff).To(BeNil())
				Expect(terminalQuiescent(l)).To(BeFalse(), "the Loop must stay on the timer until the handoff is read")
				s6Reconcile(r, ns, name)
			}

			finish(batchv1.JobComplete, `{"status":"ok","claims":{"notDone":["the docs"],"issues":["a flaky test"],`+
				`"commands":[{"command":"go test ./...","exitCode":1}],"commandsRun":12,"withheld":2,"truncated":true}}`)
			s6Reconcile(r, ns, name)

			l := get()
			Expect(l.Status.Handoff).To(Equal(&coxv1alpha1.HandoffStatus{
				NotDone: []string{"the docs"}, Issues: []string{"a flaky test"},
				Commands:    []coxv1alpha1.HandoffCommand{{Command: "go test ./...", ExitCode: 1}},
				CommandsRun: 12, Withheld: 2, Truncated: true,
			}))
			Expect(handoffCondition(l).Status).To(Equal(metav1.ConditionTrue))
			Expect(handoffCondition(l).Message).To(And(ContainSubstring("not verified"), ContainSubstring("2 entry(s) withheld")))
			Expect(l.Status.Phase).To(Equal(phase), "an agent's claim of unfinished work never changes the phase")
		},
		Entry("Succeeded", coxv1alpha1.LoopPhaseSucceeded),
		Entry("Failed", coxv1alpha1.LoopPhaseFailed),
	)

	// held returns a Loop that passed verify and waits for its delivery.
	held := func(available bool) *LoopReconciler {
		r, _ := finished(coxv1alpha1.LoopPhaseVerifying, available)
		l := get()
		l.Status.CurrentVerify = &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: s6HeadCommit}
		setCondition(l, string(coxv1alpha1.LoopPhaseVerifying), metav1.ConditionTrue,
			coxv1alpha1.ReasonVerifyingDelivering, "held for delivery")
		Expect(k8sClient.Status().Update(ctx, l)).To(Succeed())
		return r
	}
	delivering := func() bool {
		err := k8sClient.Get(ctx, key(deliverJobName(name)), &batchv1.Job{})
		Expect(client.IgnoreNotFound(err)).To(Succeed())
		return err == nil
	}
	description := func() string {
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, key(deliverDescriptionConfigName(name)), cm)).To(Succeed())
		return cm.Data[deliverDescriptionDataKey]
	}

	It("holds the delivery until the claims are in the PR description", func() {
		r := held(true)
		for range 2 {
			res := p5bMemoryWriterReconcile(r, ns, name)
			Expect(res.RequeueAfter).To(BeNumerically(">", 0))
			_, err := job()
			Expect(err).NotTo(HaveOccurred())
			Expect(delivering()).To(BeFalse(), "a PR's description is set once, so the deliver Job must wait")
			c := meta.FindStatusCondition(get().Status.Conditions, coxv1alpha1.DeliveredCondition)
			Expect(c.Message).To(Equal(deliverHandoffHoldMessage))
		}
		finish(batchv1.JobComplete, `{"status":"ok","claims":{"notDone":["the wiki page"]}}`)
		s6Reconcile(r, ns, name)
		Expect(delivering()).To(BeTrue())
		Expect(description()).To(ContainSubstring("not done: the wiki page"))
		Expect(loopHoldingForDelivery(get())).To(BeTrue(), "the claim does not end or fail the delivery")
	})

	It("delivers without the claims when they are not read in time", func() {
		r := held(true)
		s6Reconcile(r, ns, name)
		Expect(delivering()).To(BeFalse())
		l := get()
		handoffCondition(l).LastTransitionTime = metav1.NewTime(time.Now().Add(-handoffDeliveryWait))
		Expect(k8sClient.Status().Update(ctx, l)).To(Succeed())
		s6Reconcile(r, ns, name)
		Expect(delivering()).To(BeTrue(), "the wait is bounded")
		Expect(description()).To(ContainSubstring("not read in time"))
	})

	It("does not hold the delivery when there is no handoff", func() {
		r := held(false)
		s6Reconcile(r, ns, name)
		Expect(delivering()).To(BeTrue())
		Expect(description()).To(ContainSubstring("No handoff was recorded (Missing)"))
	})

	It("creates no Job while the Loop is still running", func() {
		r, _ := finished(coxv1alpha1.LoopPhaseImplementing, true)
		s6Reconcile(r, ns, name)
		Expect(handoffCondition(get())).To(BeNil())
		_, err := job()
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("surfaces a missing handoff without a Job", func() {
		r, rec := finished(coxv1alpha1.LoopPhaseSucceeded, false)
		s6Reconcile(r, ns, name)
		s6Reconcile(r, ns, name)
		c := handoffCondition(get())
		Expect(c).NotTo(BeNil(), "a missing handoff must be surfaced")
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(handoffMissingReason))
		_, err := job()
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(events(rec, eventHandoffMissing)).To(Equal(1), "one Event, on the transition")
	})

	DescribeTable("surfaces a handoff it cannot use, once",
		func(cond batchv1.JobConditionType, message, reason, text, event string) {
			r, rec := finished(coxv1alpha1.LoopPhaseSucceeded, true)
			s6Reconcile(r, ns, name)
			finish(cond, message)
			s6Reconcile(r, ns, name)
			s6Reconcile(r, ns, name)
			l := get()
			Expect(handoffCondition(l).Status).To(Equal(metav1.ConditionFalse))
			Expect(handoffCondition(l).Reason).To(Equal(reason))
			Expect(handoffCondition(l).Message).To(ContainSubstring(text))
			Expect(l.Status.Handoff).To(BeNil())
			Expect(l.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseSucceeded))
			Expect(events(rec, event)).To(Equal(1))
		},
		Entry("the file is gone", batchv1.JobComplete, `{"status":"missing"}`,
			handoffMissingReason, "not on the workspace", eventHandoffMissing),
		Entry("the file was refused", batchv1.JobComplete, `{"status":"unreadable","reason":"handoff.json is too odd"}`,
			handoffUnavailableReason, "too odd", eventHandoffUnavailable),
		Entry("a malformed report", batchv1.JobComplete, `{"status":"ok","cla`,
			handoffUnavailableReason, "not valid JSON", eventHandoffUnavailable),
		Entry("a failed Job, whatever its pod says", batchv1.JobFailed, `{"status":"ok","claims":{"notDone":["x"]}}`,
			handoffUnavailableReason, "Job failed", eventHandoffUnavailable),
	)

	It("records Unavailable when the finished Job's pod is gone", func() {
		r, _ := finished(coxv1alpha1.LoopPhaseSucceeded, true)
		s6Reconcile(r, ns, name)
		stamp(batchv1.JobComplete)
		s6Reconcile(r, ns, name)
		Expect(handoffCondition(get()).Message).To(ContainSubstring("pod is gone"))
	})

	It("does not read the Job again once the outcome is recorded", func() {
		r, _ := finished(coxv1alpha1.LoopPhaseSucceeded, true)
		s6Reconcile(r, ns, name)
		finish(batchv1.JobComplete, `{"status":"ok","claims":{}}`)
		s6Reconcile(r, ns, name)
		deleteJob() // the Job's TTL
		s6Reconcile(r, ns, name)
		_, err := job()
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the Job must not be created again")
		Expect(handoffCondition(get()).Reason).To(Equal(handoffRecordedReason))
	})

	It("leaves a Loop that finished under an older operator alone", func() {
		r, _ := finished(coxv1alpha1.LoopPhaseSucceeded, true)
		l := get()
		setCondition(l, memoryWriterConditionType, metav1.ConditionTrue, memoryWriteSkippedReason, "recorded earlier")
		Expect(k8sClient.Status().Update(ctx, l)).To(Succeed())
		s6Reconcile(r, ns, name)
		Expect(handoffCondition(get())).To(BeNil())
		_, err := job()
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("does not stop the steps after it when the Job cannot be created", func() {
		r, _ := finished(coxv1alpha1.LoopPhaseSucceeded, true)
		r.Client = &failHandoffJobClient{Client: k8sClient, err: errors.New("injected: try again")}
		res := p5bMemoryWriterReconcile(r, ns, name)
		Expect(res.RequeueAfter).To(BeNumerically(">", 0), "a transient error is retried")
		Expect(handoffReading(get())).To(BeTrue())
		Expect(memoryOutcomeRecorded(get())).To(BeTrue(), "the step after the handoff ran")

		r.Client = &failHandoffJobClient{Client: k8sClient,
			err: apierrors.NewForbidden(batchv1.Resource("jobs"), "x", errors.New("quota"))}
		s6Reconcile(r, ns, name)
		Expect(handoffCondition(get()).Reason).To(Equal(handoffUnavailableReason), "a refusal is final")
	})

	It("denies the pod all traffic, and restores a widened policy before it creates the Job", func() {
		r, _ := finished(coxv1alpha1.LoopPhaseSucceeded, true)
		s6Reconcile(r, ns, name)
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, key(name+"-handoff-netpol"), np)).To(Succeed())
		Expect(np.Spec.PolicyTypes).To(ConsistOf(networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress))
		Expect(np.Spec.Egress).To(BeEmpty())
		Expect(np.Spec.Ingress).To(BeEmpty())

		np.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{}} // allows everything
		Expect(k8sClient.Update(ctx, np)).To(Succeed())
		deleteJob()
		s6Reconcile(r, ns, name)
		Expect(k8sClient.Get(ctx, key(name+"-handoff-netpol"), np)).To(Succeed())
		Expect(np.Spec.Egress).To(BeEmpty())
		_, err := job()
		Expect(err).NotTo(HaveOccurred())
	})

	It("forgets the claims on a rollback", func() {
		l := &coxv1alpha1.Loop{}
		l.Status.Handoff = &coxv1alpha1.HandoffStatus{NotDone: []string{"x"}}
		setCondition(l, coxv1alpha1.HandoffRecordedCondition, metav1.ConditionTrue, handoffRecordedReason, "x")
		resetAfterRollback(l, 1, s6HeadCommit)
		Expect(l.Status.Handoff).To(BeNil())
		Expect(handoffCondition(l)).To(BeNil())
	})
})

// failHandoffJobClient fails the creation of the handoff-read Job.
type failHandoffJobClient struct {
	client.Client
	err error
}

func (c *failHandoffJobClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if j, ok := obj.(*batchv1.Job); ok && j.Labels[handoffForLabel] != "" {
		return c.err
	}
	return c.Client.Create(ctx, obj, opts...)
}
