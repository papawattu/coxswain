package controller

// T-134 (T-131-D1 slice 2): the Loop's Failed message names the kubelet's reason
// for the end of the agent container. A memory kill ends the runner too, so the
// claim is empty, and the message used to say only "claim is empty".

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// t134PodReader serves a sandbox pod with the given agent container status.
type t134PodReader struct {
	client.Reader
	status corev1.ContainerStatus
}

func (p t134PodReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	switch obj := obj.(type) {
	case *corev1.Pod:
		*obj = corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, UID: "t134-pod"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{p.status}},
		}
		return nil
	case *sandboxv1beta1.Sandbox:
		return apierrors.NewNotFound(sandboxv1beta1.Resource("sandbox"), key.Name)
	}
	return errors.New("t134PodReader: unexpected Get")
}

func t134Terminated(reason string, code int32, message string) *corev1.ContainerStateTerminated {
	return &corev1.ContainerStateTerminated{Reason: reason, ExitCode: code, Message: message,
		FinishedAt: metav1.NewTime(time.Now().Truncate(time.Second))}
}

func t134Ended(term *corev1.ContainerStateTerminated) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: agentContainerName, State: corev1.ContainerState{Terminated: term}}
}

func t134Events(rec *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

var _ = Describe("T-134: the Failed message names the end of the agent container", func() {
	const validClaim = `{"observedPhase":"Planning","status":"success"}`

	type claimReader = func(context.Context, *coxv1alpha1.Loop) (*PhaseClaim, error)

	// advance runs the claim step on a Planning Loop. A nil claims means the live
	// claim reader.
	advance := func(harness string, status corev1.ContainerStatus, claims claimReader) (*coxv1alpha1.Loop, []string, bool) {
		rec := record.NewFakeRecorder(16)
		r := &LoopReconciler{CNIProber: testCNIProber(), Recorder: rec, apiReader: t134PodReader{status: status}, readPhaseClaim: claims}
		loop := &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: "t134", Namespace: "t134ns", Generation: 1},
			Status:     coxv1alpha1.LoopStatus{Phase: coxv1alpha1.LoopPhasePlanning, DesiredPhase: coxv1alpha1.LoopPhasePlanning},
		}
		loop.Spec.Agent.Harness = harness
		pending, _, _ := r.advancePhaseFromClaim(context.Background(), loop)
		return loop, t134Events(rec), pending
	}

	// expectFailed checks the condition and its Event, and returns both texts.
	expectFailed := func(loop *coxv1alpha1.Loop, events []string) []string {
		GinkgoHelper()
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
		cond := sandboxFailedCond(loop)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal("SandboxFailed"))
		Expect(events).To(HaveLen(1))
		Expect(events[0]).To(HavePrefix("Warning SandboxFailed "))
		return []string{cond.Message, events[0]}
	}

	DescribeTable("a memory kill is named, with what to do",
		func(harness, claim, claimErr, flag string) {
			loop, events, _ := advance(harness, t134Ended(t134Terminated("OOMKilled", 137, claim)), nil)
			for _, text := range expectFailed(loop, events) {
				Expect(text).To(ContainSubstring("reason OOMKilled, exit 137"))
				Expect(text).To(ContainSubstring(claimErr))
				Expect(text).To(ContainSubstring(flag))
				Expect(text).To(ContainSubstring("use less memory"))
			}
		},
		Entry("reference runner, empty claim", "", "", "claim is empty", "--runner-limits memory="),
		Entry("reference runner, malformed claim", "", `{"observedPhase":`, "not a strict JSON object", "--runner-limits memory="),
		Entry("another agent", "opencode", "", "claim is empty", "--agent-harness opencode=<image>,memory="),
	)

	DescribeTable("any other end gives the kubelet's reason and exit code, and does not mention memory",
		func(reason string, code int32, want string) {
			loop, events, _ := advance("", t134Ended(t134Terminated(reason, code, "")), nil)
			for _, text := range expectFailed(loop, events) {
				Expect(text).To(ContainSubstring(want))
				Expect(text).To(ContainSubstring("claim is empty"))
				Expect(text).NotTo(ContainSubstring("memory"))
				Expect(text).NotTo(ContainSubstring("--runner-limits"))
			}
		},
		Entry("exit 0", "Completed", int32(0), "reason Completed, exit 0"),
		Entry("exit 1", "Error", int32(1), "reason Error, exit 1"),
		// 137 is SIGKILL from anyone. Only the kubelet's reason says memory.
		Entry("SIGKILL that is not a memory kill", "Error", int32(137), "reason Error, exit 137"),
		Entry("no reason recorded", "", int32(2), "(exit 2)"),
	)

	It("lets the claim decide when the container ends properly between the two pod reads", func() {
		// The first read saw only the memory kill of the earlier run. By the second
		// read, the restarted container has ended with a valid claim.
		finished := t134Ended(t134Terminated("Completed", 0, validClaim))
		finished.RestartCount = 1
		finished.LastTerminationState.Terminated = t134Terminated("OOMKilled", 137, "")
		loop, events, pending := advance("", finished, func(context.Context, *coxv1alpha1.Loop) (*PhaseClaim, error) {
			return nil, errors.New(malformedClaimText + ": claim is empty")
		})
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
		Expect(events).To(BeEmpty())
		Expect(pending).To(BeTrue(), "the next pass reads the valid claim")

		loop, events, _ = advance("", finished, nil)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "the valid claim advances the Loop")
		Expect(events).NotTo(ContainElement(ContainSubstring("SandboxFailed")))
	})

	It("says what to do when the pod itself ended as Failed (the F6 path)", func() {
		const ns, name = "t134-f6-ns", "t134-f6"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		f6PlantSandboxAndPodFn(ns, name)
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-sandbox"}, pod)).To(Succeed())
		pod.Status = corev1.PodStatus{Phase: corev1.PodFailed,
			ContainerStatuses: []corev1.ContainerStatus{t134Ended(t134Terminated("OOMKilled", 137, ""))}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		rec := record.NewFakeRecorder(16)
		r := &LoopReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient, Recorder: rec}
		loop := &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Status: coxv1alpha1.LoopStatus{Phase: coxv1alpha1.LoopPhasePlanning}}
		loop.Status.Agent = &coxv1alpha1.AgentStatus{InfraAttempts: sandboxInfraRetries,
			InfraSandboxUID: "an-earlier-sandbox", InfraEpisode: sandboxRunKey(loop)}
		f, err := r.sandboxFailure(ctx, loop)
		Expect(err).NotTo(HaveOccurred())
		Expect(f).NotTo(BeNil())
		Expect(r.applySandboxFailure(ctx, loop, f)).To(BeTrue())
		for _, text := range expectFailed(loop, t134Events(rec)) {
			Expect(text).To(ContainSubstring("reason OOMKilled, exit 137"))
			Expect(text).To(ContainSubstring("--runner-limits memory="))
		}
	})

	// The same Loop, through Reconcile and the API server: each in-progress state
	// makes no decision, then the memory kill does.
	It("records nothing while the container is Waiting or Running, then the memory kill", func() {
		ns := "t134-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		nn := types.NamespacedName{Name: "oom", Namespace: ns}
		rec := record.NewFakeRecorder(64)
		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient, Recorder: rec}
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: ns},
			Spec:       coxv1alpha1.LoopSpec{Goal: loopGoal, Workspace: testWorkspace()},
		})).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "oom-sandbox", Namespace: ns},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: agentContainerName, Image: s3StandinImage}}},
		})).To(Succeed())

		step := func(cs corev1.ContainerStatus) *coxv1alpha1.Loop {
			GinkgoHelper()
			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "oom-sandbox", Namespace: ns}, pod)).To(Succeed())
			cs.Name = agentContainerName
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{cs}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
			return loop
		}
		killed := corev1.ContainerState{Terminated: t134Terminated("OOMKilled", 137, "")}
		waiting := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
		running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
		for what, cs := range map[string]corev1.ContainerStatus{
			"Waiting, first start":        {State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}},
			"Running, first start":        {State: running},
			"Waiting after a memory kill": {State: waiting, LastTerminationState: killed, RestartCount: 1},
			"Running after a memory kill": {State: running, LastTerminationState: killed, RestartCount: 1},
		} {
			loop := step(cs)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning), what)
			Expect(sandboxFailedCond(loop)).To(BeNil(), what)
			Expect(t134Events(rec)).NotTo(ContainElement(ContainSubstring("SandboxFailed")), what)
		}

		loop := step(corev1.ContainerStatus{State: killed})
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
		Expect(sandboxFailedCond(loop).Reason).To(Equal("SandboxFailed"))
		Expect(sandboxFailedCond(loop).Message).To(ContainSubstring("reason OOMKilled, exit 137"))
		Expect(t134Events(rec)).To(ContainElement(And(HavePrefix("Warning SandboxFailed "), ContainSubstring("reason OOMKilled, exit 137"))))
	})
})
