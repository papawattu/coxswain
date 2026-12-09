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

// Key-removal immutability guard (fix/crd-immutable-removal): a field-level
// transition rule (self == oldSelf) is evaluated only while the key is
// PRESENT in the new object, so removing the key - a JSON-patch remove, a
// merge-patch null, or a replace without the key - skipped the rule and
// silently reset the immutable field to its zero value (harness to the
// default runner, tmpSizeLimit to the 1Gi platform default,
// restoreFrom/forkOf to no rollback target / no fork seed). The parent
// object rules on LoopSpec (api/v1alpha1/loop_types.go - harness and
// tmpSizeLimit with an agent guard, restoreFrom and forkOf plain) make a
// removal Invalid while the key was present before, including removal of
// the whole optional spec.agent object. The field-level rules on
// AgentConfig (harness, tmpSizeLimit) are kept as well: redundant for
// enforcement - with either removed, the LoopSpec parent rules still
// reject - but they provide the field-scoped message these specs assert
// on an in-object key removal. These specs run
// against the real API server (envtest loads config/crd/bases), so they
// exercise the generated CRD's x-kubernetes-validations, not a Go
// re-implementation.
//
// Boundary pinned here as well: removing the model-endpoint pair (agent or
// judge) is the DESIGNED unconfigure transition (the proxy pod/Service and
// the model proxy KubeArmorPolicy are cleaned up when the endpoint is no
// longer configured - the D33 proxy-pod spec, R15 round 4, and the I42f
// KubeArmorPolicy cleanup spec assert it), so a both-halves removal is
// ACCEPTED, while a set-to-a-different-value replace of endpointSecretRef
// and a single-half removal stay Invalid (the pre-existing field rule and
// the has(self.x) == has(self.y) pairing rule). Removing just one half of a
// pair is rejected for both the agent and the judge.
package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("CRD key-removal immutability guard (field rules skip an absent key)", func() {
	ctx := context.Background()

	const removedKeyMsg = " is immutable (removing the key is rejected)"
	const removedAgentMsg = " is immutable (removing spec.agent is rejected)"

	immutNs := func(prefix string) string {
		ns := prefix + "-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		return ns
	}

	immutLoop := func(ns string, mutate func(l *coxv1alpha1.Loop)) *coxv1alpha1.Loop {
		l := &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: "l", Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      loopGoal,
				Workspace: testWorkspace(),
				Verify:    coxv1alpha1.VerifyConfig{AcceptanceChecks: []string{loopCheckCmd}},
			},
		}
		mutate(l)
		return l
	}

	// rawPatch fetches a fresh copy (the guard rules compare oldSelf, so the
	// object under the patch must be current) and applies a raw patch.
	rawPatch := func(name types.NamespacedName, pt types.PatchType, raw []byte) error {
		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, name, got)).To(Succeed())
		return k8sClient.Patch(ctx, got, client.RawPatch(pt, raw))
	}

	assertInvalid := func(err error, msg string) {
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "an admission Invalid error, not: %v", err)
		Expect(err.Error()).To(ContainSubstring(msg))
	}

	getLoop := func(ns, name string) *coxv1alpha1.Loop {
		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, got)).To(Succeed())
		return got
	}

	It("rejects a JSON-patch remove and a merge-patch null of spec.agent.harness", func() {
		ns := immutNs("imm-h")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		l := immutLoop(ns, func(l *coxv1alpha1.Loop) {
			l.Spec.Agent.Harness = "pi"
			l.Spec.Agent.Model = testModel
		})
		Expect(k8sClient.Create(ctx, l)).To(Succeed())
		key := types.NamespacedName{Namespace: ns, Name: "l"}

		By("JSON-patch remove: Invalid (the field rule is skipped when the key is absent)")
		assertInvalid(rawPatch(key, types.JSONPatchType,
			[]byte(`[{"op":"remove","path":"/spec/agent/harness"}]`)), "harness"+removedKeyMsg)

		By("merge-patch null: Invalid (same removal on the merge-patch path)")
		assertInvalid(rawPatch(key, types.MergePatchType,
			[]byte(`{"spec":{"agent":{"harness":null}}}`)), "harness"+removedKeyMsg)

		By("the key is still present with its original value")
		Expect(getLoop(ns, "l").Spec.Agent.Harness).To(Equal("pi"))

		By("a replace with a DIFFERENT value is still rejected by the pre-existing field rule")
		assertInvalid(rawPatch(key, types.JSONPatchType,
			[]byte(`[{"op":"replace","path":"/spec/agent/harness","value":"opencode"}]`)), "harness is immutable")

		By("positive control: an unrelated field is still updatable")
		Expect(rawPatch(key, types.MergePatchType,
			[]byte(`{"spec":{"goal":"a revised goal"}}`))).To(Succeed())
		Expect(getLoop(ns, "l").Spec.Agent.Harness).To(Equal("pi"))
	})

	It("pins the designed model-endpoint boundary: a set-to-a-different-value replace and a single-half remove stay rejected; a both-halves remove is the unconfigure transition", func() {
		ns := immutNs("imm-esr")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		l := immutLoop(ns, func(l *coxv1alpha1.Loop) {
			l.Spec.Agent.ModelEndpoint = "fake-model:8000"
			l.Spec.Agent.EndpointSecretRef = "model-cred"
			l.Spec.Agent.Model = testModel
		})
		Expect(k8sClient.Create(ctx, l)).To(Succeed())
		key := types.NamespacedName{Namespace: ns, Name: "l"}

		By("a JSON-patch replace to a DIFFERENT value is rejected by the pre-existing field rule (key present)")
		assertInvalid(rawPatch(key, types.JSONPatchType,
			[]byte(`[{"op":"replace","path":"/spec/agent/endpointSecretRef","value":"other-cred"}]`)), "endpointSecretRef is immutable")

		By("a single-half remove is rejected by the pre-existing pairing rule")
		assertInvalid(rawPatch(key, types.JSONPatchType,
			[]byte(`[{"op":"remove","path":"/spec/agent/endpointSecretRef"}]`)),
			"endpointSecretRef and modelEndpoint must be set together")

		By("removing BOTH halves is ACCEPTED - the designed unconfigure transition (D33 R15 round 4: the proxy pod/Service is cleaned up; I42f: the model proxy KubeArmorPolicy is cleaned up)")
		Expect(rawPatch(key, types.JSONPatchType,
			[]byte(`[{"op":"remove","path":"/spec/agent/modelEndpoint"},{"op":"remove","path":"/spec/agent/endpointSecretRef"}]`))).To(Succeed())
		got := getLoop(ns, "l")
		Expect(got.Spec.Agent.ModelEndpoint).To(BeEmpty())
		Expect(got.Spec.Agent.EndpointSecretRef).To(BeEmpty())
	})

	It("rejects removal of the whole spec.agent object (JSON-patch remove and merge-patch null): the LoopSpec agent guards run even when the object is gone", func() {
		ns := immutNs("imm-ag")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		l := immutLoop(ns, func(l *coxv1alpha1.Loop) {
			l.Spec.Agent.Harness = "pi"
			l.Spec.Agent.TmpSizeLimit = "2Gi"
			l.Spec.Agent.Model = testModel
		})
		Expect(k8sClient.Create(ctx, l)).To(Succeed())
		key := types.NamespacedName{Namespace: ns, Name: "l"}

		By("JSON-patch remove of the whole spec.agent: Invalid, both the harness and the tmpSizeLimit guards (a rule on AgentConfig would be skipped when its object is absent)")
		err := rawPatch(key, types.JSONPatchType,
			[]byte(`[{"op":"remove","path":"/spec/agent"}]`))
		assertInvalid(err, "agent.harness"+removedAgentMsg)
		assertInvalid(err, "agent.tmpSizeLimit"+removedAgentMsg)

		By("merge-patch null of spec.agent: Invalid, both guards (same removal on the merge-patch path)")
		err = rawPatch(key, types.MergePatchType,
			[]byte(`{"spec":{"agent":null}}`))
		assertInvalid(err, "agent.harness"+removedAgentMsg)
		assertInvalid(err, "agent.tmpSizeLimit"+removedAgentMsg)

		By("the values survive: harness and tmpSizeLimit are unchanged")
		got := getLoop(ns, "l")
		Expect(got.Spec.Agent.Harness).To(Equal("pi"))
		Expect(got.Spec.Agent.TmpSizeLimit).To(Equal("2Gi"))
	})

	It("rejects removal of the whole spec.agent when only tmpSizeLimit is set (the harness guard is silent: no harness key was present)", func() {
		ns := immutNs("imm-tslo")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		l := immutLoop(ns, func(l *coxv1alpha1.Loop) {
			l.Spec.Agent.TmpSizeLimit = "2Gi"
		})
		Expect(k8sClient.Create(ctx, l)).To(Succeed())
		key := types.NamespacedName{Namespace: ns, Name: "l"}

		By("JSON-patch remove of spec.agent with no harness set: Invalid (only the tmpSizeLimit guard can fire; without the LoopSpec rule, this removal resets tmpSizeLimit to the 1Gi platform default)")
		assertInvalid(rawPatch(key, types.JSONPatchType,
			[]byte(`[{"op":"remove","path":"/spec/agent"}]`)), "agent.tmpSizeLimit"+removedAgentMsg)

		By("merge-patch null of spec.agent: Invalid (same removal on the merge-patch path)")
		assertInvalid(rawPatch(key, types.MergePatchType,
			[]byte(`{"spec":{"agent":null}}`)), "agent.tmpSizeLimit"+removedAgentMsg)

		By("the key is still present with its original value")
		Expect(getLoop(ns, "l").Spec.Agent.TmpSizeLimit).To(Equal("2Gi"))
	})

	It("rejects a JSON-patch remove and a merge-patch null of spec.agent.tmpSizeLimit", func() {
		ns := immutNs("imm-tsl")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		l := immutLoop(ns, func(l *coxv1alpha1.Loop) {
			l.Spec.Agent.TmpSizeLimit = "2Gi"
		})
		Expect(k8sClient.Create(ctx, l)).To(Succeed())
		key := types.NamespacedName{Namespace: ns, Name: "l"}

		By("JSON-patch remove: Invalid (removing the key would silently fall back to the 1Gi platform default)")
		assertInvalid(rawPatch(key, types.JSONPatchType,
			[]byte(`[{"op":"remove","path":"/spec/agent/tmpSizeLimit"}]`)), "tmpSizeLimit"+removedKeyMsg)

		By("merge-patch null: Invalid")
		assertInvalid(rawPatch(key, types.MergePatchType,
			[]byte(`{"spec":{"agent":{"tmpSizeLimit":null}}}`)), "tmpSizeLimit"+removedKeyMsg)

		By("the key is still present with its original value")
		Expect(getLoop(ns, "l").Spec.Agent.TmpSizeLimit).To(Equal("2Gi"))
	})

	It("rejects a JSON-patch remove and a merge-patch null of spec.restoreFrom", func() {
		ns := immutNs("imm-rf")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		l := immutLoop(ns, func(l *coxv1alpha1.Loop) {
			l.Spec.RestoreFrom = "iter-1"
		})
		Expect(k8sClient.Create(ctx, l)).To(Succeed())
		key := types.NamespacedName{Namespace: ns, Name: "l"}

		By("JSON-patch remove: Invalid (the rollback target is a creation-time decision)")
		assertInvalid(rawPatch(key, types.JSONPatchType,
			[]byte(`[{"op":"remove","path":"/spec/restoreFrom"}]`)), "restoreFrom"+removedKeyMsg)

		By("merge-patch null: Invalid")
		assertInvalid(rawPatch(key, types.MergePatchType,
			[]byte(`{"spec":{"restoreFrom":null}}`)), "restoreFrom"+removedKeyMsg)

		By("the key is still present with its original value")
		Expect(getLoop(ns, "l").Spec.RestoreFrom).To(Equal("iter-1"))
	})

	It("rejects a JSON-patch remove and a merge-patch null of spec.forkOf", func() {
		ns := immutNs("imm-fork")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		l := immutLoop(ns, func(l *coxv1alpha1.Loop) {
			l.Spec.ForkOf = &coxv1alpha1.ForkOf{Loop: "src-loop", Iteration: 0}
		})
		Expect(k8sClient.Create(ctx, l)).To(Succeed())
		key := types.NamespacedName{Namespace: ns, Name: "l"}

		By("JSON-patch remove of the whole object: Invalid (the fork seed is a creation-time decision)")
		assertInvalid(rawPatch(key, types.JSONPatchType,
			[]byte(`[{"op":"remove","path":"/spec/forkOf"}]`)), "forkOf"+removedKeyMsg)

		By("merge-patch null: Invalid")
		assertInvalid(rawPatch(key, types.MergePatchType,
			[]byte(`{"spec":{"forkOf":null}}`)), "forkOf"+removedKeyMsg)

		By("the key is still present with its original value")
		Expect(getLoop(ns, "l").Spec.ForkOf).NotTo(BeNil())
		Expect(getLoop(ns, "l").Spec.ForkOf.Loop).To(Equal("src-loop"))
	})

	It("pins the same boundary on the judge pair: a single-half remove is rejected, a both-halves remove (empty-allowing unconfigure) is accepted", func() {
		By("judge: a single-half remove is rejected by the pre-existing pairing rule")
		nsJ := immutNs("imm-pair-j")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsJ}}) }()
		l := immutLoop(nsJ, func(l *coxv1alpha1.Loop) {
			l.Spec.Verify.Judge = &coxv1alpha1.JudgeConfig{Enabled: false, ModelEndpoint: "j:9000", EndpointSecretRef: "j-cred"}
		})
		Expect(k8sClient.Create(ctx, l)).To(Succeed())
		keyJ := types.NamespacedName{Namespace: nsJ, Name: "l"}
		assertInvalid(rawPatch(keyJ, types.JSONPatchType,
			[]byte(`[{"op":"remove","path":"/spec/verify/judge/modelEndpoint"}]`)),
			"judge modelEndpoint and endpointSecretRef must be set together")

		By("judge: removing both halves is ACCEPTED — both members are empty-allowing (self == oldSelf || self == ''), so removal is the same transition as the emptying the field rules allow")
		Expect(rawPatch(keyJ, types.JSONPatchType,
			[]byte(`[{"op":"remove","path":"/spec/verify/judge/modelEndpoint"},{"op":"remove","path":"/spec/verify/judge/endpointSecretRef"}]`))).To(Succeed())
		gotJ := getLoop(nsJ, "l")
		Expect(gotJ.Spec.Verify.Judge.ModelEndpoint).To(BeEmpty())
		Expect(gotJ.Spec.Verify.Judge.EndpointSecretRef).To(BeEmpty())
	})
})
