package controller

// F48e: the sandbox infra-attempt count must ACCUMULATE across the operator's
// own Sandbox recycles and trip at the bound (pi3's retry-bound audit §2/§6).
//
// Nothing in the tree did this before this file. Every sandbox-bound spec
// either SEEDS the count (loop_f48b_mount_envtest_test.go,
// loop_f48_pending_envtest_test.go) or calls sandboxFailure /
// applySandboxFailure / ensureSandbox DIRECTLY (the F6 suite says so in its own
// header) — which is exactly the combination that let the shipped P1 through:
// #266's kind run showed the operator re-emitting "attempt 1 of 3" on every
// recreate (.samples/f48b/08-operator-log-f48b.log, 11 x attempt 1 of 3 and
// 0 x attempt 2 of 3) while every existing spec stayed green, because none of
// them let Reconcile do the delete-and-recreate loop the real operator does.
//
// So spec A below starts at zero, drives Reconcile through
// sandboxInfraRetries+1 cycles (the operator deletes the Sandbox, the next
// reconcile recreates it, the pods are planted the way the sandbox controller
// and the kubelet would) and asserts the persisted count, the run key, the
// per-attempt retry Event and the terminal Failed:SandboxFailed. Spec B pins
// the other half of the UID guard: a stale pod is neither counted again nor
// treated as a reset.

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cov "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/cni"
)

var _ = Describe("F48e: the sandbox infra count accumulates across the operator's own recycles", func() {
	ctx := context.Background()

	f48eNS := func(prefix string) string {
		ns := prefix + "-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})
		return ns
	}

	// f48eReconciler is the I74 fixture, copied rather than called: both it and
	// i74PrimeProxy are closures inside the I74 Describe (loop_i74_sandbox_
	// terminal_test.go:110-150). Every gate is satisfied so a reconcile reaches
	// the phase machine instead of a hold (D30 AllowUnenforced, D38 CNI
	// enforced, D35a proxy Ready+owned). The duplication is this suite's
	// established pattern (the P2f fixture is the same copy).
	f48eReconciler := func(rec *record.FakeRecorder) *LoopReconciler {
		r := &LoopReconciler{
			Client:          k8sClient,
			Scheme:          k8sClient.Scheme(),
			apiReader:       k8sClient,
			AllowUnenforced: true,
			CNIProber:       cni.NewFakeProber(),
			Recorder:        rec,
			readPhaseClaim:  func(context.Context, *cov.Loop) (*PhaseClaim, error) { return nil, nil },
		}
		r.CNIProber.(*cni.FakeProber).SetResult(cni.CNIProbeResult{Reason: cni.ReasonCNIEnforced})
		return r
	}

	// f48ePrimeProxy creates the model secret the D33 proxy needs and lets the
	// operator build the real proxy pod, then marks it Ready (the D35a gate's
	// peer) — the I74 fixture's i74PrimeProxy.
	f48ePrimeProxy := func(r *LoopReconciler, loop *cov.Loop) {
		_ = k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: p2fModelSecret, Namespace: loop.Namespace},
			StringData: map[string]string{modelAPIKey: "f48e-dummy", modelBaseURL: p2fModelEndpoint},
		})
		Expect(r.ensureProxy(ctx, loop)).To(Succeed())
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: proxyPodName(loop.Name), Namespace: loop.Namespace}, pod)).To(Succeed(),
			"F48e: the operator's ensureProxy must have created the proxy pod")
		now := metav1.Now()
		pod.Status.Conditions = []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: now},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	f48eCreateLoop := func(ns, name string) {
		loop := &cov.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: cov.LoopSpec{
				Goal:      "F48e accumulation spec",
				Workspace: cov.Workspace{Repo: testRepoURL},
				Agent: cov.AgentConfig{
					Image:             runnerImage,
					Model:             testModel,
					EndpointSecretRef: p2fModelSecret,
					ModelEndpoint:     p2fModelEndpoint,
				},
			},
		}
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
	}

	f48eReconcile := func(r *LoopReconciler, ns, name string) {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		Expect(err).NotTo(HaveOccurred(), "F48e: reconcile %s/%s", ns, name)
	}

	f48eGet := func(ns, name string) *cov.Loop {
		got := &cov.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, got)).To(Succeed())
		return got
	}

	f48eSandbox := func(ns, name string) *sandboxv1beta1.Sandbox {
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: sandboxName(name)}, sb)).To(Succeed())
		return sb
	}

	// f48ePlantPod and f48ePlantFailedPod model the two controllers envtest does not run: the
	// sandbox controller (which creates the pod for the Sandbox the operator
	// just made) and the kubelet (which fails it). The ownerReference UID is
	// what sandboxFailure's F14 guard requires (metav1.IsControlledBy against
	// the CURRENT Sandbox); a pod with no ownerReference would reconcile
	// forever and count nothing, and would look green if the spec only
	// asserted "no error". The container is named "agent"
	// (agentContainerNameS4) so the decision names the container rather than
	// falling back to the weaker pod-level branch.
	//
	// The previous cycle's pod is deleted first: the pod name is reused (the
	// Sandbox's name) and envtest runs no garbage collector, while on a real
	// cluster the Sandbox delete's background propagation removes the pod
	// (DeleteSandboxForRetry). Deleting it is the faithful model.
	f48ePlantPod := func(ns, name string, status corev1.PodStatus) *sandboxv1beta1.Sandbox {
		sb := f48eSandbox(ns, name)
		old := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: sandboxName(name)}}
		if err := k8sClient.Delete(ctx, old); err != nil && !apierrors.IsNotFound(err) {
			Expect(err).NotTo(HaveOccurred(), "F48e: drop the previous cycle's pod (the GC's job on a real cluster)")
		}
		controller := true
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns, Name: sandboxName(name),
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox",
					Name: sb.Name, UID: sb.UID, Controller: &controller,
				}},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "example.com/cox-agent:v1"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		// Create does not set status in envtest, so it goes through the status
		// subresource.
		pod.Status = status
		Expect(k8sClient.SubResource("status").Update(ctx, pod)).To(Succeed())
		return sb
	}
	f48ePlantFailedPod := func(ns, name string) *sandboxv1beta1.Sandbox {
		// A storable, non-empty reason (F89/F89b own the empty/unstorable
		// shapes).
		return f48ePlantPod(ns, name, corev1.PodStatus{
			Phase: corev1.PodFailed,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "agent",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}}},
		})
	}

	// f48eRetryAttempts counts the per-attempt retry Events
	// ("... (attempt N of M); recreating the sandbox ...") into a map, so an
	// assertion on the count carries its own positive control (the attempts
	// that must be present, not just an absence).
	f48eRetryAttempts := func(rec *record.FakeRecorder) map[int]int {
		got := map[int]int{}
		for _, e := range drainEvents(rec) {
			i := strings.Index(e, "attempt ")
			if i < 0 {
				continue
			}
			var n int
			if _, err := fmt.Sscanf(e[i:], "attempt %d of", &n); err == nil {
				got[n]++
			}
		}
		return got
	}

	It("A: accumulates across the operator's own Sandbox recycles and trips at the bound", func() {
		ns := f48eNS("f48e-accum")
		const name = "f48e-a"
		rec := record.NewFakeRecorder(64)
		r := f48eReconciler(rec)
		f48eCreateLoop(ns, name)
		f48ePrimeProxy(r, f48eGet(ns, name))

		f48eReconcile(r, ns, name) // bootstrap: the operator CREATES Sandbox #1
		Expect(string(f48eSandbox(ns, name).UID)).NotTo(BeEmpty())

		// The run key the operator will record, captured before the loop: the
		// exhausted branch moves desiredPhase to Failed AFTER the key compare,
		// so sandboxRunKey(read after the terminal pass) would read
		// "<iter>/Failed" and the assertion would fail on a CORRECT
		// implementation.
		bootstrap := f48eGet(ns, name)
		runKey := sandboxRunKey(bootstrap)

		var seen []types.UID
		var got *cov.Loop
		for attempt := int32(1); attempt <= sandboxInfraRetries+1; attempt++ {
			sb := f48ePlantFailedPod(ns, name) // the pod belongs to THIS Sandbox
			seen = append(seen, sb.UID)
			if attempt > 1 {
				Expect(sb.UID).NotTo(Equal(seen[len(seen)-2]),
					"the retry really recreated the Sandbox (a new UID)")
			}
			f48eReconcile(r, ns, name) // read the failure, count it, delete the Sandbox (or fail the Loop)

			got = f48eGet(ns, name) // read the count back from the API, never an in-memory value
			Expect(got.Status.Agent).NotTo(BeNil())
			Expect(got.Status.Agent.InfraAttempts).To(Equal(attempt),
				"the count must ACCUMULATE across the operator's own recycles")
			Expect(got.Status.Agent.InfraSandboxUID).To(Equal(string(sb.UID)),
				"the operator counted the failure it read from the Sandbox it then deleted")
			Expect(got.Status.Agent.InfraEpisode).To(Equal(runKey),
				"every counted failure belongs to the SAME run (the key never moves)")
			if attempt <= sandboxInfraRetries {
				// No run boundary: the episode is the only thing that can explain
				// the count. (These hold only while the Loop is still alive.)
				Expect(got.Status.Iteration).To(Equal(bootstrap.Status.Iteration))
				Expect(got.Status.DesiredPhase).To(Equal(bootstrap.Status.DesiredPhase))
				f48eReconcile(r, ns, name) // the pod is gone: recreates the NEXT Sandbox, no decision
				// F48e2: this used to be `Expect(sandboxName(name)).NotTo(BeEmpty())`,
				// which cannot fail — sandboxName is string concatenation, so the
				// assertion was vacuous. Assert what the recycle means instead: the
				// pass after the delete produced a DIFFERENT Sandbox object. The
				// `f48eSandbox` call below fails if there is no Sandbox at all, and
				// the UID is the apiserver's, not a name we constructed.
				recreated := f48eSandbox(ns, name)
				Expect(recreated.UID).NotTo(Equal(sb.UID),
					"the recycle deleted the failed Sandbox and created a new one (a new UID)")
			}
		}

		Expect(seen).To(HaveLen(int(sandboxInfraRetries + 1)))
		Expect(uniqueSandboxUIDs(seen)).To(HaveLen(len(seen)),
			"three distinct Sandbox UIDs: the operator recreated it each time")
		Expect(got.Status.Phase).To(Equal(cov.LoopPhaseFailed))
		failed := findConditionFn(got.Status.Conditions, string(cov.LoopPhaseFailed))
		Expect(failed).NotTo(BeNil())
		Expect(failed.Reason).To(Equal(sandboxInfraFailedCondition))

		By("the retry Event names each attempt once (the F48b defect re-emitted 'attempt 1 of 3' forever)")
		Expect(f48eRetryAttempts(rec)).To(Equal(map[int]int{1: 1, 2: 1}))
	})

	It("B: a stale pod is neither counted again nor treated as a reset", func() {
		ns := f48eNS("f48e-stale")
		const name = "f48e-b"
		rec := record.NewFakeRecorder(64)
		r := f48eReconciler(rec)
		f48eCreateLoop(ns, name)
		f48ePrimeProxy(r, f48eGet(ns, name))

		f48eReconcile(r, ns, name) // bootstrap: Sandbox #1
		first := f48ePlantFailedPod(ns, name)
		f48eReconcile(r, ns, name) // counted: attempt 1, then the Sandbox is deleted
		Expect(f48eGet(ns, name).Status.Agent.InfraAttempts).To(Equal(int32(1)))

		By("the previous cycle's pod is still present when the operator recreates the Sandbox")
		// envtest runs no GC, so the Failed pod owned by Sandbox #1 survives the
		// delete; on a real cluster it lingers too (background propagation),
		// which is the window the F14 guard exists for.
		Expect(string(first.UID)).NotTo(BeEmpty())
		f48eReconcile(r, ns, name) // recreates Sandbox #2 with the stale pod readable
		stale := f48eGet(ns, name)
		Expect(stale.Status.Agent.InfraAttempts).To(Equal(int32(1)),
			"a pod not controlled by the CURRENT Sandbox is no decision: not counted again")
		Expect(stale.Status.Agent.InfraSandboxUID).To(Equal(string(first.UID)))
		Expect(stale.Status.Phase).NotTo(Equal(cov.LoopPhaseFailed))

		By("a fresh failure from the new Sandbox is attempt 2")
		f48ePlantFailedPod(ns, name) // deletes the stale pod, plants one owned by Sandbox #2
		f48eReconcile(r, ns, name)
		second := f48eGet(ns, name)
		Expect(second.Status.Agent.InfraAttempts).To(Equal(int32(2)),
			"the UID guard skips a re-read; it does not reset the count")
		Expect(second.Status.Agent.InfraEpisode).To(Equal(sandboxRunKey(second)))
	})

	// T-146 (I120 c): the grace of a CreateContainerConfigError runs from the
	// first time the operator saw it on this pod, not from the pod's creation.

	// t146Waiting is a Pending pod whose agent container waits for this reason.
	t146Waiting := func(reason string) corev1.PodStatus {
		return corev1.PodStatus{
			Phase: corev1.PodPending,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "agent",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: `secret "x" not found`}}}},
		}
	}
	t146SetPodStatus := func(ns, name string, status corev1.PodStatus) {
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: sandboxName(name)}, pod)).To(Succeed())
		pod.Status = status
		Expect(k8sClient.SubResource("status").Update(ctx, pod)).To(Succeed())
	}
	t146Attempts := func(loop *cov.Loop) int32 {
		if loop.Status.Agent == nil {
			return 0
		}
		return loop.Status.Agent.InfraAttempts
	}
	// t146Setup returns a Loop with its first Sandbox, and a reconciler whose
	// clock is moved with *clock. The clock starts 10 minutes ahead, so every
	// pod is far older than the grace when the operator first looks at it.
	t146Setup := func(prefix, name string) (string, *LoopReconciler, *time.Time, *record.FakeRecorder) {
		ns := f48eNS(prefix)
		rec := record.NewFakeRecorder(64)
		r := f48eReconciler(rec)
		f48eCreateLoop(ns, name)
		f48ePrimeProxy(r, f48eGet(ns, name))
		f48eReconcile(r, ns, name) // bootstrap: Sandbox #1
		clock := new(time.Time)
		*clock = time.Now().Add(10 * time.Minute)
		r.now = func() metav1.Time { return metav1.NewTime(*clock) }
		return ns, r, clock, rec
	}

	It("T-146: a config error that just appeared on an old pod decides nothing, and counts after 60 s, also across an operator restart", func() {
		const name = "t146-a"
		ns, r, clock, rec := t146Setup("t146-grace", name)

		By("the pod is old and in progress")
		sb := f48ePlantPod(ns, name, t146Waiting("PodInitializing"))
		f48eReconcile(r, ns, name)
		Expect(t146Attempts(f48eGet(ns, name))).To(BeZero())

		By("the error appears now")
		t146SetPodStatus(ns, name, t146Waiting(sandboxConfigErrorReason))
		f48eReconcile(r, ns, name)
		got := f48eGet(ns, name)
		Expect(t146Attempts(got)).To(BeZero(), "the error is new: no decision")
		Expect(conditionTruePresent(got, cov.AgentFailedCondition)).To(BeFalse())
		Expect(f48eSandbox(ns, name).UID).To(Equal(sb.UID), "the Sandbox is not recreated")
		Expect(got.Status.Agent).NotTo(BeNil())
		Expect(got.Status.Agent.ConfigErrorSince).NotTo(BeNil(), "the first time is saved in the status")
		first := got.Status.Agent.ConfigErrorSince.DeepCopy()
		Expect(first.Unix()).To(Equal(clock.Unix()))

		By("one second before the grace ends")
		*clock = first.Add(sandboxConfigErrorGrace - time.Second)
		f48eReconcile(r, ns, name)
		got = f48eGet(ns, name)
		Expect(t146Attempts(got)).To(BeZero())
		Expect(got.Status.Agent.ConfigErrorSince.Equal(first)).To(BeTrue(), "a later look does not move the first time")

		By("the operator restarts, and the grace ends")
		*clock = first.Add(sandboxConfigErrorGrace)
		restarted := f48eReconciler(rec)
		restarted.now = r.now
		f48eReconcile(restarted, ns, name)
		got = f48eGet(ns, name)
		Expect(t146Attempts(got)).To(Equal(int32(1)), "60 s after the first time the error counts")
		Expect(got.Status.Agent.InfraSandboxUID).To(Equal(string(sb.UID)))
		Expect(f48eRetryAttempts(rec)).To(Equal(map[int]int{1: 1}))
	})

	It("T-146: a new pod and an error that came back each start a new grace", func() {
		const name = "t146-b"
		ns, r, clock, _ := t146Setup("t146-new", name)
		f48ePlantPod(ns, name, t146Waiting(sandboxConfigErrorReason))
		f48eReconcile(r, ns, name)
		firstUID := f48eGet(ns, name).Status.Agent.ConfigErrorPodUID
		Expect(firstUID).NotTo(BeEmpty())

		By("another pod of the same Sandbox has the error, 61 s later")
		*clock = clock.Add(sandboxConfigErrorGrace + time.Second)
		f48ePlantPod(ns, name, t146Waiting(sandboxConfigErrorReason))
		f48eReconcile(r, ns, name)
		got := f48eGet(ns, name)
		Expect(t146Attempts(got)).To(BeZero(), "the old pod's time does not count for the new pod")
		Expect(got.Status.Agent.ConfigErrorPodUID).NotTo(Equal(firstUID))
		Expect(got.Status.Agent.ConfigErrorSince.Unix()).To(Equal(clock.Unix()))

		By("the error goes away")
		*clock = clock.Add(30 * time.Second)
		t146SetPodStatus(ns, name, t146Waiting("PodInitializing"))
		f48eReconcile(r, ns, name)
		got = f48eGet(ns, name)
		Expect(got.Status.Agent.ConfigErrorSince).To(BeNil())
		Expect(got.Status.Agent.ConfigErrorPodUID).To(BeEmpty())

		By("it comes back on the same pod, more than 60 s after the first time")
		*clock = clock.Add(sandboxConfigErrorGrace)
		t146SetPodStatus(ns, name, t146Waiting(sandboxConfigErrorReason))
		f48eReconcile(r, ns, name)
		Expect(t146Attempts(f48eGet(ns, name))).To(BeZero(), "an error that came back gets a new grace")

		By("and it counts when it stays")
		*clock = clock.Add(sandboxConfigErrorGrace)
		f48eReconcile(r, ns, name)
		Expect(t146Attempts(f48eGet(ns, name))).To(Equal(int32(1)))
	})

	It("T-146: an old FailedMount Event does not fail a pod whose config error is new", func() {
		const name = "t146-m"
		ns, r, _, _ := t146Setup("t146-mount", name)
		f48ePlantPod(ns, name, t146Waiting(sandboxConfigErrorReason))
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: sandboxName(name)}, pod)).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Namespace: ns, Name: "t146-failedmount"},
			InvolvedObject: corev1.ObjectReference{Kind: eventKindPod, Namespace: ns, Name: pod.Name, UID: pod.UID},
			Type:           corev1.EventTypeWarning, Reason: "FailedMount", Message: "a mount that worked later",
			LastTimestamp: metav1.Now(),
		})).To(Succeed())

		f48eReconcile(r, ns, name)
		Expect(t146Attempts(f48eGet(ns, name))).To(BeZero(), "the kubelet configures containers only after the mounts")

		By("control: the same Event does fail the pod when there is no config error")
		t146SetPodStatus(ns, name, t146Waiting("ContainerCreating"))
		f48eReconcile(r, ns, name)
		Expect(t146Attempts(f48eGet(ns, name))).To(Equal(int32(1)))
	})

	It("T-146: three attempts that end in a config error fail the Loop, through real recreates", func() {
		const name = "t146-c"
		ns, r, clock, rec := t146Setup("t146-bound", name)
		var seen []types.UID
		for attempt := int32(1); attempt <= sandboxInfraRetries+1; attempt++ {
			sb := f48ePlantPod(ns, name, t146Waiting(sandboxConfigErrorReason))
			seen = append(seen, sb.UID)
			f48eReconcile(r, ns, name)
			got := f48eGet(ns, name)
			Expect(t146Attempts(got)).To(Equal(attempt-1), "each new pod gets its own grace")
			Expect(got.Status.Phase).NotTo(Equal(cov.LoopPhaseFailed))

			*clock = clock.Add(sandboxConfigErrorGrace)
			f48eReconcile(r, ns, name) // counts, and deletes the Sandbox or fails the Loop
			Expect(t146Attempts(f48eGet(ns, name))).To(Equal(attempt))
			if attempt <= sandboxInfraRetries {
				f48eReconcile(r, ns, name) // recreates the Sandbox
			}
		}
		Expect(uniqueSandboxUIDs(seen)).To(HaveLen(int(sandboxInfraRetries + 1)))
		got := f48eGet(ns, name)
		Expect(got.Status.Phase).To(Equal(cov.LoopPhaseFailed))
		failed := findConditionFn(got.Status.Conditions, string(cov.LoopPhaseFailed))
		Expect(failed).NotTo(BeNil())
		Expect(failed.Reason).To(Equal(sandboxInfraFailedCondition))
		Expect(failed.Message).To(ContainSubstring(`secret "x" not found`))
		Expect(f48eRetryAttempts(rec)).To(Equal(map[int]int{1: 1, 2: 1}))
	})
})

// uniqueSandboxUIDs returns the distinct UIDs in order-independent form (a
// recreate assertion for spec A).
func uniqueSandboxUIDs(uids []types.UID) []types.UID {
	seen := map[types.UID]struct{}{}
	var out []types.UID
	for _, u := range uids {
		if _, ok := seen[u]; ok {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	return out
}
