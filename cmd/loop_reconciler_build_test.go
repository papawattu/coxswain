// R46 I207 (M7b): the flag->options wiring is the non-test helper
// buildLoopReconcilerOptions (loop_reconciler.go); this test EXECUTES it on
// a scratch FlagSet (the registered defaults, and --secret-opt-in=false)
// instead of re-typing the mapping. A dropped or mistyped mapping of any flag
// — e.g. SecretOptInRequired hardcoded to false — fails this test, not a
// production install. The flag registrations here mirror main() exactly
// (same names, defaults and custom flag values).
package main

import (
	"flag"
	"strconv"
	"testing"
	"time"

	"github.com/papawattu/coxswain/internal/cni"
	ctrl "github.com/papawattu/coxswain/internal/controller"
	corev1 "k8s.io/api/core/v1"
)

// registerTestOperatorFlags registers the operator's reconciler-relevant
// flags on a scratch FlagSet the same way main() registers them on
// flag.CommandLine.
func registerTestOperatorFlags(t *testing.T) *flag.FlagSet {
	t.Helper()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	var allowUnenforced, allowUnenforcedNetwork bool
	fs.BoolVar(&allowUnenforced, "allow-unenforced", false, "")
	fs.BoolVar(&allowUnenforcedNetwork, "allow-unenforced-network", false, "")
	registerSecretOptInFlag(fs)
	registerEnforcementProofFlag(fs)
	var cniFenceWaitBudget time.Duration
	fs.DurationVar(&cniFenceWaitBudget, "cni-fence-wait-budget", cni.DefaultFenceWaitBudget, "")
	var cniProbeImage, memoryStorageClass, memoryWriterImage, clusterDomain, workspaceGitImage string
	var runnerImage, verifyImage, toolProxyImage, egressProxyImage, dnsForwarderImage, proxyImage string
	var operatorNamespace, loopNodeSelector, loopTolerations string
	fs.StringVar(&cniProbeImage, "cni-probe-image", pinnedCNIProbeImage, "")
	fs.StringVar(&memoryStorageClass, "memory-storage-class", "", "")
	fs.StringVar(&memoryWriterImage, "memory-writer-image", "", "")
	fs.StringVar(&clusterDomain, "cluster-domain", "", "")
	fs.StringVar(&workspaceGitImage, "workspace-git-image", pinnedWorkspaceGitImage, "")
	fs.StringVar(&runnerImage, "runner-image", "", "")
	fs.StringVar(&verifyImage, "verify-image", pinnedVerifyImage, "")
	var verifyDeadlineSeconds int64
	fs.Int64Var(&verifyDeadlineSeconds, "verify-deadline-seconds", ctrl.VerifyJobActiveDeadlineDefault, "")
	fs.StringVar(&toolProxyImage, "tool-proxy-image", "", "")
	fs.StringVar(&egressProxyImage, "egress-proxy-image", "", "")
	fs.StringVar(&dnsForwarderImage, "dns-forwarder-image", "", "")
	fs.StringVar(&proxyImage, "proxy-image", "", "")
	fs.StringVar(&operatorNamespace, "operator-namespace", "", "")
	fs.StringVar(&loopNodeSelector, "loop-node-selector", "", "")
	fs.StringVar(&loopTolerations, "loop-tolerations", "", "")
	fs.Var(newAgentHarnessFlag(), "agent-harness", "")
	fs.Var(newRunnerLimitsFlag(), "runner-limits", "")
	return fs
}

// TestBuildLoopReconcilerOptionsDefaultFlags: the parsed DEFAULTS must map to
// the options exactly as main builds them today — including the pinned
// image defaults, the fail-closed Secret opt-in, and empty placement.
func TestBuildLoopReconcilerOptionsDefaultFlags(t *testing.T) {
	fs := registerTestOperatorFlags(t)
	opts, err := buildLoopReconcilerOptions(fs)
	if err != nil {
		t.Fatalf("buildLoopReconcilerOptions: %v", err)
	}
	if !opts.SecretOptInRequired {
		t.Errorf("SecretOptInRequired = false with the default flags; the D76/D102 gate must be fail-closed (true)")
	}
	if opts.AllowUnenforced || opts.AllowUnenforcedNetwork {
		t.Errorf("AllowUnenforced/AllowUnenforcedNetwork = %v/%v with the default flags; want false",
			opts.AllowUnenforced, opts.AllowUnenforcedNetwork)
	}
	if opts.FenceWaitImage != pinnedCNIProbeImage {
		t.Errorf("FenceWaitImage = %q; want the --cni-probe-image default %q", opts.FenceWaitImage, pinnedCNIProbeImage)
	}
	if opts.FenceWaitBudget != cni.DefaultFenceWaitBudget {
		t.Errorf("FenceWaitBudget = %s; want the --cni-fence-wait-budget default %s",
			opts.FenceWaitBudget, cni.DefaultFenceWaitBudget)
	}
	if opts.EnforcementProofTimeout != 120*time.Second {
		t.Errorf("EnforcementProofTimeout = %s with the default flags; want 2m0s (ADR-0017)", opts.EnforcementProofTimeout)
	}
	if opts.WorkspaceGitImage != pinnedWorkspaceGitImage {
		t.Errorf("WorkspaceGitImage = %q; want the --workspace-git-image default %q",
			opts.WorkspaceGitImage, pinnedWorkspaceGitImage)
	}
	if opts.VerifyImage != pinnedVerifyImage {
		t.Errorf("VerifyImage = %q; want the --verify-image default %q", opts.VerifyImage, pinnedVerifyImage)
	}
	if opts.VerifyDeadlineSeconds != ctrl.VerifyJobActiveDeadlineDefault {
		t.Errorf("VerifyDeadlineSeconds = %d with the default flags; want the shipped default %d (T-90)",
			opts.VerifyDeadlineSeconds, ctrl.VerifyJobActiveDeadlineDefault)
	}
	for name, got := range map[string]string{
		"MemoryStorageClass": opts.MemoryStorageClass,
		"MemoryWriterImage":  opts.MemoryWriterImage,
		"ClusterDomain":      opts.ClusterDomain,
		"RunnerImage":        opts.RunnerImage,
		"ToolProxyImage":     opts.ToolProxyImage,
		"EgressProxyImage":   opts.EgressProxyImage,
		"DNSForwarderImage":  opts.DNSForwarderImage,
		"ProxyImage":         opts.ProxyImage,
		"OperatorNamespace":  opts.OperatorNamespace,
	} {
		if got != "" {
			t.Errorf("%s = %q with the default flags; want empty", name, got)
		}
	}
	if len(opts.AgentHarnesses) != 0 || len(opts.AgentHarnessLimits) != 0 {
		t.Errorf("AgentHarnesses/AgentHarnessLimits non-empty with the default flags: %v / %v",
			opts.AgentHarnesses, opts.AgentHarnessLimits)
	}
	if len(opts.RunnerLimits) != 0 {
		t.Errorf("RunnerLimits = %v with the default flags; want empty", opts.RunnerLimits)
	}
	if len(opts.LoopNodeSelector) != 0 || len(opts.LoopTolerations) != 0 {
		t.Errorf("LoopNodeSelector/LoopTolerations non-empty with the default flags: %v / %v",
			opts.LoopNodeSelector, opts.LoopTolerations)
	}
}

// TestBuildLoopReconcilerOptionsEnforcementProofTimeout: the runner refuses a limit
// that is not above 0 and ends at once, so the operator must not start with one.
func TestBuildLoopReconcilerOptionsEnforcementProofTimeout(t *testing.T) {
	for value, want := range map[string]time.Duration{"5m": 5 * time.Minute, "0s": 0, "-1s": 0} {
		fs := registerTestOperatorFlags(t)
		if err := fs.Set("enforcement-proof-timeout", value); err != nil {
			t.Fatalf("fs.Set: %v", err)
		}
		opts, err := buildLoopReconcilerOptions(fs)
		if (err != nil) != (want == 0) || opts.EnforcementProofTimeout != want {
			t.Errorf("--enforcement-proof-timeout=%s: %s, error %v; want %s", value, opts.EnforcementProofTimeout, err, want)
		}
	}
}

// TestBuildLoopReconcilerOptionsSecretOptInFalse: the escape hatch
// --secret-opt-in=false must flip SecretOptInRequired to false — the M7b
// mutation (SecretOptInRequired hardcoded to false in the helper) passes this
// case and FAILS the default-flags case, which is the named M7b acceptance.
func TestBuildLoopReconcilerOptionsSecretOptInFalse(t *testing.T) {
	fs := registerTestOperatorFlags(t)
	if err := fs.Set("secret-opt-in", "false"); err != nil {
		t.Fatalf("fs.Set: %v", err)
	}
	opts, err := buildLoopReconcilerOptions(fs)
	if err != nil {
		t.Fatalf("buildLoopReconcilerOptions: %v", err)
	}
	if opts.SecretOptInRequired {
		t.Errorf("SecretOptInRequired = true with --secret-opt-in=false; the escape hatch must map to false")
	}
}

// TestT90VerifyDeadlineFlag: T-90 AC2 — --verify-deadline-seconds must
// exist, default to the shipped default, and map through the options (a
// dropped or mistyped mapping fails here, not a production install). The
// flag's default is the shipped default (not 0) so the config surface
// advertises the value that is actually stamped on the Job.
func TestT90VerifyDeadlineFlag(t *testing.T) {
	fs := registerTestOperatorFlags(t)
	f := fs.Lookup("verify-deadline-seconds")
	if f == nil {
		t.Fatalf("main must register --verify-deadline-seconds (T-90: deadline is configurable)")
	}
	if got := f.DefValue; got != strconv.FormatInt(ctrl.VerifyJobActiveDeadlineDefault, 10) {
		t.Errorf("--verify-deadline-seconds default = %s; want %d (the shipped default)",
			got, ctrl.VerifyJobActiveDeadlineDefault)
	}
	if err := fs.Set("verify-deadline-seconds", "777"); err != nil {
		t.Fatalf("fs.Set: %v", err)
	}
	opts, err := buildLoopReconcilerOptions(fs)
	if err != nil {
		t.Fatalf("buildLoopReconcilerOptions: %v", err)
	}
	if opts.VerifyDeadlineSeconds != 777 {
		t.Errorf("VerifyDeadlineSeconds = %d with --verify-deadline-seconds=777; want 777 "+
			"(the mapping must reach the options)",
			opts.VerifyDeadlineSeconds)
	}
}

// TestBuildLoopReconcilerOptionsPlacementAndHarnesses: the parsed placement,
// agent-harness and runner-limits flags must map through the helper (the
// C2/D101 placement and T-27 runner-limits fields included).
func TestBuildLoopReconcilerOptionsPlacementAndHarnesses(t *testing.T) {
	fs := registerTestOperatorFlags(t)
	if err := fs.Set("loop-node-selector", "app=coe"); err != nil {
		t.Fatalf("fs.Set: %v", err)
	}
	if err := fs.Set("loop-tolerations", "dedicated:Equal:NoSchedule:coe"); err != nil {
		t.Fatalf("fs.Set: %v", err)
	}
	if err := fs.Set("agent-harness", "pi=ghcr.io/papawattu/pi:1,memory=2Gi,cpu=1"); err != nil {
		t.Fatalf("fs.Set: %v", err)
	}
	if err := fs.Set("runner-limits", "memory=512Mi,cpu=250m"); err != nil {
		t.Fatalf("fs.Set: %v", err)
	}
	opts, err := buildLoopReconcilerOptions(fs)
	if err != nil {
		t.Fatalf("buildLoopReconcilerOptions: %v", err)
	}
	if got, want := opts.LoopNodeSelector["app"], "coe"; got != want {
		t.Errorf("LoopNodeSelector[app] = %q; want %q", got, want)
	}
	if len(opts.LoopTolerations) != 1 {
		t.Fatalf("LoopTolerations = %v; want exactly one", opts.LoopTolerations)
	}
	to := opts.LoopTolerations[0]
	if to.Key != "dedicated" || to.Operator != corev1.TolerationOpEqual || to.Value != "coe" || to.Effect != "NoSchedule" {
		t.Errorf("LoopTolerations[0] = %+v; want dedicated/Equal/coe/NoSchedule", to)
	}
	if got, want := opts.AgentHarnesses["pi"], "ghcr.io/papawattu/pi:1"; got != want {
		t.Errorf("AgentHarnesses[pi] = %q; want %q", got, want)
	}
	hLimit := opts.AgentHarnessLimits["pi"]
	hMem, hCPU := hLimit[corev1.ResourceMemory], hLimit[corev1.ResourceCPU]
	if hMem.String() != "2Gi" || hCPU.String() != "1" {
		t.Errorf("AgentHarnessLimits[pi] = %v; want memory=2Gi cpu=1", hLimit)
	}
	if len(opts.RunnerLimits) != 2 {
		t.Fatalf("RunnerLimits = %v; want memory and cpu", opts.RunnerLimits)
	}
	rMem, rCPU := opts.RunnerLimits[corev1.ResourceMemory], opts.RunnerLimits[corev1.ResourceCPU]
	if rMem.String() != "512Mi" || rCPU.String() != "250m" {
		t.Errorf("RunnerLimits = %v; want memory=512Mi cpu=250m", opts.RunnerLimits)
	}
}

// TestBuildLoopReconcilerOptionsHarnessShellFree: --agent-harness <name>=<image>,shell=none
// must map to AgentHarnessShellFree[<name>]==true (M7b norm, R46 I207): a silently
// dropped shellFree mapping is invisible to the default-flags test (both sides empty),
// so the flag is SET here and the mapping asserted directly. A harness attested
// without shell=none must not appear in the map (the D154 (b) exemption is keyed on
// the attestation, not on the harness name).
func TestBuildLoopReconcilerOptionsHarnessShellFree(t *testing.T) {
	fs := registerTestOperatorFlags(t)
	if err := fs.Set("agent-harness", "standard-agent=local/coxswain/standard-agent:t55,shell=none"); err != nil {
		t.Fatalf("fs.Set: %v", err)
	}
	if err := fs.Set("agent-harness", "pi=ghcr.io/papawattu/pi:1"); err != nil {
		t.Fatalf("fs.Set: %v", err)
	}
	opts, err := buildLoopReconcilerOptions(fs)
	if err != nil {
		t.Fatalf("buildLoopReconcilerOptions: %v", err)
	}
	if !opts.AgentHarnessShellFree["standard-agent"] {
		t.Errorf("AgentHarnessShellFree[standard-agent] = false; --agent-harness <name>=…,shell=none must map to true")
	}
	if opts.AgentHarnessShellFree["pi"] {
		t.Errorf("AgentHarnessShellFree[pi] = true; a harness not attested shell=none must not appear in the map")
	}
}

// TestBuildLoopReconcilerOptionsDNSForwarderImage: --dns-forwarder-image must
// map to DNSForwarderImage (I284 part 2, per-Loop DNS forwarder): a dropped
// mapping is invisible to the default-flags test (both sides are empty), so
// the flag is SET here and the mapping asserted directly.
func TestBuildLoopReconcilerOptionsDNSForwarderImage(t *testing.T) {
	fs := registerTestOperatorFlags(t)
	if err := fs.Set("dns-forwarder-image", "registry.local/coxswain:tag"); err != nil {
		t.Fatalf("fs.Set: %v", err)
	}
	opts, err := buildLoopReconcilerOptions(fs)
	if err != nil {
		t.Fatalf("buildLoopReconcilerOptions: %v", err)
	}
	if got, want := opts.DNSForwarderImage, "registry.local/coxswain:tag"; got != want {
		t.Errorf("DNSForwarderImage = %q; want %q", got, want)
	}
}

// TestBuildLoopReconcilerOptionsMalformedPlacement: a malformed placement
// token must fail the helper with the flag named (the startup-fail contract
// C2 + D101 moved into the helper unchanged).
func TestBuildLoopReconcilerOptionsMalformedPlacement(t *testing.T) {
	fs := registerTestOperatorFlags(t)
	if err := fs.Set("loop-node-selector", "badtoken"); err != nil {
		t.Fatalf("fs.Set: %v", err)
	}
	if _, err := buildLoopReconcilerOptions(fs); err == nil {
		t.Fatal("buildLoopReconcilerOptions with --loop-node-selector=badtoken: want an error naming the flag")
	}
	fs2 := registerTestOperatorFlags(t)
	if err := fs2.Set("loop-tolerations", "badtoken"); err != nil {
		t.Fatalf("fs.Set: %v", err)
	}
	if _, err := buildLoopReconcilerOptions(fs2); err == nil {
		t.Fatal("buildLoopReconcilerOptions with --loop-tolerations=badtoken: want an error naming the flag")
	}
}
