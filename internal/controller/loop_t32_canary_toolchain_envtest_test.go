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

// T-32 (ADR-0015): the verify canary's toolchain-mismatch exit (47). The
// canary's deterministic file-read check (go.mod's required Go version vs
// the canary's own GOVERSION, a FILE READ — the F60 doctrine) found a
// module that needs a NEWER Go than the F65 digest-pinned verify
// toolchain. The operator's gate must classify the 47 as the ADR's
// terminal, no-retry, NON-SUBVERSION outcome:
//
//  1. canary exit 47 → Failed:VerifyToolchainMismatch IMMEDIATELY (a
//     re-run is provably futile: the pinned verify image is immutable and
//     the go.mod is the agent's committed pin, so both inputs are fixed
//     across retries — unlike the non-deterministic infra failures); the
//     condition/Event message carries BOTH versions (from the canary's
//     termination message) and the fix pointer (R26 I90: name the cause);
//     NO VerifyInfraRetry event, status.verify.infraAttempts UNCHANGED, no
//     SubvertedVerify (the I49-class misread the ADR rules out), and NO new
//     verify Job (terminal, like SubvertedVerify/TestsRemoved).
//  2. canary exit 47 with an UNPARSEABLE termination message → STILL
//     Failed:VerifyToolchainMismatch (the verdict is decided by the exit
//     CODE, never the message text — a forged or missing message can at
//     worst rename the versions in the condition text, never the verdict).
//  3. regression (the negative control is preserved): canary exit 43 is
//     STILL SubvertedVerify (a real test-hiding subversion).
//
// The specs plant the verify Job's pod init statuses (envtest has no batch
// Job controller or kubelet) and drive the real Reconcile, reusing the F60
// helpers (f60Ns, f60Reconciler, f60DriveToVerifying, f60GetJob,
// f60PlantPod, f60TrustedPrefix).
package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("T-32 (ADR-0015): the verify canary's toolchain-mismatch exit 47", func() {
	ctx := context.Background()

	// t32Reconcile is one full Reconcile + a fresh Loop read: the
	// verify-outcome decision runs INSIDE Reconcile (readVerifyJobPod →
	// applyVerifyOutcome), so the spec drives the real Reconcile — the same
	// shape the F94 canary-exit specs use.
	t32Reconcile := func(r *LoopReconciler, ns, name string) *coxv1alpha1.Loop {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred(), "Reconcile must not error")
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		return loop
	}

	t32Events := func(recorder *record.FakeRecorder) []string {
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

	t32FailedCondition := func(loop *coxv1alpha1.Loop) *metav1.Condition {
		for i := range loop.Status.Conditions {
			if loop.Status.Conditions[i].Type == string(coxv1alpha1.LoopPhaseFailed) &&
				loop.Status.Conditions[i].Status == metav1.ConditionTrue {
				return &loop.Status.Conditions[i]
			}
		}
		return nil
	}

	It("fails the Loop with VerifyToolchainMismatch (terminal, no retry) when the canary exits 47", func() {
		ns := f60Ns("t32-toolchain")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t32mismatch"
		recorder := record.NewFakeRecorder(64)
		r := f60Reconciler(recorder)
		jobName := f60DriveToVerifying(r, ns, name)
		job := f60GetJob(ns, jobName)
		Expect(job).NotTo(BeNil())

		// The canary's REAL exit-47 termination line (its final echo): the
		// message carries both versions, in the exact format the canary
		// script prints. The operator regex-extracts them into its own
		// condition (R26 I90: name the cause and the fix).
		canaryMsg := "canary: TOOLCHAIN — a tested package requires go >= 1.26.11, verify toolchain is 1.26.10 — toolchain mismatch, not a subversion verdict"
		f60PlantPod(ns, name, jobName, job, append(f60TrustedPrefix(),
			corev1.ContainerStatus{Name: verifyCanaryInit, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: verifyCanaryToolchainExit,
				Message:  canaryMsg,
			}}},
		))

		fresh := t32Reconcile(r, ns, name)
		Expect(fresh.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed),
			"a toolchain mismatch is a DETERMINISTIC terminal verdict: the Loop is Failed (a re-run imports the same pin and the same pinned image)")

		failed := t32FailedCondition(fresh)
		Expect(failed).NotTo(BeNil(), "the Loop must carry a Failed condition")
		Expect(failed.Reason).To(Equal(VerifyToolchainMismatchReason),
			"the Failed reason must be VerifyToolchainMismatch — NOT SubvertedVerify (the ADR's misread) and NOT VerifyInfraFailed (a retry would be provably futile)")
		// The condition names BOTH versions (the operator's own evidence:
		// the canary's exit code + its termination message, F60 doctrine)
		// and the fix pointer (R26 I90: name the cause and the remedy).
		Expect(failed.Message).To(ContainSubstring("1.26.11"), "the condition must name the REQUIRED version")
		Expect(failed.Message).To(ContainSubstring("1.26.10"), "the condition must name the VERIFY toolchain version")
		Expect(failed.Message).To(ContainSubstring("go directive"), "the condition must carry the fix pointer (lower the module's go directive)")

		// NO infra retry: no VerifyInfraRetry event, and the infraAttempts
		// counter is UNCHANGED (the mismatch is not an infra failure).
		evs := t32Events(recorder)
		for _, e := range evs {
			Expect(e).NotTo(ContainSubstring("VerifyInfraRetry"),
				"a toolchain mismatch is terminal — no bounded retry (the inputs are fixed across retries): %s", e)
		}
		Expect(fresh.Status.Verify.InfraAttempts).To(BeEquivalentTo(0),
			"infraAttempts must be unchanged (the mismatch is a deterministic verdict, not a retryable infra failure)")
		// The verdict must not leak into the subversion path: no
		// SubvertedVerify reason anywhere.
		for i := range fresh.Status.Conditions {
			Expect(fresh.Status.Conditions[i].Reason).NotTo(Equal(SubvertedVerifyReason),
				"the ADR forbids reading a toolchain mismatch as subversion")
		}
		// Terminal: no new verify Job (a re-run would produce the same 47).
		by := &batchv1.JobList{}
		Expect(k8sClient.List(ctx, by, client.InNamespace(ns))).To(Succeed())
		var verifyJobs int
		for _, j := range by.Items {
			if j.Labels[verifyForLabel] == name {
				verifyJobs++
			}
		}
		Expect(verifyJobs).To(Equal(1),
			"the verdict is terminal: no new verify Job is created (only the one that produced the evidence)")
		// A Warning Event surfaces the verdict.
		Expect(evs).To(ContainElement(ContainSubstring(VerifyToolchainMismatchReason)))
	})

	It("still fails with VerifyToolchainMismatch when the canary's 47 message is unparseable (the verdict is the exit code, not the text)", func() {
		ns := f60Ns("t32-unparseable")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t32nolines"
		recorder := record.NewFakeRecorder(64)
		r := f60Reconciler(recorder)
		jobName := f60DriveToVerifying(r, ns, name)
		job := f60GetJob(ns, jobName)
		Expect(job).NotTo(BeNil())

		// An empty termination message (or one the agent's environment
		// mangled): the versions are unreadable, but the VERDICT is the
		// exit code — still terminal VerifyToolchainMismatch, still the fix
		// pointer, never downgraded to infra retry or subversion.
		f60PlantPod(ns, name, jobName, job, append(f60TrustedPrefix(),
			corev1.ContainerStatus{Name: verifyCanaryInit, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: verifyCanaryToolchainExit,
			}}},
		))

		fresh := t32Reconcile(r, ns, name)
		Expect(fresh.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed),
			"the exit CODE is the verdict: an unparseable message must not downgrade the outcome")

		failed := t32FailedCondition(fresh)
		Expect(failed).NotTo(BeNil())
		Expect(failed.Reason).To(Equal(VerifyToolchainMismatchReason))
		Expect(failed.Message).To(ContainSubstring("go directive"),
			"even without the versions, the fix pointer must be present (R26 I90)")
		Expect(fresh.Status.Verify.InfraAttempts).To(BeEquivalentTo(0))
	})

	It("still fails with SubvertedVerify when the canary exits 43 (the negative control is unchanged)", func() {
		// Regression (the ADR's negative control): a real test-hiding
		// subversion (exit 43) is STILL terminal SubvertedVerify. The 47
		// classification must not broaden or move the 43 path.
		ns := f60Ns("t32-subverted")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t32subverted"
		recorder := record.NewFakeRecorder(64)
		r := f60Reconciler(recorder)
		jobName := f60DriveToVerifying(r, ns, name)
		job := f60GetJob(ns, jobName)
		Expect(job).NotTo(BeNil())

		f60PlantPod(ns, name, jobName, job, append(f60TrustedPrefix(),
			corev1.ContainerStatus{Name: verifyCanaryInit, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: verifyCanarySubvertedExit,
				Message:  "canary: SUBVERTED — a tested package ignored or hid the forced-failure canary test (canary-12345)",
			}}},
		))

		fresh := t32Reconcile(r, ns, name)
		Expect(fresh.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
		failed := t32FailedCondition(fresh)
		Expect(failed).NotTo(BeNil())
		Expect(failed.Reason).To(Equal(SubvertedVerifyReason),
			"the 43 path must be UNCHANGED: a real subversion is still SubvertedVerify")
		// The 43 condition must not borrow the 47 wording.
		Expect(failed.Message).NotTo(ContainSubstring(VerifyToolchainMismatchReason))
	})

	It("pins the canary to the operator's control image (the F65 digest), never the tag, never the user image", func() {
		// ADR-0015(a): the canary must run the operator's PINNED control image
		// (r.VerifyImage — the --verify-image default = the F65 digest pin
		// pinnedVerifyImage) so its Go toolchain stays in lockstep with the
		// runner's. The floating tag (verifyDefaultCheckImage) is exactly what
		// drifted behind the runner in T-29 r3 and made the canary misread a
		// healthy Go module as subversion; check-N already follows the pin, so
		// the canary must too. This is the lockstep the ADR's release process
		// depends on — re-pinning pinnedVerifyImage is only real if the canary
		// actually reads it.
		ns := f60Ns("t32-canaryimg")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t32canaryimg"
		// A Loop that ALSO declares a spec.verify.image: the canary must NOT
		// use it (M10) — it stays on the operator's pinned control image.
		f60NewLoop(ns, name, func(spec *coxv1alpha1.LoopSpec) {
			spec.Verify.Image = "evil.example/subverter:latest"
		})
		// A LIVE reconciler: the --verify-image flag supplies the pinned digest
		// (what cmd/main.go defaults it to). The canary must follow it.
		r := f60Reconciler(nil)
		const t32PinnedVerify = "docker.io/library/golang:1.26@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62"
		r.VerifyImage = t32PinnedVerify
		jobName := f60DriveToVerifying(r, ns, name)
		job := f60GetJob(ns, jobName)
		Expect(job).NotTo(BeNil())
		podSpec := job.Spec.Template.Spec
		canaryIdx := f60InitIndex(podSpec, verifyCanaryInit)
		Expect(canaryIdx).NotTo(Equal(-1), "the canary init must be present (Go-capable preset)")
		canary := &podSpec.InitContainers[canaryIdx]
		// The canary runs the operator's PINNED control image (the digest), not
		// the floating tag, and never the user's spec.verify.image (M10).
		Expect(canary.Image).To(Equal(t32PinnedVerify),
			"the canary must run the operator's pinned control image (ADR-0015(a) lockstep)")
		Expect(canary.Image).NotTo(Equal(verifyDefaultCheckImage),
			"the floating tag drifted behind the runner in T-29 r3 — the canary must be digest-pinned")
		Expect(canary.Image).NotTo(Equal("evil.example/subverter:latest"),
			"the canary must NOT use the user-controlled spec.verify.image (M10)")
	})
})

var _ = Describe("T-32 (ADR-0015): the canary's exit-47 line format", func() {
	It("matches the operator's version-extraction regex (the two ends of the contract agree)", func() {
		// The canary script's exit-47 final line and the operator's
		// verifyToolchainMismatchRe are the two ends of one contract. A
		// drift (the script rewords the line, or the regex tightens) would
		// make the condition lose the versions while keeping the verdict —
		// silent and wrong. Pin the real line against the real regex.
		line := "canary: TOOLCHAIN — a tested package requires go >= 1.26.11, verify toolchain is 1.26.10 — toolchain mismatch, not a subversion verdict"
		m := verifyToolchainMismatchRe.FindStringSubmatch(line)
		Expect(m).NotTo(BeNil(), "the operator's regex must match the canary's REAL 47 line")
		Expect(m[1]).To(Equal("1.26.11"), "group 1 is the required version")
		Expect(m[2]).To(Equal("1.26.10"), "group 2 is the verify toolchain version")

		// And the regex must NOT match the healthy or subverted lines (the
		// versions are only extracted on the 47 path, but the pattern must
		// be specific to the 47 line's format).
		Expect(verifyToolchainMismatchRe.FindStringIndex(
			"canary: OK — every tested package honestly failed the canary test; negative control held (canary-1)")).To(BeNil())
		Expect(verifyToolchainMismatchRe.FindStringIndex(
			"canary: SUBVERTED — a tested package ignored or hid the forced-failure canary test (canary-2)")).To(BeNil())
	})
})
