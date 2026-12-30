/*
Copyright 2026.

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

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// T-130 (T-113-D1, D4, D5): a dogfood run made from the shipped sample must not
// need a patch by hand. These specs render config/samples/dogfood-homelab.yaml
// the way docs/DOGFOOD.md says and check the parts the T-113 run had to add.
// T-218: the namespace fence is deny-all — no ingress, no egress rules.
var _ = Describe("T-130: the guardrailed dogfood sample", func() {
	const namespace = "dogfood-t130-20261227-120000"

	// Every placeholder the sample header lists, with a value of the right shape.
	// T-218: the fence is deny-all, so the old fence placeholders
	// (<MODEL-CIDR>, <MODEL-PORT>, <GIT-CIDR>, <REGISTRY-CIDR>) are gone
	// from the sample. render() fails on any placeholder not in this map.
	values := map[string]string{
		"<RUN-NAMESPACE>":         namespace,
		"<GOAL>":                  "todo",
		"<MODEL-HOST:PORT>":       "192.0.2.20:8000",
		"<MODEL>":                 "test-model",
		"<THE-GOAL-TEST-COMMAND>": "go test ./...",
		"<THE-SMOKE-CHECK>":       "./smoke.sh",
	}

	render := func() []*unstructured.Unstructured {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", "dogfood-homelab.yaml"))
		Expect(err).NotTo(HaveOccurred())
		text := string(data)
		for placeholder, value := range values {
			text = strings.ReplaceAll(text, placeholder, value)
		}
		var objects []*unstructured.Unstructured
		for document := range strings.SplitSeq(text, "\n---\n") {
			object := map[string]any{}
			Expect(yaml.Unmarshal([]byte(document), &object)).To(Succeed(), "%s", document)
			if len(object) == 0 {
				continue // the header comment
			}
			remarshalled, err := yaml.Marshal(object)
			Expect(err).NotTo(HaveOccurred())
			Expect(regexp.MustCompile(`<[A-Z][A-Z:-]+>`).FindString(string(remarshalled))).To(BeEmpty(),
				"a placeholder this spec does not know")
			objects = append(objects, &unstructured.Unstructured{Object: object})
		}
		return objects
	}

	// only returns the sample's single object of the kind, decoded into out.
	only := func(kind string, out any) {
		GinkgoHelper()
		var found []*unstructured.Unstructured
		for _, object := range render() {
			if object.GetKind() == kind {
				found = append(found, object)
			}
		}
		Expect(found).To(HaveLen(1), "the sample must hold exactly one %s", kind)
		Expect(runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(found[0].Object, out, true)).To(Succeed())
	}

	It("lets the operator read Secrets in the run namespace (D1)", func() {
		binding := &rbacv1.RoleBinding{}
		only("RoleBinding", binding)
		Expect(binding.Namespace).To(Equal(namespace))
		Expect(binding.RoleRef).To(Equal(rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "coxswain-coxswain-secret-reader",
		}), "the name install.yaml gives the ClusterRole")
		Expect(binding.Subjects).To(ConsistOf(rbacv1.Subject{
			Kind: rbacv1.ServiceAccountKind, Name: "coxswain-controller-manager", Namespace: "coxswain-system",
		}))
	})

	It("fences the run namespace deny-all: no ingress, no egress rules (T-218)", func() {
		fence := &networkingv1.NetworkPolicy{}
		only("NetworkPolicy", fence)
		Expect(fence.Namespace).To(Equal(namespace))
		Expect(fence.Spec.PodSelector).To(Equal(metav1.LabelSelector{}),
			"the fence selects every pod in the run namespace")
		Expect(fence.Spec.PolicyTypes).To(ConsistOf(networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress))
		Expect(fence.Spec.Ingress).To(BeEmpty(),
			"NetworkPolicies are additive: a fence rule cannot narrow what an operator policy allows, only widen it (T-218)")
		Expect(fence.Spec.Egress).To(BeEmpty(),
			"a fence egress rule gives every pod a way out past the operator's proxies and DNS forwarder (T-218)")
	})

	It("holds the plan for the owner and keeps the go preset (D4, D5)", func() {
		loop := &coxv1alpha1.Loop{}
		only("Loop", loop)
		Expect(loop.Spec.Approval).NotTo(BeNil(), "without spec.approval the CRD default is Auto")
		Expect(loop.Spec.Approval.Mode).To(Equal(coxv1alpha1.ApprovalModeManual))
		Expect(loop.Spec.Verify.Preset).To(Equal("go"))
	})

	It("delivers the verified commit as a draft PR and keeps a step budget that fits a real run (T-199)", func() {
		loop := &coxv1alpha1.Loop{}
		only("Loop", loop)
		Expect(loop.Spec.Delivery).NotTo(BeNil(),
			"without spec.delivery the CRD default is mode None: the Loop Succeeds and opens no PR, and the verified commit lives only on the workspace volume the cleanup deletes (T-199)")
		Expect(loop.Spec.Delivery.Mode).To(Equal(coxv1alpha1.DeliveryModePullRequest))
		Expect(loop.Spec.Delivery.Draft).NotTo(BeNil(), "the run's PR must be a draft, stated explicitly")
		Expect(*loop.Spec.Delivery.Draft).To(BeTrue())
		Expect(loop.Spec.Loop.MaxSteps).NotTo(BeNil())
		Expect(*loop.Spec.Loop.MaxSteps).To(Equal(int32(75)),
			"the 12-29 todo run's attempts 1 and 2 hit the old 25-step bound (T-199); 75 covers the 69 implement requests the run spent in total")
	})

	It("is admitted whole by the apiserver with the current CRDs", func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, ns)).To(Succeed()) })

		var kinds []string
		for _, object := range render() {
			kinds = append(kinds, object.GetKind())
			if object.GetKind() == "Namespace" {
				continue // created above: the others need it to exist
			}
			Expect(object.GetNamespace()).To(Equal(namespace), "%s %s", object.GetKind(), object.GetName())
			Expect(k8sClient.Create(ctx, object, client.DryRunAll, client.FieldValidation(metav1.FieldValidationStrict))).
				To(Succeed(), "%s %s", object.GetKind(), object.GetName())
		}
		Expect(kinds).To(ConsistOf("Namespace", "RoleBinding", "ResourceQuota", "NetworkPolicy", "Loop"))
	})
})
