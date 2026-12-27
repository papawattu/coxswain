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

// User text (the goal, the checks, a rejection reason) reaches containers
// through env values and commands, which the kubelet rewrites. These tests
// apply that rewriting and require the original text to come out.

import (
	"context"
	"regexp"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/deliverytitle"
)

const dollarText = "Keep $$, $(HOME) and $HOME as 'written'"

var kubeletRef = regexp.MustCompile(`\$\$|\$\([^)]*\)`)

// kubeletRewrite follows the documented rules: "$$" becomes "$", and "$(NAME)"
// becomes the value of a known env var or stays as it is.
func kubeletRewrite(s string, env map[string]string) string {
	return kubeletRef.ReplaceAllStringFunc(s, func(m string) string {
		if m == "$$" {
			return "$"
		}
		if v, ok := env[m[2:len(m)-1]]; ok {
			return v
		}
		return m
	})
}

// containerEnv is the env a container sees: each value may refer to the ones
// before it.
func containerEnv(vars []corev1.EnvVar) map[string]string {
	env := map[string]string{}
	for _, v := range vars {
		env[v.Name] = kubeletRewrite(v.Value, env)
	}
	return env
}

// The positive control for kubeletRewrite itself.
func TestKubeletRewriteChangesUnescapedText(t *testing.T) {
	got := kubeletRewrite(dollarText, map[string]string{"HOME": "/scratch"})
	if want := "Keep $, /scratch and $HOME as 'written'"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPRTitleIsAsWritten(t *testing.T) {
	loop := &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: "dollartitle"},
		Spec: coxv1alpha1.LoopSpec{
			Goal:      dollarText,
			Workspace: coxv1alpha1.Workspace{Repo: testGiteaExampleRepoURL},
			Delivery:  &coxv1alpha1.DeliveryConfig{Mode: coxv1alpha1.DeliveryModePullRequest},
		},
	}
	commit := strings.Repeat("0", 40)
	r := &LoopReconciler{CNIProber: testCNIProber()}
	c := r.deliverPushContainer(loop, commit, "coxswain/dollartitle", baseBranch)
	env := containerEnv(c.Env)
	env["HOME"] = "/from-the-image"
	got := parseScriptPRTitle(t, kubeletRewrite(deliverContainerScript(t, c), env))
	if want := deliverytitle.Title(dollarText); got != want {
		t.Fatalf("PR_TITLE is %q, want %q", got, want)
	}
}

func TestJudgeReadsGoalAndChecksAsWritten(t *testing.T) {
	loop := judgeTestLoop("dollarjudge")
	loop.Spec.Goal = "Judge $$ and $(COX_JUDGE_BASE_URL)"
	loop.Spec.Verify.AcceptanceChecks = []string{"echo $$ $(COX_JUDGE_GOAL)"}
	r := &LoopReconciler{MemoryWriterImage: "operator:judge-test", WorkspaceGitImage: "git:verify-test"}
	job, err := r.buildJudgeJob(loop)
	if err != nil {
		t.Fatal(err)
	}
	got, want := containerEnv(job.Spec.Template.Spec.Containers[0].Env), r.judgeEnvValueMap(loop)
	for _, name := range []string{"COX_JUDGE_BASE_URL", "COX_JUDGE_GOAL", "COX_JUDGE_CHECKS"} {
		if want[name] == "" || got[name] != want[name] {
			t.Errorf("%s is %q, want %q", name, got[name], want[name])
		}
	}
}

func TestPlanFeedbackIsAsWritten(t *testing.T) {
	cmd := phaseInitCommand(coxv1alpha1.LoopPhasePlanning, 0, 1, "", dollarText, "")
	got := kubeletRewrite(cmd[len(cmd)-1], map[string]string{"HOME": "/scratch"})
	if want := "--plan-feedback=" + dollarText; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

var _ = Describe("the goal reaches the agent as written", func() {
	ctx := context.Background()

	It("sets the goal and the delivery title, and follows a goal edit", func() {
		ns := "agent-goal-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		key := types.NamespacedName{Name: "agentgoal", Namespace: ns}

		expectGoal := func(goal string) {
			GinkgoHelper()
			r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			sb := &sandboxv1beta1.Sandbox{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: key.Name + "-sandbox", Namespace: ns}, sb)).To(Succeed())
			env := containerEnv(sb.Spec.PodTemplate.Spec.Containers[0].Env)
			Expect(env).To(HaveKeyWithValue("HOME", "/scratch"))
			Expect(env).To(HaveKeyWithValue(coxGoal, goal))
			Expect(env).To(HaveKeyWithValue(coxDeliveryTitle, deliverytitle.Title(goal)))
		}

		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      dollarText,
				Workspace: testWorkspace(),
				Agent: coxv1alpha1.AgentConfig{
					Image:             runnerImage,
					Model:             testModel,
					EndpointSecretRef: d33ModelCredsSecret,
					ModelEndpoint:     d34ModelEndpoint,
				},
			},
		})).To(Succeed())
		expectGoal(dollarText)

		By("updating the env when the goal is edited (same Loop, re-reconcile)")
		live := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, key, live)).To(Succeed())
		live.Spec.Goal = "Now $(HOME) and $$$$"
		Expect(k8sClient.Update(ctx, live)).To(Succeed())
		expectGoal(live.Spec.Goal)
	})
})
