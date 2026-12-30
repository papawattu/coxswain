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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/engine"
)

// T-216 spec 14: a change of the posture ConfigMap starts a pass for the
// enforcing Loops (kubeArmorConfigMapToLoopRequests). Held Loops have their own
// bounded window and learn-mode Loops skip the posture check, so neither is
// enqueued; a terminal Loop is never requeued.
func TestKubeArmorConfigMapToLoopRequests(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := coxv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	loop := func(name string, phase coxv1alpha1.LoopPhase, status metav1.ConditionStatus, reason string) *coxv1alpha1.Loop {
		l := &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: name}}
		l.Status.Phase = phase
		if reason != "" {
			setCondition(l, string(PolicyEnforcedCondition), status, reason, "test")
		}
		return l
	}
	enforcing := loop("l1", coxv1alpha1.LoopPhaseImplementing, metav1.ConditionTrue, "Enforcing")
	held := loop("l2", coxv1alpha1.LoopPhaseImplementing, metav1.ConditionFalse, engine.ReasonPostureNotBlocking)
	learn := loop("l3", coxv1alpha1.LoopPhaseImplementing, metav1.ConditionFalse, engine.ReasonAuditOnly)
	terminal := loop("l4", coxv1alpha1.LoopPhaseSucceeded, metav1.ConditionTrue, "Enforcing")
	noCond := loop("l5", coxv1alpha1.LoopPhaseImplementing, "", "")

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(enforcing, held, learn, terminal, noCond).Build()
	r := &LoopReconciler{Client: cl}

	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kubearmor", Name: engine.KubearmorConfigName}}
	got := r.kubeArmorConfigMapToLoopRequests(t.Context(), cm)
	want := []types.NamespacedName{{Namespace: "tenant-a", Name: "l1"}}
	if len(got) != len(want) || got[0].NamespacedName != want[0] {
		t.Fatalf("only the enforcing Loop must get a pass, got %v", got)
	}

	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kubearmor", Name: "some-other-cm"}}
	if got := r.kubeArmorConfigMapToLoopRequests(t.Context(), other); len(got) != 0 {
		t.Fatalf("a ConfigMap that is not the posture ConfigMap must map to no pass, got %v", got)
	}

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "kubearmor", Name: "some-pod"}}
	if got := r.kubeArmorConfigMapToLoopRequests(t.Context(), pod); len(got) != 0 {
		t.Fatalf("a non-ConfigMap object must map to no pass, got %v", got)
	}
}
