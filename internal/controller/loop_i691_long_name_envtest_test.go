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

// I691 (GH #691): a long-named Loop's verify Job must still be created and
// its Succeeded outcome must persist to the Loop's status.
//
// The same-Loop spec: a 55-char eval-style Loop name — the MAXIMUM valid
// Loop name (CEL XValidation, loop_types.go: DNS-1035 label of at most 55
// chars, 63 - len("-sandbox"), D20) — whose pre-fix verify Job name
// "<loop>-verify-1" is 64 bytes, one over the cap. The apiserver defaults
// every batchv1.Job's pod template with the label job-name=<job.Name>
// (SetDefaults_Job) and caps label values at 63 bytes, so pre-fix the create
// was rejected at admission ("spec.template.labels ... must be no more than
// 63 bytes"), the Job never existed, and the Succeeded outcome was never
// persisted (the Loop parked in Verifying until the harness timeout — the
// exact #691 failure mode; the #691 eval name ran 49 chars, where the
// verify Job still fit at 58 bytes but the memory-writer Job was 64).
// The admission rejection is generic to every batchv1.Job, so this spec on
// the verify Job proves the mechanism end to end; the verify/memory-writer/
// judge name functions' own caps are unit-pinned in
// loop_i691_job_name_cap_test.go.
//
// Gate: with the pre-fix uncapped derivation this spec FAILS (the
// s5aReconcile that creates the verify Job returns the admission error),
// which is the record of the gate failing when the cap is disabled.
package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// i691LongLoopName is the maximum valid Loop name (55 chars, the CEL cap
// 63 - len("-sandbox")): a 49-char #691-style eval name padded to the cap.
// Pre-fix its raw Job names exceeded the 63-byte job-name label cap
// (verify: 64, memory-writer: 70) and were rejected at admission; post-fix
// both derive to <= 63. Its judge name is exactly 63 (55 + "-judge-1"), so
// the judge Job fits even raw — the cap is what the other two need.
const i691LongLoopName = "eval-t107-steps120-refresh-cox-policyblocked-zero-aaaaa"

var _ = Describe("I691: a long-named Loop's verify Job fits the 63-byte job-name label", func() {
	ctx := context.Background()

	It("creates the verify Job and persists the Succeeded outcome for a 55-char Loop name (GH #691)", func() {
		ns := "i691-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: i691LongLoopName, Namespace: ns},
			Spec:       s5aLoopSpec(),
		})).To(Succeed())

		// Drive the Loop to Verifying (Planning + Implementing claims with a
		// 40-hex headCommit; the S5a proven drive). Pre-fix the reconcile that
		// creates the verify Job returns the admission error and s5aReconcile
		// fails here — the gate.
		r := s5aDriveToVerifying(ns, i691LongLoopName)
		loop := s5aReconcile(r, ns, i691LongLoopName)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying))

		// The verify Job exists under the capped name (pre-fix: no Job at all
		// — the 64-byte name was rejected at admission).
		fresh := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: i691LongLoopName, Namespace: ns}, fresh)).To(Succeed())
		jobName := verifyJobName(fresh)
		By("capping the Job name to 63 bytes (the job-name label's limit)")
		Expect(len(jobName)).To(BeNumerically("<=", 63),
			"the verify Job name must fit the 63-byte job-name label default (GH #691)")
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: ns}, job)).To(Succeed(),
			"the verify Job must be creatable for a long-named Loop (pre-fix the apiserver rejected it)")
		// The apiserver's own defaulting (the exact #691 rejection field): the
		// defaulted job-name label must carry the (capped) Job name.
		Expect(job.Spec.Template.Labels[s5aJobNameLabel]).To(Equal(job.Name),
			"SetDefaults_Job defaults the pod template's job-name label to the Job name")
		Expect(len(job.Spec.Template.Labels[s5aJobNameLabel])).To(BeNumerically("<=", 63))

		// Stability: a re-reconcile must not rename or recreate the Job (the
		// name is a deterministic function of (loop, iteration); I65's
		// recreate-by-UID pattern depends on it).
		uid := job.UID
		s5aReconcile(r, ns, i691LongLoopName)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: ns}, job)).To(Succeed())
		Expect(job.UID).To(Equal(uid), "the verify Job name must be stable across reconciles (no rename, no orphan)")

		// The Succeeded outcome persists to the Loop's status (the exact
		// #691 failure: Succeeded was never persisted, the Loop parked in
		// Verifying until the harness timeout).
		s5aVerifyPod(ctx, ns, i691LongLoopName, jobName, 0) // every gate + check pass
		loop = s5aReconcile(r, ns, i691LongLoopName)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseSucceeded),
			"a long-named Loop must reach Succeeded (the Job's Succeeded outcome must persist to status)")
	})
})
