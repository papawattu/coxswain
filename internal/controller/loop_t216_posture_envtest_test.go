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
	"errors"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/engine"
)

// T-216: the KubeArmor posture gates PolicyEnforced. These specs drive the
// real enforcer through the full reconcile (the t212 harness: node, KubeArmor
// pod, agent pod, applied Kapt), so they test the wiring, not the decision —
// the decision itself is pinned by internal/engine/kubearmor_posture_test.go.

// postureCM changes the posture ConfigMap of the Loop's agent namespace. The
// check reads it by name past any cache, so the change is live on the next pass.
func postureCM(l *t212Loop, data map[string]string) {
	GinkgoHelper()
	cm := &corev1.ConfigMap{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: engine.KubearmorConfigName, Namespace: l.loop.Namespace}, cm)).To(Succeed())
	cm.Data = data
	Expect(k8sClient.Update(ctx, cm)).To(Succeed())
}

// expectHeldPosture asserts the Loop is held by the posture gate:
// PolicyEnforced is False with the given reason and the sandbox is Suspended.
func expectHeldPosture(l *t212Loop, loop *coxv1alpha1.Loop, reason string) {
	GinkgoHelper()
	cond := findCondition(loop, PolicyEnforcedCondition)
	Expect(cond).NotTo(BeNil())
	Expect(cond.Reason).To(Equal(reason), cond.Message)
	Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	Expect(l.mode()).To(Equal(sandboxv1beta1.SandboxOperatingModeSuspended), cond.Message)
}

// postureEvents returns the Warning Events of the given reason the loop
// recorded since the last reset.
func postureEvents(l *t212Loop, reason string) []string {
	GinkgoHelper()
	var out []string
	for _, e := range l.warnings {
		if strings.HasPrefix(e, "Warning "+reason+" ") {
			out = append(out, e)
		}
	}
	return out
}

// postureFailingReader fails the posture reads (the Get of the posture
// ConfigMap or of a Namespace) and passes every other read through. It is
// installed as the enforcer's APIReader: the posture check is the only code
// that reads those two objects through it.
type postureFailingReader struct {
	client.Reader
	cmErr, nsErr error
}

func (f *postureFailingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	switch obj.(type) {
	case *corev1.ConfigMap:
		if f.cmErr != nil {
			return f.cmErr
		}
	case *corev1.Namespace:
		if f.nsErr != nil {
			return f.nsErr
		}
	}
	return f.Reader.Get(ctx, key, obj, opts...)
}

// postureClock installs a clock the spec moves as the enforcer's posture clock.
func postureClock(l *t212Loop, now *time.Time) {
	GinkgoHelper()
	l.enforcer.PostureNow = func() time.Time { return *now }
}

// withFiles gives the Loop a policy with a file list, so the file posture
// counts (the default policy carries no file list). The Kapt is re-applied by
// the pass that follows.
func withFiles(l *t212Loop) {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, &coxv1alpha1.AgentPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "t216files", Namespace: l.loop.Namespace},
		Spec:       coxv1alpha1.AgentPolicySpec{Files: []string{"/etc/passwd"}},
	})).To(Succeed())
	loop := &coxv1alpha1.Loop{}
	Expect(k8sClient.Get(ctx, l.loop, loop)).To(Succeed())
	loop.Spec.PolicyRefs = []string{"t216files"}
	Expect(k8sClient.Update(ctx, loop)).To(Succeed())
	l.pass()
}

// setLoopAnnotations sets the annotations of the Loop's namespace (the
// namespace-level posture the check reads next to the cluster ConfigMap).
func setLoopAnnotations(l *t212Loop, anns map[string]string) {
	GinkgoHelper()
	ns := &corev1.Namespace{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: l.loop.Namespace}, ns)).To(Succeed())
	ns.Annotations = anns
	Expect(k8sClient.Update(ctx, ns)).To(Succeed())
}

var _ = Describe("T-216: the posture hold", func() {
	// The default Loop policy carries no file list (only the platform-minimum
	// network allow), so these specs hold through the network posture: the
	// agent Kapt's matchDNSQueries makes needsNetwork true, and
	// defaultNetworkPosture is the value under test. The file-posture values
	// are pinned by the engine specs and by the withFiles specs below.

	It("(1) control: the production default posture (block, block) runs the Loop", func() {
		l := newT212Loop() // the harness seeds block/block
		l.expectRuns(l.pass())
		// With a file list too, block/block still runs: the file posture counts
		// but is satisfied.
		withFiles(l)
		l.expectRuns(l.pass())
	})

	It("(2) every ConfigMap value that is not block holds the Loop", func() {
		cases := []struct {
			name  string
			files bool
			data  map[string]string
			want  string // the ConfigMap key the message must name
		}{
			{"network audit", false, map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "audit"}, "defaultNetworkPosture"},
			{"file audit", true, map[string]string{"defaultFilePosture": "audit", "defaultNetworkPosture": "block"}, "defaultFilePosture"},
			{"missing file key", true, map[string]string{"defaultNetworkPosture": "block"}, "defaultFilePosture"},
			{"capitalised Block", false, map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "Block"}, "defaultNetworkPosture"},
			{"unknown word", false, map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "permissive"}, "defaultNetworkPosture"},
		}
		for _, tc := range cases {
			l := newT212Loop()
			if tc.files {
				withFiles(l)
			}
			postureCM(l, tc.data)
			loop := l.pass()
			expectHeldPosture(l, loop, engine.ReasonPostureNotBlocking)
			// The message names the setting under test and that it would not be
			// enforced (PO condition 9: the repair command is carried by the
			// episode message, asserted by spec 12's sibling engine spec).
			msg := findCondition(loop, PolicyEnforcedCondition).Message
			Expect(msg).To(ContainSubstring(tc.want), tc.name)
			Expect(msg).To(ContainSubstring("would not be enforced"), tc.name)
		}
	})

	It("(3) the namespace annotations win over the cluster ConfigMap", func() {
		l := newT212Loop()
		postureCM(l, map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "audit"})
		// Both annotations block: the namespace wins over the cluster audit.
		setLoopAnnotations(l, map[string]string{"kubearmor-file-posture": "block", "kubearmor-network-posture": "block"})
		l.expectRuns(l.pass())
		// The values are case-insensitive.
		setLoopAnnotations(l, map[string]string{"kubearmor-file-posture": "BLOCK", "kubearmor-network-posture": "Block"})
		l.expectRuns(l.pass())
		// T-230: the file posture counts only when a policy carries a file list.
		// The default policy does not, so an audit file annotation does not hold
		// (the network annotation block satisfies the network posture).
		setLoopAnnotations(l, map[string]string{"kubearmor-file-posture": "audit", "kubearmor-network-posture": "block"})
		l.expectRuns(l.pass())
		// An audit network posture holds.
		setLoopAnnotations(l, map[string]string{"kubearmor-file-posture": "block", "kubearmor-network-posture": "audit"})
		expectHeldPosture(l, l.pass(), engine.ReasonPostureNotBlocking)
		// T-230: one annotation set — the unset posture falls back to its own
		// cluster value (KubeArmor v1.7.5 validateDefaultPosture reads each
		// posture on its own). The network annotation is unset and the cluster
		// network posture is audit, so the Loop holds and the message names the
		// cluster value.
		setLoopAnnotations(l, map[string]string{"kubearmor-file-posture": "block"})
		loop := l.pass()
		expectHeldPosture(l, loop, engine.ReasonPostureNotBlocking)
		Expect(findCondition(loop, PolicyEnforcedCondition).Message).To(ContainSubstring("defaultNetworkPosture"))
		// An unknown word holds.
		setLoopAnnotations(l, map[string]string{"kubearmor-file-posture": "block", "kubearmor-network-posture": "permissive"})
		expectHeldPosture(l, l.pass(), engine.ReasonPostureNotBlocking)
	})

	It("(3b) T-230: one annotation plus a block cluster runs the Loop; an unneeded posture never holds", func() {
		l := newT212Loop() // the harness seeds block/block
		// QA case D (.samples/t216/qa/run-D.txt, build 65c0285): only the file
		// annotation is set, the cluster is block/block. The network annotation
		// is unset, so the network posture falls back to the cluster's block and
		// the lists are enforced (KubeArmor v1.7.5 validateDefaultPosture).
		setLoopAnnotations(l, map[string]string{"kubearmor-file-posture": "block"})
		l.expectRuns(l.pass())
		// Criterion 5: the file posture counts only when a policy carries a file
		// list. The default policy does not, so an audit file annotation cannot
		// hold the Loop whatever the network posture is.
		setLoopAnnotations(l, map[string]string{"kubearmor-file-posture": "audit"})
		l.expectRuns(l.pass())
		// With a file list the file posture counts: an audit file annotation
		// holds, and the message names it.
		withFiles(l)
		setLoopAnnotations(l, map[string]string{"kubearmor-file-posture": "audit", "kubearmor-network-posture": "block"})
		loop := l.pass()
		expectHeldPosture(l, loop, engine.ReasonPostureNotBlocking)
		Expect(findCondition(loop, PolicyEnforcedCondition).Message).To(ContainSubstring("kubearmor-file-posture"))
		// Both annotations block: the lists are enforced.
		setLoopAnnotations(l, map[string]string{"kubearmor-file-posture": "block", "kubearmor-network-posture": "block"})
		l.expectRuns(l.pass())
	})

	It("(4) a ConfigMap named kubearmor-config in another namespace does not count", func() {
		l := newT212Loop()
		postureCM(l, map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "audit"})
		other := "t216other-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: other}})).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: other}}) })
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: engine.KubearmorConfigName, Namespace: other},
			Data:       map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "block"},
		})).To(Succeed())
		// The look-alike ConfigMap is at block; the Loop still holds on its own
		// namespace's audit, and the message names the namespace the read went to.
		loop := l.pass()
		expectHeldPosture(l, loop, engine.ReasonPostureNotBlocking)
		Expect(findCondition(loop, PolicyEnforcedCondition).Message).To(ContainSubstring(l.loop.Namespace))
	})

	It("(5) untrackedNs holds only the namespaces it names", func() {
		l := newT212Loop()
		postureCM(l, map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "block", "untrackedNs": l.loop.Namespace})
		loop := l.pass()
		expectHeldPosture(l, loop, engine.ReasonNamespaceNotTracked)
		msg := findCondition(loop, PolicyEnforcedCondition).Message
		Expect(msg).To(ContainSubstring("untrackedNs"))
		Expect(msg).To(ContainSubstring("remove"))
		// A longer, similar name does not count.
		postureCM(l, map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "block", "untrackedNs": l.loop.Namespace + "-extra"})
		l.expectRuns(l.pass())
		// The default (no untrackedNs key) runs.
		postureCM(l, map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "block"})
		l.expectRuns(l.pass())
	})

	It("(6) the hold message names the list that needs the value", func() {
		l := newT212Loop()
		postureCM(l, map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "audit"})
		loop := l.pass()
		expectHeldPosture(l, loop, engine.ReasonPostureNotBlocking)
		// The default policy's platform-minimum network allow carries
		// matchDNSQueries, so the agent's DNS list is the list that needs the
		// value. The proxy-only naming (only a proxy carries the DNS list, the
		// message names the proxy) is pinned by the engine spec
		// TestDecidePostureMessageNamesPolicyAndList.
		Expect(findCondition(loop, PolicyEnforcedCondition).Message).To(ContainSubstring("the agent DNS list"))
	})

	It("(7) learn mode and the escape hatch are not held by the posture", func() {
		l := newT212Loop()
		l.learn() // AuditOnly: the Kapt is Audit, the posture check is skipped
		postureCM(l, map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "audit"})
		cond := findCondition(l.pass(), PolicyEnforcedCondition)
		Expect(cond.Reason).To(Equal(engine.ReasonAuditOnly))
		Expect(l.mode()).To(Equal(sandboxv1beta1.SandboxOperatingModeRunning))
		// The escape hatch: with the posture at audit and the escape hatch set,
		// the Loop runs.
		l2 := newT212Loop()
		l2.enforcer.AllowUnenforced = true
		postureCM(l2, map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "audit"})
		l2.expectRuns(l2.pass())
	})

	It("(8) a forbidden or absent read holds at once and names the right or the object", func() {
		cmForbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, engine.KubearmorConfigName, errors.New("the operator has no get right on configmaps"))
		l := newT212Loop()
		l.enforcer.APIReader = &postureFailingReader{Reader: k8sClient, cmErr: cmForbidden}
		loop := l.pass()
		expectHeldPosture(l, loop, engine.ReasonPostureUnknown)
		msg := findCondition(loop, PolicyEnforcedCondition).Message
		Expect(msg).To(ContainSubstring("forbidden"))
		Expect(msg).To(ContainSubstring(engine.KubearmorConfigName))
		// Forbidden on the namespace.
		nsForbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, l.loop.Namespace, errors.New("the operator has no get right on namespaces"))
		l2 := newT212Loop()
		l2.enforcer.APIReader = &postureFailingReader{Reader: k8sClient, nsErr: nsForbidden}
		loop2 := l2.pass()
		expectHeldPosture(l2, loop2, engine.ReasonPostureUnknown)
		Expect(findCondition(loop2, PolicyEnforcedCondition).Message).To(ContainSubstring("forbidden"))
		// No ConfigMap: the real NotFound holds at once.
		l3 := newT212Loop()
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: engine.KubearmorConfigName, Namespace: l3.loop.Namespace}, cm)).To(Succeed())
		Expect(k8sClient.Delete(ctx, cm)).To(Succeed())
		loop3 := l3.pass()
		expectHeldPosture(l3, loop3, engine.ReasonPostureUnknown)
		Expect(findCondition(loop3, PolicyEnforcedCondition).Message).To(ContainSubstring("does not exist"))
	})

	It("(9) a transient read failure with a running agent stops it only after a full minute", func() {
		l := newT212Loop()
		now := l.clock
		postureClock(l, &now)
		l.enforcer.APIReader = &postureFailingReader{Reader: k8sClient, cmErr: errors.New("the API server is unreachable")}
		// The first failing pass opens the episode; the agent keeps running.
		l.pass()
		now = now.Add(59 * time.Second)
		l.expectRuns(l.pass()) // 59s of failure: tolerated
		now = now.Add(time.Second)
		loop := l.pass() // 60s of failure: held
		expectHeldPosture(l, loop, engine.ReasonPostureUnknown)
		Expect(findCondition(loop, PolicyEnforcedCondition).Message).To(ContainSubstring("failing for 1m"))
	})

	It("(9b) a good read in between starts the minute again", func() {
		l := newT212Loop()
		now := l.clock
		postureClock(l, &now)
		reader := &postureFailingReader{Reader: k8sClient}
		l.enforcer.APIReader = reader
		reader.cmErr = errors.New("the API server is unreachable")
		l.pass() // T0: episode 1 opens
		now = now.Add(30 * time.Second)
		reader.cmErr = nil
		l.expectRuns(l.pass()) // T0+30: a good read closes episode 1
		reader.cmErr = errors.New("the API server is unreachable")
		l.pass() // T0+30: episode 2 opens
		now = now.Add(30 * time.Second)
		l.expectRuns(l.pass()) // T0+60: 30s into episode 2 (a stale episode 1 would hold here)
		now = now.Add(29 * time.Second)
		l.expectRuns(l.pass()) // T0+89: 59s into episode 2: tolerated
		now = now.Add(time.Second)
		expectHeldPosture(l, l.pass(), engine.ReasonPostureUnknown) // T0+90: 60s: held
	})

	It("(10) a transient read failure with no agent running holds at once", func() {
		l := newT212Loop()
		l.removePod() // the agent pod is gone: no agent of this Loop runs
		l.enforcer.APIReader = &postureFailingReader{Reader: k8sClient, cmErr: errors.New("the API server is unreachable")}
		loop := l.pass()
		expectHeldPosture(l, loop, engine.ReasonPostureUnknown)
		Expect(findCondition(loop, PolicyEnforcedCondition).Message).To(ContainSubstring("no agent of this Loop is running"))
		// A hold at once opens no episode: no PostureReadFailed Event.
		Expect(postureEvents(l, postureReadFailedEventReason)).To(BeEmpty())
	})

	It("(11) a running agent is stopped at once when the posture turns audit, and runs again when it turns back to block", func() {
		l := newT212Loop()
		loop := l.pass()
		l.expectRuns(loop)
		attempts := int32(0)
		if loop.Status.Agent != nil {
			attempts = loop.Status.Agent.InfraAttempts
		}
		// block -> audit: the read succeeds, so the running agent is stopped at
		// once. The grace minute is for a FAILED read, not for a posture that
		// changed.
		postureCM(l, map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "audit"})
		expectHeldPosture(l, l.pass(), engine.ReasonPostureNotBlocking)
		// back to block: the Loop runs again. The new sandbox pod is a kind-run
		// item: envtest has no sandbox controller, so the pod object here is the
		// harness's.
		postureCM(l, map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "block"})
		l.expectRuns(l.pass())
		// The hold spent no sandbox attempt.
		after := l.pass()
		if after.Status.Agent != nil {
			Expect(after.Status.Agent.InfraAttempts).To(Equal(attempts))
		}
	})

	// Spec 13 (a held Loop gets no active time and its attempts do not move) is
	// pinned by loop_t216_posture_budget_envtest_test.go, which drives the real
	// budget path. Spec 14 (the ConfigMap watch starts a pass) is pinned by
	// TestKubeArmorConfigMapToLoopRequests (the map func) and the cmd/main.go
	// wiring; the live watch is a kind-run item because the envtest reconciler
	// is driven directly, not through a manager.

	It("(12) several held passes give one Event, and the Event names the setting", func() {
		l := newT212Loop()
		postureCM(l, map[string]string{"defaultFilePosture": "block", "defaultNetworkPosture": "audit"})
		for range 3 {
			loop := l.pass()
			expectHeldPosture(l, loop, engine.ReasonPostureNotBlocking)
			// The condition carries the repair command (PO condition 9): the
			// episode message names the setting and its value.
			cond := findCondition(loop, PolicyEnforcedCondition)
			Expect(cond.Message).To(ContainSubstring("defaultNetworkPosture"))
			Expect(cond.Message).To(ContainSubstring("audit"))
		}
		Expect(postureEvents(l, policyPostureHeldEventReason)).To(HaveLen(1), "one Event for three held passes")
	})

	It("(15) one PostureReadFailed Event per episode, and the grace-expiry message names the duration and the last good read", func() {
		l := newT212Loop()
		now := l.clock
		postureClock(l, &now)
		reader := &postureFailingReader{Reader: k8sClient}
		l.enforcer.APIReader = reader
		reader.cmErr = errors.New("the API server is unreachable")
		// Episode 1 opens on the first failing pass: one Event naming the
		// failed read, the error, the last confirmed posture and the retry plan.
		l.pass()
		Expect(postureEvents(l, postureReadFailedEventReason)).To(HaveLen(1))
		// The same episode stays open across passes: no second Event.
		now = now.Add(10 * time.Second)
		l.pass()
		Expect(postureEvents(l, postureReadFailedEventReason)).To(HaveLen(1))
		// A good read closes the episode.
		reader.cmErr = nil
		now = now.Add(10 * time.Second)
		l.pass()
		// A later failure opens a new episode: a second Event.
		reader.cmErr = errors.New("the API server is unreachable")
		now = now.Add(10 * time.Second)
		l.pass()
		events := postureEvents(l, postureReadFailedEventReason)
		Expect(events).To(HaveLen(2))
		// The Event names the failed read, the error, the last confirmed posture
		// and the retry plan (PLAN section 2).
		last := events[1]
		Expect(last).To(ContainSubstring("the ConfigMap get"))
		Expect(last).To(ContainSubstring("the API server is unreachable"))
		Expect(last).To(ContainSubstring("file=block network=block"))
		Expect(last).To(ContainSubstring("retries every 15s"))
		// When the minute runs out, the PostureUnknown message names the failure
		// duration and the time of the last good read.
		now = now.Add(60 * time.Second) // 60s into episode 2
		loop := l.pass()
		expectHeldPosture(l, loop, engine.ReasonPostureUnknown)
		msg := findCondition(loop, PolicyEnforcedCondition).Message
		Expect(msg).To(ContainSubstring("failing for 1m"))
		Expect(msg).To(ContainSubstring("the last confirmed posture was file=block network=block"))
	})
})
