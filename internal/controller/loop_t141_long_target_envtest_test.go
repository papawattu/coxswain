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
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
	"github.com/papawattu/coxswain/internal/egress"
)

// T-141 (docs/specs/learn-summary-size.md, decision 6 and criterion 11): the
// agent chooses the target of a blocked action, so its length must not decide
// whether the Loop's status can be written.
var _ = Describe("T-141: a long target does not break the Loop's status", func() {
	const (
		targetBytes = 200_000
		// Written out here, so that a change of the limit fails this spec.
		maxShown = 512
		marker   = "...[cut]"
	)

	// t141Target sends a blocked record through the relay's decoder and
	// returns the target that the relay keeps.
	t141Target := func(target string) string {
		line, err := egress.AuditRecord{
			Time: time.Now().UTC().Format(time.RFC3339), Loop: "l", Namespace: "ns",
			Source: egress.Source, Action: "connect", Target: target,
			Verdict: "blocked", Detail: "reason=not-allowed",
		}.Marshal()
		Expect(err).NotTo(HaveOccurred())
		al, kind := alerts.ClassifyLine(line)
		Expect(kind).To(Equal(alerts.LineAlert))
		Expect(al.Blocked).To(BeTrue())
		Expect(json.Valid(line)).To(BeTrue())
		return al.Target
	}

	// t141Shown returns the part of the message that shows the target.
	t141Shown := func(message string) string {
		_, rest, found := strings.Cut(message, "; latest target ")
		Expect(found).To(BeTrue(), "the message names the latest target")
		shown, _, found := strings.Cut(rest, " at 20")
		Expect(found).To(BeTrue(), "the message gives the time of the latest target")
		return shown
	}

	DescribeTable("the status update succeeds and the message shows the start of the target",
		func(target string) {
			ctx := context.Background()
			ns, name := "t141-"+nowSuffix(), "t141"
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()
			loop := &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: s5aLoopSpec()}
			Expect(k8sClient.Create(ctx, loop)).To(Succeed())
			audit := newF62Audit()
			r := &LoopReconciler{
				CNIProber: testCNIProber(),
				Client:    k8sClient,
				Scheme:    k8sClient.Scheme(),
				apiReader: k8sClient,
				Recorder:  record.NewFakeRecorder(64),
				Audit:     audit,
			}
			Expect(len(target)).To(BeNumerically(">=", targetBytes))
			kept := t141Target(target)
			Expect(kept).To(Equal(target), "the relay keeps the target it received")

			// The same Loop, first with a healthy stream and then with a gap.
			for i, snap := range []alerts.Snapshot{
				{Health: alerts.HealthHealthy},
				{Health: alerts.HealthGap, Reason: alerts.ReasonStreamGap},
			} {
				snap.Count = int64(i + 1)
				snap.LatestTarget, snap.LatestAt = kept, time.Now().UTC()
				audit.Set(loop.UID, snap)
				got := s5aReconcile(r, ns, name)
				Expect(got.Status.Policy).NotTo(BeNil())
				Expect(got.Status.Policy.BlockedCount).To(HaveValue(Equal(snap.Count)))
				cond := apimeta.FindStatusCondition(got.Status.Conditions, PolicyBlockedCondition)
				Expect(cond).NotTo(BeNil())
				Expect(cond.Status).To(Equal(metav1.ConditionTrue))
				if snap.Health == alerts.HealthGap {
					Expect(cond.Message).To(ContainSubstring("LOWER BOUND"))
				}
				shown := t141Shown(cond.Message)
				Expect(len(shown)).To(BeNumerically("<=", maxShown))
				Expect(len(shown)).To(BeNumerically(">", maxShown-utf8.UTFMax), "no more is cut than needed")
				Expect(shown).To(HaveSuffix(marker))
				start := strings.TrimSuffix(shown, marker)
				Expect(target).To(HavePrefix(start))
				Expect(utf8.ValidString(start)).To(BeTrue(), "the cut is between characters")
			}
		},
		Entry("one-byte characters", strings.Repeat("a", targetBytes)),
		Entry("two-byte characters", "a"+strings.Repeat("é", targetBytes/2)),
		Entry("four-byte characters", "a"+strings.Repeat("😀", targetBytes/4)),
	)

	It("shows a target of 512 bytes in full", func() {
		target := strings.Repeat("a", maxShown)
		snap := alerts.Snapshot{Count: 1, LatestTarget: target, LatestAt: time.Now().UTC()}
		Expect(t141Shown(blockedActionsMessage(snap, visibilityState{}))).To(Equal(target))
		Expect(t141Shown(blockedLowerBoundMessage(snap, alerts.ReasonStreamGap))).To(Equal(target))
	})
})
