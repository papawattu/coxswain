package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/policy"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// ErrForeignKapt is the sentinel createOrUpdateKapt returns when a
// KubeArmorPolicy of the desired name exists and is NOT controlled by the
// Loop (I42f review P2, round 1: the same never-take-over rule as I42c's
// errForeignNetpol, applied to the three KubeArmorPolicy names — the agent's
// and the two proxies'). The foreign object is left untouched; the controller
// maps the sentinel to a KubeArmorPolicyConflict condition and holds the
// sandbox Suspended.
var ErrForeignKapt = fmt.Errorf("KubeArmorPolicy is controlled by another controller (foreign)")

// ErrNoProxyFQDNs is returned by Apply when the enforcer's proxy FQDN
// functions were not wired at construction (R16 I44 item 1: the enforcer must
// not build them from a `-proxy` / `-egress-proxy` literal, so a missing wiring
// is a configuration error, not a silent fallback).
var ErrNoProxyFQDNs = fmt.Errorf("KubeArmorEnforcer: proxy FQDN functions are not configured (wire them at construction, R16 I44 item 1)")

// KubeArmorEnforcer is the production Enforcer: it emits the KubeArmorPolicy for
// the Loop's effective policy (Apply) and reports whether the engine is
// enforcing (Enforcing). It writes the KubeArmorPolicy as an unstructured
// object (no KubeArmor Go type dependency) and owner-refs it to the Loop (P2).
type KubeArmorEnforcer struct {
	Client client.Client
	// APIReader is the direct API reader (mgr.GetAPIReader()) for the A1
	// static check's Node and agent-Pod reads. The operator's cached client
	// (mgr.GetClient()) has its Pod cache label-filtered to proxy components,
	// so KubeArmor agent pods are invisible through it. The APIReader bypasses
	// the cache and reads directly from the API server. When nil, the Enforcing
	// method falls back to Client (envtest tests use the fake client directly).
	APIReader client.Reader
	// proxyFQDN / egressProxyFQDN are the per-Loop proxy Service FQDNs the
	// agent's DNS allowlist carries (built by the controller's reconciler from
	// proxyServiceName / egressProxyServiceName + the cluster domain; R16 I44
	// item 1: the enforcer must not build them from a `-proxy` / `-egress-proxy`
	// literal, and R16 I44 item 2: it must not hard-code the cluster domain).
	// They are REQUIRED: Apply returns an error when either is nil. Wired ONCE
	// at construction (cmd/main.go and the envtest suites), never per reconcile.
	ProxyFQDN       func(loopName, ns string) string
	EgressProxyFQDN func(loopName, ns string) string
	// ToolProxyFQDN is the per-Loop tool proxy Service FQDN (D41d, ADR-0008):
	// built by the controller from toolProxyServiceName + the cluster domain.
	// The FQDN (not FQDN:port) is what KubeArmor matchDNSQueries compares
	// against. REQUIRED: Apply returns an error when it is nil (same rule as
	// ProxyFQDN/EgressProxyFQDN).
	ToolProxyFQDN func(loopName, ns, toolName string) string
	// ClusterDomain is the cluster's service DNS domain (default
	// policy.DefaultClusterDomain when empty) used by the model-proxy policy's
	// bare-host FQDN expansion (R16 I44 item 2). Set at construction.
	ClusterDomain string
	// AllowUnenforced mirrors the manager's --allow-unenforced flag (the D30
	// dev escape hatch). When true, an ABSENT KubeArmor CRD is tolerated (the
	// no-match is a no-op): the D38 enforcing-CNI kind cluster deliberately
	// runs no KubeArmor (ADR-0007 F2) and the CNI polices the egress. When
	// false (production), a missing KubeArmor CRD is a loud error, not a
	// silent no-op — a misinstall must not silently disable the inner fence.
	AllowUnenforced bool
	// A1 (D52): the static enforcement check config (ADR-0007 amendment A1).
	// The Enforcing method reads these to evaluate the three facts (agent pod
	// on every BPF-LSM node, at least one BPF-LSM node, policy exists +
	// controlled + spec-matches + selector-matches). All are operator config
	// (the Enforcer interface stays engine-agnostic — the operator passes the
	// engine's selectors, not hard-coded ones). Defaults when empty:
	// AgentNamespace="kubearmor", AgentPodLabel="kubearmor-app=kubearmor",
	// BPFLabel="kubearmor.io/enforcer", BPFLabelValue="bpf".
	AgentNamespace string
	AgentPodLabel  string
	BPFLabel       string
	BPFLabelValue  string
	// PoolNodeSelector is the manager's --loop-node-selector (C2 + D101). When
	// set, fact 1 checks only the BPF-LSM nodes in the Loop pool. Every pod
	// coxswain puts a KubeArmorPolicy on (sandbox, model/Judge/egress/tool
	// proxies, Jobs) is pinned to the pool. KubeArmor's node probe labels
	// every BPF-LSM node, so a cluster that runs agents on the pool only
	// would otherwise hold every Loop with NodeNotEnforcing. Empty means every
	// BPF-LSM node, as before.
	PoolNodeSelector map[string]string
	// episodes is the per-Loop posture-read failure episode store (T-216). The
	// start of the grace minute lives in the operator's memory: after an
	// operator restart it begins again (PLAN §2, noted in the PR).
	episodes postureEpisodes
	// PostureNow is the enforcer's clock for the posture episode. It is
	// injectable so the envtest specs can drive the grace minute without real
	// time. When nil the enforcer uses time.Now.
	PostureNow func() time.Time
}

// Apply emits (creates or updates) the KubeArmorPolicy for the Loop's effective
// policy, owned by the Loop, PLUS (I42f, D35 part 2) the proxy policies: the
// model proxy's KubeArmorPolicy when a model endpoint is configured (the proxy
// pod is expected) and the egress proxy's KubeArmorPolicy when the effective
// policy has network allows (the egress proxy pod is expected). Each is
// owner-ref'd to the Loop (GC'd with it). The proxy policies are the inner
// fence: the process block allows only the proxy's own binary and the network
// block carries the exact egress the proxy is supposed to have, so a bug in
// the proxy's application-level enforcement is still denied.
func (e *KubeArmorEnforcer) Apply(ctx context.Context, loop *v1alpha1.Loop, p policy.EffectivePolicy) error {
	// I42d: the egress proxy FQDN goes in the agent's DNS allowlist only when
	// the effective policy has network allows — that is exactly when the egress
	// proxy exists and the agent's *_PROXY env points at it. With no allows the
	// agent has no external egress and the name stays out of the allowlist.
	// The FQDNs are wired at construction by the controller (R16 I44 item 1:
	// the enforcer must not build them from a `-proxy` / `-egress-proxy`
	// literal). They are required — a missing wiring is a configuration error.
	if e.ProxyFQDN == nil || e.EgressProxyFQDN == nil || e.ToolProxyFQDN == nil {
		return ErrNoProxyFQDNs
	}
	egressFQDN := ""
	if p.NeedsEgress() {
		egressFQDN = e.EgressProxyFQDN(loop.Name, loop.Namespace)
	}
	// D41d: the agent reaches each tool proxy via its Service FQDN; the
	// per-tool FQDNs are added to the agent's DNS allowlist so the resolver
	// (the pod-level policy's spec.action Block) does not block the queries.
	toolFQDNs := make([]string, 0, len(p.Tools))
	for _, t := range p.Tools {
		toolFQDNs = append(toolFQDNs, e.ToolProxyFQDN(loop.Name, loop.Namespace, t.Name))
	}
	obj := EmitKubeArmorPolicyWithToolFQDNs(loop.Name, loop.Namespace, policy.Translate(p, e.ProxyFQDN(loop.Name, loop.Namespace), egressFQDN), toolFQDNs)
	if err := e.createOrUpdateKapt(ctx, loop, obj); err != nil {
		return err
	}

	// I42f: the model proxy policy (created only when the model proxy is
	// expected, i.e. a model endpoint is configured). Cleaned up in the else
	// branch when the endpoint is removed (same drift rationale as the egress
	// proxy policy below).
	if loop.Spec.Agent.EndpointSecretRef != "" {
		modelObj := EmitModelProxyKubeArmorPolicy(loop.Name, loop.Namespace, loop.Spec.Agent.ModelEndpoint, e.clusterDomain())
		if err := e.createOrUpdateKapt(ctx, loop, modelObj); err != nil {
			return err
		}
	} else if err := e.cleanupModelProxyKapt(ctx, loop); err != nil {
		return err
	}

	// J5b step 3b (D132): the Judge proxy policy — the SAME hardening policy
	// as the model proxy (the jproxy pod runs the model proxy's image and
	// binary, with the Judge's own endpoint and Secret), but with the Judge
	// proxy's DISJOINT selector (judge-proxy + judge-proxy-for) and its own
	// name (coxswain-<loop>-jproxy). Created only when the Judge has an own
	// endpoint (that is when the jproxy pod is expected); cleaned up in the
	// else branch when it is not (a stale policy would keep fencing a pod
	// that no longer exists — the model proxy policy's drift rationale).
	if judgeOwnEndpoint(loop) {
		judgeObj := EmitJudgeProxyKubeArmorPolicy(loop.Name, loop.Namespace, loop.Spec.Verify.Judge.ModelEndpoint, e.clusterDomain())
		if err := e.createOrUpdateKapt(ctx, loop, judgeObj); err != nil {
			return err
		}
	} else if err := e.cleanupJudgeProxyKapt(ctx, loop); err != nil {
		return err
	}

	// I42f: the egress proxy policy (created only when the egress proxy is
	// expected). Cleaned up in the else branch when it is not (a stale policy
	// would keep fencing a pod that no longer exists — drift the reconciler
	// must own). The proxy is expected when the effective policy needs egress
	// or the controller set EgressProxyHosts (an external repo's clone, verify
	// or deliver traverses it even with no network allows). Its DNS allowlist
	// is EgressProxyHosts, the proxy's whole allowlist, so KubeArmor does not
	// block the repo host's lookup; Network when the controller set none.
	egressHosts := p.Network
	if len(p.EgressProxyHosts) > 0 {
		egressHosts = p.EgressProxyHosts
	}
	if p.NeedsEgress() || len(p.EgressProxyHosts) > 0 {
		egressObj := EmitEgressProxyKubeArmorPolicy(loop.Name, loop.Namespace, egressHosts)
		if err := e.createOrUpdateKapt(ctx, loop, egressObj); err != nil {
			return err
		}
	} else if err := e.cleanupEgressProxyKapt(ctx, loop); err != nil {
		return err
	}

	// D41d: the tool proxy policies (one per tool in the effective policy).
	// Created when the tool is in the union, cleaned up when it is not (the
	// egress proxy policy's drift rationale: a stale policy would keep fencing
	// a pod that no longer exists).
	expected := make(map[string]bool, len(p.Tools))
	for _, t := range p.Tools {
		expected[t.Name] = true
		toolObj := EmitToolProxyKubeArmorPolicy(loop.Name, loop.Namespace, t.Name, t.Upstream)
		if err := e.createOrUpdateKapt(ctx, loop, toolObj); err != nil {
			return err
		}
	}
	return e.cleanupStaleToolKapt(ctx, loop, expected)
}

// cleanupStaleToolKapt deletes the tool proxy KubeArmorPolicies for each tool
// name the enforcer previously owned that is NO LONGER in the effective union
// (D41d cleanup; the egress proxy policy's drift rationale). A FOREIGN policy
// occupying the name is left alone (I2 never-take-over).
func (e *KubeArmorEnforcer) cleanupStaleToolKapt(ctx context.Context, loop *v1alpha1.Loop, expected map[string]bool) error {
	for name := range e.listToolKaptNames(ctx, loop) {
		// The lister returns the full policy names; the tool name is the part
		// after "coxswain-<loop>-tool-" (the expected map is keyed by tool
		// name).
		toolName := strings.TrimPrefix(name, "coxswain-"+loop.Name+"-tool-")
		if expected[toolName] {
			continue
		}
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(kaptGroupVersion.WithKind(kaptKind))
		if err := e.Client.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: name}, obj); err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			if meta.IsNoMatchError(err) && e.AllowUnenforced {
				continue
			}
			return fmt.Errorf("get tool proxy KubeArmorPolicy %s: %w", name, err)
		}
		if !metav1.IsControlledBy(obj, loop) {
			// Foreign object: leave it alone (I2 never-take-over).
			continue
		}
		if err := e.Client.Delete(ctx, obj); err != nil && !errors.IsNotFound(err) {
			return fmt.Errorf("delete tool proxy KubeArmorPolicy %s: %w", name, err)
		}
	}
	return nil
}

// listToolKaptNames returns the names of the tool proxy KubeArmorPolicies the
// enforcer sees for the Loop (discovered by the tool proxy's DISJOINT label
// set on the policy's spec.selector.matchLabels — the emitter stamps them,
// mirroring the pod/Service label set). A List error (e.g. a missing scoped
// cache, the podBlindClient envtest behaviour) leaves the set empty (nothing
// cleaned up this pass) — never a reconcile error.
func (e *KubeArmorEnforcer) listToolKaptNames(ctx context.Context, loop *v1alpha1.Loop) map[string]struct{} {
	names := make(map[string]struct{})
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(kaptGroupVersion.WithKind("KubeArmorPolicyList"))
	if err := e.Client.List(ctx, list, client.InNamespace(loop.Namespace)); err != nil {
		return names
	}
	for i := range list.Items {
		item := &list.Items[i]
		sel, _, _ := unstructured.NestedMap(item.Object, KaptSpecKey, KaptSelectorKey)
		raw, _ := sel[KaptMatchLabelsKey].(map[string]any)
		if raw[policy.ComponentLabelKey] != policy.ComponentToolProxyLabel || raw["coxswain.io/tool-proxy-for"] != loop.Name {
			continue
		}
		if tool, ok := raw["coxswain.io/tool"].(string); ok && tool != "" {
			names[item.GetName()] = struct{}{}
		}
	}
	return names
}

// cleanupEgressProxyKapt deletes the egress proxy KubeArmorPolicy when the
// egress proxy is no longer expected (the network allows went away). A
// FOREIGN policy occupying the name is left alone (I2 never-take-over).
func (e *KubeArmorEnforcer) cleanupEgressProxyKapt(ctx context.Context, loop *v1alpha1.Loop) error {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(kaptGroupVersion.WithKind(kaptKind))
	err := e.Client.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: "coxswain-" + loop.Name + "-egress-proxy"}, obj)
	if errors.IsNotFound(err) {
		return nil
	}
	// KubeArmor CRD absent: tolerated only under the --allow-unenforced dev
	// escape hatch (D38). In production a missing KubeArmor CRD is a loud
	// error, not a silent no-op (reviewer P1 on b25f77e).
	if meta.IsNoMatchError(err) && e.AllowUnenforced {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get egress proxy KubeArmorPolicy: %w", err)
	}
	if !metav1.IsControlledBy(obj, loop) {
		return nil
	}
	if err := e.Client.Delete(ctx, obj); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("delete egress proxy KubeArmorPolicy: %w", err)
	}
	return nil
}

// cleanupModelProxyKapt deletes the model proxy KubeArmorPolicy when the model
// proxy is no longer expected (the model endpoint was removed). A FOREIGN
// policy occupying the name is left alone (I2 never-take-over).
func (e *KubeArmorEnforcer) cleanupModelProxyKapt(ctx context.Context, loop *v1alpha1.Loop) error {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(kaptGroupVersion.WithKind(kaptKind))
	err := e.Client.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: "coxswain-" + loop.Name + "-proxy"}, obj)
	if errors.IsNotFound(err) {
		return nil
	}
	// KubeArmor CRD absent: tolerated only under --allow-unenforced (D38);
	// a loud error in production (reviewer P1 on b25f77e).
	if meta.IsNoMatchError(err) && e.AllowUnenforced {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get model proxy KubeArmorPolicy: %w", err)
	}
	if !metav1.IsControlledBy(obj, loop) {
		return nil
	}
	if err := e.Client.Delete(ctx, obj); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("delete model proxy KubeArmorPolicy: %w", err)
	}
	return nil
}

// judgeOwnEndpoint mirrors internal/controller's judgeOwnEndpoint (J5b,
// D132): the Judge is enabled AND names its own endpoint. The enforcer's
// Apply decides the Judge proxy policy's expectation from the SAME predicate
// the controller uses for the jproxy pod and its NetworkPolicies, so the
// three paths cannot drift.
func judgeOwnEndpoint(loop *v1alpha1.Loop) bool {
	j := loop.Spec.Verify.Judge
	return j != nil && j.Enabled && j.ModelEndpoint != ""
}

// cleanupJudgeProxyKapt deletes the Judge proxy KubeArmorPolicy when the
// Judge no longer has an own endpoint (the model proxy policy's drift
// rationale). A FOREIGN policy occupying the name is left alone (I2
// never-take-over).
func (e *KubeArmorEnforcer) cleanupJudgeProxyKapt(ctx context.Context, loop *v1alpha1.Loop) error {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(kaptGroupVersion.WithKind(kaptKind))
	err := e.Client.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: "coxswain-" + loop.Name + "-jproxy"}, obj)
	if errors.IsNotFound(err) {
		return nil
	}
	// KubeArmor CRD absent: tolerated only under --allow-unenforced (D38);
	// a loud error in production (reviewer P1 on b25f77e).
	if meta.IsNoMatchError(err) && e.AllowUnenforced {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get Judge proxy KubeArmorPolicy: %w", err)
	}
	if !metav1.IsControlledBy(obj, loop) {
		return nil
	}
	if err := e.Client.Delete(ctx, obj); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("delete Judge proxy KubeArmorPolicy: %w", err)
	}
	return nil
}

// createOrUpdateKapt creates or updates a KubeArmorPolicy object (idempotent
// Apply: create when absent, update with the live resourceVersion when
// present). It owner-refs the policy to the Loop so it is GC'd with the Loop
// (P2: and a later same-name Loop does not inherit a stale policy).
//
// I42f review P2 (round 1): a FOREIGN KubeArmorPolicy of the same name is
// never overwritten (the same never-take-over rule as I42c's
// createOrUpdateNP, applied to the three KubeArmorPolicy names the Enforcer
// emits). When the live object exists and is not controlled by the Loop,
// ErrForeignKapt is returned and the object is left untouched; the controller
// maps the sentinel to a KubeArmorPolicyConflict condition and holds the
// sandbox Suspended (fail-closed: a proxy's inner fence must not be someone
// else's policy).
func (e *KubeArmorEnforcer) createOrUpdateKapt(ctx context.Context, loop *v1alpha1.Loop, obj *unstructured.Unstructured) error {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(kaptGroupVersion.WithKind(kaptKind))
	err := e.Client.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: obj.GetName()}, existing)
	switch {
	case errors.IsNotFound(err):
		if err := controllerutil.SetControllerReference(loop, obj, e.Client.Scheme()); err != nil {
			return fmt.Errorf("set owner ref on KubeArmorPolicy %s: %w", obj.GetName(), err)
		}
		if err := e.Client.Create(ctx, obj); err != nil {
			// KubeArmor CRD absent: a no-op only under --allow-unenforced
			// (D38); a loud create error in production (reviewer P1 on
			// b25f77e).
			if meta.IsNoMatchError(err) && e.AllowUnenforced {
				return nil
			}
			return fmt.Errorf("create KubeArmorPolicy %s: %w", obj.GetName(), err)
		}
	case meta.IsNoMatchError(err):
		// KubeArmor CRD absent: no-op only under --allow-unenforced (D38);
		// in production the missing CRD is a loud error so a misinstall does
		// not silently disable the inner fence (reviewer P1 on b25f77e).
		if e.AllowUnenforced {
			return nil
		}
		return fmt.Errorf("get KubeArmorPolicy %s: KubeArmor CRD not installed (and --allow-unenforced is not set): %w", obj.GetName(), err)
	case err != nil:
		return fmt.Errorf("get KubeArmorPolicy %s: %w", obj.GetName(), err)
	default:
		// A foreign policy occupying the name is left untouched; the caller
		// maps the sentinel to the KubeArmorPolicyConflict condition.
		if !metav1.IsControlledBy(existing, loop) {
			return fmt.Errorf("KubeArmorPolicy %s/%s: %w", loop.Namespace, obj.GetName(), ErrForeignKapt)
		}
		if err := controllerutil.SetControllerReference(loop, obj, e.Client.Scheme()); err != nil {
			return fmt.Errorf("set owner ref on KubeArmorPolicy %s: %w", obj.GetName(), err)
		}
		obj.SetResourceVersion(existing.GetResourceVersion())
		if err := e.Client.Update(ctx, obj); err != nil {
			return fmt.Errorf("update KubeArmorPolicy %s: %w", obj.GetName(), err)
		}
	}
	return nil
}

// Enforcing (A1/D52, ADR-0007 amendment A1) reports whether the KubeArmor
// engine is enforcing the Loop's policy, via the static check. It reads three
// facts from cluster state (envtest-fakeable; on kind, the real objects), all
// evaluable while the sandbox is Suspended (no sandbox pod):
//
//  1. A Ready KubeArmor agent pod exists on EVERY node matching the BPF-LSM
//     label, and at least one such node exists.
//  2. At least one node with the BPF-LSM label exists (implied by fact 1).
//  3. The Loop's KubeArmorPolicy exists, is controlled by the Loop, its spec
//     matches the operator's rendered policy (effective-policy hash), and its
//     selector matches the sandbox pod template labels.
//
// T-212 adds one more: KubeArmor on the node of a running sandbox started before
// the agent container (startedAfterAgent).
//
// The gate (D30) opens only when all of them are True. Any missing fact or
// outage reads Unknown (never True), and the reason names the failing fact.
func (e *KubeArmorEnforcer) Enforcing(ctx context.Context, loop *v1alpha1.Loop) (bool, string) {
	// Nil client: no engine probe (the I46 stub behavior). The operator has
	// OBSERVED nothing: report EnforcementUnverified (not NodeNotEnforcing).
	if e.Client == nil {
		return false, ReasonEnforcementUnverified
	}
	agentNS := e.agentNamespace()
	agentLabel := e.agentPodLabel()
	bpfLabel := e.bpfLabel()
	bpfLabelValue := e.bpfLabelValue()

	// Fact 2 (and the first half of fact 1): find nodes with the BPF-LSM label,
	// in the Loop pool when one is set.
	nodeLabels := client.MatchingLabels{}
	maps.Copy(nodeLabels, e.PoolNodeSelector)
	nodeLabels[bpfLabel] = bpfLabelValue
	nodeList := &corev1.NodeList{}
	if err := e.a1Reader().List(ctx, nodeList, nodeLabels); err != nil {
		return false, ReasonEngineUnavailable
	}
	if len(nodeList.Items) == 0 {
		return false, ReasonNodeNotEnforcing
	}

	// Fact 1: a Ready agent pod on EVERY BPF-LSM node.
	for i := range nodeList.Items {
		nodeName := nodeList.Items[i].Name
		pods, err := e.listAgentPods(ctx, agentNS, agentLabel, nodeName)
		if err != nil {
			return false, ReasonEngineUnavailable
		}
		// Check if any pod on this node is Ready and owned by a DaemonSet.
		found := false
		for j := range pods.Items {
			pod := &pods.Items[j]
			if !isOwnedByDaemonSet(pod) {
				continue
			}
			if isPodReady(pod) {
				found = true
				break
			}
		}
		if !found {
			return false, ReasonNodeNotEnforcing
		}
	}

	// Fact 3: the Loop's KubeArmorPolicy exists, is controlled by the Loop,
	// its spec matches the operator's rendered policy, and its selector
	// matches the sandbox pod template labels.
	kapt := &unstructured.Unstructured{}
	kapt.SetGroupVersionKind(KubeArmorGVK)
	kaptName := "coxswain-" + loop.Name
	if err := e.a1Reader().Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: kaptName}, kapt); err != nil {
		if errors.IsNotFound(err) {
			return false, ReasonEnforcementUnverified // policy not yet created
		}
		if meta.IsNoMatchError(err) {
			return false, ReasonEngineUnavailable
		}
		return false, ReasonEngineUnavailable
	}
	// Controlled by the Loop.
	if !metav1.IsControlledBy(kapt, loop) {
		return false, ReasonEnforcementUnverified
	}
	// Spec matches the operator's rendered policy (D52 fact 3). A Loop-owned
	// policy whose live spec hash differs from the recorded KaptSpecHash was
	// changed after the operator applied it (a tamper): report the distinct
	// KaptTampered reason (the D30 gate holds the sandbox Suspended; the
	// condition names the tamper rather than a generic unverified). An
	// absent recorded hash (the operator has not applied the policy yet) is
	// still the generic unverified (it is not a tamper — there is nothing to
	// compare against).
	liveSpec, found, _ := unstructured.NestedMap(kapt.Object, KaptSpecKey)
	if !found {
		return false, ReasonEnforcementUnverified
	}
	if loop.Status.Policy == nil || loop.Status.Policy.KaptSpecHash == "" {
		return false, ReasonEnforcementUnverified
	}
	if kaptSpecHash(liveSpec) != loop.Status.Policy.KaptSpecHash {
		return false, ReasonKaptTampered
	}
	// Selector matches the sandbox pod template labels. The sandbox pod
	// template carries the coxswain.io/loop label (ensureSandbox), so the
	// policy's selector must match it.
	sel, _, _ := unstructured.NestedMap(kapt.Object, KaptSpecKey, KaptSelectorKey)
	raw, _ := sel[KaptMatchLabelsKey].(map[string]any)
	templateLabels := sandboxPodTemplateLabels(loop.Name)
	for k, v := range raw {
		want, ok := templateLabels[k]
		if !ok || v != want {
			return false, ReasonEnforcementUnverified
		}
	}

	// T-216: KubeArmor only ENFORCES a whitelist when the namespace's posture
	// says "block"; with the default posture "audit" the lists are logged only,
	// and a Loop would report PolicyEnforced=True while no list holds. The
	// posture check reads the namespace annotations and the kubearmor-config
	// ConfigMap and holds the Loop when a list the policy carries would not be
	// enforced. It is skipped in learn mode (the Kapt's top-level action is
	// Audit: nothing is enforced, so the posture does not hold the Loop) and
	// with --allow-unenforced (checkPosture guards both).
	if liveSpec[kaptActionKey] != kaptAuditActionValue {
		if enf, rs := e.checkPosture(ctx, loop, agentNS, liveSpec); !enf {
			return false, rs
		}
	}

	// T-212: KubeArmor can be back so fast that no pass sees it not Ready. Its
	// start time still shows the restart.
	restarted, err := e.startedAfterAgent(ctx, loop, liveSpec)
	if err != nil {
		return false, ReasonEngineUnavailable
	}
	if restarted {
		return false, ReasonKubeArmorRestarted
	}

	return true, ""
}

// startedAfterAgent reports whether KubeArmor on the node of a sandbox pod started
// after the agent container that runs there. That agent ran for a time without its
// lists, however short the restart was. The kubelet of one node writes both times,
// in full seconds, so equal times count as a restart. A missing time counts too,
// because then nothing shows the order.
//
// An agent container that does not run cannot do anything, so it is not compared.
// In learn mode and with --allow-unenforced nothing is refused, so a stop would
// protect nothing.
func (e *KubeArmorEnforcer) startedAfterAgent(ctx context.Context, loop *v1alpha1.Loop, liveSpec map[string]any) (bool, error) {
	if e.AllowUnenforced || liveSpec[kaptActionKey] == kaptAuditActionValue {
		return false, nil
	}
	sandboxPods := &corev1.PodList{}
	if err := e.a1Reader().List(ctx, sandboxPods, client.InNamespace(loop.Namespace),
		client.MatchingLabels(sandboxPodTemplateLabels(loop.Name))); err != nil {
		return false, err
	}
	for i := range sandboxPods.Items {
		pod := &sandboxPods.Items[i]
		agentStart, running := lastContainerStart(pod, agentContainer)
		if !running {
			continue
		}
		agents, err := e.listAgentPods(ctx, e.agentNamespace(), e.agentPodLabel(), pod.Spec.NodeName)
		if err != nil {
			return false, err
		}
		// More than one KubeArmor pod can be on the node during a roll of the
		// DaemonSet. The newest one counts.
		var engineStart metav1.Time
		found, missing := false, false
		for j := range agents.Items {
			if !isOwnedByDaemonSet(&agents.Items[j]) {
				continue
			}
			found = true
			start, up := lastContainerStart(&agents.Items[j], "")
			if up && start.IsZero() {
				missing = true
			}
			if engineStart.Before(&start) {
				engineStart = start
			}
		}
		if !found {
			continue // fact 1 decides about nodes without KubeArmor
		}
		if missing || engineStart.IsZero() || !engineStart.Before(&agentStart) {
			return true, nil
		}
	}
	return false, nil
}

// agentContainer is the container of the sandbox pod in which the agent runs.
const agentContainer = "agent"

// lastContainerStart returns the latest start of the running containers of a pod, or
// of the named one only. running is false when none of them runs. A running container
// without a start time gives the zero time.
func lastContainerStart(pod *corev1.Pod, name string) (start metav1.Time, running bool) {
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if (name != "" && cs.Name != name) || cs.State.Running == nil {
			continue
		}
		if cs.State.Running.StartedAt.IsZero() {
			return metav1.Time{}, true
		}
		running = true
		if start.Before(&cs.State.Running.StartedAt) {
			start = cs.State.Running.StartedAt
		}
	}
	return start, running
}

// sandboxPodTemplateLabels returns the labels the operator renders on the
// sandbox pod template (A1, D52 fact 3).
func sandboxPodTemplateLabels(loopName string) map[string]string {
	return map[string]string{
		"coxswain.io/loop":            loopName,
		"app.kubernetes.io/component": "agent",
	}
}

// kaptSpecHash computes the canonical hash of a KubeArmorPolicy's spec field.
func kaptSpecHash(spec any) string {
	data, err := json.Marshal(spec)
	if err != nil {
		return "unhashable"
	}
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum)
}

// a1Reader returns the reader for the A1 static check's Node and agent-Pod reads.
func (e *KubeArmorEnforcer) a1Reader() client.Reader {
	if e.APIReader != nil {
		return e.APIReader
	}
	return e.Client
}

// BPFNodeAffinity returns the required node affinity for the sandbox pod (A1, D52).
func (e *KubeArmorEnforcer) BPFNodeAffinity() *corev1.Affinity {
	if e.AllowUnenforced {
		return nil
	}
	key := e.BPFLabel
	if key == "" {
		key = "kubearmor.io/enforcer"
	}
	val := e.BPFLabelValue
	if val == "" {
		val = "bpf"
	}
	return &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{
						MatchExpressions: []corev1.NodeSelectorRequirement{
							{
								Key:      key,
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{val},
							},
						},
					},
				},
			},
		},
	}
}

// KaptSpecHash returns the canonical hash of the rendered KubeArmorPolicy spec
// for the given Loop and effective policy (A1, D52 fact 3).
func (e *KubeArmorEnforcer) KaptSpecHash(loop *v1alpha1.Loop, p policy.EffectivePolicy) string {
	egressFQDN := ""
	if p.NeedsEgress() {
		egressFQDN = e.EgressProxyFQDN(loop.Name, loop.Namespace)
	}
	toolFQDNs := make([]string, 0, len(p.Tools))
	for _, t := range p.Tools {
		toolFQDNs = append(toolFQDNs, e.ToolProxyFQDN(loop.Name, loop.Namespace, t.Name))
	}
	obj := EmitKubeArmorPolicyWithToolFQDNs(loop.Name, loop.Namespace, policy.Translate(p, e.ProxyFQDN(loop.Name, loop.Namespace), egressFQDN), toolFQDNs)
	spec, _, _ := unstructured.NestedMap(obj.Object, KaptSpecKey)
	return kaptSpecHash(spec)
}

// AgentPods returns the namespace and the label of the KubeArmor agent pods.
func (e *KubeArmorEnforcer) AgentPods() (namespace, label string) {
	return e.agentNamespace(), e.agentPodLabel()
}

// agentNamespace returns the KubeArmor agent's namespace (operator config).
func (e *KubeArmorEnforcer) agentNamespace() string {
	if e.AgentNamespace != "" {
		return e.AgentNamespace
	}
	return "kubearmor"
}

// agentPodLabel returns the KubeArmor agent pod's label (operator config).
func (e *KubeArmorEnforcer) agentPodLabel() string {
	if e.AgentPodLabel != "" {
		return e.AgentPodLabel
	}
	return "kubearmor-app=kubearmor"
}

// bpfLabel returns the BPF-LSM node label key (operator config).
func (e *KubeArmorEnforcer) bpfLabel() string {
	if e.BPFLabel != "" {
		return e.BPFLabel
	}
	return "kubearmor.io/enforcer"
}

// bpfLabelValue returns the BPF-LSM node label value (operator config).
func (e *KubeArmorEnforcer) bpfLabelValue() string {
	if e.BPFLabelValue != "" {
		return e.BPFLabelValue
	}
	return "bpf"
}

// listAgentPods lists the KubeArmor agent pods in the given namespace, with the
// given label, on the given node.
func (e *KubeArmorEnforcer) listAgentPods(ctx context.Context, ns, label, nodeName string) (*corev1.PodList, error) {
	// Split the label into key=value.
	var key, value string
	parts := strings.SplitN(label, "=", 2)
	if len(parts) == 2 {
		key, value = parts[0], parts[1]
	} else {
		key = parts[0]
	}
	pods := &corev1.PodList{}
	if err := e.a1Reader().List(ctx, pods, client.InNamespace(ns), client.MatchingLabels{key: value}); err != nil {
		return nil, err
	}
	// Filter to pods on the given node.
	filtered := &corev1.PodList{}
	for i := range pods.Items {
		if pods.Items[i].Spec.NodeName == nodeName {
			filtered.Items = append(filtered.Items, pods.Items[i])
		}
	}
	return filtered, nil
}

// isOwnedByDaemonSet returns true if the pod is owned by a DaemonSet.
func isOwnedByDaemonSet(pod *corev1.Pod) bool {
	for _, ref := range pod.OwnerReferences {
		if ref.Kind == "DaemonSet" && ref.Controller != nil && *ref.Controller {
			return true
		}
	}
	return false
}

// isPodReady returns true if the pod's Ready condition is True.
func isPodReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// KubeArmorGVK is the GroupVersionKind of a KubeArmorPolicy.
var KubeArmorGVK = schema.GroupVersionKind{Group: kaptGroup, Version: kaptVersion, Kind: kaptKind}

// clusterDomain returns the enforcer's cluster domain, defaulting to
// policy.DefaultClusterDomain when unset (R16 I44 item 2: one source of truth
// for the default).
func (e *KubeArmorEnforcer) clusterDomain() string {
	if e.ClusterDomain != "" {
		return e.ClusterDomain
	}
	return policy.DefaultClusterDomain
}
