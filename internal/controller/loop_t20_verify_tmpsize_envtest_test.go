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

// T-20 / ADR-0013: the verify scratch is a CRD field, and an evicted verify
// pod is infrastructure, never the agent's failure.
//
// The motivating incident: a heavy `go build ./...` acceptance check exceeded
// the hardcoded 1Gi per-check scratch sizeLimit; the kubelet evicted the
// verify pod (exit 137, the pod's Status.Reason "Evicted"), and the operator
// read the 137 as a FAILED CHECK (verifyIterate) — blaming the agent for the
// node's disk. The fix has four halves, each with a spec here:
//
//  1. spec.verify.tmpSizeLimit sizes every verify scratch emptyDir (the
//     per-check /tmp, the canary's scratch, the tamper init's scratch, the
//     scan volume) and raises the check containers' DEFAULT ephemeral-storage
//     request/limit pair to the same value, so the pod's limit evicts THIS pod
//     first instead of the node's neighbours. scan-tmp stays 16Mi and the
//     checkout stays unbounded (the user's repo).
//  2. A terminated check on an evicted pod is a verify INFRA failure (a
//     bounded retry, never an iterate) with the eviction message naming
//     spec.verify.tmpSizeLimit — even when the check exited 0, which the
//     kubelet's kill does not make trustworthy.
//  3. The bound: a tmpSizeLimit above the check container's
//     ephemeral-storage limit is meaningless (the pod limit fires first) —
//     validateStep holds the Loop (VerifyScratchValid=False + a Warning Event
//     naming both values and the fix), no sandbox, no verify Job, until the
//     spec is corrected.
//  4. The field is immutable (the verify Job's pod template is immutable):
//     the API server rejects a patch that changes it.
//
// The shape specs assert the Job the OPERATOR CREATED (the Loop is driven
// through Reconcile to Verifying and the Job is read back); the decision specs
// plant the pod's statuses the way F58/F60 do (envtest has no kubelet or
// batch Job controller).
package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// t20Ns creates a fresh namespace (the specs create real Loops).
func t20Ns(prefix string) string {
	ns := prefix + "-" + nowSuffix()
	Expect(k8sClient.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
	return ns
}

// t20NewLoop creates a Loop from s5aLoopSpec with optional refinements.
func t20NewLoop(ns, name string, refine ...func(*coxv1alpha1.LoopSpec)) {
	spec := s5aLoopSpec()
	for _, f := range refine {
		f(&spec)
	}
	Expect(k8sClient.Create(context.Background(), &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       spec,
	})).To(Succeed())
}

// t20Reconciler builds a reconciler with the shared test prober (the D38 gate
// needs one: a nil prober fails closed) and an event recorder (never nil — a
// typed-nil *record.FakeRecorder is not nil and panics on the first Event).
func t20Reconciler(recorder *record.FakeRecorder) *LoopReconciler {
	if recorder == nil {
		recorder = record.NewFakeRecorder(64)
	}
	return &LoopReconciler{
		CNIProber: testCNIProber(),
		Client:    k8sClient,
		Scheme:    k8sClient.Scheme(),
		apiReader: k8sClient,
		Recorder:  recorder,
	}
}

// t20GetJob reads the named verify Job (nil when absent).
func t20GetJob(ns, jobName string) *batchv1.Job {
	job := &batchv1.Job{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: jobName, Namespace: ns}, job); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		Fail("get verify job: " + err.Error())
	}
	return job
}

// t20GetLoop reads the fresh Loop.
func t20GetLoop(ns, name string) *coxv1alpha1.Loop {
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(context.Background(), types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
	return loop
}

// t20InfraAttempts reads status.verify.infraAttempts (nil status.verify = 0).
func t20InfraAttempts(loop *coxv1alpha1.Loop) int32 {
	if loop.Status.Verify == nil {
		return 0
	}
	return loop.Status.Verify.InfraAttempts
}

// t20Events drains a FakeRecorder's events into one slice.
func t20Events(recorder *record.FakeRecorder) []string {
	out := []string{}
	for {
		select {
		case e := <-recorder.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// t20DriveToVerifying drives a fresh Loop to Verifying and returns the
// verify Job name (the drive's own phase-advance Events are drained, so a
// decision spec's event assertions are about ITS reconcile only).
func t20DriveToVerifying(r *LoopReconciler, ns, name string) string {
	s5aDriveToVerifyingWithReconciler(r, ns, name)
	if r.Recorder != nil {
		if recorder, ok := r.Recorder.(*record.FakeRecorder); ok {
			_ = t20Events(recorder)
		}
	}
	return verifyJobName(&coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: name}})
}

// t20Container returns the named container of the Job's pod template (init
// containers first, then the main containers), or nil.
func t20Container(podSpec corev1.PodSpec, name string) *corev1.Container {
	for i := range podSpec.InitContainers {
		if podSpec.InitContainers[i].Name == name {
			return &podSpec.InitContainers[i]
		}
	}
	for i := range podSpec.Containers {
		if podSpec.Containers[i].Name == name {
			return &podSpec.Containers[i]
		}
	}
	return nil
}

// t20Qty returns the quantity for a resource name as its API string form (a
// resource.Quantity comparison via DeepEqual is unreliable: the type caches
// its own string). It reads the check-0 container's lists.
func t20Qty(l corev1.ResourceList, name corev1.ResourceName) string {
	q, ok := l[name]
	ExpectWithOffset(1, ok).To(BeTrue(), "check-0 must declare a %s resource", name)
	return q.String()
}

// t20PlantPod creates the verify Job's pod with the given init statuses, so
// the operator reads them (readVerifyJobPod) — the envtest stand-in for the
// kubelet (mirrors f58PlantPod).
func t20PlantPod(ns, name, jobName string, job *batchv1.Job, statuses []corev1.ContainerStatus) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name + "-verify-pod",
			Namespace: ns,
			Labels:    map[string]string{s5aJobNameLabel: jobName, verifyForLabel: name},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: batchv1.SchemeGroupVersion.String(),
				Kind:       i65JobKind,
				Name:       jobName,
				UID:        job.UID,
			}},
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{},
			Containers:     []corev1.Container{{Name: verifyNoopContainer, Image: verifyBusybox}},
		},
	}
	existing := &corev1.Pod{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: pod.Name, Namespace: ns}, existing); err == nil {
		Expect(k8sClient.Delete(context.Background(), existing)).To(Succeed())
	}
	Expect(k8sClient.Create(context.Background(), pod)).To(Succeed())
	pod.Status.InitContainerStatuses = statuses
	Expect(k8sClient.Status().Update(context.Background(), pod)).To(Succeed())
}

// t20TrustedInits is the trusted prefix every decision fixture needs (all
// exited 0) so the walk reaches the checks.
func t20TrustedInits() []corev1.ContainerStatus {
	return []corev1.ContainerStatus{
		{Name: s5aCloneBase, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
		{Name: s5aImportAgent, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
		{Name: s5aTamper, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
		{Name: s5aArtifact, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
	}
}

// t20EvictPod marks the verify pod the way the kubelet does on an emptyDir
// eviction: Phase Failed, Reason "Evicted" and the kubelet's own message
// naming the breached volume.
func t20EvictPod(ns, name, vol string) {
	pod := &corev1.Pod{}
	Expect(k8sClient.Get(context.Background(), types.NamespacedName{Name: name + "-verify-pod", Namespace: ns}, pod)).To(Succeed())
	pod.Status.Reason = "Evicted"
	pod.Status.Phase = corev1.PodFailed
	pod.Status.Message = `Usage of EmptyDir volume "` + vol + `" exceeds the limit "1Gi"`
	Expect(k8sClient.Status().Update(context.Background(), pod)).To(Succeed())
}

// t20Cond returns the named condition of the Loop (nil when absent).
func t20Cond(loop *coxv1alpha1.Loop, condType string) *metav1.Condition {
	for i := range loop.Status.Conditions {
		if loop.Status.Conditions[i].Type == condType {
			return &loop.Status.Conditions[i]
		}
	}
	return nil
}

var _ = Describe("T-20 / ADR-0013: the verify scratch is sized by spec.verify.tmpSizeLimit and an evicted verify pod is infra", func() {
	ctx := context.Background()

	It("sizes the verify scratch volumes and the check ephemeral pair at tmpSizeLimit, leaving scan-tmp and the checkout alone", func() {
		// The 4Gi shape: every scratch the agent's toolchain writes to moves to
		// 4Gi WITH the check containers' ephemeral pair (request AND limit),
		// and the two volumes the ADR leaves alone stay where they are.
		ns := t20Ns("t20-size")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t20size"
		t20NewLoop(ns, name, func(spec *coxv1alpha1.LoopSpec) {
			spec.Verify.AcceptanceChecks = []string{loopCheckCmd, loopCheckCmd}
			spec.Verify.TmpSizeLimit = "4Gi"
		})
		r := t20Reconciler(nil)
		job := t20GetJob(ns, t20DriveToVerifying(r, ns, name))
		Expect(job).NotTo(BeNil())
		podSpec := job.Spec.Template.Spec

		for _, volName := range []string{verifyCheckTmpVolName(0), verifyCheckTmpVolName(1), verifyTamperTmpVolName, verifyScanVolName} {
			Expect(f60VolumeSizeLimit(podSpec, volName)).To(Equal("4Gi"),
				"the %s scratch must be sized at spec.verify.tmpSizeLimit", volName)
		}
		Expect(f60VolumeSizeLimit(podSpec, verifyScanTmpVolName)).To(Equal("16Mi"),
			"scan-tmp holds only the scan init's own output — it does not follow tmpSizeLimit")
		var checkout *corev1.Volume
		for i := range podSpec.Volumes {
			if podSpec.Volumes[i].Name == verifyVol {
				checkout = &podSpec.Volumes[i]
			}
		}
		Expect(checkout).NotTo(BeNil(), "the Job must declare the checkout volume")
		Expect(checkout.EmptyDir).NotTo(BeNil())
		Expect(checkout.EmptyDir.SizeLimit).To(BeNil(),
			"the /verify checkout stays unbounded: its size is the user's repository")

		// The ephemeral pair follows the scratch: the request makes the
		// scheduler account for the 4Gi of scratch the check can actually use,
		// and the limit makes the kubelet evict THIS pod first when it is full.
		check := t20Container(podSpec, "check-0")
		Expect(check).NotTo(BeNil())
		Expect(t20Qty(check.Resources.Requests, corev1.ResourceEphemeralStorage)).To(Equal("4Gi"))
		Expect(t20Qty(check.Resources.Limits, corev1.ResourceEphemeralStorage)).To(Equal("4Gi"))
		// The other defaults are untouched.
		Expect(t20Qty(check.Resources.Limits, corev1.ResourceMemory)).To(Equal("2Gi"))
		Expect(t20Qty(check.Resources.Requests, corev1.ResourceCPU)).To(Equal("250m"))

		// The unset shape: the platform default (8Gi since T-91) applies, and the
		// DEFAULT ephemeral pair is 8Gi/8Gi — the default was 1Gi before T-91
		// (a 2Gi limit pre-ADR-0013), and that is the behaviour this spec replaces.
		defNs := t20Ns("t20-size-default")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: defNs}}) }()
		defName := "t20def"
		t20NewLoop(defNs, defName)
		defJob := t20GetJob(defNs, t20DriveToVerifying(t20Reconciler(nil), defNs, defName))
		Expect(defJob).NotTo(BeNil())
		defPodSpec := defJob.Spec.Template.Spec
		Expect(f60VolumeSizeLimit(defPodSpec, verifyCheckTmpVolName(0))).To(Equal("8Gi"))
		Expect(f60VolumeSizeLimit(defPodSpec, verifyTamperTmpVolName)).To(Equal("8Gi"))
		Expect(f60VolumeSizeLimit(defPodSpec, verifyScanVolName)).To(Equal("8Gi"))
		defCheck := t20Container(defPodSpec, "check-0")
		Expect(defCheck).NotTo(BeNil())
		Expect(t20Qty(defCheck.Resources.Requests, corev1.ResourceEphemeralStorage)).To(Equal("8Gi"))
		Expect(t20Qty(defCheck.Resources.Limits, corev1.ResourceEphemeralStorage)).To(Equal("8Gi"),
			"the default limit follows the scratch: request = limit = 8Gi (T-91 replaced the 1Gi default so two cold Go checks of a real repo fit the KEP-753 MAX pod budget)")
	})

	It("classifies a terminated check on an evicted pod as an infra retry — 137 and 0 alike — naming the eviction and tmpSizeLimit, and burns no iteration", func() {
		// Shape 1 (the incident): check-0 died at 137 and the pod is evicted.
		// Pre-ADR the 137 read as a failed check (verifyIterate); now the
		// eviction is the evidence — an infra retry, and the message carries
		// the kubelet's own eviction text plus the field that fixes it.
		ns := t20Ns("t20-evict137")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t20evict137"
		t20NewLoop(ns, name)
		recorder := record.NewFakeRecorder(64)
		r := t20Reconciler(recorder)
		jobName := t20DriveToVerifying(r, ns, name)
		job := t20GetJob(ns, jobName)
		Expect(job).NotTo(BeNil())
		iterBefore := t20GetLoop(ns, name).Status.Iteration

		t20PlantPod(ns, name, jobName, job,
			append(t20TrustedInits(), corev1.ContainerStatus{
				Name:  s5aCheck0,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "Error"}},
			}))
		t20EvictPod(ns, name, verifyCheckTmpVolName(0))

		fresh := s5aReconcile(r, ns, name)
		Expect(fresh.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying),
			"a check that died on an evicted pod is an INFRA failure: a bounded retry, not a terminal failure")
		Expect(t20InfraAttempts(fresh)).To(Equal(int32(1)),
			"the eviction burns ONE infra attempt (the retry counter), not an iteration")
		Expect(fresh.Status.Iteration).To(Equal(iterBefore),
			"the agent's work was never judged, so the iteration must not move")
		Expect(fresh.Status.StallHistory).To(BeEmpty(),
			"an evicted run is not a stalled check — the stall detector must not record an entry")

		events := t20Events(recorder)
		Expect(events).To(ContainElement(ContainSubstring(verifyInfraRetryEventReason)))
		Expect(events).To(ContainElement(ContainSubstring("evicted")),
			"the Event must say the pod was evicted — not that check-0 failed")
		Expect(events).To(ContainElement(ContainSubstring(`Usage of EmptyDir volume "check-tmp-0"`)),
			"the Event must carry the kubelet's own eviction message (evidence, not a paraphrase)")
		Expect(events).To(ContainElement(ContainSubstring("spec.verify.tmpSizeLimit")),
			"the Event must name the field that fixes the scratch-breach eviction")
		for _, e := range events {
			Expect(e).NotTo(ContainSubstring(verifyIteratedReason),
				"an eviction must never appear as a verify iterate: that blames the agent for the node's disk")
		}
		Expect(t20GetJob(ns, jobName)).To(BeNil(), "the failed Job is deleted so a fresh one is created")

		// Shape 2 (AC2): the check even EXITED 0 — the run is still incomplete
		// (the kubelet killed the pod mid-verify), so a 0 on an evicted pod is
		// not a passing check. Pre-ADR this read as verifySucceeded.
		ns2 := t20Ns("t20-evict0")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns2}}) }()

		name2 := "t20evict0"
		t20NewLoop(ns2, name2)
		recorder2 := record.NewFakeRecorder(64)
		r2 := t20Reconciler(recorder2)
		jobName2 := t20DriveToVerifying(r2, ns2, name2)
		job2 := t20GetJob(ns2, jobName2)
		Expect(job2).NotTo(BeNil())

		t20PlantPod(ns2, name2, jobName2, job2,
			append(t20TrustedInits(), corev1.ContainerStatus{
				Name:  s5aCheck0,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
			}))
		t20EvictPod(ns2, name2, verifyCheckTmpVolName(0))

		fresh2 := s5aReconcile(r2, ns2, name2)
		Expect(fresh2.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying),
			"a 0 exit on an evicted pod is an INFRA failure: the run is incomplete, not a pass")
		Expect(t20InfraAttempts(fresh2)).To(Equal(int32(1)))
		events2 := t20Events(recorder2)
		Expect(events2).To(ContainElement(ContainSubstring(verifyInfraRetryEventReason)))
		for _, e := range events2 {
			Expect(e).NotTo(ContainSubstring(verifyIteratedReason))
		}

		// Shape 3 (the narrowness): the SAME 137 on a pod the kubelet did NOT
		// evict still iterates — the mapping keys off the pod's eviction, not
		// the exit code (the F58 self-kill spec pins the other side).
		ns3 := t20Ns("t20-noevict")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns3}}) }()

		name3 := "t20noevict"
		t20NewLoop(ns3, name3)
		recorder3 := record.NewFakeRecorder(64)
		r3 := t20Reconciler(recorder3)
		jobName3 := t20DriveToVerifying(r3, ns3, name3)
		job3 := t20GetJob(ns3, jobName3)
		Expect(job3).NotTo(BeNil())
		iterBefore3 := t20GetLoop(ns3, name3).Status.Iteration

		t20PlantPod(ns3, name3, jobName3, job3,
			append(t20TrustedInits(), corev1.ContainerStatus{
				Name:  s5aCheck0,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "Error"}},
			}))

		fresh3 := s5aReconcile(r3, ns3, name3)
		Expect(fresh3.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing),
			"exit 137 WITHOUT an eviction is a failing check: the Loop iterates (the F58 mapping is preserved)")
		Expect(fresh3.Status.Iteration).To(BeNumerically(">", iterBefore3))
		Expect(t20InfraAttempts(fresh3)).To(Equal(int32(0)))
	})

	It("classifies a terminated non-zero tamper gate on an evicted pod as an infra retry — not a tamper verdict", func() {
		// The v2 extension (architect ruling): the pod died on the kubelet; a
		// non-zero tamper exit is the kill's artifact, not evidence the agent
		// changed a protected path. Pre-v2 this read as verifyTampered —
		// terminal, blaming the agent for the node's disk.
		ns := t20Ns("t20-evict-tamper")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t20evicttamper"
		t20NewLoop(ns, name)
		recorder := record.NewFakeRecorder(64)
		r := t20Reconciler(recorder)
		jobName := t20DriveToVerifying(r, ns, name)
		job := t20GetJob(ns, jobName)
		Expect(job).NotTo(BeNil())
		iterBefore := t20GetLoop(ns, name).Status.Iteration

		statuses := t20TrustedInits()
		statuses[2] = corev1.ContainerStatus{
			Name:  s5aTamper,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "Error"}},
		}
		t20PlantPod(ns, name, jobName, job, statuses)
		t20EvictPod(ns, name, verifyTamperTmpVolName)

		fresh := s5aReconcile(r, ns, name)
		Expect(fresh.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying),
			"a tamper kill on an evicted pod is an INFRA failure: a bounded retry, not a terminal tamper verdict")
		Expect(t20InfraAttempts(fresh)).To(Equal(int32(1)),
			"the eviction burns ONE infra attempt, not an iteration")
		Expect(fresh.Status.Iteration).To(Equal(iterBefore))
		events := t20Events(recorder)
		Expect(events).To(ContainElement(ContainSubstring(verifyInfraRetryEventReason)))
		Expect(events).To(ContainElement(ContainSubstring("evicted")))
		Expect(events).To(ContainElement(ContainSubstring(`Usage of EmptyDir volume "tamper-tmp"`)))
		Expect(events).To(ContainElement(ContainSubstring("spec.verify.tmpSizeLimit")))
		for _, e := range events {
			Expect(e).NotTo(ContainSubstring(verifyIteratedReason))
			Expect(e).NotTo(ContainSubstring(TamperedVerifyReason),
				"an evicted tamper must never read as TamperedVerify — that is terminal and blames the agent")
		}
	})

	It("classifies a terminated non-zero artifact gate on an evicted pod as an infra retry — not an iteration", func() {
		// The v2 extension: a non-zero artifact exit on an evicted pod is the
		// kubelet's kill, not a check verdict. Pre-v2 this read as
		// verifyIterate — the agent sent back over the same work for a node
		// disk breach. tamper exits 0 first (a clean terminated gate PASSES on
		// an evicted pod — the deliberate asymmetry the ADR records), so the
		// walk reaches the artifact gate.
		ns := t20Ns("t20-evict-artifact")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t20evictartifact"
		t20NewLoop(ns, name)
		recorder := record.NewFakeRecorder(64)
		r := t20Reconciler(recorder)
		jobName := t20DriveToVerifying(r, ns, name)
		job := t20GetJob(ns, jobName)
		Expect(job).NotTo(BeNil())
		iterBefore := t20GetLoop(ns, name).Status.Iteration

		statuses := t20TrustedInits()
		statuses[3] = corev1.ContainerStatus{
			Name:  s5aArtifact,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}},
		}
		t20PlantPod(ns, name, jobName, job, statuses)
		t20EvictPod(ns, name, verifyTamperTmpVolName)

		fresh := s5aReconcile(r, ns, name)
		Expect(fresh.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying),
			"an artifact kill on an evicted pod is an INFRA failure: a bounded retry, not an iteration")
		Expect(t20InfraAttempts(fresh)).To(Equal(int32(1)))
		Expect(fresh.Status.Iteration).To(Equal(iterBefore),
			"the agent's work was not judged: no iteration")
		events := t20Events(recorder)
		Expect(events).To(ContainElement(ContainSubstring(verifyInfraRetryEventReason)))
		Expect(events).To(ContainElement(ContainSubstring("evicted")))
		Expect(events).To(ContainElement(ContainSubstring("spec.verify.tmpSizeLimit")))
		for _, e := range events {
			Expect(e).NotTo(ContainSubstring(verifyIteratedReason))
		}
	})

	It("classifies an evicted canary (137/OOMKilled) as an infra retry with the eviction named in the message — not the OOM wording", func() {
		// ADR acceptance 5: a canary killed on an evicted pod is infra (the
		// default canary arm), and the SHARED message helper must carry the
		// eviction — the kubelet's own text plus the tmpSizeLimit pointer —
		// even when the container's own Reason is OOMKilled: the pod-level
		// eviction is the more specific cause of death, and the OOM message
		// would name the memory limit instead of the scratch bound that is
		// actually fixable here.
		ns := t20Ns("t20-evict-canary")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t20evictcanary"
		t20NewLoop(ns, name)
		recorder := record.NewFakeRecorder(64)
		r := t20Reconciler(recorder)
		jobName := t20DriveToVerifying(r, ns, name)
		job := t20GetJob(ns, jobName)
		Expect(job).NotTo(BeNil())
		iterBefore := t20GetLoop(ns, name).Status.Iteration

		statuses := t20TrustedInits()
		statuses = append(statuses, corev1.ContainerStatus{
			Name:  verifyCanaryInit,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}},
		})
		t20PlantPod(ns, name, jobName, job, statuses)
		t20EvictPod(ns, name, verifyCanaryTmpVolName)

		fresh := s5aReconcile(r, ns, name)
		Expect(fresh.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying),
			"a canary killed on an evicted pod is an INFRA failure: a bounded retry, never a subversion verdict")
		Expect(t20InfraAttempts(fresh)).To(Equal(int32(1)))
		Expect(fresh.Status.Iteration).To(Equal(iterBefore))
		events := t20Events(recorder)
		Expect(events).To(ContainElement(ContainSubstring(verifyInfraRetryEventReason)))
		Expect(events).To(ContainElement(ContainSubstring(verifyCanaryInit)),
			"the infra retry event must name the canary: the negative control died, not a check")
		Expect(events).To(ContainElement(ContainSubstring("evicted")))
		Expect(events).To(ContainElement(ContainSubstring(`Usage of EmptyDir volume "check-tmp-canary"`)),
			"the Event must carry the kubelet's own eviction message")
		Expect(events).To(ContainElement(ContainSubstring("spec.verify.tmpSizeLimit")))
		for _, e := range events {
			Expect(e).NotTo(ContainSubstring("OOM-killed"),
				"the eviction message preempts the OOM message: it names the scratch bound, not the memory limit")
			Expect(e).NotTo(ContainSubstring(verifyIteratedReason))
		}
	})

	It("holds a Loop whose tmpSizeLimit exceeds the check ephemeral-storage limit, and clears the hold when the spec is corrected", func() {
		// The bound: the scratch sizeLimit above the check container's
		// ephemeral-storage LIMIT is meaningless (the pod limit evicts first),
		// so validateStep holds the Loop — no sandbox, no verify Job — with a
		// condition and an Event naming both values and the fix.
		ns := t20Ns("t20-bound")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t20bound"
		t20NewLoop(ns, name, func(spec *coxv1alpha1.LoopSpec) {
			spec.Verify.TmpSizeLimit = "4Gi"
			spec.Verify.Resources = &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("2Gi")},
			}
		})
		recorder := record.NewFakeRecorder(64)
		r := t20Reconciler(recorder)
		fresh := s5aReconcile(r, ns, name)

		Expect(fresh.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePending),
			"the hold is in validateStep, before any phase work")
		cond := t20Cond(fresh, string(coxv1alpha1.VerifyScratchValidCondition))
		Expect(cond).NotTo(BeNil(), "the VerifyScratchValid condition must be set")
		Expect(string(cond.Status)).To(Equal(string(metav1.ConditionFalse)))
		Expect(cond.Reason).To(Equal("VerifyScratchLimit"))
		Expect(cond.Message).To(ContainSubstring("4Gi"))
		Expect(cond.Message).To(ContainSubstring("2Gi"))
		Expect(cond.Message).To(ContainSubstring("spec.verify.tmpSizeLimit"))
		Expect(cond.Message).To(ContainSubstring("spec.verify.resources.limits.ephemeral-storage"),
			"the condition must name both values and the field the fix touches")

		events := t20Events(recorder)
		Expect(events).To(ContainElement(ContainSubstring("VerifyScratchLimit")))
		Expect(events).To(ContainElement(ContainSubstring("4Gi")))

		// No sandbox, no verify Job: the Loop is held, not queued.
		sb := &sandboxv1beta1.Sandbox{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, sb)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(),
			"a held Loop must not get a sandbox: the verify scratch the spec asks for cannot exist")
		Expect(t20GetJob(ns, verifyJobName(fresh))).To(BeNil(),
			"a held Loop must not get a verify Job")

		// The hold is level-based, not one-shot: a second reconcile still
		// holds (and emits no duplicate Event — the Event fires on the
		// condition transition).
		fresh = s5aReconcile(r, ns, name)
		Expect(fresh.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePending))
		Expect(t20Cond(fresh, string(coxv1alpha1.VerifyScratchValidCondition)).Status).To(Equal(metav1.ConditionFalse))
		Expect(t20Events(recorder)).To(BeEmpty(), "no duplicate Event on the second held reconcile")

		// The fix: raise the limit to the scratch. The condition must flip to
		// True (the R15 round 3 rule: a fixed spec must not keep an old
		// False forever) and the hold must lift.
		loop := t20GetLoop(ns, name)
		loop.Spec.Verify.Resources.Limits[corev1.ResourceEphemeralStorage] = resource.MustParse("4Gi")
		Expect(k8sClient.Update(ctx, loop)).To(Succeed())
		fresh = s5aReconcile(r, ns, name)
		cond = t20Cond(fresh, string(coxv1alpha1.VerifyScratchValidCondition))
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue),
			"correcting the spec must clear the hold (a stale False would strand a healthy Loop)")
	})

	It("rejects a patch that changes spec.verify.tmpSizeLimit (the field is immutable)", func() {
		ns := t20Ns("t20-immutable")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t20immutable"
		t20NewLoop(ns, name, func(spec *coxv1alpha1.LoopSpec) {
			spec.Verify.TmpSizeLimit = "2Gi"
		})
		loop := t20GetLoop(ns, name)
		loop.Spec.Verify.TmpSizeLimit = "4Gi"
		err := k8sClient.Update(ctx, loop)
		Expect(err).NotTo(Succeed(),
			"the verify Job's pod template is immutable: a new scratch applies to the NEXT verify Job at the earliest, so the field must be too")
		Expect(err.Error()).To(ContainSubstring("immutable"))
	})
})
