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

// Package policy holds the pure, engine-agnostic translation from a Loop's
// effective AgentPolicy allows into the engine's policy spec (C6a, ADR-0007
// Q2/Q3/D29). The translation is a total function of its input — no I/O, no
// engine import, no time — so it can be swapped for another engine (C6b emits
// the resulting spec into KubeArmor behind an interface) without touching this
// logic.
package policy

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/papawattu/coxswain/api/v1alpha1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
)

// Allow-type constants. The engine (C6b) maps these onto its own rule types.
const (
	// AllowExec is an exec rule: a command the agent may run.
	AllowExec = "exec"
	// AllowNetwork is a network rule: a host:port the agent may reach.
	AllowNetwork = "network"
	// AllowFile is a file rule: a path the agent may access.
	AllowFile = "file"
)

// Container names in the sandbox pod (D29 scopes the policy per container).
const (
	// ContainerAgent is the agent container (the untrusted agent).
	ContainerAgent = "agent"
	// ContainerProxy is the model proxy sidecar (trusted; holds the model key).
	ContainerProxy = "proxy"
)

// Deny is the default posture for anything not in a container's Allows
// (ADR-0007 Q2: default-deny; rules are only ever allows).
const Deny = "deny"

// The platform-minimum endpoints. These are always present and are not part of
// the user's AgentPolicy (Q6: the model proxy's own egress is platform
// infrastructure, allowed by the operator).
const (
	// DNSAllow is the platform-minimum DNS allow for a sandbox container:
	// udp+tcp DNS so the container can resolve the proxy Service FQDNs via
	// the per-Loop DNS forwarder (I284 part 2 / D146 (a) — the forwarder
	// records every query and answers only the names of its list; the agent's direct kube-dns path is
	// fenced off by the netpol). (D33: the proxy is a separate pod, not a
	// sidecar — the agent reaches it via <loop>-proxy.<ns>.svc, which
	// requires DNS resolution.)
	// C6b's Translate adds it to the agent container, and I42f's proxy
	// KubeArmorPolicy emitters add it to both proxy policies (the same
	// constant, so the three cannot drift).
	DNSAllow = "dns/udp+tcp"
	// dnsAllow is the platform-minimum DNS allow for the agent: udp+tcp DNS
	// so the agent can resolve the proxy Service FQDN via the per-Loop DNS
	// forwarder (I284 part 2 / D146 (a)).
	// (D33: the proxy is a separate pod, not a sidecar — the agent reaches
	// it via <loop>-proxy.<ns>.svc, which requires DNS resolution.)
	dnsAllow = DNSAllow
	// modelEndpoint is the proxy's always-allowed network target: the model
	// endpoint (platform infrastructure, not the user's AgentPolicy).
	modelEndpoint = "model-endpoint"
	// InitBinaryPath is the operator-image binary the sandbox pod's
	// SHELL-FREE init containers exec (D154, mechanism (a)): the phase-init
	// and memory-copy-in inits run ONE exec of this binary (no /bin/sh -c),
	// so a shell-free exec allowlist under Block enforcement does not wedge
	// the sandbox. The operator adds it to the agent container's exec
	// allows in Translate when the user's exec list is non-empty (the KAP
	// process rule is pod-wide: it covers the inits' execs too, and a
	// shell-free Block allowlist must name the init binary or the inits are
	// blocked). It is platform infrastructure, not part of the user's
	// AgentPolicy (same as the proxy FQDNs and DNSAllow: not in
	// EffectiveHash).
	InitBinaryPath = "/usr/local/bin/coxswain-init"
)

// Allow is a single allow rule in the engine policy.
type Allow struct {
	// Type is the rule type: AllowExec, AllowNetwork, or AllowFile.
	Type string `json:"type"`
	// Match is the command, host:port, or path the rule allows.
	Match string `json:"match"`
}

// ContainerPolicy is the engine policy for one container in the sandbox pod.
type ContainerPolicy struct {
	// Container is the container name (ContainerAgent or ContainerProxy).
	Container string `json:"container"`
	// Default is the posture for anything not in Allows. Always Deny.
	Default string `json:"default"`
	// Allows is the additive set of allows for this container.
	Allows []Allow `json:"allows"`
}

// EnginePolicy is the per-container, default-deny policy the operator sends to
// the engine (C6b renders it into a KubeArmorPolicy).
type EnginePolicy struct {
	// Containers is the per-container policy for the sandbox pod.
	Containers []ContainerPolicy `json:"containers"`
	// AuditOnly renders the pod-level agent policy with spec.action Audit
	// (P6b learn mode). False = Block (default-deny); never defaulted true.
	AuditOnly bool `json:"auditOnly,omitempty"`
}

// EffectivePolicy is a Loop's effective allows: the union of the allows across
// every AgentPolicy the Loop references (spec.policyRefs[]). It is the input to
// Translate. An empty EffectivePolicy means the Loop references no policy — the
// default-deny platform minimum.
type EffectivePolicy struct {
	// Exec is the commands the agent may run (the union across policies).
	Exec []string
	// Network is the host:port endpoints the agent may reach (the union across
	// policies).
	Network []string
	// Files is the paths the agent may access (the union across policies).
	Files []string
	// Tools is the credentialed tools the agent may use through operator-owned
	// tool proxies (D41, ADR-0008; the union across policies, same semantics
	// as the other allows). The enforcer emits one KubeArmorPolicy per tool
	// and adds the tool proxy Service FQDNs to the agent's DNS allowlist.
	Tools []v1alpha1.ToolSpec
	// AuditOnly is P6b learn mode (D108): true only when the Loop references at
	// least one policy and EVERY referenced policy is auditOnly
	// (CombineAuditOnly). The agent's KubeArmorPolicy then renders with
	// spec.action Audit (record, never block).
	AuditOnly bool
	// AuditOnlyIgnored names the auditOnly policies whose flag had no effect
	// because an enforcing policy is also referenced (D108).
	AuditOnlyIgnored []string
	// EgressProxyHosts is the egress proxy's whole allowlist: Network plus the
	// repo hosts the proxy also serves (the workspace clone, the verify
	// clone-base and the deliver push of an external repo). The controller sets
	// it when the egress proxy exists. The enforcer builds the egress proxy's
	// KubeArmorPolicy from it, so KubeArmor allows the DNS lookups the proxy
	// makes. Empty means Network. It is not part of EffectiveHash: it is
	// derived from the Loop spec, not from the user's policies.
	EgressProxyHosts []string
}

// Translate turns a Loop's effective allows into the engine policy (C6a). It is
// pure and total: the agent container gets the proxy Service FQDN + DNS
// (D33: the proxy is a separate pod, reached via its Service) plus the
// effective allows; the proxy container gets only the model endpoint; both
// default to deny. With no effective allows, the agent gets only the proxy
// FQDN + DNS and the proxy only the model endpoint — the platform minimum.
//
// proxyFQDN is the per-Loop proxy Service FQDN (<loop>-proxy.<ns>.svc) and
// egressProxyFQDN is the per-Loop egress proxy Service FQDN
// (<loop>-egress-proxy.<ns>.svc); both are platform infrastructure, not part
// of the user's AgentPolicy. egressProxyFQDN is added to the agent's DNS
// allowlist only when it is non-empty (i.e. the effective policy has network
// allows, so the egress proxy exists and the agent's *_PROXY env points at it
// — I42d); with no allows the agent has no external egress and the name must
// not appear in the allowlist.
func Translate(p EffectivePolicy, proxyFQDN, egressProxyFQDN string) EnginePolicy {
	agentAllows := make([]Allow, 0, 3+len(p.Exec)+len(p.Network)+len(p.Files))
	// D33: the agent reaches the proxy via its Service FQDN (not localhost).
	agentAllows = append(agentAllows, Allow{Type: AllowNetwork, Match: proxyFQDN})
	if egressProxyFQDN != "" {
		agentAllows = append(agentAllows, Allow{Type: AllowNetwork, Match: egressProxyFQDN})
	}
	// DNS resolution: allow udp+tcp DNS so the FQDN can be resolved.
	agentAllows = append(agentAllows, Allow{Type: AllowNetwork, Match: dnsAllow})
	for _, c := range p.Exec {
		agentAllows = append(agentAllows, Allow{Type: AllowExec, Match: c})
	}
	// D154 (a): the shell-free init containers' exec. The KAP process rule is
	// pod-wide (KubeArmor v1.7.5 has no per-container scoping): when the
	// user's exec list is non-empty, the Block allowlist must ALSO allow the
	// operator-image init binary, or the phase-init / memory-copy-in inits
	// are blocked and the sandbox wedges. Added only when the exec list is
	// non-empty (an empty list emits no process rule at all, so nothing is
	// blocked and the entry must not be added — adding it would turn a no-
	// policy pod into an all-block pod with one allowed exec). Platform
	// infrastructure, not part of EffectiveHash.
	if len(p.Exec) > 0 {
		agentAllows = append(agentAllows, Allow{Type: AllowExec, Match: InitBinaryPath})
	}
	for _, h := range p.Network {
		agentAllows = append(agentAllows, Allow{Type: AllowNetwork, Match: h})
	}
	for _, f := range p.Files {
		agentAllows = append(agentAllows, Allow{Type: AllowFile, Match: f})
	}

	proxyAllows := []Allow{{Type: AllowNetwork, Match: modelEndpoint}}

	return EnginePolicy{
		AuditOnly: p.AuditOnly,
		Containers: []ContainerPolicy{
			{Container: ContainerAgent, Default: Deny, Allows: agentAllows},
			{Container: ContainerProxy, Default: Deny, Allows: proxyAllows},
		},
	}
}

// EffectiveHash returns the canonical SHA-256 hex of an EffectivePolicy: the
// union of its allows, sorted and serialized with a stable form. Two policies
// with the same effective allows (regardless of how they were unioned or in
// what order) hash identically, so the decision audit can record "what the
// agent was allowed to do" without storing the allows themselves (D32). The
// platform-minimum endpoints (the proxy Service FQDN for the agent, the
// model endpoint for the proxy) are NOT part of the hash — they are always
// present and not the user's policy; the hash is over the user's effective
// allows only.
// EffectiveHash computes a canonical hash of the effective policy.
// R15 P3: the old form (strings.Join with ",") collided on entries containing
// a comma (["a,b"] and ["a","b"] both produced "a,b"). The fix hashes a
// canonical JSON encoding of the sorted struct, which is unambiguous.
func EffectiveHash(p EffectivePolicy) string {
	canonical := struct {
		Exec    []string `json:"exec"`
		Network []string `json:"network"`
		Files   []string `json:"files"`
	}{
		Exec:    append([]string{}, p.Exec...),
		Network: append([]string{}, p.Network...),
		Files:   append([]string{}, p.Files...),
	}
	slices.Sort(canonical.Exec)
	slices.Sort(canonical.Network)
	slices.Sort(canonical.Files)
	data, err := json.Marshal(canonical)
	if err != nil {
		// The struct is a known type; marshaling should never fail.
		// If it does, return a fixed hash so the policy is never silently
		// treated as changed.
		return "unhashable"
	}
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum)
}

// ComponentLabelKey and the Component*Label values are the values of the
// app.kubernetes.io/component label on the operator-owned component pods
// (the agent sandbox, the model proxy and the egress proxy). The operator's manager scopes its
// Pod/Service cache to these label values (cmd/main.go) so it does not cache
// every Pod and Service in the cluster. The cache MUST include every
// component the operator Gets through that cache: a component label absent
// here is a cache miss that turns into a spurious Create (AlreadyExists) on
// the first reconcile of a resource owned by the operator (I42b kind
// acceptance finding: the egress proxy was created outside the scoped cache,
// so the operator's cached Get missed and CreateOrUpdate fell through to
// Create every reconcile).
const (
	ComponentLabelKey   = "app.kubernetes.io/component"
	ComponentAgentLabel = "agent"
	ComponentProxyLabel = "model-proxy"
	// ComponentJudgeProxyLabel (J5b, D132): the Judge's own model proxy pod.
	// The Judge proxy MUST carry this value (not ComponentProxyLabel): it is
	// a second, separately-labeled proxy the operator Gets through the same
	// scoped cache, and a component label absent from ProxyComponentSelector
	// is a cache miss that turns into a spurious Create (AlreadyExists) on
	// the first reconcile.
	ComponentJudgeProxyLabel  = "judge-proxy"
	ComponentEgressProxyLabel = "egress-proxy"
	ComponentToolProxyLabel   = "tool-proxy"
	// ComponentDNSForwarderLabel (I284B/D146(a), part 2): the per-Loop DNS
	// forwarder pod + Service. Like the egress proxy (I42b) it is an
	// operator-owned component the operator Gets through the scoped cache, so
	// it MUST be in ProxyComponentSelector — absent, the cached Get misses and
	// every reconcile falls through to Create (AlreadyExists) + a false
	// DNSForwarderNotReady (the I42b cache-miss storm, re-found for the
	// forwarder in the I284B kind acceptance).
	ComponentDNSForwarderLabel = "dns-forwarder"
)

// DefaultClusterDomain is the default cluster service DNS domain (R16 I44
// item 2: the domain is a reconciler field defaulting to this; one source of
// truth shared by the controller and the engine). It is not the only valid
// value — a non-default-domain cluster sets the operator's --cluster-domain.
const DefaultClusterDomain = "cluster.local"

// ProxyComponentSelector is the label selector for the operator's Pod and
// Service cache. It matches the model proxy, the Judge proxy, the egress
// proxy, the tool proxies and the DNS forwarder — the operator-owned
// per-Loop components the operator Gets through the cache. It must stay in
// sync with proxyLabels, judgeProxyLabels, egressProxyLabels, toolProxyLabels
// and dnsForwarderLabels (internal/controller);
// TestProxyComponentSelectorMatchesBothProxies pins all five label sets.
//
// NOTE (I45): the agent component is deliberately EXCLUDED from this
// selector — the manager's pod cache must stay proxies-only. The I45
// ValidatingAdmissionPolicy matches all four component values
// (agent, model-proxy, egress-proxy, tool-proxy) for its own label-based
// denial, but that is a separate concern from the operator's cache scoping.
func ProxyComponentSelector() labels.Selector {
	r, _ := labels.NewRequirement(ComponentLabelKey, selection.In,
		[]string{ComponentProxyLabel, ComponentJudgeProxyLabel, ComponentEgressProxyLabel, ComponentToolProxyLabel, ComponentDNSForwarderLabel})
	return labels.NewSelector().Add(*r)
}

// CombineAuditOnly is D108 (P6b learn mode): a Loop is audit-only only when it
// references at least one policy and EVERY referenced policy is auditOnly. When
// an enforcing policy is also referenced, the auditOnly flags have no effect;
// ignored returns the names of the auditOnly policies that were ignored, in
// order. names is parallel to auditOnly (the Loop's spec.policyRefs order).
func CombineAuditOnly(names []string, auditOnly []bool) (bool, []string) {
	if len(auditOnly) == 0 {
		return false, nil
	}
	all := true
	var flagged []string
	for i, a := range auditOnly {
		if a {
			flagged = append(flagged, names[i])
		} else {
			all = false
		}
	}
	if all {
		return true, nil
	}
	return false, flagged
}

// NeedsEgress reports whether the Loop needs its egress proxy: it has network
// allows, or it is in learn mode (D110: the proxy still blocks non-allowed
// hosts and records them, which is where `cox policy suggest` learns network).
func (p EffectivePolicy) NeedsEgress() bool {
	return len(p.Network) > 0 || p.AuditOnly
}
