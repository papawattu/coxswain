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
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
	"github.com/papawattu/coxswain/internal/policy"
)

// T-164: KubeArmor reports some file actions with a relative path. All Loops
// share one worker, so the save of such a record must end.
var _ = Describe("T-164: a relative path in a learn record does not stop the operator", func() {
	It("saves the records, reads them again, and reconciles a second Loop", func() {
		ctx := context.Background()
		ns := "t164-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})
		Expect(k8sClient.Create(ctx, &coxv1alpha1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "learn", Namespace: ns},
			Spec:       coxv1alpha1.AgentPolicySpec{Exec: []string{"/bin/sh"}, AuditOnly: true},
		})).To(Succeed())
		audit := newF62Audit()
		r := &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			apiReader: k8sClient,
			Recorder:  record.NewFakeRecorder(64),
			Audit:     audit,
			Enforcer:  &fakeEnforcer{enforcing: true},
			ApplyEnforcementWritesFn: func(context.Context, *coxv1alpha1.Loop, policy.EffectivePolicy) error {
				return nil
			},
		}
		newLoop := func(name string, files ...string) *coxv1alpha1.Loop {
			GinkgoHelper()
			loop := &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: s5aLoopSpec()}
			loop.Spec.PolicyRefs = []string{"learn"}
			Expect(k8sClient.Create(ctx, loop)).To(Succeed())
			recs := make([]alerts.Record, len(files))
			for i, f := range files {
				recs[i] = learnSummaryTestRecord(f, 1, "2026-12-28T10:00:00Z")
			}
			audit.SetLearnSummary(loop.UID, recs, 0)
			return loop
		}
		reconcileLoop := func(loop *coxv1alpha1.Loop) {
			GinkgoHelper()
			done := make(chan error, 1)
			go func() {
				defer func() {
					if p := recover(); p != nil {
						done <- fmt.Errorf("panic: %v", p)
					}
				}()
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(loop)})
				done <- err
			}()
			Eventually(done, 20*time.Second).Should(Receive(BeNil()), "the reconcile of %s must end", loop.Name)
		}
		saved := func(loop *coxv1alpha1.Loop) []string {
			GinkgoHelper()
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: learnSummaryCMName(loop.Name)}, cm)).To(Succeed())
			return targetsOf(parseLearnRecords(cm.Data[learnSummaryRecordsKey]))
		}

		first := newLoop("first", "pipe:[12345]", "x", "/etc/hosts")
		reconcileLoop(first)
		Expect(saved(first)).To(ConsistOf("pipe:[12345]", "x", "/etc/hosts"))

		By("reading the saved records again, as after an operator restart")
		audit.SetLearnSummary(first.UID, []alerts.Record{learnSummaryTestRecord("../a", 1, "2026-12-28T10:00:01Z")}, 0)
		reconcileLoop(first)
		Expect(saved(first)).To(ConsistOf("pipe:[12345]", "x", "../a", "/etc/hosts"))

		By("reconciling a second Loop")
		second := newLoop("second", "/etc/passwd")
		reconcileLoop(second)
		Expect(saved(second)).To(ConsistOf("/etc/passwd"))
	})
})
