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
	"fmt"
	"strconv"
	"strings"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/deliverytitle"
	"github.com/papawattu/coxswain/internal/policy"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// agentPodSpec builds the sandbox pod's container set (the agent container
// and the pod's phase-init / memory copy-in init containers; the first clone
// no longer runs in this pod — I284: the <loop>-clone Job) and the pod's
// volume set (S3a, GAP 1). Extracted from ensureSandbox for readability and
// cyclomatic-complexity budget: the agent's zero-credential hardening (C1,
// ADR-0006), the COX_* operator env (COX_GOAL, COX_MODEL_BASE_URL, the I42d
// egress-proxy names), the S3a clone (I284: now the <loop>-clone Job's pod
// only; the git credential Secret is mounted into the Job pod ONLY), and the
// bounded emptyDir volumes (I36 sizeLimits) all live here, not in
// ensureSandbox's CreateOrUpdate closure.
//
// hasModel mirrors ensureSandbox's P1 gate: COX_MODEL_BASE_URL is set only when
// a model endpoint is configured (no half-configured proxy).
// applyAgentLimitOverrides applies the memory and CPU overrides to the agent
// limits (D147: only those two are overridable). A nil overrides list is a
// no-op.
func applyAgentLimitOverrides(limits, overrides corev1.ResourceList) {
	for _, res := range []corev1.ResourceName{corev1.ResourceMemory, corev1.ResourceCPU} {
		if q, ok := overrides[res]; ok {
			limits[res] = q
		}
	}
}

// runnerTuningEnv is the reference runner's per-Loop settings from spec.loop, as
// COX_* env vars. An absent field sets nothing, so the runner's default stands.
func runnerTuningEnv(cfg coxv1alpha1.LoopSettings) []corev1.EnvVar {
	var env []corev1.EnvVar
	// F46: the per-request model timeout (spec.loop.modelTimeoutSeconds).
	// Operator-set like the rest of COX_*; absent leaves the runner's
	// compiled-in default.
	if t := cfg.ModelTimeoutSeconds; t != nil && *t > 0 {
		env = append(env, corev1.EnvVar{Name: coxModelTimeout, Value: fmt.Sprintf("%ds", *t)})
	}
	// T-133: the time limit for one shell command
	// (spec.loop.shellTimeoutSeconds); absent leaves the runner's default.
	if t := cfg.ShellTimeoutSeconds; t != nil && *t > 0 {
		env = append(env, corev1.EnvVar{Name: coxShellTimeout, Value: fmt.Sprintf("%ds", *t)})
	}
	// T-28: the model-round cap (spec.loop.maxSteps). Operator-set like
	// the rest of COX_*; absent leaves the runner's compiled-in default
	// (25). A run that burns the budget without a final answer exits
	// blocked, which the operator's bounded PhaseBlocked hold counts and
	// surfaces — raise the budget instead of editing the runner image.
	if s := cfg.MaxSteps; s != nil && *s > 0 {
		env = append(env, corev1.EnvVar{Name: coxMaxSteps, Value: strconv.Itoa(int(*s))})
	}
	// T-29: the PLAN.md cap (spec.loop.planMaxBytes). Operator-set like
	// the rest of COX_*; absent leaves the runner's compiled-in 16384-byte
	// default. A value outside 1024-65536 fails the runner at startup
	// (the CRD rejects the same range at the spec level). Planning runs
	// need the model, so this rides the hasModel block like the other
	// runner tuning knobs.
	if p := cfg.PlanMaxBytes; p != nil && *p > 0 {
		env = append(env, corev1.EnvVar{Name: coxPlanMaxBytes, Value: fmt.Sprintf("%d", *p)})
	}
	return env
}

func agentPodSpec(ctx context.Context, r *LoopReconciler, loop *coxv1alpha1.Loop, hasModel bool) ([]corev1.Container, []corev1.Container, []corev1.Volume) {
	nonRootUID := int64(65532)
	nonRootGID := int64(65532)
	falseP := false
	trueP := true
	readOnlyRootfs := true
	agentImage := r.sandboxImage()
	if loop.Spec.Agent.Image != "" {
		agentImage = loop.Spec.Agent.Image
	}
	// S3b (GAP 1): agent execution. The operator sets COX_GOAL (the I34-protected
	// COX_* namespace) carrying spec.goal, and runs the runner's entrypoint ONLY
	// when the agent image is the runner (spec.agent.image empty, or equal to
	// --runner-image); any other image keeps the 'sleep infinity' stand-in (an
	// explicit opt-out for debugging pods / non-runner images). No runner
	// detection by image name beyond this exact match / empty.
	isRunner := runnerRuns(r, loop)
	// When spec.agent.image is empty and isRunner, the agent image is the
	// runner (not the generic sandbox default) so /usr/local/bin/runner exists.
	// D147: a harness Loop runs the image the operator pins for the harness
	// (an adapter image carries /usr/local/bin/runner too).
	if isRunner && loop.Spec.Agent.Image == "" {
		agentImage = r.RunnerImage
		if hi := harnessImage(r, loop); hi != "" {
			agentImage = hi
		}
	}
	agentCommand := []string{"sh", "-c", "sleep infinity"}
	if isRunner {
		// The runner's flags (S3 acceptance, 2026-10-02):
		//   -extra-body: the local Qwen vLLM serves a thinking model; without
		//     chat_template_kwargs.enable_thinking=false the model's tool calls
		//     land in the reasoning output and the model loop cannot make
		//     progress (verified: a runner without the flag burns all 25 steps
		//     in reasoning and blocks). It is a server-tuning knob merged into
		//     every chat-completions request body (runner.ExtraBody) — not
		//     part of the standard OpenAI schema.
		// max-steps is left at the runner's default (25); the operator
		// overrides it per Loop via spec.loop.maxSteps (COX_MAX_STEPS, T-28).
		agentCommand = []string{
			"/usr/local/bin/runner",
			"-extra-body",
			`{"chat_template_kwargs":{"enable_thinking":false}}`,
		}
	}
	agentEnv := make([]corev1.EnvVar, 0, len(loop.Spec.Agent.Env)+3)
	agentEnv = append(agentEnv, corev1.EnvVar{Name: "HOME", Value: "/scratch"})
	// F13: point Go's build temp dir at the workspace PVC (bounded —
	// workspacePVCSpec) rather than the /tmp emptyDir (1Gi default,
	// evicted when full: "Usage of EmptyDir volume 'tmp' exceeds the
	// limit '1Gi'" — dogfood6-p5e, 2026-10-19). GOTMPDIR defaults to /tmp,
	// so a go build/test on a real repo fills /tmp and the pod is evicted.
	// (GOCACHE used to fall into /scratch via HOME; T-26 below points it at
	// the sized /tmp instead.)
	// The dir lives INSIDE the operator-owned .coxswain dir (runner.gotmpPath)
	// so commitWorkspace's :exclude pathspec keeps a leftover go-build* work
	// dir OUT of the verified commit: Go removes them only on a clean exit,
	// so a killed / timed-out / `go test -work` agent leaves them behind.
	// Because the PVC is bounded, the phase-init empties .coxswain/gotmp at
	// every phase start (rm then mkdir) so a run of leftovers cannot grow to
	// ENOSPC the agent in the repo itself (the /tmp eviction this replaces).
	// (The original F13 location /workspace/.gotmp was NOT inside .coxswain
	// and the leftover dirs were committed and delivered — review #178 P1.)
	agentEnv = append(agentEnv, corev1.EnvVar{Name: "GOTMPDIR", Value: "/workspace/" + gotmpDir})
	// T-26: Go's build cache and module cache default into the agent's HOME,
	// which is the 350Mi scratch emptyDir (HOME=/scratch above) — building
	// anything bigger than a small package fills it and the pod is evicted
	// ("Usage of EmptyDir volume scratch exceeds the limit 350Mi", seen on
	// T-22's Loop). The /tmp emptyDir is sized by spec.agent.tmpSizeLimit
	// (default 1Gi, the tmpSizeLimit() below), so the caches live there.
	// T-222: GOPATH belongs on /tmp too — Go keeps the checksum database
	// under $GOPATH/pkg/sumdb, the image's /go does not exist, and the root
	// filesystem is read-only, so `go mod download` of a module whose hash is
	// not in go.sum fails (homelab v0.3.11, Loop dt). The verify Job sets
	// GOPATH=/tmp/gopath (loop_verify_job.go); the agent must match.
	// Not operator-reserved like COX_*: a Loop-provided
	// GOCACHE/GOMODCACHE/GOPATH (spec.agent.env) is appended after this and
	// wins, the same last-wins semantics GOTMPDIR has.
	agentEnv = append(agentEnv,
		corev1.EnvVar{Name: "GOCACHE", Value: "/tmp/go-build"},
		corev1.EnvVar{Name: "GOMODCACHE", Value: "/tmp/go-mod"},
		corev1.EnvVar{Name: "GOPATH", Value: "/tmp/gopath"},
	)
	// T-223: git must trust the /workspace repo from the agent's own shell.
	// The workspace volume's mount point is root-owned (the clone init
	// container runs as root) while the agent runs as 65532, so without this
	// git refuses the repo ("detected dubious ownership in repository at
	// '/workspace'", exit 128) and every git call the agent makes fails —
	// including `go build ./...`, which stamps VCS status by default (homelab
	// v0.3.11, Loop dt: git status at tool-trace step 17, go build at step 5;
	// the verify pod's checks pass because verifyCheckEnv carries the same
	// env). The runner's own git calls already pass -c safe.directory per
	// command (runner/phase.go gitC); the agent's shell did not have it. The
	// env form (GIT_CONFIG_COUNT/KEY/VALUE — the verify Job's
	// verifyGitSafeEnv pattern, reused by the judge's diff init) covers every
	// git invocation the agent makes, with no argv control and no config file
	// written into the shared workspace. Only /workspace is trusted — the same
	// scope as the runner's flag. Not operator-reserved like COX_*: a
	// Loop-provided GIT_CONFIG_* var (spec.agent.env) is appended after this
	// and wins, the same last-wins semantics GOTMPDIR has.
	// Mutation: drop any of the three env vars — the C1 hardening spec FAILS.
	agentEnv = append(agentEnv,
		corev1.EnvVar{Name: gitConfigCountKey, Value: "1"},
		corev1.EnvVar{Name: gitConfigKey0, Value: verifySafeDirectory},
		corev1.EnvVar{Name: gitConfigValue0Key, Value: agentWorkspaceMount},
	)
	// S3 (GAP 1): the goal, set by the operator only (COX_* is I34-protected).
	// The runner reads it as its prompt; a non-runner image ignores it.
	agentEnv = append(agentEnv, corev1.EnvVar{Name: coxGoal, Value: kubeletLiteral(loop.Spec.Goal)})
	agentEnv = append(agentEnv, acceptanceCheckEnv(loop)...)
	// P5e (R28 I94): the derived delivery title, set by the operator only
	// (COX_* is I34-protected). The runner uses it as the implement-commit
	// subject; the deliver Job uses the same string for the PR title, so the
	// commit subject and the PR title match.
	title := kubeletLiteral(deliverytitle.Title(loop.Spec.Goal))
	agentEnv = append(agentEnv, corev1.EnvVar{Name: coxDeliveryTitle, Value: title})
	// C2 (ADR-0006 item 2): the agent holds no model key. It talks to the local
	// proxy sidecar (COX_MODEL_BASE_URL), which holds the key and injects auth.
	// The operator sets this; a Loop cannot override it (COX_* names are
	// rejected at admission, I34) so the agent cannot be pointed past the proxy.
	// Only set when a model endpoint exists (P1: no half-configured proxy).
	if hasModel {
		agentEnv = append(agentEnv, corev1.EnvVar{Name: coxModelBaseURL, Value: r.proxyServiceURL(loop.Name, loop.Namespace)})
		// COX_MODEL: the model name the runner sends in /chat/completions.
		// Set from spec.agent.model (the operator's choice, not the Loop's
		// — a Loop cannot set COX_* names, I34). Empty = the runner's default
		// ("local-model"); vLLM ignores the model field but a strict server
		// would reject an unknown model name.
		if loop.Spec.Agent.Model != "" {
			agentEnv = append(agentEnv, corev1.EnvVar{Name: "COX_MODEL", Value: loop.Spec.Agent.Model})
		}
		agentEnv = append(agentEnv, runnerTuningEnv(loop.Spec.Loop)...)
	}
	// I42d: when the egress proxy is expected (network allows present, or the
	// policy cannot be read — the fail-closed needsEgressProxy gate), the agent
	// routes external HTTP egress through the operator's egress proxy and model
	// calls bypass it. Standard (unprefixed) names so any HTTP client picks
	// them up. The COX_MODEL_BASE_URL host is in NO_PROXY so model calls go
	// straight to the model proxy. A user spec.agent.env var that collides
	// with one of these operator names is DROPPED: the operator value wins
	// (an agent that could re-route its own egress away from the egress proxy
	// would defeat the network allowlist).
	if needsEgressProxy(ctx, r, loop) {
		noProxy := r.egressNOProxy(ctx, loop)
		agentEnv = append(agentEnv, r.operatorProxyEnv(loop.Name, loop.Namespace)...)
		agentEnv = append(agentEnv,
			corev1.EnvVar{Name: envNoProxy, Value: noProxy},
			corev1.EnvVar{Name: envNoProxyLower, Value: noProxy},
		)
	}
	// D41d: the COX_TOOL_<NAME>_URL env per tool in the effective policy.
	// The tool proxy Service FQDN (the agent reaches the tool proxy directly,
	// not through the egress proxy — the tool proxy host is in NO_PROXY).
	if ep, err := r.effectivePolicy(ctx, loop); err == nil && len(ep.Tools) > 0 {
		for _, t := range ep.Tools {
			agentEnv = append(agentEnv, r.toolEnv(loop.Name, loop.Namespace, t))
		}
	}
	for _, e := range loop.Spec.Agent.Env {
		if isOperatorProxyEnv(e.Name) || isToolEnv(e.Name) || isOperatorCoxEnv(e.Name) {
			// A user spec.agent.env var colliding with the operator-owned proxy
			// names is dropped (I42d): the operator value wins so the agent
			// cannot re-route its egress away from the egress proxy. A
			// COX_TOOL_<NAME>_URL var is also reserved (D41d): the agent cannot
			// re-route a tool URL away from the tool proxy. An operator-owned
			// COX_* env (COX_GOAL, COX_DELIVERY_TITLE) is reserved too: the
			// agent cannot override the goal or the derived delivery title. A
			// non-colliding name falls through and is preserved.
			continue
		}
		agentEnv = append(agentEnv, corev1.EnvVar{Name: e.Name, Value: e.Value})
	}
	// F5 follow-up (P1): the ephemeral-storage LIMIT must be derived from the
	// emptyDir VOLUMES (scratch + tmp + a writable-layer headroom), not
	// hard-coded. EmptyDir usage counts toward the pod's ephemeral storage, so
	// a hard 1Gi cap with scratch(350Mi) + tmp(1Gi) = 1.35Gi of sizeLimits
	// means /tmp effectively gets ~650Mi and a user who sets
	// tmpSizeLimit: 2Gi hits the same 1Gi ceiling with a less obvious message.
	// Deriving it from the volumes keeps the I36/ADR-0006 property that every
	// agent is bounded: raising tmpSizeLimit raises the cap consistently.
	// scratch (350Mi) + tmp + headroom (256Mi writable-layer floor);
	// default: 350Mi + 1Gi + 256Mi = 1.6Gi; tmpSizeLimit=2Gi: 350Mi+2Gi+256Mi.
	agentEphemeral := newLimit("350Mi")
	agentEphemeral.Add(*tmpSizeLimit(loop))
	agentEphemeral.Add(*newLimit("256Mi"))
	agentLimits := corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse("500m"),
		corev1.ResourceMemory:           resource.MustParse("512Mi"),
		corev1.ResourceEphemeralStorage: *agentEphemeral,
	}
	// D147: a harness may need more than the reference runner (a Node or
	// Python CLI plus the repo's own build); the operator sets that per
	// harness. Only memory and CPU are overridable.
	if h := loop.Spec.Agent.Harness; h != "" && isRunner {
		applyAgentLimitOverrides(agentLimits, r.AgentHarnessLimits[h])
	}
	// The reference runner (spec.agent.harness unset) keeps the 512Mi/500m
	// defaults unless the operator raises them with --runner-limits.
	if loop.Spec.Agent.Harness == "" && isRunner {
		applyAgentLimitOverrides(agentLimits, r.RunnerLimits)
	}
	// R59 I274 / D143(a): in the Planning phase the agent mounts the
	// workspace READ-ONLY (the kubelet enforces it; a `git commit` or an
	// edit to a tracked file fails because .git is read-only), with a
	// second, writable subPath mount of the same volume at
	// /workspace/.coxswain so the runner's own writes (PLAN.md, the claim,
	// conversation.json, result.json, gotmp) still work. Every other phase
	// mounts the workspace writable, as before.
	workspaceMount := corev1.VolumeMount{Name: workspaceVolumeName, MountPath: agentWorkspaceMount}
	if loop.Status.DesiredPhase == coxv1alpha1.LoopPhasePlanning {
		workspaceMount.ReadOnly = true
	}
	agentMounts := []corev1.VolumeMount{workspaceMount}
	if loop.Status.DesiredPhase == coxv1alpha1.LoopPhasePlanning {
		// Writable .coxswain on top of the read-only tree; the phase-init
		// container (still writable) has already created .coxswain/gotmp.
		agentMounts = append(agentMounts, corev1.VolumeMount{
			Name:      workspaceVolumeName,
			MountPath: agentWorkspaceMount + "/.coxswain",
			SubPath:   ".coxswain",
		})
	}
	agentContainer := corev1.Container{
		Name:  "agent",
		Image: agentImage,
		// S3b: the agent's Command is the runner's entrypoint when the image
		// is the runner (isRunner above); otherwise the 'sleep infinity'
		// stand-in keeps the container alive for a manual / non-runner image.
		Command: agentCommand,
		Env:     agentEnv,
		Resources: corev1.ResourceRequirements{
			Limits: agentLimits,
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
		},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &falseP,
			RunAsNonRoot:             &trueP,
			RunAsUser:                &nonRootUID,
			RunAsGroup:               &nonRootGID,
			ReadOnlyRootFilesystem:   &readOnlyRootfs,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		VolumeMounts: append(agentMounts,
			corev1.VolumeMount{Name: "scratch", MountPath: agentScratchMount},
			// P1 (R13): a writable /tmp so go build / mktemp / any tool that
			// honors TMPDIR or hard-codes /tmp works under a read-only rootfs.
			corev1.VolumeMount{Name: "tmp", MountPath: agentTmpMount},
		),
	}
	// S3a (GAP 1): the workspace clone materialises the workspace (clones
	// spec.workspace.repo @ ref into the 'workspace' volume and writes the
	// resolved SHA to baseCommitFile). I284: it runs in the <loop>-clone Job's
	// pod (buildCloneJob), not here — the init container is no longer built
	// (see the I284 note below); the credential Secret is mounted into the
	// Job pod ONLY (ADR-0006 — zero credentials in the agent).
	var initContainers []corev1.Container
	// fence-wait (D38; homelab brief 2026-11-07): the FIRST init container
	// waits until the pod's own NetworkPolicy refuses the node's kubelet. CNIs
	// that program policy asynchronously (k3s kube-router: 0.05-1.2s after the
	// first container starts; Calico without policy_setup_timeout_seconds)
	// leave a new pod unfenced for that window. Without this the agent itself
	// could start inside it. A budget
	// that runs out exits FenceWaitTimeoutExit: the kubelet retries the init
	// container and the agent never starts (fail-closed), surfaced as
	// SandboxFenceNotReady (applySandboxFenceNotReady).
	if fw, ok := r.sandboxFenceWait(); ok {
		initContainers = append(initContainers, fw)
	}
	// I284 / D146 (a): the first clone no longer runs in this pod. It used to
	// be the init-workspace init container (the git clone with the credential
	// mounted), present only while status.baseCommit was empty (ADR-0005 D10:
	// once pinned, the PVC already holds the repo). NetworkPolicy has no
	// per-container scoping, so that container's repo egress rule was
	// pod-wide — the agent container could reach the repo host for the whole
	// Loop's life (the I284 finding). The clone now runs in the dedicated
	// operator-owned Job <loop>-clone (ensureCloneJob,
	// docs/I284A-CLONE-JOB.md) with its OWN NetworkPolicy and its OWN copy of
	// the credential (ADR-0006 holds: the credential is never present next to
	// the agent container). The sandbox is held Suspended by the clone gate
	// (cloneGateSuspended) FAIL-CLOSED while status.baseCommit is empty and,
	// once pinned, while the clone pod still exists (it holds the RWO
	// workspace PVC).
	// S4 (ADR-0004; B3 approval files): the phase-init container materialises
	// the operator's status.desiredPhase into <workspace>/.coxswain/
	// desired-phase (the runner's read channel; the operator is the sole
	// writer of the phase — ADR-0004) AND status.iteration into
	// <workspace>/.coxswain/iteration (the runner's iteration marker). The
	// runner is one-shot per phase: it reads the desired phase, does that
	// phase's work, and exits with the claim in its termination message. It
	// is ALWAYS present (the phase machine is core, not workspace-gated) and
	// runs AFTER the workspace init so the .coxswain dir exists (the
	// workspace init creates it; a fresh emptyDir has none). A fresh
	// phase-init per pod recreation is the mechanism that re-writes the
	// desired phase after a phase advance (recycleSandboxForPhase deletes the
	// sandbox; this init re-runs on the new pod). The phase value is a fixed
	// enum (CRD-validated on status.desiredPhase), passed verbatim to the init
	// binary as an argv element (no shell interpolation, so an unusual-but-
	// valid value cannot inject). The iteration value is the authoritative iteration count
	// (CRD-validated integer): a verify iterate (failed check -> Implementing,
	// iteration+1) writes a NEW value, so the runner's stale-iteration guard
	// (ADR-0005 D11) discards the prior success result.json and does fresh
	// model work against the failing check instead of re-emitting the old
	// claim.
	//
	// B3 (PLAN-BETA / PLAN.md Phase 4): the same phase-init ALSO materialises
	// the two plan-approval files (plan-hash + plan-feedback) into
	// <workspace>/.coxswain/ — the operator is the sole writer of the
	// approval signals, the runner is the sole reader. The values are read
	// from the Loop's status conditions (PlanApproved.message carries the
	// plan's SHA-256; PlanRejected.message carries the rejection reason) and
	// passed to the phase-init binary as argv. An empty value REMOVES the
	// file (the runner reads the file as the "current" signal; a stale file
	// from a prior phase run must not leak into the next plan).
	//
	// D154 (mechanism (a), owner decision 12-03): the phase-init is
	// SHELL-FREE — the container execs the operator-image binary
	// /usr/local/bin/coxswain-init directly (ONE exec, no /bin/sh -c), so a
	// shell-free exec allowlist under KubeArmor Block enforcement does not
	// block the init and wedge the sandbox. The image is the operator's own
	// (--memory-writer-image: the only deployment image guaranteed to carry
	// the operator binaries).
	planHash, planFeedback := r.planApprovalFiles(loop)
	initContainers = append(initContainers, corev1.Container{
		Name:      phaseInitContainerName,
		Image:     r.memoryWriterImage(),
		Resources: sandboxInitResources(),
		Command:   phaseInitCommand(loop.Status.DesiredPhase, loop.Status.Iteration, loop.Status.PlanAttempt, planHash, planFeedback, verifyFeedback(loop)),
		VolumeMounts: []corev1.VolumeMount{
			{Name: workspaceVolumeName, MountPath: agentWorkspaceMount},
		},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &falseP,
			RunAsNonRoot:             &trueP,
			RunAsUser:                &nonRootUID,
			RunAsGroup:               &nonRootGID,
			ReadOnlyRootFilesystem:   &readOnlyRootfs,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	})
	volumes := []corev1.Volume{
		// S4 review P1 (R17): the workspace volume is backed by the per-Loop
		// PVC (<loop>-workspace, ensureWorkspacePVC) so it SURVIVES the
		// per-phase pod recycle — a fresh emptyDir per phase wiped PLAN.md and
		// every Implementing edit (the phase machine ran, but the SDLC it
		// drives saw the untouched base commit at every phase boundary). The
		// PVC is controller-owned by the Loop (GC'd with it); the clone script
		// is idempotent on it (I77: a completed clone's success marker is
		// skipped, not wiped).
		// scratch + tmp stay emptyDir (ephemeral, per-pod).
		{Name: workspaceVolumeName, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
			ClaimName: workspacePVCName(loop.Name),
		}}},
		{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
			SizeLimit: newLimit("350Mi"),
		}}},
		{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
			SizeLimit: tmpSizeLimit(loop),
		}}},
	}
	// I284 / D146 (a): the git credential Secret is NO LONGER a volume on the
	// sandbox pod. It used to be a volume ONLY to reach the init-workspace
	// init container (the first clone), mounted read-only, the agent having no
	// such mount (ADR-0006: zero credentials in the agent); the Secret MUST
	// be a standard kubernetes.io/basic-auth Secret carrying the keys
	// 'username' and 'password' (the same shape as the samples
	// 'samples-git-cred'), the items mapping mounting ONLY those two keys.
	// The clone now runs in the <loop>-clone Job (buildCloneJob), which mounts
	// the credential into the Job pod only — the agent-controlled
	// /workspace/.git is never next to a mounted credential.
	if isRunner {
		volumes = r.addEnforcementProof(ctx, loop, &agentContainer, volumes)
	}
	return []corev1.Container{agentContainer}, initContainers, volumes
}

// tmpSizeLimit returns the /tmp emptyDir sizeLimit for the agent container
// (F5, dogfood: the default 100Mi was too small for agentic work — the
// agent's pip/npm caches, build artifacts, and scratch files easily exceed
// it; the dogfood repro showed the agent's /tmp usage hitting the 100Mi
// limit mid-plan, triggering an eviction). The platform default is now 1Gi
// (matching the agent container's ephemeral-storage limit, so /tmp is the
// largest scratch space available). When the Loop's spec.agent.tmpSizeLimit
// is set, it uses that value instead (an override for Loops that need more
// or less). The value is validated by the CRD schema (pattern:
// ^[0-9]+(Mi|Gi|T)?$), so a malformed value is rejected at admission.
func tmpSizeLimit(loop *coxv1alpha1.Loop) *resource.Quantity {
	if loop.Spec.Agent.TmpSizeLimit != "" {
		return newLimit(loop.Spec.Agent.TmpSizeLimit)
	}
	return newLimit("1Gi")
}

// egressNOProxy is the agent's NO_PROXY value (I42d): the model proxy Service
// (short + FQDN form, so model calls — which hit COX_MODEL_BASE_URL, the model
// proxy's .svc URL — bypass the egress proxy) + localhost/loopback. The model
// proxy's host matches the COX_MODEL_BASE_URL host, which is what proxy clients
// match NO_PROXY by. D41d: the tool proxy FQDNs are also in NO_PROXY when tools
// are present (the agent talks to the tool proxy directly, not through the
// egress proxy — the tool proxy FQDNs are COX_TOOL_<NAME>_URL hosts).
func (r *LoopReconciler) egressNOProxy(ctx context.Context, loop *coxv1alpha1.Loop) string {
	proxySvc := proxyServiceName(loop.Name)
	domain := r.clusterDomain()
	noProxy := []string{
		proxySvc + "." + loop.Namespace + ".svc",
		proxySvc + "." + loop.Namespace + ".svc." + domain,
		"localhost",
		"127.0.0.1",
	}
	// D41d: the tool proxy FQDNs (the agent reaches the tool proxy directly).
	// The effectivePolicy call is idempotent; a nil err means no policy refs or
	// all policies absent (default-deny), which means no tools.
	if ep, err := r.effectivePolicy(ctx, loop); err == nil {
		for _, t := range ep.Tools {
			fqdn := r.toolProxyFQDN(loop.Name, loop.Namespace, t.Name)
			noProxy = append(noProxy, fqdn)
		}
	}
	return strings.Join(noProxy, ",")
}

// operatorProxyEnvNames are the agent env var names the operator owns for the
// egress proxy (I42d): the standard proxy vars in BOTH cases (clients are
// inconsistent about case — curl reads only lowercase http_proxy, Go reads
// either, wget/pip/npm/git/apt mostly lowercase) + ALL_PROXY, which clients
// also honour. A user spec.agent.env var with one of these names is dropped:
// the operator value wins, so the agent cannot re-route its egress away from
// the egress proxy (the network allowlist is operator policy). ALL_PROXY is
// reserved (not emitted): it would catch model traffic, which must bypass the
// egress proxy via NO_PROXY.
var operatorProxyEnvNames = map[string]struct{}{
	envHTTPSProxy:    {},
	envHttpsProxy:    {},
	envHTTPProxy:     {},
	envHttpProxy:     {},
	envNoProxy:       {},
	envNoProxyLower:  {},
	envAllProxy:      {},
	envAllProxyLower: {},
}

// isToolEnv reports whether a spec.agent.env var name is a reserved
// COX_TOOL_<NAME>_URL name (D41d: the agent cannot re-route a tool URL away
// from the tool proxy — the operator sets it, not the agent). The reserved
// prefix is COX_TOOL_ and the suffix is _URL; a name that does not match that
// shape is not a tool env (it falls through and is preserved).
func isToolEnv(name string) bool {
	return strings.HasPrefix(name, "COX_TOOL_") && strings.HasSuffix(name, "_URL") && len(name) > len("COX_TOOL_")+len("_URL")
}

// acceptanceCheckEnv returns one COX_ACCEPTANCE_CHECK_<i> env var per
// spec.verify.acceptanceChecks entry, so the agent knows which commands the
// verify Job will run. One var per check, not one list: Linux limits a single
// env string to 128 KiB, and 16 checks of the maximum length can pass that.
func acceptanceCheckEnv(loop *coxv1alpha1.Loop) []corev1.EnvVar {
	env := make([]corev1.EnvVar, 0, len(loop.Spec.Verify.AcceptanceChecks))
	for i, check := range loop.Spec.Verify.AcceptanceChecks {
		env = append(env, corev1.EnvVar{
			Name:  coxAcceptanceCheckPrefix + strconv.Itoa(i),
			Value: kubeletLiteral(check),
		})
	}
	return env
}

// isOperatorCoxEnv reports whether a spec.agent.env var name is an
// operator-owned COX_* name the operator sets on the agent (COX_GOAL,
// P5e/R28 I94 COX_DELIVERY_TITLE, COX_ACCEPTANCE_CHECK_<i>). Defence in depth: the CRD already
// rejects any spec.agent.env name starting COX_ (I34), so this check is
// unreachable in practice; it guards against a future CRD relaxation.
// A user var with one of these names is dropped: the operator value wins
// (the agent cannot override the goal or the derived delivery title).
func isOperatorCoxEnv(name string) bool {
	switch name {
	case coxGoal, coxDeliveryTitle:
		return true
	}
	return strings.HasPrefix(name, coxAcceptanceCheckPrefix)
}

// toolEnv is the COX_TOOL_<NAME>_URL env var for one tool in the effective
// policy (D41d, ADR-0008): the tool proxy's Service FQDN, built from
// toolProxyServiceName + the cluster domain (the agent talks to the tool
// proxy directly, not through the egress proxy — the tool proxy host is in
// NO_PROXY via egressNOProxy which includes the tool proxy FQDNs when tools
// are present).
func (r *LoopReconciler) toolEnv(loopName, ns string, t coxv1alpha1.ToolSpec) corev1.EnvVar {
	return corev1.EnvVar{
		Name:  "COX_TOOL_" + strings.ToUpper(t.Name) + "_URL",
		Value: r.toolProxyServiceURL(loopName, ns, t.Name),
	}
}

// toolProxyServiceURL is the tool proxy's Service FQDN as a URL (D41d):
// http://<loop>-tool-<name>.<ns>.svc.<domain>:8080. The agent uses this as
// COX_TOOL_<NAME>_URL — the tool proxy is the agent's only route to the
// tool's upstream (the credential never reaches the agent, ADR-0006/D41).
func (r *LoopReconciler) toolProxyServiceURL(loopName, ns, toolName string) string {
	return fmt.Sprintf("http://%s.%s.svc.%s:%d", toolProxyServiceName(loopName, toolName), ns, r.clusterDomain(), toolProxyPort)
}

// toolProxyFQDN returns the tool proxy's Service FQDN (D41d, for the agent's
// KubeArmor DNS allowlist): <loop>-tool-<name>.<ns>.svc. The FQDN (not
// FQDN:port) is what KubeArmor matchDNSQueries compares against. Wired into
// the KubeArmor enforcer at construction (R16 I44 item 1: the enforcer does
// not build it from a literal).
func (r *LoopReconciler) toolProxyFQDN(loopName, ns, toolName string) string {
	return fmt.Sprintf("%s.%s.svc", toolProxyServiceName(loopName, toolName), ns)
}

// operatorProxyEnv returns the operator-owned proxy env vars for the egress
// proxy (I42d): HTTPS_PROXY/https_proxy and HTTP_PROXY/http_proxy point at
// the egress proxy Service. NO_PROXY/no_proxy are appended by the caller
// (they carry the per-Loop egressNOProxy value).
func (r *LoopReconciler) operatorProxyEnv(loopName, namespace string) []corev1.EnvVar {
	proxyURL := r.egressProxyServiceURL(loopName, namespace)
	return []corev1.EnvVar{
		{Name: envHTTPSProxy, Value: proxyURL},
		{Name: envHttpsProxy, Value: proxyURL},
		{Name: envHTTPProxy, Value: proxyURL},
		{Name: envHttpProxy, Value: proxyURL},
	}
}

// isOperatorProxyEnv reports whether name is one of the operator-owned proxy
// env names (I42d).
func isOperatorProxyEnv(name string) bool {
	_, ok := operatorProxyEnvNames[name]
	return ok
}

// phaseInitCommand (S4, ADR-0004; B3 approval files; D154 mechanism (a))
// returns the phase-init container's argv: ONE exec of the operator-image
// binary /usr/local/bin/coxswain-init (internal/initcmds), no shell. The
// binary materialises status.desiredPhase into <workspace>/.coxswain/
// desired-phase (the one-shot runner's read channel), status.iteration into
// .coxswain/iteration, the I42b plan-attempt marker into .coxswain/
// plan-attempt, and — for the B3 approval gate — the plan-hash +
// plan-feedback files (written when non-empty, REMOVED when empty — a stale
// file from a prior plan run must not leak into the next plan). The operator
// is the sole writer of all the files (ADR-0004 / B3); the runner is the
// sole reader.
//
// The values travel as separate argv entries, so a plan-feedback reason with
// quotes, newlines or shell metacharacters is written VERBATIM — the F37
// injection-safety property now holds by construction (there is no shell to
// quote for). An EMPTY desired phase writes no phase files (the runner waits
// for the operator to set one), still emptying the F13 gotmp dir.
//
// D154: this replaces the phaseInitScript sh script. The binary is
// operator-controlled code at the same trust level as the operator (the
// coxswain-memory-write pattern); its path is the operator-owned KAP exec
// entry (policy.InitBinaryPath) the enforcer adds to the pod-wide process
// allowlist when the user's exec list is non-empty.
func phaseInitCommand(desiredPhase coxv1alpha1.LoopPhase, iteration, planAttempt int, planHash, planFeedback, verifyFeedback string) []string {
	// The --flag=value form: a value that starts with a dash (a user
	// rejection reason) is still the flag's value, not a flag name.
	command := []string{
		policy.InitBinaryPath, "phase-init",
		"--dest=" + agentWorkspaceMount,
		"--phase=" + string(desiredPhase),
		"--iteration=" + strconv.Itoa(iteration),
		"--plan-attempt=" + strconv.Itoa(planAttempt),
		"--plan-hash=" + planHash,
		"--plan-feedback=" + kubeletLiteral(planFeedback),
	}
	// T-119: only when there is something to say. The binary removes the file
	// without the flag, and the pod of a Loop with no failed check is unchanged.
	if verifyFeedback != "" {
		command = append(command, "--verify-feedback="+kubeletLiteral(verifyFeedback))
	}
	return command
}
