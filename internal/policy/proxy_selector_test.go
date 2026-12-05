// Copyright 2026 papawattu.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use the file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package policy

// The operator's manager scopes its Pod/Service cache to ProxyComponentSelector
// so it does not cache every Pod and Service in the cluster. If a component
// the operator Gets through that cache is not in the selector, the cached Get
// misses and a CreateOrUpdate falls through to Create (AlreadyExists) on every
// reconcile of that resource (I42b kind acceptance: the egress proxy was
// created outside the scoped cache and the operator could never see it).
// This test pins the selector against the two label sets the operator owns,
// so adding a new operator-owned component without widening the selector is a
// compile/test failure.

import (
	"testing"

	"k8s.io/apimachinery/pkg/labels"
)

// modelProxyLabels mirrors internal/controller.proxyLabels (the model proxy
// pod/Service label set, D33).
func modelProxyLabels(loopName string) map[string]string {
	return map[string]string{
		ComponentLabelKey:       ComponentProxyLabel,
		"coxswain.io/proxy-for": loopName,
	}
}

// judgeProxyLabelsMirror mirrors internal/controller.judgeProxyLabels (the
// Judge proxy pod/Service label set, J5b/D132). It is DISJOINT from the
// model proxy: the Judge proxy carries component=judge-proxy and its own
// -for label, so the Loop's own proxy Service (which selects proxyLabels)
// never routes agent calls to the Judge's endpoint.
func judgeProxyLabelsMirror(loopName string) map[string]string {
	return map[string]string{
		ComponentLabelKey:             ComponentJudgeProxyLabel,
		"coxswain.io/judge-proxy-for": loopName,
	}
}

// egressProxyLabelsMirror mirrors internal/controller.egressProxyLabels (the
// egress proxy pod/Service label set, I42b). It is DISJOINT from the model
// proxy and the agent (no coxswain.io/loop) — see the I42b review P1.
func egressProxyLabelsMirror(loopName string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "coxswain-egress-proxy",
		"app.kubernetes.io/instance":   loopName,
		ComponentLabelKey:              ComponentEgressProxyLabel,
		"app.kubernetes.io/part-of":    "coxswain",
		"coxswain.io/egress-proxy-for": loopName,
	}
}

// toolProxyLabelsMirror mirrors internal/controller.toolProxyLabels (the tool
// proxy pod/Service label set, D41c, ADR-0008). It is DISJOINT from the model
// proxy, the egress proxy and the agent (no coxswain.io/loop).
func toolProxyLabelsMirror(loopName, toolName string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":     "coxswain-tool-proxy",
		"app.kubernetes.io/instance": loopName,
		ComponentLabelKey:            ComponentToolProxyLabel,
		"app.kubernetes.io/part-of":  "coxswain",
		"coxswain.io/tool-proxy-for": loopName,
		"coxswain.io/tool":           toolName,
	}
}

// dnsForwarderLabelsMirror mirrors internal/controller.dnsForwarderLabels
// (the per-Loop DNS forwarder pod/Service label set, I284B/D146(a) part 2).
// It is DISJOINT from the agent, the model proxy and the egress proxy (no
// coxswain.io/loop, no agent component) — the forwarder is operator
// infrastructure the operator Gets through the same scoped cache.
func dnsForwarderLabelsMirror(loopName string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":        "coxswain-dns-forwarder",
		ComponentLabelKey:               ComponentDNSForwarderLabel,
		"coxswain.io/dns-forwarder-for": loopName,
	}
}

// TestProxyComponentSelectorMatchesBothProxies asserts the selector matches
// all five operator-owned component label sets (model proxy, Judge proxy,
// egress proxy, tool proxy, DNS forwarder — the I44 pin, widened for D41c,
// J5b and I284B so a new operator-owned component without a selector entry is
// a test failure: the spurious AlreadyExists create loop the I42b kind
// acceptance found, re-found for the forwarder in the I284B kind acceptance).
func TestProxyComponentSelectorMatchesBothProxies(t *testing.T) {
	sel := ProxyComponentSelector()

	for name, lset := range map[string]map[string]string{
		"model-proxy":   modelProxyLabels("some-loop"),
		"judge-proxy":   judgeProxyLabelsMirror("some-loop"),
		"egress-proxy":  egressProxyLabelsMirror("some-loop"),
		"tool-proxy":    toolProxyLabelsMirror("some-loop", "gh"),
		"dns-forwarder": dnsForwarderLabelsMirror("some-loop"),
	} {
		if !sel.Matches(labelsSet(lset)) {
			t.Errorf("ProxyComponentSelector does not match %s label set %v", name, lset)
		}
	}
}

// TestProxyComponentSelectorExcludesOthers asserts the selector does NOT
// match the agent (or any unrelated component), so the cache stays scoped.
func TestProxyComponentSelectorExcludesOthers(t *testing.T) {
	sel := ProxyComponentSelector()

	for name, lset := range map[string]map[string]string{
		"agent": {ComponentLabelKey: "agent", "coxswain.io/loop": "some-loop"},
		"none":  {"other": "label"},
	} {
		if sel.Matches(labelsSet(lset)) {
			t.Errorf("ProxyComponentSelector must not match %s label set %v", name, lset)
		}
	}
}

// labelsSet adapts a map to the labels.Set type the selector's Matches
// method takes.
func labelsSet(m map[string]string) labels.Set { return m }
