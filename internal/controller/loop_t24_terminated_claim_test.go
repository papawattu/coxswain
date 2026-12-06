// Copyright 2026 papawattu.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// T-24: an agent container that TERMINATED with an absent or malformed claim
// (the OOMKill -> restart -> exit-0-with-empty-claim seen on
// cox-builder-1-t-22-1) must FAIL CLOSED, not requeue forever. The endless
// requeue: the claim reader returns an error for an empty/malformed
// termination message, and the old advancePhaseFromClaim just logged
// "phase claim read failed; requeueing" and set claimReadPending on every
// reconcile (the container stays Terminated, so the malformed claim is
// stable — it never becomes valid, and the Loop sits in Implementing with no
// condition and no retry path, since the F6 sandbox-failure check only fires
// on a PodFailed, and this pod ended Succeeded). The fix: when the reader
// errors AND the agent container is actually Terminated, the Loop fails with
// the SandboxFailed reason (a Failed condition + phase Failed) so
// `kubectl cox retry` applies; the requeue stays for a still-running agent or
// a transient read failure. A valid claim still wins (F6 claim-wins is
// unchanged): this path only fires when the read errors.
package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// terminatedAgentPodReader returns a client.Reader that serves a sandbox pod
// whose agent container has TERMINATED (an empty termination message — the
// T-24 exit-0-with-no-claim shape). Get is the only verb exercised:
// agentTerminatedForClaim reads the pod through r.apiReader, and the F6
// sandbox-failure check (sandboxFailure / applySandboxNotStarting) reads the
// same pod too. The Sandbox object itself is NOT expected (no Sandbox CRD is
// registered in a bare test), so a *sandboxv1beta1.Sandbox Get returns
// NotFound — the same no-decision the live operator sees when the Sandbox is
// gone — so those readers fall through without panicking. Any other object
// type is a bug; the rest of the interface is a panic so a stray call is loud,
// not silently wrong.
func terminatedAgentPodReader() client.Reader {
	return terminatedAgentPodReaderImpl{}
}

type terminatedAgentPodReaderImpl struct{}

func (terminatedAgentPodReaderImpl) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	switch obj.(type) {
	case *corev1.Pod:
		pod := obj.(*corev1.Pod)
		*pod = corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: sandboxName("t24"), Namespace: key.Namespace, UID: "t24-pod-uid"},
			Status: corev1.PodStatus{
				Phase: corev1.PodSucceeded,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: agentContainerNameS4,
					LastTerminationState: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode:   0,
							FinishedAt: metav1.NewTime(time.Now().Truncate(time.Second)),
						},
					},
				}},
			},
		}
		return nil
	case *sandboxv1beta1.Sandbox:
		return apierrors.NewNotFound(sandboxv1beta1.Resource("sandbox"), key.Name)
	default:
		return errors.New("terminatedAgentPodReader: unexpected Get of " + fmt.Sprintf("%T", obj))
	}
}

func (terminatedAgentPodReaderImpl) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return errors.New("terminatedAgentPodReader: List not expected")
}

func (terminatedAgentPodReaderImpl) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	return errors.New("terminatedAgentPodReader: Create not expected")
}

func (terminatedAgentPodReaderImpl) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	return errors.New("terminatedAgentPodReader: Delete not expected")
}

func (terminatedAgentPodReaderImpl) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	return errors.New("terminatedAgentPodReader: Update not expected")
}

func (terminatedAgentPodReaderImpl) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	return errors.New("terminatedAgentPodReader: Patch not expected")
}

func (terminatedAgentPodReaderImpl) DeleteAllOf(ctx context.Context, obj client.Object, opts ...client.DeleteAllOfOption) error {
	return errors.New("terminatedAgentPodReader: DeleteAllOf not expected")
}

func (terminatedAgentPodReaderImpl) GetAPIVersion() schema.GroupVersionKind {
	return schema.GroupVersionKind{}
}

var _ = Describe("T-24: terminated agent with an absent/malformed claim fails closed", func() {
	var (
		ctx context.Context
		r   *LoopReconciler
	)

	BeforeEach(func() {
		ctx = context.Background()
		recorder := record.NewFakeRecorder(64)
		r = &LoopReconciler{
			CNIProber: testCNIProber(),
			Recorder:  recorder,
			now: func() metav1.Time {
				return metav1.NewTime(time.Now().Truncate(time.Second))
			},
		}
	})

	// A Loop mid-Implementing — the phase the bug left stuck.
	implementingLoop := func() *coxv1alpha1.Loop {
		return &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: "t24", Namespace: "t24ns", Generation: 1},
			Status: coxv1alpha1.LoopStatus{
				Phase:        coxv1alpha1.LoopPhaseImplementing,
				DesiredPhase: coxv1alpha1.LoopPhaseImplementing,
			},
		}
	}

	It("a terminated agent whose claim is empty ends in Failed/SandboxFailed (no requeue)", func() {
		// The claim reader errors the way the live reader does for an absent
		// or malformed termination message (parsePhaseClaim on an empty
		// message -> "claim is empty"), and the agent container is terminated
		// (the pod read in agentTerminatedForClaim finds a Terminated state),
		// so the failure is STABLE and must fail closed.
		r.readPhaseClaim = func(_ context.Context, _ *coxv1alpha1.Loop) (*PhaseClaim, error) {
			return nil, errors.New("agent container terminated with a malformed claim: claim is empty")
		}
		r.apiReader = terminatedAgentPodReader()

		loop := implementingLoop()
		pending, changed, _ := r.advancePhaseFromClaim(ctx, loop)

		Expect(pending).To(BeFalse(), "a terminated agent's malformed claim is stable: it must NOT requeue forever (the T-24 bug)")
		Expect(changed).To(BeTrue(), "the failure is surfaced (a condition + the phase change)")
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed),
			"the Loop fails closed (ADR-0005) so `kubectl cox retry` applies")
		Expect(loop.Status.DesiredPhase).To(Equal(coxv1alpha1.LoopPhaseFailed))

		var cond *metav1.Condition
		for i := range loop.Status.Conditions {
			if loop.Status.Conditions[i].Type == sandboxInfraFailedCondition {
				cond = &loop.Status.Conditions[i]
				break
			}
		}
		Expect(cond).ToNot(BeNil(), "the failure is surfaced as the SandboxFailed condition")
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(sandboxInfraFailedCondition)) // "SandboxFailed"
		Expect(cond.Message).To(ContainSubstring("claim is empty"),
			"the message names the claim error")
	})

	It("a still-running agent (or a transient pod-read failure) keeps the requeue", func() {
		// The claim read errors, but the agent is NOT terminated (the pod
		// read cannot see a terminated container — e.g. it is still running,
		// or the pod read failed transiently): the requeue stays, no failure.
		r.readPhaseClaim = func(_ context.Context, _ *coxv1alpha1.Loop) (*PhaseClaim, error) {
			return nil, errors.New("agent container terminated with a malformed claim: claim is empty")
		}
		// No apiReader and no Client: agentTerminatedForClaim returns false
		// (a read it cannot see is not evidence of termination).
		r.apiReader = nil
		r.Client = nil

		loop := implementingLoop()
		pending, changed, _ := r.advancePhaseFromClaim(ctx, loop)

		Expect(pending).To(BeTrue(), "a claim read that errors while the agent is not observed terminated still requeues (transient)")
		Expect(changed).To(BeFalse())
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"a transient read failure is never a failure decision (I49)")
	})

	It("a valid claim still advances (F6 claim-wins is unchanged)", func() {
		// A well-formed success claim on the current phase: the reader
		// succeeds, so the new fail-closed path (which only fires on a claim
		// read ERROR) is never reached — the claim wins and the machine
		// advances Implementing -> Verifying.
		r.readPhaseClaim = func(_ context.Context, _ *coxv1alpha1.Loop) (*PhaseClaim, error) {
			return &PhaseClaim{ObservedPhase: coxv1alpha1.LoopPhaseImplementing, Status: claimSuccess}, nil
		}
		r.apiReader = terminatedAgentPodReader()

		loop := implementingLoop()
		_, changed, _ := r.advancePhaseFromClaim(ctx, loop)

		Expect(loop.Status.Phase).NotTo(Equal(coxv1alpha1.LoopPhaseFailed),
			"a valid claim is not a failure")
		Expect(changed).To(BeTrue(), "a valid success claim on the current phase advances + records progress")
		for i := range loop.Status.Conditions {
			Expect(loop.Status.Conditions[i].Type).ToNot(Equal(sandboxInfraFailedCondition),
				"a valid claim must not set the SandboxFailed condition (claim-wins)")
		}
	})
})
