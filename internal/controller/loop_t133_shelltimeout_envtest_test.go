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

// T-133 (T-131-D1): spec.loop.shellTimeoutSeconds sets the reference runner's
// time limit for one shell command. The operator passes it to the agent
// container as COX_SHELL_TIMEOUT; absent, it sets nothing and the runner's
// default (300 seconds) stands.
//
// Seam (envtest): the agent container's env on the Sandbox pod template.

import (
	"context"
	"fmt"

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

var _ = Describe("T-133: spec.loop.shellTimeoutSeconds becomes COX_SHELL_TIMEOUT on the agent", func() {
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

	It("follows the field: set, changed, then removed; absent sets nothing", func() {
		ns := "t133-st-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		agentEnv := func(name string) map[string]corev1.EnvVar {
			return envByName(&getSandbox(name, ns).Spec.PodTemplate.Spec.Containers[0])
		}
		setLimit := func(seconds *int32) {
			live := &coxv1alpha1.Loop{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "t133with", Namespace: ns}, live)).To(Succeed())
			live.Spec.Loop.ShellTimeoutSeconds = seconds
			Expect(k8sClient.Update(ctx, live)).To(Succeed())
			reconcile("t133with", ns)
		}

		with := buildLoop("t133with", ns)
		with.Spec.Loop.ShellTimeoutSeconds = new(int32(600))
		Expect(k8sClient.Create(ctx, with)).To(Succeed())
		Expect(k8sClient.Create(ctx, buildLoop("t133without", ns))).To(Succeed())
		reconcile("t133with", ns)
		reconcile("t133without", ns)

		By("passing the limit to the agent as a Go duration")
		Expect(agentEnv("t133with")).To(HaveKeyWithValue(coxShellTimeout,
			corev1.EnvVar{Name: "COX_SHELL_TIMEOUT", Value: "600s"}))

		By("leaving the runner's default when the field is absent")
		Expect(agentEnv("t133without")).NotTo(HaveKey(coxShellTimeout))

		By("changing the value on the same Loop")
		setLimit(new(int32(45)))
		Expect(agentEnv("t133with")).To(HaveKeyWithValue(coxShellTimeout,
			corev1.EnvVar{Name: "COX_SHELL_TIMEOUT", Value: "45s"}))

		By("removing the field from the same Loop")
		setLimit(nil)
		Expect(agentEnv("t133with")).NotTo(HaveKey(coxShellTimeout))
	})

	It("is limited to 1-3600 by the API server", func() {
		ns := "t133-val-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		for i, seconds := range []int32{1, 3600} {
			l := buildLoop(fmt.Sprintf("t133ok%d", i), ns)
			l.Spec.Loop.ShellTimeoutSeconds = &seconds
			Expect(k8sClient.Create(ctx, l)).To(Succeed(), "shellTimeoutSeconds=%d must be accepted", seconds)
		}
		for _, seconds := range []int32{-1, 0, 3601} {
			l := buildLoop("t133bad", ns)
			l.Spec.Loop.ShellTimeoutSeconds = &seconds
			err := k8sClient.Create(ctx, l)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "shellTimeoutSeconds=%d must be rejected, got %v", seconds, err)
			Expect(err.Error()).To(ContainSubstring("spec.loop.shellTimeoutSeconds"))
		}
	})
})
