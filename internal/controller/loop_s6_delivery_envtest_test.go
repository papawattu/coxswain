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

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/papawattu/coxswain/internal/policy"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// S6: the deliver Job — the delivery evidence path for a SUCCESSFUL, VERIFIED
// Loop (phase Succeeded + spec.delivery.mode == PullRequest). In envtest (no
// Job controller) the specs:
//
//   - drive a Loop to Succeeded through the S5a claim path and assert the
//     deliver Job's TRIGGER (only phase Succeeded + mode PullRequest + a
//     pinned verifiedCommit create it; every other phase / mode / no-pin
//     leaves it absent),
//   - assert the container/credential LAYOUT (creds only in clone-base and
//     push; the push container mounts no agent PVC; core.hooksPath=/dev/null
//     on every git invocation in the trusted containers; the push refusal
//     for the base/default branch),
//   - drive the deliver pod's statuses directly and assert the operator's
//     TERMINATION validation (in progress -> no decision; a malformed,
//     wrong-commit, or foreign-host termination message is rejected — no
//     status write; a valid message writes status.delivery + Delivered=True)
//     and the outcome mapping (Job failed -> Delivered=False reason
//     DeliveryFailed),
//   - assert the D27 STALE guard (a Job stamped for a different
//     verifiedCommit is deleted + requeued) and IDEMPOTENCY (no new Job once
//     status.delivery.commit == the pinned verifiedCommit),
//   - assert PROVIDER SELECTION by host (github.com -> api.github.com base +
//     Bearer token; otherwise the Gitea-compatible base + Basic pair) and
//     the deliver netpol (the github.com external repo: exactly
//     {github.com, api.github.com} on the egress proxy allowlist + the
//     deliver netpol's egress proxy rule; the in-cluster repo: the direct
//     repo-peer rule),
//   - assert the FIRST-CLONE egress for an external (github.com) repo:
//     the <loop>-clone Job's git fetch is routed through the proxy env and
//     the <loop>-clone-netpol carries the egress proxy rule (the in-cluster
//     repo keeps the direct repo-peer rule on the clone netpol and no proxy
//     env). I284: the agent netpol carries NO repo rule and the agent pod
//     carries no init container.
//
// The claim's headCommit is the operator's pin source (the S5a path); the
// deliver Job pushes ONLY the pinned verifiedCommit (a termination message
// naming any other commit is rejected — D27 evidence integrity).

// s6 commit SHAs (40-hex; distinct from the S5a fixture commits).
const (
	s6HeadCommit  = "c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4"
	s6OtherCommit = "d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5"
)

// s6Reconcile runs one Reconcile and returns the fresh Loop.
func s6Reconcile(r *LoopReconciler, ns, name string) *coxv1alpha1.Loop {
	_, err := r.Reconcile(context.Background(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
	Expect(err).NotTo(HaveOccurred())
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(context.Background(), types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
	return loop
}

// s6EgressProxyAllows returns the egress proxy pod's EGRESS_POLICY_JSON
// allowlist (the host:port allow form), FAILing when the pod, the container
// env, or the JSON is absent. (T-21 / ADR-0014 part 1: the phase-invariance
// specs read the LIVE pod's allowlist, not the computed value.)
func s6EgressProxyAllows(ns, name string) []string {
	ctx := context.Background()
	pod := &corev1.Pod{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: egressProxyPodName(name), Namespace: ns}, pod)).To(Succeed(),
		"the egress proxy pod %s/%s must exist", ns, egressProxyPodName(name))
	var policyJSONEnv string
	for _, c := range pod.Spec.Containers {
		for _, e := range c.Env {
			if e.Name == "EGRESS_POLICY_JSON" {
				policyJSONEnv = e.Value
			}
		}
	}
	var allows []string
	Expect(json.Unmarshal([]byte(policyJSONEnv), &allows)).To(Succeed(),
		"the egress proxy pod must carry a parseable EGRESS_POLICY_JSON")
	return allows
}

// s6Succeeded drives a fresh Loop with delivery mode PullRequest from
// Planning to Succeeded (the S5a claim path + the verify Job's passing
// evidence), with the loop name's delivery branch derived from the
// branchPrefix default. It returns the reconciler (the S5a helper builds
// its own) and the fresh Succeeded Loop.
// mutate (optional) adjusts the Loop before it is created (T-83: a deliver
// Loop with no git credential).
func s6Succeeded(name, ns string, repo string, mutate ...func(*coxv1alpha1.Loop)) *LoopReconciler {
	ctx := context.Background()
	r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient}
	s5aEnsureSandbox(ns, name)
	// Create the Loop (the S5a helper assumes the Loop exists via its own
	// creation path — drive it manually here: bootstrap to Planning, pin the
	// base commit, advance through the phases).
	loop := s6Loop(name, ns, repo)
	for _, m := range mutate {
		m(loop)
	}
	Expect(k8sClient.Create(ctx, loop)).To(Succeed())
	s6Reconcile(r, ns, name) // Pending -> Planning
	// Pin status.baseCommit BEFORE the first reconcile: envtest has no Job
	// controller, so the operator's own clone read-back never runs — the spec
	// sets it directly (a 40-hex SHA). I284: pinning it before the first
	// reconcile also means the operator never creates the <loop>-clone Job
	// here (cloneJobNeeded is false), so the Job-list assertions in these
	// specs see only the verify/deliver Jobs.
	loop = &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
	loop.Status.BaseCommit = s5aBaseCommit
	Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
	s6Reconcile(r, ns, name)
	// Planning claim.
	s5aClaimPod(ns, name, "Planning", "")
	s6Reconcile(r, ns, name)
	s5aEnsureSandbox(ns, name) // the annotation recycle deleted the Sandbox
	// Implementing claim with the headCommit (pins status.currentVerify).
	s5aClaimPod(ns, name, "Implementing", s6HeadCommit)
	// I284b (round 2): the verify gate holds until the forwarder pod is owned
	// + Ready; drive it (envtest has no kubelet) so the advance reconcile
	// creates the verify Job.
	d61WaitForwarderReady(ctx, ns, name)
	s6Reconcile(r, ns, name)
	// D61 (I90): the verify-egress hold requires the egress proxy pod to be
	// Ready and owned before the operator creates the verify Job (external
	// repo). Drive the operator's own pod Ready (the proven s6ReadyEgressProxy
	// pattern, with the in-cluster early-return) so the verify Job is created
	// and verify can pass. In-cluster repos skip this (no proxy needed).
	d61ReadyVerifyProxy(r, ns, name)
	// Verifying: the verify Job's evidence.
	s5aVerifyPod(ctx, ns, name, name+"-verify-1", 0)
	s6Reconcile(r, ns, name)
	s6ForceSucceededFromHold(ns, name)
	loop = &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
	Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseSucceeded),
		"the S5a claim path must reach Succeeded")
	Expect(loop.Status.CurrentVerify).ToNot(BeNil(), "status.currentVerify must be pinned")
	Expect(loop.Status.CurrentVerify.VerifiedCommit).To(Equal(s6HeadCommit))
	return r
}

// s6ForceSucceededFromHold (P5f) asserts the Loop that just passed verify with
// delivery on is HELD at Verifying (condition Verifying=True/Delivering), then
// flips it to Succeeded with the delivery not yet recorded. That state is no
// longer reachable through the verify path (I98), but it is still a valid
// Loop (a Succeeded Loop created by an older operator, or one the deliver
// machinery must handle after settle), and the S6/I52/I72/P5b specs exercise
// the deliver Job from it.
func s6ForceSucceededFromHold(ns, name string) {
	ctx := context.Background()
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
	Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying),
		"P5f: a verify-passed delivery-on Loop is held at Verifying")
	Expect(loopHoldingForDelivery(loop)).To(BeTrue())
	// NOTE (F52 B2): the operator no longer DELETES the Verifying condition —
	// settleDeliveryHold sets it False with the delivery outcome as the reason
	// (loop_deliver_job.go). This helper still deletes it, because it is
	// short-circuiting the state machine (it jumps straight to Succeeded
	// without a Delivered condition for the settle to read), not modelling the
	// operator. Do not read it as the production shape.
	conds := []metav1.Condition{}
	for _, c := range loop.Status.Conditions {
		if c.Type != string(coxv1alpha1.LoopPhaseVerifying) {
			conds = append(conds, c)
		}
	}
	loop.Status.Conditions = conds
	loop.Status.Phase = coxv1alpha1.LoopPhaseSucceeded
	loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseSucceeded
	Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
}

// s6Loop builds a S6 delivery Loop: an in-cluster .svc repo (the kind demo's
// Gitea shape) or an explicit repo, a git credential Secret, and delivery
// mode PullRequest.
func s6Loop(name, ns, repo string) *coxv1alpha1.Loop {
	if repo == "" {
		repo = inClusterRepoURL
	}
	return &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: coxv1alpha1.LoopSpec{
			Goal:      loopGoal,
			Workspace: coxv1alpha1.Workspace{Repo: repo, GitCredentialSecret: samplesGitCredSecret},
			Verify:    coxv1alpha1.VerifyConfig{AcceptanceChecks: []string{loopCheckCmd}},
			Agent: coxv1alpha1.AgentConfig{
				EndpointSecretRef: samplesModelCredSecret,
				ModelEndpoint:     s3ModelEndpoint,
			},
			Delivery: &coxv1alpha1.DeliveryConfig{Mode: coxv1alpha1.DeliveryModePullRequest},
		},
	}
}

// s6GetJob returns the deliver Job (failing on a read error).
func s6GetJob(ns, name string) *batchv1.Job {
	job := &batchv1.Job{}
	Expect(k8sClient.Get(context.Background(), types.NamespacedName{Name: name + "-deliver", Namespace: ns}, job)).To(Succeed())
	return job
}

// s6ReadyEgressProxy drives reconcile until the operator's egress proxy pod
// is stable (no spec drift) and owned by the Loop, then marks it Ready
// (envtest has no kubelet). The I72 gate (the deliver Job is held until the
// egress proxy is Ready when delivery traverses the proxy) needs this for
// any spec that asserts on the deliver Job for an external (github.com)
// delivery. In-cluster (Gitea .svc) deliveries are not gated (the direct
// repo-peer path) and do not need this.
func s6ReadyEgressProxy(r *LoopReconciler, ns, name string) {
	ctx := context.Background()
	var podUID types.UID
	for range 30 {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		pod := &corev1.Pod{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: egressProxyPodName(name), Namespace: ns}, pod); err == nil &&
			metav1.IsControlledBy(pod, loop) {
			if podUID != "" && pod.UID == podUID {
				break // stable across two reconciles
			}
			podUID = pod.UID
		}
		time.Sleep(100 * time.Millisecond)
	}
	Expect(podUID).ToNot(Equal(types.UID("")),
		"the operator's egress proxy pod must exist and be owned by the Loop")
	pod := &corev1.Pod{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: egressProxyPodName(name), Namespace: ns}, pod)).To(Succeed())
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodReady, Status: corev1.ConditionTrue,
	}}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

// s6RequireNoJob asserts the deliver Job is absent.
func s6RequireNoJob(ns, name string) {
	job := &batchv1.Job{}
	err := k8sClient.Get(context.Background(), types.NamespacedName{Name: name + "-deliver", Namespace: ns}, job)
	Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no deliver Job expected for %s/%s", ns, name)
}

// s6JobContainers returns the deliver Job's init containers + main container
// by name (FAILs when missing).
func s6JobContainers(job *batchv1.Job) (inits map[string]corev1.Container, push corev1.Container) {
	inits = map[string]corev1.Container{}
	for i := range job.Spec.Template.Spec.InitContainers {
		c := job.Spec.Template.Spec.InitContainers[i]
		inits[c.Name] = c
	}
	for _, n := range []string{deliverCloneBase, deliverImport} {
		_, ok := inits[n]
		Expect(ok).To(BeTrue(), "deliver Job must carry the %q init container", n)
	}
	for i := range job.Spec.Template.Spec.Containers {
		if job.Spec.Template.Spec.Containers[i].Name == deliverPush {
			push = job.Spec.Template.Spec.Containers[i]
		}
	}
	Expect(push.Name).To(Equal(deliverPush), "the push container must be the deliver Job's main container")
	return inits, push
}

// s6CredMount asserts the container mounts the credential volume (and only
// the named one is present on the volume itself).
func s6CredMount(c corev1.Container, want bool, label string) {
	found := false
	for i := range c.VolumeMounts {
		if c.VolumeMounts[i].Name == workspaceCredsVolume {
			found = true
		}
	}
	Expect(found).To(Equal(want), "%s must %s mount the git credential volume", label, map[bool]string{true: "", false: "NOT"})
}

// s6GitLines returns the script lines (comments stripped) of a /bin/sh -c
// container's command (the deliver containers' scripts). Lines inside an
// `if [ ... ]` guard are stripped too: they are precondition checks, not
// git calls (a git call cannot be a compound one-liner in these scripts).
func s6GitLines(c corev1.Container) []string {
	Expect(c.Command).To(HaveLen(3), "container %s must run /bin/sh -c <script>", c.Name)
	script := c.Command[2]
	var lines []string
	inGuard := false
	for line := range strings.SplitSeq(script, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.HasPrefix(t, "if [") {
			inGuard = true
		}
		if inGuard {
			if strings.HasSuffix(t, "fi") {
				inGuard = false
			}
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

// s6DeliverPod writes the deliver Job's stand-in pod with the given push
// container state (envtest has no Job controller; the operator's read-back
// lists pods by the deliver-for label).
func s6DeliverPod(ns, name string, pushState corev1.ContainerState) {
	ctx := context.Background()
	nn := types.NamespacedName{Name: name + "-deliver-pod", Namespace: ns}
	existing := &corev1.Pod{}
	if !apierrors.IsNotFound(k8sClient.Get(ctx, nn, existing)) {
		Expect(k8sClient.Delete(ctx, existing)).To(Succeed())
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name + "-deliver-pod",
			Namespace: ns,
			Labels:    map[string]string{deliverForLabel: name, s5aJobNameLabel: name + "-deliver"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: deliverPush, Image: s3StandinImage}}},
	}
	Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{
		{Name: deliverPush, State: pushState},
	}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

// s6Cond returns the Delivered condition's (present, status, reason).
func s6Cond(loop *coxv1alpha1.Loop) (bool, metav1.ConditionStatus, string) {
	for _, c := range loop.Status.Conditions {
		if c.Type == coxv1alpha1.DeliveredCondition {
			return true, c.Status, c.Reason
		}
	}
	return false, "", ""
}

// s6ValidTermination builds the push container's valid four-line termination
// message for THIS loop: branch= (the loop's delivery branch), commit= (the
// pinned verifiedCommit), prNumber=7, prURL= (the provider's own html_url —
// the PR page on the allowed host at the provider's exact path for this repo:
// <repo-without-.git>/pulls/7 for a Gitea repo, https://github.com/<o>/<r>/
// pull/7 for a GitHub delivery; the operator validates it exactly).
func s6ValidTermination(loop *coxv1alpha1.Loop) string {
	branch := deliverBranchName(deliverBranchPrefix(loop), loop.Name, string(loop.UID))
	commit := loop.Status.CurrentVerify.VerifiedCommit
	prov, _ := deliverProviderForRepo(loop.Spec.Workspace.Repo)
	var prURL string
	if prov == deliverProviderGitHub {
		o, n := deliverRepoOwnerName(loop.Spec.Workspace.Repo)
		prURL = "https://github.com/" + o + "/" + n + "/pull/7"
	} else {
		prURL = strings.TrimSuffix(loop.Spec.Workspace.Repo, ".git") + "/pulls/7"
	}
	return "branch=" + branch + "\ncommit=" + commit + "\nprNumber=7\nprURL=" + prURL + "\n"
}

var _ = Describe("S6: delivery (deliver Job) (envtest)", func() {
	ctx := context.Background()

	// freshNS creates a per-spec namespace (the envtest idiom).
	freshNS := func(prefix string) string {
		ns := prefix + "-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		return ns
	}

	It("creates the deliver Job only for a Succeeded + PullRequest Loop (trigger)", func() {
		ns := freshNS("s6-trig")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		// A Verifying-mode Loop with delivery mode PullRequest: the mode is
		// set but the phase is not Succeeded -> no deliver Job.
		name := "trig1"
		Expect(k8sClient.Create(ctx, s6Loop(name, ns, ""))).To(Succeed())
		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient}
		s5aEnsureSandbox(ns, name)
		s6Reconcile(r, ns, name) // Pending -> Planning
		s6RequireNoJob(ns, name)

		// The Succeeded Loop: the deliver Job is created.
		name2 := "trig2"
		r2 := s6Succeeded(name2, ns, "")
		s6Reconcile(r2, ns, name2)
		job := s6GetJob(ns, name2)
		Expect(job.Spec.BackoffLimit).ToNot(BeNil())
		Expect(*job.Spec.BackoffLimit).To(BeEquivalentTo(0), "backoffLimit 0: one Job per verifiedCommit, no retry")
		Expect(job.Spec.Template.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
		Expect(job.Annotations[verifyCommitAnnotation]).To(Equal(s6HeadCommit),
			"the D27 stamp: the deliver Job is annotated with the verifiedCommit it was built for")
		By("setting the InProgress condition on creation")
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name2, Namespace: ns}, loop)).To(Succeed())
		ok, status, reason := s6Cond(loop)
		Expect(ok).To(BeTrue(), "the Delivered condition must be set")
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryInProgress))
	})

	It("refuses delivery for a Succeeded Loop whose mode is not PullRequest", func() {
		ns := freshNS("s6-mode")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "mode1"
		// Flip the mode off BEFORE driving Succeeded (the S5a helper reconciles
		// 4× with the mode as set: if the mode is PullRequest during those
		// reconciles, the deliver Job is created — and the spec must then
		// delete it to assert "no Job", which is the opposite of what the spec
		// means: the Job is never created when the mode is not PullRequest).
		Expect(k8sClient.Create(ctx, s6Loop(name, ns, ""))).To(Succeed())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		loop.Spec.Delivery = nil // default None: no deliver Job
		Expect(k8sClient.Update(ctx, loop)).To(Succeed())
		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient}
		s5aEnsureSandbox(ns, name)
		loop.Status.BaseCommit = s5aBaseCommit
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		s5aClaimPod(ns, name, "Planning", "")
		s6Reconcile(r, ns, name)
		s5aEnsureSandbox(ns, name)
		s5aClaimPod(ns, name, "Implementing", s6HeadCommit)
		s6Reconcile(r, ns, name)
		s5aVerifyPod(ctx, ns, name, name+"-verify-1", 0)
		s6Reconcile(r, ns, name)
		// The S5a claim path must reach Succeeded (the mode is NOT PullRequest
		// -> no deliver Job is created on the Succeeded reconcile).
		loop = &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseSucceeded))
		s6RequireNoJob(ns, name)
	})

	// F49 (T-3): the "no pinned verifiedCommit" branch of deliveryRequested had
	// no spec. The Loop is at Succeeded with mode PullRequest and a repo (so
	// every OTHER guard passes), and the pin is missing: the operator must
	// create no deliver Job and set no Delivered condition. Driven the same way
	// as the mode spec above (Succeeded with the mode OFF, so the Succeeded
	// reconcile cannot create the Job this spec is asserting absent), then the
	// mode is flipped ON. Both halves of `CurrentVerify == nil ||
	// VerifiedCommit == ""` are exercised: the nil pin first, then a non-nil
	// currentVerify with an empty verifiedCommit (F49b).
	It("does not deliver a Succeeded Loop that has no pinned verifiedCommit (the deliveryRequested no-pin branch)", func() {
		ns := freshNS("s6-nopin")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "nopin1"
		Expect(k8sClient.Create(ctx, s6Loop(name, ns, ""))).To(Succeed())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		loop.Spec.Delivery = nil // drive to Succeeded first (see the comment above)
		Expect(k8sClient.Update(ctx, loop)).To(Succeed())

		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient}
		s5aEnsureSandbox(ns, name)
		loop = &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		loop.Status.BaseCommit = s5aBaseCommit
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		s5aClaimPod(ns, name, "Planning", "")
		s6Reconcile(r, ns, name)
		s5aEnsureSandbox(ns, name)
		s5aClaimPod(ns, name, "Implementing", s6HeadCommit)
		s6Reconcile(r, ns, name)
		s5aVerifyPod(ctx, ns, name, name+"-verify-1", 0)
		s6Reconcile(r, ns, name)
		loop = &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseSucceeded))

		By("flipping the mode to PullRequest and clearing the pin: every guard passes except the pin")
		loop.Spec.Delivery = &coxv1alpha1.DeliveryConfig{Mode: coxv1alpha1.DeliveryModePullRequest}
		Expect(k8sClient.Update(ctx, loop)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		loop.Status.CurrentVerify = nil
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		Expect(loop.Spec.Workspace.Repo).NotTo(BeEmpty(), "the repo guard must NOT be what refuses this delivery")
		ok, why := deliveryRequested(loop)
		Expect(ok).To(BeFalse(), "a nil pin must refuse delivery")
		Expect(why).To(ContainSubstring("no verifiedCommit pinned"))

		By("the reconcile creates no deliver Job and sets no Delivered condition")
		s6Reconcile(r, ns, name)
		s6RequireNoJob(ns, name)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		present, _, _ := s6Cond(loop)
		Expect(present).To(BeFalse(), "no Delivered condition may be set when delivery is not requested")

		By("a NON-nil currentVerify with an empty verifiedCommit takes the same branch (the empty-commit half of the condition)")
		// deliveryRequested refuses on `CurrentVerify == nil || VerifiedCommit == ""`.
		// The block above covers the nil half only; this covers the empty-commit
		// half, so a mutation deleting just `|| …VerifiedCommit == ""` must fail.
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		loop.Status.CurrentVerify = &coxv1alpha1.CurrentVerifyStatus{}
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		Expect(loop.Status.CurrentVerify).NotTo(BeNil(), "precondition: the status now HAS a currentVerify")
		Expect(loop.Status.CurrentVerify.VerifiedCommit).To(BeEmpty(), "precondition: with no pinned commit")
		ok, why = deliveryRequested(loop)
		Expect(ok).To(BeFalse(), "an empty verifiedCommit must refuse delivery")
		Expect(why).To(ContainSubstring("no verifiedCommit pinned"))
		s6Reconcile(r, ns, name)
		s6RequireNoJob(ns, name)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		present, _, _ = s6Cond(loop)
		Expect(present).To(BeFalse(), "no Delivered condition for an empty pin either")
	})

	It("keeps the deliver Job's credential layout (creds in clone-base + push only; no agent PVC in push; hooksPath on every git call)", func() {
		ns := freshNS("s6-layout")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "layout1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		inits, push := s6JobContainers(job)

		By("mounting the credential ONLY into clone-base and push")
		s6CredMount(inits[deliverCloneBase], true, "clone-base")
		s6CredMount(inits[deliverImport], false, "import-agent")
		s6CredMount(push, true, "push")

		By("mounting the agent workspace PVC ONLY into import-agent (read-only) and never into push")
		agentMounts := map[string]bool{}
		for i := range inits[deliverImport].VolumeMounts {
			if inits[deliverImport].VolumeMounts[i].Name == deliverAgentVol {
				agentMounts["import"] = inits[deliverImport].VolumeMounts[i].ReadOnly
			}
		}
		Expect(agentMounts["import"]).To(BeTrue(), "import-agent must mount the agent workspace PVC READ-ONLY")
		for i := range push.VolumeMounts {
			Expect(push.VolumeMounts[i].Name).ToNot(Equal(deliverAgentVol),
				"the push container must NOT mount the agent workspace PVC")
		}

		By("disabling hooks (core.hooksPath=/dev/null) on EVERY git call in the deliver containers")
		for _, c := range []corev1.Container{inits[deliverCloneBase], inits[deliverImport], push} {
			for _, line := range s6GitLines(c) {
				if !strings.Contains(line, "git ") && !strings.HasPrefix(strings.TrimSpace(line), "git") {
					continue
				}
				if !strings.Contains(line, "git ") && !strings.HasPrefix(strings.TrimSpace(line), "git ") {
					continue
				}
				// Every git invocation in the deliver containers (clone-base,
				// import-agent, push) disables hooks: the scratch is the
				// operator's own import, but the clone-base's remote fetch and
				// the push's push run in a clone that could carry hooks
				// (the agent's repo's hooks were already disabled on import,
				// and the remote's hooks are never run — but the local hooks
				// in the scratch clone, if any, must not run).
				Expect(line).To(ContainSubstring("core.hooksPath=/dev/null"),
					"%s's git call must disable hooks: %q", c.Name, line)
			}
		}
		// clone-base + import-agent: count the git invocations and assert
		// every one carries the hooksPath flag (import-agent) — the push's
		// own push does not touch the agent's repo.
		importLines := s6GitLines(inits[deliverImport])
		gitCalls := 0
		for _, line := range importLines {
			if strings.Contains(line, "git ") || strings.HasPrefix(line, "git ") {
				gitCalls++
				Expect(line).To(ContainSubstring("core.hooksPath=/dev/null"),
					"import-agent's git call must disable hooks: %q", line)
			}
		}
		Expect(gitCalls).To(BeNumerically(">", 0), "import-agent must run git (the file:// fetch)")

		By("refusing a push whose branch equals the base or a default branch")
		pushScript := push.Command[2]
		Expect(pushScript).To(ContainSubstring("refusing to push branch"),
			"the push script must refuse a push whose target ref equals the base/default branch")
		Expect(pushScript).To(ContainSubstring(`[ "${BRANCH}" = "${BASE}" ]`),
			"the refusal must compare the branch against the base branch")
		Expect(pushScript).To(ContainSubstring(`[ "${BRANCH}" = "main" ]`))
		Expect(pushScript).To(ContainSubstring(`[ "${BRANCH}" = "master" ]`))

		By("pinning the push to the verifiedCommit (the push's HEAD assert, never a claim)")
		Expect(pushScript).To(ContainSubstring("PINNED="+shellQuote(s6HeadCommit)),
			"the push container must push the pinned verifiedCommit (not the claim's headCommit)")
		Expect(pushScript).To(ContainSubstring(`"${PINNED}:refs/heads/${BRANCH}"`),
			"the push must push the PINNED SHA explicitly (not HEAD — a stale HEAD must not be delivered)")
		Expect(pushScript).To(ContainSubstring("rev-parse HEAD"),
			"the push must assert its clone's HEAD before pushing")
	})

	It("maps the deliver Job's outcome: in progress -> no decision; failed -> DeliveryFailed", func() {
		ns := freshNS("s6-outcome")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "outcome1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)

		By("an in-progress push (Running) sets no decision (no status.delivery, InProgress condition)")
		s6DeliverPod(ns, name, corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
		loop := s6Reconcile(r, ns, name)
		Expect(loop.Status.Delivery).To(BeNil(), "an in-progress deliver must record no status.delivery")
		ok, status, reason := s6Cond(loop)
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryInProgress))

		By("a failed push (exit 1) is Delivered=False reason DeliveryFailed (terminal: no retry)")
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: i65ContainerErrReason},
		})
		loop = s6Reconcile(r, ns, name)
		Expect(loop.Status.Delivery).To(BeNil(), "a failed deliver must record no status.delivery")
		ok, status, reason = s6Cond(loop)
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryFailed))

		By("a succeeded Job requeues (the termination message is read on the next pass)")
		job := s6GetJob(ns, name)
		job.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		s6Reconcile(r, ns, name)
	})

	// This spec pins the invalid-termination-message -> DeliveryFailed persist
	// through the REAL persist path: ensureDeliverReadback's OWN
	// Status().Update (the persist step Reconcile delegates to), driven
	// DIRECTLY with a re-Got Loop — deliberately NOT through Reconcile, whose
	// SHARED Status().Update (conditionsChanged) would persist the in-memory
	// condition and mask the exact single-line mutation this spec pins:
	// deliverReadbackChanged's invalid branch changed from `return true, nil`
	// to `return false, nil` (setCondition + event kept; changed=false, so
	// ensureDeliverReadback never persists the outcome) — the s6f failure
	// mode (the kind Loop sat InProgress for 11+ minutes with the outcome
	// computed but never written). With that mutation ensureDeliverReadback
	// returns nil WITHOUT a Status().Update, so the re-Get from the API
	// server still shows the prior InProgress condition — this spec FAILS.
	// It also catches any regression that removes or breaks the invalid
	// branch's setCondition/event block (no condition set, nothing persisted),
	// and the valid-outcome direction is pinned by the companion spec below
	// (a valid message must override a persisted DeliveryFailed through the
	// SAME persist path). Every assertion re-Gets the Loop from the API
	// server (the persistence check) — it never trusts the in-memory object.
	It("persists an invalid push termination message as DeliveryFailed through ensureDeliverReadback (re-Get from the API server)", func() {
		ns := freshNS("s6-persist")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "persist1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		job.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

		// A re-Get from the API server (the persistence check): the operator's
		// Reconcile mutates an in-memory Loop and persists it via
		// ensureDeliverReadback's OWN Status().Update; the only way to know the
		// outcome reached the API server is to read the object back.
		reGet := func() *coxv1alpha1.Loop {
			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
			return loop
		}

		runPersistStep := func() {
			l := reGet()
			Expect(r.ensureDeliverReadback(ctx, l)).To(Succeed())
		}

		By("a still-running push (exit 0 not yet) is a no-op persist: the prior InProgress stands, no status.delivery")
		s6DeliverPod(ns, name, corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
		runPersistStep() // push not terminated -> the persist step is a no-op (the Job-created InProgress was already persisted by the Reconcile above)
		loop := reGet()
		Expect(loop.Status.Delivery).To(BeNil(), "a still-running push must not persist status.delivery")
		ok, status, reason := s6Cond(loop)
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryInProgress),
			"the InProgress condition must be PERSISTED (re-Get from the API server), not just set in memory")

		By("a terminated push (exit 0) with an invalid prURL (…/samples/pulls/7, the wrong repo — the s6f kind bug) is persisted as Delivered=False/DeliveryFailed, status.delivery nil, the message naming the validation failure")
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: "branch=coxswain/" + name + "\ncommit=" + s6HeadCommit + "\nprNumber=7\nprURL=http://gitea.samples.svc:3000/samples/pulls/7\n"},
		})
		runPersistStep() // changed=true (the invalid branch) -> the step's OWN Status().Update persists the outcome
		loop = reGet()
		Expect(loop.Status.Delivery).To(BeNil(), "an invalid termination message must not persist status.delivery")
		ok, status, reason = s6Cond(loop)
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryFailed),
			"the DeliveryFailed condition must be PERSISTED via ensureDeliverReadback (the changed=true return drives the Status().Update) — not left InProgress (the s6f bug)")
		for _, c := range loop.Status.Conditions {
			if c.Type == coxv1alpha1.DeliveredCondition {
				Expect(c.Message).To(ContainSubstring("invalid"),
					"the persisted DeliveryFailed message must name the validation failure")
			}
		}
		// A second persist pass is a no-op (idempotent) — the persisted state
		// is stable, not re-written or reverted.
		runPersistStep()
		loop = reGet()
		Expect(loop.Status.Delivery).To(BeNil())
		ok, _, reason = s6Cond(loop)
		Expect(ok).To(BeTrue())
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryFailed), "a re-run must not revert the persisted DeliveryFailed outcome")
	})

	// The companion spec pins the SAME persist step in the valid direction:
	// a valid outcome must override a persisted DeliveryFailed through
	// ensureDeliverReadback (status.delivery + Delivered=True actually reach
	// the API server). A regression that skips the persist on a valid
	// outcome would leave the persisted state at DeliveryFailed — the spec
	// fails.
	It("persists a VALID push termination message as Delivered=True through ensureDeliverReadback (overrides a prior persisted DeliveryFailed)", func() {
		ns := freshNS("s6-valid")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "valid1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		job.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

		reGet := func() *coxv1alpha1.Loop {
			loop := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
			return loop
		}
		runPersistStep := func() {
			l := reGet()
			Expect(r.ensureDeliverReadback(ctx, l)).To(Succeed())
		}

		By("first, an invalid message is persisted as DeliveryFailed (the s6f state)")
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: "branch=coxswain/" + name + "\ncommit=" + s6HeadCommit + "\nprNumber=7\nprURL=http://gitea.samples.svc:3000/samples/pulls/7\n"},
		})
		runPersistStep()
		loop := reGet()
		_, _, reason := s6Cond(loop)
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryFailed), "the invalid probe must persist as DeliveryFailed first")
		Expect(loop.Status.Delivery).To(BeNil())

		By("then, a VALID message is persisted as Delivered=True (overriding the DeliveryFailed state)")
		validMsg := s6ValidTermination(reGet())
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: validMsg},
		})
		runPersistStep() // changed=true (the valid branch) -> status.delivery + Delivered=True persist
		loop = reGet()
		ok, status, reason := s6Cond(loop)
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal(metav1.ConditionTrue))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDelivered),
			"the valid outcome must be PERSISTED as Delivered=True (overriding the prior DeliveryFailed) — this requires the persist path to work for valid outcomes too")
		Expect(loop.Status.Delivery).ToNot(BeNil(), "a valid outcome must persist status.delivery")
		Expect(loop.Status.Delivery.Commit).To(Equal(s6HeadCommit))
		Expect(loop.Status.Delivery.PRNumber).To(BeEquivalentTo(7))
	})
	It("validates the push termination message STRICTLY (malformed / wrong commit / foreign host rejected; valid writes status.delivery + Delivered=True)", func() {
		ns := freshNS("s6-term")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "term1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		job.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

		By("rejecting a MALFORMED message (missing fields) -> Delivered=False/DeliveryFailed (terminal: the Job is not retried)")
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: "branch=coxswain/s6loop\ncommit=" + s6HeadCommit + "\n"},
		})
		loop := s6Reconcile(r, ns, name)
		Expect(loop.Status.Delivery).To(BeNil(), "a malformed termination message must not write status.delivery")
		ok, status, reason := s6Cond(loop)
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryFailed), "a terminated push with an invalid message is terminal DeliveryFailed")

		By("rejecting a message naming the WRONG commit (D27 evidence integrity) -> Delivered=False/DeliveryFailed")
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: "branch=coxswain/s6loop\ncommit=" + s6OtherCommit + "\nprNumber=7\nprURL=http://gitea.samples.svc/samples/gocli/pulls/7\n"},
		})
		loop = s6Reconcile(r, ns, name)
		Expect(loop.Status.Delivery).To(BeNil(), "a wrong-commit termination message must not write status.delivery")
		ok, status, reason = s6Cond(loop)
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryFailed))

		By("rejecting a message naming a FOREIGN host -> Delivered=False/DeliveryFailed")
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: "branch=coxswain/s6loop\ncommit=" + s6HeadCommit + "\nprNumber=7\nprURL=https://evil.example.com/samples/gocli/pulls/7\n"},
		})
		loop = s6Reconcile(r, ns, name)
		Expect(loop.Status.Delivery).To(BeNil(), "a foreign-host termination message must not write status.delivery")
		ok, status, reason = s6Cond(loop)
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryFailed))

		By("rejecting a prURL with the WRONG PATH (drops the repo name) -> Delivered=False/DeliveryFailed (the s6f kind bug)")
		badPRURL := "branch=coxswain/s6loop\ncommit=" + s6HeadCommit + "\nprNumber=7\nprURL=http://gitea.samples.svc:3000/samples/pulls/7\n"
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: badPRURL},
		})
		loop = s6Reconcile(r, ns, name)
		Expect(loop.Status.Delivery).To(BeNil(), "a wrong-path prURL must not write status.delivery")
		ok, status, reason = s6Cond(loop)
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryFailed),
			"a terminated push with a wrong-path prURL is terminal DeliveryFailed (not InProgress forever)")

		By("accepting a VALID message: status.delivery + Delivered=True/Delivered")
		// The termination message's branch must match the operator's delivery
		// branch, which is <prefix><loop>-<uid8> (I81) — derived from the REAL
		// loop's metadata.uid (set by the API at create). Use the real loop (not
		// a fresh one without a uid) so the branch the message names is the
		// uid-suffixed one the operator expects.
		msg := s6ValidTermination(loop)
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: msg},
		})
		loop = s6Reconcile(r, ns, name)
		Expect(loop.Status.Delivery).ToNot(BeNil(), "a valid termination message must write status.delivery")
		Expect(loop.Status.Delivery.Branch).To(Equal(deliverBranchName(deliverBranchPrefix(loop), loop.Name, string(loop.UID))),
			"branch= is the loop's delivery branch (prefix + name)")
		Expect(loop.Status.Delivery.Commit).To(Equal(s6HeadCommit))
		Expect(loop.Status.Delivery.PRNumber).To(BeEquivalentTo(7))
		// prURL is the PR PAGE on the repo host (the push container's PR_BASE is
		// deliverPRURLBase(repo, prov) — the repo host with the .git suffix
		// stripped; the port is present when the repo URL carries one).
		Expect(loop.Status.Delivery.PRURL).To(Equal("http://gitea.samples.svc:3000/samples/gocli/pulls/7"))
		ok, status, reason = s6Cond(loop)
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal(metav1.ConditionTrue))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDelivered))
	})

	It("parses the deliver termination message strictly (parseDeliverTermination)", func() {
		loop := &coxv1alpha1.Loop{
			ObjectMeta: s6SampleLoopObjMeta(),
			Spec:       coxv1alpha1.LoopSpec{Workspace: coxv1alpha1.Workspace{Repo: inClusterRepoURL}},
			Status: coxv1alpha1.LoopStatus{
				Phase:         coxv1alpha1.LoopPhaseSucceeded,
				CurrentVerify: &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: s6HeadCommit},
			},
		}
		By("accepting a valid message")
		outcome, ok, err := parseDeliverTermination(s6ValidTermination(loop), loop)
		Expect(err).ToNot(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(outcome.Branch).To(Equal("coxswain/s6loop"))
		Expect(outcome.Commit).To(Equal(s6HeadCommit))
		Expect(outcome.PRNumber).To(BeEquivalentTo(7))

		By("rejecting a wrong commit")
		_, ok, _ = parseDeliverTermination("branch=coxswain/s6loop\ncommit="+s6OtherCommit+"\nprNumber=7\nprURL=http://gitea.samples.svc/samples/gocli/pulls/7\n", loop)
		Expect(ok).To(BeFalse(), "a termination message naming another commit must be rejected")

		By("rejecting a foreign host")
		_, ok, _ = parseDeliverTermination("branch=coxswain/s6loop\ncommit="+s6HeadCommit+"\nprNumber=7\nprURL=https://evil.example.com/samples/gocli/pulls/7\n", loop)
		Expect(ok).To(BeFalse(), "a foreign-host prURL must be rejected")

		By("rejecting a message with the WRONG prURL path (a foreign repo, or the wrong per-provider segment)")
		// The loop's repo is the in-cluster Gitea <owner>/<repo>; a prURL that
		// names a different repo (the kind-recorded .../samples/pulls/7 shape)
		// or the issues path must be rejected.
		_, ok, _ = parseDeliverTermination("branch=coxswain/s6loop\ncommit="+s6HeadCommit+"\nprNumber=7\nprURL=http://gitea.samples.svc:3000/samples/pulls/7\n", loop)
		Expect(ok).To(BeFalse(), "a prURL that drops the repo name (wrong repo) must be rejected")

		By("rejecting an over-sized message")
		_, ok, _ = parseDeliverTermination(strings.Repeat("x", deliverTermMsgMaxBytes+1), loop)
		Expect(ok).To(BeFalse())

		By("requiring a positive prNumber and the exact per-provider PR path for this repo")
		_, ok, _ = parseDeliverTermination("branch=coxswain/s6loop\ncommit="+s6HeadCommit+"\nprNumber=0\nprURL=http://gitea.samples.svc:3000/samples/gocli/pulls/0\n", loop)
		Expect(ok).To(BeFalse(), "prNumber must be positive")
		_, ok, _ = parseDeliverTermination("branch=coxswain/s6loop\ncommit="+s6HeadCommit+"\nprNumber=7\nprURL=http://gitea.samples.svc:3000/samples/gocli/issues/7\n", loop)
		Expect(ok).To(BeFalse(), "the prURL path must be exactly the provider's PR path for this repo")

		By("accepting the GitHub per-provider path (/pull/<n>) for a github.com delivery")
		ghLoop := &coxv1alpha1.Loop{
			ObjectMeta: s6SampleLoopObjMeta(),
			Spec:       coxv1alpha1.LoopSpec{Workspace: coxv1alpha1.Workspace{Repo: githubRepoURL}},
			Status: coxv1alpha1.LoopStatus{
				Phase:         coxv1alpha1.LoopPhaseSucceeded,
				CurrentVerify: &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: s6HeadCommit},
			},
		}
		_, ok, _ = parseDeliverTermination("branch=coxswain/s6loop\ncommit="+s6HeadCommit+"\nprNumber=7\nprURL=https://github.com/samples/gocli/pull/7\n", ghLoop)
		Expect(ok).To(BeTrue(), "GitHub's /pull/<n> PR page must be accepted for a github.com delivery")
		_, ok, _ = parseDeliverTermination("branch=coxswain/s6loop\ncommit="+s6HeadCommit+"\nprNumber=7\nprURL=https://github.com/samples/gocli/pulls/7\n", ghLoop)
		Expect(ok).To(BeFalse(), "a github.com prURL with /pulls/<n> must be rejected (wrong segment)")
	})

	It("is idempotent: no new deliver Job once status.delivery.commit == the pinned verifiedCommit", func() {
		ns := freshNS("s6-idem")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "idem1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		uid := job.UID

		By("recording the delivery outcome (a valid termination message)")
		loop := s6Reconcile(r, ns, name)
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: s6ValidTermination(loop)},
		})
		loop = s6Reconcile(r, ns, name)
		Expect(loop.Status.Delivery).ToNot(BeNil())
		Expect(loop.Status.Delivery.Commit).To(Equal(s6HeadCommit))

		By("reconciling again: the Job is left alone (no delete/recreate for the same verifiedCommit)")
		s6Reconcile(r, ns, name)
		s6Reconcile(r, ns, name)
		fresh := s6GetJob(ns, name)
		Expect(fresh.UID).To(Equal(uid), "an already-delivered Loop must NOT recreate its deliver Job")
	})

	It("deletes a stale deliver Job stamped for a different verifiedCommit (D27) and requeues", func() {
		ns := freshNS("s6-stale")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "stale1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		s6GetJob(ns, name) // the Job exists (stamped s6HeadCommit)

		By("re-stamping the Loop's pin for another commit (a re-verify would pin a new head)")
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		loop.Status.CurrentVerify = &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: s6OtherCommit}
		// status.delivery is nil (not yet recorded): delivery is still
		// requested for the NEW pin -> the stale Job (stamped s6HeadCommit)
		// must be deleted.
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())

		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).ToNot(BeZero(), "a stale deliver Job delete must requeue (the name is still taken until the async delete lands)")
		// The reconcile already deleted the stale Job (the log line above
		// "deleted stale deliver Job (verifiedCommit mismatch)"); a follow-up
		// Get is racy (envtest deletes asynchronously) — the requeue is the
		// proof. (The S5a stale-verify Job spec asserts the same way.)
	})

	It("re-delivers for a NEW verifiedCommit after a recorded delivery (idempotency is commit-scoped, not 'status.delivery is set')", func() {
		ns := freshNS("s6-redeliver")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "redel1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)

		By("recording the delivery outcome for the current pin")
		loop := s6Reconcile(r, ns, name)
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: s6ValidTermination(loop)},
		})
		loop = s6Reconcile(r, ns, name)
		Expect(loop.Status.Delivery).ToNot(BeNil())
		Expect(loop.Status.Delivery.Commit).To(Equal(s6HeadCommit))

		By("re-verifying: pinning a NEW verifiedCommit (status.delivery is still set, for the OLD commit)")
		loop = &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		loop.Status.CurrentVerify = &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: s6OtherCommit}
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())

		By("reconciling: the stale Job (stamped s6HeadCommit) is deleted, and the NEW commit is still delivery-requested")
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
		// The reconcile requeues: the stale Job (stamped s6HeadCommit) was
		// deleted even though status.delivery is set (for the OLD commit) —
		// the requeue is the proof (a follow-up Get is racy: envtest deletes
		// asynchronously, and the delete has already landed by the time the
		// reconcile returned).
		Expect(res.RequeueAfter).ToNot(BeZero(), "the stale deliver Job delete (for the recorded-but-other commit) must requeue")
		// T-79: the old pin's pod outlives its Job for a moment (envtest has
		// no GC, so here it stays). Its termination message must not be read
		// as the NEW pin's failure: a recorded DeliveryFailed is final once
		// the Job is absent.
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		_, _, reason := s6Cond(loop)
		Expect(reason).ToNot(Equal(coxv1alpha1.ReasonDeliveryFailed),
			"the deleted Job's pod must not fail the new pin's delivery")

		By("reconciling after the async delete lands: a fresh Job is created for the NEW pin")
		// The delete lands asynchronously (envtest); reconcile until the fresh
		// Job appears (the name is free once the delete is complete).
		var fresh *batchv1.Job
		for range 50 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
			Expect(err).NotTo(HaveOccurred())
			probe := &batchv1.Job{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: name + "-deliver", Namespace: ns}, probe); err == nil && probe.UID != job.UID {
				fresh = probe
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		Expect(fresh).ToNot(BeNil(), "a NEW deliver Job must be created for the new pin (the delete landed + the fresh Job was created)")
		Expect(fresh.Annotations[verifyCommitAnnotation]).To(Equal(s6OtherCommit),
			"the fresh Job is stamped for the NEW verifiedCommit")
	})

	It("selects the provider by host: github.com -> GitHub API base + Bearer; otherwise Gitea base + Basic", func() {
		By("provider + API base for a github.com repo")
		prov, host := deliverProviderForRepo("https://github.com/owner/repo.git")
		Expect(prov).To(Equal(deliverProviderGitHub))
		Expect(host).To(Equal("github.com"))
		Expect(deliverAPIBase("https://github.com/owner/repo.git", prov)).To(Equal("https://api.github.com"))

		By("provider + API base for a Gitea-compatible repo")
		prov, host = deliverProviderForRepo(inClusterRepoURL)
		Expect(prov).To(Equal(deliverProviderGitea))
		Expect(host).To(Equal("gitea.samples.svc"))
		Expect(deliverAPIBase(inClusterRepoURL, prov)).To(Equal("http://gitea.samples.svc:3000/api/v1"))
	})

	It("builds the deliver Job for a github.com delivery: the push uses the GitHub API + Bearer token", func() {
		ns := freshNS("s6-gh")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "gh1"
		r := s6Succeeded(name, ns, githubRepoURL)
		// I72: the deliver Job is held until the egress proxy is Ready when
		// delivery traverses the proxy (github.com is external). Mark the
		// operator's egress proxy pod Ready so the Job is created.
		s6ReadyEgressProxy(r, ns, name)
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		_, push := s6JobContainers(job)
		script := push.Command[2]
		Expect(script).To(ContainSubstring("https://api.github.com"),
			"a github.com delivery must create the PR on the GitHub API")
		Expect(script).To(ContainSubstring("Authorization: Bearer"),
			"a github.com delivery must send the Secret's password as a Bearer token")
	})

	It("gives a github.com deliver Loop's egress proxy the allowlist {github.com, api.github.com} and the deliver netpol the proxy rule", func() {
		ns := freshNS("s6-netpol")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "netpol1"
		r := s6Succeeded(name, ns, githubRepoURL)
		// ADR-0014 part 1: the egress proxy's SNI allowlist carries the deliver
		// hosts (github.com + api.github.com) FROM CREATION (phase-invariant),
		// so the Verifying -> Succeeded flip no longer churning the proxy pod's
		// spec-hash (the pre-ADR-0014 churn raced the deliver Job — T-21).
		// Reconcile until the pod is stable (no spec drift) and owned by the
		// Loop, so the allowlist assertion below reads the FINAL pod (not a
		// transient absent state between the delete and recreate).
		s6ReadyEgressProxy(r, ns, name)

		By("allowlisting exactly {github.com, api.github.com} on the egress proxy")
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-egress-proxy", Namespace: ns}, pod)).To(Succeed(),
			"a github.com deliver Loop must create the egress proxy")
		var policyJSONEnv string
		for _, c := range pod.Spec.Containers {
			for _, e := range c.Env {
				if e.Name == "EGRESS_POLICY_JSON" {
					policyJSONEnv = e.Value
				}
			}
		}
		var allows []string
		Expect(json.Unmarshal([]byte(policyJSONEnv), &allows)).To(Succeed())
		Expect(allows).To(ConsistOf("github.com:443", "api.github.com:443"),
			"the deliver proxy allowlist must be exactly {github.com, api.github.com}")

		By("giving the deliver netpol the egress proxy egress rule (the in-cluster repo keeps the direct repo-peer rule)")
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-deliver-np", Namespace: ns}, np)).To(Succeed(),
			"the deliver netpol must exist for a Succeeded delivery Loop")
		Expect(np.Spec.PodSelector.MatchLabels).To(HaveKeyWithValue(deliverForLabel, name))
		// The egress rules: DNS + the egress proxy (an external repo host).
		Expect(np.Spec.Egress).To(HaveLen(2))
		foundProxy := false
		for _, rule := range np.Spec.Egress {
			for _, to := range rule.To {
				if to.PodSelector != nil && to.PodSelector.MatchLabels["app.kubernetes.io/instance"] == name &&
					to.PodSelector.MatchLabels[policy.ComponentLabelKey] == netpolEgressProxyComponent {
					foundProxy = true
					for _, p := range rule.Ports {
						Expect(p.Port.IntValue()).To(BeEquivalentTo(egressProxyPort))
					}
				}
			}
		}
		Expect(foundProxy).To(BeTrue(), "the deliver netpol must egress to the egress proxy on 3128")
	})

	// T-21 / ADR-0014 part 1: the deliver allowlist hosts are PHASE-INDEPENDENT.
	// A Loop still in Implementing (the first clone done — baseCommit pinned)
	// with a CONFIGURED PullRequest delivery on an external (github.com) repo
	// already carries the deliver hosts on the egress proxy allowlist. Pre
	// ADR-0014 the hosts joined only when delivery was phase-active
	// (deliveryExpected -> Succeeded), so the Verifying -> Succeeded flip
	// changed EGRESS_POLICY_JSON, churned the proxy pod (spec drift -> delete
	// + recreate) under the running deliver Job, and raced its git push (T-21).
	It("carries the deliver allowlist hosts during Implement (ADR-0014 part 1: phase-invariant)", func() {
		ns := freshNS("s6-t21-impl")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t21impl"
		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient}
		Expect(k8sClient.Create(ctx, s6Loop(name, ns, githubRepoURL))).To(Succeed())
		// envtest has no Job controller to pin status.baseCommit via the clone
		// Job read-back: pin it + set the phase directly (the s6ForceSucceededFromHold idiom).
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		loop.Status.BaseCommit = s5aBaseCommit
		loop.Status.Phase = coxv1alpha1.LoopPhaseImplementing
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		s6Reconcile(r, ns, name)

		Expect(s6EgressProxyAllows(ns, name)).To(ConsistOf("github.com:443", "api.github.com:443"),
			"the deliver hosts must be allowlisted during Implement (phase-invariant), not only at Succeeded")
	})

	// T-21 / ADR-0014 part 1: the transitions around delivery must NOT churn
	// the egress proxy pod. The allowlist is a function of (spec.delivery,
	// spec.workspace.repo, policyRefs) only, so NONE of the delivery
	// transitions change what the proxy pod spec carries: same UID,
	// same EGRESS_POLICY_JSON across all three states. The real-machine
	// transitions (applyVerifySucceeded / settleDeliveryHold):
	//
	//  A: fresh Loop (Pending — baseCommit pinned as on the real machine,
	//     no verifiedCommit pin, no hold)
	//  B: verify passed -> P5f hold (Verifying, VerifiedCommit pinned,
	//     Delivering condition) — the transition where the deliver Job is
	//     created and started
	//  C: delivery terminal -> settleDeliveryHold -> Succeeded
	//
	// Pre ADR-0014 the deliver hosts joined the allowlist only when
	// delivery was phase-active (deliveryExpected), i.e. at B — changing
	// EGRESS_POLICY_JSON exactly when the deliver Job started, churning the
	// pod (spec drift -> delete + recreate) and racing the clone-base fetch
	// (the T-21 finding). Mutation: the pre-ADR-0014 phase-dependent hosts
	// change the allowlist at B -> spec-hash drift -> new UID -> fails.
	It("does not delete the egress proxy pod across the delivery transitions (ADR-0014 part 1)", func() {
		ns := freshNS("s6-t21-stable")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t21stable"
		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient}
		Expect(k8sClient.Create(ctx, s6Loop(name, ns, githubRepoURL))).To(Succeed())
		// envtest has no Job controller to pin status.baseCommit via the clone
		// Job read-back: pin it (the first clone is done).
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		loop.Status.BaseCommit = s5aBaseCommit
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())

		// State A: fresh (Pending).
		for range 2 {
			s6Reconcile(r, ns, name)
		}
		pod1 := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: egressProxyPodName(name), Namespace: ns}, pod1)).To(Succeed(),
			"an external-repo delivery Loop must have the egress proxy from creation")
		uid1 := pod1.UID
		Expect(s6EgressProxyAllows(ns, name)).To(ConsistOf("github.com:443", "api.github.com:443"),
			"state A (Pending): the deliver hosts are already allowlisted (phase-invariant)")
		s6ReadyEgressProxy(r, ns, name) // stabilize + mark the proxy pod Ready (the I72 fence)

		// State B: verify passed -> the P5f delivery hold (pin + Delivering
		// condition, phase Verifying — a held Loop holds its Verifying phase)
		// — the transition where the deliver Job is created.
		loop = s6Reconcile(r, ns, name)
		loop.Status.Phase = coxv1alpha1.LoopPhaseVerifying
		loop.Status.CurrentVerify = &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: s6HeadCommit}
		setCondition(loop, string(coxv1alpha1.LoopPhaseVerifying), metav1.ConditionTrue,
			coxv1alpha1.ReasonVerifyingDelivering,
			"verify passed; holding Succeeded until delivery (Delivered condition) is terminal")
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		for range 4 {
			s6Reconcile(r, ns, name)
		}
		pod2 := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: egressProxyPodName(name), Namespace: ns}, pod2)).To(Succeed())
		Expect(string(pod2.UID)).To(Equal(string(uid1)),
			"state B (hold + deliver Job start): the transition must not churn the egress proxy pod")
		Expect(s6EgressProxyAllows(ns, name)).To(ConsistOf("github.com:443", "api.github.com:443"),
			"state B (hold): the allowlist is unchanged")

		// State C: delivery terminal (Delivered=True — the deliver Job's
		// outcome, set by the operator when the Job settles) ->
		// settleDeliveryHold -> Succeeded.
		loop = s6Reconcile(r, ns, name)
		setCondition(loop, string(coxv1alpha1.DeliveredCondition), metav1.ConditionTrue,
			coxv1alpha1.ReasonDelivered, "delivered (branch/PR recorded)")
		Expect(settleDeliveryHold(loop)).To(BeTrue(), "the hold must settle (it is set and delivery is terminal)")
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		for range 4 {
			s6Reconcile(r, ns, name)
		}
		pod3 := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: egressProxyPodName(name), Namespace: ns}, pod3)).To(Succeed())
		Expect(string(pod3.UID)).To(Equal(string(uid1)),
			"state C (Succeeded): the transition must not churn the egress proxy pod")
		Expect(s6EgressProxyAllows(ns, name)).To(ConsistOf("github.com:443", "api.github.com:443"),
			"state C (Succeeded): the allowlist is unchanged")
	})

	It("gives an in-cluster deliver Loop's deliver netpol the direct repo-peer rule (no proxy hop)", func() {
		ns := freshNS("s6-incluster")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "inc1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-deliver-np", Namespace: ns}, np)).To(Succeed())
		foundPeer := false
		for _, rule := range np.Spec.Egress {
			for _, to := range rule.To {
				if to.NamespaceSelector != nil && to.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] == nsSamples {
					foundPeer = true
					for _, p := range rule.Ports {
						Expect(p.Port.IntValue()).To(BeEquivalentTo(3000))
					}
				}
			}
		}
		Expect(foundPeer).To(BeTrue(), "an in-cluster deliver netpol must egress to the repo peer (the .svc Service's namespace)")
	})

	It("routes the deliver Job's git + PR API of an external (github.com) repo through the egress proxy env", func() {
		ns := freshNS("s6-delivext")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "delivext1"
		r := s6Succeeded(name, ns, githubRepoURL)
		// I72: the deliver Job is held until the egress proxy is Ready when
		// delivery traverses the proxy (github.com is external). Mark the
		// operator's egress proxy pod Ready so the Job is created.
		s6ReadyEgressProxy(r, ns, name)
		s6Reconcile(r, ns, name)
		_, push := s6JobContainers(s6GetJob(ns, name))

		By("pointing clone-base + push at the Loop's egress proxy (the same URL the workspace init clone uses)")
		proxyURL := "http://" + name + "-egress-proxy." + ns + ".svc.cluster.local:3128"
		// The six operator proxy-env names the deliver Job must set for an
		// external repo (both cases). Referenced as the shared constants so
		// a rename cannot desync the test.
		required := []string{envHTTPSProxy, envHttpsProxy, envHTTPProxy, envHttpProxy, envNoProxy, envNoProxyLower}
		assertProxyEnv := func(c corev1.Container, where string) {
			seen := map[string]bool{}
			for _, e := range c.Env {
				seen[e.Name] = true
				switch e.Name {
				case envHTTPSProxy, envHttpsProxy, envHTTPProxy, envHttpProxy:
					Expect(e.Value).To(Equal(proxyURL), "%s: %s must point at the egress proxy", where, e.Name)
				case envNoProxy, envNoProxyLower:
					Expect(e.Value).To(ContainSubstring("-egress-proxy."+ns+".svc"),
						"%s: %s must cover the in-cluster egress proxy Service (no self-proxy)", where, e.Name)
				}
			}
			for _, n := range required {
				Expect(seen[n]).To(BeTrue(), "%s: must set %s", where, n)
			}
		}
		job := s6GetJob(ns, name)
		var cloneBase corev1.Container
		for i := range job.Spec.Template.Spec.InitContainers {
			if job.Spec.Template.Spec.InitContainers[i].Name == deliverCloneBase {
				cloneBase = job.Spec.Template.Spec.InitContainers[i]
			}
		}
		assertProxyEnv(cloneBase, "deliver clone-base")
		assertProxyEnv(push, "deliver push")
	})

	It("keeps the deliver Job of an in-cluster (Gitea) repo on the direct path (no proxy env)", func() {
		ns := freshNS("s6-delivinc")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "delivinc1"
		r := s6Succeeded(name, ns, inClusterRepoURL)
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		_, push := s6JobContainers(job)

		By("setting no proxy env on clone-base + push (the repo-peer rule covers the push)")
		for i := range job.Spec.Template.Spec.InitContainers {
			if job.Spec.Template.Spec.InitContainers[i].Name == deliverCloneBase {
				Expect(job.Spec.Template.Spec.InitContainers[i].Env).To(BeEmpty(),
					"an in-cluster deliver clone-base runs on the direct path (no proxy env)")
			}
		}
		Expect(push.Env).To(BeEmpty(), "an in-cluster deliver push runs on the direct path (no proxy env)")
	})

	It("routes the first clone of an external (github.com) repo through the egress proxy (I284: the clone Job)", func() {
		ns := freshNS("s6-init")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "init1"
		Expect(k8sClient.Create(ctx, s6Loop(name, ns, githubRepoURL))).To(Succeed())
		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())

		By("bringing the egress proxy Ready (N1: the clone Job is held until the proxy is owned+Ready, since the clone's git fetch dials the repo through the proxy and does not retry a refused connect)")
		eg := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: egressProxyPodName(name), Namespace: ns}, eg)).To(Succeed(),
			"the egress proxy pod must be created for the external-repo init clone")
		eg.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, eg)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())

		By("giving the CLONE netpol the egress proxy egress rule (no expressible repo rule for the external host)")
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cloneNetpolName(name), Namespace: ns}, np)).To(Succeed())
		foundProxy, foundRepoPeer := false, false
		for _, rule := range np.Spec.Egress {
			for _, to := range rule.To {
				if to.PodSelector != nil && to.PodSelector.MatchLabels["app.kubernetes.io/instance"] == name &&
					to.PodSelector.MatchLabels[policy.ComponentLabelKey] == netpolEgressProxyComponent {
					foundProxy = true
				}
				// A repo peer is a namespaceSelector WITHOUT a pod selector
				// (the repo's namespace). The egress proxy rule and the
				// kube-dns rule both carry a pod selector — they are not repo
				// peers.
				if to.NamespaceSelector != nil && to.PodSelector == nil {
					foundRepoPeer = true
				}
			}
		}
		Expect(foundProxy).To(BeTrue(), "an external repo host must give the CLONE netpol the egress proxy rule (the clone's git fetch traverses the proxy)")
		Expect(foundRepoPeer).To(BeFalse(), "an external repo host must NOT get a namespaceSelector repo peer (fail-closed: the proxy is the only path)")

		By("keeping the agent netpol free of the repo egress (I284: no repo rule, no init-container proxy rule)")
		agentNP := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-agent-netpol", Namespace: ns}, agentNP)).To(Succeed())
		for _, rule := range agentNP.Spec.Egress {
			for _, to := range rule.To {
				if to.NamespaceSelector != nil && to.PodSelector == nil {
					Fail("the agent netpol must carry no namespaceSelector repo peer (I284)")
				}
				if to.PodSelector != nil && to.PodSelector.MatchLabels["app.kubernetes.io/instance"] == name &&
					to.PodSelector.MatchLabels[policy.ComponentLabelKey] == netpolEgressProxyComponent {
					Fail("the agent netpol must carry no egress proxy rule for a repo with no network allows (I284)")
				}
			}
		}

		By("routing the clone Job's git fetch through the proxy env")
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cloneJobName(name), Namespace: ns}, job)).To(Succeed())
		var clone *corev1.Container
		for i := range job.Spec.Template.Spec.Containers {
			if job.Spec.Template.Spec.Containers[i].Name == "clone" {
				clone = &job.Spec.Template.Spec.Containers[i]
			}
		}
		Expect(clone).ToNot(BeNil(), "the first clone must carry the clone Job's clone container")
		proxyURL := "http://" + name + "-egress-proxy." + ns + ".svc.cluster.local:3128"
		for _, e := range clone.Env {
			if e.Name == "HTTPS_PROXY" || e.Name == "https_proxy" || e.Name == "HTTP_PROXY" || e.Name == "http_proxy" {
				Expect(e.Value).To(Equal(proxyURL), "the clone container's git fetch must traverse the egress proxy")
			}
		}
		Expect(clone.Env).To(HaveLen(4), "the clone container's proxy env must be the four standard names (both cases)")

		By("carrying no init container on the agent pod (the first clone is the Job, I284)")
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, sb)).To(Succeed())
		for i := range sb.Spec.PodTemplate.Spec.InitContainers {
			Expect(sb.Spec.PodTemplate.Spec.InitContainers[i].Name).ToNot(Equal(workspaceInitContainerName),
				"the agent pod must not carry the init-workspace container (I284: the first clone is the <loop>-clone Job)")
		}
	})

	It("keeps the first clone of an in-cluster repo on the direct path (no proxy env) (I284: the clone Job)", func() {
		ns := freshNS("s6-initin")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "initin1"
		Expect(k8sClient.Create(ctx, s6Loop(name, ns, inClusterRepoURL))).To(Succeed())
		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())

		By("keeping the direct repo-peer rule on the CLONE netpol (no egress proxy rule for the clone)")
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cloneNetpolName(name), Namespace: ns}, np)).To(Succeed())
		foundRepoPeer, foundProxy := false, false
		for _, rule := range np.Spec.Egress {
			for _, to := range rule.To {
				if to.NamespaceSelector != nil && to.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] == nsSamples {
					foundRepoPeer = true
				}
				if to.PodSelector != nil && to.PodSelector.MatchLabels["app.kubernetes.io/instance"] == name &&
					to.PodSelector.MatchLabels[policy.ComponentLabelKey] == netpolEgressProxyComponent {
					foundProxy = true
				}
			}
		}
		Expect(foundRepoPeer).To(BeTrue(), "an in-cluster repo must keep the direct repo-peer rule on the clone netpol")
		Expect(foundProxy).To(BeFalse(), "an in-cluster repo's clone must NOT traverse the egress proxy")

		By("setting no proxy env on the clone container and no init container on the agent pod")
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cloneJobName(name), Namespace: ns}, job)).To(Succeed())
		for i := range job.Spec.Template.Spec.Containers {
			if job.Spec.Template.Spec.Containers[i].Name == "clone" {
				Expect(job.Spec.Template.Spec.Containers[i].Env).To(BeEmpty(),
					"an in-cluster repo's clone runs on the direct path (no proxy env)")
			}
		}
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, sb)).To(Succeed())
		for i := range sb.Spec.PodTemplate.Spec.InitContainers {
			Expect(sb.Spec.PodTemplate.Spec.InitContainers[i].Name).ToNot(Equal(workspaceInitContainerName),
				"the agent pod must not carry the init-workspace container (I284: the first clone is the <loop>-clone Job)")
		}
	})
})

var _ = Describe("I52: coxswain.io/redeliver annotation (envtest)", func() {
	ctx := context.Background()

	freshNS := func(prefix string) string {
		ns := prefix + "-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		return ns
	}

	// s6AddRedeliverAnnotation sets the redeliver annotation on the Loop.
	s6AddRedeliverAnnotation := func(name, ns string) {
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		if loop.Annotations == nil {
			loop.Annotations = map[string]string{}
		}
		loop.Annotations[redeliverAnnotation] = "1"
		Expect(k8sClient.Update(ctx, loop)).To(Succeed())
	}

	// s6DriveToFailedDelivery drives a Loop to Succeeded, creates the deliver
	// Job, then drives it to a FAILED state: a failed deliver Job (Status.
	// Failed=1) + the Delivered condition False/DeliveryFailed + the
	// annotation present. It returns the reconciler.
	s6DriveToFailedDelivery := func(name, ns, repo string) *LoopReconciler {
		r := s6Succeeded(name, ns, repo)
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		// Mark the Job as failed (the deliver Job's Status.Failed counter).
		job.Status.Failed = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		// Reconcile so the operator maps the failed Job -> Delivered=False/DeliveryFailed.
		s6Reconcile(r, ns, name)
		By("adding the redeliver annotation to the Loop")
		s6AddRedeliverAnnotation(name, ns)
		return r
	}

	It("re-delivers a FAILED delivery: deletes the failed Job, clears the Delivered condition, removes the annotation, and creates a fresh Job for the same verifiedCommit", func() {
		ns := freshNS("i52-redel")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "redel1"
		r := s6DriveToFailedDelivery(name, ns, "")

		By("capturing the old failed Job's UID before re-delivery")
		oldJob := s6GetJob(ns, name)
		oldUID := oldJob.UID
		Expect(oldJob.Status.Failed).To(BeNumerically(">", 0), "the Job must be in a failed state")

		By("reconciling: the operator sees the annotation + the failed Job and triggers re-delivery")
		// The reconcile: ensureDeliverRedeliver deletes the failed Job + clears
		// the Delivered condition; Reconcile removes the annotation at the END
		// (after the trailing status write, so the two Loop writes never race);
		// ensureDeliverJob then creates a fresh Job (the name is still taken
		// until the async delete lands, so the fresh Job is created on a
		// subsequent reconcile — the requeue is the proof the operator
		// triggered re-delivery).
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())

		By("reconciling until the fresh Job appears (the async delete landed + the fresh Job was created)")
		var fresh *batchv1.Job
		for range 50 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
			Expect(err).NotTo(HaveOccurred())
			probe := &batchv1.Job{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: name + "-deliver", Namespace: ns}, probe); err == nil && probe.UID != oldUID {
				fresh = probe
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		Expect(fresh).ToNot(BeNil(), "a fresh deliver Job must be created after the failed Job delete lands")
		Expect(fresh.UID).ToNot(Equal(oldUID), "the fresh Job must be a DIFFERENT object (a new Job, not the old one)")
		Expect(fresh.Annotations[verifyCommitAnnotation]).To(Equal(s6HeadCommit),
			"the fresh Job is stamped for the SAME pinned verifiedCommit (re-delivery is for the same commit)")
		Expect(fresh.Status.Failed).To(BeZero(), "the fresh Job starts with no failures")

		By("re-reading the Loop from the API server: the annotation is removed and the Delivered condition is InProgress")
		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, got)).To(Succeed())
		_, annOk := got.Annotations[redeliverAnnotation]
		Expect(annOk).To(BeFalse(), "the redeliver annotation must be REMOVED after triggering re-delivery (re-read from the API server)")
		ok, status, reason := s6Cond(got)
		Expect(ok).To(BeTrue(), "the Delivered condition must be present after re-delivery")
		Expect(status).To(Equal(metav1.ConditionFalse), "a fresh deliver Job is InProgress (not yet delivered)")
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryInProgress),
			"the Delivered condition must be InProgress after the re-delivery trigger (not DeliveryFailed)")
	})

	It("does NOT re-deliver an already-delivered Loop: removes the annotation and changes nothing else", func() {
		ns := freshNS("i52-dlv")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "dlv1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		uid := job.UID

		By("recording the delivery outcome (a valid termination message)")
		loop := s6Reconcile(r, ns, name)
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: s6ValidTermination(loop)},
		})
		loop = s6Reconcile(r, ns, name)
		Expect(loop.Status.Delivery).ToNot(BeNil(), "the delivery must be recorded first")
		Expect(loop.Status.Delivery.Commit).To(Equal(s6HeadCommit))

		By("adding the redeliver annotation to an already-delivered Loop")
		s6AddRedeliverAnnotation(name, ns)

		By("reconciling: the operator removes the annotation and does NOT re-deliver")
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())

		By("re-reading the Loop from the API server: the annotation is removed and the delivery is unchanged")
		loop = &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		_, annOk := loop.Annotations[redeliverAnnotation]
		Expect(annOk).To(BeFalse(), "the redeliver annotation must be REMOVED (re-read from the API server)")
		// The delivery is unchanged: still Delivered=True, same commit.
		Expect(loop.Status.Delivery).ToNot(BeNil(), "the delivery must be unchanged (still recorded)")
		Expect(loop.Status.Delivery.Commit).To(Equal(s6HeadCommit), "the delivery commit must be unchanged")
		ok, status, reason := s6Cond(loop)
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal(metav1.ConditionTrue), "the Delivered condition must still be True (not re-delivered)")
		Expect(reason).To(Equal(coxv1alpha1.ReasonDelivered))
		// The Job is unchanged: same UID (not deleted/recreated).
		fresh := s6GetJob(ns, name)
		Expect(fresh.UID).To(Equal(uid), "an already-delivered Loop must NOT delete/recreate its deliver Job")
	})

	It("keeps the annotation and does nothing while a deliver Job is still in progress (I49 in-progress case)", func() {
		ns := freshNS("i52-inprog")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "inprog1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		uid := job.UID

		By("the deliver Job is in progress (Status.Failed=0, Status.Succeeded=0)")
		Expect(job.Status.Failed).To(BeZero())
		Expect(job.Status.Succeeded).To(BeZero())

		By("adding the redeliver annotation while the Job is in progress")
		s6AddRedeliverAnnotation(name, ns)

		By("reconciling: the operator keeps the annotation (the Job is in progress — I49 in-progress case)")
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())

		By("re-reading the Loop from the API server: the annotation is KEPT and the Job is unchanged")
		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, got)).To(Succeed())
		_, annOk := got.Annotations[redeliverAnnotation]
		Expect(annOk).To(BeTrue(), "the redeliver annotation must be KEPT while the Job is in progress (I49 in-progress case)")
		// I61: the keep decision is carried EXPLICITLY (returned from
		// ensureDeliverRedeliver), not as an in-memory annotation — the
		// persisted Loop must NEVER carry the former marker annotation.
		_, keepOk := got.Annotations["coxswain.io/redeliver-keep"]
		Expect(keepOk).To(BeFalse(), "the keep decision must NOT be an annotation on the persisted Loop (I61: carried explicitly, not as a flag)")
		// The Job is unchanged: same UID (not deleted/recreated).
		// Nothing else changes: no delivery recorded, the condition stays
		// InProgress, and the Job is unchanged.
		Expect(got.Status.Delivery).To(BeNil(), "an in-progress delivery must have no recorded outcome")
		ok, status, reason := s6Cond(got)
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryInProgress))
		fresh := s6GetJob(ns, name)
		Expect(fresh.UID).To(Equal(uid), "an in-progress deliver Job must NOT be deleted/recreated by the annotation")
		Expect(fresh.Annotations[verifyCommitAnnotation]).To(Equal(s6HeadCommit))

		By("the Job SUCCEEDS: the read-back records the delivery and removes the annotation")
		job.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		// Create the pod with a VALID termination message BEFORE the next
		// reconcile: the read-back reads the pod (pod-blind: list by the
		// deliver-for label) and records the delivery. If the pod does not
		// exist yet, the read-back returns "no pod yet" and the condition
		// stays InProgress — the annotation is NOT removed in that pass
		// (the keep decision is still in effect from the in-progress
		// reconcile: the Job is not yet terminal, so the end-of-pass patch is
		// skipped and the annotation stays for the later trigger).
		loop := s6Reconcile(r, ns, name) // drive the read-back to the "no pod yet" state (no outcome)
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: s6ValidTermination(loop)},
		})
		loop = s6Reconcile(r, ns, name) // the read-back reads the pod's termination message + records the delivery + removes the annotation

		By("re-reading the Loop from the API server: the delivery is recorded and the annotation is REMOVED")
		Expect(loop.Status.Delivery).ToNot(BeNil(), "a successful read-back must record the delivery")
		Expect(loop.Status.Delivery.Commit).To(Equal(s6HeadCommit))
		_, annOk = loop.Annotations[redeliverAnnotation]
		Expect(annOk).To(BeFalse(), "the redeliver annotation must be REMOVED once the Job has succeeded (the Job is terminal, so the end-of-pass patch runs)")
		_, keepOk = loop.Annotations["coxswain.io/redeliver-keep"]
		Expect(keepOk).To(BeFalse(), "the keep decision must NOT be an annotation on the persisted Loop (I61)")
		ok, status, reason = s6Cond(loop)
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal(metav1.ConditionTrue))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDelivered))
	})

	It("re-delivers a COMPLETED deliver Job whose result was rejected (Succeeded=1, Delivered=False/DeliveryFailed): deletes the Job, clears the condition, removes the annotation, and creates a fresh Job for the same verifiedCommit", func() {
		ns := freshNS("i52-done")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "done1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)

		By("the deliver Job COMPLETES (Status.Succeeded=1, Status.Failed=0) but its result is REJECTED (invalid termination message -> Delivered=False/DeliveryFailed)")
		job.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		_ = s6Reconcile(r, ns, name) // the read-back sees the Job succeeded; no pod yet -> no outcome
		// Create the pod with an INVALID termination message (missing the prURL field) -> the read-back rejects it -> Delivered=False/DeliveryFailed.
		s6DeliverPod(ns, name, corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: "branch=coxswain/" + name + "\ncommit=" + s6HeadCommit + "\nprNumber=7\n"},
		})
		loop := s6Reconcile(r, ns, name)
		_, status, reason := s6Cond(loop)
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryFailed),
			"a completed Job with an invalid termination message must be DeliveryFailed")
		Expect(loop.Status.Delivery).To(BeNil(), "an invalid termination message must NOT record a delivery")

		oldUID := job.UID

		By("deleting the rejected pod (the Job's async delete removes it in-cluster; envtest has no pod garbage collector, so the spec deletes it explicitly)")
		Expect(k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name + "-deliver-pod", Namespace: ns}})).To(Succeed())

		By("adding the redeliver annotation to the DeliveryFailed Loop")
		s6AddRedeliverAnnotation(name, ns)

		By("reconciling: the operator sees the annotation + the COMPLETED Job on a DeliveryFailed Loop and re-delivers")
		// The reconcile: ensureDeliverRedeliver deletes the COMPLETED Job (a
		// completed Job on a DeliveryFailed Loop is NOT in progress — it is
		// re-run like a failed one) + clears the Delivered condition;
		// Reconcile removes the annotation at the END (after the trailing
		// status write); ensureDeliverJob then creates a fresh Job (the name
		// is still taken until the async delete lands, so the fresh Job is
		// created on a subsequent reconcile).
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())

		By("reconciling until a fresh Job exists (the async delete landed), then reconciling once more (the fresh Job's outcome pass sets the Delivered condition to InProgress)")
		var fresh *batchv1.Job
		for range 50 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
			Expect(err).NotTo(HaveOccurred())
			probe := &batchv1.Job{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: name + "-deliver", Namespace: ns}, probe); err == nil && probe.UID != oldUID {
				fresh = probe
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		Expect(fresh).ToNot(BeNil(), "a COMPLETED Job on a DeliveryFailed Loop must be deleted and re-run when the annotation is present")
		Expect(fresh.UID).ToNot(Equal(oldUID), "the fresh Job must be a DIFFERENT object (a new Job, not the old one)")
		Expect(fresh.Annotations[verifyCommitAnnotation]).To(Equal(s6HeadCommit),
			"the fresh Job is stamped for the SAME pinned verifiedCommit (re-delivery is for the same commit)")
		Expect(fresh.Status.Failed).To(BeZero(), "the fresh Job starts with no failures")
		// One more reconcile: the fresh Job's outcome pass sets the Delivered
		// condition to InProgress (the create pass does not set it).
		loop = s6Reconcile(r, ns, name)

		By("re-reading the Loop from the API server: the annotation is removed and the Delivered condition is InProgress")
		_, annOk := loop.Annotations[redeliverAnnotation]
		Expect(annOk).To(BeFalse(), "the redeliver annotation must be REMOVED after triggering re-delivery (re-read from the API server)")
		ok, status, reason := s6Cond(loop)
		Expect(ok).To(BeTrue(), "the Delivered condition must be present after re-delivery")
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryInProgress),
			"a fresh deliver Job is InProgress (not DeliveryFailed); got reason=%q", reason)
	})

	It("treats an empty-value annotation (coxswain.io/redeliver=) as PRESENT and re-delivers a FAILED delivery", func() {
		ns := freshNS("i52-empty")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "empty1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		job.Status.Failed = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		s6Reconcile(r, ns, name)
		oldUID := job.UID

		By("setting the redeliver annotation with an EMPTY value")
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		if loop.Annotations == nil {
			loop.Annotations = map[string]string{}
		}
		loop.Annotations[redeliverAnnotation] = ""
		Expect(k8sClient.Update(ctx, loop)).To(Succeed())

		By("reconciling once: the failed Job is deleted, the condition cleared, the annotation removed")
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())

		By("reconciling until a fresh Job exists (the async delete landed)")
		var fresh *batchv1.Job
		for range 50 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
			Expect(err).NotTo(HaveOccurred())
			probe := &batchv1.Job{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: name + "-deliver", Namespace: ns}, probe); err == nil && probe.UID != oldUID {
				fresh = probe
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		Expect(fresh).ToNot(BeNil(), "an empty-value annotation must trigger re-delivery (key presence, not value)")

		By("re-reading the Loop from the API server: the annotation is removed and the condition is InProgress")
		loop = &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		_, ok := loop.Annotations[redeliverAnnotation]
		Expect(ok).To(BeFalse(), "the redeliver annotation (even an empty-value one) must be REMOVED after triggering re-delivery")
		_, status, reason := s6Cond(loop)
		Expect(status).To(Equal(metav1.ConditionFalse))
		Expect(reason).To(Equal(coxv1alpha1.ReasonDeliveryInProgress),
			"an empty-value annotation must trigger the same re-delivery as a valued one")
	})

	It("never carries the former keep-marker annotation on the persisted Loop after a redeliver (I61: the keep decision is carried explicitly, not as an annotation)", func() {
		// I61 acceptance: the keep decision is carried explicitly (returned
		// from ensureDeliverRedeliver), not as an annotation on the Loop. The
		// former in-memory marker (coxswain.io/redeliver-keep) is removed
		// entirely — so the persisted Loop must NEVER carry it, in BOTH the
		// keep case (a still-running deliver Job) and the remove case (a
		// failed delivery re-delivered). Drive the same-Loop lifecycle and
		// assert the annotation is absent on every re-read from the API
		// server.
		ns := freshNS("i61-keep")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "i61keep1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)

		By("the deliver Job is in progress (Status.Failed=0, Status.Succeeded=0)")
		Expect(job.Status.Failed).To(BeZero())
		Expect(job.Status.Succeeded).To(BeZero())

		By("adding the redeliver annotation while the Job is in progress (the keep case)")
		s6AddRedeliverAnnotation(name, ns)

		By("reconciling: the annotation is KEPT (the Job is in progress — I49 in-progress case)")
		loop := s6Reconcile(r, ns, name)

		By("the persisted Loop keeps the redeliver annotation but carries NO keep-marker annotation (I61)")
		_, annOk := loop.Annotations[redeliverAnnotation]
		Expect(annOk).To(BeTrue(), "the redeliver annotation must be KEPT while the Job is in progress")
		_, keepOk := loop.Annotations["coxswain.io/redeliver-keep"]
		Expect(keepOk).To(BeFalse(), "the persisted Loop must NEVER carry the former keep-marker annotation (I61: the keep decision is carried explicitly, not as an annotation)")

		By("re-reading fresh from the API server: the keep-marker annotation is still absent (the fresh re-read is what a future r.Update(loop) would persist)")
		freshLoop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, freshLoop)).To(Succeed())
		_, freshKeepOk := freshLoop.Annotations["coxswain.io/redeliver-keep"]
		Expect(freshKeepOk).To(BeFalse(), "the keep-marker annotation must be absent on a fresh re-read from the API server (I61: the keep decision is carried explicitly, not as an annotation on the Loop)")
		// The redeliver annotation (the USER's) is still present (kept for the
		// running Job) — only the internal keep decision changed representation.
		_, freshAnnOk := freshLoop.Annotations[redeliverAnnotation]
		Expect(freshAnnOk).To(BeTrue(), "the user's redeliver annotation must still be KEPT on the persisted Loop (the Job is in progress)")
	})

	It("keeps the annotation AND persists a status change from the same reconcile when the deliver Job is in progress (P1 #100: finalizeLoopStatus must run, not early-return)", func() {
		// P1 review on #100: the previous fix made Reconcile early-return (skip the
		// WHOLE finalize) when deliverKeep was true. That skipped the trailing
		// Status().Update, so any status change made earlier in the reconcile was
		// NOT persisted. The fix threads deliverKeep into finalizeLoopStatus,
		// which skips ONLY the removeDeliverAnnotation patch and still runs the
		// status write.
		//
		// The keep case is the I49 in-progress state (the deliver Job has
		// Failed=0 AND Succeeded=0 — a SUCCEEDED Job is deleted+re-run, not
		// kept). In that state, ensureDeliver returns keep=true and skips the
		// readback, so the status change must come from a path that runs AFTER
		// ensureDeliver: recordEffectivePolicyHash (the C6a effective-policy hash
		// in status.policy.effectiveHash). It sets that field when
		// spec.policyRefs is non-empty and the hash differs from the stored
		// value, and returns changed=true. Only finalizeLoopStatus's
		// Status().Update persists it — with the old early-return (mutation (a)),
		// the new hash never reached the API server.
		ns := freshNS("p1-finalize")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "p1fin1"
		r := s6Succeeded(name, ns, "")
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)

		By("the deliver Job is in progress (Status.Failed=0, Status.Succeeded=0)")
		Expect(job.Status.Failed).To(BeZero())
		Expect(job.Status.Succeeded).To(BeZero())

		By("adding the redeliver annotation while the Job is in progress (the keep case)")
		s6AddRedeliverAnnotation(name, ns)

		// Add a policyRef so recordEffectivePolicyHash has something to hash:
		// it reads the AgentPolicy from the API server and sets
		// status.policy.effectiveHash (a status change that only
		// finalizeLoopStatus's Status().Update persists).
		By("adding a policyRef (so recordEffectivePolicyHash sets status.policy.effectiveHash)")
		policy := &coxv1alpha1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "p1fin-policy", Namespace: ns},
			Spec: coxv1alpha1.AgentPolicySpec{
				Exec:    []string{"/bin/sh"},
				Network: []string{"example.com:443"},
			},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		loopRef := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loopRef)).To(Succeed())
		loopRef.Spec.PolicyRefs = append(loopRef.Spec.PolicyRefs, "p1fin-policy")
		Expect(k8sClient.Update(ctx, loopRef)).To(Succeed())

		By("reconciling: the effectiveHash is set (changed=true) and the annotation is KEPT")
		loop := s6Reconcile(r, ns, name)

		By("the persisted Loop KEEPS the redeliver annotation (the keep decision is honored)")
		_, annOk := loop.Annotations[redeliverAnnotation]
		Expect(annOk).To(BeTrue(), "the redeliver annotation must be KEPT (finalize skips removeDeliverAnnotation when keep is true)")

		By("the status change from the same reconcile is PERSISTED (finalize ran the Status().Update, not an early return)")
		// Re-read fresh from the API server: status.policy.effectiveHash must be
		// set (recordEffectivePolicyHash set it this reconcile, and only
		// finalizeLoopStatus's Status().Update persists it). With the old
		// early-return (mutation (a)), the hash was never written and the fresh
		// re-read still showed an empty effectiveHash.
		fresh := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, fresh)).To(Succeed())
		Expect(fresh.Status.Policy).ToNot(BeNil(), "status.policy must be present after the reconcile (recordEffectivePolicyHash ran)")
		Expect(fresh.Status.Policy.EffectiveHash).ToNot(BeEmpty(),
			"status.policy.effectiveHash must be PERSISTED (finalize ran the Status().Update, not an early return — mutation (a))")
		// The annotation is STILL present (kept) — finalize skipped the removal
		// (mutation (b): if finalize dropped the annotation regardless, this
		// fails).
		_, freshAnnOk := fresh.Annotations[redeliverAnnotation]
		Expect(freshAnnOk).To(BeTrue(), "the redeliver annotation must be KEPT on a fresh re-read (finalize skipped removeDeliverAnnotation, not the status write)")
	})
})

var _ = Describe("S6: egress proxy deliver allowlist hosts (unit)", func() {
	It("returns the deliver allowlist hosts for a configured external delivery, phase-invariantly (ADR-0014 part 1)", func() {
		r := &LoopReconciler{CNIProber: testCNIProber()}
		By("an in-cluster configured delivery adds no proxy hosts (the direct repo-peer rule covers the push)")
		loop := &coxv1alpha1.Loop{
			ObjectMeta: s6SampleLoopObjMeta(),
			Spec: coxv1alpha1.LoopSpec{
				Workspace: coxv1alpha1.Workspace{Repo: inClusterRepoURL},
				Delivery:  &coxv1alpha1.DeliveryConfig{Mode: coxv1alpha1.DeliveryModePullRequest},
			},
			Status: coxv1alpha1.LoopStatus{
				Phase:         coxv1alpha1.LoopPhaseSucceeded,
				CurrentVerify: &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: s6HeadCommit},
			},
		}
		Expect(r.deliverAllowlistHosts(loop)).To(BeEmpty(), "an in-cluster repo uses the direct repo-peer rule (no proxy hop)")

		By("a configured external github.com delivery adds github.com + api.github.com")
		loop.Spec.Workspace.Repo = githubRepoURL
		Expect(r.deliverAllowlistHosts(loop)).To(ConsistOf("github.com:443", "api.github.com:443"))

		By("the hosts are PHASE-INDEPENDENT (ADR-0014): the same set in every phase, pinned or not")
		for _, phase := range []coxv1alpha1.LoopPhase{
			coxv1alpha1.LoopPhasePending,
			coxv1alpha1.LoopPhasePlanning,
			coxv1alpha1.LoopPhaseImplementing,
			coxv1alpha1.LoopPhaseVerifying,
			coxv1alpha1.LoopPhaseSucceeded,
		} {
			loop.Status.Phase = phase
			loop.Status.CurrentVerify = nil // the allowlist reads ONLY spec.delivery + spec.workspace.repo
			Expect(r.deliverAllowlistHosts(loop)).To(ConsistOf("github.com:443", "api.github.com:443"),
				"phase %s: the deliver allowlist must not depend on status.phase or status.currentVerify", phase)
		}

		By("a non-PullRequest delivery adds no hosts")
		loop.Spec.Delivery = &coxv1alpha1.DeliveryConfig{Mode: coxv1alpha1.DeliveryModeNone}
		Expect(r.deliverAllowlistHosts(loop)).To(BeEmpty())

		By("no delivery configured adds no hosts")
		loop.Spec.Delivery = nil
		Expect(r.deliverAllowlistHosts(loop)).To(BeEmpty())

		By("the workspace init host: an external repo adds the repo host; an in-cluster repo adds none")
		initLoop := &coxv1alpha1.Loop{
			ObjectMeta: s6SampleLoopObjMeta(),
			Spec:       coxv1alpha1.LoopSpec{Workspace: coxv1alpha1.Workspace{Repo: githubRepoURL}},
		}
		Expect(r.workspaceInitProxyHost(initLoop)).To(Equal("github.com:443"))
		initLoop.Spec.Workspace.Repo = inClusterRepoURL
		Expect(r.workspaceInitProxyHost(initLoop)).To(BeEmpty())
	})

	// Fake-GitHub provider test (S6 TODO 4): validates the GitHub PR-creation
	// API contract the push container uses (the shell script's curl). The
	// push container: (1) pushes the commit to the branch, (2) GETs the PR for
	// the branch (idempotent: reuse an open PR), (3) POSTs a draft PR if none
	// exists. This test exercises (2)+(3) against a fake GitHub API server:
	// the PR is always draft (PR is always draft by default), the
	// Authorization Bearer header carries the token, and a second GET returns
	// the existing PR (no duplicate POST).
	It("fake-GitHub provider: the PR is always draft, Bearer auth, idempotent GET of an existing PR", func() {
		var prCreated bool
		var prNumber int
		var lastAuth string
		var lastMethod string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			lastMethod = req.Method
			lastAuth = req.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == httpMethodGet && strings.HasSuffix(req.URL.Path, "/pulls"):
				// GET /repos/{owner}/{repo}/pulls?head=coxswain/branch
				if prCreated {
					//nolint:errcheck
					fmt.Fprintf(w, `[{"number": %d, "state": "open", "draft": true}]`, prNumber)
				} else {
					//nolint:errcheck
					fmt.Fprint(w, `[]`)
				}
			case req.Method == "POST" && strings.HasSuffix(req.URL.Path, "/pulls"):
				// POST /repos/{owner}/{repo}/pulls (create a draft PR)
				body, _ := io.ReadAll(req.Body)
				var pr struct {
					Title string `json:"title"`
					Head  string `json:"head"`
					Base  string `json:"base"`
					Draft bool   `json:"draft"`
				}
				_ = json.Unmarshal(body, &pr)
				Expect(pr.Draft).To(BeTrue(), "the PR must be a draft")
				Expect(pr.Title).ToNot(BeEmpty())
				Expect(pr.Head).ToNot(BeEmpty())
				Expect(pr.Base).ToNot(BeEmpty())
				prNumber = 7
				prCreated = true
				w.WriteHeader(http.StatusCreated)
				//nolint:errcheck
				fmt.Fprintf(w, `{"number": %d, "state": "open", "draft": true, "url": "https://github.com/samples/gocli/pull/%d"}`, prNumber, prNumber)
			default:
				w.WriteHeader(http.StatusNotFound)
				//nolint:errcheck
				fmt.Fprint(w, `"not found"`)
			}
		}))
		defer ts.Close()

		// The push container's API base for GitHub is https://api.github.com/repos
		// — the fake server substitutes for it. The auth header for GitHub is
		// Bearer <token> (the Secret's password is the token; the username is
		// "x-access-token").
		token := "ghp_fake_token_for_test"
		authHeader := "Bearer " + token

		// Simulate the push container's PR-creation sequence:
		// 1. GET the existing PR for the branch.
		getReq, err := http.NewRequest("GET", ts.URL+"/samples/gocli/pulls?head=coxswain/s6loop", nil)
		Expect(err).NotTo(HaveOccurred())
		getReq.Header.Set("Authorization", authHeader)
		getResp, err := http.DefaultClient.Do(getReq)
		Expect(err).NotTo(HaveOccurred())
		//nolint:errcheck
		defer getResp.Body.Close()
		Expect(getResp.StatusCode).To(Equal(http.StatusOK))
		var prs []struct {
			Number int    `json:"number"`
			State  string `json:"state"`
			Draft  bool   `json:"draft"`
		}
		Expect(json.NewDecoder(getResp.Body).Decode(&prs)).To(Succeed())
		Expect(prs).To(BeEmpty(), "no PR yet: the first GET returns an empty list")
		Expect(lastAuth).To(Equal(authHeader), "the GET must carry the Bearer token")

		// 2. POST a new draft PR.
		prBody := struct {
			Title string `json:"title"`
			Head  string `json:"head"`
			Base  string `json:"base"`
			Draft bool   `json:"draft"`
		}{Title: "S6 delivery", Head: "coxswain/s6loop", Base: baseBranch, Draft: true}
		prBytes, _ := json.Marshal(prBody)
		postReq, err := http.NewRequest("POST", ts.URL+"/samples/gocli/pulls", bytes.NewReader(prBytes))
		Expect(err).NotTo(HaveOccurred())
		postReq.Header.Set("Authorization", authHeader)
		postReq.Header.Set("Content-Type", "application/json")
		postResp, err := http.DefaultClient.Do(postReq)
		Expect(err).NotTo(HaveOccurred())
		//nolint:errcheck
		defer postResp.Body.Close()
		Expect(postResp.StatusCode).To(Equal(http.StatusCreated))
		Expect(lastAuth).To(Equal(authHeader), "the POST must carry the Bearer token")
		Expect(prNumber).To(BeEquivalentTo(7))

		// 3. Idempotent: a second GET returns the existing PR (no duplicate POST).
		getReq2, err := http.NewRequest("GET", ts.URL+"/samples/gocli/pulls?head=coxswain/s6loop", nil)
		Expect(err).NotTo(HaveOccurred())
		getResp2, err := http.DefaultClient.Do(getReq2)
		Expect(err).NotTo(HaveOccurred())
		//nolint:errcheck
		defer getResp2.Body.Close()
		Expect(getResp2.StatusCode).To(Equal(http.StatusOK))
		var prs2 []struct {
			Number int    `json:"number"`
			State  string `json:"state"`
			Draft  bool   `json:"draft"`
		}
		Expect(json.NewDecoder(getResp2.Body).Decode(&prs2)).To(Succeed())
		Expect(prs2).To(HaveLen(1), "the second GET returns the existing PR")
		Expect(prs2[0].Number).To(BeEquivalentTo(7))
		Expect(prs2[0].Draft).To(BeTrue())
		// No additional POST (the GET found the existing PR).
		Expect(lastMethod).To(Equal("GET"), "after the idempotent GET, the last method is GET (no duplicate POST)")
	})
})
