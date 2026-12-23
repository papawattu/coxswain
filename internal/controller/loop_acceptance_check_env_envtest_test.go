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

// The agent is told to run the acceptance checks, so it must be told what they
// are: spec.verify.acceptanceChecks reaches the agent container as
// COX_ACCEPTANCE_CHECK_<i> (the runner half, the prompts, is in the runner
// package).

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("spec.verify.acceptanceChecks reach the agent", func() {
	ctx := context.Background()

	It("sets one env var per check, escapes $, and follows spec edits", func() {
		ns := "agent-checks-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		key := types.NamespacedName{Name: "agentchecks", Namespace: ns}

		checkEnv := func() map[string]string {
			r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			sb := &sandboxv1beta1.Sandbox{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: key.Name + "-sandbox", Namespace: ns}, sb)).To(Succeed())
			got := map[string]string{}
			for _, e := range sb.Spec.PodTemplate.Spec.Containers[0].Env {
				if strings.HasPrefix(e.Name, coxAcceptanceCheckPrefix) {
					got[e.Name] = e.Value
				}
			}
			return got
		}

		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      loopGoal,
				Workspace: testWorkspace(),
				Agent: coxv1alpha1.AgentConfig{
					Image:             runnerImage,
					Model:             testModel,
					EndpointSecretRef: d33ModelCredsSecret,
					ModelEndpoint:     d34ModelEndpoint,
				},
				Verify: coxv1alpha1.VerifyConfig{AcceptanceChecks: []string{
					"go test ./...",
					"test \"$(HOME)\" != \"$$\"",
				}},
			},
		})).To(Succeed())

		// Kubernetes turns $$ back into $, so the runner reads the original.
		Expect(checkEnv()).To(Equal(map[string]string{
			"COX_ACCEPTANCE_CHECK_0": "go test ./...",
			"COX_ACCEPTANCE_CHECK_1": "test \"$$(HOME)\" != \"$$$$\"",
		}))

		By("updating the env when the checks are edited (same Loop, re-reconcile)")
		live := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, key, live)).To(Succeed())
		live.Spec.Verify.AcceptanceChecks = []string{"make lint"}
		Expect(k8sClient.Update(ctx, live)).To(Succeed())
		Expect(checkEnv()).To(Equal(map[string]string{"COX_ACCEPTANCE_CHECK_0": "make lint"}))

		By("dropping the env when the checks are removed")
		Expect(k8sClient.Get(ctx, key, live)).To(Succeed())
		live.Spec.Verify.AcceptanceChecks = nil
		Expect(k8sClient.Update(ctx, live)).To(Succeed())
		Expect(checkEnv()).To(BeEmpty())
	})
})
