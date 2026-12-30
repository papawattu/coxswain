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

// F62: the alert relay's blocked-action count reaches status.policy
// .blockedCount and the PolicyBlocked condition, and it never invents a number:
// an untrusted stream writes UNKNOWN (nil count), and "no news" writes nothing.
//
// The relay itself (following the engine's and the proxies' pod logs, the gap
// and replay rules, the Q4 lines) is specified in internal/alerts; these specs
// cover the RECONCILE's half of the seam — what the Loop object says.

package controller

import (
	"context"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
)

// f62Audit is a settable AuditReader: the relay's holder, without the streams.
type f62Audit struct {
	mu           sync.Mutex
	snaps        map[types.UID]alerts.Snapshot
	learnRecs    map[types.UID][]alerts.Record
	learnDropped map[types.UID]int64
	forgetUids   []types.UID
}

func newF62Audit() *f62Audit {
	return &f62Audit{
		snaps:        map[types.UID]alerts.Snapshot{},
		learnRecs:    map[types.UID][]alerts.Record{},
		learnDropped: map[types.UID]int64{},
	}
}

func (f *f62Audit) Set(uid types.UID, snap alerts.Snapshot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snaps[uid] = snap
}

func (f *f62Audit) Snapshot(uid types.UID) (alerts.Snapshot, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap, ok := f.snaps[uid]
	return snap, ok
}

// learnRecs is a settable LearnSummary per UID (D119 step 2).
// nil / absent = ok=false; non-nil slice = ok=true.
func (f *f62Audit) SetLearnSummary(uid types.UID, recs []alerts.Record, dropped int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.learnRecs[uid] = recs
	f.learnDropped[uid] = dropped
	if len(recs) == 0 {
		// An empty slice means "no summary at all" (ok=false), so clear it.
		delete(f.learnRecs, uid)
		delete(f.learnDropped, uid)
	}
}

func (f *f62Audit) LearnSummary(uid types.UID) ([]alerts.Record, int64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	recs, ok := f.learnRecs[uid]
	if !ok {
		return nil, 0, false
	}
	dropped := f.learnDropped[uid]
	return recs, dropped, true
}

// forgetUids records the UIDs Forget was called with (the envtest spec asserts
// the delete path calls it; D119 step 2).
func (f *f62Audit) Forget(uid types.UID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forgetUids = append(f.forgetUids, uid)
	delete(f.learnRecs, uid)
	delete(f.learnDropped, uid)
	delete(f.snaps, uid)
}

// SetLearnMode does nothing: the specs set the records that the fake returns.
func (f *f62Audit) SetLearnMode(types.UID, alerts.LearnMode) {}

func (f *f62Audit) ForgetUIDs() []types.UID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]types.UID(nil), f.forgetUids...)
}

var _ AuditReader = &f62Audit{}

var _ = Describe("F62: the blocked-action count is relayed into status", func() {
	ctx := context.Background()

	f62Ns := func(prefix string) string {
		ns := prefix + "-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		return ns
	}

	f62GetLoop := func(ns, name string) *coxv1alpha1.Loop {
		loop := &coxv1alpha1.Loop{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			Fail("get loop: " + err.Error())
		}
		return loop
	}

	// f62NewLoop creates a Loop and returns its UID (the count key).
	f62NewLoop := func(ns, name string) types.UID {
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       s5aLoopSpec(),
		})).To(Succeed())
		return f62GetLoop(ns, name).UID
	}

	f62Reconciler := func(audit AuditReader) *LoopReconciler {
		return &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			apiReader: k8sClient,
			Recorder:  record.NewFakeRecorder(64),
			Audit:     audit,
		}
	}

	f62Blocks := func(loop *coxv1alpha1.Loop) *metav1.Condition {
		for i := range loop.Status.Conditions {
			if loop.Status.Conditions[i].Type == PolicyBlockedCondition {
				return &loop.Status.Conditions[i]
			}
		}
		return nil
	}

	It("writes the count with a True condition, and updates it on the next reconcile (I43)", func() {
		ns := f62Ns("f62-count")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "f62count"
		audit := newF62Audit()
		uid := f62NewLoop(ns, name)
		r := f62Reconciler(audit)

		audit.Set(uid, alerts.Snapshot{
			Count: 2, Health: alerts.HealthHealthy,
			LatestTarget: "/etc/passwd", LatestAt: time.Now().UTC(),
		})
		loop := s5aReconcile(r, ns, name)
		Expect(loop.Status.Policy).NotTo(BeNil())
		Expect(loop.Status.Policy.BlockedCount).NotTo(BeNil())
		Expect(*loop.Status.Policy.BlockedCount).To(Equal(int64(2)))
		cond := f62Blocks(loop)
		Expect(cond).NotTo(BeNil(), "the PolicyBlocked condition must be written")
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(policyBlocksObservedReason))
		Expect(cond.Message).To(ContainSubstring("2 action(s) blocked"))
		Expect(cond.Message).To(ContainSubstring("/etc/passwd"),
			"the message says WHAT was bounced, not only how often")

		// The same Loop, a new count: an update, not a create-only write (I43).
		audit.Set(uid, alerts.Snapshot{
			Count: 3, Health: alerts.HealthHealthy,
			LatestTarget: "/root/.ssh/id_ed25519", LatestAt: time.Now().UTC(),
		})
		loop = s5aReconcile(r, ns, name)
		Expect(loop.Status.Policy.BlockedCount).NotTo(BeNil())
		Expect(*loop.Status.Policy.BlockedCount).To(Equal(int64(3)),
			"the second reconcile must UPDATE the count, not leave the first")
		Expect(f62Blocks(loop).Message).To(ContainSubstring("3 action(s) blocked"))
	})

	It("writes UNKNOWN and clears the count when the stream cannot be trusted and the count is 0 — never 0 (I32; ADR-0016 layer 2)", func() {
		ns := f62Ns("f62-unknown")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "f62unknown"
		audit := newF62Audit()
		uid := f62NewLoop(ns, name)
		r := f62Reconciler(audit)

		// The stream re-attached over a window it cannot prove (a real gap),
		// and nothing has been attributed to this Loop since: the evicted
		// window cannot be ruled out, so 0 is NOT claimable and the condition
		// is Unknown with the count cleared (I32).
		audit.Set(uid, alerts.Snapshot{Count: 0, Health: alerts.HealthGap, Reason: alerts.ReasonStreamGap})
		loop := s5aReconcile(r, ns, name)
		if loop.Status.Policy != nil {
			Expect(loop.Status.Policy.BlockedCount).To(BeNil(),
				"a gapped 0 must clear the count rather than publish 0 (a 'trustworthy 0' would be false)")
		}
		cond := f62Blocks(loop)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionUnknown))
		Expect(cond.Reason).To(Equal(alerts.ReasonStreamGap))
		Expect(cond.Message).To(ContainSubstring("UNKNOWN, not zero"))
	})

	It("keeps a gapped count >0 True as a lower bound across a real gap (ADR-0016 layer 2)", func() {
		ns := f62Ns("f62-gaplb")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "f62gaplb"
		audit := newF62Audit()
		uid := f62NewLoop(ns, name)
		r := f62Reconciler(audit)

		// A real count first, so the transition is observable.
		audit.Set(uid, alerts.Snapshot{Count: 4, Health: alerts.HealthHealthy, LatestTarget: "/a"})
		loop := s5aReconcile(r, ns, name)
		Expect(loop.Status.Policy.BlockedCount).NotTo(BeNil())
		Expect(f62Blocks(loop).Status).To(Equal(metav1.ConditionTrue))

		// The stream re-attached over a window it cannot prove (a real gap):
		// the observed 4 is a proven LOWER BOUND (a gap can only under-count),
		// so the condition stays True, the count is published, and the message
		// says "at least" plus the gap reason — the gap is surfaced, not
		// hidden behind Unknown (the T-65 fail-dead case).
		audit.Set(uid, alerts.Snapshot{Count: 4, Health: alerts.HealthGap, Reason: alerts.ReasonStreamGap, LatestTarget: "/a"})
		loop = s5aReconcile(r, ns, name)
		Expect(loop.Status.Policy.BlockedCount).NotTo(BeNil(),
			"the lower bound is published: hiding a proven >0 behind Unknown is the fail-dead defect")
		Expect(*loop.Status.Policy.BlockedCount).To(Equal(int64(4)))
		cond := f62Blocks(loop)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue),
			"an observed block is a proven block across a real gap")
		Expect(cond.Reason).To(Equal(policyBlocksObservedReason),
			"the True reason is BlocksObserved; the gap is surfaced in the message")
		Expect(cond.Message).To(ContainSubstring("at least 4"),
			"the count is rendered as a lower bound, not a fact")
		Expect(cond.Message).To(ContainSubstring("LOWER BOUND"),
			"the lower-bound nature is named in the message")
		Expect(cond.Message).To(ContainSubstring("the stream re-attached"),
			"the gap reason is surfaced in the message prose")
	})

	It("makes an unavailable count >0 a True lower bound too (the rule is uniform over degraded states)", func() {
		ns := f62Ns("f62-unavail")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "f62unavail"
		audit := newF62Audit()
		uid := f62NewLoop(ns, name)
		r := f62Reconciler(audit)

		// An engine death after an observed block must not stop hiding the
		// block: the count is a lower bound and the block is real.
		audit.Set(uid, alerts.Snapshot{Count: 2, Health: alerts.HealthUnavailable, Reason: alerts.ReasonStreamUnavailable})
		loop := s5aReconcile(r, ns, name)
		Expect(loop.Status.Policy.BlockedCount).NotTo(BeNil())
		Expect(*loop.Status.Policy.BlockedCount).To(Equal(int64(2)))
		cond := f62Blocks(loop)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(policyBlocksObservedReason))
		Expect(cond.Message).To(ContainSubstring("at least 2"))
		Expect(cond.Message).To(ContainSubstring("unavailable"),
			"the outage reason is surfaced in the message prose")
	})

	It("writes UNKNOWN with AuditStreamNoAlerts and names logPath=stdout (D111)", func() {
		ns := f62Ns("f62-noalerts")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "f62noalerts"
		audit := newF62Audit()
		uid := f62NewLoop(ns, name)
		r := f62Reconciler(audit)

		audit.Set(uid, alerts.Snapshot{Health: alerts.HealthUnavailable, Reason: alerts.ReasonNoAlerts})
		loop := s5aReconcile(r, ns, name)
		if loop.Status.Policy != nil {
			Expect(loop.Status.Policy.BlockedCount).To(BeNil(),
				"no engine line yet means the count is unknown, not zero")
		}
		cond := f62Blocks(loop)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionUnknown))
		Expect(cond.Reason).To(Equal(alerts.ReasonNoAlerts))
		Expect(cond.Message).To(ContainSubstring("logPath=stdout"))
	})

	It("writes nothing at all when the relay has no news for the Loop", func() {
		ns := f62Ns("f62-nonews")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "f62nonews"
		audit := newF62Audit()
		f62NewLoop(ns, name)
		r := f62Reconciler(audit)

		loop := s5aReconcile(r, ns, name)
		Expect(f62Blocks(loop)).To(BeNil(),
			"no stream has attached, so there is no condition — 'none yet' is not Unknown and not 0")
		if loop.Status.Policy != nil {
			Expect(loop.Status.Policy.BlockedCount).To(BeNil())
		}
	})

	It("never fails or pauses the Loop for a block (Q5)", func() {
		ns := f62Ns("f62-q5")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "f62q5"
		audit := newF62Audit()
		uid := f62NewLoop(ns, name)
		r := f62Reconciler(audit)

		s5aReconcile(r, ns, name)
		audit.Set(uid, alerts.Snapshot{Count: 9, Health: alerts.HealthHealthy, LatestTarget: "/etc/shadow"})
		after := s5aReconcile(r, ns, name)
		Expect(after.Status.Phase).NotTo(Equal(coxv1alpha1.LoopPhaseFailed),
			"a block is a fact about the agent's traffic, never a phase decision (ADR-0007 Q5)")
		Expect(after.Status.Policy).NotTo(BeNil())
		Expect(after.Status.Policy.BlockedCount).NotTo(BeNil())
		Expect(*after.Status.Policy.BlockedCount).To(Equal(int64(9)),
			"the block IS recorded — Q5 says it just never acts on the Loop")
		for _, c := range after.Status.Conditions {
			Expect(c.Type).NotTo(Equal(string(coxv1alpha1.LoopPhaseFailed)),
				"a block must not write a Failed condition")
			Expect(c.Type).NotTo(Equal(coxv1alpha1.PausedCondition),
				"a block must not pause the Loop")
		}
	})

	It("surfaces the unattributed alerts in the message (never a silently smaller count)", func() {
		ns := f62Ns("f62-unattr")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "f62unattr"
		audit := newF62Audit()
		uid := f62NewLoop(ns, name)
		r := f62Reconciler(audit)

		audit.Set(uid, alerts.Snapshot{Count: 0, Health: alerts.HealthHealthy, Unattributed: 3})
		loop := s5aReconcile(r, ns, name)
		cond := f62Blocks(loop)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Message).To(ContainSubstring("3 audit alert(s)"),
			"alerts the relay could not attribute are visible, so a missing label is not a quietly smaller count")
		Expect(loop.Status.Policy.BlockedCount).NotTo(BeNil())
		Expect(*loop.Status.Policy.BlockedCount).To(Equal(int64(0)),
			"0 is publishable here: the stream is healthy and the engine reported no block")
	})

	It("writes False/NoBlocksObserved, not True, when a healthy stream saw no block, and True once one arrives", func() {
		ns := f62Ns("f62-zero")
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "f62zero"
		audit := newF62Audit()
		uid := f62NewLoop(ns, name)
		r := f62Reconciler(audit)

		audit.Set(uid, alerts.Snapshot{Count: 0, Health: alerts.HealthHealthy})
		loop := s5aReconcile(r, ns, name)
		Expect(loop.Status.Policy).NotTo(BeNil())
		Expect(loop.Status.Policy.BlockedCount).NotTo(BeNil())
		Expect(*loop.Status.Policy.BlockedCount).To(Equal(int64(0)),
			"a healthy stream with no block is a trustworthy 0")
		cond := f62Blocks(loop)
		Expect(cond).NotTo(BeNil(), "a healthy stream is news: the condition is written")
		Expect(cond.Status).To(Equal(metav1.ConditionFalse),
			"PolicyBlocked=True with 0 blocks reads as a block that did not happen")
		Expect(cond.Reason).To(Equal(policyNoBlocksObservedReason))
		Expect(cond.Message).NotTo(ContainSubstring("0 action(s) blocked"))
		// T-206 criterion 1: the message says no block was REPORTED and that
		// KubeArmor does not report every refusal — never that nothing was
		// blocked (T-173: 40 refused DNS lookups read as the old wording).
		Expect(cond.Message).To(ContainSubstring("KubeArmor does not report every action"))

		By("the first block flips it to True/BlocksObserved")
		audit.Set(uid, alerts.Snapshot{
			Count: 1, Health: alerts.HealthHealthy,
			LatestTarget: "/etc/shadow", LatestAt: time.Now().UTC(),
		})
		loop = s5aReconcile(r, ns, name)
		Expect(*loop.Status.Policy.BlockedCount).To(Equal(int64(1)))
		cond = f62Blocks(loop)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(policyBlocksObservedReason))
		Expect(cond.Message).To(ContainSubstring("1 action(s) blocked"))
	})
})
