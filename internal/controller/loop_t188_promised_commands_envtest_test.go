/*
Copyright 2026.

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

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/proxy"
)

// t188Loop is a Loop that the operator itself moves through its states. The spec
// plays only the parts of the kubelet and of the agent-sandbox controller.
type t188Loop struct {
	r     *LoopReconciler
	rec   *record.FakeRecorder
	key   types.NamespacedName
	clock time.Time
}

func newT188Loop(edit func(*coxv1alpha1.LoopSpec)) *t188Loop {
	GinkgoHelper()
	ns := "t188-" + nowSuffix()
	l := &t188Loop{rec: record.NewFakeRecorder(256), key: types.NamespacedName{Namespace: ns, Name: "promise"},
		clock: time.Now().Truncate(time.Second)}
	l.r = &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient,
		Recorder: l.rec, now: func() metav1.Time { return metav1.NewTime(l.clock) }}
	Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
	spec := coxv1alpha1.LoopSpec{Goal: loopGoal, Workspace: testWorkspace()}
	if edit != nil {
		edit(&spec)
	}
	Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: l.key.Name, Namespace: ns}, Spec: spec,
	})).To(Succeed())
	return l
}

// pass moves the clock, runs one reconcile and returns the Loop.
func (l *t188Loop) pass(d time.Duration) *coxv1alpha1.Loop {
	GinkgoHelper()
	l.clock = l.clock.Add(d)
	_, err := l.r.Reconcile(ctx, reconcile.Request{NamespacedName: l.key})
	Expect(err).NotTo(HaveOccurred())
	return l.get()
}

func (l *t188Loop) get() *coxv1alpha1.Loop {
	GinkgoHelper()
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, l.key, loop)).To(Succeed())
	return loop
}

// failSandbox makes the operator itself fail the Loop: the kubelet refuses the
// image name of each sandbox pod, until the retries of the operator are used up.
func (l *t188Loop) failSandbox() {
	GinkgoHelper()
	pod := types.NamespacedName{Namespace: l.key.Namespace, Name: sandboxName(l.key.Name)}
	l.pass(0)
	for range sandboxInfraRetries + 1 {
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx,
			&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name}},
			client.GracePeriodSeconds(0)))).To(Succeed())
		sb := &sandboxv1beta1.Sandbox{}
		for i := 0; k8sClient.Get(ctx, pod, sb) != nil; i++ {
			Expect(i).To(BeNumerically("<", 3), "the operator creates the Sandbox again")
			l.pass(time.Second)
		}
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sb, sandboxv1beta1.GroupVersion.WithKind("Sandbox"))}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: agentContainerName, Image: s3StandinImage}}},
		}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		p.Status.Phase = corev1.PodPending
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: agentContainerName,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: sandboxInvalidImageNameReason, Message: "couldn't parse image name"}}}}
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
		l.pass(time.Second)
	}
	loop := l.get()
	Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
	Expect(findConditionFn(loop.Status.Conditions, string(coxv1alpha1.LoopPhaseFailed)).Reason).To(Equal(sandboxInfraFailedCondition))
}

// change edits the Loop object as a user does.
func (l *t188Loop) change(edit func(*coxv1alpha1.Loop)) {
	GinkgoHelper()
	loop := l.get()
	base := loop.DeepCopy()
	edit(loop)
	Expect(k8sClient.Patch(ctx, loop, client.MergeFrom(base))).To(Succeed())
}

func (l *t188Loop) annotate(key, value string) {
	GinkgoHelper()
	l.change(func(loop *coxv1alpha1.Loop) { metav1.SetMetaDataAnnotation(&loop.ObjectMeta, key, value) })
}

// claim runs one pass in which the runner reports the end of a phase.
func (l *t188Loop) claim(c PhaseClaim) *coxv1alpha1.Loop {
	GinkgoHelper()
	l.r.readPhaseClaim = func(context.Context, *coxv1alpha1.Loop) (*PhaseClaim, error) { return &c, nil }
	defer func() {
		l.r.readPhaseClaim = func(context.Context, *coxv1alpha1.Loop) (*PhaseClaim, error) { return nil, nil }
	}()
	return l.pass(time.Second)
}

// T-188: the operator, its messages and the docs promise these commands to a user.
// Each spec lets the operator itself bring the Loop into the state, gives the command
// as cox does, and checks that the operator acts on it. No spec writes the phase.
var _ = Describe("T-188: a command that we promise to the user works", func() {
	reason := func(loop *coxv1alpha1.Loop, condition string) string {
		if c := findConditionFn(loop.Status.Conditions, condition); c != nil {
			return c.Reason
		}
		return ""
	}

	It("retry, for a Loop that failed with SandboxFailed", func() {
		l := newT188Loop(nil)
		l.failSandbox()
		l.pass(time.Minute)
		drainEvents(l.rec)

		l.annotate(retryAnnotation, "true")
		loop := l.pass(time.Second)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
		Expect(loop.Status.DesiredPhase).To(Equal(coxv1alpha1.LoopPhasePlanning))
		Expect(reason(loop, string(coxv1alpha1.LoopPhaseFailed))).To(BeEmpty())
		Expect(loop.Annotations).NotTo(HaveKey(retryAnnotation))
		Expect(drainEvents(l.rec)).To(ContainElement(ContainSubstring(retryEventReason)))

		By("the operator creates a new Sandbox, and the Loop can fail and be retried again")
		l.failSandbox()
		l.annotate(retryAnnotation, "true")
		Expect(l.pass(time.Second).Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
	})

	It("resume, for a Loop that the user paused", func() {
		l := newT188Loop(nil)
		l.pass(0)
		l.change(func(loop *coxv1alpha1.Loop) { loop.Spec.Suspend = true })
		Expect(l.pass(time.Second).Status.PausedReason).To(Equal(coxv1alpha1.PausedReasonSuspend))
		l.change(func(loop *coxv1alpha1.Loop) { loop.Spec.Suspend = false })
		Expect(l.pass(3 * time.Hour).Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
	})

	It("resume, for a Loop that the stall detector paused", func() {
		ns, name := "t188-st-"+nowSuffix(), "promise"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		spec := s5aLoopSpec()
		spec.Loop.StallAfter = new(int32(1))
		spec.Loop.StallAction = coxv1alpha1.StallActionPause
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: spec,
		})).To(Succeed())
		r := s5aDriveToVerifying(ns, name)
		s5aVerifyPod(ctx, ns, name, name+"-verify-1", 1)
		loop := s5aReconcile(r, ns, name)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePaused))
		Expect(loop.Status.PausedReason).To(Equal(coxv1alpha1.PausedReasonStall))

		l := &t188Loop{key: types.NamespacedName{Namespace: ns, Name: name}}
		l.annotate(resumeAnnotation, resumeAnnotationTrue)
		loop = s5aReconcile(r, ns, name)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		Expect(loop.Annotations).NotTo(HaveKey(resumeAnnotation))
		Expect(s5aReconcile(r, ns, name).Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
	})

	DescribeTable("resume, for a Loop that its budget paused, after the user raised the limit",
		func(budget *coxv1alpha1.BudgetConfig, raise func(*coxv1alpha1.BudgetConfig), refused bool) {
			l := newT188Loop(func(s *coxv1alpha1.LoopSpec) {
				s.Budget = budget
				s.Agent = coxv1alpha1.AgentConfig{Image: runnerImage, Model: testModel,
					EndpointSecretRef: p2dModelSecret, ModelEndpoint: p2dModelEndpoint}
			})
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: p2dModelSecret, Namespace: l.key.Namespace},
				StringData: map[string]string{modelAPIKey: "dummy", modelBaseURL: p2dModelEndpoint},
			})).To(Succeed())
			var used int64
			l.r.readProxyUsage = func(context.Context, *coxv1alpha1.Loop) (proxy.Reading, error) {
				return proxy.Reading{BootID: "B1", PromptTokens: used, Requests: 1}, nil
			}
			l.pass(0)
			l.pass(time.Second)
			used = 20_000
			loop := l.pass(61 * time.Minute)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePaused))
			Expect(loop.Status.PausedReason).To(Equal(coxv1alpha1.PausedReasonBudget))

			By("without a higher limit the Loop stays paused")
			l.annotate(resumeAnnotation, resumeAnnotationTrue)
			loop = l.pass(time.Second)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePaused))
			if refused {
				Expect(drainEvents(l.rec)).To(ContainElement(ContainSubstring(resumeRefusedEventReason)))
			}

			By("with a higher limit it runs again and keeps running")
			l.change(func(loop *coxv1alpha1.Loop) { raise(loop.Spec.Budget) })
			l.annotate(resumeAnnotation, resumeAnnotationTrue)
			loop = l.pass(3 * time.Hour)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
			Expect(loop.Annotations).NotTo(HaveKey(resumeAnnotation))
			Expect(l.pass(time.Second).Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
		},
		Entry("maxWallClock", &coxv1alpha1.BudgetConfig{MaxWallClock: "1h"},
			func(b *coxv1alpha1.BudgetConfig) { b.MaxWallClock = "2h" }, true),
		// The operator does not check the cost before it resumes. It resumes the Loop and
		// pauses it again in the same pass, without a ResumeRefused Event.
		Entry("maxCostUsd", &coxv1alpha1.BudgetConfig{MaxCostUsd: p2dCostCap,
			ModelPrices: &coxv1alpha1.ModelPrices{PromptUsdPerMtok: "1", CompletionUsdPerMtok: "1"}},
			func(b *coxv1alpha1.BudgetConfig) { b.MaxCostUsd = "1" }, false),
	)

	Describe("a plan that waits for approval", func() {
		waiting := func(onReject coxv1alpha1.OnRejectAction) *t188Loop {
			GinkgoHelper()
			l := newT188Loop(func(s *coxv1alpha1.LoopSpec) {
				s.Approval = &coxv1alpha1.Approval{Mode: coxv1alpha1.ApprovalModeManual, OnReject: onReject}
			})
			l.r.wireApprovalGate()
			l.pass(0)
			loop := l.claim(PhaseClaim{ObservedPhase: coxv1alpha1.LoopPhasePlanning, Status: claimSuccess})
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseAwaitingApproval))
			return l
		}
		hash := strings.Repeat("a", 64)

		It("approve, also after the plan changed", func() {
			l := waiting(coxv1alpha1.OnRejectReplan)
			l.annotate(approveAnnotationKey, hash)
			loop := l.pass(time.Second)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
			Expect(loop.Annotations).NotTo(HaveKey(approveAnnotationKey))

			loop = l.claim(PhaseClaim{ObservedPhase: coxv1alpha1.LoopPhaseImplementing, Status: "blocked",
				Iteration: loop.Status.Iteration, BlockedReason: "PlanMismatch", PlanMismatch: true})
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseAwaitingApproval))
			l.annotate(approveAnnotationKey, strings.Repeat("b", 64))
			loop = l.pass(time.Second)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
			Expect(conditionTruePresent(loop, coxv1alpha1.PlanMismatchCondition)).To(BeFalse())
		})

		It("reject, with onReject Replan", func() {
			l := waiting(coxv1alpha1.OnRejectReplan)
			l.annotate(rejectAnnotationKey, "add the error handling")
			loop := l.pass(time.Second)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
			Expect(loop.Status.Approval).NotTo(BeNil())
			Expect(loop.Status.Approval.LastRejectionReason).To(ContainSubstring("add the error handling"))
		})

		It("reject, with onReject Fail", func() {
			l := waiting(coxv1alpha1.OnRejectFail)
			l.annotate(rejectAnnotationKey, "not wanted")
			Expect(l.pass(time.Second).Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
		})
	})

	It("redeliver, for a Loop whose delivery failed", func() {
		ns, name := "t188-dl-"+nowSuffix(), "promise"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		Expect(k8sClient.Create(ctx, s6Loop(name, ns, ""))).To(Succeed())
		r := s5aDriveToVerifying(ns, name)
		s5aVerifyPod(ctx, ns, name, name+"-verify-1", 0)
		s6Reconcile(r, ns, name)
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		job.Status.Failed = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		loop := s6Reconcile(r, ns, name)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseSucceeded))
		Expect(reason(loop, coxv1alpha1.DeliveredCondition)).To(Equal(coxv1alpha1.ReasonDeliveryFailed))

		l := &t188Loop{r: r, key: types.NamespacedName{Namespace: ns, Name: name}}
		l.annotate(redeliverAnnotation, "true")
		Eventually(func(g Gomega) {
			loop = s6Reconcile(r, ns, name)
			fresh := &batchv1.Job{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: deliverJobName(name)}, fresh)).To(Succeed())
			g.Expect(fresh.UID).NotTo(Equal(job.UID))
			g.Expect(fresh.Annotations).To(HaveKeyWithValue(verifyCommitAnnotation, loop.Status.CurrentVerify.VerifiedCommit))
		}, "10s", "100ms").Should(Succeed())
		Expect(loop.Annotations).NotTo(HaveKey(redeliverAnnotation))
	})

	It("rollback, for a Loop that failed after a checkpoint", func() {
		ns, name := "t188-rb-"+nowSuffix(), "promise"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		vsc := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": snapshotGV, "kind": volumeSnapshotClassKind,
			"metadata": map[string]any{"name": "b1-test-vsc"}, "driver": b1Driver, "deletionPolicy": "Delete",
		}}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, vsc))).To(Succeed())
		spec := b2LoopSpec()
		spec.Loop.MaxIterations = 1
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: spec,
		})).To(Succeed())
		r, _ := b2NewReconcilerWithRecorder()
		s5aDriveToVerifyingWithReconciler(r, ns, name)
		s5aVerifyPod(ctx, ns, name, name+"-verify-1", 1)
		loop := b2Reconcile(r, ns, name)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
		Expect(reason(loop, string(coxv1alpha1.LoopPhaseFailed))).To(Equal(MaxIterationsExceededReason))
		Expect(loop.Status.Checkpoints).NotTo(BeEmpty())
		cp := loop.Status.Checkpoints[0]
		b2MakeSnapshotReady(ctx, ns, cp.Name)

		l := &t188Loop{key: types.NamespacedName{Namespace: ns, Name: name}}
		l.change(func(loop *coxv1alpha1.Loop) { loop.Spec.RestoreFrom = fmt.Sprintf("iter-%d", cp.Iteration) })
		loop = d84bCompleteRollback(r, ns, name)
		Expect(b2RestoreCondition(loop).Reason).To(Equal(coxv1alpha1.RestoreReasonRestored))
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying))
		Expect(reason(loop, string(coxv1alpha1.LoopPhaseFailed))).To(BeEmpty())
	})
})
