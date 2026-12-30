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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"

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

// postureEvents counts the Warning Events of the given reason among the
// events the loop recorded since the last reset.
func postureEvents(l *t212Loop, reason string) int {
	n := 0
	for _, e := range l.warnings {
		if strings.HasPrefix(e, "Warning "+reason+" ") {
			n++
		}
	}
	return n
}

var _ = Describe("T-216: the posture hold", func() {
	// The default Loop policy carries no file list (only the platform-minimum
	// network allow), so these specs hold through the network posture: the
	// agent Kapt's matchDNSQueries makes needsNetwork true, and
	// defaultNetworkPosture is the value under test. The file-posture values
	// are pinned by the engine specs and by the withFiles specs below.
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
		Expect(postureEvents(l, policyPostureHeldEventReason)).To(Equal(1), "one Event for three held passes")
	})
})
