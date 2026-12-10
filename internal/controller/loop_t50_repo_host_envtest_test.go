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

package controller

// T-50 (spec: docs/specs/workspace-repo-failure-surfacing.md): the terminal
// clone-failure message and the delivery-failure message name the
// spec.workspace.repo host and point at the evidence (the Job's pod log and
// the per-Loop DNS forwarder's audit record). No cause claim: a git failure
// with the host already resolved (auth, TLS, wrong path) is terminal in the
// same shape, so the message names the host as the TARGET of the failed
// operation and points at where the outcome is observable — it must not
// assert "could not be resolved" / "unresolvable".
//
// F84 stability: the repo host is spec-stable, so embedding it keeps the
// message byte-identical across reconciles of the same failing Job (the
// re-reconcile asserts: LastTransitionTime unchanged, exactly one Event,
// byte-identical message).
//
// Mutation (AC9, recorded in the PR with the exact diff + focus command):
// removing the host clause from the clone message FAILs the AC1 spec (the
// workspace-host assertion).

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("T-50: the clone/delivery failure messages name the workspace repo host", func() {
	ctx := context.Background()

	// The host both fixtures' repos name (testRepoURL / inClusterRepoURL,
	// http://gitea.samples.svc:3000/...): asserted as a literal, independent
	// of the message-construction code under test.
	const t50Host = "gitea.samples.svc"

	t50NS := func() string { return "t50-" + nowSuffix() }

	t50Reconcile := func(r *LoopReconciler, ns, name string) {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		Expect(err).NotTo(HaveOccurred(), "T-50: reconcile %s/%s", ns, name)
	}

	t50GetLoop := func(ns, name string) *coxv1alpha1.Loop {
		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, got)).To(Succeed())
		return got
	}

	t50CloneJob := func(ns, name string) *batchv1.Job {
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-clone"}, job)).To(Succeed(),
			"T-50: the operator must have created the <loop>-clone Job")
		return job
	}

	// t50FailJob terminally fails a Job the way the Job controller does after
	// retries are exhausted (the 1.34+ status validation requires startTime
	// on a finished Job and the JobFailureTarget condition beside JobFailed).
	t50FailJob := func(job *batchv1.Job, failed int32) {
		now := metav1.Now()
		job.Status.StartTime = &now
		job.Status.Failed = failed
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue,
				LastTransitionTime: now, Reason: "BackoffLimitExceeded",
				Message: "Job has reached the specified backoff limit"},
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
				LastTransitionTime: now, Reason: "BackoffLimitExceeded",
				Message: "Job has reached the specified backoff limit"},
		}
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
	}

	// t50AssertNoCauseClaim: AC4 — the message names the host as the target of
	// the failed operation; it must not assert that the host failed to resolve.
	t50AssertNoCauseClaim := func(msg, what string) {
		Expect(msg).ToNot(ContainSubstring("could not be resolved"),
			"%s must not claim the host could not be resolved: %q", what, msg)
		Expect(msg).ToNot(ContainSubstring("unresolvable"),
			"%s must not claim the host is unresolvable: %q", what, msg)
	}

	It("names the repo host and both evidence pointers in the terminal clone-failure condition and Event, stable across re-reconciles (AC1/AC5/AC6)", func() {
		ns := t50NS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		r := &LoopReconciler{
			CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(),
			apiReader: k8sClient, AllowUnenforced: true, Recorder: record.NewFakeRecorder(64),
		}
		name := "t50clone"
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      "T-50 clone message spec",
				Workspace: testWorkspace(), // testRepoURL: a CEL-legal in-cluster http:// ...svc URL
				Agent:     coxv1alpha1.AgentConfig{Image: runnerImage},
			},
		})).To(Succeed())
		t50Reconcile(r, ns, name) // the first clone is needed -> the <loop>-clone Job is created

		By("the clone Job fails terminally (the Job controller set the JobFailed condition: retries exhausted)")
		t50FailJob(t50CloneJob(ns, name), 4) // backoffLimit 3; the Job controller fails the Job when failed > backoffLimit
		t50Reconcile(r, ns, name)

		l := t50GetLoop(ns, name)
		var c *metav1.Condition
		for i := range l.Status.Conditions {
			if l.Status.Conditions[i].Type == coxv1alpha1.WorkspaceCloneFailedCondition {
				c = &l.Status.Conditions[i]
			}
		}
		Expect(c).NotTo(BeNil(), "a terminal clone failure must set WorkspaceCloneFailed")
		Expect(c.Status).To(Equal(metav1.ConditionTrue))

		By("the condition message names the host and both evidence pointers (the clone Job's pod log + the forwarder's audit record)")
		Expect(c.Message).To(ContainSubstring(t50Host),
			"the message must name the workspace repo host: %q", c.Message)
		Expect(c.Message).To(ContainSubstring("the git error is in the clone Job's pod log"),
			"the message must point at the clone Job's pod log (the git error): %q", c.Message)
		Expect(c.Message).To(ContainSubstring(dnsForwarderPodName(name)+" pod log"),
			"the message must point at the per-Loop DNS forwarder's audit record (the "+dnsForwarderPodName(name)+" pod log): %q", c.Message)
		t50AssertNoCauseClaim(c.Message, "the clone-failure message")

		By("the transition CloneFailed Warning Event carries the same message")
		events := drainEvents(r.Recorder.(*record.FakeRecorder))
		var cloneFailedEvents []string
		for _, e := range events {
			// The FakeRecorder's text is "<type> <reason> <message>" (+ object
			// suffix) — match on the reason and the full condition message.
			if strings.Contains(e, "CloneFailed") && strings.Contains(e, c.Message) {
				cloneFailedEvents = append(cloneFailedEvents, e)
			}
		}
		Expect(cloneFailedEvents).To(HaveLen(1),
			"exactly one CloneFailed Warning Event must carry the condition message; drained: %v", events)

		By("F84 stability (AC3): the re-reconcile leaves LastTransitionTime unchanged, fires no second Event, and the message is byte-identical")
		firstLTT := c.LastTransitionTime
		firstMsg := c.Message
		t50Reconcile(r, ns, name)
		c2 := func() *metav1.Condition {
			l2 := t50GetLoop(ns, name)
			for i := range l2.Status.Conditions {
				if l2.Status.Conditions[i].Type == coxv1alpha1.WorkspaceCloneFailedCondition {
					return &l2.Status.Conditions[i]
				}
			}
			return nil
		}()
		Expect(c2).NotTo(BeNil())
		Expect(c2.LastTransitionTime).To(Equal(firstLTT),
			"the held failure must not transition on a no-change re-reconcile")
		Expect(c2.Message).To(Equal(firstMsg), "the message must be byte-identical across reconciles (F84)")
		Expect(drainEvents(r.Recorder.(*record.FakeRecorder))).To(BeEmpty(),
			"the Warning Event fires once on the transition, not on every reconcile")
	})

	It("names the repo host and the deliver pod-log pointer in the DeliveryFailed message, keeping the I52 redeliver guidance (AC3/AC6)", func() {
		ns := t50NS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t50deliver"
		// s6Succeeded: a Succeeded, verified Loop with delivery mode
		// PullRequest and spec.workspace.repo = inClusterRepoURL (host
		// gitea.samples.svc).
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name) // starts delivery: the <loop>-deliver Job is created

		By("the deliver Job fails terminally (status.Failed > 0)")
		t50FailJob(s6GetJob(ns, name), 1) // backoffLimit 0: one Job per verifiedCommit
		loop := s6Reconcile(r, ns, name)

		present, status, reason, msg := s6CondMsg(loop)
		Expect(present).To(BeTrue(), "the Delivered condition must be set")
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryFailed))

		By("the message names the host, points at the deliver Job's pod log + the forwarder's audit record, and keeps the I52 guidance")
		Expect(msg).To(ContainSubstring(t50Host),
			"the message must name the workspace repo host: %q", msg)
		Expect(msg).To(ContainSubstring("the deliver Job's pod log"),
			"the message must point at the deliver Job's pod log: %q", msg)
		Expect(msg).To(ContainSubstring(dnsForwarderPodName(name)+" pod log"),
			"the message must point at the per-Loop DNS forwarder's audit record (the "+dnsForwarderPodName(name)+" pod log): %q", msg)
		Expect(msg).To(ContainSubstring("coxswain.io/redeliver annotation"),
			"the I52 redeliver guidance must be retained: %q", msg)
		Expect(msg).To(ContainSubstring("I52"))
		t50AssertNoCauseClaim(msg, "the delivery-failure message")

		// AC5 (scope discipline): the delivery failure path stays condition-only
		// (no new Event). The s6 fixture reconciler carries a NIL recorder: any
		// Event emission on the delivery failure path would have panicked the
		// reconcile above, so the survival of the spec pins the discipline.
		Expect(r.Recorder).To(BeNil(),
			"the s6 fixture reconciler carries no recorder; the delivery failure path must not emit an Event")
	})

	It("names the repo host in the verify pre-check failure: the per-attempt Warning Event carries it, and the VerifyInfraFailed exhaustion inherits it (AC2)", func() {
		ns := t50NS()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t50verify"
		recorder := record.NewFakeRecorder(64)
		r := &LoopReconciler{
			CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(),
			apiReader: k8sClient, AllowUnenforced: true, Recorder: recorder,
		}
		// s5aLoopSpec: testWorkspace → the in-cluster repo (host gitea.samples.svc).
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       s5aLoopSpec(),
		})).To(Succeed())
		// The I65 fixture's drive: S4 stand-ins, a hand-pinned baseCommit, the
		// Planning/Implementing pod claims -> Verifying, with the verify Job
		// created on the Implementing -> Verifying advance (in-cluster repo: no
		// egress-proxy hold).
		s5aEnsureSandbox(ns, name)
		s5aReconcile(r, ns, name)
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		loop.Status.BaseCommit = s5aBaseCommit
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		s5aClaimPod(ns, name, "Planning", "")
		s5aReconcile(r, ns, name)
		s5aEnsureSandbox(ns, name)
		s5aClaimPod(ns, name, "Implementing", s5aHeadCommit)
		s5aReconcile(r, ns, name)
		d61ReadyVerifyProxy(r, ns, name) // no-op for the in-cluster repo

		jobName := name + "-verify-1"
		vjob := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: jobName}, vjob)).To(Succeed(),
			"the verify Job must exist after the drive")

		By("the verify Job fails before any check init terminates (JobFailed, no pod evidence — failedCheck == \"\", the spec's AC2 branch): the per-attempt Warning Event carries the host and both pointers")
		t50FailJob(vjob, 1)
		fresh := s5aReconcile(r, ns, name)
		Expect(fresh.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying), "a within-bound pre-check failure is a retry, not a terminal failure")
		var preEvent string
		for _, e := range drainEvents(recorder) {
			if strings.Contains(e, "recreating the verify Job") {
				preEvent = e
			}
		}
		Expect(preEvent).NotTo(BeEmpty(), "the per-attempt VerifyInfraRetry event must be emitted")
		Expect(preEvent).To(ContainSubstring(t50Host), "the pre-check message must name the repo host")
		Expect(preEvent).To(ContainSubstring("the verify Job's pod log"), "the pre-check message must point at the verify Job's pod log")
		Expect(preEvent).To(ContainSubstring(dnsForwarderPodName(name)+" pod log"), "the pre-check message must point at the forwarder audit record")
		t50AssertNoCauseClaim(preEvent, "the verify pre-check event")

		By("re-failing the recreated verify Job past the I65 retry bound: the terminal VerifyInfraFailed condition inherits the host from the embedded message")
		attempts := int32(1)
		for attempts <= verifyInfraRetries {
			j := &batchv1.Job{}
			if apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: jobName}, j)) {
				// The operator deleted the Job; the next reconcile recreates it
				// (same name, new UID).
				s5aReconcile(r, ns, name)
				continue
			}
			t50FailJob(j, 1)
			fresh = s5aReconcile(r, ns, name)
			attempts = fresh.Status.Verify.InfraAttempts
			if fresh.Status.Phase == coxv1alpha1.LoopPhaseFailed {
				break
			}
			// The operator deleted the Job (attempts counted); the next loop
			// iteration recreates it (a new UID) and fails it again.
		}
		final := t50GetLoop(ns, name)
		Expect(final.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed), "the failure must exhaust the I65 retry bound")
		var failedCond *metav1.Condition
		for i := range final.Status.Conditions {
			if final.Status.Conditions[i].Type == "Failed" {
				failedCond = &final.Status.Conditions[i]
			}
		}
		Expect(failedCond).NotTo(BeNil(), "the terminal condition must be Failed")
		Expect(failedCond.Reason).To(Equal(verifyInfraFailedReason))
		Expect(failedCond.Message).To(ContainSubstring(t50Host), "the exhaustion message must inherit the host from the embedded pre-check message")
		Expect(failedCond.Message).To(ContainSubstring(dnsForwarderPodName(name)+" pod log"), "the exhaustion message must inherit the audit pointer")
		t50AssertNoCauseClaim(failedCond.Message, "the VerifyInfraFailed condition")

		By("F84: one more re-reconcile leaves the terminal condition stable (message byte-identical, LastTransitionTime unchanged)")
		_ = s5aReconcile(r, ns, name)
		onceCond := func() *metav1.Condition {
			l := t50GetLoop(ns, name)
			for i := range l.Status.Conditions {
				if l.Status.Conditions[i].Type == "Failed" {
					return &l.Status.Conditions[i]
				}
			}
			return nil
		}()
		_ = s5aReconcile(r, ns, name)
		afterCond := func() *metav1.Condition {
			l := t50GetLoop(ns, name)
			for i := range l.Status.Conditions {
				if l.Status.Conditions[i].Type == "Failed" {
					return &l.Status.Conditions[i]
				}
			}
			return nil
		}()
		Expect(onceCond.Message).To(Equal(afterCond.Message), "the terminal message must be byte-identical across re-reconciles")
		Expect(onceCond.LastTransitionTime).To(Equal(afterCond.LastTransitionTime), "LastTransitionTime must not move")
	})
})

// s6CondMsg is the s6Cond shape plus the Delivered condition's message.
func s6CondMsg(loop *coxv1alpha1.Loop) (present bool, status metav1.ConditionStatus, reason, message string) {
	for i := range loop.Status.Conditions {
		c := &loop.Status.Conditions[i]
		if c.Type == coxv1alpha1.DeliveredCondition {
			return true, c.Status, c.Reason, c.Message
		}
	}
	return false, "", "", ""
}
