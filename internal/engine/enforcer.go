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

// Package engine is the seam between Coxswain and the eBPF enforcement engine
// (ADR-0007 Q3). The operator is engine-agnostic: it emits a policy and reads
// enforcement evidence through this interface, so the KubeArmor implementation
// (the default) is swappable. The operator never imports the engine's types
// directly; the KubeArmorPolicy is represented here by a minimal typed struct
// (KubeArmorPolicy) so the emitter is a pure, testable function without a
// dependency on the KubeArmor Go module.
package engine

import (
	"context"
	"time"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/policy"
	corev1 "k8s.io/api/core/v1"
)

// Enforcer is the engine-agnostic seam the operator uses to apply a policy and
// read enforcement evidence. The KubeArmor implementation (the default)
// translates Coxswain's EnginePolicy into a KubeArmorPolicy and reports whether
// the engine is actually enforcing it (D30). A fake implementation is used in
// envtest to drive the fail-closed gate without a real engine.
type Enforcer interface {
	// Apply emits the effective engine policy for the Loop (idempotent). It is
	// called whenever the Loop's effective policy changes. It must not block on
	// the engine; a failure to apply surfaces as the caller's reconcile error.
	Apply(ctx context.Context, loop *coxv1alpha1.Loop, ep policy.EffectivePolicy) error

	// Enforcing reports (D30) whether the engine is ACTUALLY enforcing the
	// Loop's policy on the node the sandbox lands on. It returns a boolean and,
	// when false, a reason (EngineUnavailable | NodeNotEnforcing | PolicyRejected
	// | AuditOnly). The operator uses this to fail closed: a sandbox only runs
	// (OperatingMode Running) when Enforcing is true; otherwise it is held
	// Suspended with PolicyEnforced=False and requeued (never fails the Loop).
	Enforcing(ctx context.Context, loop *coxv1alpha1.Loop) (bool, string)

	// KaptSpecHash returns the canonical hash of the rendered KubeArmorPolicy
	// spec for the given Loop and effective policy (A1, D52 fact 3). The
	// controller records it in loop.Status.Policy.KaptSpecHash when it applies
	// the policy; the static enforcement check recomputes it from the live
	// policy and compares.
	KaptSpecHash(loop *coxv1alpha1.Loop, ep policy.EffectivePolicy) string

	// BPFNodeAffinity returns the required node affinity for the sandbox pod
	// (A1, D52). The sandbox is constrained to BPF-LSM nodes so the evidence
	// exists wherever the pod lands. Returns nil when the enforcer is running
	// with the --allow-unenforced escape hatch (a kind cluster without
	// KubeArmor labels must not have its sandboxes wedged Pending).
	BPFNodeAffinity() *corev1.Affinity
}

// EngineEnforcementReasons are the D30 reasons for PolicyEnforced=False.
const (
	ReasonEngineUnavailable   = "EngineUnavailable"
	ReasonNodeNotEnforcing    = "NodeNotEnforcing"
	ReasonPolicyRejected      = "PolicyRejected"
	ReasonAuditOnly           = "AuditOnly"
	ReasonEnforcementDisabled = "EnforcementDisabled" // P1 merge: --allow-unenforced escape hatch (off by default)
	// ReasonEnforcementUnverified (I46): the operator has no Enforcer (no engine
	// probe) and cannot observe whether the engine is enforcing. The Loop runs
	// because --allow-unenforced is set; the condition says so, and names the
	// flag as the reason it runs. Distinct from EnforcementDisabled (an
	// Enforcer that reports not-enforcing) so the condition describes the
	// cluster, not the flag.
	ReasonEnforcementUnverified = "EnforcementUnverified"
	// ReasonKaptTampered (fix/watch-kubearmorpolicy, owner D55 2026-10-12): the
	// live KubeArmorPolicy spec's hash does not match the recorded
	// KaptSpecHash for a Loop-owned policy — i.e. the spec was changed after
	// the operator applied it (a tamper). Distinct from
	// EnforcementUnverified so the PolicyEnforced condition NAMES the tamper
	// (which fact failed) rather than a generic "unverified." The D30 gate
	// holds the sandbox Suspended (fail-closed); the operator does NOT
	// silently repair the tamper on the detecting pass (the read is ordered
	// before the write — the Kapt spec-hash gate is the one gate that must be
	// order-independent, like C6b/D41c).
	ReasonKaptTampered = "KaptTampered"
	// ReasonKubeArmorRestarted (T-212): KubeArmor on the node of the sandbox
	// started after the agent container that runs there, so the agent ran for a
	// time without its exec, files and DNS lists.
	ReasonKubeArmorRestarted = "KubeArmorRestarted"
	// T-216 posture reasons. KubeArmor only ENFORCES a whitelist when the
	// namespace's posture says "block"; with "audit" the lists are logged only.
	// The operator reads the posture (namespace annotations + the kubearmor-config
	// ConfigMap) on every pass of an enforcing Loop and holds the Loop when a
	// list the policy carries would not be enforced.
	//
	// ReasonNamespaceNotTracked: the Loop's namespace is in the agent's
	// untrackedNs list, so KubeArmor skips enforcement there whatever the
	// posture says.
	ReasonNamespaceNotTracked = "NamespaceNotTracked"
	// ReasonPostureNotBlocking: a posture value an enforcing list needs is not
	// "block" — the namespace annotation when it is set, else the cluster
	// ConfigMap value (T-230: KubeArmor reads each posture on its own,
	// kubeUpdate.go validateDefaultPosture).
	ReasonPostureNotBlocking = "PostureNotBlocking"
	// ReasonPostureUnknown: the operator could not read the posture (the
	// ConfigMap is absent, the read is forbidden, a read fails before the
	// sandbox's first start, or a read keeps failing past the grace minute).
	// The message names the failure.
	ReasonPostureUnknown = "PostureUnknown"
)

// PostureReporter is an OPTIONAL interface a KubeArmorEnforcer may implement so
// the controller can report posture-read failures (one Warning Event per
// episode, T-216) and build the condition message for the posture reasons. The
// Enforcer interface itself is unchanged; the controller type-asserts for this
// interface after Enforcing().
type PostureReporter interface {
	// PostureEpisode returns the state of the Loop's posture handling. Failing
	// is true while the posture read is failing (an episode is open): Seq counts
	// episodes (one PostureReadFailed Event per Seq, not one per retry), Started
	// is when the episode began, and LastGood is the time of the last successful
	// posture read. Message is the condition/Event message for the reason
	// Enforcing() reported (it is set even when Failing is false, for a
	// definitive PostureUnknown).
	PostureEpisode(loop *coxv1alpha1.Loop) PostureEpisodeState
}

// PostureEpisodeState is the state of a Loop's posture handling (see
// PostureReporter).
type PostureEpisodeState struct {
	Failing  bool
	Seq      int64
	Started  time.Time
	LastGood time.Time
	// LastPosture is the last confirmed posture ("file=block network=block"),
	// named in the PostureReadFailed Event.
	LastPosture string
	// FailedRead names the read that failed ("the ConfigMap get", "the namespace
	// get", or both) and Err its error, for the PostureReadFailed Event.
	FailedRead string
	Err        string
	// Message is the condition/Event message for the posture reason Enforcing()
	// reported (PostureNotBlocking, PostureUnknown, NamespaceNotTracked). It is
	// SET when the sandbox is held and EMPTY when the posture is tolerated
	// (within the grace minute) or no posture is needed.
	Message string
}
