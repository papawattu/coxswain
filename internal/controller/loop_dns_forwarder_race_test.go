package controller

// I284B (kind-acceptance defect): the forwarder Service's CreateOrUpdate
// stormed with `services "<loop>-dns" already exists` and held the sandbox
// Suspended. Root cause: ensureDNSForwarder runs twice per reconcile (before
// ensureSandbox AND in ensureProxyAndNetPolicies), so one call's Create can
// race the other's still-stale CreateOrUpdate — the stale cached Get reports
// NotFound, the Create path runs, and the apiserver rejects it with
// AlreadyExists. The fix treats that AlreadyExists as success (re-Get to
// confirm present, then continue), mirroring the forwarder pod's Create
// handling.
//
// These specs simulate exactly that race with a fake client + a Get
// interceptor: the forwarder Service already exists (so a Create reports
// AlreadyExists), and the FIRST Get for it reports NotFound (the stale cache)
// while the re-Get after the AlreadyExists sees the real object. Without the
// fix, ensureDNSForwarder returns the AlreadyExists error and the reconcile
// (and the sandbox) is held; with the fix it succeeds and continues.

import (
	"context"
	"errors"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("DNS forwarder Service ensure — create/already-exists race", func() {
	It("treats a create that races an already-exists as success and continues", func() {
		ctx := context.Background()
		loop := &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "i284b-svc-race"},
			Spec: coxv1alpha1.LoopSpec{
				Agent: coxv1alpha1.AgentConfig{EndpointSecretRef: "f53-model", ModelEndpoint: "model.example.com:443"},
			},
		}
		svcName := dnsForwarderServiceName(loop.Name)

		// The Service already exists (a prior reconcile / the other call site
		// created it) — so a Create must report AlreadyExists.
		existing := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: loop.Namespace, Name: svcName},
			Spec:       corev1.ServiceSpec{ClusterIP: "10.107.200.77"},
		}

		var svcGets int32
		c := fake.NewClientBuilder().
			WithScheme(k8sClient.Scheme()).
			WithObjects(existing).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, real client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					// First Get for the forwarder Service reports NotFound (the
					// stale cache) so CreateOrUpdate takes the Create path; the
					// re-Get after the AlreadyExists (and everything else) sees
					// the real object.
					if _, isSvc := obj.(*corev1.Service); isSvc && key.Name == svcName {
						if atomic.AddInt32(&svcGets, 1) == 1 {
							return apierrors.NewNotFound(corev1.Resource("services"), key.Name)
						}
					}
					return real.Get(ctx, key, obj, opts...)
				},
			}).
			Build()
		r := &LoopReconciler{Client: c, Scheme: k8sClient.Scheme()}

		Expect(r.ensureDNSForwarder(ctx, loop)).To(Succeed(),
			"an already-exists race on the forwarder Service must not fail the reconcile (it held the sandbox)")

		// The Service survived the race untouched (the ClusterIP the sandbox
		// gate reads is preserved).
		got := &corev1.Service{}
		Expect(c.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: svcName}, got)).To(Succeed())
		Expect(got.Spec.ClusterIP).To(Equal("10.107.200.77"))
	})

	It("still surfaces a genuine create failure (only AlreadyExists is swallowed)", func() {
		ctx := context.Background()
		loop := &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "i284b-svc-err"},
			Spec: coxv1alpha1.LoopSpec{
				Agent: coxv1alpha1.AgentConfig{EndpointSecretRef: "f53-model", ModelEndpoint: "model.example.com:443"},
			},
		}
		svcName := dnsForwarderServiceName(loop.Name)

		// Every Get for the Service reports NotFound (a persistently stale
		// cache) AND the Create fails with a non-AlreadyExists error — a
		// genuine failure that must NOT be swallowed.
		c := fake.NewClientBuilder().
			WithScheme(k8sClient.Scheme()).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					if _, isSvc := obj.(*corev1.Service); isSvc && key.Name == svcName {
						return apierrors.NewNotFound(corev1.Resource("services"), key.Name)
					}
					return nil
				},
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					if _, isSvc := obj.(*corev1.Service); isSvc {
						return apierrors.NewInternalError(errors.New("boom-create-failure"))
					}
					return nil
				},
			}).
			Build()
		r := &LoopReconciler{Client: c, Scheme: k8sClient.Scheme()}

		err := r.ensureDNSForwarder(ctx, loop)
		Expect(err).To(HaveOccurred(), "a non-AlreadyExists create failure must still fail the reconcile")
		Expect(err.Error()).To(ContainSubstring("boom-create-failure"))
	})
})
