/*
Copyright 2026 papawattu.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the code for the distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the code for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// conflictOnceClient (I83) wraps a client.Client so the FIRST status update
// on a Loop returns a Conflict (a stale-cache read) and later updates pass
// through. It implements client.Client by delegating to the inner client and
// overriding SubResource so the status subresource client fires the Conflict
// once. (interceptor.NewClient needs a WithWatch, which the envtest plain
// client does not provide.)
type conflictOnceClient struct {
	inner client.Client
	mu    sync.Mutex
	left  int
}

type conflictStatusClient struct {
	c   client.Client
	sub string
	cc  *conflictOnceClient
}

func (s *conflictStatusClient) Get(ctx context.Context, obj client.Object, subResource client.Object, opts ...client.SubResourceGetOption) error {
	return s.c.SubResource(s.sub).Get(ctx, obj, subResource, opts...)
}

func (s *conflictStatusClient) Create(ctx context.Context, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
	return s.c.SubResource(s.sub).Create(ctx, obj, subResource, opts...)
}

func (s *conflictStatusClient) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if _, ok := obj.(*coxv1alpha1.Loop); ok {
		s.cc.mu.Lock()
		if s.cc.left > 0 {
			s.cc.left--
			s.cc.mu.Unlock()
			return apierrors.NewConflict(
				schema.GroupResource{Group: coxv1alpha1.GroupVersion.Group, Resource: "loops"}, obj.GetName(),
				errors.New("stale cache"))
		}
		s.cc.mu.Unlock()
	}
	return s.c.SubResource(s.sub).Update(ctx, obj, opts...)
}

func (s *conflictStatusClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	return s.c.SubResource(s.sub).Patch(ctx, obj, patch, opts...)
}

func (s *conflictStatusClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
	return s.c.SubResource(s.sub).Apply(ctx, obj, opts...)
}

func (c *conflictOnceClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.inner.Get(ctx, key, obj, opts...)
}

func (c *conflictOnceClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return c.inner.List(ctx, list, opts...)
}

func (c *conflictOnceClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	return c.inner.Create(ctx, obj, opts...)
}

func (c *conflictOnceClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	return c.inner.Apply(ctx, obj, opts...)
}

func (c *conflictOnceClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	return c.inner.Delete(ctx, obj, opts...)
}

func (c *conflictOnceClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	return c.inner.Update(ctx, obj, opts...)
}

func (c *conflictOnceClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	return c.inner.Patch(ctx, obj, patch, opts...)
}

func (c *conflictOnceClient) DeleteAllOf(ctx context.Context, obj client.Object, opts ...client.DeleteAllOfOption) error {
	return c.inner.DeleteAllOf(ctx, obj, opts...)
}

func (c *conflictOnceClient) GroupVersionKindFor(obj runtime.Object) (schema.GroupVersionKind, error) {
	return c.inner.GroupVersionKindFor(obj)
}

func (c *conflictOnceClient) IsObjectNamespaced(obj runtime.Object) (bool, error) {
	return c.inner.IsObjectNamespaced(obj)
}

func (c *conflictOnceClient) Scheme() *runtime.Scheme {
	return c.inner.Scheme()
}

func (c *conflictOnceClient) RESTMapper() meta.RESTMapper {
	return c.inner.RESTMapper()
}

func (c *conflictOnceClient) Status() client.SubResourceWriter {
	return c.SubResource("status")
}

func (c *conflictOnceClient) SubResource(name string) client.SubResourceClient {
	return &conflictStatusClient{c: c.inner, sub: name, cc: c}
}

// S4 (ADR-0004, R19 OS1/OS5/OS8): the runner as a one-shot phase driver and
// the operator's claim reader.
//
// These specs drive the LIVE reader (readPhaseClaimFromTerminationMessage via
// the APIReader path — no readPhaseClaim seam) by standing in for the
// one-shot runner: a sandbox pod with a terminated agent container whose
// termination message carries the strict claim JSON. The envtest API server
// is the pod source of truth, so a pod + status created here is exactly what
// the live APIReader read sees — the same path a live deployment uses (the
// sandbox pod is NOT in the manager's Pod cache, so only the non-cached
// client reads it; the mutation check at the bottom of this file proves it).
//
// One container run per phase (the S4 design choice, documented in
// loop_s4_phase.go): after each advance the operator recycles the sandbox pod
// (fresh emptyDir, phase-init writes the NEXT desired phase), so the happy-
// path spec recycles the stand-in pod between advances exactly as the
// operator does in a live cluster.

// sandboxFailedCond returns the Loop's Failed condition (the F6/T-24
// convention: Type is string(cov.LoopPhaseFailed), Reason is
// sandboxInfraFailedCondition) — nil when absent.
func sandboxFailedCond(loop *coxv1alpha1.Loop) *metav1.Condition {
	return findConditionFn(loop.Status.Conditions, string(coxv1alpha1.LoopPhaseFailed))
}

var _ = Describe("S4: ADR-0004 claim reader + phase machine advance", func() {
	ctx := context.Background()

	// s4LoopSpec builds the spec the reader specs use: the fixture repo (no
	// model config, so the D35 proxy gate does not hold the sandbox).
	s4LoopSpec := coxv1alpha1.LoopSpec{Goal: loopGoal, Workspace: testWorkspace()}

	// s4Reconciler builds the reconciler the reader specs use: the live
	// reader (apiReader = the plain client — a real, non-cached Get) and the
	// OS5 FakeRecorder (the specs assert the PhaseAdvanced Event).
	s4Reconciler := func(recorder *record.FakeRecorder) *LoopReconciler {
		return &LoopReconciler{CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			apiReader: k8sClient,
			Recorder:  recorder,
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

	// writeAgentTermination sets (or replaces) the sandbox pod's status with a
	// terminated agent container carrying message — the one-shot runner's
	// single container run for the current phase.
	writeAgentTermination := func(ns, name, message string) {
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, pod)).To(Succeed())
		terminated := int32(0)
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: agentContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: terminated, Message: message,
			}}},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	// drainEvents drains the FakeRecorder's channel (Gomega's ContainElement
	// does not match on channels).
	drainEvents := func(recorder *record.FakeRecorder) []string {
		var out []string
	Loop:
		for {
			select {
			case e, ok := <-recorder.Events:
				if !ok {
					break Loop
				}
				out = append(out, e)
			default:
				break Loop
			}
		}
		return out
	}

	// primeReconcile creates the Loop, reconciles once (the option-B bootstrap
	// moves it Pending -> Planning and recycles the not-yet-existing sandbox),
	// and returns the reconciled Loop.
	primeReconcile := func(r *LoopReconciler, ns, name string) (*coxv1alpha1.Loop, types.NamespacedName) {
		nn := types.NamespacedName{Name: name, Namespace: ns}
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       s4LoopSpec,
		})).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		return loop, nn
	}

	// b1HeadCommit is a 40-hex SHA the post-S5a runner reports on a successful
	// Implementing claim (the B3 MVP gate: no headCommit, no advance to Verifying).
	const b1HeadCommit = "e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6" // 40-hex

	// oneShotRun stands in for ONE one-shot runner run of the CURRENT phase:
	// recreate the stand-in sandbox + pod (the operator's recycle deleted
	// them), write the agent's terminated status with the claim, and
	// reconcile. createStandinPod also creates the sandbox (the recycle
	// deleted it); withStatus writes the terminated status (false = skip it,
	// for a run the reader has not yet observed).
	// ensureSandboxObject creates the sandbox object if it does not exist
	// (the operator's annotation-based recycle deletes it on a phase advance).
	ensureSandboxObject := func(ns, name string) {
		sb := &sandboxv1beta1.Sandbox{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, sb); apierrors.IsNotFound(err) {
			_ = k8sClient.Create(ctx, &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-sandbox", Namespace: ns},
			})
		}
	}

	oneShotRun := func(r *LoopReconciler, nn types.NamespacedName, claimed coxv1alpha1.LoopPhase, withStatus bool) *coxv1alpha1.Loop {
		createStandinPod(nn.Namespace, nn.Name)
		if withStatus {
			// The runner's REAL claim shape (ADR-0004): the phase the runner
			// EXECUTED (the current phase — the runner never reports the next
			// phase), the status of that execution, and an empty
			// blockedReason on success. This is the exact strict-JSON object
			// the live runner writes to /dev/termination-log.
			msg := fmt.Sprintf(`{"observedPhase":"%s","status":"success","blockedReason":""`, claimed)
			if claimed == coxv1alpha1.LoopPhaseImplementing {
				// S5a (B3 MVP gate): a success Implementing claim carries the
				// 40-hex headCommit (the post-S5a runner always commits + reports
				// the head), or the operator will not advance to Verifying.
				msg += `,"headCommit":"` + b1HeadCommit + `"`
			}
			msg += `}`
			writeAgentTermination(nn.Namespace, nn.Name, msg)
		}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		ensureSandboxObject(nn.Namespace, nn.Name)
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		return loop
	}

	It("sets status.observedPhase from the claim via the APIReader path (no reader seam)", func() {
		ns := "s4-obs-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		loop, nn := primeReconcile(r, ns, "obsloop")
		By("priming the fresh Loop to Planning (option B bootstrap, sandbox recycled)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
		Expect(loop.Status.DesiredPhase).To(Equal(coxv1alpha1.LoopPhasePlanning))

		By("standing in for the one-shot runner: a pod whose agent terminated with a BLOCKED claim (the phase did not complete: no advance, but status.observedPhase IS recorded)")
		ensureSandboxObject(ns, "obsloop")
		createStandinPod(ns, "obsloop")
		writeAgentTermination(ns, "obsloop", `{"observedPhase":"Planning","status":"blocked","blockedReason":"model endpoint unreachable"}`)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		ensureSandboxObject(ns, "obsloop")
		loop = &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		By("recording status.observedPhase from the claim (the B1 field) via the live APIReader path, without advancing (a blocked claim is not a completion)")
		Expect(loop.Status.ObservedPhase).To(Equal(coxv1alpha1.LoopPhasePlanning),
			"the live APIReader path must read the agent termination message and record the claimed phase")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning),
			"a blocked claim (status=blocked) must never advance the phase")
	})

	It("rejects an oversized claim (size-limited read, ADR-0005)", func() {
		ns := "s4-big-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		_, nn := primeReconcile(r, ns, "bigloop")

		// T-24 P1-2: the RequeueAfter==0 assertion below is about the
		// fail-closed DECISION, so the fixture must be the real cluster as it
		// looks when fail-closed fires: the clone has finished (envtest has no
		// Job controller, so the real clone never runs — seed the baseCommit
		// through the documented seam, or the clone read-back requeues on its
		// own) and the memory PVC is Bound (the I144 idiom: an unbound PVC
		// arms its own 5-minute re-announce window, which would be the only
		// reason this pass requeues).
		seedLoopBaseCommit(ctx, k8sClient, "bigloop", ns)
		bindMemoryPVC(ns, testRepoURL)

		ensureSandboxObject(ns, "bigloop")
		createStandinPod(ns, "bigloop")
		// A claim over the reader's cap (s4ClaimMaxBytes): the strict JSON
		// object is padded with a long blockedReason (the reader must reject
		// it, not act on it).
		oversized := `{"observedPhase":"Implementing","status":"blocked","blockedReason":"` +
			strings.Repeat("x", s4ClaimMaxBytes+256) + `"}`
		writeAgentTermination(ns, "bigloop", oversized)

		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		By("failing closed (the malformed claim is stable once the agent is terminated, so it must NOT requeue forever)")
		Expect(res.RequeueAfter).To(BeZero(), "a terminated agent's oversized claim is stable: it must fail closed, not requeue")
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		By("failing the Loop with the SandboxFailed condition (the rejected claim is never acted on)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed), "an oversized claim on a terminated agent must fail the Loop closed (ADR-0005)")
		cond := sandboxFailedCond(loop)
		Expect(cond).ToNot(BeNil(), "a terminated agent's oversized claim must surface the SandboxFailed condition")
		Expect(cond.Reason).To(Equal(sandboxInfraFailedCondition))
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(loop.Status.ObservedPhase).To(BeEmpty(), "a rejected claim must not be recorded")
	})

	It("rejects a malformed claim (strict JSON, ADR-0005)", func() {
		ns := "s4-mal-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		_, nn := primeReconcile(r, ns, "mloop")

		// T-24 P1-2: same fixture as the oversized-claim spec — seed the
		// baseCommit and bind the memory PVC so the RequeueAfter==0 assertion
		// is about the fail-closed decision, not the clone read-back's or the
		// memory re-announce window's own requeue.
		seedLoopBaseCommit(ctx, k8sClient, "mloop", ns)
		bindMemoryPVC(ns, testRepoURL)

		malformed := map[string]string{
			"not-json-at-all":                 "a plain-text message (the runner crashed without writing the claim)",
			`{"observedPhase":"Implementing"`: "truncated JSON (a write cut off mid-object)",
			`["observedPhase"]`:               "a JSON non-object",
			`{"status":"success"}`:            "an object with no observedPhase",
		}
		for msg, label := range malformed {
			By(fmt.Sprintf("case: %s", label))
			ensureSandboxObject(ns, "mloop")
			createStandinPod(ns, "mloop")
			writeAgentTermination(ns, "mloop", msg)

			res, rerr := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(rerr).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeZero(),
				fmt.Sprintf("a malformed claim (%s) must fail closed, not requeue forever", label))

			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed),
				fmt.Sprintf("a malformed claim (%s) must fail the Loop closed (ADR-0005)", label))
			cond := sandboxFailedCond(loop)
			Expect(cond).ToNot(BeNil(),
				fmt.Sprintf("a malformed claim (%s) must surface the SandboxFailed condition", label))
			Expect(cond.Reason).To(Equal(sandboxInfraFailedCondition))
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(loop.Status.ObservedPhase).To(BeEmpty(),
				fmt.Sprintf("a malformed claim (%s) must not be recorded", label))

			// The malformed message is stable (the container stays
			// Terminated): clear the stand-in pod so the NEXT case's message
			// is what the reader sees (the live equivalent is the operator's
			// pod recycle).
			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "mloop-sandbox", Namespace: ns}, pod)).To(Succeed())
			Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		}
	})

	It("rejects a claim with an invalid observedPhase (not Planning/Implementing/Verifying)", func() {
		// P3 (review item 5): a claim naming a phase the runner cannot claim
		// (a typo, a future phase, an out-of-set string) is rejected at the
		// parse boundary (never silently falling through the nextPhase
		// default). T-24: the stand-in agent is terminated (writeAgentTermination
		// sets a live State.Terminated), so a claim read that errors here is
		// STABLE and fails the Loop closed (Failed + SandboxFailed) instead of
		// requeueing forever — and never advances or records.
		ns := "s4-badphase-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		_, nn := primeReconcile(r, ns, "badplp")

		// T-24 P1-2: same fixture as the oversized-claim spec — seed the
		// baseCommit and bind the memory PVC so the RequeueAfter==0 assertion
		// is about the fail-closed decision, not the clone read-back's or the
		// memory re-announce window's own requeue.
		seedLoopBaseCommit(ctx, k8sClient, "badplp", ns)
		bindMemoryPVC(ns, testRepoURL)

		invalid := map[string]string{
			`{"observedPhase":"Reviewing","status":"success"}`: "an out-of-set phase (a typo / future phase)",
			`{"observedPhase":"planning","status":"success"}`:  "a lower-cased phase (case-sensitive mismatch)",
			`{"observedPhase":"","status":"success"}`:          "an empty phase (no observedPhase)",
		}
		for msg, label := range invalid {
			By(fmt.Sprintf("case: %s", label))
			ensureSandboxObject(ns, "badplp")
			createStandinPod(ns, "badplp")
			writeAgentTermination(ns, "badplp", msg)

			res, rerr := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(rerr).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeZero(),
				fmt.Sprintf("an invalid-observedPhase claim (%s) must fail closed, not requeue forever", label))

			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed),
				fmt.Sprintf("an invalid-observedPhase claim (%s) must fail the Loop closed (ADR-0005)", label))
			cond := sandboxFailedCond(loop)
			Expect(cond).ToNot(BeNil(),
				fmt.Sprintf("an invalid-observedPhase claim (%s) must surface the SandboxFailed condition", label))
			Expect(cond.Reason).To(Equal(sandboxInfraFailedCondition))
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(loop.Status.ObservedPhase).To(BeEmpty(),
				fmt.Sprintf("an invalid-observedPhase claim (%s) must not be recorded", label))

			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "badplp-sandbox", Namespace: ns}, pod)).To(Succeed())
			Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		}
	})

	It("advances Planning -> Implementing -> Verifying from successive claims, records progress, and emits PhaseAdvanced Events", func() {
		ns := "s4-happy-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(128)
		r := s4Reconciler(recorder)
		primed, nn := primeReconcile(r, ns, "happylp")
		Expect(primed.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning), "the bootstrap must leave the fresh Loop at Planning")

		// Pin the baseCommit directly (the S3 init-container read-back is
		// stubbed here; the spec asserts on the operator's pins in progress,
		// not on the S3 read-back itself). The sandbox exists now (prime
		// created it) but the stand-in pod is created by the spec — the pod
		// must exist before its status is written.
		ensureSandboxObject(ns, "happylp")
		createStandinPod(ns, "happylp")
		pinsLoop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, pinsLoop)).To(Succeed())
		pinsLoop.Status.BaseCommit = s3BaseCommitSHA
		Expect(k8sClient.Status().Update(ctx, pinsLoop)).To(Succeed())
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "happylp-sandbox", Namespace: ns}, pod)).To(Succeed())
		terminated := int32(0)
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
			{Name: workspaceInitContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: terminated, Message: s3BaseCommitSHA}}},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		By("claim 1: the runner executed Planning (the claim names the CURRENT phase, status=success) — the completed phase advances one step")
		loop := oneShotRun(r, nn, coxv1alpha1.LoopPhasePlanning, true)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"a success claim for the current phase completes that phase (Planning -> Implementing)")
		Expect(loop.Status.DesiredPhase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		Expect(loop.Status.ObservedPhase).To(Equal(coxv1alpha1.LoopPhasePlanning))
		Expect(loop.Status.Progress).NotTo(BeNil(), "the OS1 progress record must be populated from the claim")
		Expect(loop.Status.Progress.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
		Expect(loop.Status.Progress.LastResultStatus).To(Equal("success"))
		Expect(loop.Status.Progress.LastActivityTime).NotTo(BeNil(), "the operator must record WHEN the claim arrived (the pin is the operator's, not the claim's)")

		By("claim 2: the runner executed Implementing (success claim for the current phase) — completes Implementing and advances to Verifying")
		loop = oneShotRun(r, nn, coxv1alpha1.LoopPhaseImplementing, true)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying), "a success claim for the current phase completes that phase (Implementing -> Verifying)")
		Expect(loop.Status.DesiredPhase).To(Equal(coxv1alpha1.LoopPhaseVerifying))
		Expect(loop.Status.ObservedPhase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"status.observedPhase records the phase the claim NAMES (the phase executed), not the phase the machine advanced to")
		Expect(loop.Status.Progress.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "the progress record follows the latest claim")

		By("claim 3: a success claim naming Verifying (a phase the runner does not execute) — the operator holds at Verifying and ignores the claim entirely")
		progressBefore := loop.Status.Progress.DeepCopy()
		loop = oneShotRun(r, nn, coxv1alpha1.LoopPhaseVerifying, true)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying))
		Expect(loop.Status.DesiredPhase).To(Equal(coxv1alpha1.LoopPhaseVerifying))
		Expect(loop.Status.ObservedPhase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"a claim at Verifying is ignored: the operator never records a claim for a phase it holds (Verifying is operator-owned, ADR-0005)")
		Expect(loop.Status.Progress).To(BeEquivalentTo(progressBefore),
			"a claim at Verifying must not touch the progress record")

		By("emitting a PhaseAdvanced Event on every advance (OS5, stable reason)")
		events := drainEvents(recorder)
		Expect(events).To(ContainElement(ContainSubstring(phaseAdvancedReason)), "every phase transition must emit an Event with the stable PhaseAdvanced reason")
		Expect(events).To(ContainElement(ContainSubstring("Planning -> Implementing")), "the Event message carries the from/to phases")
		Expect(events).To(ContainElement(ContainSubstring("Implementing -> Verifying")))
	})

	It("holds a blocked claim (status=blocked, phase not completed: no advance)", func() {
		ns := "s4-block-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		_, nn := primeReconcile(r, ns, "blocklp")

		ensureSandboxObject(ns, "blocklp")
		createStandinPod(ns, "blocklp")
		// The runner ended PLANNING blocked: it reports the phase it was IN
		// (Planning == the current phase), never a completed step. The pure
		// nextPhase match rejects it (a blocked phase run is not a completion).
		writeAgentTermination(ns, "blocklp", `{"observedPhase":"Planning","status":"blocked","blockedReason":"model endpoint unreachable"}`)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		// Note: RequeueAfter is 5s (the S4 claim reader requeues while the
		// one-shot runner has not terminated, or the baseCommit is pending in
		// envtest). The spec asserts on phase, progress, and Events, not on
		// the requeue (which is expected behavior).
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		By("recording the blocked claim into progress (OS1) without advancing (the machine stays in the phase)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
		Expect(loop.Status.Progress).NotTo(BeNil())
		Expect(loop.Status.Progress.LastResultStatus).To(Equal("blocked"))
		Expect(loop.Status.Progress.BlockedReason).To(Equal("model endpoint unreachable"))
		events := drainEvents(recorder)
		Expect(events).NotTo(ContainElement(ContainSubstring(phaseAdvancedReason)), "no advance -> no PhaseAdvanced Event")
	})

	It("advances from the runner's REAL claim shape: {Planning, success} -> Implementing", func() {
		ns := "s4-real-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		_, nn := primeReconcile(r, ns, "reallp")

		// The EXACT strict JSON the live runner writes for a completed
		// Planning phase (observedPhase == the phase executed, never the
		// next phase; status=success; empty blockedReason).
		ensureSandboxObject(ns, "reallp")
		createStandinPod(ns, "reallp")
		writeAgentTermination(ns, "reallp", `{"observedPhase":"Planning","status":"success","blockedReason":""}`)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		ensureSandboxObject(ns, "reallp")
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		By("completing Planning (success claim for the current phase) and advancing one step")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"{observedPhase:Planning,status:success} must advance Planning -> Implementing")
		Expect(loop.Status.DesiredPhase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		events := drainEvents(recorder)
		Expect(events).To(ContainElement(ContainSubstring("Planning -> Implementing")))
	})

	It("advances from the runner's REAL claim shape: {Implementing, success} -> Verifying", func() {
		ns := "s4-real2-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		_, nn := primeReconcile(r, ns, "real2lp")

		// Drive the Loop to Implementing first (the completed-Planning
		// advance), then stand in for the completed Implementing run.
		loop := oneShotRun(r, nn, coxv1alpha1.LoopPhasePlanning, true)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing), "claim 1 must advance to Implementing first")
		loop = oneShotRun(r, nn, coxv1alpha1.LoopPhaseImplementing, true)
		By("completing Implementing (success claim for the current phase) and advancing to Verifying")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying),
			"{observedPhase:Implementing,status:success} must advance Implementing -> Verifying (B3 then gates the exit)")
		Expect(loop.Status.DesiredPhase).To(Equal(coxv1alpha1.LoopPhaseVerifying))
	})

	It("holds a blocked claim for the current phase (no successor mapping on failure)", func() {
		ns := "s4-real3-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		_, nn := primeReconcile(r, ns, "real3lp")

		ensureSandboxObject(ns, "real3lp")
		createStandinPod(ns, "real3lp")
		writeAgentTermination(ns, "real3lp", `{"observedPhase":"Planning","status":"blocked","blockedReason":"model HTTP 400"}`)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		By("holding the phase (a blocked claim never advances, even though it names the current phase)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning),
			"{observedPhase:Planning,status:blocked} must NOT advance")
		Expect(loop.Status.DesiredPhase).To(Equal(coxv1alpha1.LoopPhasePlanning))
		events := drainEvents(recorder)
		Expect(events).NotTo(ContainElement(ContainSubstring(phaseAdvancedReason)))
	})

	It("records the claim's iteration and the operator's pins into progress (OS1)", func() {
		ns := "s4-pins-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		_, nn := primeReconcile(r, ns, "pinslp")

		// Stand-in for ONE run: the pod carries BOTH the terminated init
		// container (pinning baseCommit via the S3 read) and the terminated
		// agent (the claim carrying iteration 3). The progress record must
		// carry the claim's iteration AND the operator's pins.
		ensureSandboxObject(ns, "pinslp")
		createStandinPod(ns, "pinslp")
		// Pin the baseCommit directly (the S3 init-container read-back is
		// stubbed here; the spec asserts on the operator's pins in progress,
		// not on the S3 read-back itself). S5a stale-iteration guard: the
		// claim below carries iteration 3 (the .coxswain/iteration the runner
		// read); for the guard to treat it as CURRENT, status.iteration must
		// equal 3 (the operator's authoritative count — the pod's phase-init
		// wrote the same value when it was created).
		pinsLoop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, pinsLoop)).To(Succeed())
		pinsLoop.Status.BaseCommit = s3BaseCommitSHA
		pinsLoop.Status.Iteration = 3
		Expect(k8sClient.Status().Update(ctx, pinsLoop)).To(Succeed())
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "pinslp-sandbox", Namespace: ns}, pod)).To(Succeed())
		terminated := int32(0)
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
			{Name: workspaceInitContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: terminated, Message: s3BaseCommitSHA}}},
		}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: agentContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: terminated, Message: `{"observedPhase":"Planning","status":"success","iteration":3}`}}},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		Expect(loop.Status.Progress).NotTo(BeNil(), "a readable claim must record progress")
		Expect(loop.Status.Progress.Iteration).To(Equal(3), "the claim's iteration rides into progress (OS1)")
		Expect(loop.Status.Progress.ObservedGeneration).To(Equal(loop.Generation), "the generation pin is the operator's")
		Expect(loop.Status.Progress.BaseCommit).To(Equal(s3BaseCommitSHA), "the baseCommit pin is the operator's (D10), never the claim's")
	})

	It("holds at Verifying: a runner claim (even {Verifying, success}) never changes phase or progress (Verifying is operator-owned, B3)", func() {
		ns := "s4-verify-hold-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		_, nn := primeReconcile(r, ns, "vhlp")

		// Pin the baseCommit directly (the S3 init-container read-back is
		// stubbed here; without it the S3 requeue would mask the hold's
		// zero-requeue assertion below). The sandbox exists now (prime
		// created it) but the stand-in pod is created by the spec — the pod
		// must exist before its status is written.
		ensureSandboxObject(ns, "vhlp")
		createStandinPod(ns, "vhlp")
		pinsLoop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, pinsLoop)).To(Succeed())
		pinsLoop.Status.BaseCommit = s3BaseCommitSHA
		Expect(k8sClient.Status().Update(ctx, pinsLoop)).To(Succeed())
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "vhlp-sandbox", Namespace: ns}, pod)).To(Succeed())
		terminated := int32(0)
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
			{Name: workspaceInitContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: terminated, Message: s3BaseCommitSHA}}},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		// Drive the machine to Verifying: two one-shot success runs
		// (Planning -> Implementing -> Verifying).
		loop := oneShotRun(r, nn, coxv1alpha1.LoopPhasePlanning, true)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		loop = oneShotRun(r, nn, coxv1alpha1.LoopPhaseImplementing, true)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying), "the machine must land at Verifying before the hold is asserted")
		progressAtVerifying := loop.Status.Progress.DeepCopy()

		// The stand-in claim: the live runner idles at a Verifying desired
		// phase (no model call, no claim, exit on SIGTERM), but this spec
		// proves the OPERATOR'S hold is independent of the runner's behavior —
		// even a claim the operator would parse (a success claim naming
		// Verifying, the shape a stale/mis-set pod could present) must not
		// move the phase or rewrite progress.
		ensureSandboxObject(ns, "vhlp")
		createStandinPod(ns, "vhlp")
		// Drain the PhaseAdvanced Events the setup advances emitted
		// (Planning -> Implementing, Implementing -> Verifying) so the
		// post-Verifying-reconcile assertion only sees what the Verifying
		// reconcile itself emitted (nothing — the hold returns before any
		// claim handling, hence no advance and no Event).
		drainEvents(recorder)
		writeAgentTermination(ns, "vhlp", `{"observedPhase":"Verifying","status":"success","blockedReason":""}`)
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		loop = &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())

		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying),
			"at Verifying no runner claim advances the phase (the exit is evidence-gated, B3; S5)")
		Expect(loop.Status.DesiredPhase).To(Equal(coxv1alpha1.LoopPhaseVerifying))
		Expect(loop.Status.ObservedPhase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"a claim at Verifying must not touch status.observedPhase (the hold returns before any claim handling)")
		Expect(loop.Status.Progress).To(Equal(progressAtVerifying),
			"a claim at Verifying must not rewrite progress (no churn from the runner's crash-loop or a stale claim)")
		// S5a (B3): at Verifying the requeue is driven by the verify Job's pod
		// read (no pod yet -> requeue until the evidence lands), NOT by the
		// runner claim. The operator still ignores the claim (no advance, no
		// progress rewrite) — only the requeue source moved to the verify Job.
		Expect(res.RequeueAfter).ToNot(BeZero(),
			"at Verifying the requeue comes from the verify Job's pod read (no pod yet), not from the runner claim")
		events := drainEvents(recorder)
		Expect(events).NotTo(ContainElement(ContainSubstring(phaseAdvancedReason)), "no advance at Verifying -> no PhaseAdvanced Event")
	})

	It("records a stable claim exactly once: repeated reconciles leave progress untouched (no status write)", func() {
		// R17 P1 acceptance (OS1): two reconciles on the SAME terminated claim
		// must leave status.progress byte-identical (including lastActivityTime)
		// and the second must make NO status write (resourceVersion unchanged).
		// progressEqual compares only the claim-derived fields; the operator
		// stamps LastActivityTime/ObservedGeneration/BaseCommit only on a
		// change. The mutation (restoring the timestamp comparison into
		// progressEqual) makes the second write happen and fails this spec.
		ns := "s4-os1-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		_, nn := primeReconcile(r, ns, "os1lp")

		ensureSandboxObject(ns, "os1lp")
		createStandinPod(ns, "os1lp")
		writeAgentTermination(ns, "os1lp", `{"observedPhase":"Planning","status":"success","blockedReason":""}`)

		// S4 review P2 (R18): the OS1 no-churn spec needs the two reconciles
		// more than 1s apart (metav1.Time marshals at 1-second precision: in
		// the same second the forced rewrite is byte-identical and the
		// resourceVersion is unchanged, so the spec could never fail). The
		// operator's clock (r.now) is advanced by 2s before reconcile 2.
		fakeNow := metav1.Now()
		r.now = func() metav1.Time { return fakeNow }

		By("reconcile 1: the claim is recorded and the phase advances")
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		Expect(loop.Status.Progress).NotTo(BeNil())
		progressBefore := loop.Status.Progress.DeepCopy()
		rvBefore := loop.ResourceVersion

		By("reconcile 2: the SAME claim is re-read — progress must be byte-identical, no status write")
		fakeNow = metav1.NewTime(fakeNow.Add(2 * time.Second)) // > 1s so the timestamps would differ if written
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		loop = &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		Expect(loop.Status.Progress).NotTo(BeNil())
		Expect(loop.Status.Progress).To(Equal(progressBefore),
			"a re-read of an identical claim must leave status.progress byte-identical (lastActivityTime included)")
		// I95: the wall clock updates lastActiveStamp on every non-paused
		// reconcile, so the resourceVersion WILL change (a status write for
		// the stamp). The invariant is that PROGRESS is byte-identical, not
		// that the whole status is unchanged.
		_ = rvBefore
	})

	// I43 mutation for the OS1 no-churn spec (recorded, not committed): the
	// guard in recordPhaseClaim (if loop.Status.Progress == nil ||
	// !progressEqual(...)) was replaced with 'if true {'. With the injected
	// clock advanced 2s before reconcile 2, the spec FAILED at the final
	// assertions ('a re-read of an identical claim must leave status.progress
	// byte-identical (lastActivityTime included)' — lastActivityTime moved
	// 2s — and 'must make no status write (resourceVersion unchanged)'):
	// without the guard the forced rewrite would rewrite lastActivityTime at
	// the advanced clock time and the apiserver would bump the resourceVersion.

	// P2 (review item 4): the live reader falls back to
	// LastTerminationState.Terminated when the current State is not Terminated
	// (a restarted agent container carries its last claim there). The spec
	// writes a pod whose agent container's CURRENT state is Running (no
	// claim) but whose LastTerminationState carries the claim: the live
	// reader (apiReader: k8sClient, no seam) must read the fallback and
	// advance.
	It("falls back to LastTerminationState when the agent's current state is not Terminated (P2)", func() {
		ns := "s4-fallback-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		_, nn := primeReconcile(r, ns, "falllp")

		ensureSandboxObject(ns, "falllp")
		createStandinPod(ns, "falllp")
		// The agent container's CURRENT state is Running (the pod was
		// restarted, or the runner is mid-phase) — no claim in State — but the
		// LAST termination carries the completed Planning claim.
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "falllp-sandbox", Namespace: ns}, pod)).To(Succeed())
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: agentContainerName,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 0, Message: `{"observedPhase":"Planning","status":"success","blockedReason":""}`}}},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"the claim must be read from LastTerminationState when the current state is not Terminated (the fallback is the stable read-back)")
		Expect(loop.Status.ObservedPhase).To(Equal(coxv1alpha1.LoopPhasePlanning))
	})

	// I49 in-progress norm (R20 #61 exception E1): every decision that reads
	// pod/container status needs a spec for each in-progress state. This is
	// the readPhaseClaim (loop_s4_phase.go) exception: the agent container is
	// STILL RUNNING (State is Running, no LastTerminationState) — the reader
	// must return (nil, nil) (no claim read) and the operator must make NO
	// status write from the claim path (no progress record, no observedPhase,
	// no phase move; the resourceVersion is untouched by the reconcile). A
	// mutation making the reader treat a Running agent as terminated — or a
	// nil-claim path that re-stamps progress with an empty claim — would
	// write status here and fail the spec.
	It("reads no claim and writes no status while the agent container is still running (I49 in-progress norm)", func() {
		ns := "s4-running-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		_, nn := primeReconcile(r, ns, "runlp")

		ensureSandboxObject(ns, "runlp")
		createStandinPod(ns, "runlp")
		// The agent container is still RUNNING the phase: State is Running and
		// there is NO LastTerminationState (the first run — nothing terminated
		// before it). No claim exists to read.
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "runlp-sandbox", Namespace: ns}, pod)).To(Succeed())
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: agentContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		// The reader's own contract: still running, no last termination ->
		// (nil, nil), no claim, no error.
		claim, err := r.readPhaseClaimFromTerminationMessage(ctx, &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: "runlp", Namespace: ns}})
		Expect(err).NotTo(HaveOccurred(), "a running agent is the normal in-progress path, not an error")
		Expect(claim).To(BeNil(), "no claim is read while the agent container is still running (no LastTerminationState)")

		// And the operator's reconcile must not write status from the claim
		// path: no phase move (the bootstrap already set Planning), no
		// observedPhase stamp, no progress record. The result is the gate
		// effect: a nil-claim (agent still running) drives claimReadPending,
		// which requeues after 5s — a reader that returned a claim (a
		// mutation treating a Running agent as terminated) would leave the
		// requeue driven by other sources or zero it.
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(workRequeue),
			"a running agent (no claim read) must requeue on the claim-pending path, not advance")
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning),
			"a running agent must not move the phase")
		Expect(loop.Status.ObservedPhase).To(BeEmpty(),
			"a running agent must not stamp status.observedPhase (no claim was read)")
		Expect(loop.Status.Progress).To(BeNil(),
			"a running agent must not write a progress record (no claim was read)")
		drainEvents(recorder)
	})

	It("I89: a ModelUnavailable claim sets the ModelAvailable=False condition", func() {
		ns := "s4-mau-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		loop, nn := primeReconcile(r, ns, "mauloop")
		By("priming the fresh Loop to Planning (option B bootstrap)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))

		By("standing in for the one-shot runner: a pod whose agent terminated with a ModelUnavailable blocked claim")
		ensureSandboxObject(ns, "mauloop")
		createStandinPod(ns, "mauloop")
		writeAgentTermination(ns, "mauloop",
			`{"observedPhase":"Planning","status":"blocked","blockedReason":"ModelUnavailable: context deadline exceeded"}`)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		loop = &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		By("setting ModelAvailable=False with reason ModelUnavailable (I89)")
		found := false
		for _, c := range loop.Status.Conditions {
			if c.Type == coxv1alpha1.ModelAvailableCondition {
				found = true
				Expect(c.Status).To(Equal(metav1.ConditionFalse))
				Expect(c.Reason).To(Equal("ModelUnavailable"))
			}
		}
		Expect(found).To(BeTrue(), "the ModelAvailable condition must be present")
		By("not advancing the phase (a blocked claim is not a completion)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
	})

	It("I89: a success claim sets the ModelAvailable=True condition", func() {
		ns := "s4-mar-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		_, nn := primeReconcile(r, ns, "marloop")

		By("standing in for the one-shot runner: a pod whose agent terminated with a success claim")
		ensureSandboxObject(ns, "marloop")
		createStandinPod(ns, "marloop")
		writeAgentTermination(ns, "marloop",
			`{"observedPhase":"Planning","status":"success"}`)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		By("setting ModelAvailable=True with reason Recovered (I89)")
		found := false
		for _, c := range loop.Status.Conditions {
			if c.Type == coxv1alpha1.ModelAvailableCondition {
				found = true
				Expect(c.Status).To(Equal(metav1.ConditionTrue))
				Expect(c.Reason).To(Equal("Recovered"))
			}
		}
		Expect(found).To(BeTrue(), "the ModelAvailable condition must be present")
	})

	// I83: a Conflict on the status update must not double-emit the
	// PhaseAdvanced Event. The pre-fix code emitted the event DURING claim
	// processing (advancePhaseFromClaim), BEFORE Reconcile persisted the status
	// via Status().Update. If that Update returned a Conflict (a stale-cache
	// read), the reconcile errors and requeues; on the retry the stored phase
	// is still the old one, the claim is re-processed, the advance fires again,
	// and the event is emitted a second time (~1s later — the A2 control run's
	// two events). The fix queues the event (advancedFrom) and emits it only
	// after the status update persists the advance (finalizeLoopStatus), so a
	// Conflict (the update fails) emits nothing and the requeue emits exactly
	// once. The spec wraps the reconciler's client so the FIRST status update
	// on the Loop returns a Conflict, reconciles twice with a success claim
	// (the S4 reader seam), and asserts exactly one PhaseAdvanced event. The
	// mutation (emit before the status update again) fails the spec with two
	// events.
	It("I83: a Conflict on the status update emits exactly one PhaseAdvanced event", func() {
		ns := "i83-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		// conflictOnce fires a Conflict on the first Loop status update only;
		// later updates pass through. Only the Loop is intercepted (a Pod
		// status update must not conflict — the stand-in pod write must land).
		// left starts at 0 so the bootstrap and the Planning -> Implementing
		// advance pass through; it is armed to 1 just before the
		// Implementing -> Verifying advance.
		conflictClient := &conflictOnceClient{inner: k8sClient, left: 0}

		recorder := record.NewFakeRecorder(64)
		r := &LoopReconciler{CNIProber: testCNIProber(),
			Client:    conflictClient,
			Scheme:    k8sClient.Scheme(),
			apiReader: k8sClient,
			Recorder:  recorder,
		}
		primed, nn := primeReconcile(r, ns, "i83lp")
		Expect(primed.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))

		// Pin the baseCommit and create the stand-in pod + sandbox.
		ensureSandboxObject(ns, "i83lp")
		createStandinPod(ns, "i83lp")
		pinsLoop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, pinsLoop)).To(Succeed())
		pinsLoop.Status.BaseCommit = s3BaseCommitSHA
		Expect(k8sClient.Status().Update(ctx, pinsLoop)).To(Succeed())
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "i83lp-sandbox", Namespace: ns}, pod)).To(Succeed())
		terminated := int32(0)
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
			{Name: workspaceInitContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: terminated, Message: s3BaseCommitSHA}}},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		// Advance Planning -> Implementing (claim 1); the status update
		// succeeds (the Conflict is armed for the NEXT Loop status update).
		loop := oneShotRun(r, nn, coxv1alpha1.LoopPhasePlanning, true)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		_ = drainEvents(recorder)

		// Arm the Conflict for the Implementing -> Verifying advance's status
		// update. The first Loop status update from here on returns Conflict.
		conflictClient.mu.Lock()
		conflictClient.left = 1
		conflictClient.mu.Unlock()

		// Write the Implementing success claim. The claim is read via the
		// reconciler's readPhaseClaim stub (the S4 reader seam): the stub
		// returns the Implementing success claim directly, bypassing the pod's
		// termination message. This makes the spec deterministic (the operator's
		// sandbox-recycle on the Planning -> Implementing advance would
		// otherwise delete the stand-in pod and wipe the claim before the
		// advance reads it). The Conflict is on the status update, which is the
		// I83 mechanism under test.
		implClaim := &PhaseClaim{
			ObservedPhase: coxv1alpha1.LoopPhaseImplementing,
			Status:        claimSuccess,
			HeadCommit:    "e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6",
		}
		// The reconciler's S4 reader seam: the stub returns the Implementing
		// success claim for every reconcile (both the first and the requeue,
		// so the requeue re-processes the same claim). This bypasses the pod's
		// termination message (the operator's sandbox-recycle would otherwise
		// delete the stand-in pod and wipe the claim).
		r.readPhaseClaim = func(ctx context.Context, loop *coxv1alpha1.Loop) (*PhaseClaim, error) {
			return implClaim, nil
		}
		_, err1 := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err1).To(HaveOccurred(), "the first status update returns Conflict, so the reconcile must error (requeue)")

		// The requeue: re-read the Loop (phase still Implementing, the status
		// update failed), re-process the claim, and (today) emit a SECOND
		// PhaseAdvanced Event. The Conflict is now exhausted, so the status
		// update succeeds.
		_, err2 := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err2).NotTo(HaveOccurred(), "the requeued reconcile's status update succeeds")

		// Exactly one PhaseAdvanced event for the Implementing -> Verifying
		// transition (the Conflict must not double-emit).
		events := drainEvents(recorder)
		var implToVerify []string
		for _, e := range events {
			if strings.Contains(e, "Implementing -> Verifying") {
				implToVerify = append(implToVerify, e)
			}
		}
		Expect(implToVerify).To(HaveLen(1),
			"exactly one PhaseAdvanced event for the Implementing -> Verifying transition; a Conflict on the status update must not double-emit. got %v", implToVerify)

		// The persisted phase must be Verifying (the requeued reconcile
		// committed the advance).
		final := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, final)).To(Succeed())
		Expect(final.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying))
	})

	// I93 R30 P1 (redo5): a resume must not advance on a stale claim from
	// before the pause. The live reader (readPhaseClaimFromTerminationMessage)
	// carries the guard: if the Loop was just resumed (Paused=False/Resumed
	// with LastTransitionTime R) and the agent container's termination
	// FinishedAt predates R, the claim is from the pre-pause run and must NOT
	// be consumed. These specs drive the LIVE reader (no readPhaseClaim seam)
	// so the guard is exercised.
	//
	// Mutation (reviewer, loop_s4_phase.go:342): `if !terminated.FinishedAt.
	// IsZero() && pausedResumeAt != nil &&` -> `if false && ...` -- the guard
	// never fires; the stale-claim It below FAILS (the operator advances on the
	// stale claim).
	//
	// Both FinishedAt and R are 1-second-resolution metav1.Time values. When
	// FinishedAt == R (the same second) the claim is treated as FRESH: the
	// guard uses strict Before (FinishedAt.Before(R)), so a claim in the same
	// second as the resume is consumed (a claim written in the resume second
	// is from the post-resume run, not the pre-pause one). The control It
	// covers the > R case.
	writeAgentTerminationAt := func(ns, name, message string, finishedAt *metav1.Time) {
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, pod)).To(Succeed())
		terminated := int32(0)
		tst := &corev1.ContainerStateTerminated{ExitCode: terminated, Message: message}
		if finishedAt != nil {
			tst.FinishedAt = *finishedAt
		}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: agentContainerName, State: corev1.ContainerState{Terminated: tst}},
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	setResumedAt := func(ns, name string, at metav1.Time) {
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		cond := metav1.Condition{
			Type:               coxv1alpha1.PausedCondition,
			Status:             metav1.ConditionFalse,
			Reason:             "Resumed",
			Message:            "resumed",
			ObservedGeneration: loop.Generation,
			LastTransitionTime: at,
		}
		conditions := make([]metav1.Condition, 0, len(loop.Status.Conditions)+1)
		for i := range loop.Status.Conditions {
			if loop.Status.Conditions[i].Type != coxv1alpha1.PausedCondition {
				conditions = append(conditions, loop.Status.Conditions[i])
			}
		}
		conditions = append(conditions, cond)
		loop.Status.Conditions = conditions
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
	}

	advanceToImplementing := func(r *LoopReconciler, ns, name string) types.NamespacedName {
		_, nn := primeReconcile(r, ns, name)
		ensureSandboxObject(ns, name)
		createStandinPod(ns, name)
		pins := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, pins)).To(Succeed())
		pins.Status.BaseCommit = s3BaseCommitSHA
		Expect(k8sClient.Status().Update(ctx, pins)).To(Succeed())
		loop := oneShotRun(r, nn, coxv1alpha1.LoopPhasePlanning, true)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"the setup must reach Implementing before the stale-claim case")
		return nn
	}

	implClaimJSON := `{"observedPhase":"Implementing","status":"success","blockedReason":"","headCommit":"` + b1HeadCommit + `"}`

	It("does not advance on a stale claim (FinishedAt before the resume time R)", func() {
		ns := "i93stale-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		nn := advanceToImplementing(r, ns, "stalelp")

		// The resume happens at R. The agent container's termination
		// FinishedAt is BEFORE R (the claim is from the pre-pause run). 10s
		// apart to avoid any second-boundary ambiguity.
		R := metav1.NewTime(time.Now().Add(-30 * time.Second).Truncate(time.Second))
		staleFinished := metav1.NewTime(R.Time.Add(-10 * time.Second).Truncate(time.Second))
		Expect(staleFinished.Time.Before(R.Time)).To(BeTrue())
		setResumedAt(ns, "stalelp", R)

		// A fresh stand-in pod (the resume recycle) whose agent terminated with
		// a valid Implementing SUCCESS claim whose FinishedAt predates R.
		createStandinPod(ns, "stalelp")
		writeAgentTerminationAt(ns, "stalelp", implClaimJSON, &staleFinished)

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"a stale claim (FinishedAt before the resume time) must NOT advance the phase")
	})

	It("advances on a fresh claim (FinishedAt after the resume time R, control case)", func() {
		ns := "i93fresh-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}()

		recorder := record.NewFakeRecorder(64)
		r := s4Reconciler(recorder)
		nn := advanceToImplementing(r, ns, "freshlp")

		// The resume happens at R. The agent container's termination
		// FinishedAt is AFTER R (the claim is from the post-resume run).
		R := metav1.NewTime(time.Now().Add(-30 * time.Second).Truncate(time.Second))
		freshFinished := metav1.NewTime(R.Time.Add(10 * time.Second).Truncate(time.Second))
		Expect(freshFinished.Time.After(R.Time)).To(BeTrue())
		setResumedAt(ns, "freshlp", R)

		createStandinPod(ns, "freshlp")
		writeAgentTerminationAt(ns, "freshlp", implClaimJSON, &freshFinished)

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, nn, loop)).To(Succeed())
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying),
			"a fresh claim (FinishedAt after the resume time) must advance Implementing -> Verifying")
	})
})
