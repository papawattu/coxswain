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