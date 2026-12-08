package controller

// I47 follow-up (design note docs/I47-COMMIT-BLOCK-SURFACE.md, PR #570):
// the blocked-claim SURFACE (the PhaseBlocked condition + one Warning Event
// per transition) and the BOUNDED COUNT. The count is keyed to the
// termination's IDENTITY (the F6/I65 identity-dedupe, not a time throttle):
// the operator never acknowledges claims, and the live reader falls back to
// the agent container's LastTerminationState while the restarted agent runs,
// so the SAME blocked claim is re-read on every reconcile until a new
// termination replaces it. The count advances only when the termination
// identity (pod UID + the agent container + the termination's
// FinishedAt) changes: re-reads — the LastTerminationState
// fallback while the restarted agent runs, a pod event, an operator restart
// — never count, whatever the clock does; each new blocked run counts. At
// the bound (3 distinct terminations for one phase+iteration episode) the
// Loop fails terminally with the distinct PhaseBlocked reason.
//
// The specs drive the LIVE reader (readPhaseClaimFromTerminationMessage via
// the APIReader path — the same pattern as loop_s4_reader_test.go): the
// stand-in sandbox pod carries the strict claim JSON in the agent container's
// termination message, exactly what the live runner writes to
// /dev/termination-log. The reconciler's clock is INJECTED (r.now) so the
// specs can advance the clock and prove that time alone never counts.

import (
	"context"
	"strings"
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

var _ = Describe("I47 follow-up (#570): the blocked-claim surface + bounded count", func() {
	ctx := context.Background()

	// commitRefusal is the runner's blockedReason for the I47 commit-cap
	// refusal (runner/phase.go commitWorkspace): a NEW untracked file over
	// the 1 MiB cap. The specs assert the condition message carries it (the
	// `kubectl cox describe` "names it" requirement).
	const commitRefusal = "commit failed: new file round.test is 4365592 bytes (cap 1048576); build artifacts must be gitignored (add a .gitignore entry) or removed before re-running"

	// the 40-hex headCommit a success Implementing claim carries (B3 MVP
	// gate), same shape as the S4 reader specs.
	const implementHeadCommit = "c435cb17b0eb4ebbe044542d7a2a0e29e0ed8848"

	// pbReconciler builds the reconciler the specs use: the live reader
	// (apiReader = the plain client — a real, non-cached Get), the FakeRecorder
	// (the specs assert the PhaseBlocked/PhaseBlockFailed Events), and an
	// injected clock (the specs advance it to prove that time alone never
	// advances the identity-keyed count).
	pbReconciler := func(recorder *record.FakeRecorder, clock *time.Time) *LoopReconciler {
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
	// with a TERMINATED agent container carrying message — the one-shot
	// runner's single container run for the current phase. `at` is the
	// termination's FinishedAt — with the pod UID and the agent container
	// name, the identity key the count keys on. `rc` sets the pod's
	// RestartCount, which is deliberately NOT part of the key (round 2
	// dropped the incarnation; the key is pod UID + container + FinishedAt).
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

	// writeAgentTermination is writeAgentTerminationAt with the stand-in's
	// identity: FinishedAt zero (the key is pod UID + container + this
	// FinishedAt; the restart count 0 is not part of the key).
	writeAgentTermination := func(ns, name, message string) {
		writeAgentTerminationAt(ns, name, message, time.Time{}, 0)
	}

	// writeAgentRunningWithLastTermination sets the sandbox pod's status so
	// the agent container is RUNNING (restart count rc) and the previous
	// run's blocked claim sits in its LastTerminationState (FinishedAt `at`)
	// — exactly the shape the kubelet leaves between a blocked run and the
	// restarted agent's new run: the live reader's fallback re-reads the
	// SAME claim from LastTerminationState.
	writeAgentRunningWithLastTermination := func(ns, name, message string, at time.Time, rc int32) {
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, pod)).To(Succeed())
		terminated := int32(0)
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: agentContainerName, RestartCount: rc,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode: terminated, Message: message, FinishedAt: metav1.NewTime(at)}},
			},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	// ensureSandboxObject creates the sandbox object if it does not exist
	// (the operator's annotation-based recycle deletes it on a phase advance).
	// The bare object can be rejected by CRD validation (the operator's
	// ensureSandbox recreates the full one on the next reconcile), so the
	// error is ignored — exactly the S4 reader specs' pattern.
	ensureSandboxObject := func(ns, name string) {
		sb := &sandboxv1beta1.Sandbox{}
		if apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, sb)) {
			_ = k8sClient.Create(ctx, &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-sandbox", Namespace: ns},
			})
		}
	}

	// pbPrime drives a fresh Loop from Pending to Implementing via the live
	// reader and returns the reconciler, its recorder, the loop, the
	// NamespacedName, the clock pointer and a cleanup the spec defers.
	pbPrime := func() (*LoopReconciler, *record.FakeRecorder, *coxv1alpha1.Loop, types.NamespacedName, *time.Time, func()) {
		ns := "pb-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())

		recorder := record.NewFakeRecorder(64)
		clock := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
		r := pbReconciler(recorder, &clock)
		name := "pbloop"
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
		writeAgentTermination(ns, name, `{"observedPhase":"Planning","status":"success","blockedReason":""}`)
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
		return r, recorder, loop, nn, &clock, cleanup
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

	It("sets the PhaseBlocked condition (the offender in the message) and one Warning Event per transition on a blocked Implementing claim; holds the phase", func() {
		r, recorder, _, nn, clock, cleanup := pbPrime()
		defer cleanup()

		// The runner ended IMPLEMENTING blocked: the commitWorkspace size-cap
		// refusal (the I47 case). It reports the phase it was IN.
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTermination(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"blocked","blockedReason":"`+commitRefusal+`"}`)

		loop := reconcileOnce(r, nn)
		By("holding the phase (a blocked claim never advances)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		Expect(loop.Status.DesiredPhase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		By("recording the blocked claim into progress (OS1, unchanged)")
		Expect(loop.Status.Progress).NotTo(BeNil())
		Expect(loop.Status.Progress.LastResultStatus).To(Equal("blocked"))
		By("surfacing the hold: the PhaseBlocked condition is True, the offender in the message")
		cond := findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)
		Expect(cond).ToNot(BeNil(), "the PhaseBlocked condition must be present while the hold is on: %v", loop.Status.Conditions)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal("PhaseBlocked"))
		Expect(cond.Message).To(ContainSubstring("new file round.test is 4365592 bytes (cap 1048576)"))
		By("counting the termination (the bounded hold is armed, the identity recorded)")
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)))
		Expect(loop.Status.PhaseBlock.Episode).To(Equal("0/Implementing"))
		Expect(loop.Status.PhaseBlock.LastCountedClaim).To(ContainSubstring("/"+agentContainerName+"/0001-01-01T00:00:00Z"),
			"the identity key records the termination it counted (pod UID + container + FinishedAt; the stand-in's FinishedAt is the zero time): %v", loop.Status.PhaseBlock)
		By("emitting exactly one PhaseBlocked Warning Event (the transition into the hold)")
		events := drainEvents(recorder)
		blockEvents := filterEvents(events, "Warning PhaseBlocked ")
		Expect(blockEvents).To(HaveLen(1), "one Warning Event per transition into the hold: %v", events)
		Expect(blockEvents[0]).To(ContainSubstring("phase Implementing blocked:"))

		By("re-reading the SAME termination — the clock advanced past any interval, but the identity did not change: no count, no re-emit")
		firstKey := loop.Status.PhaseBlock.LastCountedClaim
		*clock = clock.Add(90 * time.Second)
		loop = reconcileOnce(r, nn)
		cond = findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)
		Expect(cond).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)),
			"the re-read of the same termination must not count again, whatever the clock does: %v", loop.Status.PhaseBlock)
		Expect(loop.Status.PhaseBlock.LastCountedClaim).To(Equal(firstKey),
			"the identity key is stable for the same termination")
		events = drainEvents(recorder)
		Expect(filterEvents(events, "Warning PhaseBlocked ")).To(BeEmpty(),
			"no re-emit while the condition is already True: %v", events)
	})

	It("clears the PhaseBlocked condition and the episode count when the phase produces a success claim", func() {
		r, _, _, nn, _, cleanup := pbPrime()
		defer cleanup()

		// Set: a blocked Implementing claim (the commit-cap refusal).
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTermination(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"blocked","blockedReason":"`+commitRefusal+`"}`)
		loop := reconcileOnce(r, nn)
		cond := findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)
		Expect(cond).ToNot(BeNil(), "precondition: the hold is surfaced")
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())

		// Clear: the next agent run completes the phase (the success claim,
		// the headCommit the post-S5a runner always reports). The hold is
		// resolved: the condition is removed, the episode count is dropped,
		// and the advance proceeds exactly as before (Verifying).
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTermination(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"success","blockedReason":"","headCommit":"`+implementHeadCommit+`"}`)
		loop = reconcileOnce(r, nn)
		By("advancing to Verifying (the success claim still drives the phase machine, ADR-0005)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying),
			"the success claim must advance Implementing -> Verifying (the surface must not gate)")
		By("clearing the PhaseBlocked condition and the episode count (the hold is resolved)")
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).To(BeNil(),
			"the PhaseBlocked condition must be removed once the phase succeeds")
		Expect(loop.Status.PhaseBlock).To(BeNil(), "the episode count must be dropped with the condition")
	})

	It("bounds the count on DISTINCT terminations: holds below the bound, and fails the Loop terminally with the distinct PhaseBlocked reason at the bound", func() {
		r, recorder, _, nn, _, cleanup := pbPrime()
		defer cleanup()

		// Each attempt is a NEW blocked run: a distinct termination (a new
		// FinishedAt — the key's distinguishing field — plus an incremented
		// restart count, which is not part of the key) carrying the same
		// commit-cap refusal.
		at1 := time.Date(2026, 12, 4, 12, 1, 0, 0, time.UTC)
		at2 := time.Date(2026, 12, 4, 12, 2, 0, 0, time.UTC)
		at3 := time.Date(2026, 12, 4, 12, 3, 0, 0, time.UTC)
		blockedClaim := `{"observedPhase":"Implementing","status":"blocked","blockedReason":"` + commitRefusal + `"}`

		// Attempt 1: hold (below the bound).
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTerminationAt(nn.Namespace, nn.Name, blockedClaim, at1, 0)
		loop := reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"attempt 1: the hold (below the bound) — I90 surface, no terminal decision")
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)))
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).ToNot(BeNil())

		// Attempt 2 (a new termination for the same episode): hold.
		writeAgentTerminationAt(nn.Namespace, nn.Name, blockedClaim, at2, 1)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(2)),
			"attempt 2: a new termination for the same episode counts")
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).ToNot(BeNil())

		// Attempt 3: the bound is exhausted. The Loop fails terminally with
		// the distinct reason, and the PhaseBlocked surface is cleared (the
		// Failed condition carries the durable record — F6's convention).
		writeAgentTerminationAt(nn.Namespace, nn.Name, blockedClaim, at3, 2)
		loop = reconcileOnce(r, nn)
		By("failing the Loop terminally at the bound (option C)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed),
			"the bounded hold is exhausted: the Loop is Failed (the self-sustaining deadlock no longer holds)")
		failed := findConditionFn(loop.Status.Conditions, string(coxv1alpha1.LoopPhaseFailed))
		Expect(failed).ToNot(BeNil(), "the Failed condition must be present")
		Expect(failed.Status).To(Equal(metav1.ConditionTrue))
		Expect(failed.Reason).To(Equal("PhaseBlocked"), "the distinct reason (not AgentFailed or SandboxFailed)")
		Expect(failed.Message).To(ContainSubstring("new file round.test is 4365592 bytes (cap 1048576)"),
			"the offender stays visible in the terminal record")
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).To(BeNil(),
			"the PhaseBlocked condition is cleared at the terminal transition (the Failed condition is the record)")
		Expect(loop.Status.PhaseBlock).ToNot(BeNil(), "the episode count is kept on the status (audit trail)")
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(3)))
		By("the PhaseBlockFailed Warning Event fired (every state change has an Event, I90)")
		events := drainEvents(recorder)
		failEvents := filterEvents(events, "Warning PhaseBlockFailed ")
		Expect(failEvents).To(HaveLen(1), "one PhaseBlockFailed Event on the terminal transition: %v", events)
		Expect(failEvents[0]).To(ContainSubstring("held by a blocked claim 3 times"))

		By("a further reconcile of the terminal Loop is a no-op (no new surface events, no phase change)")
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
		events = drainEvents(recorder)
		Expect(filterEvents(events, "Warning PhaseBlockFailed ")).To(BeEmpty(),
			"the terminal transition must not re-fire: %v", events)
		Expect(filterEvents(events, "Warning PhaseBlocked ")).To(BeEmpty())
	})

	It("never counts the re-read of the SAME termination: the agent is RUNNING with the blocked claim in its LastTerminationState (the reader's fallback), whatever the clock does", func() {
		r, recorder, _, nn, clock, cleanup := pbPrime()
		defer cleanup()

		// The first blocked run ends: the claim is the CURRENT termination.
		at1 := time.Date(2026, 12, 4, 12, 1, 0, 0, time.UTC)
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTerminationAt(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"blocked","blockedReason":"`+commitRefusal+`"}`, at1, 0)
		loop := reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)), "precondition: the first run is counted")
		drainEvents(recorder) // the precondition's events are not the assertion target

		// The kubelet restarts the agent: the container is RUNNING again,
		// and the live reader's fallback re-reads the SAME claim from the
		// agent container's LastTerminationState on every reconcile (a pod
		// event, the backoff wake). Re-reads are the same claim: they hold,
		// they surface nothing new, and they NEVER count — one stable
		// blocked run must not fast-forward the bound.
		*clock = clock.Add(31 * time.Second)
		writeAgentRunningWithLastTermination(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"blocked","blockedReason":"`+commitRefusal+`"}`, at1, 1)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"the hold persists while the restarted agent runs")
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)),
			"the LastTerminationState re-read (agent Running) must not count a second time: %v", loop.Status.PhaseBlock)

		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)),
			"the second re-read, 62s after the first, must still not count (identity, not time): %v", loop.Status.PhaseBlock)
		events := drainEvents(recorder)
		Expect(filterEvents(events, "Warning PhaseBlocked ")).To(BeEmpty(),
			"no re-emit on the re-reads (the condition is already True): %v", events)

		// And the next GENUINE blocked run (a new termination) counts:
		// the identity changed, so the bound still works.
		at2 := time.Date(2026, 12, 4, 12, 4, 0, 0, time.UTC)
		writeAgentTerminationAt(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"blocked","blockedReason":"`+commitRefusal+`"}`, at2, 2)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(2)),
			"a new termination for the same episode counts (the bound still bounds genuine runs)")
	})

	It("one blocked termination re-read 4 times over 120s (Running + LastTerminationState) never advances the count (identity, not time)", func() {
		r, _, _, nn, clock, cleanup := pbPrime()
		defer cleanup()
		claim := `{"observedPhase":"Implementing","status":"blocked","blockedReason":"` + commitRefusal + `"}`
		at1 := time.Date(2026, 12, 4, 12, 1, 0, 0, time.UTC)
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTerminationAt(nn.Namespace, nn.Name, claim, at1, 0)
		loop := reconcileOnce(r, nn)
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)))
		writeAgentRunningWithLastTermination(nn.Namespace, nn.Name, claim, at1, 1)
		for i := range 4 {
			*clock = clock.Add(31 * time.Second)
			loop = reconcileOnce(r, nn)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "reconcile %d", i)
			Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)), "reconcile %d: %v", i, loop.Status.PhaseBlock)
		}
	})

	It("a kubelet-faithful 2nd termination (Terminated rc=1 -> Waiting CrashLoopBackOff -> Running rc=2) counts ONCE", func() {
		r, _, _, nn, clock, cleanup := pbPrime()
		defer cleanup()
		claim := `{"observedPhase":"Implementing","status":"blocked","blockedReason":"` + commitRefusal + `"}`
		at1 := time.Date(2026, 12, 4, 12, 1, 0, 0, time.UTC)
		at2 := time.Date(2026, 12, 4, 12, 2, 0, 0, time.UTC)
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		// instance #1 (rc 0) terminates blocked
		writeAgentTerminationAt(nn.Namespace, nn.Name, claim, at1, 0)
		loop := reconcileOnce(r, nn)
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)))
		// instance #2 (rc 1) running, LTS = #1
		writeAgentRunningWithLastTermination(nn.Namespace, nn.Name, claim, at1, 1)
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)), "running #2: %v", loop.Status.PhaseBlock)
		// instance #2 (rc 1) terminates blocked: the 2nd genuine termination
		writeAgentTerminationAt(nn.Namespace, nn.Name, claim, at2, 1)
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(2)), "terminated #2: %v", loop.Status.PhaseBlock)
		// kubelet backoff: Waiting(CrashLoopBackOff), rc STAYS 1 (no new
		// instance yet), LTS = #2 — the SAME termination re-read: no count.
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nn.Name + "-sandbox", Namespace: nn.Namespace}, pod)).To(Succeed())
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: agentContainerName, RestartCount: 1,
			State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: claim, FinishedAt: metav1.NewTime(at2)}}}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "backoff of #2: %v", loop.Status.PhaseBlock)
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(2)), "backoff of #2: %v", loop.Status.PhaseBlock)
		// instance #3 (rc 2) running, LTS = #2
		writeAgentRunningWithLastTermination(nn.Namespace, nn.Name, claim, at2, 2)
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "running #3: %v", loop.Status.PhaseBlock)
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(2)), "running #3: %v", loop.Status.PhaseBlock)
	})

	It("counts a new termination when the pod is RECREATED (a new UID) even with the same FinishedAt (the UID is part of the identity key)", func() {
		r, _, _, nn, clock, cleanup := pbPrime()
		defer cleanup()
		claim := `{"observedPhase":"Implementing","status":"blocked","blockedReason":"` + commitRefusal + `"}`
		at1 := time.Date(2026, 12, 4, 12, 1, 0, 0, time.UTC)
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTerminationAt(nn.Namespace, nn.Name, claim, at1, 0)
		loop := reconcileOnce(r, nn)
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)), "the first termination is counted")
		// Capture the first pod's UID.
		pod1 := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nn.Name + "-sandbox", Namespace: nn.Namespace}, pod1)).To(Succeed())
		Expect(pod1.UID).ToNot(BeEmpty())

		// Recreate the pod (a new pod object -> a new UID), then set the SAME
		// termination (same FinishedAt, same claim) on it. The identity key
		// differs only by the pod UID, so the count advances: a recreated pod
		// is a new termination even if the runner rewrites the identical claim
		// with the identical timestamp.
		Expect(k8sClient.Delete(ctx, pod1)).To(Succeed())
		Eventually(func() bool {
			p := &corev1.Pod{}
			return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: nn.Name + "-sandbox", Namespace: nn.Namespace}, p))
		}, "10s", "500ms").Should(BeTrue(), "the old pod must be gone before the recreation")
		createStandinPod(nn.Namespace, nn.Name)
		Eventually(func() bool {
			p := &corev1.Pod{}
			if apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: nn.Name + "-sandbox", Namespace: nn.Namespace}, p)) {
				return false
			}
			return p.UID != "" && p.UID != pod1.UID
		}, "10s", "500ms").Should(BeTrue(), "the recreated pod must carry a new UID")

		writeAgentTerminationAt(nn.Namespace, nn.Name, claim, at1, 0)
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "a recreated pod is a new blocked run, not terminal: %v", loop.Status.PhaseBlock)
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(2)),
			"the same claim + FinishedAt on a NEW pod UID is a new termination: %v", loop.Status.PhaseBlock)
	})

	It("never counts a Waiting (CrashLoopBackOff) agent container with the claim in its LastTerminationState", func() {
		r, _, _, nn, clock, cleanup := pbPrime()
		defer cleanup()

		// First blocked run: counted.
		at1 := time.Date(2026, 12, 4, 12, 1, 0, 0, time.UTC)
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTerminationAt(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"blocked","blockedReason":"`+commitRefusal+`"}`, at1, 0)
		loop := reconcileOnce(r, nn)
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)), "precondition: the first run is counted")

		// The restart is in CrashLoopBackOff: the container is WAITING (the
		// kubelet has not yet started a new instance, so RestartCount still
		// equals the exited instance's count — 0 here), and the first
		// termination's claim is in LastTerminationState. The reader's
		// fallback re-reads it — the same termination's identity: no count.
		*clock = clock.Add(31 * time.Second)
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nn.Name + "-sandbox", Namespace: nn.Namespace}, pod)).To(Succeed())
		terminated := int32(0)
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: agentContainerName, RestartCount: 0,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
					Reason: "CrashLoopBackOff", Message: "back-off 5m0s restarting failed container"}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode:   terminated,
					Message:    `{"observedPhase":"Implementing","status":"blocked","blockedReason":"` + commitRefusal + `"}`,
					FinishedAt: metav1.NewTime(at1)}},
			},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "the hold persists while the container is Waiting")
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)),
			"a Waiting container re-reading the same termination must not count: %v", loop.Status.PhaseBlock)
	})

	It("counts a new termination even when the operator is restarted (a fresh reconciler with the same pod state)", func() {
		r1, _, _, nn, clock, cleanup := pbPrime()
		defer cleanup()

		// First blocked run under the original reconciler: counted.
		at1 := time.Date(2026, 12, 4, 12, 1, 0, 0, time.UTC)
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTerminationAt(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"blocked","blockedReason":"`+commitRefusal+`"}`, at1, 0)
		_ = reconcileOnce(r1, nn) // first blocked run under the original reconciler: counted (the returned Loop is not read; the count is asserted after the restart)

		// The operator restarts: a brand-new reconciler (no in-memory state)
		// sees the SAME pod termination. The persisted identity key on the
		// Loop status dedupes it — no double count.
		r2 := pbReconciler(record.NewFakeRecorder(64), clock)
		*clock = clock.Add(45 * time.Second)
		loop := reconcileOnce(r2, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)),
			"an operator restart re-reading the same termination must not count again: %v", loop.Status.PhaseBlock)

		// A genuinely new termination under the restarted operator counts.
		at2 := time.Date(2026, 12, 4, 12, 2, 0, 0, time.UTC)
		writeAgentTerminationAt(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"blocked","blockedReason":"`+commitRefusal+`"}`, at2, 1)
		loop = reconcileOnce(r2, nn)
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(2)),
			"a new termination under the restarted operator counts")
	})

	It("clears a stale PhaseBlocked hold when a ModelUnavailable claim takes over (I89 keeps its own surface)", func() {
		r, recorder, _, nn, _, cleanup := pbPrime()
		defer cleanup()

		// Set: a general blocked claim (the commit-cap refusal) surfaces the
		// hold.
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTermination(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"blocked","blockedReason":"`+commitRefusal+`"}`)
		loop := reconcileOnce(r, nn)
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).ToNot(BeNil(),
			"precondition: the hold is surfaced")
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		drainEvents(recorder) // the precondition's events are not the assertion target

		// The next run ends ModelUnavailable (the I89 special case). The
		// PhaseBlocked hold is stale now — the ModelAvailable condition is
		// the active surface: the hold is cleared (condition + count) and
		// I89's own handling still applies.
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTermination(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"blocked","blockedReason":"ModelUnavailable: model endpoint unreachable"}`)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "the hold (I89 behavior, unchanged)")
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).To(BeNil(),
			"a ModelUnavailable claim takes over the hold: the stale PhaseBlocked condition is cleared")
		Expect(loop.Status.PhaseBlock).To(BeNil(), "the stale episode count is dropped with the condition")
		mav := findConditionFn(loop.Status.Conditions, coxv1alpha1.ModelAvailableCondition)
		Expect(mav).ToNot(BeNil(), "I89: the ModelAvailable condition still carries the unavailability")
		Expect(mav.Status).To(Equal(metav1.ConditionFalse))
		events := drainEvents(recorder)
		Expect(filterEvents(events, "Warning PhaseBlocked ")).To(BeEmpty(), "no PhaseBlocked Event: %v", events)
	})

	It("clears the stale PhaseBlocked surface when the Loop is failed by ANOTHER path while held (budget/stall/reject)", func() {
		r, _, _, nn, _, cleanup := pbPrime()
		defer cleanup()

		// Set: a general blocked claim surfaces the hold.
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTermination(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"blocked","blockedReason":"`+commitRefusal+`"}`)
		loop := reconcileOnce(r, nn)
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).ToNot(BeNil(),
			"precondition: the hold is surfaced")
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())

		// The stall detector fails the Loop while the hold is on (the real
		// stall path writes the Failed phase + the Failed condition reason
		// Stalled; the spec writes the same terminal shape).
		l := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, l)).To(Succeed())
		l.Status.Phase = coxv1alpha1.LoopPhaseFailed
		l.Status.DesiredPhase = coxv1alpha1.LoopPhaseFailed
		l.Status.Conditions = append(l.Status.Conditions, metav1.Condition{
			Type: string(coxv1alpha1.LoopPhaseFailed), Status: metav1.ConditionTrue,
			Reason: "Stalled", Message: "the Loop made no progress within the stall window",
			LastTransitionTime: metav1.Now(),
		})
		Expect(k8sClient.Status().Update(ctx, l)).To(Succeed())

		// The next reconcile (the early clear pass) writes the stale surface
		// off: no PhaseBlocked=True on a terminal Loop that failed for
		// another reason.
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).To(BeNil(),
			"a terminal Loop failed by another reason must not keep showing the stale PhaseBlocked condition")
		Expect(loop.Status.PhaseBlock).To(BeNil(),
			"the stale episode count is dropped with the condition (a later retry starts a fresh count)")
	})

	It("leaves the special cases untouched: ModelUnavailable keeps I89, PlanMismatch/PlanChanged keep their own handling (no PhaseBlocked surface or count)", func() {
		r, recorder, _, nn, _, cleanup := pbPrime()
		defer cleanup()

		// (a) The ModelUnavailable claim (the I89 special case): it keeps its
		// own handling (the ModelAvailable condition) and is never counted or
		// surfaced by the PhaseBlocked machinery.
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTermination(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"blocked","blockedReason":"ModelUnavailable: model endpoint unreachable"}`)
		loop := reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "the hold (I89 behavior, unchanged)")
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).To(BeNil(),
			"I89: a ModelUnavailable blocked claim must not surface the PhaseBlocked condition")
		Expect(loop.Status.PhaseBlock).To(BeNil(), "I89: a ModelUnavailable blocked claim must not count")
		mav := findConditionFn(loop.Status.Conditions, coxv1alpha1.ModelAvailableCondition)
		Expect(mav).ToNot(BeNil(), "I89: the ModelAvailable condition still carries the unavailability")
		Expect(mav.Status).To(Equal(metav1.ConditionFalse))
		events := drainEvents(recorder)
		Expect(filterEvents(events, "Warning PhaseBlocked ")).To(BeEmpty(), "no PhaseBlocked Event for I89: %v", events)

		// (b) The PlanMismatch claim (the I93 special case): it keeps its own
		// handling (the PlanMismatch condition + the AwaitingApproval move) and
		// is never counted or surfaced by the PhaseBlocked machinery.
		planHash := "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
		l2 := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, l2)).To(Succeed())
		l2.Status.Conditions = append(l2.Status.Conditions, metav1.Condition{
			Type: string(coxv1alpha1.PlanApprovedCondition), Status: metav1.ConditionTrue,
			Reason: "Approved", Message: "plan approved: " + planHash,
			LastTransitionTime: metav1.Now(),
		})
		Expect(k8sClient.Status().Update(ctx, l2)).To(Succeed())
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTermination(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"blocked","blockedReason":"plan hash mismatch: current deadbeef... approved 12345678...","planMismatch":true}`)
		loop = reconcileOnce(r, nn)
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PlanMismatchCondition)).ToNot(BeNil(),
			"I93: the PlanMismatch condition still fires")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseAwaitingApproval),
			"I93: the PlanMismatch handling still moves the Loop to AwaitingApproval")
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).To(BeNil(),
			"I93: the PlanMismatch claim must not surface the PhaseBlocked condition")
		Expect(loop.Status.PhaseBlock).To(BeNil(), "I93: the PlanMismatch claim must not count")

		// (c) The PlanChanged claim (the B3 special case): it keeps its own
		// handling (the PlanApproved clear + the hold for re-approval) and is
		// never counted or surfaced by the PhaseBlocked machinery.
		l3 := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, l3)).To(Succeed())
		l3.Status.Conditions = append(l3.Status.Conditions, metav1.Condition{
			Type: string(coxv1alpha1.PlanApprovedCondition), Status: metav1.ConditionTrue,
			Reason: "Approved", Message: "plan approved: " + planHash,
			LastTransitionTime: metav1.Now(),
		})
		Expect(k8sClient.Status().Update(ctx, l3)).To(Succeed())
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)
		writeAgentTermination(nn.Namespace, nn.Name,
			`{"observedPhase":"Implementing","status":"blocked","blockedReason":"plan changed since approval (PLAN.md content hash differs)","planChanged":true}`)
		loop = reconcileOnce(r, nn)
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PlanApprovedCondition)).To(BeNil(),
			"B3: the PlanChanged handling still clears the PlanApproved condition")
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).To(BeNil(),
			"B3: the PlanChanged claim must not surface the PhaseBlocked condition")
		Expect(loop.Status.PhaseBlock).To(BeNil(), "B3: the PlanChanged claim must not count")
		events = drainEvents(recorder)
		Expect(filterEvents(events, "Warning PhaseBlocked ")).To(BeEmpty(), "no PhaseBlocked Event for the special cases: %v", events)
	})

	It("bounds the A2 re-run: a blocked run re-run through the A2 path (restarted agent, still blocked) counts against phaseBlockMaxAttempts and the bound still reaches terminal Failed (PhaseBlockFailed)", func() {
		// AC3: the operator-side bound (#571) is unchanged by A2. The A2
		// re-run is the kubelet restarting the agent (Running with the
		// blocked claim in LastTerminationState) and ending in a NEW blocked
		// termination. The in-flight re-run re-reads the SAME claim: it
		// holds and never counts; each new blocked termination counts, so an
		// un-remedied block still ends terminal after the bound.
		r, recorder, _, nn, clock, cleanup := pbPrime()
		defer cleanup()
		claim := `{"observedPhase":"Implementing","status":"blocked","blockedReason":"` + commitRefusal + `"}`
		at1 := time.Date(2026, 12, 4, 12, 1, 0, 0, time.UTC)
		at2 := time.Date(2026, 12, 4, 12, 2, 0, 0, time.UTC)
		at3 := time.Date(2026, 12, 4, 12, 3, 0, 0, time.UTC)
		ensureSandboxObject(nn.Namespace, nn.Name)
		createStandinPod(nn.Namespace, nn.Name)

		// Run #1 ends blocked (the I47 commit-cap refusal): counted, held.
		writeAgentTerminationAt(nn.Namespace, nn.Name, claim, at1, 0)
		loop := reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)))
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).ToNot(BeNil(),
			"precondition: the hold is surfaced")

		// A2 re-run #1 starts: the kubelet restarts the agent (Running; the
		// blocked claim in LastTerminationState). Its prompt carries the
		// refusal (runner side, unit-tested in runner/phase_a2_test.go). Its
		// re-read of the SAME claim is a hold, never a count.
		writeAgentRunningWithLastTermination(nn.Namespace, nn.Name, claim, at1, 1)
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "A2 re-run #1 in flight: %v", loop.Status.PhaseBlock)
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(1)), "the in-flight A2 re-run must not count: %v", loop.Status.PhaseBlock)

		// A2 re-run #1 ends blocked again (the agent did not remedy): a NEW
		// termination counts — the bound is not stretched by the A2 cycle.
		writeAgentTerminationAt(nn.Namespace, nn.Name, claim, at2, 1)
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "second blocked run: %v", loop.Status.PhaseBlock)
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(2)), "the A2 re-run's new blocked termination counts: %v", loop.Status.PhaseBlock)

		// kubelet back-off (Waiting CrashLoopBackOff, rc stays 1, LTS = #2):
		// still a hold, no count.
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nn.Name + "-sandbox", Namespace: nn.Namespace}, pod)).To(Succeed())
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: agentContainerName, RestartCount: 1,
			State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: claim, FinishedAt: metav1.NewTime(at2)}}}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "back-off of #2: %v", loop.Status.PhaseBlock)
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(2)), "back-off of #2: %v", loop.Status.PhaseBlock)

		// A2 re-run #2 starts (Running, rc 2, LTS = #2): a hold, no count.
		writeAgentRunningWithLastTermination(nn.Namespace, nn.Name, claim, at2, 2)
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "A2 re-run #2 in flight: %v", loop.Status.PhaseBlock)
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(2)), "A2 re-run #2 in flight: %v", loop.Status.PhaseBlock)

		// A2 re-run #2 ends blocked: the third distinct blocked termination
		// for this phase+iteration episode — the bound is exhausted.
		writeAgentTerminationAt(nn.Namespace, nn.Name, claim, at3, 2)
		*clock = clock.Add(31 * time.Second)
		loop = reconcileOnce(r, nn)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed),
			"the un-remedied A2 re-run must still end terminal after the bound: %v", loop.Status.PhaseBlock)
		failed := findConditionFn(loop.Status.Conditions, string(coxv1alpha1.LoopPhaseFailed))
		Expect(failed).ToNot(BeNil(), "the terminal Loop must carry the Failed condition")
		Expect(failed.Reason).To(Equal("PhaseBlocked"))
		Expect(loop.Status.PhaseBlock).ToNot(BeNil())
		Expect(loop.Status.PhaseBlock.Attempts).To(Equal(int32(3)))
		Expect(findConditionFn(loop.Status.Conditions, coxv1alpha1.PhaseBlockedCondition)).To(BeNil(),
			"the stale hold surface must be cleared with the terminal Failed")
		events := drainEvents(recorder)
		Expect(filterEvents(events, "Warning PhaseBlockFailed ")).To(HaveLen(1), "the terminal transition emits the Warning event: %v", events)
	})
})

// filterEvents returns the recorder events that start with prefix.
func filterEvents(events []string, prefix string) []string {
	var out []string
	for _, e := range events {
		if strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}
