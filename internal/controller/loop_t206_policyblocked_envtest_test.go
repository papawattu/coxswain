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

// T-206: PolicyBlocked must not overstate what KubeArmor reports. Two
// measured facts drive these specs (T-173, 629aa9a):
//
//   - Three Loops with only refused DNS lookups (40 each) showed
//     PolicyBlocked=False / NoBlocksObserved with the message "no action has
//     been blocked" — the actions WERE refused; KubeArmor simply did not
//     report them. A False message may say no block was REPORTED, never that
//     nothing was blocked (criterion 1).
//   - KubeArmor wrote an AlertThreshold SystemEvent in every run (its alert
//     threshold reached, further alerts dropped). A count from a stream whose
//     engine announced it dropped alerts is a proven LOWER BOUND — "at least
//     N" — and a 0 is not a trustworthy 0 (criterion 4, the same treatment
//     AuditStreamGap gives).
//
// The snapshots here are the ones the relay's Holder builds from the real
// AlertThreshold record (specified byte-for-byte in internal/alerts'
// alerts_t206_test.go); the reconcile half is what the Loop object says.

package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
)

var _ = Describe("T-206: PolicyBlocked tells the truth about what KubeArmor reports", func() {
	ctx := context.Background()

	t206Ns := func(prefix string) string {
		ns := prefix + "-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		return ns
	}

	t206NewLoop := func(ns, name string) types.UID {
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       s5aLoopSpec(),
		})).To(Succeed())
		loop := &coxv1alpha1.Loop{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop); err != nil {
			Fail("get loop: " + err.Error())
		}
		return loop.UID
	}

	t206Reconciler := func(audit AuditReader) *LoopReconciler {
		return &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			apiReader: k8sClient,
			Recorder:  record.NewFakeRecorder(64),
			Audit:     audit,
		}
	}

	t206Blocks := func(loop *coxv1alpha1.Loop) *metav1.Condition {
		for i := range loop.Status.Conditions {
			if loop.Status.Conditions[i].Type == PolicyBlockedCondition {
				return &loop.Status.Conditions[i]
			}
		}
		return nil
	}

	It("a healthy stream with 0 blocks does not claim that nothing was blocked (criterion 1)", func() {
		ns := t206Ns("t206-zero")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t206zero"
		audit := newF62Audit()
		uid := t206NewLoop(ns, name)
		r := t206Reconciler(audit)

		audit.Set(uid, alerts.Snapshot{Count: 0, Health: alerts.HealthHealthy})
		loop := s5aReconcile(r, ns, name)
		cond := t206Blocks(loop)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(policyNoBlocksObservedReason),
			"NoBlocksObserved says what was OBSERVED; it stays the reason")
		Expect(cond.Message).NotTo(ContainSubstring("no action has been blocked"),
			"T-206 criterion 1: the actions may have been refused — KubeArmor does not report every refusal (T-173: 40 refused DNS lookups read as this message)")
		Expect(cond.Message).To(ContainSubstring("KubeArmor does not report every action"),
			"the message must say that no blocked action was REPORTED and that KubeArmor does not report all of them")
		Expect(loop.Status.Policy.BlockedCount).NotTo(BeNil())
		Expect(*loop.Status.Policy.BlockedCount).To(Equal(int64(0)),
			"the observed count is still published as 0 — what changed is what the message claims about it")
	})

	It("an AlertThreshold record makes a non-zero count a lower bound (criterion 4)", func() {
		ns := t206Ns("t206-thresh")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t206thresh"
		audit := newF62Audit()
		uid := t206NewLoop(ns, name)
		r := t206Reconciler(audit)

		// The snapshot the Holder builds once the relay sees the real
		// AlertThreshold record (internal/alerts testdata): 40 counted blocks
		// and the engine's own announcement that it dropped further alerts.
		audit.Set(uid, alerts.Snapshot{
			Count: 40, Health: alerts.HealthHealthy,
			LatestTarget: "registry.npmjs.org", LatestAt: time.Now().UTC(),
			AlertThreshold: true, MaxAlertsPerSec: 10, DroppingAlertsInterval: 30,
		})
		loop := s5aReconcile(r, ns, name)
		cond := t206Blocks(loop)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue),
			"40 blocks were observed: True claims exactly the lower bound, as for a gap (ADR-0016 layer 2)")
		Expect(cond.Reason).To(Equal(policyBlocksObservedReason))
		Expect(cond.Message).To(ContainSubstring("at least 40 action(s) blocked"),
			"KubeArmor announced it dropped alerts, so 40 is a floor, not the total")
		Expect(cond.Message).To(ContainSubstring("AlertThreshold"),
			"the message names the engine's own record that makes the count a lower bound")
		Expect(loop.Status.Policy.BlockedCount).NotTo(BeNil())
		Expect(*loop.Status.Policy.BlockedCount).To(Equal(int64(40)))
	})

	It("an AlertThreshold record with 0 blocks is Unknown, not a trustworthy 0 (criterion 4)", func() {
		ns := t206Ns("t206-thresh0")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t206thresh0"
		audit := newF62Audit()
		uid := t206NewLoop(ns, name)
		r := t206Reconciler(audit)

		audit.Set(uid, alerts.Snapshot{
			Count: 0, Health: alerts.HealthHealthy,
			AlertThreshold: true, MaxAlertsPerSec: 10, DroppingAlertsInterval: 30,
		})
		loop := s5aReconcile(r, ns, name)
		cond := t206Blocks(loop)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionUnknown),
			"the engine dropped alerts: a 0 here cannot rule out refused actions, the same way a gap's 0 cannot")
		Expect(cond.Reason).To(Equal(alerts.ReasonAlertThreshold))
		// The count is CLEARED, never left at an untrustworthy 0 (I32).
		// Status.Policy may be nil entirely (nothing ever wrote a count) —
		// the degraded path leaves it nil too, so both shapes mean "no count".
		var count *int64
		if loop.Status.Policy != nil {
			count = loop.Status.Policy.BlockedCount
		}
		Expect(count).To(BeNil(),
			"the count is CLEARED, never left at an untrustworthy 0 (I32)")
		Expect(cond.Message).To(ContainSubstring("UNKNOWN"))
	})

	It("a healthy stream above 0 without an AlertThreshold stays exact (regression guard)", func() {
		ns := t206Ns("t206-exact")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "t206exact"
		audit := newF62Audit()
		uid := t206NewLoop(ns, name)
		r := t206Reconciler(audit)

		audit.Set(uid, alerts.Snapshot{
			Count: 9, Health: alerts.HealthHealthy,
			LatestTarget: "/etc/shadow", LatestAt: time.Now().UTC(),
		})
		loop := s5aReconcile(r, ns, name)
		cond := t206Blocks(loop)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Message).To(ContainSubstring("9 action(s) blocked"))
		Expect(cond.Message).NotTo(ContainSubstring("at least"),
			"without a gap or an AlertThreshold the count is exact; 'at least' would understate it")
		Expect(cond.Message).NotTo(ContainSubstring("AlertThreshold"))
	})
})
