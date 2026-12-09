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

// T-28: the runner's model-round budget (the maxSteps cap, runner default
// 25) is a per-Loop knob. A planning run that burns the budget without a
// final answer exits blocked ("maxSteps reached without a final answer"),
// the kubelet restarts it, and the blocked run is counted and capped by
// the operator's PhaseBlocked hold (bounded, surfaced as a condition). The
// budget itself must be raisable per Loop so a long goal can finish its
// phase: spec.loop.maxSteps is passed to the agent container as
// COX_MAX_STEPS (the F46 COX_MODEL_TIMEOUT pattern); absent, the runner's
// compiled-in default stands.
//
// Seam (envtest): the agent container's env on the Sandbox pod template.

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("T-28: spec.loop.maxSteps becomes COX_MAX_STEPS on the agent", func() {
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

	It("sets COX_MAX_STEPS on the agent when spec.loop.maxSteps is set; absent sets nothing", func() {
		ns := "t28-ms-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		with := buildLoop("t28with", ns)
		with.Spec.Loop.MaxSteps = new(int32)
		*with.Spec.Loop.MaxSteps = 100
		Expect(k8sClient.Create(ctx, with)).To(Succeed())
		Expect(k8sClient.Create(ctx, buildLoop("t28without", ns))).To(Succeed())
		reconcile("t28with", ns)
		reconcile("t28without", ns)

		By("passing the budget to the agent as COX_MAX_STEPS")
		withEnv := envByName(&getSandbox("t28with", ns).Spec.PodTemplate.Spec.Containers[0])
		Expect(withEnv).To(HaveKey(coxMaxSteps))
		Expect(withEnv[coxMaxSteps].Value).To(Equal("100"))

		By("leaving the runner's compiled-in default when the field is absent")
		withoutEnv := envByName(&getSandbox("t28without", ns).Spec.PodTemplate.Spec.Containers[0])
		Expect(withoutEnv).NotTo(HaveKey(coxMaxSteps))

		By("updating the env when the field is edited (same-Loop, re-reconcile)")
		live := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "t28with", Namespace: ns}, live)).To(Succeed())
		*live.Spec.Loop.MaxSteps = 250
		Expect(k8sClient.Update(ctx, live)).To(Succeed())
		reconcile("t28with", ns)
		Expect(envByName(&getSandbox("t28with", ns).Spec.PodTemplate.Spec.Containers[0])[coxMaxSteps].Value).To(Equal("250"))

		By("dropping the env when the field is removed")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "t28with", Namespace: ns}, live)).To(Succeed())
		live.Spec.Loop.MaxSteps = nil
		Expect(k8sClient.Update(ctx, live)).To(Succeed())
		reconcile("t28with", ns)
		Expect(envByName(&getSandbox("t28with", ns).Spec.PodTemplate.Spec.Containers[0])).NotTo(HaveKey(coxMaxSteps))

		By("rejecting an out-of-range value at the API (Minimum=1, Maximum=500)")
		for _, bad := range []int32{0, 501} {
			l := buildLoop("t28bad", ns)
			l.Spec.Loop.MaxSteps = &bad
			Expect(k8sClient.Create(ctx, l)).NotTo(Succeed(), "maxSteps=%d must be rejected", bad)
		}
	})
})
