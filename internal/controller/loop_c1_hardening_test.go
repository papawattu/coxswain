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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/deliverytitle"
)

// C1 (ADR-0006): the operator builds the Sandbox pod hardened and credential-
// free. The agent container must carry the full pod-hardening set, have no
// ServiceAccount token automounted, and hold no secret volume — the model key
// lives only in the proxy sidecar (C2). This is an envtest seam: it reads the
// Sandbox object the operator actually built, not a mock.
//
// Each It is self-contained (its own namespace, created and deleted inline)
// because earlier Its' sandboxes would leak into a shared BeforeEach namespace
// and break an "exactly one container / no secret volume" assertion.
var _ = Describe("C1: sandbox pod hardening + spec.agent (ADR-0006)", func() {
	ctx := context.Background()

	buildLoop := func(name, ns string) *coxv1alpha1.Loop {
		return &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      loopGoal,
				Workspace: testWorkspace(),
				Agent: coxv1alpha1.AgentConfig{
					Image:             runnerImage,
					Model:             testModel,
					EndpointSecretRef: "cox-model-creds",
					ModelEndpoint:     d34ModelEndpoint,
				},
			},
		}
	}

	reconcileToSandbox := func(r *LoopReconciler, name, ns string) *sandboxv1beta1.Sandbox {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, sb)).To(Succeed())
		return sb
	}

	agentContainer := func(sb *sandboxv1beta1.Sandbox) *corev1.Container {
		for i := range sb.Spec.PodTemplate.Spec.Containers {
			if sb.Spec.PodTemplate.Spec.Containers[i].Name == agentContainerName {
				return &sb.Spec.PodTemplate.Spec.Containers[i]
			}
		}
		Fail("no agent container on the built sandbox")
		return nil
	}

	It("hardens the agent container and automounts no token", func() {
		ns := "c1-hardening-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "hardening"
		Expect(k8sClient.Create(ctx, buildLoop(name, ns))).To(Succeed())
		sb := reconcileToSandbox(&LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme()}, name, ns)

		pod := &sb.Spec.PodTemplate.Spec
		By("automounting no ServiceAccount token on the pod")
		f := false
		Expect(pod.AutomountServiceAccountToken).NotTo(BeNil(), "the sandbox pod must not automount an SA token")
		Expect(*pod.AutomountServiceAccountToken).To(Equal(f), "automountServiceAccountToken must be explicitly false")

		agent := agentContainer(sb)
		sc := agent.SecurityContext
		By("setting runAsNonRoot, dropping all caps, and denying privilege escalation")
		Expect(sc).NotTo(BeNil())
		Expect(sc.AllowPrivilegeEscalation).NotTo(BeNil())
		Expect(*sc.AllowPrivilegeEscalation).To(BeFalse(), "allowPrivilegeEscalation must be false")
		Expect(sc.Capabilities.Drop).To(ContainElement(corev1.Capability("ALL")),
			"the agent must drop all capabilities")
		Expect(sc.RunAsNonRoot).NotTo(BeNil())
		Expect(*sc.RunAsNonRoot).To(BeTrue(), "runAsNonRoot must be true")
		Expect(sc.ReadOnlyRootFilesystem).NotTo(BeNil())
		Expect(*sc.ReadOnlyRootFilesystem).To(BeTrue(),
			"read-only rootfs must be on, with /workspace + scratch as emptyDir volumes")

		// I35 (R10): runAsNonRoot without a UID breaks the default golang image on
		// kind (CreateContainerConfigError). The agent must pin a UID/GID and the
		// pod must set fsGroup so /workspace + /scratch are writable by it; HOME and
		// TMPDIR point at the writable scratch (a read-only rootfs otherwise breaks
		// every tool that writes ~/.cache or /tmp).
		By("pinning a non-root UID/GID and a fsGroup (I35)")
		Expect(sc.RunAsUser).NotTo(BeNil())
		Expect(*sc.RunAsUser).To(BeNumerically("==", 65532), "runAsUser must be the platform non-root UID (65532)")
		Expect(sc.RunAsGroup).NotTo(BeNil())
		Expect(*sc.RunAsGroup).To(BeNumerically("==", 65532), "runAsGroup must be the platform non-root GID (65532)")
		Expect(pod.SecurityContext).NotTo(BeNil())
		Expect(pod.SecurityContext.FSGroup).NotTo(BeNil())
		Expect(*pod.SecurityContext.FSGroup).To(BeNumerically("==", 65532), "fsGroup must match the agent UID so emptyDir volumes are writable")

		By("pointing HOME at the writable scratch (I35)")
		envByName := map[string]string{}
		for _, e := range agent.Env {
			envByName[e.Name] = e.Value
		}
		Expect(envByName["HOME"]).To(Equal("/scratch"), "HOME must be on the writable scratch volume")

		// P1 (R13): TMPDIR pointed at /scratch/tmp, a directory a fresh emptyDir
		// never creates, so go build / mktemp failed, and tools that hard-code /tmp
		// stayed broken under a read-only rootfs. The fix mounts a dedicated
		// emptyDir at /tmp (writable) and does NOT override TMPDIR — covering both
		// TMPDIR-honoring and /tmp-hardcoding tools.
		By("mounting a writable /tmp emptyDir and not overriding TMPDIR (P1)")
		_, hasTmpdir := envByName["TMPDIR"]
		Expect(hasTmpdir).To(BeFalse(),
			"TMPDIR must not be overridden (the agent uses the image default, backed by the /tmp mount)")
		var tmpMount *corev1.VolumeMount
		for i := range agent.VolumeMounts {
			if agent.VolumeMounts[i].MountPath == "/tmp" {
				tmpMount = &agent.VolumeMounts[i]
			}
		}
		Expect(tmpMount).NotTo(BeNil(), "the agent must mount a writable emptyDir at /tmp")
		Expect(tmpMount.ReadOnly).To(BeFalse(), "/tmp must be writable")

		// F13: GOTMPDIR points at the workspace PVC so Go build temp files
		// don't fill the /tmp emptyDir (1Gi default; evicted when full). It
		// lives INSIDE the operator-owned .coxswain dir so commitWorkspace's
		// exclusion keeps a leftover go-build* work dir out of the verified
		// commit (Go only removes them on a clean exit; review #178 P1).
		// Because the workspace PVC is bounded (workspacePVCSpec), the
		// phase-init empties .coxswain/gotmp at every phase start (rm then
		// mkdir) so a run of leftovers cannot grow to ENOSPC the agent in the
		// repo itself (the /tmp eviction this replaces). The phase-init rm is
		// exercised by TestPhaseInitEmptiesGOTMPDir (an execution test of the
		// real generated script); Mutation: remove the GOTMPDIR env var — this
		// assertion FAILS.
		By("pointing GOTMPDIR at the workspace PVC (F13)")
		Expect(envByName["GOTMPDIR"]).To(Equal("/workspace/.coxswain/gotmp"),
			"GOTMPDIR must point at the .coxswain dir on the workspace PVC so go build temp files don't evict the /tmp emptyDir")
		// T-26: the agent's HOME is the 350Mi scratch emptyDir, so Go's build
		// and module caches would land there; building anything bigger than a
		// small package fills it and the pod is evicted (T-22's Loop: "Usage of
		// EmptyDir volume scratch exceeds the limit 350Mi"). The /tmp emptyDir is
		// sized by spec.agent.tmpSizeLimit (default 1Gi), so the caches live
		// there. A Loop-provided GOCACHE/GOMODCACHE (spec.agent.env) is appended
		// after the operator's and wins, the same last-wins semantics GOTMPDIR has.
		// Mutation: drop either operator env var — this assertion FAILS.
		By("pointing GOCACHE and GOMODCACHE at the sized /tmp emptyDir (T-26)")
		Expect(envByName["GOCACHE"]).To(Equal("/tmp/go-build"),
			"GOCACHE must live on the tmpSizeLimit-sized /tmp, not the 350Mi scratch (HOME)")
		Expect(envByName["GOMODCACHE"]).To(Equal("/tmp/go-mod"),
			"GOMODCACHE must live on the tmpSizeLimit-sized /tmp, not the 350Mi scratch (HOME)")

		// T-222: GOPATH must live on /tmp too. Go keeps the checksum database
		// under $GOPATH/pkg/sumdb; the image's GOPATH is /go, which does not
		// exist and the root filesystem is read-only (readOnlyRootFilesystem),
		// so `go mod download` of a module whose hash is not in go.sum fails
		// ("open /go/pkg/sumdb/sum.golang.org/latest: no such file or
		// directory" — homelab v0.3.11, Loop dt,
		// .samples/dogfood-dt-20261229-224548/probe-agent.txt). The verify
		// Job already sets GOPATH=/tmp/gopath (loop_verify_job.go); the agent
		// must match or the agent and the check differ. Not operator-reserved
		// like COX_*: a Loop-provided GOPATH (spec.agent.env) is appended
		// after this and wins, the same last-wins semantics GOCACHE/GOMODCACHE
		// have. Mutation: drop the operator env var — this assertion FAILS.
		By("pointing GOPATH at the sized /tmp emptyDir (T-222)")
		Expect(envByName["GOPATH"]).To(Equal("/tmp/gopath"),
			"GOPATH must live on the tmpSizeLimit-sized /tmp: the image's /go does not exist and the root FS is read-only, so the sumdb write fails (T-222)")

		// T-223: git must trust the /workspace repo from the agent's own
		// shell. The workspace volume's mount point is root-owned (the clone
		// init container runs as root) while the agent runs as 65532, so
		// without this git refuses the repo ("detected dubious ownership in
		// repository at '/workspace'", exit 128) and every git call the agent
		// makes fails — including `go build ./...`, which stamps VCS status by
		// default (homelab v0.3.11, Loop dt: git status at tool-trace step 17,
		// go build at step 5; the verify pod's checks pass because
		// verifyCheckEnv carries the same env). The runner's own git calls
		// already pass -c safe.directory per command (runner/phase.go gitC);
		// the agent's shell did not have it. The env form
		// (GIT_CONFIG_COUNT/KEY/VALUE — the verify Job's verifyGitSafeEnv
		// pattern, reused by the judge's diff init) covers every git
		// invocation the agent makes, with no argv control and no config file
		// written into the shared workspace. Only /workspace is trusted — the
		// same scope as the runner's flag. Not operator-reserved like COX_*:
		// a Loop-provided GIT_CONFIG_* var (spec.agent.env) is appended after
		// this and wins, the same last-wins semantics GOTMPDIR has.
		// Mutation: drop any of the three env vars — this assertion FAILS.
		By("making git trust the /workspace repo in the agent's shell (T-223)")
		Expect(envByName["GIT_CONFIG_COUNT"]).To(Equal("1"),
			"the agent shell must carry git's GIT_CONFIG_COUNT so the safe.directory entry below is read")
		Expect(envByName["GIT_CONFIG_KEY_0"]).To(Equal("safe.directory"),
			"the agent shell must trust the workspace volume's owner, or git refuses the repo with 'dubious ownership' (exit 128)")
		Expect(envByName["GIT_CONFIG_VALUE_0"]).To(Equal("/workspace"),
			"only /workspace is trusted — the same scope as the runner's per-command -c flag")
		for _, v := range pod.Volumes {
			if v.Name == tmpMount.Name {
				Expect(v.EmptyDir).NotTo(BeNil(), "/tmp must back onto an emptyDir volume")
			}
		}

		// P3 (R13): the writable emptyDirs must carry explicit sizeLimits that sum
		// under the container's ephemeral limit, so a full /workspace / scratch /
		// tmp surfaces as a bounded pod eviction rather than filling the node.
		By("giving the writable emptyDirs bounded sizeLimits (P3, I36)")
		totalLimit := int64(0)
		for _, v := range pod.Volumes {
			if v.EmptyDir != nil {
				Expect(v.EmptyDir.SizeLimit).NotTo(BeNil(), "emptyDir volume %q must have a sizeLimit", v.Name)
				totalLimit += v.EmptyDir.SizeLimit.Value()
			}
		}
		containerLimit := agent.Resources.Limits[corev1.ResourceEphemeralStorage]
		Expect(totalLimit).To(BeNumerically("<=", containerLimit.Value()),
			"writable emptyDir sizeLimits must sum under the container ephemeral limit")

		// I36 (R10): ADR-0006 item 4 requires CPU/memory limits; C1 set none, so one
		// agent could starve the node. Also an ephemeral-storage limit — /workspace
		// and /scratch are emptyDir and an agent can fill the node's disk.
		By("setting CPU, memory, and ephemeral-storage limits (I36)")
		Expect(agent.Resources.Limits).NotTo(BeEmpty(), "the agent must have resource limits (I36)")
		Expect(agent.Resources.Limits).To(HaveKey(corev1.ResourceCPU), "a CPU limit is required (I36)")
		Expect(agent.Resources.Limits).To(HaveKey(corev1.ResourceMemory), "a memory limit is required (I36)")
		Expect(agent.Resources.Limits).To(HaveKey(corev1.ResourceEphemeralStorage), "an ephemeral-storage limit is required (I36)")

		Expect(sc.SeccompProfile).NotTo(BeNil())
		Expect(sc.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault),
			"seccomp must be RuntimeDefault")

		By("mounting no secret volume into the agent container (the key lives in the proxy)")
		for _, vm := range agent.VolumeMounts {
			Expect(vm.Name).NotTo(Equal("cox-model-creds"),
				"the agent must not mount the model-credential secret")
		}
	})

	It("uses spec.agent.image for the agent container when set", func() {
		ns := "c1-agentimage-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "agentimage"
		Expect(k8sClient.Create(ctx, buildLoop(name, ns))).To(Succeed())
		sb := reconcileToSandbox(&LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme()}, name, ns)

		agent := agentContainer(sb)
		Expect(agent.Image).To(Equal(runnerImage),
			"the agent container must use spec.agent.image when set")
	})

	// F5 follow-up (P1): the agent container's ephemeral-storage LIMIT must be
	// consistent with the emptyDir volume sizeLimits (scratch + tmp). EmptyDir
	// usage counts toward the pod's ephemeral storage, so the cap must be >=
	// scratch + tmp (a hard 1Gi cap with a 1Gi tmp + 350Mi scratch left /tmp
	// with only ~650Mi effective and made a tmpSizeLimit override hit the same
	// ceiling). The cap is derived from the volumes (scratch + tmp + headroom),
	// so raising tmpSizeLimit raises it consistently.
	//
	// Mutation: hard-code the ephemeral limit back to 1Gi (loop_agent_pod.go
	// agentLimits) and the consistency assertion FAILS (the cap is no longer
	// >= scratch + tmp once tmp > ~650Mi).
	It("keeps the agent ephemeral-storage limit consistent with the /tmp and /scratch sizeLimits (F5 follow-up)", func() {
		ns := "c1-f5eph-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		// The default Loop (tmp = 1Gi, scratch = 350Mi): the cap must be >=
		// scratch + tmp (1Gi + 350Mi = 1.35Gi), so /tmp is not capped below its
		// sizeLimit.
		name := "f5eph-default"
		loop := buildLoop(name, ns)
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())
		sb := reconcileToSandbox(&LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme()}, name, ns)
		agent := agentContainer(sb)
		limit := agent.Resources.Limits[corev1.ResourceEphemeralStorage]
		var emptyDirTotal int64
		for _, v := range sb.Spec.PodTemplate.Spec.Volumes {
			if v.EmptyDir != nil && v.EmptyDir.SizeLimit != nil {
				emptyDirTotal += v.EmptyDir.SizeLimit.Value()
			}
		}
		Expect(limit.Value()).To(BeNumerically(">=", emptyDirTotal),
			"the agent ephemeral-storage limit must be >= the sum of the emptyDir sizeLimits (scratch + tmp)")

		// An override (tmpSizeLimit = 2Gi) must RAISE the cap consistently.
		ns2 := "c1-f5eph-override-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns2}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns2}}) }()
		name2 := "f5eph-override"
		loop2 := buildLoop(name2, ns2)
		loop2.Spec.Agent.TmpSizeLimit = "2Gi"
		Expect(k8sClient.Create(ctx, loop2)).To(Succeed())
		sb2 := reconcileToSandbox(&LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme()}, name2, ns2)
		agent2 := agentContainer(sb2)
		limit2 := agent2.Resources.Limits[corev1.ResourceEphemeralStorage]
		var emptyDirTotal2 int64
		for _, v := range sb2.Spec.PodTemplate.Spec.Volumes {
			if v.EmptyDir != nil && v.EmptyDir.SizeLimit != nil {
				emptyDirTotal2 += v.EmptyDir.SizeLimit.Value()
			}
		}
		Expect(limit2.Value()).To(BeNumerically(">=", emptyDirTotal2),
			"the ephemeral-storage limit must be >= scratch + the overridden tmp (2Gi)")
		Expect(limit2.Value()).To(BeNumerically(">", limit.Value()),
			"raising tmpSizeLimit must raise the ephemeral-storage limit (consistency)")
	})
})

// P5e (R28 I94, #174 P1, R31): the operator wires the derived delivery title
// into the agent env (COX_DELIVERY_TITLE) so the runner's implement-commit
// subject matches the deliver Job's PR title. M1 mutation: drop the
// COX_DELIVERY_TITLE agent env line — this spec FAILS. The goal is multi-line
// so the spec proves the title is the FIRST line, not the whole goal.
var _ = Describe("P5e delivery title wiring into the agent env (M1)", func() {
	ctx := context.Background()

	const multiLineGoal = "Add a TODO comment at the top of README.md.\nIt must be an HTML comment placed above the first heading."

	It("sets COX_DELIVERY_TITLE to deliverytitle.Title(goal) for a multi-line goal", func() {
		ns := "p5e-title-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) }()

		name := "p5e-title"
		loop := &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: coxv1alpha1.LoopSpec{
				Goal:      multiLineGoal,
				Workspace: testWorkspace(),
				Agent: coxv1alpha1.AgentConfig{
					Image:             runnerImage,
					Model:             testModel,
					EndpointSecretRef: "cox-model-creds",
					ModelEndpoint:     d34ModelEndpoint,
				},
			},
		}
		Expect(k8sClient.Create(ctx, loop)).To(Succeed())

		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
		sb := &sandboxv1beta1.Sandbox{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-sandbox", Namespace: ns}, sb)).To(Succeed())

		agent := &corev1.Container{}
		for i := range sb.Spec.PodTemplate.Spec.Containers {
			if sb.Spec.PodTemplate.Spec.Containers[i].Name == agentContainerName {
				agent = &sb.Spec.PodTemplate.Spec.Containers[i]
				break
			}
		}
		envByName := map[string]string{}
		for _, e := range agent.Env {
			envByName[e.Name] = e.Value
		}

		want := deliverytitle.Title(multiLineGoal)
		Expect(envByName[coxDeliveryTitle]).To(Equal(want),
			"COX_DELIVERY_TITLE must equal deliverytitle.Title(goal) — the commit subject and PR title must match by construction")
		// The title must be the FIRST line only (multi-line goal, not the whole thing).
		Expect(want).To(Equal("coxswain: Add a TODO comment at the top of README.md."))
	})
})
