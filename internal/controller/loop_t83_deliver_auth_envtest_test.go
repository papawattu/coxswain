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

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// T-83 AC5: the deliver Job the operator creates carries the curl config
// file's memory-backed 'deliver-auth' volume (no sizeLimit), mounted in the
// push container ONLY; a Loop with no credential gets no volume, no -K and
// no curl config path in its script.
var _ = Describe("T-83: deliver-auth tmpfs for the push container's curl config (envtest)", func() {
	ctx := context.Background()
	freshNS := func(prefix string) string {
		ns := prefix + "-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		return ns
	}

	It("mounts deliver-auth (medium Memory, no sizeLimit) in the push container only, and the push curls read -K", func() {
		ns := freshNS("t83-auth")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		name := "t83auth"
		r := s6Succeeded(name, ns, inClusterRepoURL)
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)

		var vol *corev1.Volume
		for i := range job.Spec.Template.Spec.Volumes {
			if job.Spec.Template.Spec.Volumes[i].Name == deliverAuthVol {
				vol = &job.Spec.Template.Spec.Volumes[i]
			}
		}
		Expect(vol).NotTo(BeNil(), "the deliver pod must carry the %s volume", deliverAuthVol)
		Expect(vol.EmptyDir).NotTo(BeNil(), "%s must be an emptyDir", deliverAuthVol)
		Expect(vol.EmptyDir.Medium).To(Equal(corev1.StorageMediumMemory), "%s must be memory-backed (the token never lands on node disk)", deliverAuthVol)
		Expect(vol.EmptyDir.SizeLimit).To(BeNil(), "%s carries no sizeLimit", deliverAuthVol)

		inits, push := s6JobContainers(job)
		mounted := false
		for _, m := range push.VolumeMounts {
			if m.Name == deliverAuthVol {
				mounted = true
				Expect(m.MountPath).To(Equal(deliverAuthPath))
				Expect(m.ReadOnly).To(BeFalse(), "the push script writes the config file")
			}
		}
		Expect(mounted).To(BeTrue(), "the push container must mount %s", deliverAuthVol)
		for n, c := range inits {
			for _, m := range c.VolumeMounts {
				Expect(m.Name).NotTo(Equal(deliverAuthVol), "init container %s must not mount %s", n, deliverAuthVol)
			}
		}

		script := push.Command[2]
		// T-104: the count moved 3 -> 5 — the push script's new open-PR list and
		// close-superseded curls read the header from the config file like the rest.
		Expect(strings.Count(script, "-K "+deliverCurlConfig)).To(Equal(5), "every provider API curl reads the header from the config file")
		Expect(script).NotTo(ContainSubstring("API_AUTH"))
		Expect(script).NotTo(ContainSubstring("-c http.extraHeader"))
	})

	It("gives a no-credential deliver Loop no deliver-auth volume and no -K", func() {
		ns := freshNS("t83-nocred")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		name := "t83nocred"
		r := s6Succeeded(name, ns, inClusterRepoURL, func(l *coxv1alpha1.Loop) { l.Spec.Workspace.GitCredentialSecret = "" })
		s6Reconcile(r, ns, name)
		job := s6GetJob(ns, name)
		for _, v := range job.Spec.Template.Spec.Volumes {
			Expect(v.Name).NotTo(Equal(deliverAuthVol), "a no-credential deliver pod needs no auth volume")
		}
		_, push := s6JobContainers(job)
		script := push.Command[2]
		Expect(script).To(ContainSubstring("curl -sfS"), "positive control: the push script still calls the provider API")
		Expect(script).NotTo(ContainSubstring("-K "))
		Expect(script).NotTo(ContainSubstring(deliverAuthPath))
		Expect(script).NotTo(ContainSubstring(`-H ""`))
	})
})
