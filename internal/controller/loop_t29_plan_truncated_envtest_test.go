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

package controller

// T-29: the runner cuts PLAN.md at the plan cap with no marker, so a long
// plan can reach approval with its end missing. The fix (architect ruling on
// the design call): a VISIBLE truncation marker in the file + a per-Loop
// configurable cap, no new claim field and no new condition — the marker is
// the visibility (it ends the very artifact the approver reads and hashes),
// and the reject->feedback->replan loop is the remedy.
//
// The operator half is the wiring (the runner half — marker + configurable
// cap + fail-fast COX_PLAN_MAX_BYTES parse — is in the runner package):
//
//  1. spec.loop.planMaxBytes (1024-65536, CRD-validated; absent keeps the
//     runner default 16384) -> COX_PLAN_MAX_BYTES on the agent container
//     (the F46 COX_MODEL_TIMEOUT / T-28 COX_MAX_STEPS pattern).
//
// The CRD bounds the operator-supplied value to the same range the runner
// fails fast on (a Loop value the runner would reject can never be
// admitted).

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("T-29: spec.loop.planMaxBytes becomes COX_PLAN_MAX_BYTES on the agent", func() {
	ctx := context.Background()

	buildLoop := func(name, ns string) *coxv1alpha1.Loop {
		return &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      loopGoal,
				Workspace: testWorkspace(),
				Agent: coxv1alpha1.AgentConfig{
					Image:             runnerImage,
					Model:             testModel,
					EndpointSecretRef: d33ModelCredsSecret,
					ModelEndpoint:     d34ModelEndpoint,
				},
			},
		}
	}

	reconcile := func(name, ns string) {
		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
	}

	getSandbox := func(name, ns string) *sandboxv1beta1.Sandbox {
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, sb)).To(Succeed())
		return sb
	}

	envByName := func(c *corev1.Container) map[string]corev1.EnvVar {
		m := map[string]corev1.EnvVar{}
		for _, e := range c.Env {
			m[e.Name] = e
		}
		return m
	}

	It("sets COX_PLAN_MAX_BYTES on the agent when spec.loop.planMaxBytes is set; absent sets nothing", func() {
		ns := "t29-cap-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		with := buildLoop("t29with", ns)
		v := new(int32)
		*v = 16384
		with.Spec.Loop.PlanMaxBytes = v
		Expect(k8sClient.Create(ctx, with)).To(Succeed())
		Expect(k8sClient.Create(ctx, buildLoop("t29without", ns))).To(Succeed())
		reconcile("t29with", ns)
		reconcile("t29without", ns)

		By("passing the cap to the agent as COX_PLAN_MAX_BYTES")
		withEnv := envByName(&getSandbox("t29with", ns).Spec.PodTemplate.Spec.Containers[0])
		Expect(withEnv).To(HaveKey(coxPlanMaxBytes))
		Expect(withEnv[coxPlanMaxBytes].Value).To(Equal("16384"))

		By("leaving the runner's compiled-in default when the field is absent")
		withoutEnv := envByName(&getSandbox("t29without", ns).Spec.PodTemplate.Spec.Containers[0])
		Expect(withoutEnv).NotTo(HaveKey(coxPlanMaxBytes))

		By("updating the env when the field is edited (same-Loop, re-reconcile)")
		live := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "t29with", Namespace: ns}, live)).To(Succeed())
		*live.Spec.Loop.PlanMaxBytes = 8192
		Expect(k8sClient.Update(ctx, live)).To(Succeed())
		reconcile("t29with", ns)
		Expect(envByName(&getSandbox("t29with", ns).Spec.PodTemplate.Spec.Containers[0])[coxPlanMaxBytes].Value).To(Equal("8192"))

		By("dropping the env when the field is removed")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "t29with", Namespace: ns}, live)).To(Succeed())
		live.Spec.Loop.PlanMaxBytes = nil
		Expect(k8sClient.Update(ctx, live)).To(Succeed())
		reconcile("t29with", ns)
		Expect(envByName(&getSandbox("t29with", ns).Spec.PodTemplate.Spec.Containers[0])).NotTo(HaveKey(coxPlanMaxBytes))
	})

	It("rejects a planMaxBytes outside the 1024-65536 range (CRD validation)", func() {
		ns := "t29-crd-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		tooSmall := buildLoop("t29small", ns)
		vSmall := new(int32)
		*vSmall = 1023
		tooSmall.Spec.Loop.PlanMaxBytes = vSmall
		err := k8sClient.Create(ctx, tooSmall)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "1023 is under the 1024 minimum: %v", err)

		tooBig := buildLoop("t29big", ns)
		vBig := new(int32)
		*vBig = 65537
		tooBig.Spec.Loop.PlanMaxBytes = vBig
		err = k8sClient.Create(ctx, tooBig)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "65537 is over the 65536 maximum: %v", err)

		atMin := buildLoop("t29min", ns)
		vMin := new(int32)
		*vMin = 1024
		atMin.Spec.Loop.PlanMaxBytes = vMin
		Expect(k8sClient.Create(ctx, atMin)).To(Succeed())

		atMax := buildLoop("t29max", ns)
		vMax := new(int32)
		*vMax = 65536
		atMax.Spec.Loop.PlanMaxBytes = vMax
		Expect(k8sClient.Create(ctx, atMax)).To(Succeed())
	})
})
