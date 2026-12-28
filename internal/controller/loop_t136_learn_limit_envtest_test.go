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
	"fmt"
	"io"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
	"github.com/papawattu/coxswain/internal/policy"
)

// t136Feed runs a real relay and holder. The specs write the audit lines of an
// egress proxy to its log stream.
type t136Feed struct {
	holder *alerts.Holder
	log    *io.PipeWriter
	next   time.Time
	sent   map[types.UID]int64
}

type t136Log struct{ r io.ReadCloser }

func (l t136Log) Follow(context.Context, string, string, string, *time.Time) (io.ReadCloser, error) {
	return l.r, nil
}

type t136Peers struct{}

func (t136Peers) Discover(context.Context) ([]alerts.Peer, error) {
	return []alerts.Peer{{Namespace: "t136", Pod: "egress", Container: "proxy", Kind: alerts.PeerProxy, Source: alerts.SourceEgress}}, nil
}

type t136Loops struct{}

func (t136Loops) PodLoop(context.Context, string, string) (string, string, bool) {
	return "", "", false
}

func (t136Loops) LoopUID(ctx context.Context, ns, name string) (types.UID, bool) {
	loop := &coxv1alpha1.Loop{}
	err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, loop)
	return loop.UID, err == nil
}

func t136StartFeed() *t136Feed {
	r, w := io.Pipe()
	f := &t136Feed{holder: alerts.NewHolder(), log: w, next: time.Now().UTC(), sent: map[types.UID]int64{}}
	relay := &alerts.Relay{Source: t136Log{r}, Discoverer: t136Peers{}, Attributor: t136Loops{}, Holder: f.holder, Interval: time.Hour, Retry: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(done)
		Expect(relay.Start(ctx)).To(Succeed())
	}()
	DeferCleanup(func() {
		cancel()
		_ = w.Close()
		<-done
	})
	return f
}

// send writes one blocked connect for each host and waits until the relay has
// counted them all. The count shows that a record arrived, whether the summary
// keeps it or not.
func (f *t136Feed) send(loop *coxv1alpha1.Loop, hosts ...string) {
	GinkgoHelper()
	for _, host := range hosts {
		f.next = f.next.Add(time.Millisecond)
		_, err := fmt.Fprintf(f.log, `{"time":%q,"loop":%q,"namespace":%q,"source":"egress-proxy","action":"connect","target":%q,"verdict":"blocked","detail":"reason=host-not-allowed, policy=abc"}`+"\n",
			f.next.Format(time.RFC3339Nano), loop.Name, loop.Namespace, host+":443")
		Expect(err).NotTo(HaveOccurred())
	}
	f.sent[loop.UID] += int64(len(hosts))
	Eventually(func() int64 {
		snap, _ := f.holder.Snapshot(loop.UID)
		return snap.Count
	}, "60s", "5ms").Should(Equal(f.sent[loop.UID]))
}

// kept returns how many records the holder has for the Loop.
func (f *t136Feed) kept(loop *coxv1alpha1.Loop) int {
	recs, _, _ := f.holder.LearnSummary(loop.UID)
	return len(recs)
}

// t136BigHosts returns n distinct hosts of 4 KiB, the size that an older proxy
// can still log.
func t136BigHosts(n int) []string {
	hosts := make([]string, n)
	for i := range hosts {
		hosts[i] = fmt.Sprintf("h%06d", i) + strings.Repeat("a", 4085)
	}
	return hosts
}

// t136Client fails the reads or the writes of the learn summary ConfigMaps
// while the flag is set.
type t136Client struct {
	client.Client
	failReads, failWrites bool
	// failRead fails only the nth read from now on (0 means none).
	failRead int
}

var errT136 = errors.New("t136: the API server is not available")

func (c *t136Client) isSummary(obj client.Object, name string) bool {
	_, ok := obj.(*corev1.ConfigMap)
	return ok && strings.HasSuffix(name, "-learn-summary")
}

func (c *t136Client) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c.isSummary(obj, key.Name) {
		c.failRead--
		if c.failReads || c.failRead == 0 {
			return errT136
		}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *t136Client) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if c.failWrites && c.isSummary(obj, obj.GetName()) {
		return errT136
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c *t136Client) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if c.failWrites && c.isSummary(obj, obj.GetName()) {
		return errT136
	}
	return c.Client.Update(ctx, obj, opts...)
}

var _ = Describe("T-136: the learn summary follows the policy and a finished Loop gives its share back", func() {
	ctx := context.Background()
	const policyName = "p"

	var (
		ns       string
		feed     *t136Feed
		api      *t136Client
		enforcer *fakeEnforcer
		recorder *record.FakeRecorder
		now      time.Time
		r        *LoopReconciler
	)

	BeforeEach(func() {
		ns = "t136-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})
		feed = t136StartFeed()
		api = &t136Client{Client: k8sClient}
		enforcer = &fakeEnforcer{enforcing: true}
		recorder = record.NewFakeRecorder(1024)
		now = time.Now()
		r = &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    api,
			Scheme:    k8sClient.Scheme(),
			apiReader: k8sClient,
			Recorder:  recorder,
			Audit:     feed.holder,
			Enforcer:  enforcer,
			ApplyEnforcementWritesFn: func(context.Context, *coxv1alpha1.Loop, policy.EffectivePolicy) error {
				return nil
			},
			now: func() metav1.Time { return metav1.NewTime(now) },
		}
	})

	// newLoop creates a Loop with its own policy.
	newLoop := func(name string, auditOnly bool) *coxv1alpha1.Loop {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &coxv1alpha1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name + policyName, Namespace: ns},
			Spec:       coxv1alpha1.AgentPolicySpec{Exec: []string{"/bin/sh"}, AuditOnly: auditOnly},
		})).To(Succeed())
		loop := &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: s5aLoopSpec()}
		loop.Spec.PolicyRefs = []string{name + policyName}
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		return loop
	}
	reconcileLoop := func(loop *coxv1alpha1.Loop) reconcile.Result {
		GinkgoHelper()
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(loop)})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	setPhase := func(loop *coxv1alpha1.Loop, phase coxv1alpha1.LoopPhase) {
		GinkgoHelper()
		fresh := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(loop), fresh)).To(Succeed())
		fresh.Status.Phase, fresh.Status.DesiredPhase = phase, phase
		Expect(k8sClient.Status().Update(ctx, fresh)).To(Succeed())
	}
	condition := func(loop *coxv1alpha1.Loop) string {
		GinkgoHelper()
		fresh := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(loop), fresh)).To(Succeed())
		c := apimeta.FindStatusCondition(fresh.Status.Conditions, string(PolicyEnforcedCondition))
		Expect(c).NotTo(BeNil())
		return string(c.Status) + "/" + c.Reason
	}
	droppedCount := func(loop *coxv1alpha1.Loop) string {
		GinkgoHelper()
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: learnSummaryCMName(loop.Name)}, cm)).To(Succeed())
		return cm.Data[learnSummaryDroppedKey]
	}
	// saved returns the hosts in the Loop's ConfigMap, or nil without one.
	saved := func(loop *coxv1alpha1.Loop) []string {
		GinkgoHelper()
		cm := &corev1.ConfigMap{}
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: learnSummaryCMName(loop.Name)}, cm)
		if apierrors.IsNotFound(err) {
			return nil
		}
		Expect(err).NotTo(HaveOccurred())
		hosts := []string{}
		for _, rec := range parseLearnRecords(cm.Data[learnSummaryRecordsKey]) {
			hosts = append(hosts, strings.TrimSuffix(rec.Target, ":443"))
		}
		return hosts
	}

	// Criterion 8. Mutation (g): the condition decides the mode -> the records
	// of the engine problem are lost.
	It("keeps the records from before the first reconcile and collects during an engine problem", func() {
		loop := newLoop("start", true)
		feed.send(loop, "early")
		reconcileLoop(loop)
		Expect(saved(loop)).To(ConsistOf("early"))
		Expect(condition(loop)).To(Equal("False/AuditOnly"))

		enforcer.enforcing, enforcer.reason = false, "EngineUnavailable"
		reconcileLoop(loop)
		Expect(condition(loop)).To(Equal("False/EngineUnavailable"))
		feed.send(loop, "during")
		reconcileLoop(loop)
		Expect(feed.kept(loop)).To(Equal(2))
		Expect(saved(loop)).To(ConsistOf("early", "during"), "the policy decides, so saving goes on too")

		enforcer.enforcing, enforcer.reason = true, ""
		reconcileLoop(loop)
		Expect(condition(loop)).To(Equal("False/AuditOnly"))
		feed.send(loop, "after")
		reconcileLoop(loop)
		Expect(saved(loop)).To(ConsistOf("early", "during", "after"))
	})

	// Criterion 9. Mutation (f): Loops outside learn mode keep records -> fails.
	It("keeps nothing for a Loop outside learn mode, and starts when its policy changes to learn mode", func() {
		loop := newLoop("other", false)
		feed.send(loop, "early")
		Expect(feed.kept(loop)).To(Equal(1), "the mode is not known yet")
		reconcileLoop(loop)
		Expect(condition(loop)).To(Equal("True/Enforcing"))
		Expect(feed.kept(loop)).To(BeZero())
		feed.send(loop, "enforced")
		Expect(feed.kept(loop)).To(BeZero())

		r.AllowUnenforced = true
		enforcer.enforcing, enforcer.reason = false, "EnforcementUnverified"
		reconcileLoop(loop)
		Expect(condition(loop)).To(HavePrefix("Unknown/"))
		feed.send(loop, "unknown")
		Expect(feed.kept(loop)).To(BeZero())
		Expect(saved(loop)).To(BeNil())

		pol := &coxv1alpha1.AgentPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "other" + policyName}, pol)).To(Succeed())
		pol.Spec.AuditOnly = true
		Expect(k8sClient.Update(ctx, pol)).To(Succeed())
		reconcileLoop(loop)
		feed.send(loop, "learned")
		reconcileLoop(loop)
		Expect(saved(loop)).To(ConsistOf("learned"))

		By("and frees the records again when the policy leaves learn mode")
		pol.Spec.AuditOnly = false
		Expect(k8sClient.Update(ctx, pol)).To(Succeed())
		reconcileLoop(loop)
		Expect(feed.kept(loop)).To(BeZero())
	})

	// Decision 7. Mutation (h): a finished Loop keeps its share -> fails.
	It("saves and frees a finished Loop after 60 seconds, and a retried Loop starts empty", func() {
		loop := newLoop("done", true)
		feed.send(loop, "work")
		reconcileLoop(loop)
		setPhase(loop, coxv1alpha1.LoopPhaseFailed)
		reconcileLoop(loop)
		now = now.Add(59 * time.Second)
		feed.send(loop, "late")
		res := reconcileLoop(loop)
		Expect(feed.kept(loop)).To(Equal(2), "late lines can still arrive")
		Expect(res.RequeueAfter).To(And(BeNumerically(">", 0), BeNumerically("<=", time.Second)),
			"nothing else reconciles a finished Loop again")

		now = now.Add(2 * time.Second)
		reconcileLoop(loop)
		Expect(saved(loop)).To(ConsistOf("work", "late"))
		Expect(feed.kept(loop)).To(BeZero())
		feed.send(loop, "too-late")
		res = reconcileLoop(loop)
		Expect(feed.kept(loop)).To(BeZero(), "a finished Loop does not collect again")
		Expect(res.RequeueAfter).To(BeZero(), "a finished Loop goes quiet (T-71)")

		setPhase(loop, coxv1alpha1.LoopPhaseImplementing)
		reconcileLoop(loop)
		Expect(feed.kept(loop)).To(BeZero(), "the retried Loop starts with an empty summary")
		feed.send(loop, "retried")
		reconcileLoop(loop)
		Expect(saved(loop)).To(ConsistOf("work", "late", "retried"))
	})

	DescribeTable("keeps a finished Loop's records while the save fails, and frees them after a later save",
		func(fail func(bool)) {
			loop := newLoop("unsaved", true)
			feed.send(loop, "first")
			reconcileLoop(loop)
			Expect(saved(loop)).To(ConsistOf("first"))
			feed.send(loop, "second")
			setPhase(loop, coxv1alpha1.LoopPhaseSucceeded)
			fail(true)
			reconcileLoop(loop)
			now = now.Add(61 * time.Second)
			drainRecorderEvents(recorder)
			res := reconcileLoop(loop)
			Expect(feed.kept(loop)).To(Equal(2))
			Expect(countRecorderEvents(recorder, "LearnSummaryWriteFailed")).To(Equal(1))
			Expect(res.RequeueAfter).To(And(BeNumerically(">", 0), BeNumerically("<=", time.Minute)), "the save is tried again")

			fail(false)
			reconcileLoop(loop)
			Expect(saved(loop)).To(ConsistOf("first", "second"))
			Expect(feed.kept(loop)).To(BeZero())
		},
		Entry("the write fails", func(on bool) { api.failWrites = on }),
		Entry("the read fails", func(on bool) { api.failReads = on }),
	)

	It("does not lose saved records when one read fails", func() {
		loop := newLoop("blip", true)
		feed.send(loop, "old")
		setPhase(loop, coxv1alpha1.LoopPhaseFailed)
		reconcileLoop(loop)
		now = now.Add(61 * time.Second)
		reconcileLoop(loop)
		setPhase(loop, coxv1alpha1.LoopPhaseImplementing)
		reconcileLoop(loop)
		Expect(feed.kept(loop)).To(BeZero(), "only the ConfigMap has the old record")

		feed.send(loop, "new")
		for n := 1; n <= 3; n++ {
			api.failRead = n
			reconcileLoop(loop)
			Expect(api.failRead).To(BeNumerically("<=", 0), "read %d happened", n)
			Expect(saved(loop)).To(ContainElement("old"), "after read %d failed", n)
		}
		reconcileLoop(loop)
		Expect(saved(loop)).To(ConsistOf("old", "new"))
	})

	It("frees a finished Loop's records when another object owns the ConfigMap's name", func() {
		loop := newLoop("foreign", true)
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: learnSummaryCMName(loop.Name), Namespace: ns},
			Data:       map[string]string{"owner": "someone else"},
		})).To(Succeed())
		feed.send(loop, "work")
		reconcileLoop(loop)
		Expect(feed.kept(loop)).To(Equal(1), "a running Loop keeps its records")
		setPhase(loop, coxv1alpha1.LoopPhaseFailed)
		reconcileLoop(loop)
		now = now.Add(61 * time.Second)
		reconcileLoop(loop)
		Expect(feed.kept(loop)).To(BeZero())
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: learnSummaryCMName(loop.Name)}, cm)).To(Succeed())
		Expect(cm.Data).To(Equal(map[string]string{"owner": "someone else"}))
	})

	It("frees a finished Loop's records when its policy is gone", func() {
		loop := newLoop("held", true)
		feed.send(loop, "work")
		reconcileLoop(loop)
		setPhase(loop, coxv1alpha1.LoopPhaseFailed)
		Expect(k8sClient.Delete(ctx, &coxv1alpha1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "held" + policyName, Namespace: ns},
		})).To(Succeed())
		reconcileLoop(loop)
		now = now.Add(61 * time.Second)
		reconcileLoop(loop)
		Expect(saved(loop)).To(ConsistOf("work"))
		Expect(feed.kept(loop)).To(BeZero())
	})

	// The spec above has no MemoryWriteDone condition, so it takes the other
	// branch of terminalHoldResult. Mutation: the quiescent branch does not call
	// settleLearnSummary -> the finished Loop keeps its share.
	It("frees a finished Loop's records when its policy is deleted after the memory outcome is recorded (T-162)", func() {
		loop := newLoop("quiet", true)
		feed.send(loop, "work")
		reconcileLoop(loop)
		setPhase(loop, coxv1alpha1.LoopPhaseFailed)
		reconcileLoop(loop)
		fresh := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(loop), fresh)).To(Succeed())
		Expect(memoryOutcomeRecorded(fresh)).To(BeTrue(), "the operator set MemoryWriteDone")
		Expect(terminalQuiescent(fresh)).To(BeTrue())
		Expect(feed.kept(loop)).To(Equal(1), "late lines can still arrive")

		Expect(k8sClient.Delete(ctx, &coxv1alpha1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "quiet" + policyName, Namespace: ns},
		})).To(Succeed())
		feed.send(loop, "late")
		held := reconcileLoop(loop)
		now = now.Add(61 * time.Second)
		last := reconcileLoop(loop)
		Expect(feed.kept(loop)).To(BeZero(), "the finished Loop gives its share back")
		Expect(saved(loop)).To(ConsistOf("work", "late"))
		Expect(held.RequeueAfter).To(And(BeNumerically(">", 0), BeNumerically("<=", learnSettleDelay)),
			"nothing else reconciles a held finished Loop again")
		Expect(last.RequeueAfter).To(BeZero(), "a finished Loop goes quiet (T-71)")
	})

	It("does not collect the late records of a deleted Loop", func() {
		loop := newLoop("deleted", true)
		feed.send(loop, "work")
		reconcileLoop(loop)
		Expect(k8sClient.Delete(ctx, loop)).To(Succeed())
		reconcileLoop(loop)
		feed.sent[loop.UID] = 0 // the snapshot is gone too
		feed.send(loop, "late")
		Expect(feed.kept(loop)).To(BeZero())
	})

	// Criterion 15, and the summary of a Loop that gets no room.
	It("gives the share of three finished Loops to a fourth", func() {
		By("a fourth Loop finishes with a saved record")
		fourth := newLoop("fourth", true)
		feed.send(fourth, "old")
		setPhase(fourth, coxv1alpha1.LoopPhaseFailed)
		reconcileLoop(fourth)
		now = now.Add(61 * time.Second)
		reconcileLoop(fourth)
		Expect(saved(fourth)).To(ConsistOf("old"))
		Expect(feed.kept(fourth)).To(BeZero())

		By("three other Loops fill the 24 MiB")
		const each = 1700 // more 4 KiB hosts than 8 MiB holds
		hosts := t136BigHosts(each)
		full := make([]*coxv1alpha1.Loop, 3)
		for i := range full {
			full[i] = newLoop(fmt.Sprintf("full%d", i), true)
			feed.send(full[i], hosts...)
			reconcileLoop(full[i])
		}
		room := feed.kept(full[0])
		Expect(room).To(BeNumerically("<", each), "8 MiB is full")

		// Longer than the few KiB that the three Loops could not use.
		noRoom := strings.Repeat("b", 100<<10)
		By("the fourth Loop is retried: its saved record stays, and the drop is counted")
		setPhase(fourth, coxv1alpha1.LoopPhaseImplementing)
		reconcileLoop(fourth)
		feed.send(fourth, noRoom)
		reconcileLoop(fourth)
		Expect(feed.kept(fourth)).To(BeZero(), "24 MiB is full")
		Expect(saved(fourth)).To(ConsistOf("old"))
		Expect(droppedCount(fourth)).To(Equal("1"))

		By("a new Loop without room gets a ConfigMap with only the dropped count")
		fifth := newLoop("fifth", true)
		reconcileLoop(fifth)
		Expect(saved(fifth)).To(BeNil(), "no records and no drops: no ConfigMap")
		feed.send(fifth, noRoom)
		reconcileLoop(fifth)
		Expect(saved(fifth)).To(And(BeEmpty(), Not(BeNil())))
		Expect(droppedCount(fifth)).To(Equal("1"))

		By("the three Loops finish")

		for _, loop := range full {
			setPhase(loop, coxv1alpha1.LoopPhaseSucceeded)
			reconcileLoop(loop)
		}
		now = now.Add(61 * time.Second)
		for _, loop := range full {
			reconcileLoop(loop)
			Expect(saved(loop)).NotTo(BeEmpty())
			Expect(feed.kept(loop)).To(BeZero())
		}
		feed.send(fourth, hosts...)
		Expect(feed.kept(fourth)).To(BeNumerically("~", room, 1), "the fourth Loop has the full 8 MiB")
	})
})
