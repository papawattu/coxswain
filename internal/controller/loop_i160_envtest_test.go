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

// I160 (R41): a transition-gated Warning must fire exactly once per observed
// transition, even when the pass that emitted it errors before the final
// status write. The failure mode (docs/REVIEW-PHASE1-R41.md, I160): the
// surface sets the condition IN MEMORY and fires the Warning, the pass then
// errors before the shared trailing write, the condition is lost — so the
// next pass re-observes the transition and re-fires the Warning on every
// retry of a Loop that keeps failing.
//
// The fix (docs/specs/i160-transition-gated-warnings-once.md, option b):
// Reconcile snapshots the conditions before the surfaces run and, on every
// return that happens before the shared final write (finalWriteDone still
// false), persists the conditions that actually changed
// (persistChangedConditions). The transition gate on the next pass then
// reads the persisted condition and does not re-fire.
//
// The three transition-gated surfaces each get a spec:
//   - F92 (AC1): PolicyEnforced=Unknown/EngineUnavailable + the tolerated
//     missing-CRD write error, the pass errors at the sandbox bootstrap.
//   - F84 (AC2): ModelProxyNotReady=True, the pass errors at the sandbox
//     bootstrap (an injected Sandbox create failure).
//   - F56 (AC3): RunnerAvailable=False/RunnerImageUnset, the pass errors at
//     the policy pass (an injected Forbidden enforcement write).
// Each spec asserts: the pass errors (the retry semantics are unchanged), the
// Warning fired exactly once, the condition is persisted on the object
// DESPITE the error, the next errored pass does not re-fire, and — the
// zero-emission control (AC5) — the same shape on a pass that does not error
// emits zero Warnings with the condition still as observed.
//
// AC4: the two specs that use the bootstrap error site (F92, F84) and the one
// that uses the policy-pass error site (F56) cover two distinct early-return
// sites between the surface and the write (applyEffectivePolicyAndConditions'
// return and b2GatedBootstrap's return).
// AC6(i): the F56 spec counts the Loop status writes — an errored pass with
// NO condition change performs zero status writes.
// AC6(ii): the foreign-Kapt spec counts the Loop status writes — the
// self-persisting foreign-Kapt branch is not written a second time by the
// shared persist.

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/engine"
	"github.com/papawattu/coxswain/internal/policy"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

var _ = Describe("I160: a transition-gated Warning survives an errored pass exactly once", func() {
	ctx := context.Background()

	i160Ns := func(prefix string) string {
		ns := prefix + "-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		return ns
	}
	i160DeleteNS := func(ns string) {
		_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	}

	i160Reconcile := func(r *LoopReconciler, ns, name string) error {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		return err
	}

	i160Get := func(ns, name string) *coxv1alpha1.Loop {
		got := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, got)).To(Succeed())
		return got
	}

	i160Condition := func(loop *coxv1alpha1.Loop, condType string) *metav1.Condition {
		for i := range loop.Status.Conditions {
			if loop.Status.Conditions[i].Type == condType {
				return &loop.Status.Conditions[i]
			}
		}
		return nil
	}

	// i160Events drains the recorder and keeps only the events for the given
	// reason (the FakeRecorder strings are "<type> <reason> <message>").
	i160Events := func(rec *record.FakeRecorder, reason string) []string {
		var out []string
		for _, e := range drainEvents(rec) {
			if strings.Contains(e, " "+reason+" ") {
				out = append(out, e)
			}
		}
		return out
	}

	It("F92: a pass that errors at the bootstrap fires the PolicyEnforcementUnavailable Warning exactly once (AC1)", func() {
		// The write error is the TOLERATED missing-CRD shape (the condition
		// half still runs and records the observation), and the pass then
		// errors at the sandbox bootstrap (an injected Sandbox create
		// failure) — before the shared trailing write.
		ns := i160Ns("i160-f92")
		defer i160DeleteNS(ns)
		rec := record.NewFakeRecorder(64)
		r := &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    newI160SandboxCreateFailClient(k8sClient, 2),
			Scheme:    k8sClient.Scheme(),
			apiReader: k8sClient,
			Recorder:  rec,
			Enforcer:  &fakeEnforcer{enforcing: false, reason: engine.ReasonEngineUnavailable},
			ApplyEnforcementWritesFn: func(context.Context, *coxv1alpha1.Loop, policy.EffectivePolicy) error {
				return i160NoMatch()
			},
		}
		name := "i160f92"
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      loopGoal,
				Workspace: testWorkspace(),
				Verify:    coxv1alpha1.VerifyConfig{AcceptanceChecks: []string{loopCheckCmd}},
			},
		})).To(Succeed())

		By("pass 1: the tolerated no-match falls through to the condition half (the Warning fires once), and the pass then errors at the bootstrap")
		Expect(i160Reconcile(r, ns, name)).To(HaveOccurred(),
			"the injected Sandbox create failure must propagate (the no-match itself is tolerated)")
		Expect(i160Events(rec, "PolicyEnforcementUnavailable")).To(HaveLen(1),
			"one F92 Warning on the transition, despite the later error")

		By("the condition is persisted despite the error")
		cond := i160Condition(i160Get(ns, name), "PolicyEnforced")
		Expect(cond).NotTo(BeNil(), "the condition must be on the object, not lost with the errored pass")
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(engine.ReasonEngineUnavailable))

		By("pass 2 (same error): the gate reads the persisted condition — no re-fire")
		Expect(i160Reconcile(r, ns, name)).To(HaveOccurred())
		Expect(i160Events(rec, "PolicyEnforcementUnavailable")).To(BeEmpty(),
			"the transition already happened: no second Warning (the R41 failure mode)")

		By("zero-emission control (AC5): the bootstrap succeeds (the CRD is still missing) — zero Warnings")
		Expect(i160Reconcile(r, ns, name)).NotTo(HaveOccurred())
		Expect(i160Events(rec, "PolicyEnforcementUnavailable")).To(BeEmpty())
		cond = i160Condition(i160Get(ns, name), "PolicyEnforced")
		Expect(cond.Reason).To(Equal(engine.ReasonEngineUnavailable),
			"the condition moves as observed (the CRD is still missing)")
	})

	It("F84: a pass that errors at the bootstrap fires the ModelProxyNotReady Warning exactly once (AC2)", func() {
		ns := i160Ns("i160-f84")
		defer i160DeleteNS(ns)
		rec := record.NewFakeRecorder(64)
		r := &LoopReconciler{
			CNIProber:       testCNIProber(),
			Client:          newI160SandboxCreateFailClient(k8sClient, 2),
			Scheme:          k8sClient.Scheme(),
			apiReader:       k8sClient,
			Recorder:        rec,
			AllowUnenforced: true, // no D30 hold: the F84 model-proxy gate is what this spec targets
		}
		name := "i160f84"
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      "i160 f84",
				Workspace: testWorkspace(),
				Agent: coxv1alpha1.AgentConfig{
					Image:             runnerImage,
					Model:             testModel,
					EndpointSecretRef: "i160-model-cred",
					ModelEndpoint:     "model.example.com:443",
				},
			},
		})).To(Succeed())

		By("pass 1: the F84 surface fires in the sandbox mutate, the Warning fires once, and the pass errors at the sandbox bootstrap")
		Expect(i160Reconcile(r, ns, name)).To(HaveOccurred(),
			"the injected Sandbox create failure must propagate")
		Expect(i160Events(rec, "ModelProxyNotReady")).To(HaveLen(1),
			"one Warning on the transition, despite the error")

		By("the condition is persisted despite the error (stable message, F84c)")
		cond := i160Condition(i160Get(ns, name), "ModelProxyNotReady")
		Expect(cond).NotTo(BeNil(), "the condition must be on the object, not lost with the errored pass")
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal("ModelProxyNotReady"))
		Expect(cond.Message).To(ContainSubstring("it does not exist yet"),
			"the stable read-error shape (F84c), not the raw error detail")

		By("pass 2 (same error): the gate reads the persisted condition — no re-fire")
		Expect(i160Reconcile(r, ns, name)).To(HaveOccurred())
		Expect(i160Events(rec, "ModelProxyNotReady")).To(BeEmpty(),
			"the transition already happened: no second Warning (the R41 failure mode)")

		By("zero-emission control (AC5): the create succeeds — zero Warnings")
		Expect(i160Reconcile(r, ns, name)).NotTo(HaveOccurred())
		Expect(i160Events(rec, "ModelProxyNotReady")).To(BeEmpty())
		cond = i160Condition(i160Get(ns, name), "ModelProxyNotReady")
		Expect(cond.Status).To(Equal(metav1.ConditionTrue),
			"still held (no proxy pod in envtest) — the condition moves as observed")
	})

	It("F56: a pass that errors at the policy pass fires the RunnerUnavailable Warning exactly once (AC3, AC6(i))", func() {
		// The write error is a plain Forbidden (NOT the CRD-absent shape, so
		// the policy pass returns the error), AFTER the F56 surface has set
		// RunnerAvailable=False in memory and fired the Warning.
		ns := i160Ns("i160-f56")
		defer i160DeleteNS(ns)
		rec := record.NewFakeRecorder(64)
		var statusWrites int64
		name := "i160f56"
		r := &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    newI160StatusCountingClient(k8sClient, &statusWrites),
			Scheme:    k8sClient.Scheme(),
			apiReader: k8sClient,
			Recorder:  rec,
			Enforcer:  &fakeEnforcer{enforcing: true},
			ApplyEnforcementWritesFn: func(context.Context, *coxv1alpha1.Loop, policy.EffectivePolicy) error {
				return apierrors.NewForbidden(
					schema.GroupResource{Group: "security.kubearmor.com", Resource: "kubearmorpolicies"},
					name,
					fmt.Errorf("injected: the enforcement write is Forbidden (I160 F56 spec)"))
			},
		}
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      loopGoal,
				Workspace: testWorkspace(),
				Agent:     coxv1alpha1.AgentConfig{Image: ""},
			},
		})).To(Succeed())

		By("pass 1: the F56 surface fires the Warning once, and the pass errors at the policy pass")
		Expect(i160Reconcile(r, ns, name)).To(HaveOccurred(),
			"the injected Forbidden must propagate (the retry semantics are unchanged)")
		Expect(i160Events(rec, "RunnerUnavailable")).To(HaveLen(1),
			"one Warning on the transition, despite the error")

		By("the degraded-runner condition is persisted despite the error")
		cond := i160Condition(i160Get(ns, name), "RunnerAvailable")
		Expect(cond).NotTo(BeNil(), "the condition must be on the object, not lost with the errored pass")
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("RunnerImageUnset"))
		Expect(atomic.LoadInt64(&statusWrites)).To(Equal(int64(1)),
			"the deferred persist wrote the changed conditions once — the errored pass's only status write")

		By("pass 2 (same error): no re-fire and no condition change — zero status writes (AC6(i))")
		writesBefore := atomic.LoadInt64(&statusWrites)
		Expect(i160Reconcile(r, ns, name)).To(HaveOccurred())
		Expect(i160Events(rec, "RunnerUnavailable")).To(BeEmpty(),
			"the transition already happened: no second Warning (the R41 failure mode)")
		Expect(atomic.LoadInt64(&statusWrites)).To(Equal(writesBefore),
			"no condition change on this pass → zero extra status writes (no churn)")

		By("zero-emission control (AC5): the policy pass succeeds — zero Warnings")
		r.ApplyEnforcementWritesFn = nil
		Expect(i160Reconcile(r, ns, name)).NotTo(HaveOccurred())
		Expect(i160Events(rec, "RunnerUnavailable")).To(BeEmpty())
		cond = i160Condition(i160Get(ns, name), "RunnerAvailable")
		Expect(cond.Status).To(Equal(metav1.ConditionFalse), "the condition moves as observed (still the degraded shape)")
		Expect(atomic.LoadInt64(&statusWrites)).To(Equal(int64(2)),
			"exactly one trailing write on the successful pass: one deferred persist + one shared final write, no double write")
	})

	It("AC6(ii): the self-persisting foreign-Kapt branch is not written a second time by the shared persist", func() {
		// The foreign-Kapt branch persists its own KubeArmorPolicyConflict
		// condition (the pre-existing behaviour) and the pass continues; the
		// shared trailing write then persists the rest. The total is the
		// PRE-FIX count: the shared persist adds nothing (on a successful
		// pass finalWriteDone is true; on an errored pass its fresh-Get check
		// sees what the self-persisting path already wrote and adds no
		// second write for it).
		ns := i160Ns("i160-kapt")
		defer i160DeleteNS(ns)
		rec := record.NewFakeRecorder(64)
		var statusWrites int64
		r := &LoopReconciler{
			CNIProber: testCNIProber(),
			Client:    newI160StatusCountingClient(k8sClient, &statusWrites),
			Scheme:    k8sClient.Scheme(),
			apiReader: k8sClient,
			Recorder:  rec,
			Enforcer:  &fakeEnforcer{enforcing: true},
			ApplyEnforcementWritesFn: func(_ context.Context, loop *coxv1alpha1.Loop, _ policy.EffectivePolicy) error {
				// The errForeignKapt sentinel, wrapped the way
				// createOrUpdateKapt wraps it (errors.Is must match).
				return fmt.Errorf("KubeArmorPolicy %s/%s: %w", loop.Namespace, loop.Name, engine.ErrForeignKapt)
			},
		}
		name := "i160kapt"
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      loopGoal,
				Workspace: testWorkspace(),
				Verify:    coxv1alpha1.VerifyConfig{AcceptanceChecks: []string{loopCheckCmd}},
			},
		})).To(Succeed())

		By("the pass: the foreign-Kapt branch self-persists, the pass continues and the shared trailing write runs")
		Expect(i160Reconcile(r, ns, name)).NotTo(HaveOccurred(),
			"a foreign Kapt is a HOLD (the sandbox goes Suspended), not an error")
		Expect(atomic.LoadInt64(&statusWrites)).To(Equal(int64(2)),
			"the pre-fix count: the foreign-Kapt self-persist + the shared trailing write — a third write would be the shared persist's double write")

		By("both the self-persisted condition and the condition-half observation are on the object")
		got := i160Get(ns, name)
		conflict := i160Condition(got, "KubeArmorPolicyConflict")
		Expect(conflict).NotTo(BeNil())
		Expect(conflict.Status).To(Equal(metav1.ConditionTrue))
		Expect(conflict.Reason).To(Equal("ForeignKubeArmorPolicy"))
		enforced := i160Condition(got, "PolicyEnforced")
		Expect(enforced).NotTo(BeNil())
		Expect(enforced.Status).To(Equal(metav1.ConditionTrue),
			"the condition half ran after the self-persist (the enforcer is enforcing)")
	})
})

// i160NoMatch is the error the enforcer returns when the KubeArmorPolicy CRD
// is absent (NoKindMatchError from the client's RESTMapper, wrapped with %w).
// meta.IsNoMatchError must see through the wrap — the tolerated F92 shape.
func i160NoMatch() error {
	return fmt.Errorf("get KubeArmorPolicy coxswain-i160: %w", &apimeta.NoKindMatchError{
		GroupKind: schema.GroupKind{Group: "security.kubearmor.com", Kind: "KubeArmorPolicy"},
	})
}

// i160SandboxCreateFailClient makes the first n Sandbox CREATE calls fail with
// a plain error; every other call (reads, other kinds) passes through to the
// inner client. It implements client.Client by delegation
// (interceptor.NewClient needs a WithWatch, which the envtest plain client
// does not provide — the b1CreateFailClient idiom).
type i160SandboxCreateFailClient struct {
	inner client.Client
	left  int32
}

func newI160SandboxCreateFailClient(inner client.Client, n int) client.Client {
	return &i160SandboxCreateFailClient{inner: inner, left: int32(n)}
}

func (c *i160SandboxCreateFailClient) isSandboxCreate(obj client.Object) bool {
	if _, ok := obj.(*sandboxv1beta1.Sandbox); ok {
		return true
	}
	return false
}

func (c *i160SandboxCreateFailClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if c.isSandboxCreate(obj) {
		left := atomic.AddInt32(&c.left, -1)
		if left >= 0 {
			return fmt.Errorf("injected: Sandbox create fails (i160SandboxCreateFailClient)")
		}
	}
	return c.inner.Create(ctx, obj, opts...)
}

// The remaining client.Client methods delegate (pass-through).

func (c *i160SandboxCreateFailClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.inner.Get(ctx, key, obj, opts...)
}

func (c *i160SandboxCreateFailClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return c.inner.List(ctx, list, opts...)
}

func (c *i160SandboxCreateFailClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	return c.inner.Delete(ctx, obj, opts...)
}

func (c *i160SandboxCreateFailClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	return c.inner.Update(ctx, obj, opts...)
}

func (c *i160SandboxCreateFailClient) Patch(ctx context.Context, obj client.Object, data client.Patch, opts ...client.PatchOption) error {
	return c.inner.Patch(ctx, obj, data, opts...)
}

func (c *i160SandboxCreateFailClient) DeleteAllOf(ctx context.Context, obj client.Object, opts ...client.DeleteAllOfOption) error {
	return c.inner.DeleteAllOf(ctx, obj, opts...)
}

func (c *i160SandboxCreateFailClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	return c.inner.Apply(ctx, obj, opts...)
}

func (c *i160SandboxCreateFailClient) Status() client.SubResourceWriter {
	return c.inner.Status()
}

func (c *i160SandboxCreateFailClient) SubResource(subResource string) client.SubResourceClient {
	return c.inner.SubResource(subResource)
}

// Watch delegates (the envtest client provides it); it also satisfies
// client.WithWatch, so this wrapper can be used anywhere a plain Client is.
func (c *i160SandboxCreateFailClient) Watch(ctx context.Context, obj client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
	inner, ok := c.inner.(interface {
		Watch(ctx context.Context, obj client.ObjectList, opts ...client.ListOption) (watch.Interface, error)
	})
	if !ok {
		panic("i160SandboxCreateFailClient: inner client does not support Watch")
	}
	return inner.Watch(ctx, obj, opts...)
}

func (c *i160SandboxCreateFailClient) GroupVersionKindFor(obj runtime.Object) (schema.GroupVersionKind, error) {
	return c.inner.GroupVersionKindFor(obj)
}

func (c *i160SandboxCreateFailClient) Scheme() *runtime.Scheme {
	return c.inner.Scheme()
}

func (c *i160SandboxCreateFailClient) RESTMapper() apimeta.RESTMapper {
	return c.inner.RESTMapper()
}

func (c *i160SandboxCreateFailClient) IsObjectNamespaced(obj runtime.Object) (bool, error) {
	return c.inner.IsObjectNamespaced(obj)
}

// compile-time check.
var _ client.WithWatch = (*i160SandboxCreateFailClient)(nil)

// i160StatusCountingClient counts the Loop Status().Update calls (AC6: prove
// the shared persist does no extra write and no double write). Everything
// else passes through to the inner client.
type i160StatusCountingClient struct {
	inner client.Client
	count *int64
}

func newI160StatusCountingClient(inner client.Client, count *int64) client.Client {
	return &i160StatusCountingClient{inner: inner, count: count}
}

func (c *i160StatusCountingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.inner.Get(ctx, key, obj, opts...)
}

func (c *i160StatusCountingClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return c.inner.List(ctx, list, opts...)
}

func (c *i160StatusCountingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	return c.inner.Create(ctx, obj, opts...)
}

func (c *i160StatusCountingClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	return c.inner.Delete(ctx, obj, opts...)
}

func (c *i160StatusCountingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	return c.inner.Update(ctx, obj, opts...)
}

func (c *i160StatusCountingClient) Patch(ctx context.Context, obj client.Object, data client.Patch, opts ...client.PatchOption) error {
	return c.inner.Patch(ctx, obj, data, opts...)
}

func (c *i160StatusCountingClient) DeleteAllOf(ctx context.Context, obj client.Object, opts ...client.DeleteAllOfOption) error {
	return c.inner.DeleteAllOf(ctx, obj, opts...)
}

func (c *i160StatusCountingClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	return c.inner.Apply(ctx, obj, opts...)
}

// Status returns the counting writer (the point of this wrapper).
func (c *i160StatusCountingClient) Status() client.SubResourceWriter {
	return &i160StatusCountingWriter{inner: c.inner.Status(), count: c.count}
}

func (c *i160StatusCountingClient) SubResource(subResource string) client.SubResourceClient {
	return c.inner.SubResource(subResource)
}

func (c *i160StatusCountingClient) Watch(ctx context.Context, obj client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
	inner, ok := c.inner.(interface {
		Watch(ctx context.Context, obj client.ObjectList, opts ...client.ListOption) (watch.Interface, error)
	})
	if !ok {
		panic("i160StatusCountingClient: inner client does not support Watch")
	}
	return inner.Watch(ctx, obj, opts...)
}

func (c *i160StatusCountingClient) GroupVersionKindFor(obj runtime.Object) (schema.GroupVersionKind, error) {
	return c.inner.GroupVersionKindFor(obj)
}

func (c *i160StatusCountingClient) Scheme() *runtime.Scheme {
	return c.inner.Scheme()
}

func (c *i160StatusCountingClient) RESTMapper() apimeta.RESTMapper {
	return c.inner.RESTMapper()
}

func (c *i160StatusCountingClient) IsObjectNamespaced(obj runtime.Object) (bool, error) {
	return c.inner.IsObjectNamespaced(obj)
}

// i160StatusCountingWriter counts the Loop status UPDATE calls.
type i160StatusCountingWriter struct {
	inner client.SubResourceWriter
	count *int64
}

func (w *i160StatusCountingWriter) Create(ctx context.Context, obj client.Object, sub client.Object, opts ...client.SubResourceCreateOption) error {
	return w.inner.Create(ctx, obj, sub, opts...)
}

func (w *i160StatusCountingWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if _, ok := obj.(*coxv1alpha1.Loop); ok {
		atomic.AddInt64(w.count, 1)
	}
	return w.inner.Update(ctx, obj, opts...)
}

func (w *i160StatusCountingWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	return w.inner.Patch(ctx, obj, patch, opts...)
}

func (w *i160StatusCountingWriter) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
	return w.inner.Apply(ctx, obj, opts...)
}

var _ client.Client = (*i160StatusCountingClient)(nil)
