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

// I284 / D146 (a), round-3 provenance: the stored Loop at rv 5027 genuinely
// lost status.baseCommit between a pinned read (rv 3722, baseCommit set) and
// the trailing status write. This spec demonstrates the mechanism (a full
// status replace carrying a STALE (empty) baseCommit with a CURRENT
// resourceVersion clobbers the pinned value — the "Frankenstein" object the
// rv-refresh-without-status-refresh sites build) and verifies the guard
// (restorePinnedBaseCommit re-reads the immutable baseCommit from the
// non-cached apiReader before the write, so the replace preserves it).
package controller

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("I284: the baseCommit clobber guard (round-3 provenance)", func() {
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

	// frankensteinLoop returns a Loop named ns/name whose in-memory status has
	// baseCommit CLEARED but whose resourceVersion is CURRENT (the API has the
	// value pinned): the exact object the rv-refresh-without-status-refresh
	// sites build (a stale status riding a fresh resourceVersion).
	frankensteinLoop := func() *coxv1alpha1.Loop {
		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, got)).To(Succeed())
		got.Status.BaseCommit = "" // stale: the pinned value is dropped from the in-memory copy
		return got
	}

	pinBaseCommit := func() {
		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, got)).To(Succeed())
		got.Status.BaseCommit = pinnedSHA
		Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())
	}

	It("a full status replace with a stale (empty) baseCommit and a current resourceVersion clobbers the pinned value", func() {
		// The Loop starts with baseCommit pinned (the clone Job's SHA, ADR-0005 D10).
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       coxv1alpha1.LoopSpec{Goal: "clobber spec", Workspace: testWorkspace()},
		})).To(Succeed())
		pinBaseCommit()

		// The Frankenstein object: the current resourceVersion (so the write
		// succeeds, no 409) but a stale status with baseCommit cleared.
		fk := frankensteinLoop()
		Expect(k8sClient.Status().Update(ctx, fk)).To(Succeed(), "current resourceVersion -> the replace succeeds")

		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, got)).To(Succeed())
		Expect(got.Status.BaseCommit).To(BeEmpty(), "the stale replace clobbered the pinned baseCommit")
	})

	It("restorePinnedBaseCommit re-reads the immutable baseCommit so the replace preserves it", func() {
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       coxv1alpha1.LoopSpec{Goal: "clobber-guard spec", Workspace: testWorkspace()},
		})).To(Succeed())
		pinBaseCommit()

		// The same Frankenstein object, but the guard re-reads the immutable
		// baseCommit from the non-cached apiReader before the write.
		fk := frankensteinLoop()
		r := &LoopReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient, Recorder: record.NewFakeRecorder(16)}
		Expect(r.restorePinnedBaseCommit(ctx, fk)).To(Succeed())
		Expect(fk.Status.BaseCommit).To(Equal(pinnedSHA), "the guard restored the pinned baseCommit from the API")
		Expect(k8sClient.Status().Update(ctx, fk)).To(Succeed())

		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, got)).To(Succeed())
		Expect(got.Status.BaseCommit).To(Equal(pinnedSHA), "the guarded replace preserved the pinned baseCommit")
	})
})
