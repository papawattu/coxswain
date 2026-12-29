/*
Copyright 2026 papawattu.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/policy"
	// +kubebuilder:scaffold:imports
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	ctx       context.Context
	cancel    context.CancelFunc
	testEnv   *envtest.Environment
	cfg       *rest.Config
	k8sClient client.Client
	// loopCache is a cache scoped to Loops only, with the spec.policyRefs
	// field index registered. Used by the agentPolicyToLoopRequests test to
	// exercise the indexed path (R15 OK-notes).
	loopCache cache.Cache
)

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	ctx, cancel = context.WithCancel(context.TODO())

	var err error
	err = coxv1alpha1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	// The Loop controller creates agent-sandbox Sandboxes; the scheme must know
	// the type for CreateOrUpdate and status assertions to work.
	err = sandboxv1beta1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	// +kubebuilder:scaffold:scheme

	// I45: the envtest apiserver must enforce ValidatingAdmissionPolicies for
	// the I45 spec (pods/ephemeralcontainers denial on coxswain component
	// pods). The feature gate is required on the apiserver side (the Go API
	// type ships in k8s 1.34, but the envtest apiserver does not enable the
	// gate by default). Enabling it here is the "gate" the I43 norm refers
	// to: remove ValidatingAdmissionPolicy=true from this list and the I45
	// spec fails (the update is allowed for all pods).
	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		// The Loop CRD plus the agent-sandbox Sandbox CRD (vendored under
		// config/crd/external). The controller creates Sandboxes, so envtest
		// must have that type registered to accept them.
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "config", "crd", "bases"),
			filepath.Join("..", "..", "config", "crd", "external"),
		},
		ErrorIfCRDPathMissing: true,
		ControlPlane: envtest.ControlPlane{
			APIServer: &envtest.APIServer{},
		},
	}
	// I45: enable the ValidatingAdmissionPolicy admission plugin on the envtest
	// apiserver. The envtest apiserver does NOT run this plugin by default, so
	// without it the I45 ValidatingAdmissionPolicy + binding are not enforced
	// and the denied specs would (wrongly) pass. Args is deprecated, so the
	// flag is appended via the supported Configure() hook after the
	// Environment struct is built.
	testEnv.ControlPlane.APIServer.Configure().Append(
		"--enable-admission-plugins=ValidatingAdmissionPolicy",
	)
	// P2d: the envtest apiserver's default --service-cluster-ip-range is
	// 10.0.0.0/24 (256 addresses); the P2d specs create a metering-proxy
	// Service per Loop and exhaust that range (hosted CI failure:
	// "failed to allocate a serviceIP: range is full"). Widen it to /16 so
	// the suite's Services fit. The operator test fixtures keep their own
	// ServiceCIDR values (10.96.0.0/12 etc.) which are pure egress-policy
	// inputs, not the apiserver's allocation range.
	testEnv.ControlPlane.APIServer.Configure().Set("service-cluster-ip-range", "10.0.0.0/16")

	// Retrieve the first found binary directory to allow running tests from IDEs
	if getFirstFoundEnvTestBinaryDir() != "" {
		testEnv.BinaryAssetsDirectory = getFirstFoundEnvTestBinaryDir()
	}

	// cfg is defined in this file globally.
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	plainClient, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(plainClient).NotTo(BeNil())
	// T-163: a DNS forwarder pod that is created through k8sClient is Ready
	// before Create returns. A spec that reconciles once and then reads the
	// sandbox must not depend on how fast the background marker below is.
	k8sClient = interceptor.NewClient(plainClient, interceptor.Funcs{Create: createForwarderReady})

	// Set up a cache scoped to Loops only, with the spec.policyRefs field
	// index registered (R15 OK-notes: test the indexed path). This cache is
	// used ONLY by the agentPolicyToLoopRequests test; the k8sClient remains
	// a plain client for all other specs.
	loopCacheOpts := cache.Options{
		Scheme: scheme.Scheme,
		ByObject: map[client.Object]cache.ByObject{
			&coxv1alpha1.Loop{}: {},
		},
	}
	loopCache, err = cache.New(cfg, loopCacheOpts)
	Expect(err).NotTo(HaveOccurred())
	Expect(loopCache.IndexField(ctx, &coxv1alpha1.Loop{}, loopPolicyRefsFieldIndex,
		func(obj client.Object) []string {
			loop, ok := obj.(*coxv1alpha1.Loop)
			if !ok {
				return nil
			}
			return loop.Spec.PolicyRefs
		})).To(Succeed())
	go func() {
		_ = loopCache.Start(ctx)
	}()
	Eventually(func() bool {
		return loopCache.WaitForCacheSync(ctx)
	}, "10s").Should(BeTrue())

	// I284b (round 2): the forwarder readiness gate holds the sandbox until
	// the per-Loop forwarder pod is owned + Ready. envtest has no kubelet, so
	// a forwarder pod the controller creates would hold every spec's sandbox
	// forever; mark it Ready as soon as it appears (the same convention the
	// proxy-pod Ready markers use). The dedicated i284b-gate-ns namespace is
	// SKIPPED: the gate specs there assert the hold itself. The marker is
	// WATCH-driven (a 2s tick races fast driver loops that reconcile the same
	// ms after the pod is created): a pod informer marks the pod Ready within
	// the watch latency, plus a 500ms ticker backstop.
	// T-163: k8sClient marks the pod itself (createForwarderReady); this marker
	// is for the pods that a spec creates through another client.
	markOne := func(ctx context.Context, name, ns string) {
		if ns == forwarderGateNamespace {
			return
		}
		latest := &corev1.Pod{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, latest); err != nil {
			return
		}
		if isPodReady(latest) {
			return
		}
		latest.Status.Conditions = append(latest.Status.Conditions, corev1.PodCondition{
			Type: corev1.PodReady, Status: corev1.ConditionTrue,
		})
		// Conflicts are expected while the controller also writes; the next
		// watch event or tick retries.
		_ = k8sClient.Status().Update(ctx, latest)
	}
	markCache, err := cache.New(cfg, cache.Options{
		Scheme: scheme.Scheme,
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {Label: labels.SelectorFromSet(labels.Set{
				"app.kubernetes.io/component": "dns-forwarder",
			})},
		},
	})
	Expect(err).NotTo(HaveOccurred())
	go func() {
		_ = markCache.Start(ctx)
	}()
	Eventually(func() bool {
		return markCache.WaitForCacheSync(ctx)
	}, "10s").Should(BeTrue())
	markInformer, err := markCache.GetInformer(ctx, &corev1.Pod{})
	Expect(err).NotTo(HaveOccurred())
	_, err = markInformer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if pod, ok := obj.(*corev1.Pod); ok && !isPodReady(pod) {
				markOne(ctx, pod.Name, pod.Namespace)
			}
		},
		UpdateFunc: func(_, obj any) {
			if pod, ok := obj.(*corev1.Pod); ok && !isPodReady(pod) {
				markOne(ctx, pod.Name, pod.Namespace)
			}
		},
	})
	Expect(err).NotTo(HaveOccurred())
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			list := &corev1.PodList{}
			if err := k8sClient.List(ctx, list,
				client.MatchingLabels{"app.kubernetes.io/component": "dns-forwarder"}); err != nil {
				continue
			}
			for i := range list.Items {
				// The pods of earlier specs stay in the API server. Without this
				// check, each tick reads every one of them again (T-195).
				if isPodReady(&list.Items[i]) {
					continue
				}
				markOne(ctx, list.Items[i].Name, list.Items[i].Namespace)
			}
		}
	}()
})

// forwarderGateNamespace is the namespace of the specs that assert the hold of
// a forwarder that is not Ready. Nothing marks a forwarder pod Ready there.
const forwarderGateNamespace = "i284b-gate-ns"

// createForwarderReady creates obj and, when it is a DNS forwarder pod, marks it
// Ready before it returns (envtest has no kubelet).
func createForwarderReady(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
	if err := c.Create(ctx, obj, opts...); err != nil {
		return err
	}
	pod, ok := obj.(*corev1.Pod)
	if !ok || pod.Labels[policy.ComponentLabelKey] != dnsForwarderComponent || pod.Namespace == forwarderGateNamespace {
		return nil
	}
	ready := pod.DeepCopy()
	ready.Status.Conditions = append(ready.Status.Conditions, corev1.PodCondition{
		Type: corev1.PodReady, Status: corev1.ConditionTrue,
	})
	return c.Status().Patch(ctx, ready, client.MergeFrom(pod))
}

var _ = AfterSuite(func() {
	By("tearing down the test environment")
	cancel()
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())
})

// getFirstFoundEnvTestBinaryDir locates the first binary in the specified path.
// ENVTEST-based tests depend on specific binaries, usually located in paths set by
// controller-runtime. When running tests directly (e.g., via an IDE) without using
// Makefile targets, the 'BinaryAssetsDirectory' must be explicitly configured.
//
// This function streamlines the process by finding the required binaries, similar to
// setting the 'KUBEBUILDER_ASSETS' environment variable. To ensure the binaries are
// properly set up, run 'make setup-envtest' beforehand.
func getFirstFoundEnvTestBinaryDir() string {
	basePath := filepath.Join("..", "..", "bin", "k8s")
	entries, err := os.ReadDir(basePath)
	if err != nil {
		logf.Log.Error(err, "Failed to read directory", "path", basePath)
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return filepath.Join(basePath, entry.Name())
		}
	}
	return ""
}
