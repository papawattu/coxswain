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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/engine"
)

// T-213: PR 786 set the cluster's KubeArmor visibility to "none"
// (config/kubearmor/kubearmorconfig.yaml) because cluster-wide visibility
// OOM-killed the agent in T-203. A namespace then needs the
// kubearmor-visibility annotation (QUICKSTART Step 3) before KubeArmor
// records anything for it: without it learn mode records little or nothing,
// and the PolicyBlocked count is too low (T-173 measured 6 of about 1,170).
// This file names that gap on the Loop itself, the way the operator already
// names every other gap it can observe.
//
// The surface is a SURFACE, not a gate input (the PolicyBlocked rule, Q5):
// it never fails, pauses or holds the Loop.

const (
	// VisibilityOffCondition is the condition type recording that KubeArmor
	// visibility is off for the Loop's namespace: the cluster's visibility is
	// "none" AND the namespace carries no kubearmor-visibility annotation.
	//
	//   - True (reason NamespaceNotAnnotated): the gap is present, and the
	//     message names the fix command. A Warning Event (reason
	//     VisibilityOff) is emitted when the condition turns True — once per
	//     change, never once per pass (criterion 3).
	//   - False (reason VisibilityOn): the gap is gone — the annotation is
	//     set, or the cluster's visibility is not "none".
	//   - Absent: the operator could not read the setting (the posture
	//     ConfigMap or the namespace is unreadable, or KubeArmor is not
	//     installed), so the operator says nothing rather than guess. A
	//     failed read is the engine's posture surface to report, not this
	//     one's.
	//
	// It is written for a Loop in LEARN mode only (criterion 1): learn mode
	// is the mode that records, so a silent recorder is the gap that hurts.
	// In enforcing mode the PolicyBlocked message names the same fact
	// (criterion 2), and a second condition would double-surface it.
	VisibilityOffCondition = "VisibilityOff"

	// ReasonNamespaceNotAnnotated is the VisibilityOff=True reason: the
	// cluster's visibility is "none" and the Loop's namespace has no
	// kubearmor-visibility annotation.
	ReasonNamespaceNotAnnotated = "NamespaceNotAnnotated"

	// ReasonVisibilityOn is the VisibilityOff=False reason: visibility is on
	// for the Loop's namespace (the annotation is set, or the cluster's
	// visibility is not "none").
	ReasonVisibilityOn = "VisibilityOn"

	// visibilityOffEventReason is the Event reason of the Warning Event
	// emitted when the surface turns True. It matches the condition type,
	// like DNSForwarderNotReady does.
	visibilityOffEventReason = "VisibilityOff"

	// kubearmorVisibilityAnnotation is the namespace annotation that turns
	// KubeArmor visibility on for that namespace (QUICKSTART Step 3,
	// config/kubearmor/kubearmorconfig.yaml).
	kubearmorVisibilityAnnotation = "kubearmor-visibility"

	// kubearmorVisibilityOff is the value of the kubearmor-config ConfigMap's
	// "visibility" key that turns visibility off: the KubeArmorConfig CR's
	// defaultVisibility "none" (PR 786). An absent key is NOT off — KubeArmor's
	// built-in default is process,file,network — and an empty value is off (an
	// empty visibility list records nothing).
	kubearmorVisibilityOff = "none"
)

// visibilityState is the Loop's KubeArmor visibility state, read once per
// pass and shared by the two surfaces that name it: the VisibilityOff
// condition (criterion 1) and the PolicyBlocked message (criterion 2).
type visibilityState struct {
	// known is false when either read failed or the posture ConfigMap is
	// absent: the operator surfaces nothing rather than guess (a failed read
	// is the engine's posture surface to report), and the PolicyBlocked
	// message carries no visibility note.
	known bool
	// off is true when the cluster's visibility is "none" AND the Loop's
	// namespace has no kubearmor-visibility annotation.
	off bool
}

// readVisibilityState reads the Loop's KubeArmor visibility state: the
// cluster's "visibility" key in the posture ConfigMap the KubeArmor operator
// syncs (the KubeArmorConfig CR's defaultVisibility, PR 786), plus the Loop's
// namespace annotation (QUICKSTART Step 3). No new RBAC (criterion 4):
// configmaps get, namespaces get and events create are all already in
// role.yaml — the T-216 posture code already reads the same ConfigMap.
func (r *LoopReconciler) readVisibilityState(ctx context.Context, loop *coxv1alpha1.Loop) visibilityState {
	// The Loop's own namespace first: the annotation is what the operator
	// sets to turn visibility on.
	loopNS := &corev1.Namespace{}
	if err := r.visibilityReader().Get(ctx, types.NamespacedName{Name: loop.Namespace}, loopNS); err != nil {
		return visibilityState{}
	}
	_, annotated := loopNS.Annotations[kubearmorVisibilityAnnotation]

	cm := &corev1.ConfigMap{}
	if err := r.visibilityReader().Get(ctx, types.NamespacedName{Name: engine.KubearmorConfigName, Namespace: r.kubeArmorAgentNamespace()}, cm); err != nil {
		// No posture ConfigMap: KubeArmor is not configured (or not
		// installed). The engine's own surfaces report that; this one says
		// nothing rather than guess.
		return visibilityState{}
	}
	v, hasKey := cm.Data["visibility"]
	// An absent key is NOT off (KubeArmor's built-in default is
	// process,file,network); an empty value is off (an empty visibility list
	// records nothing).
	off := !annotated && hasKey && (v == kubearmorVisibilityOff || v == "")
	return visibilityState{known: true, off: off}
}

// kubeArmorAgentNamespace is the namespace the KubeArmor agent lives in, and
// where its posture ConfigMap is read from. The Enforcer knows it (AgentPods,
// engine.Enforcer); a fake or absent Enforcer does not report it, and the
// production default is "kubearmor" (the engine's own default, see
// kubearmor_enforcer.go agentNamespace).
func (r *LoopReconciler) kubeArmorAgentNamespace() string {
	if r.Enforcer != nil {
		if rep, ok := r.Enforcer.(interface{ AgentPods() (string, string) }); ok {
			if ns, _ := rep.AgentPods(); ns != "" {
				return ns
			}
		}
	}
	return "kubearmor"
}

// visibilityReader returns the reader the visibility reads go through: the
// APIReader when wired (SetupWithManager), else the cached client (a bare
// test reconciler) — the same fallback the baseCommit read uses.
func (r *LoopReconciler) visibilityReader() client.Reader {
	if r.apiReader != nil {
		return r.apiReader
	}
	return r.Client
}

// checkVisibility surfaces or clears the VisibilityOff condition from the
// state read this pass. Learn mode only (criterion 1): learn mode is the mode
// that records, so a silent recorder is the gap that hurts. In enforcing mode
// the PolicyBlocked message names the same fact (criterion 2), and a second
// condition would double-surface it. It never holds or fails the Loop (Q5).
func (r *LoopReconciler) checkVisibility(loop *coxv1alpha1.Loop, vis visibilityState) {
	if !vis.known {
		return // a failed read is the engine's posture surface to report, not this one's
	}
	if vis.off && loopInLearnMode(loop) && !isTerminalPhase(loop.Status.Phase) {
		r.surfaceVisibilityOff(loop)
		return
	}
	r.clearVisibilityOff(loop)
}

// loopInLearnMode reports whether the Loop's PolicyEnforced condition says
// learn mode (P6b). applyEffectivePolicyAndConditions set it earlier in the
// same pass, so the reason is current.
func loopInLearnMode(loop *coxv1alpha1.Loop) bool {
	c := loopCondition(loop, PolicyEnforcedCondition)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == engine.ReasonAuditOnly
}

// surfaceVisibilityOff sets the condition and emits one Warning Event when it
// turns True (criterion 3: one Event for the change, not one for each pass —
// the DNSForwarderNotReady pattern).
func (r *LoopReconciler) surfaceVisibilityOff(loop *coxv1alpha1.Loop) {
	msg := visibilityOffMessage(loop.Namespace)
	was := conditionTruePresent(loop, VisibilityOffCondition)
	setCondition(loop, VisibilityOffCondition, metav1.ConditionTrue, ReasonNamespaceNotAnnotated, msg)
	if !was && r.Recorder != nil {
		r.Recorder.Eventf(loop, corev1.EventTypeWarning, visibilityOffEventReason, "%s", msg)
	}
}

// clearVisibilityOff clears the condition once the gap is gone (the
// annotation is set, or the cluster's visibility is not "none").
func (r *LoopReconciler) clearVisibilityOff(loop *coxv1alpha1.Loop) {
	if conditionTruePresent(loop, VisibilityOffCondition) {
		setCondition(loop, VisibilityOffCondition, metav1.ConditionFalse, ReasonVisibilityOn,
			visibilityOnMessage(loop.Namespace))
	}
}

// visibilityOffMessage names the gap and the fix command. It says only what
// the read shows (I76): the cluster's visibility value and the absent
// annotation — no claim about what the Loop would have recorded.
func visibilityOffMessage(ns string) string {
	return fmt.Sprintf("KubeArmor visibility is off for this Loop's namespace %s: the cluster's KubeArmor visibility is %q and the namespace has no %s annotation, so learn mode records little or nothing for this Loop. Annotate the namespace to turn visibility on: kubectl annotate namespace %s kubearmor-visibility=process,file,network --overwrite",
		ns, kubearmorVisibilityOff, kubearmorVisibilityAnnotation, ns)
}

// visibilityOnMessage is the cleared-condition message.
func visibilityOnMessage(ns string) string {
	return fmt.Sprintf("KubeArmor visibility is on for this Loop's namespace %s (the namespace carries the %s annotation, or the cluster's visibility is not %q)",
		ns, kubearmorVisibilityAnnotation, kubearmorVisibilityOff)
}
