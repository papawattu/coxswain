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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
	"github.com/papawattu/coxswain/internal/engine"
	"github.com/papawattu/coxswain/internal/policy"
)

// t213Enforcer is a fake engine.Enforcer that reports enforcing, and whose
// AgentPods names the Loop's namespace as the KubeArmor agent namespace: the
// real enforcer's AgentPods reports the namespace the posture ConfigMap is
// read from, and the T-213 visibility check reads the same ConfigMap.
type t213Enforcer struct{ ns string }

func (e t213Enforcer) Apply(context.Context, *coxv1alpha1.Loop, policy.EffectivePolicy) error {
	return nil
}
func (e t213Enforcer) Enforcing(context.Context, *coxv1alpha1.Loop) (bool, string) {
	return true, "Enforcing"
}
func (e t213Enforcer) KaptSpecHash(*coxv1alpha1.Loop, policy.EffectivePolicy) string { return "" }
func (e t213Enforcer) BPFNodeAffinity() *corev1.Affinity                             { return nil }
func (e t213Enforcer) AgentPods() (string, string)                                   { return e.ns, "kubearmor-app=kubearmor" }

var _ engine.Enforcer = t213Enforcer{}

var _ = Describe("T-213: the operator says when KubeArmor visibility is off for a Loop's namespace", func() {
	ctx := context.Background()

	t213Ns := func(prefix string) string {
		ns := prefix + "-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		return ns
	}

	t213NewLoop := func(ns, name string) types.UID {
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       s5aLoopSpec(),
		})).To(Succeed())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		return loop.UID
	}

	// t213Reconciler builds a reconciler whose enforcer reports the Loop's
	// namespace as the KubeArmor agent namespace, so the posture ConfigMap the
	// visibility check reads is the one the spec writes.
	t213Reconciler := func(ns string, audit AuditReader, rec *record.FakeRecorder) *LoopReconciler {
		return &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			apiReader: k8sClient,
			Recorder:  rec,
			Audit:     audit,
			Enforcer:  t213Enforcer{ns: ns},
		}
	}

	// t213Visibility writes the posture ConfigMap's "visibility" key (an
	// empty value removes the key: KubeArmor's built-in default then applies).
	t213Visibility := func(ns, visibility string) {
		key := types.NamespacedName{Name: engine.KubearmorConfigName, Namespace: ns}
		cm := &corev1.ConfigMap{}
		err := k8sClient.Get(ctx, key, cm)
		if err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
			cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: engine.KubearmorConfigName, Namespace: ns}}
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data["defaultFilePosture"] = "block"
		cm.Data["defaultNetworkPosture"] = "block"
		if visibility == "" {
			delete(cm.Data, "visibility")
		} else {
			cm.Data["visibility"] = visibility
		}
		if apierrors.IsNotFound(err) {
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
		} else {
			Expect(k8sClient.Update(ctx, cm)).To(Succeed())
		}
	}

	// t213Annotate sets or removes the namespace's kubearmor-visibility
	// annotation (QUICKSTART Step 3).
	t213Annotate := func(ns string, on bool) {
		n := &corev1.Namespace{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ns}, n)).To(Succeed())
		if n.Annotations == nil {
			n.Annotations = map[string]string{}
		}
		if on {
			n.Annotations["kubearmor-visibility"] = "process,file,network"
		} else {
			delete(n.Annotations, "kubearmor-visibility")
		}
		Expect(k8sClient.Update(ctx, n)).To(Succeed())
	}

	// t213Learn puts the Loop in learn mode: every referenced policy is
	// auditOnly (P6b), so PolicyEnforced=False/AuditOnly after the pass.
	t213Learn := func(ns, name string) {
		Expect(k8sClient.Create(ctx, &coxv1alpha1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "t213-learn", Namespace: ns},
			Spec:       coxv1alpha1.AgentPolicySpec{AuditOnly: true},
		})).To(Succeed())
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		loop.Spec.PolicyRefs = []string{"t213-learn"}
		Expect(k8sClient.Update(ctx, loop)).To(Succeed())
	}

	// t213Drain returns the Warning VisibilityOff Events the recorder holds.
	t213Drain := func(rec *record.FakeRecorder) []string {
		var ws []string
		for len(rec.Events) > 0 {
			e := <-rec.Events
			if strings.HasPrefix(e, "Warning VisibilityOff ") {
				ws = append(ws, e)
			}
		}
		return ws
	}

	t213Cond := func(loop *coxv1alpha1.Loop) *metav1.Condition {
		for i := range loop.Status.Conditions {
			if loop.Status.Conditions[i].Type == VisibilityOffCondition {
				return &loop.Status.Conditions[i]
			}
		}
		return nil
	}

	t213Blocked := func(loop *coxv1alpha1.Loop) *metav1.Condition {
		for i := range loop.Status.Conditions {
			if loop.Status.Conditions[i].Type == PolicyBlockedCondition {
				return &loop.Status.Conditions[i]
			}
		}
		return nil
	}

	It("a learn-mode Loop with no annotation and cluster visibility none gets the surface and exactly one Event (criterion 1)", func() {
		ns := t213Ns("t213-learn")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		name := "t213learn"
		t213NewLoop(ns, name)
		t213Learn(ns, name)
		t213Visibility(ns, "none")
		rec := record.NewFakeRecorder(64)
		r := t213Reconciler(ns, nil, rec)

		loop := s5aReconcile(r, ns, name)
		// Sanity: the Loop is really in learn mode, so the spec tests what it claims.
		enf := loopCondition(loop, PolicyEnforcedCondition)
		Expect(enf).NotTo(BeNil())
		Expect(enf.Reason).To(Equal(engine.ReasonAuditOnly))

		cond := t213Cond(loop)
		Expect(cond).NotTo(BeNil(), "criterion 1: the condition must surface the gap")
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(ReasonNamespaceNotAnnotated))
		Expect(cond.Message).To(ContainSubstring("visibility is off"))
		Expect(cond.Message).To(ContainSubstring("kubearmor-visibility"),
			"the message names the annotation that fixes it")
		Expect(cond.Message).To(ContainSubstring(ns))

		Expect(t213Drain(rec)).To(HaveLen(1), "criterion 3: one Event for the change")

		// A second pass with the same state: no new Event (criterion 3: one
		// Event for each change, not one for each pass).
		s5aReconcile(r, ns, name)
		Expect(t213Drain(rec)).To(BeEmpty(), "criterion 3: not one Event for each pass")
	})

	It("the surface clears when the annotation is set (criterion 3)", func() {
		ns := t213Ns("t213-clear")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		name := "t213clear"
		t213NewLoop(ns, name)
		t213Learn(ns, name)
		t213Visibility(ns, "none")
		rec := record.NewFakeRecorder(64)
		r := t213Reconciler(ns, nil, rec)

		// The positive leg: without the rule the condition never appears and
		// this spec fails here.
		loop := s5aReconcile(r, ns, name)
		Expect(t213Cond(loop)).NotTo(BeNil())
		Expect(t213Cond(loop).Status).To(Equal(metav1.ConditionTrue))
		Expect(t213Drain(rec)).To(HaveLen(1))

		t213Annotate(ns, true)
		loop = s5aReconcile(r, ns, name)
		cond := t213Cond(loop)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse), "criterion 3: the surface clears when the annotation is set")
		Expect(cond.Reason).To(Equal(ReasonVisibilityOn))
		Expect(t213Drain(rec)).To(BeEmpty(), "the clear is not a change that re-arms the Event")
	})

	It("cluster visibility on needs no annotation and no surface (criterion 1)", func() {
		ns := t213Ns("t213-on")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		name := "t213on"
		t213NewLoop(ns, name)
		t213Learn(ns, name)
		t213Visibility(ns, "none")
		rec := record.NewFakeRecorder(64)
		r := t213Reconciler(ns, nil, rec)

		// The positive leg: the gap surfaces while the cluster visibility is none.
		loop := s5aReconcile(r, ns, name)
		Expect(t213Cond(loop)).NotTo(BeNil())
		Expect(t213Cond(loop).Status).To(Equal(metav1.ConditionTrue))

		// The cluster lever: visibility on needs no annotation.
		t213Visibility(ns, "process,file,network")
		loop = s5aReconcile(r, ns, name)
		cond := t213Cond(loop)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(ReasonVisibilityOn))
	})

	It("in enforcing mode the PolicyBlocked message names the visibility gap (criterion 2)", func() {
		ns := t213Ns("t213-blocked")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		name := "t213blocked"
		uid := t213NewLoop(ns, name)
		t213Visibility(ns, "none")
		// The T-173 shape: a count that is too low because visibility is off.
		audit := newF62Audit()
		audit.Set(uid, alerts.Snapshot{Count: 6, Health: alerts.HealthHealthy})
		rec := record.NewFakeRecorder(64)
		r := t213Reconciler(ns, audit, rec)

		loop := s5aReconcile(r, ns, name)
		cond := t213Blocked(loop)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Message).To(ContainSubstring("6 action(s) blocked"))
		Expect(cond.Message).To(ContainSubstring("visibility is off"),
			"criterion 2: the PolicyBlocked message says the count may be missing blocked actions")
		Expect(cond.Message).To(ContainSubstring("kubearmor-visibility"))
	})

	It("the PolicyBlocked message carries no visibility note when the namespace is annotated", func() {
		ns := t213Ns("t213-annotated")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
		name := "t213annotated"
		uid := t213NewLoop(ns, name)
		t213Visibility(ns, "none")
		audit := newF62Audit()
		audit.Set(uid, alerts.Snapshot{Count: 6, Health: alerts.HealthHealthy})
		rec := record.NewFakeRecorder(64)
		r := t213Reconciler(ns, audit, rec)

		// The positive leg: unannotated, the note is there.
		loop := s5aReconcile(r, ns, name)
		Expect(t213Blocked(loop).Message).To(ContainSubstring("visibility is off"))

		t213Annotate(ns, true)
		loop = s5aReconcile(r, ns, name)
		cond := t213Blocked(loop)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Message).NotTo(ContainSubstring("visibility is off"),
			"the annotated namespace has visibility: the note would be false")
	})
})
