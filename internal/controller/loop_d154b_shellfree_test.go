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

package controller

// D154 (b) (R64 I288; owner decisions 11-30 (b) + 12-03 (a); the design is
// docs/D154-SHELL-FREE-HARNESS.md on slice/d154-shell-free-harness, #563):
// an agent adapter the operator attests shell-free
// (--agent-harness name=image,shell=none) runs no shell at all, so its
// AgentPolicy exec list may fence the shell out of the WHOLE sandbox pod
// (the KubeArmorPolicy process rule is pod-level, init containers included;
// the operator's own init containers are shell-free too — D154 (a), the
// coxswain-init binary). D46's /bin/sh-in-exec-list rejection is skipped
// only for a Loop whose spec.agent.harness carries the attestation; a
// harness that is listed but not attested still fails with
// ExecListMissingShell, and so does the reference runner (harness empty).
//
// Gate mutations (R20 I49 norm, scratch worktree only):
//   - ignoring the attestation (the exemption always false) must make the
//     first spec FAIL (the shell-free Loop is rejected and its sandbox is
//     never created);
//   - removing the D46 check entirely must make the second spec FAIL (the
//     not-attested Loop's shell-less list is accepted and its sandbox is
//     created).

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/engine"
)

const (
	d154bPolicyName  = "d154b-pol"
	d154bHarnessName = "standard-agent"
	// The second harness: LISTED (the image is known) but not attested
	// shell-free — the exemption must key on the attestation, not on the
	// harness being listed.
	d154bShellAgent = "shell-agent"
)

// d154bCondition returns the named Loop's PolicyValid condition re-read from
// the API server, or nil when absent.
func d154bCondition(ctx context.Context, ns, loopName string) *metav1.Condition {
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: loopName}, loop)).To(Succeed())
	for i := range loop.Status.Conditions {
		if loop.Status.Conditions[i].Type == policyValidType {
			return &loop.Status.Conditions[i]
		}
	}
	return nil
}

var _ = Describe("D154 (b): a harness attested shell-free is exempted from D46's /bin/sh requirement", func() {
	var (
		ctx context.Context
		r   *LoopReconciler
		ns  string
	)

	// The standard-agent's shell-less exec list (its sample minus the shell
	// entries): the runtime's node + the runner's git. No /bin/sh — exactly
	// the list D46 rejects for an undeclared harness.
	shfreeExecList := []string{"/usr/local/bin/node", c6aGitBin}

	BeforeEach(func() {
		ctx = context.Background()
		r = &LoopReconciler{
			CNIProber:   testCNIProber(),
			Client:      k8sClient,
			Scheme:      k8sClient.Scheme(),
			Enforcer:    &engine.KubeArmorEnforcer{Client: k8sClient, ProxyFQDN: ProxyServiceFQDN, EgressProxyFQDN: EgressProxyServiceFQDN, ToolProxyFQDN: ToolProxyServiceFQDN},
			RunnerImage: runnerImage,
			// Two harnesses on one reconciler: standard-agent is attested
			// shell-free (shell=none); shell-agent is listed but NOT attested.
			AgentHarnesses: map[string]string{
				d154bHarnessName: "registry.example/agent-standard-agent@sha256:1",
				d154bShellAgent:  "registry.example/agent-shell@sha256:2",
			},
			AgentHarnessShellFree: map[string]bool{d154bHarnessName: true},
			PodCIDR:               i42bPodCIDR,
			ServiceCIDR:           i42bServiceCIDR,
			EgressProxyImage:      i42bEgressProxyImg,
			// The real KubeArmor enforcer + AllowUnenforced so the D30 gate
			// passes once the policy is valid (same setup as the D46 specs).
			AllowUnenforced: true,
		}
		ns = "d154b-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) })
		// The model endpoint pair a harness Loop needs (D34: the harness runs
		// the contract, so the NoModelEndpoint gate applies to it).
		Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "d154b-model-cred", Namespace: ns}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &coxv1alpha1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: d154bPolicyName, Namespace: ns},
			Spec:       coxv1alpha1.AgentPolicySpec{Exec: shfreeExecList},
		})).To(Succeed())
	})

	buildD154bLoop := func(name, harness string) *coxv1alpha1.Loop {
		return &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:       "d154 (b) shell-free harness exemption",
				Workspace:  coxv1alpha1.Workspace{Repo: c6aTestRepo, Ref: loopRef},
				PolicyRefs: []string{d154bPolicyName},
				Agent:      coxv1alpha1.AgentConfig{Harness: harness, Model: testModel, EndpointSecretRef: "d154b-model-cred", ModelEndpoint: "fake-model:8000"},
			},
		}
	}

	It("treats the shell-less exec list as VALID for a harness attested shell-free (shell=none) and creates the sandbox", func() {
		name := "d154b-valid"
		Expect(k8sClient.Create(ctx, buildD154bLoop(name, d154bHarnessName))).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		Expect(err).NotTo(HaveOccurred())

		pv := d154bCondition(ctx, ns, name)
		Expect(pv).ToNot(BeNil(), "the Loop must have a PolicyValid condition")
		Expect(pv.Status).To(Equal(metav1.ConditionTrue),
			"D154 (b): a harness attested shell-free may fence /bin/sh out of the whole pod — the shell-less exec list must be accepted")
		Expect(pv.Reason).To(Equal("Valid"))
		Expect(d46SandboxExists(ctx, ns, name)).To(BeTrue(),
			"D154 (b): the attested shell-free Loop's sandbox must be created")
	})

	It("still rejects with ExecListMissingShell a harness that is listed but NOT attested shell-free (same policy)", func() {
		// Same namespace, same (shell-less) policy, a DIFFERENT Loop whose
		// harness is listed on the operator but lacks the shell=none
		// attestation. The exemption must key on the attestation, not on the
		// harness being known to the operator.
		name := "d154b-notattested"
		Expect(k8sClient.Create(ctx, buildD154bLoop(name, d154bShellAgent))).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		Expect(err).NotTo(HaveOccurred())

		pv := d154bCondition(ctx, ns, name)
		Expect(pv).ToNot(BeNil())
		Expect(pv.Status).To(Equal(metav1.ConditionFalse))
		Expect(pv.Reason).To(Equal(d46Reason),
			"D154 (b): listing a harness without shell=none does NOT exempt it from D46")
		Expect(pv.Message).To(ContainSubstring("/bin/sh"))
		Expect(d46SandboxExists(ctx, ns, name)).To(BeFalse(),
			"D154 (b): the not-attested Loop's sandbox must NOT be created")
	})

	// kaptExecPathsOf returns the agent KubeArmorPolicy's process.matchPaths
	// paths from a fetched unstructured object (the I43 helper, inlined).
	kaptExecPathsOf := func(obj *unstructured.Unstructured) []string {
		spec, _, _ := unstructured.NestedMap(obj.Object, engine.KaptSpecKey)
		proc, _, _ := unstructured.NestedMap(spec, engine.KaptProcessKey)
		items, _ := proc[engine.KaptMatchPathsKey].([]any)
		paths := make([]string, 0, len(items))
		for _, it := range items {
			paths = append(paths, it.(map[string]any)["path"].(string))
		}
		return paths
	}

	It("updates the agent KubeArmorPolicy in place when the harness shell attestation changes and the exec list is edited (I43 same-Loop)", func() {
		const name = "d154b-update"
		Expect(k8sClient.Create(ctx, buildD154bLoop(name, d154bHarnessName))).To(Succeed())

		reconcileWith := func(rr *LoopReconciler) {
			_, err := rr.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
			Expect(err).NotTo(HaveOccurred())
		}
		getKapt := func() *unstructured.Unstructured {
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(engine.KubeArmorGVK)
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "coxswain-" + name}, obj)).To(Succeed())
			return obj
		}

		// Step 1: the operator has not yet declared shell=none — simulate
		// the restart by clearing the attestation map (a flag change, not a
		// Loop change; restored at the Step 1->2 boundary). The shell-less
		// exec list is rejected and no agent KubeArmorPolicy exists.
		savedShellFree := r.AgentHarnessShellFree
		r.AgentHarnessShellFree = nil
		reconcileWith(r)
		pv := d154bCondition(ctx, ns, name)
		Expect(pv).ToNot(BeNil())
		Expect(pv.Status).To(Equal(metav1.ConditionFalse))
		Expect(pv.Reason).To(Equal(d46Reason), "without the attestation D46 holds")
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(engine.KubeArmorGVK)
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "coxswain-" + name}, obj)
		Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "no agent KubeArmorPolicy while the attestation is absent")

		// Step 2: the operator restarts with shell=none — the attestation
		// changes; re-reconcile the SAME Loop. The shell-less list is now
		// valid and the agent KubeArmorPolicy is created with it (no /bin/sh).
		r.AgentHarnessShellFree = savedShellFree
		reconcileWith(r)
		pv = d154bCondition(ctx, ns, name)
		Expect(pv).ToNot(BeNil())
		Expect(pv.Status).To(Equal(metav1.ConditionTrue),
			"the SAME Loop must be accepted once the attestation is added")
		obj = getKapt()
		firstUID := obj.GetUID()
		paths := kaptExecPathsOf(obj)
		Expect(paths).To(ContainElement("/usr/local/bin/node"))
		Expect(paths).ToNot(ContainElement(runnerShellPath),
			"the attested shell-free harness's list must fence /bin/sh out")

		// Step 3: edit the referenced AgentPolicy's exec list (add gofmt) and
		// re-reconcile the SAME Loop. The EXISTING agent KubeArmorPolicy is
		// UPDATED in place (same UID — not recreated) with the new list.
		ap := &coxv1alpha1.AgentPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: d154bPolicyName}, ap)).To(Succeed())
		ap.Spec.Exec = append(ap.Spec.Exec, "/usr/local/bin/gofmt")
		Expect(k8sClient.Update(ctx, ap)).To(Succeed())
		reconcileWith(r)

		obj = getKapt()
		Expect(obj.GetUID()).To(Equal(firstUID),
			"the agent KubeArmorPolicy must be updated in place, not recreated")
		paths = kaptExecPathsOf(obj)
		Expect(paths).To(ContainElement("/usr/local/bin/gofmt"),
			"the updated exec list must GAIN the new entry on the same-Loop reconcile")
		Expect(paths).To(ContainElement("/usr/local/bin/node"))
		Expect(paths).ToNot(ContainElement(runnerShellPath),
			"the update must not reintroduce /bin/sh for the attested harness")
	})
})
