/*
Copyright 2026 papawattu.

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

// The stored Loop at rv 5027 genuinely
// lost status.baseCommit between a pinned read (rv 3722, baseCommit set) and
// a later status write. The reviewer's round-3 finding (I76) is that the
// writer that cleared it is UNKNOWN — the incident's timeline does not fit the
// operator's graft sites (the Loop was phase Failed; F93a returns early on a
// terminal phase; the only quiet marker is from 05:58), and the kind run
// never fired the in-process guard. So this spec does not claim a writer.
//
// The API-level guarantee (the CEL transition rules on status.baseCommit —
// `self == oldSelf || oldSelf == ""` on the field, and
// `!has(oldSelf.baseCommit) || size(oldSelf.baseCommit) == 0 ||
// (has(self.baseCommit) && self.baseCommit == oldSelf.baseCommit)` on the
// status object, ADR-0005 D10) is what makes the clear impossible regardless
// of the writer: the apiserver rejects ANY clear of a pinned baseCommit — by
// value (the field rule) or by key removal (the status rule) — from every one
// of the operator's status write sites and from a human `kubectl edit`, with
// a 422 Invalid. This spec asserts those rejections (and the two allowed
// transitions: the first pin, empty -> set, and a no-change update,
// self == oldSelf).
//
// The operator's in-process guard (restorePinnedBaseCommit, re-reading the
// immutable baseCommit from the non-cached apiReader before the trailing
// status write) is kept as DEFENCE IN DEPTH on top of the CEL rule: it keeps
// the operator's own full status replace from carrying a stale (empty)
// baseCommit so the write does not 422 / fail against the rule.
package controller

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("the baseCommit clear is rejected by the API (round 3)", func() {
	ctx := context.Background()

	const pinnedSHA = "b4b202dc5a4c0f820e965505f9f9a8d91b7b1fbe"
	var ns string // unique per test (the previous test's async namespace delete can still be pending)
	name := "loop"

	BeforeEach(func() {
		ns = "clobber-" + nowSuffix() + "-" + fmt.Sprintf("%d", time.Now().UnixNano()%1000000)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
	})
	AfterEach(func() {
		_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	})

	newLoop := func(goal string) {
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       coxv1alpha1.LoopSpec{Goal: goal, Workspace: testWorkspace()},
		})).To(Succeed())
	}

	pinBaseCommit := func() {
		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, got)).To(Succeed())
		got.Status.BaseCommit = pinnedSHA
		Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())
	}

	getLoop := func() *coxv1alpha1.Loop {
		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, got)).To(Succeed())
		return got
	}

	It("the first pin (empty -> set) and a no-change update are allowed", func() {
		newLoop("allow spec")
		pinBaseCommit() // empty -> set: oldSelf == '' so the rule allows it
		Expect(getLoop().Status.BaseCommit).To(Equal(pinnedSHA), "the first pin is recorded")

		// A full status replace carrying the SAME baseCommit (self == oldSelf)
		// is allowed — this is the operator's normal trailing status write.
		unchanged := getLoop()
		unchanged.Status.Iteration = 1
		Expect(k8sClient.Status().Update(ctx, unchanged)).To(Succeed(), "self == oldSelf is allowed")
		Expect(getLoop().Status.BaseCommit).To(Equal(pinnedSHA), "the no-change update preserves baseCommit")
	})

	It("rejects a status update that clears a pinned baseCommit (the CEL transition rule)", func() {
		newLoop("rejection spec")
		pinBaseCommit()

		// The clear: a full status replace carrying an EMPTY baseCommit while the
		// API has it pinned (self == '' , oldSelf == pinned). The apiserver must
		// refuse this — it is a 422 Invalid that names baseCommit — and the
		// stored value must survive.
		fk := getLoop()
		fk.Status.BaseCommit = ""
		err := k8sClient.Status().Update(ctx, fk)
		Expect(err).To(HaveOccurred(), "the clear must be rejected")
		Expect(apierrors.IsInvalid(err)).To(BeTrue(),
			"the clear must be rejected as INVALID (the CEL transition rule), not by some other failure; got %v", err)
		Expect(err.Error()).To(ContainSubstring("baseCommit"),
			"the rejection must name baseCommit; got %v", err)

		Expect(getLoop().Status.BaseCommit).To(Equal(pinnedSHA),
			"the pinned baseCommit is preserved (the clear was rejected)")
	})

	It("rejects a change of a pinned baseCommit to a different SHA (self != oldSelf, oldSelf != '')", func() {
		newLoop("change spec")
		pinBaseCommit()

		fk := getLoop()
		fk.Status.BaseCommit = "0000000000000000000000000000000000000000"
		err := k8sClient.Status().Update(ctx, fk)
		Expect(err).To(HaveOccurred(), "changing a pinned baseCommit must be rejected")
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "the change must be rejected as INVALID; got %v", err)

		Expect(getLoop().Status.BaseCommit).To(Equal(pinnedSHA),
			"the pinned baseCommit is preserved (the change was rejected)")
	})

	It("the status subresource rejects a JSON-patch remove of the baseCommit key (the key-removal path)", func() {
		newLoop("key-removal spec")
		pinBaseCommit()

		// A JSON-patch remove drops the key from the incoming status. The
		// field-level rule is evaluated only for keys present in the payload,
		// so only the status-level rule can catch this (added in round 2): the
		// apiserver must refuse the removal and the stored SHA must survive.
		fk := getLoop()
		err := k8sClient.Status().Patch(ctx, fk, client.RawPatch(types.JSONPatchType,
			[]byte(`[{"op":"remove","path":"/status/baseCommit"}]`)))
		Expect(err).To(HaveOccurred(), "the key removal must be rejected")
		Expect(apierrors.IsInvalid(err)).To(BeTrue(),
			"the key removal must be rejected as INVALID (the status-level CEL rule), not by some other failure; got %v", err)
		Expect(err.Error()).To(ContainSubstring("baseCommit cannot be removed"),
			"the rejection must name the removal rule; got %v", err)

		Expect(getLoop().Status.BaseCommit).To(Equal(pinnedSHA),
			"the pinned baseCommit is preserved (the removal was rejected)")
	})

	It("the status subresource rejects a merge-patch null clear of the baseCommit key (the null-clear path)", func() {
		newLoop("null-clear spec")
		pinBaseCommit()

		// A JSON merge patch with a null value removes the key (RFC 7386) —
		// the same bypass path as the JSON-patch remove above.
		fk := getLoop()
		err := k8sClient.Status().Patch(ctx, fk, client.RawPatch(types.MergePatchType,
			[]byte(`{"status":{"baseCommit":null}}`)))
		Expect(err).To(HaveOccurred(), "the null clear must be rejected")
		Expect(apierrors.IsInvalid(err)).To(BeTrue(),
			"the null clear must be rejected as INVALID (the status-level CEL rule), not by some other failure; got %v", err)
		Expect(err.Error()).To(ContainSubstring("baseCommit cannot be removed"),
			"the rejection must name the removal rule; got %v", err)

		Expect(getLoop().Status.BaseCommit).To(Equal(pinnedSHA),
			"the pinned baseCommit is preserved (the null clear was rejected)")
	})

	It("restorePinnedBaseCommit restores the pinned baseCommit (defence in depth on top of the CEL rule)", func() {
		newLoop("guard spec")
		pinBaseCommit()

		// The in-process guard re-reads the immutable baseCommit from the
		// non-cached apiReader before the trailing status write, so the
		// operator's own full status replace does not carry a stale (empty)
		// baseCommit. It is defence in depth: the CEL rule rejects the clear
		// regardless, but the guard keeps the operator's write from 422-ing.
		fk := getLoop()
		fk.Status.BaseCommit = "" // stale: the in-memory copy dropped the pin
		r := &LoopReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient, Recorder: record.NewFakeRecorder(16)}
		Expect(r.restorePinnedBaseCommit(ctx, fk)).To(Succeed())
		Expect(fk.Status.BaseCommit).To(Equal(pinnedSHA), "the guard restored the pinned baseCommit from the API")
		Expect(k8sClient.Status().Update(ctx, fk)).To(Succeed(), "the guarded replace (now self == oldSelf) is allowed")
		Expect(getLoop().Status.BaseCommit).To(Equal(pinnedSHA), "the guarded replace preserved the pinned baseCommit")
	})

	It("a trailing status replace that races the pin keeps the pinned baseCommit (same-Loop, the guard's real write path)", func() {
		newLoop("race spec")
		pinBaseCommit() // the pin is durable in the API (the clone read-back)

		// The race (the incident's hazard): the in-memory copy is stale —
		// baseCommit empty while the API has the pin, the current
		// resourceVersion. The operator's trailing full status replace would
		// carry the stale (empty) value; the guard (restorePinnedBaseCommit,
		// called from finalizeLoopStatus before the write) must re-sync it
		// from the non-cached apiReader so the write does not 422 against the
		// CEL rule.
		stale := getLoop()
		stale.Status.BaseCommit = "" // the stale in-memory copy
		stale.Status.Iteration = 1   // this pass advanced the Loop (changed)

		r := &LoopReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient, Recorder: record.NewFakeRecorder(16)}
		// The operator's REAL trailing write path, not the helper in isolation:
		Expect(r.finalizeLoopStatus(ctx, stale, true, false, false, false, "")).To(Succeed(),
			"the guarded trailing status write succeeds (the guard restored the pin before the write)")

		Expect(getLoop().Status.BaseCommit).To(Equal(pinnedSHA),
			"the pinned baseCommit survived the racy status replace")
		Expect(getLoop().Status.Iteration).To(BeNumerically("==", 1),
			"the status replace was APPLIED (updated, not just created)")
	})
})
