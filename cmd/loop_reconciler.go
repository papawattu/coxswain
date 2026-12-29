// D76/D102 (R45 review, PR #380 P2): the LoopReconciler construction lives
// here (not inline in main) so main's flag-to-reconciler wiring is covered by
// a test. main builds newLoopReconcilerOptions from the parsed flags through
// buildLoopReconcilerOptions (R46 I207 M7b: the flag->options mapping is this
// non-test helper, executed by its cmd test on a scratch FlagSet), then calls
// newLoopReconciler, which maps every option onto the reconciler. A missed or
// wrong wiring (e.g. SecretOptInRequired no longer fed from --secret-opt-in)
// fails a cmd test, not a production install.
package main

import (
	"context"
	"flag"
	"fmt"
	"strconv"
	"time"

	"github.com/papawattu/coxswain/internal/alerts"
	"github.com/papawattu/coxswain/internal/cni"
	"github.com/papawattu/coxswain/internal/controller"
	"github.com/papawattu/coxswain/internal/engine"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// newLoopReconcilerOptions carries the flag-derived configuration the
// LoopReconciler is built from. Every field is a parsed operator flag (or
// an operator-derived value such as the operator namespace).
type newLoopReconcilerOptions struct {
	// SecretOptInRequired is the D76/D102 Secret opt-in gate (--secret-opt-in,
	// fail-closed by default: true).
	SecretOptInRequired bool
	// AllowUnenforced is the eBPF escape hatch (--allow-unenforced).
	AllowUnenforced bool
	// AllowUnenforcedNetwork is the CNI escape hatch (--allow-unenforced-network).
	AllowUnenforcedNetwork bool
	// FenceWaitImage is the sandbox fence-wait image (--cni-probe-image).
	FenceWaitImage string
	// FenceWaitBudget bounds the sandbox fence-wait (--cni-fence-wait-budget).
	FenceWaitBudget time.Duration
	// EnforcementProofTimeout is how long the runner waits for the proof that KubeArmor
	// enforces the policy (--enforcement-proof-timeout, ADR-0017).
	EnforcementProofTimeout time.Duration
	// MemoryStorageClass is the memory PVC's StorageClass (--memory-storage-class;
	// empty = the cluster default).
	MemoryStorageClass string
	// MemoryWriterImage is the operator's own image (--memory-writer-image).
	// It is the image every operator-binary container runs: the P5b
	// memory-writer Job, the verify-scan init and judge Job, AND (D154 (a)) the
	// sandbox's phase-init and memory-copy-in init containers. REQUIRED — an
	// empty value is fatal at startup (validateNewLoopReconcilerOptions): the
	// operator image is the only deployment image guaranteed to carry the
	// operator binaries, so an empty value would wedge every sandbox's init
	// phase with no Event or condition (R26 I90).
	MemoryWriterImage string
	// ClusterDomain is the cluster's service DNS domain (--cluster-domain;
	// empty = cluster.local).
	ClusterDomain string
	// WorkspaceGitImage is the workspace init container image
	// (--workspace-git-image).
	WorkspaceGitImage string
	// RunnerImage is the runner image the operator recognises
	// (--runner-image).
	RunnerImage string
	// AgentHarnesses is the agent adapters a Loop may select, name to pinned
	// image (--agent-harness, D147).
	AgentHarnesses map[string]string
	// AgentHarnessLimits overrides the agent container's limits per harness
	// (--agent-harness …,memory=Q,cpu=Q).
	AgentHarnessLimits map[string]corev1.ResourceList
	// RunnerLimits overrides the agent container's memory and CPU limits for
	// the reference runner (spec.agent.harness unset) (--runner-limits
	// memory=Q,cpu=Q). Empty = the reference runner's 512Mi and 500m.
	RunnerLimits corev1.ResourceList
	// AgentHarnessShellFree is the operator's per-harness attestation that
	// the adapter runs no shell (--agent-harness …,shell=none; D154 (b)).
	AgentHarnessShellFree map[string]bool
	// VerifyImage is the verify Job's default check image (--verify-image).
	VerifyImage string
	// VerifyDeadlineSeconds is the verify Job's activeDeadlineSeconds
	// (--verify-deadline-seconds, T-90 AC2; 0 = the shipped
	// controller.VerifyJobActiveDeadlineDefault of 1800s, sized for a cold
	// download+build+test).
	VerifyDeadlineSeconds int64
	// ToolProxyImage is the tool proxy pods' image (--tool-proxy-image;
	// empty = the reconciler's dev stand-in).
	ToolProxyImage string
	// EgressProxyImage is the egress proxy sidecar image
	// (--egress-proxy-image; empty = the reconciler's dev stand-in).
	EgressProxyImage string
	// DNSForwarderImage is the per-Loop DNS forwarder pods' image
	// (--dns-forwarder-image; empty = the reconciler's dev stand-in. A released
	// install passes the operator image — the forwarder runs the dns-forwarder
	// binary the operator image carries).
	DNSForwarderImage string
	// ProxyImage is the model proxy pods' image (--proxy-image; empty =
	// the reconciler's coxswain-proxy:metering).
	ProxyImage string
	// OperatorNamespace is the operator's namespace
	// (--operator-namespace, default $POD_NAMESPACE).
	OperatorNamespace string
	// LoopNodeSelector is the parsed --loop-node-selector flag (C2 + D101):
	// the node labels every operator-owned Loop workload is pinned to. Empty
	// (the default) = no placement (today's behaviour).
	LoopNodeSelector map[string]string
	// LoopTolerations is the parsed --loop-tolerations flag (C2 + D101):
	// the node tolerations every operator-owned Loop workload carries. Empty
	// (the default) = no tolerations.
	LoopTolerations []corev1.Toleration
}

// newLoopReconciler builds the LoopReconciler from the manager's client and
// scheme, the manager's event recorder, the flag-derived options, and the
// operator-side seams main wires up first (the KubeArmor enforcer, the CNI
// prober, the CNI re-gate source, the alert relay holder). main calls this
// and then SetupWithManager.
func newLoopReconciler(c client.Client, scheme *runtime.Scheme,
	recorder record.EventRecorder, o newLoopReconcilerOptions,
	kaEnforcer *engine.KubeArmorEnforcer,
	cniProber cni.CNIProber,
	cniRegateSource source.TypedSource[reconcile.Request],
	audit *alerts.Holder,
	verifyLogTail func(ctx context.Context, pod *corev1.Pod, container string) (string, error),
) *controller.LoopReconciler {
	return &controller.LoopReconciler{
		Client:                  c,
		Scheme:                  scheme,
		Enforcer:                kaEnforcer,
		AllowUnenforced:         o.AllowUnenforced,
		AllowUnenforcedNetwork:  o.AllowUnenforcedNetwork,
		FenceWaitImage:          o.FenceWaitImage,
		FenceWaitBudget:         o.FenceWaitBudget,
		EnforcementProofTimeout: o.EnforcementProofTimeout,
		MemoryStorageClass:      o.MemoryStorageClass,
		// D76/D102: the Secret opt-in gate (--secret-opt-in, fail-closed by
		// default). The cmd test asserts the default-flag mapping so a
		// missed wiring fails a test, not a production install.
		SecretOptInRequired:   o.SecretOptInRequired,
		MemoryWriterImage:     o.MemoryWriterImage,
		CNIProber:             cniProber,
		CNIRegateSource:       cniRegateSource,
		Audit:                 audit,
		ClusterDomain:         o.ClusterDomain,
		WorkspaceGitImage:     o.WorkspaceGitImage,
		RunnerImage:           o.RunnerImage,
		AgentHarnesses:        o.AgentHarnesses,
		AgentHarnessLimits:    o.AgentHarnessLimits,
		RunnerLimits:          o.RunnerLimits,
		AgentHarnessShellFree: o.AgentHarnessShellFree,
		VerifyImage:           o.VerifyImage,
		// T-90 (AC2): the verify Job's activeDeadlineSeconds (0 = the shipped
		// default; the cmd test pins the flag->option->reconciler wiring).
		VerifyDeadlineSeconds: o.VerifyDeadlineSeconds,
		ToolProxyImage:        o.ToolProxyImage,
		EgressProxyImage:      o.EgressProxyImage,
		DNSForwarderImage:     o.DNSForwarderImage,
		// P2b (ADR-0009): the metering model proxy image (default empty ->
		// the reconciler's coxswain-proxy:metering) and the operator's
		// namespace (the proxy pod's usage-port ingress source).
		ProxyImage:        o.ProxyImage,
		OperatorNamespace: o.OperatorNamespace,
		// C2 + D101: the Loop node-placement flags (empty = no placement, the
		// default; the cmd test pins the wiring like SecretOptInRequired).
		LoopNodeSelector: o.LoopNodeSelector,
		LoopTolerations:  o.LoopTolerations,
		// T-90 (AC1): the dying verify check's stderr tail (best effort — a
		// nil seam or a read error degrades the clause, never the decision).
		VerifyPodLogTail: verifyLogTail,
		// D38: the NetworkEnforced condition-change Event (the manager's
		// recorder posts it as a Kubernetes Event; the re-gate Event lives
		// in the probe Runnable).
		// mgr.GetEventRecorderFor is deprecated in controller-runtime v0.25
		// in favour of mgr.GetEventRecorder (new events.k8s.io/v1 API) — but
		// that returns the new events.EventRecorder (AnnotatedEventf) whose
		// method set differs from LoopReconciler.Recorder (client-go
		// record.EventRecorder). Keep the old (v1 Event, still fully
		// supported) API until the recorder is ported.
		Recorder: recorder,
	}
}

// validateNewLoopReconcilerOptions checks the flag-derived options that MUST
// be configured for the operator to build working sandboxes and returns an
// error for the first missing one. main calls this before newLoopReconciler
// and exits non-zero on an error — fail at startup, not a silent degradation
// (R26 I90: surface the failure before it wedges every sandbox).
//
// D154 (a) follow-up (review P2-1): the sandbox's phase-init and
// memory-copy-in init containers (run on EVERY sandbox) and the memory-writer
// / verify-scan / judge Jobs exec the operator's own binaries
// (/usr/local/bin/coxswain-init, coxswain-memory-write, the scan/judge
// binaries), so they all use --memory-writer-image (the operator image — the
// only deployment image guaranteed to carry those binaries). Before D154 an
// empty flag broke only the terminal memory-writer Job; now it wedges EVERY
// sandbox's init phase. The operator image is build-specific, so there is no
// safe default an empty flag could fall back to — an empty
// --memory-writer-image is therefore FATAL at startup.
func validateNewLoopReconcilerOptions(o newLoopReconcilerOptions) error {
	if o.MemoryWriterImage == "" {
		return fmt.Errorf(
			"--memory-writer-image must be set to the operator's own image: the sandbox's " +
				"phase-init and memory-copy-in init containers (run on every sandbox) and the " +
				"memory-writer / verify-scan / judge Jobs exec the operator binaries " +
				"(e.g. /usr/local/bin/coxswain-init), which only the operator image carries. " +
				"An empty value would wedge every sandbox's init phase with no Event or " +
				"condition (R26 I90). Set it to the operator image, e.g. " +
				"--memory-writer-image=<registry>/coxswain-controller:<tag>")
	}
	return nil
}

// buildLoopReconcilerOptions is main's flag->options wiring (R46 I207, M7b):
// it reads the registered operator flags off the given FlagSet and maps them
// onto the newLoopReconcilerOptions literal. main() calls it on flag.CommandLine
// at startup; TestBuildLoopReconcilerOptions (loop_reconciler_build_test.go)
// calls it on a scratch FlagSet, so the REAL mapping is executed by the test —
// a dropped or mistyped mapping of ANY flag (not just SecretOptInRequired)
// fails the test, not a production install. The placement flags parse through
// the same functions main used to call (loop_placement_flag.go), so a
// malformed token still fails startup with the token named (C2 + D101).
func buildLoopReconcilerOptions(fs *flag.FlagSet) (newLoopReconcilerOptions, error) {
	stringFlag := func(name string) string {
		f := fs.Lookup(name)
		if f == nil {
			return ""
		}
		return f.Value.String()
	}
	boolFlag := func(name string) bool {
		f := fs.Lookup(name)
		if f == nil {
			return false
		}
		b, err := strconv.ParseBool(f.Value.String())
		if err != nil {
			return false
		}
		return b
	}
	durationFlag := func(name string) time.Duration {
		f := fs.Lookup(name)
		if f == nil {
			return 0
		}
		d, err := time.ParseDuration(f.Value.String())
		if err != nil {
			return 0
		}
		return d
	}
	int64Flag := func(name string) int64 {
		f := fs.Lookup(name)
		if f == nil {
			return 0
		}
		v, err := strconv.ParseInt(f.Value.String(), 10, 64)
		if err != nil {
			return 0
		}
		return v
	}
	nodeSelector, err := parseLoopNodeSelector(stringFlag("loop-node-selector"))
	if err != nil {
		return newLoopReconcilerOptions{}, fmt.Errorf("--loop-node-selector: %w", err)
	}
	tolerations, err := parseLoopTolerations(stringFlag("loop-tolerations"))
	if err != nil {
		return newLoopReconcilerOptions{}, fmt.Errorf("--loop-tolerations: %w", err)
	}
	// The repeatable --agent-harness and non-repeatable --runner-limits flags
	// carry their PARSED values on the flag.Value itself (main registers the
	// same types), so the mapping reads them straight off the FlagSet.
	agentHarnesses := newAgentHarnessFlag()
	if f := fs.Lookup("agent-harness"); f != nil {
		if h, ok := f.Value.(*agentHarnessFlag); ok {
			agentHarnesses = h
		}
	}
	runnerLimits := newRunnerLimitsFlag()
	if f := fs.Lookup("runner-limits"); f != nil {
		if h, ok := f.Value.(*runnerLimitsFlag); ok {
			runnerLimits = h
		}
	}
	if fs.Lookup(enforcementProofFlag) != nil && durationFlag(enforcementProofFlag) <= 0 {
		return newLoopReconcilerOptions{}, fmt.Errorf("--%s must be more than 0", enforcementProofFlag)
	}
	return newLoopReconcilerOptions{
		SecretOptInRequired:     boolFlag("secret-opt-in"),
		AllowUnenforced:         boolFlag("allow-unenforced"),
		AllowUnenforcedNetwork:  boolFlag("allow-unenforced-network"),
		FenceWaitImage:          stringFlag("cni-probe-image"),
		FenceWaitBudget:         durationFlag("cni-fence-wait-budget"),
		EnforcementProofTimeout: durationFlag(enforcementProofFlag),
		MemoryStorageClass:      stringFlag("memory-storage-class"),
		MemoryWriterImage:       stringFlag("memory-writer-image"),
		ClusterDomain:           stringFlag("cluster-domain"),
		WorkspaceGitImage:       stringFlag("workspace-git-image"),
		RunnerImage:             stringFlag("runner-image"),
		AgentHarnesses:          agentHarnesses.images,
		AgentHarnessLimits:      agentHarnesses.limits,
		AgentHarnessShellFree:   agentHarnesses.shellFree,
		RunnerLimits:            runnerLimits.limits,
		VerifyImage:             stringFlag("verify-image"),
		VerifyDeadlineSeconds:   int64Flag("verify-deadline-seconds"),
		ToolProxyImage:          stringFlag("tool-proxy-image"),
		EgressProxyImage:        stringFlag("egress-proxy-image"),
		DNSForwarderImage:       stringFlag("dns-forwarder-image"),
		ProxyImage:              stringFlag("proxy-image"),
		OperatorNamespace:       stringFlag("operator-namespace"),
		// C2 + D101: the Loop node-placement flags (parsed above; empty =
		// no placement, today's behaviour).
		LoopNodeSelector: nodeSelector,
		LoopTolerations:  tolerations,
	}, nil
}
