package controller

// T-111: the runner's step-budget exhaustion gets a distinct condition
// reason. When a phase run reaches the COX_MAX_STEPS cap without a final
// answer the runner exits blocked with the one-line reason "maxSteps
// reached without a final answer" (runner/runner.go:764, documented at
// runner/cmd/main.go:35); the operator's bounded phase-block hold then
// counts the terminations exactly like any blocked episode, but the
// surfaces carry the distinct StepBudgetExhausted reason (the PhaseBlocked
// hold condition below the bound, the terminal Failed condition at the
// bound, and the terminal Warning Event) so a consumer reading
// status.conditions[].reason can tell "raise spec.loop.maxSteps or shrink
// the goal" from "fix the workspace" (the I47 commit-cap case, which keeps
// PhaseBlocked / PhaseBlockFailed — the control spec). The runner's
// one-line reason stays in the message either way.
//
// The specs drive the live reader the same way the phase-block specs do
// (loop_phase_block_envtest_test.go): the stand-in sandbox pod carries the
// strict claim JSON in the agent container's termination message, and the
// reconciler's clock is injected. The helpers mirror that file's
// Describe-local closures (the established pattern: each Describe is
// self-contained).

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var _ = Describe("T-111: step-budget exhaustion gets the distinct StepBudgetExhausted reason", func() {
	ctx := context.Background()

	// t111StepBudgetReason is the runner's one-line blockedReason for a run
	// that reaches its model-round budget (COX_MAX_STEPS) without a final
	// answer (runner/runner.go:764, documented at runner/cmd/main.go:35).
	// The operator matches it to map the episode to the distinct reason;
	// the specs assert the message still carries it (the offender stays
	// visible).
	const t111StepBudgetReason = "maxSteps reached without a final answer"

	// t111CommitRefusal is the runner's blockedReason for the I47
	// commit-cap refusal (the control case: a NON-step-budget blocked
	// episode that keeps the general PhaseBlocked / PhaseBlockFailed
	// reasons).
	const t111CommitRefusal = "commit failed: new file round.test is 4365592 bytes (cap 1048576); build artifacts must be gitignored (add a .gitignore entry) or removed before re-running"

	const t111StepBudgetClaim = `{"observedPhase":"Implementing","status":"blocked","blockedReason":"` + t111StepBudgetReason + `"}`
	const t111CommitClaim = `{"observedPhase":"Implementing","status":"blocked","blockedReason":"` + t111CommitRefusal + `"}`

	// t111Reconciler builds the reconciler the specs use: the live reader
	// (apiReader = the plain client — a real, non-cached Get), the
	// FakeRecorder (the specs assert the distinct Events), and an injected
	// clock (the specs advance it to prove that time alone never counts).
	t111Reconciler := func(recorder *record.FakeRecorder, clock *time.Time) *LoopReconciler {
		return &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			apiReader: k8sClient,
			Recorder:  recorder,
			now:       func() metav1.Time { return metav1.NewTime(*clock) },
		}
	}

	// createStandinPod creates the stand-in sandbox pod (envtest has no
	// agent-sandbox controller to run the real one) with no status yet.
	createStandinPod := func(ns, name string) {
		_ = k8sClient.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-sandbox", Namespace: ns},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: agentContainerName, Image: s3StandinImage}}},
		})
	}

	// writeAgentTerminationAt sets (or replaces) the sandbox pod's status
	// with a TERMINATED agent container carrying message. `at` is the
	// termination's FinishedAt — with the pod UID and the agent container
	// name, the identity key the count keys on. `rc` sets the pod's
	// RestartCount, which is deliberately NOT part of the key.
	writeAgentTerminationAt := func(ns, name, message string, at time.Time, rc int32) {
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, pod)).To(Succeed())
		terminated := int32(0)
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: agentContainerName, RestartCount: rc, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: terminated, Message: message, FinishedAt: metav1.NewTime(at),
			}}},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	// writeAgentRunningWithLTS sets the sandbox pod's status so the agent
	// container is RUNNING (restart count rc) and the step-budget blocked
	// claim sits in its LastTerminationState (FinishedAt `at`) — exactly
	// the shape the kubelet leaves between a blocked run and the restarted
	// agent's new run: the live reader's fallback re-reads the SAME claim.
	writeAgentRunningWithLTS := func(ns, name string, at time.Time, rc int32) {
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, pod)).To(Succeed())
		terminated := int32(0)
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: agentContainerName, RestartCount: rc,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode: terminated, Message: t111StepBudgetClaim, FinishedAt: metav1.NewTime(at)}},
			},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	// ensureSandboxObject creates the sandbox object if it does not exist
	// (the operator's annotation-based recycle deletes it on a phase
	// advance). The bare object can be rejected by CRD validation (the
	// operator's ensureSandbox recreates the full one on the next
	// reconcile), so the error is ignored — exactly the S4 reader specs'
	// pattern.
	ensureSandboxObject := func(ns, name string) {
		sb := &sandboxv1beta1.Sandbox{}
		if apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, sb)) {
			_ = k8sClient.Create(ctx, &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-sandbox", Namespace: ns},
			})
		}
	}

	// t111Prime drives a fresh Loop from Pending to Implementing via the
	// live reader and returns the reconciler, its recorder, the
	// NamespacedName, the clock pointer and a cleanup the spec defers.
	t111Prime := func() (*LoopReconciler, *record.FakeRecorder, types.NamespacedName, *time.Time, func()) {
		ns := "t111-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())

		recorder := record.NewFakeRecorder(64)
		clock := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		r := t111Reconciler(recorder, &clock)
		name := "t111loop"
		nn := types.NamespacedName{Name: name, Namespace: ns}
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       coxv1alpha1.LoopSpec{Goal: loopGoal, Workspace: testWorkspace()},
		})).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		// The completed-Planning claim advances Planning -> Implementing
		// (the recycle deletes the stand-in pod; recreate it for the
		// Implementing run).
		ensureSandboxObject(ns, name)
		createStandinPod(ns, name)
		writeAgentTerminationAt(ns, name, `{"observedPhase":"Planning","status":"success","blockedReason":""}`, time.Time{}, 0)
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		ensureSandboxObject(ns, name)
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"the prime must advance to Implementing (the specs test the Implementing claim)")
		cleanup := func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}
		return r, recorder, nn, &clock, cleanup
	}

	// reconcileOnce runs the operator's Reconcile (no fake clock; the spec
	// controls time via the injected clock).
	reconcileOnce := func(r *LoopReconciler, nn types.NamespacedName) *coxv1alpha1.Loop {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		return loop
	}

	It("surfaces the hold and fails the Loop terminally at the bound with reason StepBudgetExhausted (the runner's reason in the message, the Warning Events fired)", func() {
		r, recorder, nn, clock, cleanup := t111Prime()
		defer cleanup()

		at1 := time.Date(2026, 12, 18, 12, 1, 0, 0, time.UTC)
		at2 := time.Date(2026, 12, 18, 12, 2, 0, 0, time.UTC)
		at3 := time.Date(2026, 12, 18, 12, 3, 0, 0, time.UTC)

		// Attempt 1: a NEW blocked run with the runner's step-budget reason.
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTerminationAt(nn.Namespace, nn.Name, t111StepBudgetClaim, at1, 0)
		loop := reconcileOnce(r, nn)
		By("holding the phase (a blocked claim never advances)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		By("surfacing the hold under the distinct reason (the offender in the message)")
		cond := findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)
		Expect(cond).ToNot(BeNil(), "the PhaseBlocked condition must be present while the hold is on: %v", loop.Status.Conditions)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal("StepBudgetExhausted"),
			"the distinct reason (not the general PhaseBlocked): %v", loop.Status.Conditions)
		Expect(cond.Message).To(ContainSubstring(t111StepBudgetReason),
			"the runner's one-line reason stays in the message (the offender stays visible): %v", loop.Status.Conditions)
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)))
		Expect(loop.Status.PhaseBlock.Episode).To(Equal("0/Implementing"))
		By("emitting the hold Warning Event under the distinct reason")
		events := drainEvents(recorder)
		Expect(filterEvents(events, "Warning StepBudgetExhausted ")).To(HaveLen(1),
			"one Warning Event per transition into the hold, reason StepBudgetExhausted: %v", events)
		Expect(filterEvents(events, "Warning PhaseBlocked ")).To(BeEmpty(),
			"no general PhaseBlocked Event for a step-budget episode: %v", events)

		By("the in-flight re-run (agent Running, the claim in LastTerminationState) is a re-read: no decision, no count, the reason is unchanged")
		*clock = clock.Add(31 * time.Second)
		writeAgentRunningWithLTS(nn.Namespace, nn.Name, at1, 1)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"the hold persists while the restarted agent runs (no decision while in progress)")
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)),
			"the LastTerminationState re-read must not count (identity, not time): %v", loop.Status.PhaseBlock)
		cond = findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Reason).To(Equal("StepBudgetExhausted"), "the hold reason is stable across re-reads")
		events = drainEvents(recorder)
		Expect(filterEvents(events, "Warning StepBudgetExhausted ")).To(BeEmpty(),
			"no re-emit while the condition is already True: %v", events)

		// Attempt 2: a NEW blocked termination for the same episode (a new
		// FinishedAt) — the count advances, still below the bound.
		writeAgentTerminationAt(nn.Namespace, nn.Name, t111StepBudgetClaim, at2, 1)
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"attempt 2: the hold (below the bound) — no terminal decision")
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(2)),
			"attempt 2: a new termination for the same episode counts")

		// Attempt 3: the bound is exhausted. The Loop fails terminally with
		// the distinct reason.
		writeAgentTerminationAt(nn.Namespace, nn.Name, t111StepBudgetClaim, at3, 2)
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		By("failing the Loop terminally at the bound (option C, the F6/I65 pattern)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed),
			"the bounded hold is exhausted: the Loop is Failed")
		failed := findConditionFn(loop.Status.Conditions, string(coxv1alpha1.LoopPhaseFailed))
		Expect(failed).ToNot(BeNil(), "the Failed condition must be present")
		Expect(failed.Status).To(Equal(metav1.ConditionTrue))
		Expect(failed.Reason).To(Equal("StepBudgetExhausted"),
			"the distinct reason on the terminal Failed condition (not PhaseBlocked)")
		Expect(failed.Message).To(ContainSubstring(t111StepBudgetReason),
			"the runner's reason stays in the terminal record (the offender stays visible): %v", loop.Status.Conditions)
		Expect(failed.Message).To(ContainSubstring("held by a blocked claim 3 times"))
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).To(BeNil(),
			"the PhaseBlocked condition is cleared at the terminal transition (the Failed condition is the record)")
		Expect(loop.Status.PhaseBlock).ToNot(BeNil(), "the episode count is kept on the status (audit trail)")
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(3)))
		By("the terminal Warning Event fired under the distinct reason (I90)")
		events = drainEvents(recorder)
		Expect(filterEvents(events, "Warning StepBudgetExhausted ")).To(HaveLen(1),
			"one terminal Warning Event, reason StepBudgetExhausted (in place of PhaseBlockFailed): %v", events)
		Expect(filterEvents(events, "Warning PhaseBlockFailed ")).To(BeEmpty(),
			"no general PhaseBlockFailed Event for a step-budget episode: %v", events)

		By("a further reconcile of the terminal Loop is a no-op (no re-fire, the terminal record and its audit trail stay)")
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
		Expect(findConditionFn(loop.Status.Conditions, string(coxv1alpha1.LoopPhaseFailed))).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock).ToNot(BeNil(),
			"the bound's own terminal record keeps the phaseBlock audit trail (the stale-surface clear must not touch it)")
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(3)))
		events = drainEvents(recorder)
		Expect(filterEvents(events, "Warning StepBudgetExhausted ")).To(BeEmpty(),
			"the terminal transition must not re-fire: %v", events)
	})

	It("keeps the general reasons for a NON-step-budget blocked episode (the I47 commit-cap control)", func() {
		r, recorder, nn, clock, cleanup := t111Prime()
		defer cleanup()

		at1 := time.Date(2026, 12, 18, 13, 1, 0, 0, time.UTC)
		at2 := time.Date(2026, 12, 18, 13, 2, 0, 0, time.UTC)
		at3 := time.Date(2026, 12, 18, 13, 3, 0, 0, time.UTC)

		// Attempt 1: the I47 commit-cap refusal (a non-step-budget reason).
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTerminationAt(nn.Namespace, nn.Name, t111CommitClaim, at1, 0)
		loop := reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "attempt 1: the hold")
		cond := findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)
		Expect(cond).ToNot(BeNil(), "precondition: the hold is surfaced")
		Expect(cond.Reason).To(Equal("PhaseBlocked"),
			"the control case keeps the general hold reason: %v", loop.Status.Conditions)
		Expect(cond.Message).To(ContainSubstring("new file round.test is 4365592 bytes (cap 1048576)"))
		events := drainEvents(recorder)
		Expect(filterEvents(events, "Warning PhaseBlocked ")).To(HaveLen(1),
			"the control case keeps the general hold Event: %v", events)

		// Attempt 2: a new termination, still held.
		writeAgentTerminationAt(nn.Namespace, nn.Name, t111CommitClaim, at2, 1)
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(2)), "attempt 2 counts")
		drainEvents(recorder) // the precondition's events are not the assertion target

		// Attempt 3: the bound is exhausted — the general reasons stay.
		writeAgentTerminationAt(nn.Namespace, nn.Name, t111CommitClaim, at3, 2)
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed),
			"the control case still fails terminally at the bound (the I47 behaviour is unchanged)")
		failed := findConditionFn(loop.Status.Conditions, string(coxv1alpha1.LoopPhaseFailed))
		Expect(failed).ToNot(BeNil())
		Expect(failed.Reason).To(Equal("PhaseBlocked"),
			"the control case keeps the general terminal reason (NOT StepBudgetExhausted)")
		Expect(failed.Message).To(ContainSubstring("new file round.test is 4365592 bytes (cap 1048576)"))
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).To(BeNil())
		events = drainEvents(recorder)
		Expect(filterEvents(events, "Warning PhaseBlockFailed ")).To(HaveLen(1),
			"the control case keeps the general terminal Event: %v", events)
		Expect(filterEvents(events, "Warning StepBudgetExhausted ")).To(BeEmpty(),
			"no StepBudgetExhausted surface for a non-step-budget episode: %v", events)
	})
})
