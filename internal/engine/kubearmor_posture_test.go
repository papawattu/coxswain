// Copyright 2026 papawattu.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on the License.
// See the License for the specific language governing permissions and
// limitations under the License.

package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/papawattu/coxswain/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The pure decision tests: decidePosture does no reads, so every branch of
// PLAN §2 is exercised here without a cluster.

// execFilesPolicy is a policy that carries an exec/files list (needs the file
// posture). dnsPolicy carries a DNS list (needs the network posture).
var (
	execFilesPolicy = posturePolicyList{Name: "agent", HasExec: true, HasFiles: true}
	dnsPolicy       = posturePolicyList{Name: "egress-proxy", HasDNS: true}
	blockCM         = map[string]string{cmKeyFilePosture: "block", cmKeyNetworkPosture: "block"}
)

func TestDecidePostureUntrackedNamespace(t *testing.T) {
	got := decidePosture(blockCM, nil, []string{"kube-system", "tenant-a", "kubearmor"}, "tenant-a", "kubearmor", []posturePolicyList{execFilesPolicy})
	if got.Reason != ReasonNamespaceNotTracked {
		t.Fatalf("expected %s, got %q (msg=%q)", ReasonNamespaceNotTracked, got.Reason, got.Message)
	}
	if got.Message == "" {
		t.Fatal("NamespaceNotTracked message must name the namespace")
	}
}

func TestDecidePostureNoListsRuns(t *testing.T) {
	// A policy with no list: nothing to enforce, so the posture does not hold
	// the Loop even though the cluster posture is audit.
	auditCM := map[string]string{cmKeyFilePosture: "audit", cmKeyNetworkPosture: "audit"}
	got := decidePosture(auditCM, nil, []string{"kube-system"}, "tenant-a", "kubearmor", []posturePolicyList{{Name: "agent"}})
	if got.Reason != "" {
		t.Fatalf("expected the posture to hold (no list), got %q", got.Reason)
	}
}

func TestDecidePostureAnnotations(t *testing.T) {
	auditCM := map[string]string{cmKeyFilePosture: "audit", cmKeyNetworkPosture: "audit"}
	cases := []struct {
		name        string
		annotations map[string]string
		wantHold    bool
	}{
		{"both block", map[string]string{annKeyFilePosture: "block", annKeyNetworkPosture: "block"}, false},
		{"both BLOCK case-insensitive", map[string]string{annKeyFilePosture: "BLOCK", annKeyNetworkPosture: "Block"}, false},
		// T-230: the file annotation alone satisfies the file posture (the
		// annotation wins over the cluster audit), and the network posture does
		// not count for a policy with no DNS list, so the Loop runs.
		{"only file annotation", map[string]string{annKeyFilePosture: "block"}, false},
		// The file posture is needed and its annotation is unset: it falls back
		// to the cluster's audit, so the Loop holds (T-230 per-posture fallback).
		{"only network annotation", map[string]string{annKeyNetworkPosture: "block"}, true},
		{"file audit", map[string]string{annKeyFilePosture: "audit", annKeyNetworkPosture: "block"}, true},
		// T-230: the network posture does not count for a policy with no DNS
		// list, whatever its annotation says.
		{"network audit", map[string]string{annKeyFilePosture: "block", annKeyNetworkPosture: "audit"}, false},
		{"unknown word", map[string]string{annKeyFilePosture: "audit", annKeyNetworkPosture: "permissive"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decidePosture(auditCM, tc.annotations, []string{"kube-system"}, "tenant-a", "kubearmor", []posturePolicyList{execFilesPolicy})
			if tc.wantHold && got.Reason != ReasonPostureNotBlocking {
				t.Fatalf("expected a hold (%s), got %q", ReasonPostureNotBlocking, got.Reason)
			}
			if !tc.wantHold && got.Reason != "" {
				t.Fatalf("expected no hold, got %q (msg=%q)", got.Reason, got.Message)
			}
		})
	}
}

// TestDecidePostureAnnotationFallbackT230 pins the T-230 fix: the annotation
// branch reads each posture on its own, as KubeArmor v1.7.5 does
// (KubeArmor/core/kubeUpdate.go validateDefaultPosture: the namespace
// annotation when it is set, case-insensitive, else that posture's cluster
// default, case-sensitive). A posture only holds the Loop when a policy list
// needs it (PLAN §2 rule 4).
func TestDecidePostureAnnotationFallbackT230(t *testing.T) {
	auditCM := map[string]string{cmKeyFilePosture: "audit", cmKeyNetworkPosture: "audit"}
	bothLists := []posturePolicyList{execFilesPolicy, dnsPolicy}
	cases := []struct {
		name        string
		cm          map[string]string
		annotations map[string]string
		policies    []posturePolicyList
		wantHold    bool
	}{
		// QA case D (.samples/t216/qa/run-D.txt, build 65c0285): the file
		// annotation is set, the network one is not, the cluster is block/block.
		// The network posture falls back to the cluster's block: the Loop runs.
		{"qa case D", blockCM, map[string]string{annKeyFilePosture: "block"}, []posturePolicyList{dnsPolicy}, false},
		{"qa case D with a file list too", blockCM, map[string]string{annKeyFilePosture: "block"}, bothLists, false},
		// The fallback is the cluster value: not block there, the Loop holds.
		{"unset annotation falls back to an audit cluster value", auditCM, map[string]string{annKeyFilePosture: "block"}, bothLists, true},
		// A set annotation that is not block holds on its own posture.
		{"set annotation not block", blockCM, map[string]string{annKeyFilePosture: "audit", annKeyNetworkPosture: "block"}, []posturePolicyList{execFilesPolicy}, true},
		// Criterion 5: a posture none of the lists needs does not hold the Loop,
		// whatever the annotation says.
		{"unneeded file annotation does not hold", blockCM, map[string]string{annKeyFilePosture: "audit"}, []posturePolicyList{dnsPolicy}, false},
		{"unneeded network annotation does not hold", blockCM, map[string]string{annKeyNetworkPosture: "audit"}, []posturePolicyList{execFilesPolicy}, false},
		// Both annotations block override an audit cluster.
		{"both annotations block override an audit cluster", auditCM, map[string]string{annKeyFilePosture: "block", annKeyNetworkPosture: "block"}, bothLists, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decidePosture(tc.cm, tc.annotations, []string{"kube-system"}, "tenant-a", "kubearmor", tc.policies)
			if tc.wantHold && got.Reason != ReasonPostureNotBlocking {
				t.Fatalf("expected a hold (%s), got %q", ReasonPostureNotBlocking, got.Reason)
			}
			if !tc.wantHold && got.Reason != "" {
				t.Fatalf("expected no hold, got %q (msg=%q)", got.Reason, got.Message)
			}
		})
	}
}

// TestDecidePostureAnnotationMessagesT230 pins the two T-230 hold messages:
// they name the posture and its source (the annotation or the cluster value),
// carry "would not be enforced" and the repair command (PO condition 9).
func TestDecidePostureAnnotationMessagesT230(t *testing.T) {
	auditCM := map[string]string{cmKeyFilePosture: "audit", cmKeyNetworkPosture: "audit"}
	// Unset annotation, cluster not block: name the annotation key, the cluster
	// key and its value, the policy and list that need it.
	got := decidePosture(auditCM, map[string]string{annKeyFilePosture: "block"}, []string{"kube-system"}, "tenant-a", "kubearmor", []posturePolicyList{dnsPolicy})
	if got.Reason != ReasonPostureNotBlocking {
		t.Fatalf("expected %s, got %q", ReasonPostureNotBlocking, got.Reason)
	}
	for _, want := range []string{annKeyNetworkPosture, cmKeyNetworkPosture, "audit", "would not be enforced", "kubectl", "egress-proxy", "DNS"} {
		if !strings.Contains(got.Message, want) {
			t.Fatalf("message %q must name %q", got.Message, want)
		}
	}
	// Set annotation not block: name the annotation key and its value.
	got = decidePosture(blockCM, map[string]string{annKeyFilePosture: "audit", annKeyNetworkPosture: "block"}, []string{"kube-system"}, "tenant-a", "kubearmor", []posturePolicyList{execFilesPolicy})
	if got.Reason != ReasonPostureNotBlocking {
		t.Fatalf("expected %s, got %q", ReasonPostureNotBlocking, got.Reason)
	}
	for _, want := range []string{annKeyFilePosture, "audit", "would not be enforced", "kubectl", "agent", "exec"} {
		if !strings.Contains(got.Message, want) {
			t.Fatalf("message %q must name %q", got.Message, want)
		}
	}
}

func TestDecidePostureConfigMap(t *testing.T) {
	cases := []struct {
		name     string
		cm       map[string]string
		policies []posturePolicyList
		wantHold bool
	}{
		{"both block", blockCM, []posturePolicyList{execFilesPolicy}, false},
		{"file audit", map[string]string{cmKeyFilePosture: "audit", cmKeyNetworkPosture: "block"}, []posturePolicyList{execFilesPolicy}, true},
		{"network audit", map[string]string{cmKeyFilePosture: "block", cmKeyNetworkPosture: "audit"}, []posturePolicyList{dnsPolicy}, true},
		{"missing file key", map[string]string{cmKeyNetworkPosture: "block"}, []posturePolicyList{execFilesPolicy}, true},
		{"missing network key", map[string]string{cmKeyFilePosture: "block"}, []posturePolicyList{dnsPolicy}, true},
		{"capitalised Block", map[string]string{cmKeyFilePosture: "Block", cmKeyNetworkPosture: "Block"}, []posturePolicyList{execFilesPolicy}, true},
		{"unknown word", map[string]string{cmKeyFilePosture: "block", cmKeyNetworkPosture: "permissive"}, []posturePolicyList{dnsPolicy}, true},
		// The file posture counts only when a policy carries an exec/files list:
		// a DNS-only policy is not held by an audit file posture.
		{"file audit but DNS-only policy", map[string]string{cmKeyFilePosture: "audit", cmKeyNetworkPosture: "block"}, []posturePolicyList{dnsPolicy}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decidePosture(tc.cm, nil, []string{"kube-system"}, "tenant-a", "kubearmor", tc.policies)
			if tc.wantHold && got.Reason != ReasonPostureNotBlocking {
				t.Fatalf("expected a hold (%s), got %q", ReasonPostureNotBlocking, got.Reason)
			}
			if !tc.wantHold && got.Reason != "" {
				t.Fatalf("expected no hold, got %q (msg=%q)", got.Reason, got.Message)
			}
		})
	}
}

func TestDecidePostureMessageNamesPolicyAndList(t *testing.T) {
	// PLAN §2 rule 4: the PostureNotBlocking message names the policy and the
	// list. Here only the egress-proxy carries a DNS list, so the message must
	// name "egress-proxy" and "DNS".
	auditCM := map[string]string{cmKeyFilePosture: "block", cmKeyNetworkPosture: "audit"}
	got := decidePosture(auditCM, nil, []string{"kube-system"}, "tenant-a", "kubearmor", []posturePolicyList{dnsPolicy})
	if got.Reason != ReasonPostureNotBlocking {
		t.Fatalf("expected %s, got %q", ReasonPostureNotBlocking, got.Reason)
	}
	for _, want := range []string{"egress-proxy", "DNS", "defaultNetworkPosture"} {
		if !strings.Contains(got.Message, want) {
			t.Fatalf("message %q must name %q", got.Message, want)
		}
	}
	// The message must carry the repair command (PO condition 9).
	if !strings.Contains(got.Message, "kubectl") {
		t.Fatalf("message %q must carry the repair command", got.Message)
	}
}

func TestPosturePolicyListsFromKapt(t *testing.T) {
	spec := map[string]any{
		KaptProcessKey: []any{map[string]any{"path": "/usr/bin/x"}},
		"network":      map[string]any{KaptMatchDNSKey: []any{map[string]any{"pattern": "example.com"}}},
	}
	got := posturePolicyListsFromKapt(spec, "agent")
	if !got.HasExec {
		t.Fatal("process present must set HasExec")
	}
	if got.HasFiles {
		t.Fatal("file absent must not set HasFiles")
	}
	if !got.HasDNS {
		t.Fatal("matchDNSQueries present must set HasDNS")
	}
	// An empty DNS list does not count.
	emptyDNS := map[string]any{"network": map[string]any{KaptMatchDNSKey: []any{}}}
	if posturePolicyListsFromKapt(emptyDNS, "agent").HasDNS {
		t.Fatal("an empty DNS list must not set HasDNS")
	}
}

func TestKaptFriendlyName(t *testing.T) {
	cases := map[string]string{
		"coxswain-l1":              "agent",
		"coxswain-l1-egress-proxy": "egress-proxy",
		"coxswain-l1-proxy":        "model-proxy",
		"coxswain-l1-jproxy":       "judge-proxy",
		"coxswain-l1-tool-ghcp":    "tool-ghcp",
		"coxswain-other":           "coxswain-other",
	}
	for name, want := range cases {
		if got := kaptFriendlyName(name, "l1"); got != want {
			t.Fatalf("kaptFriendlyName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestUntrackedNsFromCm(t *testing.T) {
	// The key is absent by default: fall back to the KubeArmor default list.
	got := untrackedNsFromCm(map[string]string{})
	if len(got) != 2 || got[0] != "kube-system" || got[1] != "kubearmor" {
		t.Fatalf("default untrackedNs = %v, want [kube-system kubearmor]", got)
	}
	got = untrackedNsFromCm(map[string]string{cmKeyUntrackedNs: "kube-system, tenant-a ,kubearmor"})
	if len(got) != 3 || got[1] != "tenant-a" {
		t.Fatalf("parsed untrackedNs = %v, want [kube-system tenant-a kubearmor]", got)
	}
}

// ---- enforcer-level episode tests (checkPosture with a fake client) ----

const postureLoopNS = "tenant-a"

// postureTestClock is a movable clock for the grace minute.
type postureTestClock struct{ t time.Time }

func (c *postureTestClock) Now() time.Time          { return c.t }
func (c *postureTestClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

// postureCMGetInterceptor fails the kubearmor-config ConfigMap read with the
// given mode and lets every other read pass through to the backing client.
func postureCMGetInterceptor(mode string) interceptor.Funcs {
	return interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok {
				switch mode {
				case "notfound":
					return apierrors.NewNotFound(corev1.Resource("configmaps"), key.Name)
				case "forbidden":
					return apierrors.NewForbidden(corev1.Resource("configmaps"), key.Name, fmt.Errorf("no permission"))
				case "transient":
					return fmt.Errorf("connection refused")
				}
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}
}

func postureEnforcer(t *testing.T, withCM bool, mode string, clock *postureTestClock, extra ...client.Object) *KubeArmorEnforcer {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add coxswain: %v", err)
	}
	var objs []client.Object
	if withCM {
		objs = append(objs, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: KubearmorConfigName, Namespace: a1AgentNS}, Data: blockCM})
	}
	objs = append(objs, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: postureLoopNS}})
	objs = append(objs, extra...)
	kapt := &unstructured.Unstructured{}
	kapt.SetGroupVersionKind(KubeArmorGVK)
	kapt.SetName("coxswain-l1")
	kapt.SetNamespace(postureLoopNS)
	kapt.Object["spec"] = map[string]any{KaptSelectorKey: map[string]any{}}
	objs = append(objs, kapt)
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...)
	if mode != "" {
		builder = builder.WithInterceptorFuncs(postureCMGetInterceptor(mode))
	}
	cl := builder.Build()
	e := &KubeArmorEnforcer{Client: cl}
	if clock != nil {
		e.PostureNow = clock.Now
	}
	return e
}

func postureLoop() *v1alpha1.Loop {
	return &v1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: "l1", Namespace: postureLoopNS}}
}

// runningSandboxPod is the Loop's sandbox pod with its agent container
// running (spec 9's "a failed read with a running agent"). It carries the
// labels of the sandbox pod template, so the enforcer's pod list finds it.
func runningSandboxPod(ns, loopName string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sb-" + loopName,
			Namespace: ns,
			Labels:    sandboxPodTemplateLabels(loopName),
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: agentContainer,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{
					StartedAt: metav1.NewTime(time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)),
				}},
			}},
		},
	}
}

// agentLiveSpecWithExec is an agent Kapt spec carrying an exec/files list, so
// the posture check applies.
func agentLiveSpecWithExec() map[string]any {
	return map[string]any{KaptProcessKey: []any{map[string]any{"path": "/usr/bin/x"}}}
}

func TestCheckPostureBlockHolds(t *testing.T) {
	e := postureEnforcer(t, true, "", nil)
	enf, reason := e.checkPosture(context.Background(), postureLoop(), a1AgentNS, agentLiveSpecWithExec())
	if !enf || reason != "" {
		t.Fatalf("expected the posture to hold (block), got enforcing=%v reason=%q", enf, reason)
	}
}

func TestCheckPostureAuditHolds(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: KubearmorConfigName, Namespace: a1AgentNS}, Data: map[string]string{cmKeyFilePosture: "audit", cmKeyNetworkPosture: "audit"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: postureLoopNS}},
	).Build()
	e := &KubeArmorEnforcer{Client: cl}
	enf, reason := e.checkPosture(context.Background(), postureLoop(), a1AgentNS, agentLiveSpecWithExec())
	if enf || reason != ReasonPostureNotBlocking {
		t.Fatalf("expected a hold (%s), got enforcing=%v reason=%q", ReasonPostureNotBlocking, enf, reason)
	}
}

func TestCheckPostureConfigMapNotFound(t *testing.T) {
	// The ConfigMap is absent: a definitive state, held at once (PLAN §2 rule 5).
	e := postureEnforcer(t, false, "", nil)
	enf, reason := e.checkPosture(context.Background(), postureLoop(), a1AgentNS, agentLiveSpecWithExec())
	if enf || reason != ReasonPostureUnknown {
		t.Fatalf("expected %s, got enforcing=%v reason=%q", ReasonPostureUnknown, enf, reason)
	}
	if msg := e.PostureEpisode(postureLoop()).Message; !strings.Contains(msg, KubearmorConfigName) {
		t.Fatalf("message %q must name the missing ConfigMap", msg)
	}
}

func TestCheckPostureForbidden(t *testing.T) {
	e := postureEnforcer(t, true, "forbidden", nil)
	enf, reason := e.checkPosture(context.Background(), postureLoop(), a1AgentNS, agentLiveSpecWithExec())
	if enf || reason != ReasonPostureUnknown {
		t.Fatalf("expected %s, got enforcing=%v reason=%q", ReasonPostureUnknown, enf, reason)
	}
	if msg := e.PostureEpisode(postureLoop()).Message; !strings.Contains(msg, "permission") {
		t.Fatalf("message %q must name the missing right", msg)
	}
}

func TestCheckPostureTransientGrace(t *testing.T) {
	clock := &postureTestClock{t: time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)}
	// Spec 9: the grace minute protects a RUNNING agent, so the test carries a
	// running sandbox pod.
	e := postureEnforcer(t, true, "transient", clock, runningSandboxPod(postureLoopNS, postureLoop().Name))
	loop := postureLoop()

	// First failure: within the grace minute the Loop is tolerated (true).
	enf, reason := e.checkPosture(context.Background(), loop, a1AgentNS, agentLiveSpecWithExec())
	if !enf || reason != "" {
		t.Fatalf("expected tolerance within the grace minute, got enforcing=%v reason=%q", enf, reason)
	}
	ep := e.PostureEpisode(loop)
	if !ep.Failing || ep.Seq != 1 {
		t.Fatalf("expected an open episode with seq 1, got failing=%v seq=%d", ep.Failing, ep.Seq)
	}

	// Still failing, but the grace minute has not elapsed: still tolerated.
	clock.Advance(30 * time.Second)
	enf, _ = e.checkPosture(context.Background(), loop, a1AgentNS, agentLiveSpecWithExec())
	if !enf {
		t.Fatal("expected tolerance before the grace minute elapses")
	}

	// The grace minute elapses: the Loop is held.
	clock.Advance(31 * time.Second)
	enf, reason = e.checkPosture(context.Background(), loop, a1AgentNS, agentLiveSpecWithExec())
	if enf || reason != ReasonPostureUnknown {
		t.Fatalf("expected %s after the grace minute, got enforcing=%v reason=%q", ReasonPostureUnknown, enf, reason)
	}
	msg := e.PostureEpisode(loop).Message
	for _, want := range []string{"connection refused", "held", "never been confirmed"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message %q must mention %q", msg, want)
		}
	}
}

func TestCheckPostureTransientRecovers(t *testing.T) {
	clock := &postureTestClock{t: time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	// The ConfigMap read fails once, then succeeds: one enforcer, one episode
	// store, so a successful read must close the episode the failure opened.
	calls := 0
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: KubearmorConfigName, Namespace: a1AgentNS}, Data: blockCM},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: postureLoopNS}},
		runningSandboxPod(postureLoopNS, "l1"),
	).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok {
				calls++
				if calls == 1 {
					return fmt.Errorf("connection refused")
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	e := &KubeArmorEnforcer{Client: cl, PostureNow: clock.Now}
	loop := postureLoop()

	// The failing read opens an episode.
	e.checkPosture(context.Background(), loop, a1AgentNS, agentLiveSpecWithExec())
	if !e.PostureEpisode(loop).Failing {
		t.Fatal("expected an open episode after the failing read")
	}
	// The good read closes it.
	enf, reason := e.checkPosture(context.Background(), loop, a1AgentNS, agentLiveSpecWithExec())
	if !enf || reason != "" {
		t.Fatalf("expected the successful read to hold, got enforcing=%v reason=%q", enf, reason)
	}
	if e.PostureEpisode(loop).Failing {
		t.Fatal("a successful read must close the episode")
	}
	if e.PostureEpisode(loop).LastPosture == "" {
		t.Fatal("a successful read must record the last confirmed posture")
	}
}

// TestCheckPostureTransientNoAgentHoldsAtOnce is spec 10: a failed read
// before the first start holds the Loop at once. The grace minute protects a
// RUNNING agent; with no agent running there is nothing to protect.
func TestCheckPostureTransientNoAgentHoldsAtOnce(t *testing.T) {
	clock := &postureTestClock{t: time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)}
	// No sandbox pod: the read fails and no agent runs.
	e := postureEnforcer(t, true, "transient", clock)
	loop := postureLoop()

	enf, reason := e.checkPosture(context.Background(), loop, a1AgentNS, agentLiveSpecWithExec())
	if enf || reason != ReasonPostureUnknown {
		t.Fatalf("expected %s at once, got enforcing=%v reason=%q", ReasonPostureUnknown, enf, reason)
	}
	msg := e.PostureEpisode(loop).Message
	for _, want := range []string{"connection refused", "no agent", "held at once"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message %q must mention %q", msg, want)
		}
	}
	// No episode opens: the PostureReadFailed Event is the grace minute's
	// visibility, and there is no grace minute here.
	if e.PostureEpisode(loop).Failing {
		t.Fatal("a hold at once must not open an episode")
	}
}

// TestCheckPostureTransientPodListFailsTolerated pins the failed-pod-list
// decision: a list that fails cannot show that no agent runs, so the grace
// minute applies as with any other transient failure (PLAN §2 rule 5).
func TestCheckPostureTransientPodListFailsTolerated(t *testing.T) {
	clock := &postureTestClock{t: time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: KubearmorConfigName, Namespace: a1AgentNS}, Data: blockCM},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: postureLoopNS}},
	).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok {
				return fmt.Errorf("connection refused")
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok {
				return fmt.Errorf("connection refused")
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	e := &KubeArmorEnforcer{Client: cl, PostureNow: clock.Now}
	loop := postureLoop()

	// The posture read fails and the pod list fails: the grace minute applies.
	enf, reason := e.checkPosture(context.Background(), loop, a1AgentNS, agentLiveSpecWithExec())
	if !enf || reason != "" {
		t.Fatalf("expected tolerance (a failed list cannot disprove a running agent), got enforcing=%v reason=%q", enf, reason)
	}
	if !e.PostureEpisode(loop).Failing {
		t.Fatal("expected an open episode")
	}
}

func TestCheckPostureNoListsSkipsRead(t *testing.T) {
	// No ConfigMap and no interceptor: with no list in the policy the posture is
	// not read at all, so the check holds (PLAN §2 rule 4).
	e := postureEnforcer(t, false, "", nil)
	enf, reason := e.checkPosture(context.Background(), postureLoop(), a1AgentNS, map[string]any{KaptSelectorKey: map[string]any{}})
	if !enf || reason != "" {
		t.Fatalf("expected the check to skip (no list), got enforcing=%v reason=%q", enf, reason)
	}
}

func TestCheckPostureAllowUnenforcedSkips(t *testing.T) {
	e := postureEnforcer(t, false, "", nil)
	e.AllowUnenforced = true
	enf, reason := e.checkPosture(context.Background(), postureLoop(), a1AgentNS, agentLiveSpecWithExec())
	if !enf || reason != "" {
		t.Fatalf("expected the check to skip (--allow-unenforced), got enforcing=%v reason=%q", enf, reason)
	}
}
