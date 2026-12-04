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
// Q2/Q3/D29).
package policy

import (
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// TestTranslateDefaultDenyPlatformMinimum covers the no-policy case: the agent
// allows only localhost (the proxy) and the proxy only the model endpoint; both
// default to deny. This is the ADR-0007 Q2 guarantee — with no policy the agent
// can do only the platform minimum.
func TestTranslateDefaultDenyPlatformMinimum(t *testing.T) {
	got := Translate(EffectivePolicy{}, "l1-proxy.ns.svc", "")
	want := EnginePolicy{
		Containers: []ContainerPolicy{
			{
				Container: ContainerAgent,
				Default:   Deny,
				Allows:    []Allow{{Type: AllowNetwork, Match: "l1-proxy.ns.svc"}, {Type: AllowNetwork, Match: dnsAllow}},
			},
			{
				Container: ContainerProxy,
				Default:   Deny,
				Allows:    []Allow{{Type: AllowNetwork, Match: modelEndpoint}},
			},
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Translate(empty) mismatch (-want +got):\n%s", diff)
	}
}

// TestTranslateAgentAllowsCoverThePolicyAsserts covers the case with exec,
// network, and file allows: the agent container carries all of them plus
// localhost, each exactly once. The proxy container carries only the model
// endpoint — it never gets the user's allows (D29).
func TestTranslateAgentAllowsCoverThePolicy(t *testing.T) {
	got := Translate(EffectivePolicy{
		Exec:    []string{"/usr/bin/git", "/usr/bin/go"},
		Network: []string{"proxy.golang.org:443", "sum.golang.org:443"},
		Files:   []string{"/workspace"},
	}, "l1-proxy.ns.svc", "")

	var agent, proxy *ContainerPolicy
	for i := range got.Containers {
		switch got.Containers[i].Container {
		case ContainerAgent:
			agent = &got.Containers[i]
		case ContainerProxy:
			proxy = &got.Containers[i]
		}
	}
	if agent == nil || proxy == nil {
		t.Fatalf("the engine policy must have both the agent and proxy containers (got %+v)", got.Containers)
	}

	if agent.Default != Deny {
		t.Errorf("the agent container must default to deny (got %q)", agent.Default)
	}
	// Every user allow must be present exactly once. The operator adds the
	// init binary's exec (D154 (a): the shell-free phase-init / memory-copy-in
	// inits exec coxswain-init, and the KAP is pod-wide).
	expectAgent := map[string]int{
		AllowNetwork + ":l1-proxy.ns.svc":      1,
		AllowNetwork + ":" + dnsAllow:          1,
		AllowNetwork + ":proxy.golang.org:443": 1,
		AllowNetwork + ":sum.golang.org:443":   1,
		AllowExec + ":/usr/bin/git":            1,
		AllowExec + ":/usr/bin/go":             1,
		AllowExec + ":" + InitBinaryPath:       1,
		AllowFile + ":/workspace":              1,
	}
	count := map[string]int{}
	for _, a := range agent.Allows {
		count[a.Type+":"+a.Match]++
	}
	for k, want := range expectAgent {
		if count[k] != want {
			t.Errorf("agent allows: %q got count %d, want %d (full: %+v)", k, count[k], want, agent.Allows)
		}
	}
	// No unexpected allows.
	if len(count) != len(expectAgent) {
		t.Errorf("agent has %d allows, want %d (got %+v)", len(count), len(expectAgent), agent.Allows)
	}

	// The proxy gets ONLY the model endpoint — never the user's allows (D29).
	if proxy.Default != Deny {
		t.Errorf("the proxy container must default to deny (got %q)", proxy.Default)
	}
	if len(proxy.Allows) != 1 || proxy.Allows[0].Type != AllowNetwork || proxy.Allows[0].Match != modelEndpoint {
		t.Errorf("the proxy must allow only the model endpoint (got %+v)", proxy.Allows)
	}
}

// TestEffectiveHashNoCommaCollision verifies that the hash is unambiguous for
// entries containing commas (R15 P3: ["a,b"] and ["a","b"] must NOT collide).
func TestEffectiveHashNoCommaCollision(t *testing.T) {
	p1 := EffectivePolicy{Exec: []string{"a,b"}}
	p2 := EffectivePolicy{Exec: []string{"a", "b"}}
	h1 := EffectiveHash(p1)
	h2 := EffectiveHash(p2)
	if h1 == h2 {
		t.Errorf("EffectiveHash collision: %q and %q both hash to %s",
			[]string{"a,b"}, []string{"a", "b"}, h1)
	}
	// Sanity: identical policies produce identical hashes.
	p3 := EffectivePolicy{Exec: []string{"a", "b"}}
	if EffectiveHash(p3) != h2 {
		t.Errorf("EffectiveHash not deterministic: %q and %q hash differently",
			[]string{"a", "b"}, []string{"b", "a"})
	}
}

// TestTranslateEgressProxyFQDNInAgentDNSAllowlist (I42d): when the effective
// policy has network allows (so the egress proxy exists and the agent's
// *_PROXY env points at it), the agent's DNS allowlist must include the
// egress proxy Service FQDN — otherwise KubeArmor's matchDNSQueries allowlist
// blocks the agent from resolving <loop>-egress-proxy.<ns>.svc and every
// proxied request fails. With no network allows the egress proxy does not
// exist and the FQDN must not appear in the allowlist.
func TestTranslateEgressProxyFQDNInAgentDNSAllowlist(t *testing.T) {
	agentAllows := func(ep EnginePolicy) map[string]int {
		for _, c := range ep.Containers {
			if c.Container == ContainerAgent {
				m := map[string]int{}
				for _, a := range c.Allows {
					m[a.Match]++
				}
				return m
			}
		}
		t.Fatalf("no agent container in %+v", ep)
		return nil
	}

	// With network allows: the egress proxy FQDN is present (exactly once).
	withAllows := Translate(EffectivePolicy{Network: []string{"proxy.golang.org:443"}}, "l1-proxy.ns.svc", "l1-egress-proxy.ns.svc")
	if n := agentAllows(withAllows)["l1-egress-proxy.ns.svc"]; n != 1 {
		t.Errorf("with network allows the egress proxy FQDN must appear exactly once in the agent allows, got %d (full: %+v)", n, withAllows.Containers)
	}
	// The model proxy FQDN is still present too (D33).
	if n := agentAllows(withAllows)["l1-proxy.ns.svc"]; n != 1 {
		t.Errorf("the model proxy FQDN must still appear once with network allows, got %d", n)
	}

	// No network allows: no egress proxy, so its FQDN must NOT be in the
	// allowlist (an empty egressProxyFQDN arg is the caller's signal).
	noAllows := Translate(EffectivePolicy{}, "l1-proxy.ns.svc", "")
	if n := agentAllows(noAllows)["l1-egress-proxy.ns.svc"]; n != 0 {
		t.Errorf("with no network allows the egress proxy FQDN must not appear in the agent allows, got %d", n)
	}
}

// P6b/D108: learn mode only when every ref is auditOnly; a mixed Loop
// enforces and names the ignored auditOnly policies.
func TestCombineAuditOnly(t *testing.T) {
	cases := []struct {
		name        string
		names       []string
		audit       []bool
		wantAudit   bool
		wantIgnored []string
	}{
		{"no refs: not audit", nil, nil, false, nil},
		{"one enforcing", []string{"a"}, []bool{false}, false, nil},
		{"one auditOnly: audit", []string{"a"}, []bool{true}, true, nil},
		{"all auditOnly: audit", []string{"a", "b"}, []bool{true, true}, true, nil},
		{"mixed: enforce, b ignored", []string{"a", "b"}, []bool{false, true}, false, []string{"b"}},
		{"mixed, order kept", []string{"x", "y", "z"}, []bool{true, false, true}, false, []string{"x", "z"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, ig := CombineAuditOnly(tc.names, tc.audit)
			if a != tc.wantAudit || !slices.Equal(ig, tc.wantIgnored) {
				t.Fatalf("got (%v, %v), want (%v, %v)", a, ig, tc.wantAudit, tc.wantIgnored)
			}
		})
	}
}

// P6b: Translate carries AuditOnly to the engine policy; unset stays false.
func TestTranslateCarriesAuditOnly(t *testing.T) {
	if Translate(EffectivePolicy{AuditOnly: true}, "p.ns.svc", "").AuditOnly != true {
		t.Fatal("AuditOnly must reach the EnginePolicy")
	}
	if Translate(EffectivePolicy{}, "p.ns.svc", "").AuditOnly {
		t.Fatal("AuditOnly must never default to true")
	}
}

// D110: learn mode needs the egress proxy even with no network allows.
func TestNeedsEgress(t *testing.T) {
	if (EffectivePolicy{}).NeedsEgress() {
		t.Fatal("no allows, enforcing: no egress proxy")
	}
	if !(EffectivePolicy{Network: []string{"a.example:443"}}).NeedsEgress() {
		t.Fatal("network allows need the egress proxy")
	}
	if !(EffectivePolicy{AuditOnly: true}).NeedsEgress() {
		t.Fatal("learn mode needs the egress proxy (D110)")
	}
}
