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

// D154 (mechanism (a)): the sandbox pod's init containers are SHELL-FREE —
// they exec the operator-image binary /usr/local/bin/coxswain-init (the real
// built artifact; only the path constants substituted, the AGENTS.md
// execution-test norm in binary form) instead of /bin/sh -c scripts, and the
// operator adds the binary to the pod-wide KAP exec allowlist when the
// user's exec list is non-empty (so a shell-free Block allowlist does not
// wedge the inits).

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/engine"
	"github.com/papawattu/coxswain/internal/policy"
)

// d154TB is the minimal test-binary surface the exec helpers need (both
// *testing.T and GinkgoT() satisfy it).
type d154TB interface {
	Fatalf(format string, args ...any)
	Helper()
	TempDir() string
	Cleanup(func())
}

// d154GoBin returns the Go toolchain that can build this module (the devbox
// PATH go may be too old to parse the go.mod; /usr/local/go is the modern
// one).
func d154GoBin() string {
	if _, err := os.Stat("/usr/local/go/bin/go"); err == nil {
		return "/usr/local/go/bin/go"
	}
	return "go"
}

// d154ModuleRoot walks up from the CWD to the module root (the go.mod dir).
func d154ModuleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for i := 0; i < 10; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", os.ErrNotExist
		}
		dir = parent
	}
	return "", os.ErrNotExist
}

// d154InitBinary builds the REAL coxswain-init binary once and returns its
// path (the execution tests run the real generated artifact, not a
// re-implementation).
var (
	d154BinOnce sync.Once
	d154BinPath string
	d154BinErr  error
)

func d154InitBinary() (string, error) {
	d154BinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "d154-init-test-*")
		if err != nil {
			d154BinErr = err
			return
		}
		bin := filepath.Join(dir, "coxswain-init")
		root, rerr := d154ModuleRoot()
		if rerr != nil {
			d154BinErr = rerr
			return
		}
		buildCmd := exec.Command(d154GoBin(), "build", "-o", bin, "./cmd/coxswain-init")
		buildCmd.Dir = root
		if out, err := buildCmd.CombinedOutput(); err != nil {
			d154BinErr = fmt.Errorf("%v: %s", err, out)
		} else {
			d154BinPath = bin
		}
	})
	if d154BinErr != nil {
		return "", d154BinErr
	}
	return d154BinPath, nil
}

// d154InitBinaryT is the fatal wrapper for the exec helpers.
func d154InitBinaryT(t d154TB) string {
	bin, err := d154InitBinary()
	if err != nil {
		t.Fatalf("building the real coxswain-init binary: %v", err)
	}
	return bin
}

// d154PhaseInitExec runs the REAL phase-init binary with the REAL production
// argv (phaseInitCommand), substituting only the --dest path constant (the
// workspace mount) with a tmp dir. It returns the tmp workspace.
func d154PhaseInitExec(t d154TB, phase coxv1alpha1.LoopPhase, iteration, planAttempt int, planHash, planFeedback string) string {
	t.Helper()
	dest := t.TempDir()
	args := phaseInitCommand(phase, iteration, planAttempt, planHash, planFeedback)
	args[2] = "--dest=" + dest // only the path constant substituted
	out, err := exec.Command(d154InitBinaryT(t), args[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("phase-init binary failed: %v\n%s", err, out)
	}
	return dest
}

// d154PhaseInitExecOn runs the REAL phase-init binary with the REAL
// production argv (phaseInitCommand) against a SPECIFIC dest dir (the test
// plants state there first; only the --dest path constant is substituted).
func d154PhaseInitExecOn(t d154TB, phase coxv1alpha1.LoopPhase, iteration, planAttempt int, planHash, planFeedback, dest string) {
	t.Helper()
	args := phaseInitCommand(phase, iteration, planAttempt, planHash, planFeedback)
	args[2] = "--dest=" + dest // only the path constant substituted
	out, err := exec.Command(d154InitBinaryT(t), args[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("phase-init binary failed: %v\n%s", err, out)
	}
}

// d154MemoryCopyInExecOn runs the REAL memory-copy-in binary with the REAL
// production argv (memoryCopyInCommand) against SPECIFIC src/dest dirs (the
// test plants state there first; only the path constants are substituted).
func d154MemoryCopyInExecOn(t d154TB, src, dest string) {
	t.Helper()
	args := memoryCopyInCommand()
	for i, a := range args {
		if strings.HasPrefix(a, "--src=") {
			args[i] = "--src=" + src
		}
		if strings.HasPrefix(a, "--dest=") {
			args[i] = "--dest=" + dest
		}
	}
	out, err := exec.Command(d154InitBinaryT(t), args[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("memory-copy-in binary failed: %v\n%s", err, out)
	}
}

// d154MemoryCopyInExec runs the REAL memory-copy-in binary with the REAL
// production argv (memoryCopyInCommand), substituting only the --src and
// --dest path constants with tmp dirs. It returns (src, dest).
func d154MemoryCopyInExec(t d154TB) (src, dest string) {
	t.Helper()
	base := t.TempDir()
	args := memoryCopyInCommand()
	src = filepath.Join(base, "memory-src")
	dest = filepath.Join(base, "workspace", ".coxswain", "memory")
	for i, a := range args {
		if strings.HasPrefix(a, "--src=") {
			args[i] = "--src=" + src
		}
		if strings.HasPrefix(a, "--dest=") {
			args[i] = "--dest=" + dest
		}
	}
	out, err := exec.Command(d154InitBinaryT(t), args[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("memory-copy-in binary failed: %v\n%s", err, out)
	}
	return src, dest
}

// initContainerArgv returns the container's Command (the argv the pod
// runtime execs) for name in ps.
func initContainerArgv(ps *corev1.PodSpec, name string) []string {
	for i := range ps.InitContainers {
		if ps.InitContainers[i].Name == name {
			return ps.InitContainers[i].Command
		}
	}
	return nil
}

var _ = Describe("D154 (a): the sandbox init containers are shell-free", func() {
	var (
		ctx context.Context
		r   *LoopReconciler
	)

	const d154OperatorImage = "coxswain-controller:d154"
	const d154ExecAllow     = "/usr/bin/curl"
	const d154KaptLoop      = "d154-kapt"

	BeforeEach(func() {
		ctx = context.Background()
		r = &LoopReconciler{
			CNIProber:        testCNIProber(),
			Client:           k8sClient,
			Scheme:           k8sClient.Scheme(),
			MemoryWriterImage: d154OperatorImage,
			Enforcer:         &engine.KubeArmorEnforcer{Client: k8sClient, ProxyFQDN: ProxyServiceFQDN, EgressProxyFQDN: EgressProxyServiceFQDN, ToolProxyFQDN: ToolProxyServiceFQDN},
			PodCIDR:          i42bPodCIDR,
			ServiceCIDR:      i42bServiceCIDR,
			EgressProxyImage: i42bEgressProxyImg,
			AllowUnenforced:  true,
		}
	})

	reconcileLoop := func(name, ns string) {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}

	podSpec := func(name, ns string) *corev1.PodSpec {
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, sb)).To(Succeed())
		ps := sb.Spec.PodTemplate.Spec
		return &ps
	}

	It("phase-init and memory-copy-in exec the operator-image binary (no /bin/sh -c), hardened as before", func() {
		ns := "d154a-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) })

		loop := p5aMakeLoop("d154a", ns, i43TestRepo)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		// Pass 1 creates the memory PVC (keyed by the repo URL); bind it, then
		// pass 2 builds the sandbox with the copy-in init (the p5a spec
		// pattern: the envtest has no provisioner, so the spec marks the PVC
		// Bound itself).
		reconcileLoop("d154a", ns)
		bindMemoryPVC(ns, i43TestRepo)
		reconcileLoop("d154a", ns)

		ps := podSpec("d154a", ns)
		// BOTH inits: the operator's own image (the --memory-writer-image),
		// ONE exec of /usr/local/bin/coxswain-init, no shell anywhere in the
		// argv.
		for _, name := range []string{phaseInitContainerName, memoryCopyInContainerName} {
			var found *corev1.Container
			for i := range ps.InitContainers {
				if ps.InitContainers[i].Name == name {
					found = &ps.InitContainers[i]
					break
				}
			}
			Expect(found).NotTo(BeNil(), "init container %s must be present", name)
			Expect(found.Image).To(Equal(d154OperatorImage),
				"%s must run the operator's own image (the only image carrying coxswain-init), got %q", name, found.Image)
			argv := found.Command
			Expect(len(argv)).To(BeNumerically(">", 1), "%s argv must be non-empty", name)
			Expect(argv[0]).To(Equal(policy.InitBinaryPath),
				"%s must exec the operator binary directly (no shell)", name)
			joined := strings.Join(argv, "\x00")
			Expect(joined).NotTo(ContainSubstring("sh -c"), "%s argv must carry no shell", name)
			Expect(joined).NotTo(ContainSubstring("#!/bin/sh"), "%s argv must carry no shell script", name)
			// The hardening is unchanged (non-root 65532, read-only rootfs,
			// all caps dropped, seccomp).
			sc := found.SecurityContext
			Expect(sc.RunAsUser).ToNot(BeNil())
			Expect(*sc.RunAsUser).To(Equal(int64(65532)))
			Expect(sc.ReadOnlyRootFilesystem).ToNot(BeNil())
			Expect(*sc.ReadOnlyRootFilesystem).To(BeTrue())
			Expect(sc.SeccompProfile).ToNot(BeNil())
			Expect(sc.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))
			Expect(sc.Capabilities.Drop).To(ContainElement(corev1.Capability("ALL")))
		}
		// The phase-init argv carries the Loop's status values as separate
		// argv entries (injection-safe by construction — no shell quoting).
		phaseArgv := initContainerArgv(ps, phaseInitContainerName)
		Expect(phaseArgv).To(HaveLen(8), "phase-init argv: binary, subcommand, 6 flags")
		Expect(phaseArgv[1]).To(Equal("phase-init"))
		var hasPhaseFlag bool
		for _, a := range phaseArgv {
			if strings.HasPrefix(a, "--phase=") {
				hasPhaseFlag = true
			}
		}
		Expect(hasPhaseFlag).To(BeTrue(), "the phase-init argv must carry --phase=<status.desiredPhase>")
	})

	It("adds the init binary to the agent KAP process allowlist when the exec list is non-empty, and emits no process rule when it is empty", func() {
		ns := "d154b-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) })

		// (1) A referenced AgentPolicy with an exec allow: the KAP process
		// rule is a BLOCK allowlist, pod-wide (it covers the inits' execs
		// too), so it must ALSO allow the init binary.
		Expect(k8sClient.Create(ctx, &coxv1alpha1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "d154-pol", Namespace: ns},
			Spec:       coxv1alpha1.AgentPolicySpec{Exec: []string{d154ExecAllow, runnerShellPath}},
		})).To(Succeed())
		loop := &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: d154KaptLoop, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:       "d154 kapt exec entry",
				Workspace:  coxv1alpha1.Workspace{Repo: i43TestRepo, Ref: loopRef},
				PolicyRefs: []string{"d154-pol"},
				Agent:      coxv1alpha1.AgentConfig{Image: runnerImage, Model: testModel},
			},
		}
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		reconcileLoop(d154KaptLoop, ns)

		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(engine.KubeArmorGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "coxswain-" + d154KaptLoop}, obj)).To(Succeed(),
			"the agent KubeArmorPolicy must exist")
		spec, found, err := unstructured.NestedMap(obj.Object, engine.KaptSpecKey)
		Expect(err).ToNot(HaveOccurred())
		Expect(found).To(BeTrue(), "the KAP must carry a spec")
		proc, procFound, err := unstructured.NestedMap(spec, engine.KaptProcessKey)
		Expect(err).ToNot(HaveOccurred())
		Expect(procFound).To(BeTrue(), "a non-empty exec list must emit the process rule")
		var paths []string
		for _, it := range proc[engine.KaptMatchPathsKey].([]any) {
			paths = append(paths, it.(map[string]any)["path"].(string))
		}
		Expect(paths).To(ContainElement(d154ExecAllow), "the user's exec allow must remain")
		Expect(paths).To(ContainElement(policy.InitBinaryPath),
			"D154 (a): the pod-wide process allowlist must allow the shell-free init binary, or the inits are blocked under Block enforcement")

		// (2) A Loop referencing NO policy (the platform minimum): the exec
		// list is empty, so NO process rule is emitted at all — and the init
		// binary must NOT appear (adding it would turn a no-policy pod into
		// an all-block pod with one allowed exec).
		loop2 := &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: "d154-nopol", Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      "d154 no policy",
				Workspace: coxv1alpha1.Workspace{Repo: i43TestRepo, Ref: loopRef},
				Agent:     coxv1alpha1.AgentConfig{Image: runnerImage, Model: testModel},
			},
		}
		Expect(k8sClient.Create(ctx, loop2)).To(Succeed())
		reconcileLoop("d154-nopol", ns)

		obj2 := &unstructured.Unstructured{}
		obj2.SetGroupVersionKind(engine.KubeArmorGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "coxswain-d154-nopol"}, obj2)).To(Succeed())
		spec2, found2, err2 := unstructured.NestedMap(obj2.Object, engine.KaptSpecKey)
		Expect(err2).ToNot(HaveOccurred())
		Expect(found2).To(BeTrue(), "the no-policy KAP must exist with a spec")
		_, procFound2, err2 := unstructured.NestedMap(spec2, engine.KaptProcessKey)
		Expect(err2).ToNot(HaveOccurred())
		Expect(procFound2).To(BeFalse(),
			"an empty exec list must emit NO process rule (nothing is blocked, so the init entry must not appear)")
	})
})
