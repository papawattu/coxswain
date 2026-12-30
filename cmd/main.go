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

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
	"github.com/papawattu/coxswain/internal/cni"
	"github.com/papawattu/coxswain/internal/controller"
	"github.com/papawattu/coxswain/internal/engine"
	"github.com/papawattu/coxswain/internal/policy"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(coxv1alpha1.AddToScheme(scheme))
	utilruntime.Must(sandboxv1beta1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
// F65 (supply chain P2-1/P2-2): the three runtime-pulled DEFAULT images are
// pinned by TAG + DIGEST. A tag alone is mutable, and the operator pulls these
// at run time on other people's clusters; the workspace-git image matters most
// because it is the container that carries the git credential (clone/deliver),
// so what it runs must not change under the operator between two Loops. The
// digest is the registry's multi-arch manifest-list digest (resolved with
// `docker buildx imagetools inspect <ref>`; the values are listed in
// the release notes of the release that pinned them
// (docs/RELEASE-NOTES-v<version>.md, e.g. v0.1.3). The tag stays in the reference for humans and for
// `kind load`/preload lists, which match on the tag.
const (
	defaultSecretOptIn = true // D76/D102: the Secret opt-in gate is fail-closed by default

	pinnedCNIProbeImage     = cni.PinnedProbeImage
	pinnedWorkspaceGitImage = "docker.io/alpine/git:v2.54.0@sha256:" +
		"e8ceedc73bd80992ae8d58a7d24c58b8322146c354f1d2e81a97db4452068ec0"
	// T-118 (T-113-D7, ADR-0015(a)): re-pinned to the lockstep go1.26.12 digest
	// (golang:1.26 resolved 2026-12-21) so the pinned verifier is never older
	// than the runner's Go. cmd/runner/Dockerfile builds FROM this SAME digest
	// (digest-equal on both sides; images/verify-go guards the pair), so a
	// future upstream Go patch cannot drift the runner ahead of the verifier
	// again. Bumping the pair is a release operation: change this constant,
	// cmd/runner/Dockerfile, Dockerfile.verify and the release notes together.
	pinnedVerifyImage = "docker.io/library/golang:1.26@sha256:" +
		"32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3"
)

func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var webhookPort int
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	leTimings := defaultLeaderElectionTimings()
	flag.DurationVar(&leTimings.LeaseDuration, "leader-elect-lease-duration", leTimings.LeaseDuration,
		"How long a non-leader waits before taking over an unrenewed lease (see leader_election_flag.go).")
	flag.DurationVar(&leTimings.RenewDeadline, "leader-elect-renew-deadline", leTimings.RenewDeadline,
		"How long the leader keeps retrying a lease renewal before giving up leadership and exiting.")
	flag.DurationVar(&leTimings.RetryPeriod, "leader-elect-retry-period", leTimings.RetryPeriod,
		"How long leader-election clients wait between attempts.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "Port the webhook server listens on. "+
		"Defaults to 9443. Set -1 to disable the webhook server.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	var allowUnenforced bool
	flag.BoolVar(&allowUnenforced, "allow-unenforced", false,
		"Run Loops even when the eBPF engine is not enforcing (off by default; dev escape hatch). "+
			"The PolicyEnforced condition reports what was OBSERVED (the Enforcer's own reason, "+
			"or Unknown/EnforcementUnverified when there is no Enforcer); the flag is named in "+
			"the message as the reason the Loop runs (I46).")
	// D38: the network escape hatch (separate from allow-unenforced — the two
	// are independent) and the probe configuration.
	var allowUnenforcedNetwork bool
	flag.BoolVar(&allowUnenforcedNetwork, "allow-unenforced-network", false,
		"Run Loops even when the CNI does not police pod -> host-network egress (off by default; dev escape hatch). "+
			"Loops run with NetworkEnforced=False reason EnforcementDisabled.")
	// D76/D102 (R30): the Secret opt-in gate is fail-closed by default — every
	// Secret a Loop names must exist and carry coxswain.io/usable: "true"
	// before any object that mounts or uses it is created. The escape flag is
	// dev/kind-only (a fresh dev cluster without the RoleBinding/labels would
	// hold every Secret-using Loop); production must run it ON. The cmd-level
	// test (cmd/loop_secrets_flag_test.go) asserts this default is true.
	registerSecretOptInFlag(flag.CommandLine)
	registerEnforcementProofFlag(flag.CommandLine)
	var cniCheckInterval time.Duration
	flag.DurationVar(&cniCheckInterval, "cni-check-interval", 10*time.Minute,
		"How often the leader-elected probe Runnable re-probes the CNI self-test (D38).")
	cniTimings := defaultCNIProbeTimings()
	flag.DurationVar(&cniTimings.ProbeTimeout, "cni-probe-timeout", cniTimings.ProbeTimeout,
		"Per-run timeout for one CNI probe (both passes, D103: two probe pods, hence 120s).")
	flag.DurationVar(&cniTimings.FenceWaitBudget, "cni-fence-wait-budget", cniTimings.FenceWaitBudget,
		"How long a new pod's fence-wait init container waits for the pod's own NetworkPolicy to take effect "+
			"(k3s/kube-router applies a new pod's rules 0.05-1.2s after it starts). It bounds both the CNI probe's "+
			"policy pass and the Loop sandbox pod (whose fence-wait runs --cni-probe-image). "+
			"Must be below --cni-probe-timeout. Exhausting it reports CNIUnenforced (probe) or holds the "+
			"sandbox with SandboxFenceNotReady.")
	// P5a: the memory PVC's StorageClass. Empty = the cluster default.
	// Set to a RWX-capable class (e.g. local-shared) on kind clusters where
	// the default (rancher.io/local-path, nodePathMap) is RWO-only.
	var memoryStorageClass string
	flag.StringVar(&memoryStorageClass, "memory-storage-class", "",
		"StorageClass for the per-(namespace, git-URL) memory PVC (P5a). "+
			"Empty = cluster default. Set to a RWX-capable class on clusters "+
			"whose default StorageClass does not support ReadWriteMany.")
	// P5b (D154 (a)): the operator's own image. It is the image EVERY
	// operator-binary container runs — the memory-writer Job, the verify-scan
	// init and judge Job, AND (D154 (a)) the sandbox's phase-init and
	// memory-copy-in init containers (run on every sandbox). The operator
	// builds all of those binaries into this image (the Dockerfile). REQUIRED:
	// the operator image is the only deployment image guaranteed to carry the
	// operator binaries, so there is no safe default an empty value could fall
	// back to; an empty --memory-writer-image is FATAL at startup (fail fast
	// rather than wedge every sandbox's init phase silently, R26 I90).
	var memoryWriterImage string
	flag.StringVar(&memoryWriterImage, "memory-writer-image", "",
		"Image for the operator's own binaries (REQUIRED). The memory-writer Job, "+
			"the verify-scan init, the judge Job, and the sandbox's phase-init and "+
			"memory-copy-in init containers (every sandbox) exec these binaries, which "+
			"only the operator image carries. Set it to the operator image, e.g. "+
			"<registry>/coxswain-controller:<tag>. An empty value makes the operator "+
			"refuse to start (it would otherwise wedge every sandbox's init phase with "+
			"no Event or condition).")
	var cniProbeImage string
	flag.StringVar(&cniProbeImage, "cni-probe-image", pinnedCNIProbeImage,
		"The image the CNI probe pod runs (D38). Must be pullable by the probe node. "+
			"Default: "+pinnedCNIProbeImage+" (tag + digest: the probe pod runs on every node and a moving tag "+
			"would change what is probed between runs).")
	var cniProbeNamespace string
	flag.StringVar(&cniProbeNamespace, "cni-probe-namespace", "coxswain-cni-probe",
		"The fixed namespace the CNI probe pod + NetworkPolicy live in (D38; created at install).")
	// A1 (D52): the static enforcement check config (ADR-0007 amendment A1).
	// The Enforcer reads these to evaluate the three facts. All are operator
	// config (the Enforcer interface stays engine-agnostic). Defaults when
	// empty: AgentNamespace="kubearmor", AgentPodLabel="kubearmor-app=kubearmor",
	// BPFLabel="kubearmor.io/enforcer", BPFLabelValue="bpf".
	var kaAgentNamespace string
	flag.StringVar(&kaAgentNamespace, "kubearmor-agent-namespace", "",
		"The KubeArmor agent's namespace (A1/D52 static check; default 'kubearmor').")
	var kaAgentPodLabel string
	flag.StringVar(&kaAgentPodLabel, "kubearmor-agent-pod-label", "",
		"The KubeArmor agent pod's label (A1/D52 static check; default 'kubearmor-app=kubearmor').")
	var kaBPFLabel string
	flag.StringVar(&kaBPFLabel, "kubearmor-bpf-label", "",
		"The BPF-LSM node label key (A1/D52 static check; default 'kubearmor.io/enforcer').")
	var kaBPFLabelValue string
	flag.StringVar(&kaBPFLabelValue, "kubearmor-bpf-label-value", "",
		"The BPF-LSM node label value (A1/D52 static check; default 'bpf').")
	var clusterDomain string
	flag.StringVar(&clusterDomain, "cluster-domain", "",

		"The cluster's service DNS domain (default cluster.local). Used for the proxy Service FQDNs the agent's DNS "+
			"allowlist carries. R16 I44 item 2: a non-default-domain cluster (a DNS-domain override on the cluster's "+
			"service CIDR) is supported.")
	// P2b (ADR-0009): the metering model proxy image (the D33/D34 proxy shape
	// + per-Loop usage metering + the operator-only /coxswain/usage endpoint).
	// The reconciler default is coxswain-proxy:metering (the metering proxy); a
	// dev stand-in image may be kind-loaded / pre-pulled and passed here.
	var proxyImage string
	flag.StringVar(&proxyImage, "proxy-image", "",
		"The image the model proxy pods run (one per Loop, D33/P2b/ADR-0009). "+
			"Default: empty (the reconciler's coxswain-proxy:metering metering proxy; a stand-in image may be "+
			"kind-loaded / pre-pulled and passed here).")
	// P2b (ADR-0009): the operator's namespace — the source of the proxy pod's
	// usage-port ingress (the <loop>-proxy netpol allows the operator namespace
	// / controller-manager on the usage port, never the agent). Default:
	// $POD_NAMESPACE (the operator runs where it is deployed).
	var operatorNamespace string
	if v, ok := os.LookupEnv("POD_NAMESPACE"); ok && v != "" {
		operatorNamespace = v
	}
	flag.StringVar(&operatorNamespace, "operator-namespace", operatorNamespace,
		"The operator's namespace (P2b, ADR-0009): the source of the proxy pod's usage-port "+
			"ingress. Default: $POD_NAMESPACE.")
	// S3a (GAP 1): the trusted image the workspace init container runs to clone
	// spec.workspace.repo (it must carry git + sh). The operator selects it so
	// the agent's image never controls the clone.
	var workspaceGitImage string
	flag.StringVar(&workspaceGitImage, "workspace-git-image", pinnedWorkspaceGitImage,
		"The image the sandbox pod's workspace init container runs to clone the Loop's workspace repo. "+
			"Must carry git and sh. Default: "+pinnedWorkspaceGitImage+" (tag + digest — F65: this container "+
			"handles the git credential, so neither a moving :latest tag nor a tag whose digest can move "+
			"is acceptable).")
	// S3b (GAP 1): the image the operator recognises as the runner. When
	// spec.agent.image is empty or equals this, the agent container's Command is
	// the runner's entrypoint; any other image keeps 'sleep infinity'.
	var runnerImage string
	flag.StringVar(&runnerImage, "runner-image", "",
		"The image the operator runs as the runner (its entrypoint). When spec.agent.image is empty or equals this, "+
			"the agent container runs the runner; any other image keeps the 'sleep infinity' stand-in. "+
			"Default: empty (no Loop is run as the runner).")
	// D147 (docs/PLAN-AGENT-ADAPTERS.md): the agent adapters a Loop may pick
	// with spec.agent.harness, each pinned to an image.
	agentHarnesses := newAgentHarnessFlag()
	flag.Var(agentHarnesses, "agent-harness",
		"An agent adapter a Loop may select with spec.agent.harness, as name=image[,memory=Q][,cpu=Q] (repeatable), "+
			"e.g. --agent-harness pi=registry/agent-pi@sha256:…. Only listed images run the agent contract; "+
			"a Loop naming an unlisted harness is held (RunnerAvailable=False, UnknownHarness).")
	// The reference runner's agent limits (spec.agent.harness unset), whose
	// defaults are 512Mi and 500m; raise them to compile heavy packages.
	runnerLimits := newRunnerLimitsFlag()
	flag.Var(runnerLimits, "runner-limits",
		"The agent container's memory and CPU limits for the REFERENCE runner (a Loop whose spec.agent.harness is unset), "+
			"as memory=Q[,cpu=Q], e.g. --runner-limits memory=2Gi,cpu=1. The default is the reference runner's 512Mi and 500m. "+
			"Named harnesses set their limits per harness via --agent-harness name=image,memory=Q,cpu=Q.")
	// S5a (B3): the DEFAULT image the verify Job's check-* containers run when
	// a Loop declares acceptance checks without spec.verify.image. A Go image
	// by default so `go build` / `go test` checks work out of the box.
	var verifyImage string
	flag.StringVar(&verifyImage, "verify-image", pinnedVerifyImage,
		"The image the verify Job's check-* acceptance-check containers run when a Loop does not set spec.verify.image. "+
			"Must carry a POSIX shell. Default: "+pinnedVerifyImage+" (the acceptance checks may be Go commands, "+
			"and the trusted git image has no Go toolchain; F65 pins it by digest because it runs agent-authored code).")
	// T-90 (AC2): the verify Job's activeDeadlineSeconds. The shipped default
	// (1800s) is sized for a cold download+build+test — the old 900s was tight
	// under contention (T-89: five hermes verify cases died mid-check, with
	// go build alone taking 142s on an idle host). Lower it only when the
	// verify image's module cache is warm; the Job is stamped with this value
	// and a failure message reads the Job's own spec.
	var verifyDeadlineSeconds int64
	flag.Int64Var(&verifyDeadlineSeconds, "verify-deadline-seconds",
		controller.VerifyJobActiveDeadlineDefault,
		"The activeDeadlineSeconds the verify Job is stamped with (T-90 AC2). Default: 1800 "+
			"(30 minutes, sized for a cold go-module download + go build + go test). 0 or a negative "+
			"value falls back to the shipped default.")
	// D41c (ADR-0008): the image the per-tool tool proxy pods run. The
	// reconciler default is a Go dev stand-in; an e2e or operator that wants
	// the real cmd/tool-proxy binary (the rule engine, credential injection,
	// audit) sets this (e.g. the D41e kind e2e kind-loads
	// coxswain-tool-proxy:standin and passes it here).
	var toolProxyImage string
	flag.StringVar(&toolProxyImage, "tool-proxy-image", "",
		"The image the tool proxy pods run (one per tool per Loop, D41c/ADR-0008). "+
			"Default: empty (the reconciler's coxswain-tool-proxy:standin dev stand-in; a real tool proxy image "+
			"may be kind-loaded / pre-pulled and passed here).")
	// A5: the egress proxy sidecar image (I42b). Default: empty (the
	// reconciler's coxswain-egress-proxy:standin dev stand-in); a real egress
	// proxy image (e.g. the release's ghcr.io/<owner>/coxswain-egress-proxy:<tag>)
	// is passed here so a released install never tries to pull the stand-in.
	var egressProxyImage string
	flag.StringVar(&egressProxyImage, "egress-proxy-image", "",
		"The image the egress proxy sidecar pods run (one per Loop with network allows, I42b). "+
			"Default: empty (the reconciler's coxswain-egress-proxy:standin dev stand-in; the release's "+
			"ghcr.io/<owner>/coxswain-egress-proxy image may be kind-loaded / pre-pulled and passed here).")
	// I284 part 2: the per-Loop DNS forwarder image. The forwarder runs the
	// dns-forwarder binary; in production the operator passes the operator
	// image (the same image the manager, egress proxy and model proxy use).
	// Default: empty (the reconciler's coxswain-controller:standin dev stand-in;
	// envtest does not schedule pods, so the stand-in is never actually run).
	var dnsForwarderImage string
	flag.StringVar(&dnsForwarderImage, "dns-forwarder-image", "",
		"The image the per-Loop DNS forwarder pods run (I284 part 2 / D146 (a)). "+
			"The forwarder runs the dns-forwarder binary, so a released install passes the "+
			"operator image here (the same image the manager runs). "+
			"Default: empty (the reconciler's coxswain-controller:standin dev stand-in).")
	// C2 + D101 (Phase 6): the Loop node-placement flags. Empty (the default)
	// means no placement — today's behaviour. A malformed token is a STARTUP
	// error naming the bad token (parsed in loop_placement_flag.go; the
	// malformed-token contract is pinned by cmd/loop_placement_flag_test.go).
	var loopNodeSelector string
	flag.StringVar(&loopNodeSelector, "loop-node-selector", "",
		"Comma-separated key=value node labels every operator-owned Loop workload (sandbox, "+
			"proxy pods, verify/deliver/memory-writer Jobs) is pinned to (C2/D101). "+
			"Default: empty (no placement). A malformed token fails startup with the token named.")
	var loopTolerations string
	flag.StringVar(&loopTolerations, "loop-tolerations", "",
		"Comma-separated node tolerations for every operator-owned Loop workload (C2/D101). "+
			"Forms (the approved plan's format, PLAN-PHASE6.md): key:op:effect, key:op:effect:value, "+
			"key:op:effect:value:seconds (op is always field 2: Equal | Exists — NotEqual is not a "+
			"Kubernetes toleration operator; effect: NoSchedule | PreferNoSchedule | NoExecute). "+
			"Equal requires a value; Exists must not have one (seconds-only Exists keeps the value "+
			"slot empty: key:Exists:NoExecute::30). Default: empty (no tolerations). A malformed token "+
			"fails startup with the token named.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// C2: the parse runs at STARTUP (after flag.Parse so the flag values are
	// read, after the logger is set so a bad token names itself in the log)
	// so the operator does not start with a silently different placement.
	// R46 I207 (M7b): the WHOLE flag->options wiring is the non-test helper
	// buildLoopReconcilerOptions (loop_reconciler.go), executed by
	// TestBuildLoopReconcilerOptions on a scratch FlagSet — a dropped or
	// mistyped mapping of any flag fails the test, not a production install.
	loopOptions, err := buildLoopReconcilerOptions(flag.CommandLine)
	if err != nil {
		setupLog.Error(err, "Invalid operator flag")
		os.Exit(1)
	}
	if err := cniTimings.validate(); err != nil {
		setupLog.Error(err, "Invalid CNI probe timings")
		os.Exit(1)
	}
	if err := leTimings.validate(); err != nil {
		setupLog.Error(err, "Invalid leader-election timings")
		os.Exit(1)
	}
	// D154 (a) review P2-1 (round-2 note 3): an empty --memory-writer-image is
	// fatal, and this check runs before the cluster is reachable (post
	// flag.Parse, before NewManager) so a missing flag fails without a cluster.
	// The sandbox's phase-init and memory-copy-in init containers (every
	// sandbox) plus the memory-writer/verify/judge Jobs need the operator image;
	// without it every sandbox wedges at init with no Event or condition (R26
	// I90).
	if err := validateNewLoopReconcilerOptions(newLoopReconcilerOptions{
		MemoryWriterImage: loopOptions.MemoryWriterImage,
	}); err != nil {
		setupLog.Error(err, "Invalid --memory-writer-image")
		os.Exit(1)
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
		Port:    webhookPort,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Cache: cache.Options{
			// F10: the global 30s SyncPeriod (the first attempt) was too broad —
			// it resynced every cached object (all Loops, the proxy Pods and
			// Services) every 30s for the operator's lifetime, to fix one case.
			// The fix is now targeted: reconcileCleaningUp (the B1 finalizer's
			// work for a deleting Loop) returns a RequeueAfter when the
			// finalizer-removal Update is rejected (a terminating namespace), so
			// only that Loop is retried. No global resync is needed.
			// Scope the Pod and Service cache to the operator's two proxy
			// components (the model proxy and the egress proxy) so the
			// operator doesn't cache every Pod and Service in the cluster
			// (P2, R15 review on PR #12; widened for the egress proxy in
			// I42b). The selector is policy.ProxyComponentSelector
			// (internal/policy) so it is tested against the label sets the
			// operator owns — a component the operator Gets through this cache
			// but that is missing here is a cache miss that turns into a
			// spurious Create (AlreadyExists) on the first reconcile of that
			// resource.
			ByObject: map[client.Object]cache.ByObject{
				&corev1.Pod{}:     {Label: policy.ProxyComponentSelector()},
				&corev1.Service{}: {Label: policy.ProxyComponentSelector()},
			},
		},
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "a54de9d2.coxswain.wattu.com",
		LeaseDuration:          &leTimings.LeaseDuration,
		RenewDeadline:          &leTimings.RenewDeadline,
		RetryPeriod:            &leTimings.RetryPeriod,
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// D142(a) (I273): enabled. Nothing runs after mgr.Start returns
		// (it is followed only by the error check and os.Exit), so releasing
		// the lease on stop is safe and removes the lease-expiry gap on an
		// upgrade (18 s in R2c).
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	// R16 I44 item 1+2: the KubeArmorEnforcer is configured ONCE at
	// construction with the proxy Service FQDN functions (built from the
	// controller's proxyServiceName/egressProxyServiceName naming) and the
	// cluster domain. The enforcer must not build the FQDNs from a literal or
	// hard-code the domain, and (review #30 P2) it must not be mutated per
	// reconcile (a shared-enforcer mutation races if the controller's
	// concurrency is raised).
	kaEnforcer := &engine.KubeArmorEnforcer{
		Client:          mgr.GetClient(),
		APIReader:       mgr.GetAPIReader(),
		ProxyFQDN:       controller.ProxyServiceFQDN,
		EgressProxyFQDN: controller.EgressProxyServiceFQDN,
		ToolProxyFQDN:   controller.ToolProxyServiceFQDN,
		ClusterDomain:   clusterDomain,
		// A missing KubeArmor CRD is a loud error in production; tolerated
		// (no-op) only under the --allow-unenforced dev escape hatch (D38).
		AllowUnenforced: allowUnenforced,
		// A1 (D52): the static enforcement check config.
		AgentNamespace: kaAgentNamespace,
		AgentPodLabel:  kaAgentPodLabel,
		BPFLabel:       kaBPFLabel,
		BPFLabelValue:  kaBPFLabelValue,
		// Fact 1 checks only the Loop pool's BPF-LSM nodes: every pod with a
		// KubeArmorPolicy is pinned to the pool (C2 + D101).
		PoolNodeSelector: loopOptions.LoopNodeSelector,
	}
	// D38: the operator-side CNI self-test prober. It runs the probe pod in the
	// fixed coxswain-cni-probe namespace, reads the termination message, and
	// caches the result in the shared holder. The leader-elected probe Runnable
	// (registered below) calls Probe on an interval; the reconcile loop reads
	// the cached result via LatestResult (never runs the probe).
	cniProber := cni.NewPodProber(cni.PodProberConfig{
		Client:          mgr.GetClient(),
		Reader:          mgr.GetAPIReader(),
		Namespace:       cniProbeNamespace,
		ProbeImage:      cniProbeImage,
		ProbeTimeout:    cniTimings.ProbeTimeout,
		ClusterDomain:   clusterDomain,
		FenceWaitBudget: cniTimings.FenceWaitBudget,
	})
	// D38: the leader-elected probe Runnable (first probe at startup, then
	// every cniCheckInterval). It re-gates every Loop (via a K8s Event + a
	// source.Channel GenericEvent) when the result changes. The returned source
	// is wired into the Loop controller (below) via the CNIRegateSource field
	// so a result change enqueues every Loop.
	cniRegateSrc, err := cni.AddProbeRunnable(mgr, cniProber, cniCheckInterval, cniTimings.ProbeTimeout)
	if err != nil {
		setupLog.Error(err, "Failed to register the CNI probe Runnable")
		os.Exit(1)
	}
	// F62/F63: the alert relay — a leader-elected Runnable that FOLLOWS pod
	// logs (the engine's agent pods and the operator's own proxy pods), keeps
	// the per-Loop blocked-action count (status.policy.blockedCount) and emits
	// one Q4 JSON line per alert on stdout with `iteration` joined from the
	// Loop status. The reconcile reads the holder; the relay never writes
	// status.
	//
	// A registration failure is FATAL (pi3 E7): continuing with a nil seam
	// renders as "no news yet" for every Loop, which the reconcile deliberately
	// does not distinguish from success — a silent, permanent absence of the
	// count. A stream that cannot be READ later is different: that surfaces per
	// Loop as PolicyBlocked=Unknown/AuditStreamUnavailable.
	auditHolder, err := addAlertRelay(mgr, kaAgentNamespace, kaAgentPodLabel)
	if err != nil {
		setupLog.Error(err, "Failed to register the alert relay Runnable")
		os.Exit(1)
	}
	// D76/D102 (R45 review, PR #380 P2) + R46 I207 (M7b): the reconciler
	// construction is a function (newLoopReconciler, loop_reconciler.go) and
	// the flag->options mapping is the function buildLoopReconcilerOptions
	// (same file); both are executed by cmd tests — a missed wiring of any
	// flag fails the test, not a production install.
	// T-90 (AC1): the dying verify check's stderr tail — the pods/log API for
	// the check's own container (the last 100 lines; the operator clips it to
	// the condition-message budget). Best effort: the read races the Job
	// deletion, so an error degrades the clause to "tail not available" and
	// never blocks the verify-infra failure decision.
	var verifyLogTail func(ctx context.Context, pod *corev1.Pod, container string) (string, error)
	if verifyLogClient, err := kubernetes.NewForConfig(mgr.GetConfig()); err == nil {
		verifyLogTail = func(ctx context.Context, pod *corev1.Pod, container string) (string, error) {
			tailLines := int64(100)
			data, err := verifyLogClient.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
				Container: container,
				TailLines: &tailLines,
			}).DoRaw(ctx)
			if err != nil {
				return "", err
			}
			return string(data), nil
		}
	} else {
		setupLog.Error(err, "verify log-tail clientset unavailable; the dying-check tail "+
			"degrades to not available (T-90 AC1, best effort)")
	}
	loopReconciler := newLoopReconciler(mgr.GetClient(), mgr.GetScheme(),
		// GetEventRecorderFor is deprecated in controller-runtime v0.25 in
		// favour of GetEventRecorder (new events.k8s.io/v1 API) — but that
		// returns the new events.EventRecorder (AnnotatedEventf) whose method
		// set differs from LoopReconciler.Recorder (client-go
		// record.EventRecorder). Keep the old (v1 Event, still fully
		// supported) API until the recorder is ported.
		mgr.GetEventRecorderFor("loop-controller"), //nolint:staticcheck
		loopOptions, kaEnforcer, cniProber, cniRegateSrc, auditHolder, verifyLogTail)
	if !allowUnenforced {
		namespace, label := kaEnforcer.AgentPods()
		kaPods, err := controller.NewKubeArmorPods(mgr.GetConfig(), mgr.GetScheme(), namespace, label)
		if err == nil {
			err = mgr.Add(kaPods)
		}
		if err != nil {
			setupLog.Error(err, "Failed to set up the watch on the KubeArmor pods")
			os.Exit(1)
		}
		loopReconciler.KubeArmorPodCache = kaPods.GetCache()
		// T-216 (PLAN §1 part e): the posture ConfigMap watch — a change of
		// kubearmor-config gives the enforcing Loops a pass at once.
		kaCMs, cmErr := controller.NewKubeArmorConfigMaps(mgr.GetConfig(), mgr.GetScheme(), namespace)
		if cmErr == nil {
			cmErr = mgr.Add(kaCMs)
		}
		if cmErr != nil {
			setupLog.Error(cmErr, "Failed to set up the watch on the posture ConfigMap")
			os.Exit(1)
		}
		loopReconciler.KubeArmorConfigMapCache = kaCMs.GetCache()
	}
	if err := loopReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "loop")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}

// addAlertRelay wires the F62/F63 alert relay (internal/alerts): the pods/log
// follower, the attribution reads, the per-Loop holder the Loop controller
// reads, and the Q4 line emitter on stdout.
//
// The pod reads use the manager's UNCACHED reader: the manager's Pod cache is
// scoped to the proxy components, so a cached list would silently miss the
// engine's agent pods and the sandbox pods (the same reason the baseCommit
// read-back uses mgr.GetAPIReader()).
func addAlertRelay(mgr manager.Manager, agentNamespace, agentPodLabel string) (*alerts.Holder, error) {
	clientset, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		return nil, fmt.Errorf("build the pods/log client: %w", err)
	}
	holder := alerts.NewHolder()
	relay := &alerts.Relay{
		Source: &alerts.LogSource{Client: clientset},
		Discoverer: &alerts.PodDiscoverer{
			Reader:         mgr.GetAPIReader(),
			AgentNamespace: agentNamespace,
			AgentPodLabel:  agentPodLabel,
		},
		Attributor: &alerts.PodAttributor{Reader: mgr.GetAPIReader()},
		Holder:     holder,
		Emit:       os.Stdout,
		// Iteration joins the Q4 envelope's iteration from the Loop status at
		// emit time — the proxies cannot fill it (their env is immutable), and
		// an empty field is exactly the R31 I107 row 24 defect. An unreadable
		// Loop yields "" and the relay writes "unknown" (never empty).
		Iteration: func(namespace, name string) string {
			var loop coxv1alpha1.Loop
			key := client.ObjectKey{Namespace: namespace, Name: name}
			if err := mgr.GetClient().Get(context.Background(), key, &loop); err != nil {
				return ""
			}
			return strconv.Itoa(loop.Status.Iteration)
		},
		Log: ctrl.Log.WithName("alert-relay"),
	}
	if err := mgr.Add(relay); err != nil {
		return nil, fmt.Errorf("register the alert relay Runnable: %w", err)
	}
	return holder, nil
}
