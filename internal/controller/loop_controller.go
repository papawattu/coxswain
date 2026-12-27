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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	netip "net/netip"
	neturl "net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"time"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
	"github.com/papawattu/coxswain/internal/cni"
	"github.com/papawattu/coxswain/internal/deliverytitle"
	"github.com/papawattu/coxswain/internal/egress"
	"github.com/papawattu/coxswain/internal/engine"
	"github.com/papawattu/coxswain/internal/policy"
	"github.com/papawattu/coxswain/internal/proxy"
	"github.com/prometheus/client_golang/prometheus"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// B5a: Prometheus metrics (the plan's "metrics endpoint already serves
// operator metrics"). The plan does not enumerate the metric set; these
// four are the ones the controller already tracks in status (iteration,
// stall fires, token usage) — the minimum useful set for a dashboard.
//
// Registration: prometheus.NewCounterVec/NewGaugeVec WITHOUT an explicit
// registerer default to the prometheus.DefaultRegisterer (the process-wide
// default registry). The controller-runtime manager serves its /metrics
// endpoint from metrics.Registry (a DIFFERENT registry) — so these metrics
// are NOT served at the manager's /metrics unless explicitly registered
// there. We register them on metrics.Registry in init() below (the test
// reads from metrics.Registry, matching the manager's served endpoint).
var (
	// coxswain_loop_phase_transitions_total: bumped on every new-phase
	// transition (the claim-driven advance in recordPhaseClaim + the
	// bootstrap's first transition). This counts PHASE TRANSITIONS, not
	// iterations (an iteration is a full cycle of the phase machine;
	// status.iteration is the iteration counter).
	loopPhaseTransitionsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "coxswain_loop_phase_transitions_total",
		Help: "Total Loop phase transitions (new-phase advances), by destination phase.",
	}, []string{"phase"})
	// coxswain_loop_iterations_total: bumped when status.iteration
	// increments (the iterate path in applyVerifyOutcome + the re-plan
	// path). This is the "iterations per Loop" metric from PLAN-BETA B5.
	loopIterationsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "coxswain_loop_iterations_total",
		Help: "Total Loop iteration increments (status.iteration advances: the verify-iterate and re-plan paths).",
	})
	// coxswain_verify_results_total: bumped on every verify outcome decision
	// (pass / fail / infra). This is the "verify pass rate" metric from
	// PLAN-BETA B5 (pass rate = pass / (pass + fail), computed in PromQL).
	verifyResultsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "coxswain_verify_results_total",
		Help: "Total verify outcomes, by result (pass|fail|infra).",
	}, []string{"result"})
	// coxswain_loops_completed_total: bumped once per Loop on the terminal
	// transition (Succeeded or Failed). This enables "tokens per success"
	// (tokens / completed{result="succeeded"}, computed in PromQL).
	loopsCompletedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "coxswain_loops_completed_total",
		Help: "Total Loops that reached a terminal phase, by result (succeeded|failed) and reason.",
	}, []string{"result", "reason"})
	loopStallsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "coxswain_loop_stalls_total",
		Help: "Total times the P2e stall gate fired (a new verify Job reached k consecutive identical check outputs).",
	})
	// B5a: loops_active is now a custom Collector (loops_active_collector.go)
	// that counts Loops per non-terminal phase from the cache at scrape time.
	// It is registered in SetupWithManager (where the client is available),
	// not in init(). The GaugeVec is removed.
	loopTokensTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "coxswain_loop_tokens_total",
		Help: "Total model tokens consumed, as folded into status.budget from the proxy reading, by kind (prompt|completion).",
	}, []string{"kind"})
	// F44: requests the model proxy forwarded without a parseable usage
	// object, as folded into status.budget (process-wide; the per-Loop view is
	// status.budget.unmeteredRequests and the MeteringDegraded condition).
	loopUnmeteredRequestsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "coxswain_unmetered_requests_total",
		Help: "Total model requests forwarded without a usage object, as folded into status.budget (not counted toward token or cost caps).",
	})
	// F30 (PLAN.md Phase 7 "memory-write rate"): coxswain_memory_writes_total
	// is bumped once per Loop on the transition that sets the MemoryWriteDone
	// condition (written = the writer Job succeeded, failed = it failed).
	memoryWritesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "coxswain_memory_writes_total",
		Help: "Total memory-writer outcomes, once per Loop, by outcome (written|failed).",
	}, []string{"outcome"})
	// coxswain_memory_lessons_total counts the lessons in a successful write's
	// summary by verdict: kept (written), static-drop (any drop not made by the
	// curator: static policy, ineligible outcome, duplicate), curator-drop (the
	// curator dropped it or was unavailable). When the writer capped the summary
	// (F80/F80b) the counts line still gives kept and the total dropped, but the
	// drop split covers only the per-lesson lines that survived the cut — see
	// memoryWriteVerdicts.
	memoryLessonsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "coxswain_memory_lessons_total",
		Help: "Total lessons in memory-writer summaries, by verdict (kept|static-drop|curator-drop).",
	}, []string{"verdict"})
)

func init() {
	metrics.Registry.MustRegister(loopPhaseTransitionsTotal)
	metrics.Registry.MustRegister(loopIterationsTotal)
	metrics.Registry.MustRegister(verifyResultsTotal)
	metrics.Registry.MustRegister(loopsCompletedTotal)
	metrics.Registry.MustRegister(loopStallsTotal)
	// B5a: loops_active is a custom Collector, registered in SetupWithManager.
	metrics.Registry.MustRegister(loopTokensTotal)
	metrics.Registry.MustRegister(loopUnmeteredRequestsTotal)
	metrics.Registry.MustRegister(memoryWritesTotal)
	metrics.Registry.MustRegister(memoryLessonsTotal)
}

// C2 (ADR-0006 item 2): the model proxy sidecar contract. The agent holds no
// model key; it talks to the local proxy on COX_MODEL_BASE_URL, which holds the
// key (mounted only into the proxy) and injects auth.
const (
	// proxyContainerName is the name of the model proxy sidecar container.
	// modelCredsVolume is the name of the Secret volume that carries the model
	// API key + base URL (mounted read-only into the proxy only).
	modelCredsVolume = "model-creds"
	// coxModelBaseURL is the env var the operator sets on the agent so it talks
	// to the local proxy (a Loop cannot override it: COX_* names are rejected
	// at admission, I34).
	coxModelBaseURL = "COX_MODEL_BASE_URL"
	// coxModelTimeout is the env var carrying spec.loop.modelTimeoutSeconds
	// (F46) as a Go duration; the runner reads it into PhaseConfig.ModelTimeout.
	coxModelTimeout = "COX_MODEL_TIMEOUT"
	// coxShellTimeout is the env var carrying spec.loop.shellTimeoutSeconds
	// (T-133) as a Go duration; the runner reads it into
	// PhaseConfig.ShellTimeout (absent: the runner's default of 300s stands).
	coxShellTimeout = "COX_SHELL_TIMEOUT"
	// coxMaxSteps is the env var carrying spec.loop.maxSteps (T-28) as a bare
	// integer; the runner reads it into the per-phase-run model-round cap
	// (absent leaves the runner's compiled-in default of 25).
	coxMaxSteps = "COX_MAX_STEPS"
	// coxPlanMaxBytes is the env var carrying spec.loop.planMaxBytes (T-29);
	// the runner reads it into PhaseConfig.PlanMaxBytes (absent: the runner's
	// compiled-in 16384-byte default stands; out of range 1024-65536 the
	// runner fails at startup).
	coxPlanMaxBytes = "COX_PLAN_MAX_BYTES"
	// coxGoal is the env var the operator sets on the agent carrying
	// spec.goal (S3, GAP 1: the goal was never passed to the agent). COX_* is
	// I34-protected, so a Loop cannot override it.
	coxGoal = "COX_GOAL"
	// coxAcceptanceCheckPrefix prefixes the env vars carrying
	// spec.verify.acceptanceChecks to the agent, one per check, numbered from
	// 0. The runner lists them in its prompts; they inform the agent and are
	// never a gate input (the verify Job reads the spec itself).
	coxAcceptanceCheckPrefix = "COX_ACCEPTANCE_CHECK_"
	// coxDeliveryTitle is the env var the operator sets on the agent carrying
	// the derived delivery title (P5e, R28 I94): deliverytitle.Title(loop.Spec.Goal).
	// It is the same string the deliver Job uses for the PR title, so the
	// runner implement-commit subject and the PR title match. COX_* is
	// I34-protected, so a Loop cannot override it.
	coxDeliveryTitle = "COX_DELIVERY_TITLE"
	// workspaceInitContainerName is the base name of the workspace clone
	// container (S3a). It clones spec.workspace.repo @ ref into the
	// 'workspace' volume and writes the resolved SHA to baseCommitFile.
	// I284 / D146 (a): the first clone no longer runs in the sandbox pod —
	// buildCloneJob renames the container to "clone" on the Job pod, and the
	// baseCommit read-back keys on that name.
	workspaceInitContainerName = "init-workspace"
	// phaseInitContainerName is the name of the sandbox pod's phase-init
	// container (S4, ADR-0004). It materialises the operator's
	// status.desiredPhase into <workspace>/.coxswain/desired-phase (the
	// runner's read channel; the operator is the sole writer of the phase).
	phaseInitContainerName = "init-phase"
	// coxPlanHashFile / coxPlanFeedbackFile (B3, PLAN-BETA / PLAN.md Phase 4):
	// the .coxswain files the phase-init container writes for the runner's
	// PLANNING phase. plan-hash carries the SHA-256 (lowercase hex, 64 chars)
	// of the plan the user approved via cox approve (the operator writes it
	// from the PlanApproved condition's message on the Manual gate; the
	// runner reads it after writing the fresh PLAN.md and compares to detect
	// a plan change — an empty file means "no approved plan" (a fresh Loop
	// or a plan the user has not approved yet), so the change check is a
	// no-op). plan-feedback carries the rejection reason the user set via
	// cox reject --reason (the operator writes it from the PlanRejected
	// condition's message on the Replan action); the runner's planning prompt
	// includes it so the next plan addresses the rejection. An empty file
	// means "no prior rejection" (the prompt is unchanged).
	//
	// Both files are cleared (removed) by the phase-init container when
	// there is nothing to write: a stale file from a prior phase run must
	// not leak into the next plan (the runner reads the file as the "current"
	// signal).
	coxPlanHashFile     = "plan-hash"
	coxPlanFeedbackFile = "plan-feedback"
	// coxVerifyFeedbackFile (T-119) carries the failed check to the next
	// Implementing run, as plan-feedback does for Planning.
	coxVerifyFeedbackFile = "verify-feedback"
	// gotmpDir (F13) is the Go build temp dir the operator creates on the
	// workspace PVC and points the agent's GOTMPDIR at (see the agentEnv
	// comment above: the original F13 location /workspace/.gotmp leaked
	// leftover go-build* work dirs into the verified commit and the delivery
	// PR; it now lives inside the operator-owned .coxswain dir so
	// commitWorkspace's exclusion covers it). The runner package mirrors this
	// value in its own constant (runner.gotmpPath); the two must stay in sync
	// — the controller and the runner are separate binaries and the
	// controller must not import the runner (same convention as
	// coxPlanHashFile). Nothing hashes or size-limits the dir as a whole.
	gotmpDir = ".coxswain/gotmp"
	// plan-attempt (I42b; the .coxswain filename the phase-init container
	// writes for the runner's plan-attempt marker, defined in internal/initcmds
	// as planAttemptFile): the runner reads it and echoes it into its claim;
	// advancePhaseFromClaim rejects a claim whose planAttempt does not match
	// status.planAttempt (a stale Planning success claim from a prior attempt
	// cannot satisfy the new phase).
	// workspaceCredsUsernameKey / workspaceCredsPasswordKey are the keys the
	// spec.workspace.gitCredentialSecret Secret MUST carry: a standard
	// kubernetes.io/basic-auth Secret (the same shape as the samples
	// 'samples-git-cred'), mounted by items at /workspace-creds/username and
	// /workspace-creds/password. The clone container's inline credential
	// helper reads them per git invocation — nothing is ever written (see
	// buildWorkspaceInitContainer).
	workspaceCredsUsernameKey = "username"
	workspaceCredsPasswordKey = "password"

	// workspaceCredsVolume is the Secret volume carrying the git credential
	// (S3a, ADR-0006). I284: it is a volume on the <loop>-clone Job's pod
	// ONLY — the sandbox pod carries no Secret volume at all; the agent
	// never sees git credentials (zero credentials in the agent).
	workspaceCredsVolume = "workspace-creds"
	// workspaceVolumeName is the name of the 'workspace' volume (S3a), backed
	// by the per-Loop PVC: shared by the agent (the sandbox pod) and the
	// clone container (the <loop>-clone Job's pod), which clones
	// spec.workspace.repo into it. One constant so the agent container,
	// clone container, and pod volume spec cannot drift
	// (goconst: the literal recurs in several places).
	workspaceVolumeName = "workspace"
	// httpPortName is the named port on the proxy/egress-proxy containers (the
	// port is the constant below; the name is what services reference).
	httpPortName = "http"
	// localhostProxyBaseURL is where the proxy listens on the sandbox pod's
	// loopback interface. The agent reaches it over localhost, not the network.
	// readOnlyMode is the default file mode for the model-creds Secret volume
	// (0444: the key is read-only, even in the proxy).
	readOnlyMode int32 = 0o444

	// The agent's writable mount points. Single source of truth for the pod spec;
	// the AgentPolicy exec XValidation (api/v1alpha1/agentpolicy_types.go) MUST
	// stay in sync with this set — a CRD CEL rule cannot reference Go code, so
	// adding a mount here without updating the XValidation would silently make
	// the new mount a spoofable exec target.
	agentWorkspaceMount = "/workspace"
	agentScratchMount   = "/scratch"
	agentTmpMount       = "/tmp"
	// allCaps is the capability name for the Drop: ALL security context.
	allCaps corev1.Capability = "ALL"
)

// LoopReconciler reconciles a Loop object.
//
// Phase 0 scope: ensure the Loop's Sandbox exists and log it. The phase state
// machine (Planning → Implementing → Verifying, budgets, stall, checkpoints)
// lands in Phase 1 (docs/PLAN.md).
type LoopReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// pendingMemoryMetric (F30) holds a memory-write outcome noted when
	// MemoryWriteDone is set in memory, keyed by namespace/name. It is
	// counted only after the status update persists the condition
	// (finalizeLoopStatus), so a Conflict that drops the in-memory condition
	// cannot count the same write twice. A re-note overwrites (never appends).
	pendingMemoryMetric sync.Map

	// loopNameTakenSummaryEvents (D119 step 2) holds one entry per Loop UID
	// that already received a LearnSummaryNameTaken Warning Event (a foreign
	// ConfigMap owns the <loop>-learn-summary name). sync.Map used as a set:
	// LoadOrStore reports true only the FIRST time a UID is seen, so the
	// Event is emitted at most once per Loop instead of on every reconcile
	// (the recordAuditOnlyIgnored status-changed pattern cannot fit — nothing
	// in the Loop's status records the collision). Process-wide in-memory
	// (lost on an operator restart, which re-emits once; acceptable — the
	// Event stays visible via kubectl and the log line fires every reconcile).
	loopNameTakenSummaryEvents sync.Map

	// RESTMapper is the manager's dynamic RESTMapper (SetupWithManager wires
	// mgr.GetRESTMapper()). It is the source of truth for "is the CRD for
	// this type installed?" (I88): the VolumeSnapshot watch is registered
	// ONLY if it resolves volumeSnapshotGVK at setup, and the reconcile-side
	// snapshot reads (ensureCheckpoint / the GC) are gated on the same check
	// so a CRD-less cluster's manager cache is never asked to watch the
	// absent type (a List on it would wedge the cache). nil (a bare test
	// reconciler without SetupWithManager) is treated as PRESENT (the test
	// envtest has the CRD; the no-CRD spec overrides snapshotCRDPresent).
	RESTMapper meta.RESTMapper

	// apiReader is the operator's non-cached client (mgr.GetAPIReader()), used
	// for the baseCommit read-back (S3a; I284: now the CLONE POD): the sandbox
	// pod is not in the manager's Pod cache (the cache is scoped to
	// ProxyComponentSelector), so a cached Get returns NotFound and the
	// read-back silently skips. The APIReader hits the API server directly, so
	// the clone pod's container termination message is always readable. nil
	// (a bare test reconciler without SetupWithManager) falls back to the
	// cached client for the Get.
	apiReader client.Reader

	// SecretOptInRequired is the D76(a) + D102 secret-opt-in gate (R30, owner
	// decisions 2026-11-01). When true, every Secret a Loop names must exist
	// and carry coxswain.io/usable: "true" before any object that mounts or
	// uses it is created (see applySecretsGate). cmd/main.go sets it to true
	// (fail-closed by default); the test reconcilers built by the shared
	// helpers keep the zero value (off) so the specs that name test Secrets
	// that never existed or were never labelled are unaffected — the D76
	// specs opt in explicitly (the cmd-level test asserts main's default is
	// true, so a missed wiring cannot silently disable the gate).
	SecretOptInRequired bool

	// Enforcer is the eBPF engine seam (ADR-0007 Q3/D30). When set, the operator
	// emits the Loop's effective policy through the engine and gates the sandbox
	// on positive evidence that enforcement is active (D30). When nil, the
	// operator treats enforcement as unavailable (PolicyEnforced=False,
	// reason EngineUnavailable) and holds the sandbox Suspended (fail-closed).
	Enforcer engine.Enforcer
	// AllowUnenforced is the off-by-default escape hatch (P1 merge): when true,
	// Loops run with PolicyEnforced=False reason EnforcementDisabled rather
	// than being held Suspended. For dev/kind only — never in production.
	AllowUnenforced bool

	// readCheckOutput is the P2e seam for reading a failing verify check's
	// raw output (the terminationMessage of the check container — NO pod-log
	// read). When set, the stall gate uses it; when nil it falls back to
	// defaultReadCheckOutput (the live read). The envtest specs drive it for
	// a deterministic output without a real verify Job (the spec's
	// readCheckOutput seam, P2e item 2).
	readCheckOutput func(pod *corev1.Pod, checkName string) (string, bool)

	// VerifyPodLogTail is the T-90 (AC1) seam for reading the dying verify
	// check's last output (the pod log, the check container's own stream):
	// the verify-infra failure decision calls it best effort, and a nil seam
	// (a bare test reconciler) or an error (the pod is gone — the read races
	// the Job deletion) degrade the clause to "tail not available". main
	// wires it to the pods/log API.
	VerifyPodLogTail func(ctx context.Context, pod *corev1.Pod, container string) (string, error)

	// CNIProber is the network-layer seam the operator uses (D38), analogous to
	// Enforcer (D30). When set, the operator gates the sandbox on the CNI probe
	// result (NetworkEnforced condition): a CNI that does not police pod ->
	// host-network egress — or an unavailable probe — holds the sandbox
	// Suspended (fail-closed) unless AllowUnenforcedNetwork is set.
	// When nil there is no evidence at all: the gate reports
	// NetworkEnforced=False reason=ProbeUnavailable and holds the sandbox
	// Suspended (F51 P2-3) — AllowUnenforcedNetwork is the only way to run
	// without a prober, and it records EnforcementDisabled. The probe itself
	// runs in the leader-elected Runnable (internal/cni); the reconcile only
	// reads the current result via LatestResult().
	CNIProber cni.CNIProber
	// Audit is the alert relay's read seam (F62): the reconcile reads the
	// relay's per-Loop blocked-action count and stream health and writes
	// status.policy.blockedCount + the PolicyBlocked condition. The relay runs
	// in a leader-elected Runnable (internal/alerts) that follows the engine's
	// and the proxies' pod logs; the reconcile never reads a log itself.
	// When nil the relay is not installed (a bare test reconciler, or a
	// deliberately silent install): nothing is written, so the count stays nil
	// — never 0 (I32). AllowUnenforcedNetwork is the unrelated D38 hatch.
	Audit AuditReader
	// AllowUnenforcedNetwork is the off-by-default network escape hatch (D38),
	// separate from AllowUnenforced (the eBPF gate): when true, Loops run with
	// NetworkEnforced=False reason EnforcementDisabled rather than being held
	// Suspended. For dev/kind only — never in production.
	AllowUnenforcedNetwork bool
	// FenceWaitImage is the image the sandbox's fence-wait init container
	// runs (the CNI probe image, --cni-probe-image; empty =
	// cni.PinnedProbeImage). It must provide python3.
	FenceWaitImage string
	// FenceWaitBudget bounds the sandbox's fence-wait (--cni-fence-wait-budget;
	// zero = cni.DefaultFenceWaitBudget).
	FenceWaitBudget time.Duration

	// MemoryStorageClass is the P5a memory PVC's StorageClass (nil/empty =
	// the cluster default). On kind clusters whose default StorageClass
	// (rancher.io/local-path, nodePathMap) is RWO-only, set this to a
	// RWX-capable class (e.g. local-shared) so the memory PVC can be Bound
	// and the copy-in init container runs.
	MemoryStorageClass string

	// LoopNodeSelector is the C2 + D101 node-placement flag
	// (--loop-node-selector): the node labels every operator-owned Loop
	// workload (the sandbox template, the proxy pods, the verify/deliver/
	// memory-writer Jobs) is pinned to. Empty (the default) = no placement —
	// today's behaviour.
	LoopNodeSelector map[string]string
	// LoopTolerations is the C2 + D101 node-placement flag
	// (--loop-tolerations): the node tolerations every operator-owned Loop
	// workload carries (the pool's NoSchedule taint). Empty (the default) =
	// no tolerations.
	LoopTolerations []corev1.Toleration

	// VerifyDeadlineSeconds is the operator's configured activeDeadlineSeconds
	// for the verify Job (--verify-deadline-seconds, T-90 AC2). 0 (the
	// default) = the shipped VerifyJobActiveDeadlineDefault (1800s, sized for
	// a cold download+build+test — the old 900s was tight under contention,
	// T-89). It is stamped on the Job's spec, and a Job created by an older
	// build keeps the deadline it was created with (the failure message reads
	// the Job's own spec, not this field).
	VerifyDeadlineSeconds int64

	// MemoryWriterImage is the image every operator-binary container runs
	// (the memory-writer Job, the verify-scan init and judge Job, and — D154
	// (a) — the sandbox's phase-init and memory-copy-in init containers): the
	// operator's own image. It is REQUIRED (main fails at startup when it is
	// empty, see validateNewLoopReconcilerOptions); the workspace-git-image
	// fallback in memoryWriterImage() is envtest-only (envtests do not run
	// real containers, so the image value is irrelevant there).
	MemoryWriterImage string

	// CNIRegateSource is the source the Loop controller watches for CNI probe
	// re-gate requests (D38, design point 3a). When set, SetupWithManager adds
	// a WatchesRawSource on it; a result change enqueues every Loop so it
	// re-reads the cached probe result and re-gates. When nil (envtest) the
	// controller only re-gates on its normal watch (the probe result is read on
	// each reconcile anyway).
	CNIRegateSource source.TypedSource[reconcile.Request]

	// Recorder emits the Kubernetes Event on a NetworkEnforced condition
	// change (D38 design point 3). nil (most envtests) = no Event. Typed with
	// client-go's record.EventRecorder so the manager's GetEventRecorderFor and
	// the test FakeRecorder both satisfy it.
	Recorder record.EventRecorder

	// applyEnforcementWritesFn is the F12 deleting-path seam: a test drives the
	// Enforcer.Apply (the KubeArmorPolicy write) directly without a real
	// unstructured round-trip (the envtest cluster has no KubeArmorPolicy
	// CRD). nil (the default) = the Enforcer's own Apply (the live behaviour).
	ApplyEnforcementWritesFn func(ctx context.Context, loop *coxv1alpha1.Loop, ep policy.EffectivePolicy) error

	// workspaceDriverSeam is the B1 checkpoint seam: it resolves the
	// workspace PVC's CSI driver for the VolumeSnapshotClass support check.
	// When set (a test drives it directly without a real StorageClass — the
	// workspace PVC is created with a nil storageClassName, so the live
	// resolver defers to the default StorageClass, which a test does not
	// want to read), the operator uses it instead of the live read. nil
	// (production, most tests) uses the live read.
	workspaceDriverSeam func(ctx context.Context, loop *coxv1alpha1.Loop) (string, bool)

	// snapshotCRDPresent is the B1 checkpoint seam: it reports whether the
	// VolumeSnapshot CRD is resolvable (the I88 gate for the watch + the
	// reconcile-side reads). It is a FUNCTION FIELD (not a method) so a test
	// can override it (the no-CRD spec sets it to return false without
	// wiring a RESTMapper that does not resolve the GVK). nil (production,
	// most tests) reads r.RESTMapper (a nil mapper — a bare test reconciler
	// without SetupWithManager — is treated as PRESENT, because the test
	// envtest has the CRD).
	snapshotCRDPresent func(ctx context.Context) bool

	// lastDeliverDescriptionEnsureErr is the last non-nil error returned by
	// ensureDeliverDescriptionConfig on this reconciler (the R27/P1 race fix
	// holds the deliver Job until the description ConfigMap exists; the
	// Forbidden path proceeds deliberately with the fallback and does not
	// hold the Job).
	lastDeliverDescriptionEnsureErr error

	// readBaseCommit is the baseCommit read-back seam (S3a; I284: now the
	// CLONE POD). The default (nil) reads the clone Job pod's CLONE container
	// termination message via the operator's APIReader path (a real, non-
	// cached client) and validates it as a 40-hex commit SHA. The S3a envtest
	// suite overrides the field directly to simulate a pod. When the field is
	// non-nil, the caller invokes the field; when nil, it invokes the method
	// (the real APIReader path). A non-SHA message (or absent pod/container)
	// is NOT an error — the clone container may not have terminated yet, so
	// return ("", false, nil) and let the caller requeue. A real read failure
	// (e.g. the pod vanished mid-reconcile) IS an error (the caller logs and
	// requeues).
	readBaseCommit func(ctx context.Context, loop *coxv1alpha1.Loop) (string, bool, error)

	// readPhaseClaim is the ADR-0004 claim read seam (S4). The default (nil)
	// reads the sandbox pod's AGENT container termination message via the
	// operator's APIReader path (a real, non-cached client): the one-shot
	// runner writes its claim to /dev/termination-log and exits 0 (or 1 when
	// blocked), and the kubelet keeps the container Terminated (no in-place
	// restart of the one-shot runner under the sandbox pod's restartPolicy;
	// a restarted container's last claim is carried in LastTerminationState,
	// which the live reader falls back to), so the message is stable until
	// the operator recreates the pod (the per-phase recycle). The envtest
	// suite overrides the field to simulate a pod; when nil, the real
	// APIReader path runs. A nil claim (no agent status yet / still running /
	// no message) is NOT an error — the caller requeues. (ADR-0005: the
	// message is a CLAIM — size-limited, strict-parsed, and never a gate
	// input; the reader rejects it and logs.)
	readPhaseClaim func(ctx context.Context, loop *coxv1alpha1.Loop) (*PhaseClaim, error)

	// baseCommitSeeded is a test seam for the clone-pending timer: when
	// set, the 5s clone-pending RequeueAfter is suppressed (a spec that
	// seeds status.baseCommit itself, or that asserts the budget
	// RequeueAfter, can read the budget value without the 5s timer masking
	// it. The timer's own spec (B1) does not set the seam).
	baseCommitSeeded bool

	// phaseGate is the OS8 phase-gate seam: it decides whether the phase
	// machine may advance from current to next (an approval hold, or a future
	// observer-proposed hold). The S4 build ships exactly one implementation,
	// autoApprovePhaseGate (option B: NO approval gate — the owner's bar is
	// Planning -> Implementing -> Verifying); nil is treated as auto-approve
	// so a bare test reconciler keeps the existing advance behaviour.
	phaseGate PhaseGate

	// now is the clock the operator uses to stamp status (S4 review P2, R18):
	// recordPhaseClaim's caller stamps LastActivityTime from it. It defaults
	// to metav1.Now at each call site; a test may override it to advance time
	// deterministically (metav1.Time marshals at 1-second precision, so a
	// no-churn spec must prove the two reconciles land more than 1s apart).
	now func() metav1.Time

	// SandboxImage is the image the sandbox pod runs. Defaults to a Go dev
	// image; overridable for the smoke test (e.g. the runner image).
	SandboxImage string

	// ProxyImage is the model proxy sidecar image (C2). Defaults to a Go dev
	// stand-in; overridable for the smoke test (e.g. the real proxy image).
	ProxyImage string

	// EgressProxyImage is the egress proxy sidecar image (I42b). Defaults to a
	// Go dev stand-in; overridable for the smoke test (e.g. the real egress
	// proxy image). When the effective policy has no network allows, the
	// egress proxy pod is not created and this image is unused.
	EgressProxyImage string

	// ToolProxyImage is the tool proxy pod image (D41c, ADR-0008). Defaults to
	// the Go dev stand-in (golang:1.26); overridable via the manager's
	// --tool-proxy-image flag. When the effective policy has no tools, no
	// tool proxy pod is created and this image is unused.
	ToolProxyImage string

	// DNSForwarderImage is the per-Loop DNS forwarder pod image (I284 part 2 /
	// D146 (a)). The forwarder runs the dns-forwarder binary; in production the
	// operator passes the operator image (the same image the manager, egress
	// proxy and model proxy use — the operator image carries every cmd/ binary).
	// Defaults to the operator image (empty means "the operator's own image"),
	// overridable for the smoke test. Unlike the egress proxy (no network
	// allows = no pod), the forwarder ALWAYS runs: every Loop's sandbox and
	// verify resolve through it, so this image is always used.
	DNSForwarderImage string

	// WorkspaceGitImage is the trusted image the workspace clone container
	// runs (S3a, GAP 1; I284: the <loop>-clone Job's pod, pre-I284 the
	// sandbox's init container): it must carry git. The operator selects it
	// via --workspace-git-image so the operator (not the agent's image)
	// controls
	// the clone. Defaults to a PINNED alpine/git release (this container
	// handles the credential, so a moving :latest tag is not acceptable).
	WorkspaceGitImage string
	// RunnerImage is the image the operator recognises as the runner (S3b).
	// When spec.agent.image is EMPTY or equals RunnerImage, the agent
	// container's Command is the runner's entrypoint; any other image keeps
	// the 'sleep infinity' stand-in (an explicit opt-out for debugging pods
	// and non-runner images). There is NO runner detection by image name
	// beyond this exact match / empty — a Loop's image is only ever run as
	// the runner when it IS the runner the operator configured.
	// Empty (most envtests) means no Loop is run as the runner: every agent
	// keeps 'sleep infinity'.
	RunnerImage string
	// AgentHarnesses maps an agent-adapter name to the image the operator
	// pins for it (D147, --agent-harness name=image). A Loop with
	// spec.agent.harness set runs the adapter (/usr/local/bin/runner) in the
	// mapped image; a name not in the map holds the Loop (UnknownHarness).
	// Only images listed here run the contract: a Loop cannot name an
	// arbitrary image to run as an agent.
	AgentHarnesses map[string]string
	// AgentHarnessLimits overrides the agent container's memory and CPU limits
	// for a harness (--agent-harness name=image,memory=Q,cpu=Q). A harness
	// not in it keeps the reference runner's limits.
	AgentHarnessLimits map[string]corev1.ResourceList
	// RunnerLimits overrides the agent container's memory and CPU limits for
	// the reference runner (--runner-limits memory=Q,cpu=Q), the Loop whose
	// spec.agent.harness is unset. Empty = the reference runner's 512Mi and
	// 500m (the agentLimits defaults).
	RunnerLimits corev1.ResourceList
	// AgentHarnessShellFree is the operator's attestation, per harness name,
	// that the adapter runs no shell at all (--agent-harness name=image,
	// shell=none; D154 (b)). A Loop whose spec.agent.harness is attested
	// shell-free is exempted from D46's /bin/sh-in-exec-list requirement:
	// its AgentPolicy exec list can fence the shell out of the whole sandbox
	// pod, init containers included. The operator's own init containers are
	// shell-free too (D154 (a), the coxswain-init binary), so the exemption
	// does not wedge the sandbox under a Block policy.
	AgentHarnessShellFree map[string]bool

	// VerifyImage is the DEFAULT image the verify Job's check-* containers
	// run when a Loop declares acceptance checks WITHOUT spec.verify.image
	// (S5a). The checks are user commands that may need a toolchain (`go
	// test` needs a Go image), so the default is a Go image; the trusted
	// git image (WorkspaceGitImage) is NOT usable here (it has no Go).
	// Settable via --verify-image so the operator (not the Loop) can pick a
	// different default. spec.verify.image always wins over this flag.
	VerifyImage string

	// PodCIDR / ServiceCIDR are the cluster's pod and service CIDRs (I42e +
	// I42c NetworkPolicy carve-outs). Read from the operator's environment
	// (POD_CIDR / SERVICE_CIDR) at startup unless overridden here (tests).
	// When empty the controller-side in-cluster check skips the CIDR cases
	// (the CRD CEL rule still rejects .svc / localhost), and I42c's
	// egress-proxy NetworkPolicy omits the operator-supplied carve-outs.
	PodCIDR     string
	ServiceCIDR string

	// ClusterDomain is the cluster's service DNS domain (default
	// cluster.local, settable in tests). Used by proxyServiceURL /
	// egressProxyServiceURL / egressNOProxy (the agent's proxy env URLs) and
	// by the FQDNs the Enforcer puts on the agent's DNS allowlist, so a
	// non-default-domain cluster is supported. (R16 I44 item 2.)
	ClusterDomain string

	// OperatorNamespace is the namespace the operator (controller-manager)
	// runs in (P2b, ADR-0009). It is the source of the proxy pod's usage-port
	// ingress (the <loop>-proxy netpol allows the operator namespace /
	// controller-manager on the usage port, never the agent). Settable in
	// tests; the manager default is the coxswain-system namespace (or the
	// POD_NAMESPACE from env).
	OperatorNamespace string

	// readProxyUsage is the operator's proxy-usage read seam (P2a item 12,
	// P2d). It reads the proxy's cumulative usage reading from the proxy pod's
	// /coxswain/usage endpoint. The default (nil) resolves the proxy pod's IP
	// from the pod status the operator already reads (no new RBAC — the operator
	// already has pod get) and performs a plain HTTP GET to
	// http://<pod-ip>:9090/coxswain/usage. Every envtest spec injects a fake
	// via this field (envtest has neither a proxy pod that serves HTTP nor a
	// kubelet). An error means NO reading this reconcile: status.budget is
	// left unchanged (no reset, no delta — the operator does not guess). That
	// is true of proxy.ErrNotReady (a starting or absent proxy pod); a read
	// FAILURE past the start grace is counted and may set BudgetReadingStale
	// (F44, F84b).
	readProxyUsage func(ctx context.Context, loop *coxv1alpha1.Loop) (proxy.Reading, error)

	// readJudgeProxyUsage is the same seam for the Judge proxy (J5b, D141):
	// nil reads the <loop>-jproxy pod's /coxswain/usage endpoint.
	readJudgeProxyUsage func(ctx context.Context, loop *coxv1alpha1.Loop) (proxy.Reading, error)

	// usageHTTPClient is the http.Client the default readProxyUsage uses. Set
	// in tests to shorten the read timeout; the production default is a 2s
	// timeout (a proxy that does not answer is not worth blocking the
	// reconcile for longer).
	usageHTTPClient *http.Client
}

// +kubebuilder:rbac:groups=coxswain.wattu.com,resources=loops,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=coxswain.wattu.com,resources=loops/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=coxswain.wattu.com,resources=loops/finalizers,verbs=update
// +kubebuilder:rbac:groups=agents.x-k8s.io,resources=sandboxes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agents.x-k8s.io,resources=sandboxes/status,verbs=get
// +kubebuilder:rbac:groups=coxswain.wattu.com,resources=agentpolicies,verbs=get;list;watch
// P6a (D81(b)): the loop's ClusterAgentPolicy is read through the cached
// client (loop_controller.go resolvePolicyRefs), same verbs as AgentPolicy.
// +kubebuilder:rbac:groups=coxswain.wattu.com,resources=clusteragentpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=security.kubearmor.com,resources=kubearmorpolicies,verbs=get;list;watch;create;update;patch;delete
// D33: the operator owns the per-Loop proxy pod + Service (ensureProxy).
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=pods/log,verbs=get
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;delete
// A1 (D52): the static enforcement check reads Nodes (BPF-LSM label) and
// agent Pods (Ready condition) directly from the API server (APIReader).
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list
// D34: the operator creates the per-Loop NetworkPolicies (ensureNetworkPolicy).
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// D38: the operator emits a Kubernetes Event on every Loop when its
// NetworkEnforced condition changes (the probe Runnable's re-gate Event lives
// in internal/cni; this is the condition-change Event the reconcile side emits).
// F48b: get;list are the operator's read of a sandbox pod's own Events (the
// kubelet reports FailedMount/FailedAttachVolume only there, never in the pod
// status). No watch: the read is a per-reconcile namespaced List through the
// uncached apiReader, so nothing needs a cache watch (and an Events informer
// would cache the highest-churn type in the API).
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch;get;list
// S5a (B3): the operator owns the per-Loop verify Job (ensureVerifyJob + the
// exit-code reader; the Job runs the operator's trusted check containers, not
// agent code).
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=create;get;list;watch;delete
// B1 (D59): the operator creates the per-Loop checkpoint VolumeSnapshot after
// each successful verify (ensureCheckpoint) and deletes them in CleaningUp
// (the finalizer's GC). I86: the manager's CACHE reads VolumeSnapshots
// (ensureCheckpoint's AlreadyExists re-read, applyCheckpointRetention's list
// and delete, gcLoopCheckpoints' label list) — the cache lazily watches a
// type the first time the cached client reads it, so the marker needs
// get;list;watch in addition to create;delete (a create-only marker wedges a
// fresh install on the first cached read, exactly like the A6 configmaps P1).
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;watch;create;delete;patch
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotclasses,verbs=get;list;watch
// The checkpoint support check reads the workspace PVC's StorageClass (the
// CSI driver) to find the matching VolumeSnapshotClass.
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch
// A4 (R26): the operator owns the deliver description ConfigMap
// (ensureDeliverDescriptionConfig / cleanupDeliverDescriptionConfig — the facts
// body the push container reads to assemble the draft PR description). Only
// the verbs the code uses: Get (idempotency + foreign guard), Create (ensure),
// Update (facts changed), Delete (cleanup when delivery is no longer expected).
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;delete
// P5b: the operator ensures the memory-writer Job's dedicated ServiceAccount
// in the Loop's namespace (ensureMemoryWriterServiceAccount — the Job runs in
// the Loop's namespace, but the install's SA is in the operator's namespace;
// a Job that references a missing SA cannot create its pod). Only the verbs
// the code uses: Get (idempotency), Create (ensure). The SA is NOT owned by
// the Loop (shared per namespace) and has NO RoleBinding (the Job's pod is
// no-token — automountServiceAccountToken: false — so it makes no API calls).
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create

// agentPoliciesValid runs the C6a AgentPolicy validation gate: when the
// referenced AgentPolicies are invalid it sets PolicyValid=False and suspends
// the sandbox (D30-gate pattern: operatingMode 0 scales the sandbox pod down),
// persisting the condition. It returns false when the Loop is held (invalid
// or transient read error) — Reconcile stops then so no further ensure* runs
// against a policy-invalid Loop.
func (r *LoopReconciler) agentPoliciesValid(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	polResult := r.validateAgentPolicies(ctx, loop)
	if polResult.valid {
		// Clean pass: set PolicyValid=True (R15 round 3: nothing ever set it
		// True before, so a fixed path left the old False condition forever).
		if len(loop.Spec.PolicyRefs) > 0 {
			setCondition(loop, "PolicyValid", metav1.ConditionTrue, "Valid", "all referenced policies (AgentPolicy / ClusterAgentPolicy) are valid")
		}
		// P6a (D98): surface a policyRefs name that names BOTH a namespaced
		// AgentPolicy and a ClusterAgentPolicy (namespaced wins). The set is
		// the resolver's own (validateAgentPolicies already ran both Gets per
		// ref) — no extra API calls here. Transition-gated on the sorted
		// collision set: a Loop that stays collided re-reconciles on the
		// requeue cadence, so one Event per change, not per pass. Neither an
		// Event emission (Recorder failure) nor a persist failure
		// (updateLoopAnnotations logs it) blocks the gate — a lost write
		// degrades to a later Event, never a missed one.
		r.emitPolicyNameCollision(ctx, loop, polResult.policyNameCollisions)
		return true
	}
	setCondition(loop, "PolicyValid", metav1.ConditionFalse, polResult.reason, polResult.message)
	if err := r.suspendSandboxIfRunning(ctx, loop); err != nil {
		return false
	}
	if err := r.Status().Update(ctx, loop); err != nil {
		return false
	}
	return false
}

// modelConfigInvalid enforces the D34 P1 require-pair (endpointSecretRef and
// modelEndpoint set together): a Secret without an endpoint (or an endpoint
// without a Secret) is a misconfiguration that would crash-loop the proxy, so
// it is rejected early with ModelConfigValid=False (the caller requeues).
// I212: a runner Loop with NO model endpoint at all is held the same way
// (reason NoModelEndpoint, distinct from the pair check): the runner requires
// the operator-set model proxy URL, and without it the agent crash-loops in
// Planning with no condition naming the cause (the v0.1.3 smoke run: the
// shipped samples carry the model fields commented out). A non-runner agent
// image is not held: an external agent may not need the model proxy.
func (r *LoopReconciler) modelConfigInvalid(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	if loop.Spec.Agent.EndpointSecretRef == "" && loop.Spec.Agent.ModelEndpoint == "" {
		if !runnerRuns(r, loop) {
			return false
		}
		// spec.agent.modelEndpoint is immutable once set (the CRD's XValidation
		// self == oldSelf), so the only fix is a recreated Loop with the model
		// fields.
		setCondition(loop, "ModelConfigValid", metav1.ConditionFalse, "NoModelEndpoint",
			"spec.agent.endpointSecretRef and spec.agent.modelEndpoint are both empty; the runner needs the operator-set model proxy URL — recreate the Loop with spec.agent.modelEndpoint and spec.agent.endpointSecretRef set")
		if err := r.Status().Update(ctx, loop); err != nil {
			return true // still invalid; the error is the caller's
		}
		return true
	}
	if loop.Spec.Agent.EndpointSecretRef == "" || loop.Spec.Agent.ModelEndpoint != "" {
		return false
	}
	setCondition(loop, "ModelConfigValid", metav1.ConditionFalse, "MissingModelEndpoint",
		"spec.agent.endpointSecretRef is set but spec.agent.modelEndpoint is empty; the pair is required")
	if err := r.Status().Update(ctx, loop); err != nil {
		return true // still invalid; the error is the caller's
	}
	return true
}

// Reconcile moves the cluster state closer to the Loop's desired state.
// phaseBootstrap is the Phase-0 + S4 bootstrap + P2f pause mechanics +
// ensureSandbox step extracted from Reconcile to keep the top-level
// reconcile within the gocyclo budget. It returns (changed, resumeCleared,
// memoryRequeue, err); memoryRequeue is the memory degradation's re-announce
// delay (R39 I144).
func (r *LoopReconciler) phaseBootstrap(ctx context.Context, loop *coxv1alpha1.Loop) (bool, bool, time.Duration, error) {
	changed := false
	if loop.Status.Phase == "" {
		loop.Status.Phase = coxv1alpha1.LoopPhasePending
		changed = true
	}
	// S4 (owner option B: NO approval gate — the bar is Planning ->
	// Implementing -> Verifying): a fresh Loop at Pending starts the phase
	// machine at Planning. The bootstrap runs BEFORE ensureSandbox so the
	// FIRST sandbox is built with the phase-init container already writing
	// status.desiredPhase (Planning) into the workspace — no bootstrap recycle.
	// The sandbox annotation (coxswain.io/desired-phase) stamps the phase it
	// was built for; ensureSandbox deletes+requeues only when it differs from
	// status.desiredPhase (a genuine phase advance).
	if loop.Status.Phase == coxv1alpha1.LoopPhasePending {
		loop.Status.Phase = coxv1alpha1.LoopPhasePlanning
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhasePlanning
		changed = true
		// B5a: count the bootstrap's first transition (Pending -> Planning).
		loopPhaseTransitionsTotal.WithLabelValues(string(coxv1alpha1.LoopPhasePlanning)).Inc()
	}

	// S4 review P1 (R17): the workspace must survive the per-phase pod
	// recycle — a fresh emptyDir per phase wiped PLAN.md and the
	// Implementing edits. The step is a small helper (Reconcile complexity,
	// gocyclo 31). P5a: it also ensures the shared memory PVC (per
	// (namespace, git URL)) that the sandbox's copy-in init container reads.
	if err := r.ensureLoopArtifacts(ctx, loop); err != nil {
		return false, false, 0, err
	}

	// P2f: the Paused phase entry (spec.suspend=true on a non-terminal phase,
	// upgraded from S1) and the resume mechanics (suspend=false resumes only a
	// Suspend pause; the coxswain.io/resume annotation resumes a Stall/Budget
	// pause). Runs AFTER the Phase-0/S4 bootstrap (so a fresh Loop is already
	// at Planning, not the empty phase) and BEFORE ensureSandbox so the
	// sandbox is built with the post-pause/resume phase + OperatingMode in the
	// same pass.
	pauseBlocked, pauseChanged, resumeCleared := r.applyPauseMechanics(ctx, loop)
	changed = changed || pauseChanged

	// F42: best-effort ensure of the agent NetworkPolicy BEFORE the sandbox, so
	// the sandbox gate (an absent agent netpol holds it Suspended) releases in
	// this same reconcile instead of one reconcile later. A failure is not
	// surfaced here: ensureProxyAndNetPolicies repeats the ensure later in the
	// reconcile and surfaces it (condition + Event), and the gate holds the
	// sandbox Suspended meanwhile.
	r.ensureAgentNetPolBeforeSandbox(ctx, loop)

	// I284 part 2 / D146 (a) routing: the forwarder Service must exist before
	// the sandbox is created (the sandbox's dnsConfig names the forwarder
	// Service's ClusterIP; the gate in ensureSandbox holds the sandbox until
	// the ClusterIP is known). The forwarder Service is created by
	// ensureDNSForwarder (which also creates the forwarder pod + netpol);
	// calling it here (before ensureSandbox) ensures the Service exists on
	// the first reconcile, so the sandbox is created on the first reconcile
	// (not held for an extra reconcile).
	if !terminalQuiescent(loop) { // T-71: a finished Loop's forwarder is torn down
		if err := r.ensureDNSForwarder(ctx, loop); err != nil {
			return false, false, 0, err
		}
	}

	memoryRequeue, err := r.ensureSandbox(ctx, loop, pauseBlocked)
	if err != nil {
		return false, false, 0, err
	}
	return changed, resumeCleared, memoryRequeue, nil
}

// validateStep is the C6a + D34 validation step extracted from Reconcile
// to keep the top-level reconcile within the gocyclo budget. It returns
// (result, true) when the validation fails (the caller returns the result),
// or (zero, false) when the validation passes (the caller continues).
func (r *LoopReconciler) validateStep(ctx context.Context, loop *coxv1alpha1.Loop) (ctrl.Result, bool) {
	// C6a (R15 round 3): validate the referenced AgentPolicies BEFORE
	// creating the sandbox (defence in depth: the CRD CEL catches the common
	// case at admission; this catches anything that slips through, including
	// missing/unreadable policies). If validation fails, set
	// PolicyValid=False and suspend the sandbox (if running).
	if !r.agentPoliciesValid(ctx, loop) {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, true
	}
	// D34 (P1): the endpointSecretRef + modelEndpoint pair is required. A
	// Secret without an endpoint (or an endpoint without a Secret) is a
	// misconfiguration that would crash-loop the proxy; reject it early.
	if r.modelConfigInvalid(ctx, loop) {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, true
	}
	// D147: a harness the operator does not list holds the Loop (no sandbox).
	if r.harnessUnknown(ctx, loop) {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, true
	}
	// ADR-0013 (T-20): a verify scratch sizeLimit above the check
	// container's ephemeral-storage limit is meaningless (the pod limit fires
	// first) — hold the Loop (VerifyScratchValid=False + Event naming both
	// values and the fix); no sandbox, no verify Job until corrected.
	if r.verifyScratchLimitHeld(ctx, loop) {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, true
	}
	// D76/D102: the Secret opt-in gate. Every Secret the Loop names must
	// exist and carry coxswain.io/usable: "true" BEFORE any object that
	// mounts or uses a Secret is created (the <loop>-clone Job's git-credential
	// mount — I284: no longer a mount on the sandbox pod, the
	// model/egress/tool proxies, the verify/deliver Jobs). A held Loop
	// gets no sandbox, no verify/deliver Job, and no proxy objects.
	if res, done := r.applySecretsGate(ctx, loop); done {
		return res, true
	}
	return ctrl.Result{}, false
}

// applyBudgetStep is the P2d budget step extracted from Reconcile to keep
// the top-level reconcile within the gocyclo budget. It snapshots the
// budget before the applyBudget call (a COPY of the struct, not a pointer
// — the DeepEqual must compare the pointed-to structs, not the pointer
// values) and returns the RequeueAfter (the quiet wall-clock rule) and
// whether the budget was mutated.
func (r *LoopReconciler) applyBudgetStep(ctx context.Context, loop *coxv1alpha1.Loop) (time.Duration, bool) {
	var budgetBefore *coxv1alpha1.BudgetStatus
	if loop.Status.Budget != nil {
		b := *loop.Status.Budget
		budgetBefore = &b
	}
	budgetRequeue := r.applyBudget(ctx, loop)
	budgetChanged := !equality.Semantic.DeepEqual(budgetBefore, loop.Status.Budget)
	// T-71: a terminal Loop's proxy pods are torn down AFTER the usage read
	// above (the last reading is folded into status.budget first). A failed
	// delete is retried on the work timer; nothing else requeues a terminal
	// Loop.
	if terminalQuiescent(loop) {
		budgetRequeue = 0 // a finished Loop's wall clock no longer runs
		if err := r.teardownTerminalPods(ctx, loop); err != nil {
			logf.FromContext(ctx).Error(err, "Could not delete the finished Loop's proxy pods; retrying", "loop", loop.Name)
			budgetRequeue = workRequeue
		}
	}
	return budgetRequeue, budgetChanged
}

// terminalQuiescent reports whether a terminal (Succeeded/Failed) Loop has
// finished ALL its post-terminal work (T-71): the delivery (the deliver Job runs
// at Succeeded and needs the egress proxy) is terminal or not expected, no
// redeliver is requested, and the memory-writer outcome is recorded
// (MemoryWriteDone, any reason). Only then are its proxy pods torn down, its
// ensure steps skipped and its timers dropped; until then a terminal Loop
// behaves as before.
func terminalQuiescent(loop *coxv1alpha1.Loop) bool {
	if !isTerminalPhase(loop.Status.Phase) {
		return false
	}
	if _, ok := loop.Annotations[redeliverAnnotation]; ok {
		return false
	}
	if deliveryExpected(loop) && !deliverySettledForPinnedCommit(loop) {
		return false
	}
	if handoffReading(loop) {
		return false
	}
	for i := range loop.Status.Conditions {
		if loop.Status.Conditions[i].Type == memoryWriterConditionType {
			return true
		}
	}
	return false
}

// deliverySettledForPinnedCommit reports whether delivery is finished for the
// CURRENT verifiedCommit: a delivery recorded for it, or a DeliveryFailed
// outcome (one Job per commit; redeliver is an annotation). A Delivered=True
// condition for an OLDER commit does not count (a new verifiedCommit
// re-delivers — S6 D27), unlike deliveryTerminal, which reads the condition alone.
func deliverySettledForPinnedCommit(loop *coxv1alpha1.Loop) bool {
	if loop.Status.Delivery != nil && loop.Status.CurrentVerify != nil &&
		loop.Status.Delivery.Commit == loop.Status.CurrentVerify.VerifiedCommit {
		return true
	}
	for i := range loop.Status.Conditions {
		c := &loop.Status.Conditions[i]
		if c.Type == coxv1alpha1.DeliveredCondition {
			return c.Status == metav1.ConditionFalse && c.Reason == coxv1alpha1.ReasonDeliveryFailed
		}
	}
	return false
}

// terminalHoldResult is the result of a validateStep hold (T-71). A hold
// returns before applyBudgetStep, so a finished Loop whose policy, model
// config, harness or Secrets no longer validate would keep its proxy pods and
// be requeued on the hold's timer forever (seen on kind after the first T-71
// rollout). For a quiescent terminal Loop the hold tears the pods down and
// drops the timer; a failed delete is retried on the work timer. Any other
// Loop gets the hold's own result.
func (r *LoopReconciler) terminalHoldResult(ctx context.Context, loop *coxv1alpha1.Loop, res ctrl.Result) ctrl.Result {
	if !terminalQuiescent(loop) {
		return res
	}
	if err := r.teardownTerminalPods(ctx, loop); err != nil {
		logf.FromContext(ctx).Error(err, "Could not delete the finished Loop's proxy pods; retrying", "loop", loop.Name)
		return ctrl.Result{RequeueAfter: workRequeue}
	}
	return ctrl.Result{}
}

// teardownTerminalPods deletes the model proxy, egress proxy, DNS forwarder
// and tool proxy PODS of a terminal (Succeeded/Failed) Loop (T-71). A finished
// Loop has no running sandbox, so nothing needs them; leaving them Running
// held ~3 pods per finished Loop forever, and the model proxy's still-answering
// usage endpoint made applyBudget re-stamp status.budget.lastUsageReadAt on
// every pass, so each pass wrote the Loop status and the watch re-enqueued it
// (a ~3s self-trigger loop). The Services, NetworkPolicies, workspace PVC and
// verify Jobs are left for inspection. Only pods this Loop controls are
// deleted (I2); it is a no-op for a non-terminal Loop and idempotent.
func (r *LoopReconciler) teardownTerminalPods(ctx context.Context, loop *coxv1alpha1.Loop) error {
	if !terminalQuiescent(loop) {
		return nil
	}
	names := []string{proxyPodName(loop.Name), egressProxyPodName(loop.Name), dnsForwarderPodName(loop.Name)}
	for _, name := range names {
		pod := &corev1.Pod{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: name}, pod); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("get pod %s/%s: %w", loop.Namespace, name, err)
		}
		if !metav1.IsControlledBy(pod, loop) {
			continue
		}
		if err := r.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete pod %s/%s: %w", loop.Namespace, name, err)
		}
		logf.FromContext(ctx).Info("Deleted pod of a finished Loop", "pod", name, "loop", loop.Name, "phase", loop.Status.Phase)
	}
	tools := &corev1.PodList{}
	if err := r.List(ctx, tools, client.InNamespace(loop.Namespace), client.MatchingLabels{toolProxyForLabel: loop.Name}); err != nil {
		return nil // a scoped cache cannot list; the named pods above are the common case
	}
	for i := range tools.Items {
		pod := &tools.Items[i]
		if !metav1.IsControlledBy(pod, loop) {
			continue
		}
		if err := r.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete tool proxy pod %s/%s: %w", loop.Namespace, pod.Name, err)
		}
	}
	return nil
}

// s4ClaimAndVerifyJob is the S4 claim read (the runner's claim from the agent
// container's strict-parsed) + the S5a verify Job's ensure (the trusted,
// isolated evidence path). It returns the claimReadPending (the claim was
// recorded but the phase did not advance — a transient parse fail), the
// advancedFrom (the phase advanced from Verifying), the verifyRequeue (the
// stale-Job guard requeue), the s4Changed (the claim read's condition change),
// and the err (the verify Job's ensure error, other than the stale-Job guard).
// Extracted from Reconcile to keep it within the gocyclo budget. The
// applyVerifyOutcome + ensureCheckpointStep calls remain in Reconcile (the
// checkpoint timing must match the B1 specs — the checkpoint is taken on the
// same reconcile as the verify outcome, not in a helper that returns early).
func (r *LoopReconciler) s4ClaimAndVerifyJob(ctx context.Context, loop *coxv1alpha1.Loop) (claimReadPending bool, advancedFrom coxv1alpha1.LoopPhase, verifyRequeue bool, s4Changed bool, err error) {
	// B3 (PLAN-BETA / PLAN.md Phase 4): the plan approval gate runs BEFORE
	// the claim-driven advance: the gate's phase change is authoritative over
	// the claim's advance. The gate is a no-op in Auto mode (the S4 behaviour
	// is preserved); in Manual mode it holds the Planning -> AwaitingApproval
	// advance until the user approves (the phaseGate seam, approvalPhaseGate),
	// applies the onReject action on a rejection, and clears a stale approval
	// on a re-plan. The gate is level-based (a function of the Loop's current
	// status + conditions), so it is idempotent across reconciles. A gate
	// phase change is recorded in advancedFrom ONLY when the gate itself
	// advanced the phase (the claim-driven advance is already recorded by
	// advancePhaseFromClaim; the gate's advance is a separate decision the
	// PhaseAdvanced Event should also cover).
	if r.applyApprovalGate(loop) {
		s4Changed = true
	}
	claimReadPending, s4Changed2, advancedFromClaim := r.advancePhaseFromClaim(ctx, loop)
	s4Changed = s4Changed || s4Changed2
	advancedFrom = advancedFromClaim
	verifyRequeue = false
	if err := r.ensureVerifyJobAndNetPolicies(ctx, loop); err != nil {
		// errVerifyStaleDeleted: the D27 stale-Job guard just deleted a Job
		// (requeue to recreate). errVerifyProxyNotReady: the D61 verify-egress
		// hold — the egress proxy pod is not Ready (external repo), so no
		// verify Job is created yet; requeue so the next reconcile retries once
		// the proxy is Ready. Both are clean requeues, never controller errors.
		if !errors.Is(err, errVerifyStaleDeleted) && !errors.Is(err, errVerifyProxyNotReady) &&
			!errors.Is(err, errVerifyJobTerminating) {
			return claimReadPending, advancedFrom, verifyRequeue, s4Changed, err
		}
		verifyRequeue = true
	}
	return claimReadPending, advancedFrom, verifyRequeue, s4Changed, nil
}

// b2GatedBootstrap is the phase bootstrap gated on the B2 hold: when the B2
// restore step is in progress or deferred (hold), the bootstrap is SKIPPED
// (the PVC must not be recreated empty — the restore step deletes + recreates
// it from the snapshot). Returns the bootChanged (the bootstrap's condition
// change) and the resumeCleared (the P2f resume annotation consumed).
// Extracted from Reconcile to keep it within the gocyclo budget.
func (r *LoopReconciler) b2GatedBootstrap(ctx context.Context, loop *coxv1alpha1.Loop, hold bool) (bool, bool, time.Duration, error) {
	if hold {
		return false, false, 0, nil // the B2 restore is in progress / deferred / rejected — skip the bootstrap
	}
	bootChanged, resumeCleared, memoryRequeue, err := r.phaseBootstrap(ctx, loop)
	return bootChanged, resumeCleared, memoryRequeue, err
}

func (r *LoopReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var loop coxv1alpha1.Loop
	if err := r.Get(ctx, req.NamespacedName, &loop); err != nil {
		// Deleted or never existed: nothing to do.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// baseCommit is immutable once set (ADR-0005 D10) and a stale cache read
	// could miss a concurrent pin: sync it from the non-cached apiReader so
	// this pass's trailing full status replace does not carry a stale (empty)
	// value that the CEL transition rule on status.baseCommit would reject
	// with a 422. (A read failure here is rare — the cached read above just
	// succeeded — and is logged at the default level, not fatal: the
	// trailing-write guard in finalizeLoopStatus still re-syncs before the
	// write.)
	r.syncBaseCommitAtEntry(ctx, &loop)

	// B1 (finalizer): every live Loop carries the checkpoint finalizer (added
	// on the first reconcile; idempotent). It is what keeps the Loop alive
	// long enough to GC its snapshots when the Loop is deleted (CleaningUp).
	//
	// B2: a Loop being deleted (deletionTimestamp set) is in CleaningUp —
	// its normal work is the checkpoint GC (delete the Loop's VolumeSnapshots)
	// and the finalizer holds the Loop until the GC is done (CleaningUp).
	// The B2 restore step runs BEFORE the CleaningUp early return, on the
	// deleting object: a rollback set at the same time as (or after) the
	// delete still has to be decided before the Loop disappears (the
	// condition + the Event + the restored PVC are written at the point of
	// the decision — the PVC is controller-owned, so a restored PVC is
	// garbage-collected with the Loop, and the condition is the durable
	// record the user asked for the restore to have). No restore is APPLIED
	// to a deleting object, though: the B2 restore step returns immediately
	// on a deletionTimestamp (b2ApplyRestoreStep's first guard), so a fork
	// deleted before its restore completes is NOT restored and takes no new
	// Restore decision — the decision it leaves behind is "no restore
	// applies" (a Restore condition written by an earlier live pass is the
	// record that persists). The CleaningUp work (the snapshot GC + the
	// finalizer removal) still runs below, unchanged.
	b2Deleting := !loop.DeletionTimestamp.IsZero()
	// D119 step 2: capture the learn-mode flag BEFORE applyEffectivePolicyAndConditions
	// overwrites the PolicyEnforced condition (the condition is set by the
	// effective-policy step, which runs later; the learn-mode gate reads the
	// condition as it was on the API server when the Loop was re-fetched).
	learnMode := isLearnMode(&loop)
	// B1 (finalizer): every live Loop carries the checkpoint finalizer (added
	// on the first reconcile; idempotent). It is what keeps the Loop alive
	// long enough to GC its snapshots when the Loop is deleted (CleaningUp).
	//
	// B2: a Loop being deleted (deletionTimestamp set) is in CleaningUp —
	// its normal work is the checkpoint GC (delete the Loop's VolumeSnapshots)
	// and the finalizer holds the Loop until the GC is done (CleaningUp).
	// The B2 restore step runs BEFORE the CleaningUp early return, on the
	// deleting object: a rollback set at the same time as (or after) the
	// delete still has to be decided before the Loop disappears (the
	// condition + the Event + the restored PVC are written at the point of
	// the decision — the PVC is controller-owned, so a restored PVC is
	// garbage-collected with the Loop, and the condition is the durable
	// record the user asked for the restore to have). No restore is APPLIED
	// to a deleting object, though: the B2 restore step returns immediately
	// on a deletionTimestamp (b2ApplyRestoreStep's first guard), so a fork
	// deleted before its restore completes is NOT restored and takes no new
	// Restore decision — the decision it leaves behind is "no restore
	// applies" (a Restore condition written by an earlier live pass is the
	// record that persists). The CleaningUp work (the snapshot GC + the
	// finalizer removal) still runs below, unchanged.
	if b2Deleting {
		// B2 (PLAN-BETA, PLAN.md Phase 3 part 2): the B2-deleting early return
		// (validate + the policy gate + the B2 restore decision + the
		// CleaningUp work). The B2 decision is the durable record a deleting
		// Loop leaves behind (finalizeB2DeleteStep persists it before the
		// snapshot GC runs).
		// D119 step 2: forget the deleted Loop's relay state (the learn
		// summary and the F62 snapshot — R52 I249: neither was ever pruned
		// before). The call is nil-safe (r.Audit may be nil).
		r.forgetAuditState(&loop)
		return r.finalizeB2DeleteStep(ctx, &loop)
	}
	if err := r.applyLoopFinalizer(ctx, &loop); err != nil {
		return ctrl.Result{}, err
	}

	// D116: the coxswain.io/retry trigger (p6dRetryStep, extracted for the
	// gocyclo budget). It runs AFTER the validate holds (a held Loop — a bad
	// AgentPolicy or model config — is not a resume target; the hold's own
	// requeue re-evaluates) and BEFORE every terminal-phase short-circuit
	// that would skip a Failed Loop: a Failed Loop's normal passes do
	// nothing (the claim advance, the sandbox-failure count, and the phases
	// all early-return on the terminal phase), so without this early pass an
	// annotated Failed Loop would never resume. applyRetry mutates the
	// in-memory Loop (the episode reset, the Failed-condition clear, the
	// phase move to the phase it failed in) and returns true only on an
	// eligible retry; the mutation reaches the SAME trailing status write as
	// every other pass (no extra write path, no early return), and the
	// annotation is removed AFTER it, in finalizeLoopStatus, next to
	// removeDeliverAnnotation (the I52 pattern).
	retryApplied := r.p6dRetryStep(ctx, &loop)

	// D38: capture the condition set before applyEffectivePolicyAndConditions so
	// a condition-only change (e.g. the NetworkEnforced reason flipping on a
	// probe result change) still triggers a status update. Without this, the
	// "re-gate on flip" spec would never persist the new condition. It is taken
	// BEFORE the F84c terminal clear below, so a clear-only change is persisted
	// by conditionsChanged (and Reconcile needs no extra branch for it).
	condsBefore := make([]metav1.Condition, len(loop.Status.Conditions))
	copy(condsBefore, loop.Status.Conditions)

	// I160 (b): a transition-gated Warning must not re-fire on the retry just
	// because the pass that set the condition errored before the trailing
	// write. If this pass returns before the shared finalize (finalWriteDone
	// still false), persist the changed conditions now — but only when they
	// actually changed and are not already persisted (a self-persisting path —
	// the foreign-Kapt branch, the netpol persist, the D77 budget hold, the
	// validateStep hold — wrote them, and the Get inside
	// persistChangedConditions sees the same conditions, so no second write).
	finalWriteDone := false
	defer r.persistIfNotFinalized(ctx, &loop, condsBefore, &finalWriteDone)

	// F84c + F56: the pre-hold condition surfaces (the f84cF56Surfaces helper
	// keeps the Reconcile within the gocyclo budget). F84c: a terminal Loop is
	// not held for its model proxy, and the clear must run before EVERY hold
	// that can return early — including validateStep just below, which
	// PERSISTS status while it holds (agentPoliciesValid /
	// modelConfigInvalid both call Status().Update), and the restore/b2 and D30
	// holds further down (sandboxSuspendedByGate reaches the D35a gate only
	// after them, and a b2 hold skips the bootstrap and the gate entirely). The
	// return value is not needed here: the snapshot above predates the clear.
	// F56: say on the object whether the sandbox will actually run the runner,
	// or the 'sleep infinity' stand-in because the operator has no
	// --runner-image (the helper keeps terminal Loops untouched).
	r.f84cF56Surfaces(&loop)

	// I47 follow-up (P3): clear a stale PhaseBlocked hold surface on a
	// terminal Loop (a budget/stall/reject/unschedulable failure while
	// held, or a Succeeded advance). Same early-clear region as
	// f84cF56Surfaces: a terminal Loop's normal passes early-return, so
	// without this pass the stale surface would persist. The condsBefore
	// snapshot above makes the condition-only change persist.
	r.clearStalePhaseBlockSurface(ctx, &loop)

	// C6a + D34: validate the referenced AgentPolicies and the
	// endpointSecretRef + modelEndpoint pair (the validateStep helper keeps
	// the Reconcile within the gocyclo budget).
	if res, done := r.validateStep(ctx, &loop); done {
		return r.terminalHoldResult(ctx, &loop, res), nil
	}

	kaptCRDMissing, err := r.applyEffectivePolicyAndConditions(ctx, &loop)
	if err != nil {
		return ctrl.Result{}, err
	}

	// B2 (PLAN-BETA, PLAN.md Phase 3 part 2): the workspace restore step
	// (restore/rollback/fork). It runs BEFORE phaseBootstrap (the bootstrap's
	// ensureLoopArtifacts + ensureSandbox would recreate the PVC and build the
	// sandbox; the restore step DELETEs + recreates the PVC with a dataSource,
	// and the sandbox build reads the PVC by name, not spec, so a restored
	// PVC is invisible to it). A completed restore is one-shot (the Restore
	// condition True/Restored is the marker).
	b2Changed, b2Requeue, b2Hold, err := r.b2ApplyRestoreStep(ctx, &loop)
	if err != nil {
		return ctrl.Result{}, err
	}
	changed := b2Changed || retryApplied // D116: an applied retry's status change (the episode reset, the Failed-condition clear, the phase move) reaches the trailing write

	// Phase 0: a fresh Loop is Pending. (Phase 1 drives the full phase machine.)
	// Phase 0 + S4 bootstrap + P2f pause mechanics + ensureSandbox (the
	// phaseBootstrap helper keeps the Reconcile within the gocyclo budget).
	// B2: when the restore step is in progress or deferred (b2Hold), the
	// bootstrap SKIPS ensureWorkspacePVC (the restore step deletes + recreates
	// the PVC from the snapshot; the bootstrap's empty PVC create would mask
	// the restore decision and recreate the lost PVC empty, defeating the
	// restore). The sandbox build is also skipped (a restored PVC is invisible
	// to the sandbox build — the sandbox reads the PVC by name, not spec).
	bootChanged, resumeCleared, memoryRequeue, err := r.b2GatedBootstrap(ctx, &loop, b2Hold)
	if err != nil {
		return ctrl.Result{}, err
	}
	changed = changed || bootChanged
	// B1 (D59): the checkpoint support check (CheckpointsAvailable condition)
	// and the Required gate. The gate fails the Loop (terminal
	// Failed:CheckpointUnavailable) at start — before any phase work — when
	// spec.checkpoints=Required and the snapshot support is absent (no
	// VolumeSnapshot CRD, or no VolumeSnapshotClass for the PVC's CSI driver).
	// p6dCheckpointGate (extracted for the gocyclo budget) runs the gate and,
	// on a non-hold pass, ORs the bootstrap's resumeCleared flag into changed
	// (the I90 point-of-decision write: the resume annotation is removed in
	// finalizeLoopStatus, and the status write must carry the resumeCleared
	// change so the annotation is not re-asserted by a later pass).
	if done, err := r.p6dCheckpointGate(ctx, &loop, &changed, resumeCleared); done || err != nil {
		return ctrl.Result{}, err
	}

	// D33+D34+D35: the per-Loop proxy, NetworkPolicies, and condition snapshot.
	policiesChanged, err := r.ensureProxyAndNetPolicies(ctx, &loop)
	if err != nil {
		r.persistNetPolFailure(ctx, &loop, policiesChanged)
		return ctrl.Result{}, err
	}
	changed = changed || policiesChanged
	if r.ensureObservedGeneration(&loop) {
		changed = true
	}

	// S4 (ADR-0004): read the runner's claim from the agent container's
	// termination message (strict-parsed), and never a gate input (ADR-0005).
	// S5a (B3): at Verifying, the operator owns the verify Job (the trusted,
	// isolated evidence path). The applyVerifyOutcome reader runs every
	// reconcile at Verifying.
	// B3 (PLAN-BETA / PLAN.md Phase 4): the plan approval gate runs BEFORE
	// the claim-driven advance: the gate's phase change is authoritative over
	// the claim's advance. The gate is a no-op in Auto mode (the S4 behaviour
	// is preserved); in Manual mode it holds the Planning -> AwaitingApproval
	// advance until the user approves (the phaseGate seam, approvalPhaseGate),
	// applies the onReject action on a rejection, and clears a stale approval
	// on a re-plan. The gate is level-based (a function of the Loop's current
	// status + conditions), so it is idempotent across reconciles.
	//
	// The s4ClaimAndVerifyJob helper keeps the Reconcile within the gocyclo
	// budget: it runs the claim-driven advance (advancePhaseFromClaim) and
	// the verify Job ensure (ensureVerifyJob) in one step, returning the
	// claim-read-pending flag, the advance source (for the PhaseAdvanced
	// Event), the verify requeue, and the changed flag.
	claimReadPending, advancedFrom, verifyRequeue, s4Changed, s4Err := r.s4ClaimAndVerifyJob(ctx, &loop)
	if s4Err != nil {
		return ctrl.Result{}, s4Err
	}
	changed = changed || s4Changed

	// ADR-0011 (J1c3): the advisory Judge. When the Loop is held at Verifying
	// for the Judge (reason Judging — set by applyVerifySucceeded when the
	// Judge is enabled), judgeSettleStep ensures the Judge NetworkPolicy +
	// Job and decides the hold: in progress -> requeue (no decision); a
	// terminal Job records the verdict (or JudgeUnavailable, D124) and
	// releases the hold to the delivery hold or Succeeded. It runs BEFORE
	// ensureDeliverAndSettle (which follows applyVerifyOutcome below) so the
	// release-to-Delivering in the same reconcile does not race the
	// delivery path's hold check. It is a no-op when the Loop is not held
	// for the Judge.
	if err := r.judgeSettleStep(ctx, &loop, &changed, &verifyRequeue); err != nil {
		return ctrl.Result{}, err
	}

	// The gate's phase change is recorded in advancedFrom (the PhaseAdvanced
	// Event covers the gate's advance, not just the claim-driven advance).
	// The claim-driven advance is already recorded in advancedFrom by
	// s4ClaimAndVerifyJob; the gate's advance is a separate decision the
	// Event should also cover.
	verifyChanged, verifyOutcomeRequeue := r.applyVerifyOutcome(ctx, &loop)
	changed = changed || verifyChanged
	verifyRequeue = verifyRequeue || verifyOutcomeRequeue

	// B1: take the workspace checkpoint and apply retention. The checkpoint
	// step runs on every reconcile (level-based); the idempotency guard in
	// ensureCheckpoint prevents re-creation (one checkpoint per iteration).
	cpChanged, cpRequeue := r.ensureCheckpointStep(ctx, &loop)
	changed = changed || cpChanged
	verifyRequeue = verifyRequeue || cpRequeue

	// P5b: the memory-writer Job (the operator's sole writer of the shared
	// memory PVC). The Job mounts the workspace PVC read-only and the memory
	// PVC read-write; it runs the operator-controlled memory-write entrypoint
	// (cmd/memory-writer), which reads the runner's proposed lessons from
	// the workspace file, screens them with the static write policy
	// (pkg/memorywrite), and writes the eligible lessons to the memory PVC.
	// The operator gates the Job on a qualifying terminal outcome
	// (Succeeded or Failed:Stalled) and records the outcome on the
	// MemoryWriteDone condition. A failed write does NOT fail the Loop
	// (ADR-0004: the memory is best-effort) — the MemoryWriteDone condition
	// + a Warning Event surface it. The Job is owned by the Loop
	// (controller ref, so deleting the Loop garbage-collects it).
	// The agent's handoff claims (docs/PLAN-VOYAGES.md M2). Before the memory
	// writer: its recorded outcome is how the step tells a Loop that finished
	// under an older operator. It returns no error, so it cannot stop the
	// steps below; the deliver Job waits for it for a bounded time
	// (handoffHoldsDelivery), because the PR description shows the claims.
	r.reconcileHandoff(ctx, &loop, &verifyRequeue)

	if memErr := r.reconcileP5bMemoryWriter(ctx, &loop, &verifyRequeue); memErr != nil {
		return ctrl.Result{}, memErr
	}

	// S6: at Succeeded, the operator owns the deliver Job (the delivery
	// evidence path) for a Loop with spec.delivery.mode == PullRequest and a
	// pinned verifiedCommit. The stale-Job guard (D27) deletes a Job stamped
	// for a different verifiedCommit and requeues (the 5s RequeueAfter in the
	// FINAL return) — never a controller error, never an in-same-reconcile
	// create. The egress proxy's SNI allowlist carries the repo host +
	// api.github.com (GitHub) for the push + the provider API.
	deliverRequeue, deliverKeep, err := r.ensureDeliverAndSettle(ctx, &loop, &changed)
	if err != nil {
		return ctrl.Result{}, err
	}

	// C6a (ADR-0007 Q2): record the effective AgentPolicy for the agent — the
	// union of the allows across every AgentPolicy the Loop references
	// (spec.policyRefs[]). The operator computes the hash and stores it in
	// status.policy.effectiveHash so the decision audit shows what the agent
	// was allowed to do (D32); the hash is over the union, not stored allows.
	hashChanged, err := r.recordEffectivePolicyHash(ctx, &loop)
	if err != nil {
		return ctrl.Result{}, err
	}
	changed = changed || hashChanged

	// F62: the alert relay's blocked-action count (status.policy.blockedCount +
	// the PolicyBlocked condition). It takes &changed rather than returning a
	// flag so Reconcile gains no branch (it sits at its gocyclo budget). A
	// relay outage writes UNKNOWN and clears the count — never 0 (I32) — and a
	// block never fails or pauses the Loop (Q5).
	r.recordBlockedActions(&loop, &changed)

	// D119 step 2: persist the learn-mode Loop's summary to an owned
	// ConfigMap. No return value: Reconcile is at its gocyclo budget.
	// The learnMode flag was captured before applyEffectivePolicyAndConditions
	// overwrote the PolicyEnforced condition (the condition as it was on the
	// API server when the Loop was re-fetched).
	r.recordLearnSummary(ctx, &loop, learnMode)

	// S3a (GAP 1): record status.baseCommit from the workspace clone. The init
	// container's termination message (read via the operator's own APIReader
	// path — NOT a cached client, NOT a kubelet ReadFile) carries the resolved
	// commit SHA; a non-SHA message (e.g. 'no base commit') means the clone
	// failed and the read-back must fail.
	baseCommitPending, baseCommitChanged := r.recordBaseCommitFromClone(ctx, &loop)
	changed = changed || baseCommitChanged

	conditionsChanged := !equality.Semantic.DeepEqual(condsBefore, loop.Status.Conditions)

	// F93a: the unschedulable-Loop-pod bound (the applyUnschedulableLoopPods
	// step, called before the budget step and the D77 budget-hold gate so the
	// surface + terminal failure persist on the held pass too).
	r.f93aUnschedulableStep(ctx, &loop, &changed, &verifyRequeue)

	// P2d: the budget decision — the operator reads the proxy's usage endpoint
	// (the readProxyUsage seam), folds the reading into status.budget (the
	// boot-ID delta rules), accumulates the wall clock, and applies the caps
	// + onExceeded. It is inert in Paused (P2f: the decision re-evaluates on
	// resume) and gated on the verify/stall decisions (stall wins, item 8).
	// It runs every reconcile, including Paused, so a wall-clock hit WHILE
	// paused still records exceeded (P2f spec 14) without re-firing the
	// onExceeded action. The helper returns the RequeueAfter (the quiet
	// wall-clock rule) and whether the budget was mutated (the changed flag).
	budgetRequeue, budgetChanged := r.applyBudgetStep(ctx, &loop)
	changed = changed || budgetChanged

	// D77 (R30): the budget-hold gate (maxCost + a stale reading -> hold). It
	// runs AFTER the proxy ensure (above) and AFTER applyBudgetStep's read
	// (just above) — not in validateStep (a hold there would deadlock a new
	// maxCost Loop with no reading yet: it would never get a proxy, so never
	// a reading). The budget-hold helper (d77BudgetHold) keeps Reconcile
	// within the gocyclo budget: while held it blocks the phase advance and
	// any new sandbox/iteration (the gate sits after the sandbox ensure and
	// the suspend), and the held pass persists via the trailing status write
	// (finalizeLoopStatus) before it returns budgetHoldRequeue — the hold is
	// not left in memory only. The proxy and the usage read keep running while
	// held, so the recovered reading releases the hold on the next pass (no
	// restart, no manual resume). A non-held pass returns ok so Reconcile
	// falls through to the shared trailing status write below.
	if done, d77Err := r.d77BudgetHold(ctx, &loop, changed, conditionsChanged, resumeCleared, deliverKeep, advancedFrom); d77Err != nil || done {
		return ctrl.Result{RequeueAfter: budgetHoldRequeue}, d77Err
	}

	// I52: the trailing status write + the end-of-reconcile annotation PATCH
	// (AFTER it, so the two Loop writes never race) are extracted to
	// finalizeLoopStatus to keep the top-level reconcile within the gocyclo
	// budget. The I49 in-progress keep decision (I61) is carried EXPLICITLY
	// from ensureDeliverRedeliver (the deliver Job is still running — the
	// annotation must stay for the later trigger) and threaded into
	// finalizeLoopStatus: finalize skips the end-of-pass removeDeliverAnnotation
	// patch so the running Job's annotation is not stripped, but the rest of the
	// reconcile (status writes, the requeue) runs unchanged. (Previously the
	// keep decision was an in-memory annotation on the Loop, then an early
	// return that skipped the whole finalize; both were wrong — the I61 risk
	// and the P1 review on #100.)
	// B2 (PLAN-BETA): the restore step's requeue (the snapshot is not
	// ReadyToUse yet — the in-progress state, I49 — or a transient read
	// failed) ORs into the requeue-after (the 5s RequeueAfter in the FINAL
	// return, AFTER the shared Status().Update). A completed restore is
	// one-shot (the Restore condition True/Restored is the marker — no
	// requeue).
	finalWriteDone = true
	return r.reconcileFinal(ctx, &loop, changed, conditionsChanged, resumeCleared, deliverKeep, advancedFrom, b2Requeue, baseCommitPending, claimReadPending, verifyRequeue, deliverRequeue, budgetRequeue, memoryRequeue, kaptCRDMissing)
}

// persistIfNotFinalized is the deferred I160 (b) error-path persist. It is
// called from a branch-free defer in Reconcile and reads the finalWriteDone
// flag via pointer at defer-execution time (after the Reconcile body has
// returned, so the assignment before reconcileFinal is visible); when the
// shared final write ran it is a no-op. The check lives here, not in the
// deferred closure in Reconcile, so the defer carries no branch of its own
// (Reconcile's gocyclo budget — R41 round 2 P1).
func (r *LoopReconciler) persistIfNotFinalized(ctx context.Context, loop *coxv1alpha1.Loop, condsBefore []metav1.Condition, finalWriteDone *bool) {
	if *finalWriteDone {
		return
	}
	r.persistChangedConditions(ctx, loop, condsBefore)
}

// persistChangedConditions persists the in-memory condition changes on an
// error path (I160 (b)): a transition-gated Warning must not re-fire on the
// retry just because the pass that set the condition errored before the
// trailing write. It compares the in-memory conditions against the API server
// (a Get) and persists them only when they differ — so a path that already
// persisted its own conditions (the foreign-Kapt branch, the netpol persist,
// the D77 budget hold, the validateStep hold) performs no second write. No-op
// when the conditions are unchanged (AC4(i): zero extra status writes).
func (r *LoopReconciler) persistChangedConditions(ctx context.Context, loop *coxv1alpha1.Loop, condsBefore []metav1.Condition) {
	if equality.Semantic.DeepEqual(condsBefore, loop.Status.Conditions) {
		return // unchanged -> no write
	}
	fresh := &coxv1alpha1.Loop{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(loop), fresh); err != nil {
		logf.FromContext(ctx).Error(err, "Could not re-read the Loop to persist changed conditions")
		return
	}
	if equality.Semantic.DeepEqual(fresh.Status.Conditions, loop.Status.Conditions) {
		return // already persisted by a self-persisting path -> no second write
	}
	if err := r.Status().Update(ctx, loop); err != nil {
		logf.FromContext(ctx).Error(err, "Could not persist changed conditions before returning the reconcile error")
	}
}

// reconcileFinal is the shared end-of-reconcile step (the I52 final return).
// It ORs the B2 restore step's requeue (b2Requeue) into the verify requeue,
// runs the trailing status write (finalizeLoopStatus), and returns the shared
// requeue decision. Extracted to keep the top-level reconcile within the
// gocyclo budget.
func (r *LoopReconciler) reconcileFinal(ctx context.Context, loop *coxv1alpha1.Loop, changed, conditionsChanged, resumeCleared, deliverKeep bool, advancedFrom coxv1alpha1.LoopPhase, b2Requeue, baseCommitPending, claimReadPending, verifyRequeue, deliverRequeue bool, budgetRequeue, memoryRequeue time.Duration, kaptCRDMissing bool) (ctrl.Result, error) {
	verifyRequeue = verifyRequeue || b2Requeue
	if err := r.finalizeLoopStatus(ctx, loop, changed, conditionsChanged, resumeCleared, deliverKeep, advancedFrom); err != nil {
		return ctrl.Result{}, err
	}
	if terminalQuiescent(loop) {
		// T-71 AC1: a quiescent terminal Loop is not requeued on a timer. It is
		// reconciled again only when its spec or an owned object changes. A
		// workspace clone that never finished (baseCommitPending) and the
		// memory window no longer re-arm it; the verify/claim/deliver flags are
		// real pending work and stay. The one timer left is the retry of a
		// failed pod teardown, which applyBudgetStep sets on budgetRequeue
		// (and zeroes otherwise).
		baseCommitPending, memoryRequeue = false, 0
	}
	return r.reconcileRequeueAfter(r.baseCommitSeeded, baseCommitPending, claimReadPending, verifyRequeue, deliverRequeue, budgetRequeue, memoryRequeue, f92HeldRequeue(kaptCRDMissing, loop.Status.Phase)), nil
}

// finalizeLoopStatus persists the reconcile's status changes (the trailing
// Status().Update) and, AFTER it, removes the coxswain.io/redeliver
// annotation (I52) — the two Loop writes in one reconcile never race (the
// patch reads a fresh copy whose resourceVersion already includes the status
// write). A genuine conflict surfaces as a reconcile error and the next
// reconcile recomputes from a fresh read — no IsConflict overlay-retry:
// re-reading a fresh Loop and re-writing this reconcile's status would
// defeat optimistic concurrency (it can silently overwrite status another
// writer just set). Extracted so the top-level reconcile stays within the
// gocyclo budget.

// p6dCheckpointGate runs the B1 checkpoint gate (applyCheckpointGate) and,
// on a non-hold pass, ORs the bootstrap's resumeCleared flag into the
// caller's changed (the I90 point-of-decision write: the resume annotation
// is removed in finalizeLoopStatus, and the status write must carry the
// resumeCleared change so the annotation is not re-asserted by a later
// pass). Extracted from Reconcile to keep the top-level function within the
// gocyclo budget; the behavior is unchanged — the gate's requeue and the
// resume-clear persistence both still run on the same trailing status write.
func (r *LoopReconciler) p6dCheckpointGate(ctx context.Context, loop *coxv1alpha1.Loop, changed *bool, resumeCleared bool) (bool, error) {
	cpChanged, done, err := r.applyCheckpointGate(ctx, loop)
	if !done {
		*changed = *changed || cpChanged || resumeCleared
	}
	return done, err
}

// f84cF56Surfaces runs the F84c terminal model-proxy-hold clear and the F56
// runner-available surface on the Loop in place. Extracted to keep the
// top-level reconcile within the gocyclo budget; both calls are pure in-place
// condition writes (no API, no state beyond the Loop).
func (r *LoopReconciler) f84cF56Surfaces(loop *coxv1alpha1.Loop) {
	_ = clearModelProxyHoldForTerminal(loop)
	r.surfaceRunnerAvailable(loop)
}

// f93aUnschedulableStep is the F93a unschedulable-Loop-pod bound step,
// extracted from Reconcile to keep the top-level function within the gocyclo
// budget. It runs the applyUnschedulableLoopPods decision and, on changed,
// ORs into the caller's changed flag (the trailing status write persists the
// F93a condition). On stuck, it sets the caller's verifyRequeue flag (the
// shared reconcileRequeueAfter returns the short workRequeue (5s)) so the
// bound is re-checked on EVERY stuck pass — including stuck-but-unchanged
// passes where the condition is already True with the same message. A stuck
// sandbox pod with ready proxies gets no more watch events (a Pending pod
// is not re-scheduled once rejected), so without this requeue the 10m bound
// may never be re-checked. It runs before the budget step and the D77
// budget-hold gate so the surface + terminal failure persist on the held
// pass too.
func (r *LoopReconciler) f93aUnschedulableStep(ctx context.Context, loop *coxv1alpha1.Loop, changed, verifyRequeue *bool) {
	if f93Changed, f93Stuck := r.applyUnschedulableLoopPods(ctx, loop); f93Changed || f93Stuck {
		if f93Changed {
			*changed = true
		}
		if f93Stuck {
			*verifyRequeue = true
		}
	}
}

// d77BudgetHold is the D77 budget-hold gate step (maxCost + a stale reading
// -> hold). It runs the gate (applyBudgetHoldGate) and, on a held pass, runs
// the trailing status write (finalizeLoopStatus) so the BudgetHold condition
// is persisted, then returns (true, err) so Reconcile returns
// budgetHoldRequeue instead of the shared trailing requeue. A non-held pass
// returns (false, nil) and Reconcile falls through to the shared finalize
// below. Extracted to keep the top-level reconcile within the gocyclo budget.
func (r *LoopReconciler) d77BudgetHold(ctx context.Context, loop *coxv1alpha1.Loop, changed, conditionsChanged, resumeCleared, deliverKeep bool, advancedFrom coxv1alpha1.LoopPhase) (bool, error) {
	if !r.applyBudgetHoldGate(ctx, loop) {
		return false, nil
	}
	return true, r.finalizeLoopStatus(ctx, loop, changed, conditionsChanged, resumeCleared, deliverKeep, advancedFrom)
}

// finalizeLoopStatus persists the reconcile's status changes (the trailing
// Status().Update), and — when a phase advance was committed this pass
// (advancedFrom != "") — emits the PhaseAdvanced Event AFTER the status update
// succeeds (I83: the event is emitted only when the advance is persisted, so a
// Conflict on the status update cannot double-emit it on the requeue).
func (r *LoopReconciler) finalizeLoopStatus(ctx context.Context, loop *coxv1alpha1.Loop, changed, conditionsChanged, resumeCleared, redeliverKeep bool, advancedFrom coxv1alpha1.LoopPhase) error {
	if changed || conditionsChanged {
		// A pin that landed mid-pass (after the Reconcile-entry sync) would
		// otherwise make this full status replace carry a stale (empty)
		// baseCommit that the CEL transition rule on status.baseCommit rejects
		// with a 422: re-sync before writing.
		if err := r.restorePinnedBaseCommit(ctx, loop); err != nil {
			return err
		}
		if err := r.Status().Update(ctx, loop); err != nil {
			return err
		}
		// I83: emit the PhaseAdvanced Event only now, after the status update
		// persisted the advance. A Conflict on the status update returns the
		// error above (the event is NOT emitted); the requeue re-processes the
		// claim and emits the event exactly once when the update succeeds.
		if advancedFrom != "" {
			r.emitPhaseAdvancedEvent(loop, advancedFrom)
		}
		// F30: count the memory write only now that its condition is durable.
		r.flushPendingMemoryMetric(loop)
	}
	// P2f: after a valid resume, patch the coxswain.io/resume annotation off
	// (AFTER the status write so the two Loop writes never race — the I52
	// pattern). A refused resume never clears it.
	if resumeCleared {
		if err := r.removeResumeAnnotation(ctx, loop); err != nil {
			return err
		}
	}
	// I61: when the redeliver keep decision is set (a still-running deliver
	// Job — the I49 in-progress case), SKIP the end-of-pass removeDeliverAnnotation
	// patch so the user's coxswain.io/redeliver annotation stays in place for the
	// running Job (a fresh re-read would otherwise see the key present and strip
	// it before the Job's later trigger). The status write above still ran, so
	// the rest of the reconcile is persisted — only the annotation removal is
	// skipped.
	if redeliverKeep {
		// D116: the retry removal still runs (it is independent of the deliver
		// keep decision — a retried Loop's resume and a running deliver Job
		// never coexist: a Failed Loop has no deliver Job).
		return r.removeRetryAnnotation(ctx, loop)
	}
	_, err := r.removeDeliverAnnotation(ctx, loop)
	if err != nil {
		return err
	}
	// D116: the retry annotation is removed here, AFTER the trailing status
	// write, exactly as the redeliver annotation is (the I52 pattern): the
	// fresh re-read inside the patch carries a resourceVersion that already
	// includes the status write, so the two Loop writes never race. It runs
	// for eligible AND ineligible annotated Loops alike (applyRetry decided
	// the eligibility; this is the one-shot cleanup).
	return r.removeRetryAnnotation(ctx, loop)
}

// p6dRetryStep is the D116 coxswain.io/retry trigger, extracted to keep the
// top-level Reconcile within the gocyclo budget (Reconcile calls it once and
// ORs the result into changed — the helper carries no branch of its own).
// See the D116 comment at the call site for the ordering and persistence
// rules (the mutation rides the shared trailing status write; the annotation
// is removed in finalizeLoopStatus, after it).
func (r *LoopReconciler) p6dRetryStep(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	return r.applyRetry(ctx, loop)
}

// emitPhaseAdvancedEvent (OS5, S4) emits the Kubernetes Event on a phase
// transition (stable reason PhaseAdvanced). Best-effort: a failed Event never
// blocks the reconcile; a nil Recorder (most envtests) skips it. The message
// carries the from/to phases (the reason is a fixed, documented string).
func (r *LoopReconciler) emitPhaseAdvancedEvent(loop *coxv1alpha1.Loop, from coxv1alpha1.LoopPhase) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(loop, corev1.EventTypeNormal, phaseAdvancedReason,
		"phase advanced %s -> %s", from, loop.Status.Phase)
}

// resolveBaseCommit dispatches to the test seam (readBaseCommit field) when it
// is set, otherwise to the default APIReader-based read. It returns the SHA,
// whether the clone has terminated (done), and any error. done=false means the
// clone is still running (the caller requeues); done=true with a valid SHA
// means record it; done=true with an error means the clone terminated without
// a SHA (a failure — the caller logs and does NOT requeue for baseCommit,
// since a requeue would not change anything until the clone Job is deleted).
// The S3a envtest suite overrides the field to simulate a pod; a live
// deployment leaves it nil and the default path reads the CLONE POD's
// container termination message (I284 / D146 (a): the clone moved out of the
// sandbox pod into the <loop>-clone Job).
func (r *LoopReconciler) resolveBaseCommit(ctx context.Context, loop *coxv1alpha1.Loop) (string, bool, error) {
	if r.readBaseCommit != nil {
		return r.readBaseCommit(ctx, loop)
	}
	return r.readBaseCommitFromTerminationMessage(ctx, loop)
}

// readBaseCommitFromTerminationMessage (S3a, the reviewer's MVP fix; I284 /
// D146 (a): now the CLONE POD) reads the clone Job pod's container
// termination message — the clone's resolved commit SHA — via the operator's
// APIReader path (a real, non-cached client), and validates it as a 40-hex
// commit SHA. The clone pod's name is Job-generated (<job>-<suffix>), so the
// pods are LISTed by the clone-for label, not Get by name. Only pods
// controlled by the CURRENT Job are read: after a repo/ref/cred drift the old
// Job is deleted (Background propagation) and its pod lingers while the new
// Job clones, and the old pod's SHA is the OLD URL's clone (R65 review P1-b).
// The scan is order-independent (R65 review P1-a): a succeeded attempt (exit
// 0, a valid SHA) is pinned regardless of any failed sibling pod (a retried
// clone leaves both, and list order must not decide which is read). A
// non-zero exit is a prior attempt the Job retries within BackoffLimit: it is
// skipped unless the Job has terminally failed (the JobFailed condition), in
// which case the read returns an error (the WorkspaceCloneFailed condition
// surfaces the hold). An exit-0 attempt whose message is not a SHA is a
// terminal clone failure (exit 0 completes the Job — no retry will follow).
// An absent pod, or a pod whose clone container has not terminated yet, is
// NOT an error — it returns ("", false, nil) so the caller requeues. No
// exec/kubelet/ReadFile access and no new RBAC are needed (the pod's status
// is already readable by the operator).
func (r *LoopReconciler) readBaseCommitFromTerminationMessage(ctx context.Context, loop *coxv1alpha1.Loop) (string, bool, error) {
	reader := r.apiReader
	if reader == nil {
		// No APIReader wired (e.g. the test constructs a bare LoopReconciler
		// without SetupWithManager). Fall back to the cached client for the
		// pod Get; in a live deployment SetupWithManager always wires the
		// APIReader. (The mutation-check spec asserts the cache path is not
		// silently used when the APIReader is available.)
		reader = r
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.MatchingLabels{cloneForLabel: loop.Name}, client.InNamespace(loop.Namespace)); err != nil {
		return "", false, fmt.Errorf("list clone pods for baseCommit: %w", err)
	}
	job := &batchv1.Job{}
	jobErr := reader.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: cloneJobName(loop.Name)}, job)
	if jobErr != nil && !apierrors.IsNotFound(jobErr) {
		return "", false, fmt.Errorf("read clone Job for baseCommit: %w", jobErr)
	}
	var sha string
	var nonSHAMsg string
	for i := range pods.Items {
		pod := &pods.Items[i]
		// Only read pods of the CURRENT Job (a lingering pod of a deleted Job
		// — repo/ref/cred drift — is the OLD URL's clone and must not be
		// read). When the Job itself is absent (the drift window: the old Job
		// deleted, the new Job not created yet) NO pod may be read: the
		// controller cannot be verified, so ownership cannot be verified and
		// the read-back falls through to the requeue return below.
		if jobErr != nil || !metav1.IsControlledBy(pod, job) {
			continue
		}
		for j := range pod.Status.ContainerStatuses {
			cs := &pod.Status.ContainerStatuses[j]
			if cs.Name != "clone" || cs.State.Terminated == nil {
				// Not the clone container, or still running/waiting: no
				// decision from this attempt (a bounded requeue — it fires
				// only while the clone is still running).
				continue
			}
			if cs.State.Terminated.ExitCode != 0 {
				// A failed attempt with retries still available (or the
				// JobFailed condition not set yet): NOT terminal here — the
				// Job may still succeed, so no decision is made from this
				// attempt and the read-back falls through to the requeue
				// return below.
				continue
			}
			if !isCommitSHA(cs.State.Terminated.Message) {
				nonSHAMsg = cs.State.Terminated.Message
				continue
			}
			sha = strings.TrimSpace(cs.State.Terminated.Message)
		}
	}
	if sha != "" {
		// A succeeded attempt: record it (a valid SHA wins over any failed
		// sibling pod, whatever the list order).
		return sha, true, nil
	}
	if jobErr == nil && r.cloneJobFailed(job) {
		return "", true, fmt.Errorf("the clone Job %s has terminally failed (the git clone did not complete within its retries)", job.Name)
	}
	if nonSHAMsg != "" {
		// An attempt FINISHED (exit 0 — the Job is complete, no retry will
		// follow) but its termination message is not a SHA: the clone failed
		// (e.g. a git error that the set -eu script let through, or a
		// truncated termination log). Terminal until the Job is deleted.
		return "", true, fmt.Errorf("clone container termination message is not a commit SHA: %q", nonSHAMsg)
	}
	return "", false, nil // no clone pod registered yet (Job created, pod not scheduled), or a failed attempt with a retry in progress (not terminal — the Job may still succeed)
}

// isCommitSHA reports whether s is a 40-character lowercase hex string — the
// shape of a git commit SHA. Trailing whitespace (e.g. a trailing newline from
// the termination-log redirect) is tolerated and trimmed.
func isCommitSHA(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// effectivePolicyHash computes the canonical hash of the Loop's effective
// AgentPolicy (C6a): the union of the allows across every AgentPolicy the Loop
// references (spec.policyRefs[]). It returns the hash and whether any policy
// was applied (false when policyRefs is empty — the default-deny minimum). A
// referenced AgentPolicy that does not exist is an error (the operator must not
// silently run an agent with a narrower policy than the Loop declared).

func (r *LoopReconciler) effectivePolicyHash(ctx context.Context, loop *coxv1alpha1.Loop) (string, bool, error) {
	if len(loop.Spec.PolicyRefs) == 0 {
		return "", false, nil
	}
	union, err := r.effectivePolicy(ctx, loop)
	if err != nil {
		return "", false, err
	}
	return policy.EffectiveHash(union), true, nil
}

// recordEffectivePolicyHash records the effective AgentPolicy hash (C6a,
// ADR-0007 Q2) into status.policy.effectiveHash. Returns (changed, error):
// changed is true when the hash was written and differs from the stored value
// (the caller ORs it into its changed flag for the shared Status().Update).
// Extracted from Reconcile so the top-level reconcile stays within the
// gocyclo budget.
func (r *LoopReconciler) recordEffectivePolicyHash(ctx context.Context, loop *coxv1alpha1.Loop) (bool, error) {
	effectiveHash, found, err := r.effectivePolicyHash(ctx, loop)
	if err != nil || !found {
		return false, err
	}
	if loop.Status.Policy == nil {
		loop.Status.Policy = &coxv1alpha1.PolicyStatus{}
	}
	if loop.Status.Policy.EffectiveHash == effectiveHash {
		return false, nil
	}
	loop.Status.Policy.EffectiveHash = effectiveHash
	return true, nil
}

// enforcementStatus (D30, ADR-0007) reports whether the eBPF engine is
// enforcing the Loop's policy, and separates WHAT WAS OBSERVED from WHAT WAS
// ALLOWED (I46). The gate applies to EVERY Loop (no policyRefs = the platform
// minimum, still enforced).
//
// What was observed (always from the Enforcer, never from the flag):
//   - Enforcer reports enforcing -> (true, Enforcing): the flag is irrelevant.
//   - Enforcer reports not-enforcing -> (false, the Enforcer's own reason):
//     e.g. NodeNotEnforcing, with its reason kept in the condition message.
//   - Enforcer is nil (no engine probe) -> (false, EnforcementUnverified):
//     the operator cannot observe the engine; the Loop only runs because
//     --allow-unenforced is set, and the condition says so.
//
// What was allowed: with AllowUnenforced set, a not-enforcing (false) result
// does not hold the sandbox Suspended; it runs, and the condition records the
// observed result (never "NOT enforced" from the flag alone).
func (r *LoopReconciler) enforcementStatus(ctx context.Context, loop *coxv1alpha1.Loop) (enforced bool, reason string) {
	if r.Enforcer == nil {
		if r.AllowUnenforced {
			return false, engine.ReasonEnforcementUnverified // run, but the engine is unverified
		}
		return false, engine.ReasonEngineUnavailable
	}
	return r.Enforcer.Enforcing(ctx, loop)
}

// enforcementDisabledMessage is the NetworkEnforced message for the
// --allow-unenforced-network escape hatch (D38): the Loop runs, but the fence
// was NOT measured (shared by the probe-result and the no-prober paths).
const enforcementDisabledMessage = "--allow-unenforced-network is set: the Loop runs but the CNI does NOT police pod -> host-network egress (dev escape hatch)"

// cniNetworkStatus (D38) reports whether the cluster's CNI polices pod ->
// host-network egress, from the cached probe result (the probe itself runs in
// the leader-elected Runnable — internal/cni; the reconcile only reads the
// cache). With AllowUnenforcedNetwork set it reports "run anyway" (the
// condition records EnforcementDisabled). The holder starts Unknown and
// Unknown holds the sandbox Suspended: the operator is fail-closed from
// startup, not just from the first probe failure. A nil prober is the
// strongest case of "no evidence" and is held Suspended too (F51 P2-3): the
// only way to run without it is AllowUnenforcedNetwork, which records what it
// means instead of pretending the fence was measured.
func (r *LoopReconciler) cniNetworkStatus() (run bool, reason cni.Reason, status metav1.ConditionStatus, message string) {
	// No prober wired is NOT "the gate does not apply": D30/D38 are
	// fail-closed, and a nil seam is the strongest case of "no evidence at
	// all" (F51 P2-3).
	if r.CNIProber == nil {
		if r.AllowUnenforcedNetwork {
			return true, cni.ReasonEnforcementDisabled, metav1.ConditionFalse,
				enforcementDisabledMessage
		}
		return false, cni.ReasonProbeUnavailable, metav1.ConditionFalse, "no CNI prober wired; sandbox held Suspended (fail-closed)"
	}
	// The reconcile loop reads the CURRENT result from the prober (the real
	// implementation's LatestResult returns the holder's cached result; the
	// fake returns its configured result). It NEVER runs the probe (design
	// point 3a).
	res := r.CNIProber.LatestResult()
	// The escape hatch is AllowUnenforcedNetwork (separate from AllowUnenforced
	// — the two flags are independent). When set, the Loop runs with the
	// condition recording EnforcementDisabled, regardless of the result.
	if r.AllowUnenforcedNetwork && res.Reason != cni.ReasonCNIEnforced {
		return true, cni.ReasonEnforcementDisabled, metav1.ConditionFalse,
			enforcementDisabledMessage
	}
	if !res.HoldsSuspended() {
		// CNIEnforced (True) or EnforcementDisabled (escape hatch set).
		if res.Reason == cni.ReasonCNIEnforced {
			return true, res.Reason, metav1.ConditionTrue, res.Describe()
		}
		return true, cni.ReasonEnforcementDisabled, metav1.ConditionFalse,
			enforcementDisabledMessage
	}
	switch res.Reason {
	case cni.ReasonUnknown:
		return false, cni.ReasonUnknown, metav1.ConditionUnknown, "no CNI probe result yet; sandbox held Suspended (fail-closed)"
	case cni.ReasonProbeUnavailable:
		return false, cni.ReasonProbeUnavailable, metav1.ConditionFalse, "the CNI probe could not run; sandbox held Suspended (fail-closed): " + res.Detail
	default: // CNIUnenforced
		return false, cni.ReasonCNIUnenforced, metav1.ConditionFalse, "the CNI does not police pod -> host-network egress; sandbox held Suspended. " + res.Describe()
	}
}

// networkEnforcedChanged reports whether the NetworkEnforced condition the
// given status/reason/message would produce differs from the one the Loop
// currently carries (D38 design point 3: an Event is emitted on each
// CHANGE — not on every reconcile).
//
// The reason is normalised first because the STORED condition holds a
// normalised value while the caller holds a raw one: comparing them directly
// would report "changed" forever for any reason setCondition had to substitute
// (F89b), and the Event would fire on every reconcile.
func (r *LoopReconciler) networkEnforcedChanged(loop *coxv1alpha1.Loop, status metav1.ConditionStatus, reason, message string) bool {
	reason = normalizeReason(reason)
	for i := range loop.Status.Conditions {
		c := loop.Status.Conditions[i]
		if c.Type != cni.NetworkEnforcedCondition {
			continue
		}
		return c.Status != status || c.Reason != reason || c.Message != message
	}
	return true // the condition is not present yet
}

// emitNetworkEnforcedEvent emits the Kubernetes Event on a NetworkEnforced
// condition change (D38 design point 3). Best-effort: a failed Event never
// blocks the reconcile. A nil Recorder (most envtests) skips it.
func (r *LoopReconciler) emitNetworkEnforcedEvent(loop *coxv1alpha1.Loop, status metav1.ConditionStatus, reason, message string) {
	if r.Recorder == nil {
		return
	}
	// Normalise for the same reason the comparator does: the Event text must
	// name the reason the condition stores, or `cox describe` and the Event
	// disagree about the same transition (F89b).
	reason = normalizeReason(reason)
	var typ string
	if status == metav1.ConditionTrue {
		typ = corev1.EventTypeNormal
	} else {
		typ = corev1.EventTypeWarning
	}
	r.Recorder.Eventf(loop, typ, "NetworkEnforced", "NetworkEnforced=%s reason=%s: %s", status, reason, message)
}

// PolicyEnforcedCondition is the non-phase condition type recording whether the
// eBPF engine is enforcing the Loop's policy (D30).
const PolicyEnforcedCondition = "PolicyEnforced"

// PolicyEnforcementUnavailableEventReason is the Warning Event reason for a
// missing enforcement engine (F92): the KubeArmorPolicy CRD is not installed (or
// the engine read failed), so the sandbox is held Suspended by the D30 gate. The
// event is emitted on the PolicyEnforced transition, so a Loop that stays held
// does not re-announce on every reconcile.
const PolicyEnforcementUnavailableEventReason = "PolicyEnforcementUnavailable"

// f92HeldRequeue reports whether the F92 re-check window applies: the write
// path hit a MISSING KubeArmorPolicy CRD (kaptCRDMissing) and the Loop is not
// terminal. A terminal Loop (Succeeded/Failed) is never held by the engine gate
// — nothing runs without enforcement — so a Loop that finished on a cluster
// whose CRD later goes missing must not reconcile every minute for the life of
// the cluster (the rule #299's round 2 established for the memory window; the
// isTerminalPhase guard in ensureMemoryPVC is the precedent). The guard lives
// here rather than at the call site so Reconcile gains no branch (it is at its
// gocyclo budget).
func f92HeldRequeue(kaptCRDMissing bool, phase coxv1alpha1.LoopPhase) bool {
	return kaptCRDMissing && !isTerminalPhase(phase)
}

// kaptCRDMissingRequeue is how long a Loop held because the KubeArmorPolicy CRD
// is missing waits before the operator re-checks (F92 P2-2). The Loop owns
// nothing that changes when KubeArmor is installed, so without this it could
// stay held until an unrelated event; one minute re-checks quickly without a
// reconcile hot loop. Three shapes do not take this window as the result: a
// Loop still in the clone-pending stage (the 5s work requeue fires first, and
// it is the one the kind run shows), a terminal Loop (f92HeldRequeue excludes
// it), and a Loop whose budget or memory window is sooner — the earliest of the
// three wins (pi3 prereview-308 findings 2 and 5). It does not
// by itself make the hold clear: that needs the CRD AND a node carrying the
// BPF-LSM label (installing only the CRD still reports NodeNotEnforcing), or
// --allow-unenforced.
const kaptCRDMissingRequeue = time.Minute

// workRequeue is the "come back soon" window: how long the operator waits before
// re-running work a pass could not finish. It is the trailing requeue decision's
// pending-work window (a Loop whose base-commit read or claim has not landed
// yet) and the restore-decision / checkpoint-GC / async-delete / finalizer
// retries in loop_checkpoint.go — one constant while the two cadences agree
// (pi3 early-347 N: it was five bare `5 * time.Second` literals; if either
// cadence is ever retuned this has to split).
const workRequeue = 5 * time.Second

// PolicyTranslationLossyCondition is the Loop condition that reports a port the
// KubeArmor translation drops and that no other layer carries (I41). KubeArmor
// matches egress by hostname + protocol name, so a host:PORT allow becomes
// "host" + "tcp" (any port); something else must pin the port. True + reason
// KubeArmorDroppedPorts lists the allows nothing pins; False + reason
// NoPortLoss when every host:PORT allow is carried by another layer. See
// translationLossAllows for the carriers and the two causes.
const PolicyTranslationLossyCondition = "PolicyTranslationLossy"

// egressProxyCarriesPorts reports whether the egress proxy enforces the agent's
// host:PORT network allows at CONNECT time: its pod exists, is owned by the
// Loop, and is Ready — the same owned+Ready shape the I42b gate holds the
// sandbox Suspended on (loop_controller.go's sandboxSuspendedByGate).
//
// A Loop with no network allows has no port to carry, so it reports true. A
// read error reports false, and a foreign pod is not a carrier: this answer only
// decides what the condition REPORTS, so it must never fail closed onto a
// gate — an over-reported loss is a warning, a silently dropped one is not.
func (r *LoopReconciler) egressProxyCarriesPorts(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	if !r.egressProxyGateApplies(ctx, loop) {
		return true
	}
	egPod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: egressProxyPodName(loop.Name)}, egPod); err != nil {
		return false
	}
	return metav1.IsControlledBy(egPod, loop) && isPodReady(egPod)
}

// modelEndpointLossyPorts returns the model endpoint as a dropped-port allow
// when its port is one nothing pins. ADR-0007 keeps PolicyTranslationLossy for
// the model proxy's egress: the model endpoint is translated to a KubeArmor
// hostname allow (any port). The model proxy's NetworkPolicy carries the port
// when modelPeer can express the endpoint as an egress rule (an IP literal or an
// in-cluster Service host); for anything else it returns no rule at all, so
// nothing carries the port and the loss is reported.
func (r *LoopReconciler) modelEndpointLossyPorts(loop *coxv1alpha1.Loop) []string {
	ep := loop.Spec.Agent.ModelEndpoint
	if ep == "" || modelEndpointPort(ep) == 0 {
		return nil // no endpoint, or a host-only endpoint: no port to lose
	}
	if modelPeer(ep, r.serviceNamespaceFromHost) != nil {
		return nil // the model proxy's NetworkPolicy pins host AND port
	}
	return []string{ep}
}

// translationLoss is what PolicyTranslationLossy reports: the allows whose port
// the KubeArmor translation drops and that no layer carries, split by WHY — the
// two causes need different operator responses, so the condition's message names
// which one it is (F4 of the #325 review).
type translationLoss struct {
	// ProxyPending lists network allows nothing carries because the egress proxy
	// pod is not owned by the Loop and Ready yet. TRANSIENT: it clears on the pass
	// that observes the Ready pod.
	ProxyPending []string
	// EndpointUnpinned lists model endpoints no NetworkPolicy rule can express, so
	// the model proxy's KubeArmor allow stays hostname-only. A config shape: it
	// does not clear until spec.agent.modelEndpoint changes.
	EndpointUnpinned []string
}

// empty reports whether nothing is lossy.
func (l translationLoss) empty() bool {
	return len(l.ProxyPending) == 0 && len(l.EndpointUnpinned) == 0
}

// translationLossAllows reports the lossy allows, by cause (I41, ADR-0007). Two
// layers can carry a port:
//
//   - the egress proxy pins each agent network allow's host AND port at CONNECT
//     time, so once its pod is owned by the Loop and Ready the agent's allows are
//     not lossy (TDD-PLAN-PHASE1 §I41, as amended by F64: the trigger is the Ready
//     pod, not "allows present"). Until then the I42b gate holds the sandbox
//     Suspended and nothing carries the port, so the allows ARE reported: the
//     condition states what is true on this pass and clears on the pass that
//     observes the Ready proxy (I43: it is re-set, not left as its creation
//     value).
//   - the model proxy's NetworkPolicy pins the model endpoint's port where
//     modelPeer can express it (see modelEndpointLossyPorts).
//
// Each list is sorted and de-duplicated so the condition message is stable (a
// churning message would rewrite the condition every pass).
func (r *LoopReconciler) translationLossAllows(ctx context.Context, loop *coxv1alpha1.Loop, effective policy.EffectivePolicy) translationLoss {
	var loss translationLoss
	if !r.egressProxyCarriesPorts(ctx, loop) {
		loss.ProxyPending = sortedUnique(engine.NetworkLossy(effective.Network))
	}
	loss.EndpointUnpinned = sortedUnique(r.modelEndpointLossyPorts(loop))
	return loss
}

// sortedUnique sorts and de-duplicates in place, returning nil for an empty list
// (so an empty cause is always the nil zero value).
func sortedUnique(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	slices.Sort(in)
	return slices.Compact(in)
}

// setPolicyTranslationLossy records the I41 condition: True naming the cause and
// the allows nothing pins the port for, False when every host:PORT allow's port
// is carried by another layer. Both writes come from here so the two call sites
// (the live path and the deleting path) cannot drift.
func setPolicyTranslationLossy(loop *coxv1alpha1.Loop, loss translationLoss) {
	if loss.empty() {
		setCondition(loop, PolicyTranslationLossyCondition, metav1.ConditionFalse,
			"NoPortLoss", "every host:PORT allow's port is carried by the egress proxy or the model proxy's NetworkPolicy; the KubeArmor translation matches the host")
		return
	}
	var causes []string
	if len(loss.ProxyPending) > 0 {
		causes = append(causes, "nothing carries the port yet (the egress proxy pod is not owned by the Loop and Ready), so these allows are enforced by hostname only: "+strings.Join(loss.ProxyPending, ", "))
	}
	if len(loss.EndpointUnpinned) > 0 {
		causes = append(causes, "the model proxy's NetworkPolicy cannot express this endpoint (no rule pins its port), so the KubeArmor allow is hostname-only: "+strings.Join(loss.EndpointUnpinned, ", "))
	}
	setCondition(loop, PolicyTranslationLossyCondition, metav1.ConditionTrue,
		"KubeArmorDroppedPorts", strings.Join(causes, "; "))
}

// effectivePolicy resolves the Loop's effective policy: the union of the
// referenced AgentPolicies, or the platform minimum (empty EffectivePolicy) when
// there are no policyRefs (D30: the platform minimum is still translated,
// emitted, and enforced — the gate applies to EVERY Loop). It errors if a
// referenced AgentPolicy is missing (the operator must not silently run an
// agent narrower than declared).
func (r *LoopReconciler) effectivePolicy(ctx context.Context, loop *coxv1alpha1.Loop) (policy.EffectivePolicy, error) {
	union := policy.EffectivePolicy{}
	res, err := r.resolvePolicyRefs(ctx, loop)
	if err != nil {
		return policy.EffectivePolicy{}, err
	}
	for i := range res.specs {
		pol := &res.specs[i]
		union.Exec = append(union.Exec, pol.Exec...)
		union.Network = append(union.Network, pol.Network...)
		union.Files = append(union.Files, pol.Files...)
		union.Tools = append(union.Tools, pol.Tools...)
	}
	// P6b/D108: learn mode only when every referenced policy is auditOnly.
	flags := make([]bool, len(res.specs))
	for i := range res.specs {
		flags[i] = res.specs[i].AuditOnly
	}
	names := loop.Spec.PolicyRefs
	if len(names) > len(flags) {
		names = names[:len(flags)]
	}
	union.AuditOnly, union.AuditOnlyIgnored = policy.CombineAuditOnly(names, flags)
	union.Tools = dedupToolsBySpec(union.Tools)
	return union, nil
}

// resolvePolicyRefs resolves the Loop's spec.policyRefs[] to the policy specs
// they select (P6a, ADR-0007 Q2, D81(b)): an entry names a namespaced
// AgentPolicy in the Loop's namespace, or — when no namespaced AgentPolicy
// carries the name — a cluster-scoped ClusterAgentPolicy. This single resolver
// feeds every effective-policy read (the effectivePolicy union that
// validateAgentPolicies + KaptSpecHash + the egress/tool proxy policy hashes
// consume), so a ClusterAgentPolicy allow is enforced exactly like a
// namespaced one.
//
// Name-collision rule (D98, namespaced wins): an entry that names BOTH a
// namespaced AgentPolicy and a ClusterAgentPolicy resolves to the NAMESPACED
// one (the Loop author's explicit choice); the collision is surfaced, not
// rejected (a shared-name org policy must not break Loops). The caller
// (agentPoliciesValid, the policy-validity gate that runs every pass BEFORE
// any sandbox write) emits the transition-gated PolicyNameCollision Warning
// Event from the returned set, so the event fires once per transition, not
// per pass (a Loop that stays collided re-reconciles on the requeue cadence).
//
// A name that matches NEITHER scope is a NotFound error — the caller maps it
// to the existing unknown-policy gate (PolicyValid=False PolicyNotFound), so
// the fail-closed behaviour is unchanged.
type policyRefsResolution struct {
	specs []coxv1alpha1.AgentPolicySpec
	// kinds names the RESOLVED kind of each ref, parallel to specs ("AgentPolicy"
	// or "ClusterAgentPolicy"): the validation + secret-source messages must
	// name the scope that actually resolved (a cluster-only ref is not an
	// AgentPolicy).
	kinds      []string
	collisions []string // policyRefs names that name BOTH a namespaced and a cluster policy
}

func (r *LoopReconciler) resolvePolicyRefs(ctx context.Context, loop *coxv1alpha1.Loop) (policyRefsResolution, error) {
	res := policyRefsResolution{specs: make([]coxv1alpha1.AgentPolicySpec, 0, len(loop.Spec.PolicyRefs))}
	for _, name := range loop.Spec.PolicyRefs {
		var ap coxv1alpha1.AgentPolicy
		nsErr := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: name}, &ap)
		var cap coxv1alpha1.ClusterAgentPolicy
		clusterErr := r.Get(ctx, client.ObjectKey{Name: name}, &cap)
		switch {
		case nsErr == nil && apierrors.IsNotFound(clusterErr):
			res.specs = append(res.specs, ap.Spec) // namespaced only
			res.kinds = append(res.kinds, "AgentPolicy")
		case apierrors.IsNotFound(nsErr) && clusterErr == nil:
			res.specs = append(res.specs, cap.Spec) // cluster only (the fallback)
			res.kinds = append(res.kinds, "ClusterAgentPolicy")
		case nsErr == nil && clusterErr == nil:
			// D98: BOTH scopes name it — the namespaced one wins (the author's
			// explicit choice); the collision is surfaced by the caller
			// (transition-gated PolicyNameCollision Warning Event), not
			// rejected (a shared-name org policy must not break Loops).
			res.specs = append(res.specs, ap.Spec)
			res.kinds = append(res.kinds, "AgentPolicy")
			res.collisions = append(res.collisions, name)
		case apierrors.IsNotFound(nsErr) && apierrors.IsNotFound(clusterErr):
			// Neither scope names it: the caller maps to PolicyNotFound.
			return policyRefsResolution{}, fmt.Errorf("resolve AgentPolicy %s/%s: %w", loop.Namespace, name, nsErr)
		default:
			// A non-NotFound error on either read: transient — fail closed.
			if nsErr != nil {
				return policyRefsResolution{}, fmt.Errorf("resolve AgentPolicy %s/%s: %w", loop.Namespace, name, nsErr)
			}
			return policyRefsResolution{}, fmt.Errorf("resolve ClusterAgentPolicy %s: %w", name, clusterErr)
		}
	}
	return res, nil
}

// emitPolicyNameCollision (P6a, D98) emits ONE Warning Event per
// transition of the collision set (not per pass): the sorted current set is
// recorded in the coxswain.io/policy-collisions annotation (the durable
// per-Loop surface; the operator already writes annotations on the Loop for
// the I52 resume + deliver-keep patterns) and the Event fires only when the
// set changes. When the set becomes empty the annotation is removed and no
// Event fires (the collision is gone; PolicyValid stays True).
func (r *LoopReconciler) emitPolicyNameCollision(ctx context.Context, loop *coxv1alpha1.Loop, collisions []string) {
	slices.Sort(collisions)
	key := "coxswain.io/policy-collisions"
	var prev string
	if loop.Annotations != nil {
		prev = loop.Annotations[key]
	}
	cur := strings.Join(collisions, ",")
	if prev == cur {
		return // unchanged: no Event, no write
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(loop, corev1.EventTypeWarning, "PolicyNameCollision",
			"policyRefs %v name both a namespaced AgentPolicy and a ClusterAgentPolicy; the namespaced one wins (D98) — drop one of the colliding names if the collision is unexpected", collisions)
	}
	if loop.Annotations == nil {
		loop.Annotations = map[string]string{}
	}
	if cur == "" {
		delete(loop.Annotations, key)
	} else {
		loop.Annotations[key] = cur
	}
	if err := r.updateLoopAnnotations(ctx, loop); err != nil {
		logf.FromContext(ctx).Error(err, "persist the policy-collisions annotation",
			"loop", loop.Name, "namespace", loop.Namespace)
	}
}

// updateLoopAnnotations persists the coxswain.io/policy-collisions annotation
// via a re-fetch + MERGE patch (the D85 removeApprovalAnnotations pattern):
// the patch sets or removes ONLY the collision key, so a concurrent writer
// (e.g. the D85 approve/reject annotation) lands between this pass's read and
// write and is NOT clobbered — the old full-map Update replaced the whole
// annotation map with the copy read at the top of Reconcile, dropping
// concurrent annotations. A patch failure is logged by the caller and the
// reconcile does not fail on it: the transition gate re-fires only when the
// collision set changes, so a lost write degrades to a later Event, never a
// missed one. The patched value is copied back onto the in-memory loop so the
// rest of the pass sees it.
func (r *LoopReconciler) updateLoopAnnotations(ctx context.Context, loop *coxv1alpha1.Loop) error {
	const key = "coxswain.io/policy-collisions"
	fresh := &coxv1alpha1.Loop{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(loop), fresh); err != nil {
		return client.IgnoreNotFound(err)
	}
	updated := fresh.DeepCopy()
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	if cur, ok := loop.Annotations[key]; ok {
		updated.Annotations[key] = cur
	} else {
		delete(updated.Annotations, key)
	}
	if err := r.Patch(ctx, updated, client.MergeFrom(fresh)); err != nil {
		return err
	}
	// The patch bumped the Loop's resourceVersion; copy the patched
	// annotation back onto the in-memory loop so the rest of this pass (and
	// the transition gate's read of the durable surface) sees the written
	// value.
	if loop.Annotations == nil {
		loop.Annotations = make(map[string]string)
	}
	if v, ok := updated.Annotations[key]; ok {
		loop.Annotations[key] = v
	} else {
		delete(loop.Annotations, key)
	}
	return nil
}

// dedupToolsBySpec removes duplicate ToolSpecs from the union by full struct
// equality (name + upstream + credentialSecretRef). Tools are a SET — a
// duplicate across policies is deduped (D41, ADR-0008; the union semantics
// mirror the other allows). This is the union-side dedup; the conflictingTool
// + dedupTools pair (D41a) handles name-level conflict detection and first-
// occurrence-wins dedup for the tool proxy plumbing. Both are needed: the
// union dedup (this) ensures the KubeArmor enforcer sees each tool exactly
// once (one policy per tool); the conflictingTool check (D41a) ensures a
// name collision with differing specs is rejected before the union is built.
func dedupToolsBySpec(tools []coxv1alpha1.ToolSpec) []coxv1alpha1.ToolSpec {
	seen := make(map[string]struct{}, len(tools))
	out := make([]coxv1alpha1.ToolSpec, 0, len(tools))
	for _, t := range tools {
		key := t.Name + "\x00" + t.Upstream + "\x00" + t.CredentialSecretRef.Name + "\x00" + t.CredentialSecretRef.Key
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, t)
	}
	return out
}

// ensureSandbox creates the Loop's Sandbox if it does not already exist, and
// logs it. It is idempotent: an existing sandbox is left functionally
// untouched except that we re-assert ownership and the container spec.
//
// I2: the controller owner ref is set *inside* the mutate func, after
// CreateOrUpdate's Get has populated `desired` with the server copy. Setting
// it beforehand (on the empty desired) is dropped by the Get for an existing
// sandbox, which orphans it (no GC, no Owns mapping). For a sandbox owned by
// a *different* controller, SetControllerReference returns AlreadyOwnedError,
// so we never silently take it over.
// runnerRuns reports whether the sandbox's agent container runs the operator's
// runner (rather than the 'sleep infinity' stand-in). The predicate is shared by
// agentPodSpec (which builds the command) and surfaceRunnerAvailable (which
// reports it on the Loop), so the condition cannot drift from what the pod
// actually runs (F56).
func runnerRuns(r *LoopReconciler, loop *coxv1alpha1.Loop) bool {
	if h := loop.Spec.Agent.Harness; h != "" {
		// D147: an agent adapter runs only in an image the operator pins.
		return r.AgentHarnesses[h] != ""
	}
	return r.RunnerImage != "" && (loop.Spec.Agent.Image == "" || loop.Spec.Agent.Image == r.RunnerImage)
}

// harnessImage is the image the operator pins for the Loop's harness, or ""
// when the Loop names no harness or one the operator does not list.
func harnessImage(r *LoopReconciler, loop *coxv1alpha1.Loop) string {
	if h := loop.Spec.Agent.Harness; h != "" {
		return r.AgentHarnesses[h]
	}
	return ""
}

// HarnessUnknownEventReason is the Warning Event reason for a Loop held
// because spec.agent.harness names no harness the operator lists (D147).
const HarnessUnknownEventReason = "UnknownHarness"

// harnessNames lists the operator's harness names, sorted, for messages.
func harnessNames(m map[string]string) string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	slices.Sort(names)
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// harnessUnknown (D147) holds a Loop whose spec.agent.harness the operator
// does not list: no sandbox (it would otherwise run the 'sleep infinity'
// stand-in and look Running), RunnerAvailable=False/UnknownHarness, and one
// Warning Event on the transition (R26 I90: a fallback surfaces before it
// degrades — here there is no fallback, the Loop waits). It returns true
// while held; the caller requeues, so an operator restarted with the harness
// listed releases the Loop.
func (r *LoopReconciler) harnessUnknown(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	h := loop.Spec.Agent.Harness
	if h == "" || r.AgentHarnesses[h] != "" {
		return false
	}
	was := conditionFalse(loop, coxv1alpha1.RunnerAvailableCondition, HarnessUnknownEventReason)
	msg := fmt.Sprintf("spec.agent.harness %q is not one of the operator's harnesses (%s): the Loop is held with no sandbox; "+
		"list it with --agent-harness %s=<image>, or recreate the Loop with a listed harness", h, harnessNames(r.AgentHarnesses), h)
	setCondition(loop, coxv1alpha1.RunnerAvailableCondition, metav1.ConditionFalse, HarnessUnknownEventReason, msg)
	if err := r.Status().Update(ctx, loop); err != nil {
		return true // still held; the requeue retries the write
	}
	if !was && r.Recorder != nil {
		r.Recorder.Eventf(loop, corev1.EventTypeWarning, HarnessUnknownEventReason, "%s", msg)
	}
	return true
}

// verifyScratchLimitEventReason is the Warning Event reason for a Loop held
// by the ADR-0013 verify-scratch bound (spec.verify.tmpSizeLimit above the
// check containers' ephemeral-storage limit).
const verifyScratchLimitEventReason = "VerifyScratchLimit"

// verifyScratchLimitHeld (ADR-0013, T-20) holds a Loop whose
// spec.verify.tmpSizeLimit exceeds the check container's ephemeral-storage
// LIMIT. The default ephemeral pair follows tmpSizeLimit (request = limit =
// S), so the only case that can exceed is a user-set
// spec.verify.resources.limits.ephemeral-storage lower than the scratch: a
// sizeLimit above the pod's ephemeral ceiling is meaningless — the pod limit
// fires first, and the kubelet evicts the pod (classified as a verify infra
// failure) long before the emptyDir bound. The hold follows the C6a/D34/D147
// pattern: VerifyScratchValid=False + one Warning Event on the transition
// naming both values and the fix, then a requeue; no sandbox, no verify Job
// until the spec is corrected. Both sides compare as byte counts (the LHS is
// the restricted ^[0-9]+(Mi|Gi|T)?$ pattern — admission already rejected the
// malformed — the RHS a full resource.Quantity). A clean pass resets the
// condition to True (the R15 round 3 rule: a fixed spec must not keep an
// old False forever).
func (r *LoopReconciler) verifyScratchLimitHeld(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	scratch := loop.Spec.Verify.TmpSizeLimit
	if scratch == "" {
		// No user-set scratch: the default pair follows S, so no exceedance
		// is possible — but a previously-held Loop (the field is immutable, so
		// the fix is a raise of the limit, not a change of this field) must
		// clear its stale False.
		return false
	}
	res := loop.Spec.Verify.Resources
	if res == nil || len(res.Limits) == 0 {
		r.clearVerifyScratchValid(loop)
		return false
	}
	limit, ok := res.Limits[corev1.ResourceEphemeralStorage]
	if !ok {
		r.clearVerifyScratchValid(loop)
		return false
	}
	if newLimit(scratch).Cmp(limit) <= 0 {
		r.clearVerifyScratchValid(loop)
		return false
	}
	was := conditionFalse(loop, coxv1alpha1.VerifyScratchValidCondition, verifyScratchLimitEventReason)
	msg := fmt.Sprintf("spec.verify.tmpSizeLimit %s exceeds the check containers' ephemeral-storage limit %s (spec.verify.resources.limits.ephemeral-storage): the pod limit fires before the scratch sizeLimit, so the scratch can never use the space the field asks for — the Loop is held with no sandbox and no verify Job; lower the scratch to at most %s, or raise limits.ephemeral-storage", scratch, limit.String(), limit.String())
	setCondition(loop, coxv1alpha1.VerifyScratchValidCondition, metav1.ConditionFalse, verifyScratchLimitEventReason, msg)
	if err := r.Status().Update(ctx, loop); err != nil {
		return true // still held; the requeue retries the write
	}
	if !was && r.Recorder != nil {
		r.Recorder.Eventf(loop, corev1.EventTypeWarning, verifyScratchLimitEventReason, "%s", msg)
	}
	return true
}

// clearVerifyScratchValid (ADR-0013, T-20) resets a previously-held
// VerifyScratchValid=False to True on a clean pass (no tmpSizeLimit, no
// resources, no ephemeral limit, or the scratch within the limit) — the R15
// round 3 rule the PolicyValid clean pass sets (a fixed spec must not keep an
// old False forever). setCondition no-ops when nothing changed, so the
// per-reconcile call is cheap.
func (r *LoopReconciler) clearVerifyScratchValid(loop *coxv1alpha1.Loop) {
	if !conditionFalse(loop, coxv1alpha1.VerifyScratchValidCondition, verifyScratchLimitEventReason) {
		return
	}
	setCondition(loop, coxv1alpha1.VerifyScratchValidCondition, metav1.ConditionTrue, "ScratchWithinLimit", "spec.verify.tmpSizeLimit fits inside the check containers' ephemeral-storage limit")
}

// RunnerUnavailableEventReason is the Warning Event reason for a sandbox that
// will run the 'sleep infinity' stand-in because the operator has no runner
// image (F56). Emitted on the RunnerAvailable transition only.
const RunnerUnavailableEventReason = "RunnerUnavailable"

// surfaceRunnerAvailable (F56) records RunnerAvailable on the Loop and emits ONE
// Warning Event on the transition into the degraded shape. R26 I90: a fallback
// must surface its failure before it degrades — without this, a Loop whose
// sandbox runs `sh -c sleep infinity` because --runner-image was never set looks
// Running and never advances, with nothing on the object saying why.
//
// It does not change the fallback: 'sleep infinity' stays the documented
// debugging opt-out for a pinned non-runner spec.agent.image (which is NOT a
// degradation, hence AgentImagePinned). A terminal Loop is left untouched (its
// sandbox is stopped for the phase itself, and the run is over).
func (r *LoopReconciler) surfaceRunnerAvailable(loop *coxv1alpha1.Loop) {
	if isTerminalPhase(loop.Status.Phase) {
		return
	}
	switch {
	case loop.Spec.Agent.Harness != "" && harnessImage(r, loop) == "":
		// Held by harnessUnknown (validateStep), which owns the condition and
		// its Event; nothing to add here.
		return
	case loop.Spec.Agent.Harness != "":
		setCondition(loop, coxv1alpha1.RunnerAvailableCondition, metav1.ConditionTrue, "HarnessImageSet",
			"the sandbox runs the "+loop.Spec.Agent.Harness+" agent adapter in the operator's image ("+harnessImage(r, loop)+")")
	case runnerRuns(r, loop):
		setCondition(loop, coxv1alpha1.RunnerAvailableCondition, metav1.ConditionTrue, "RunnerImageSet",
			"the sandbox runs the operator's runner image ("+r.RunnerImage+"), so the agent executes the runner")
	case r.RunnerImage == "" && loop.Spec.Agent.Image == "":
		// The degraded shape. Transition-gated: a Loop held here reconciles on
		// every pass and must not re-emit.
		was := conditionFalse(loop, coxv1alpha1.RunnerAvailableCondition, "RunnerImageUnset")
		setCondition(loop, coxv1alpha1.RunnerAvailableCondition, metav1.ConditionFalse, "RunnerImageUnset",
			"no --runner-image is set and spec.agent.image is empty: the sandbox runs the 'sleep infinity' stand-in ("+r.sandboxImage()+") and the Loop cannot advance; set --runner-image, or spec.agent.image for a debugging pod")
		if !was && r.Recorder != nil {
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, RunnerUnavailableEventReason,
				"no --runner-image is set and spec.agent.image is empty: the sandbox runs the 'sleep infinity' stand-in and the Loop cannot advance")
		}
	default:
		setCondition(loop, coxv1alpha1.RunnerAvailableCondition, metav1.ConditionTrue, "AgentImagePinned",
			"spec.agent.image is set to "+loop.Spec.Agent.Image+", so the sandbox runs that image rather than the operator's runner (the 'sleep infinity' stand-in is the documented debugging opt-out)")
	}
}

// conditionFalse reports whether the Loop already carries condType with status
// False and the given reason (F56: the transition gate for the degraded-runner
// Event; conditionTruePresent is the True-shaped sibling).
func conditionFalse(loop *coxv1alpha1.Loop, condType, reason string) bool {
	for i := range loop.Status.Conditions {
		if loop.Status.Conditions[i].Type == condType {
			return loop.Status.Conditions[i].Status == metav1.ConditionFalse &&
				loop.Status.Conditions[i].Reason == reason
		}
	}
	return false
}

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
	// Not operator-reserved like COX_*: a Loop-provided GOCACHE/GOMODCACHE
	// (spec.agent.env) is appended after this and wins, the same last-wins
	// semantics GOTMPDIR has.
	agentEnv = append(agentEnv,
		corev1.EnvVar{Name: "GOCACHE", Value: "/tmp/go-build"},
		corev1.EnvVar{Name: "GOMODCACHE", Value: "/tmp/go-mod"},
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
	return []corev1.Container{agentContainer}, initContainers, volumes
}

// ensureSandbox creates or updates the Loop's Sandbox. pauseBlocked (P2f
// item F) is the refuse-while-delivering flag: when true, the sandbox is
// kept Running even though spec.suspend=true (a Succeeded Loop's deliver Job
// is in flight — suspending would strand a half-pushed PR, so the operator
// refuses the pause and lets delivery complete).
// applyBPFNodeAffinity sets the sandbox pod's required node affinity (A1, D52).
// F93b: it assigns UNCONDITIONALLY, nil included — a reconciler pass with no
// enforcer affinity (allow-unenforced) CLEARS the stale affinity, so a flag
// flip does not strand the sandbox on the old affinity (the F93 defect: the
// old set-only form kept a stale affinity across every pass).
func applyBPFNodeAffinity(e engine.Enforcer, spec *corev1.PodSpec) {
	spec.Affinity = e.BPFNodeAffinity()
}

// applyLoopPlacement pins the pod spec to the Loop node pool (C2 + D101) from
// the CURRENT flags on EVERY call — including clearing the fields to nil when
// the flags are empty (the F93b contract, the same set-and-clear rule as
// applyBPFNodeAffinity: a stale placement from a previous flag state must not
// survive a flag change). The sandbox template is mutated in place
// (ensureSandbox's mutate runs this every pass); the proxy pods and Jobs are
// built with it (their spec hashes cover the placement, so a flag change
// recreates the proxy pods and re-places new Jobs only). It ASSIGNS the flag
// tolerations wholesale — never appending: appending would keep stale flag
// tolerations from a previous flag state and duplicate entries on every
// reconcile pass.
func (r *LoopReconciler) applyLoopPlacement(spec *corev1.PodSpec) {
	spec.NodeSelector = r.LoopNodeSelector
	spec.Tolerations = r.LoopTolerations
}

// ensureSandbox makes the Sandbox match the Loop's current phase, pause state
// and memory state. It returns the memory degradation's re-announce delay (0
// when there is nothing to schedule): the MemoryPVCUnbound Event repeats only on
// a reconcile, so the caller must set a timer for it (R39 I144). The Loop-object
// writes the memory marker used to make are gone: the shared quiet-window helper
// patches the marker itself and refreshes the caller's resourceVersion, so there
// is no "Loop changed" flag to report.
func (r *LoopReconciler) ensureSandbox(ctx context.Context, loop *coxv1alpha1.Loop, pauseBlocked bool) (time.Duration, error) {
	// Pull the logger from the context (the controller-runtime idiom) so the
	// function doesn't take both a context and a logger (logcheck).
	log := logf.FromContext(ctx)
	desired := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sandboxName(loop.Name),
			Namespace: loop.Namespace,
		},
	}
	// S4: stamp the desired phase so a genuine phase advance (annotation !=
	// status.desiredPhase) triggers a delete+requeue below. A no-change
	// re-reconcile leaves the Sandbox untouched.
	desired.Annotations = map[string]string{
		sandboxDesiredPhaseAnnotation: string(loop.Status.DesiredPhase),
	}

	// S4 conditional recycle: if the live Sandbox exists and its annotation
	// is SET and differs from status.desiredPhase (a genuine phase advance),
	// delete it. The next reconcile creates a fresh Sandbox whose phase-init
	// re-writes the new phase. A no-change re-reconcile leaves the Sandbox
	// untouched (the annotation matches). An EMPTY annotation (a fresh sandbox
	// or a spec that doesn't manage the annotation) is NOT a mismatch — the
	// CreateOrUpdate below sets it for the first time.
	existingSb := &sandboxv1beta1.Sandbox{}
	if gerr := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, existingSb); gerr == nil {
		staleAnnotation := existingSb.Annotations[sandboxDesiredPhaseAnnotation]
		if staleAnnotation != "" && staleAnnotation != string(loop.Status.DesiredPhase) {
			log.Info("sandbox desired-phase annotation differs; deleting for phase advance",
				"sandbox", sandboxName(loop.Name),
				"stale", staleAnnotation,
				"desired", string(loop.Status.DesiredPhase))
			if derr := r.Delete(ctx, existingSb); derr != nil && !apierrors.IsNotFound(derr) {
				return 0, fmt.Errorf("delete sandbox for phase advance: %w", derr)
			}
			return 0, nil // Sandbox deleted; the next reconcile creates it fresh
		}
		// F6 (the I65 P1-B pattern mirrored): status.agent.infraSandboxUID
		// keys the count on the Sandbox the failure was read from, so a re-read
		// of the SAME failing Sandbox never double-counts.
		//
		// F48b (kind finding): this block used to RESET the count whenever the
		// live Sandbox's UID differed from infraSandboxUID — which is exactly
		// what the operator's own retry does (applySandboxFailure deletes the
		// Sandbox; the next reconcile recreates it). The bound therefore never
		// tripped: the kind run re-emitted "attempt 1 of 3" on every recreate
		// (.samples/f48b/08-operator-log-f48b.log), so a pod whose volume could
		// not be mounted would have retried forever. The count now belongs to
		// the FAILURE EPISODE, not to one Sandbox, and is cleared where the
		// episode ends: (1) a valid phase claim the operator accepts
		// (advancePhaseFromClaim, the same recovery signal that clears
		// AgentFailed); (2) a run change — applySandboxFailure compares
		// sandboxRunKey (iteration + desiredPhase) and restarts the count, which
		// covers the claim-free transitions that MOVE one of those two fields
		// (the verify iterate/re-plan, an approval advance) without a
		// per-transition hook (a claim-free transition that moves neither needs
		// its own clear — see sandboxRunKey); (3) a workspace rebuild — the two
		// restore completions and the A2 empty fallback (F48h) in
		// loop_restore.go, none of which moves the run key. A user who deletes
		// the Sandbox mid-episode keeps the count (the failure has not
		// recovered), and so does the operator's own retry delete — the retry is
		// inside the run.
	} else if !apierrors.IsNotFound(gerr) {
		// A failed read (not NotFound): fail closed (I49 — a failed read is
		// never a success); the reconcile retries.
		return 0, fmt.Errorf("read sandbox for the F6 reset check: %w", gerr)
	}

	// P5a (D66): the memory PVC decision (bound vs unbound) is computed BEFORE
	// the CreateOrUpdate (the mutate func may run twice and must not emit the
	// Event or write the marker twice). The quiet-window Event (R26 I90: a
	// fallback must surface its failure, visible not silent) runs here, once per
	// reconcile, OUTSIDE the mutate func.
	//
	// R39 I144: the surface is no longer one-shot. It goes through the shared
	// quiet-window marker (loop_quiet_marker.go), so a PVC that stays unbound
	// keeps re-announcing once per memoryPVCUnboundQuiet instead of going silent
	// when its Event expires at --event-ttl. Nothing to do when the PVC becomes
	// Bound: the surface simply stops being called, and a later unbound window
	// announces again once the window has passed.
	memoryRequeue := time.Duration(0)
	memoryBound, memErr := r.memoryPVCBound(ctx, loop)
	if memErr != nil {
		return 0, memErr
	}
	if !memoryBound && memoryPVCName(loop) != "" && !isTerminalPhase(loop.Status.Phase) && !loopPaused(loop) {
		// A PVC exists but is not Bound: the visible degradation (the Loop
		// runs without memory; a repo-less Loop has no PVC at all and is
		// "no memory", not a degradation — no Event there).
		//
		// A TERMINAL (Succeeded/Failed) Loop is excluded (I144 review): the
		// sandbox is Suspended for the terminal phase itself (loopSandboxStopped),
		// this Loop will not read the PVC again, and — the reason this is a guard
		// and not a nicety — the quiet window re-arms itself through the requeue,
		// so a terminal Loop on a class without RWX would reconcile and warn
		// every 5 minutes for the life of the cluster with nothing to fix. Before
		// the window existed, the one-shot marker meant one Event and silence; the
		// same is true again here. (modelProxyHold gates on the terminal phase for
		// the same reason.)
		//
		// A PAUSED Loop is excluded for the same reason (R41 I152: the guard used
		// to read isTerminalPhase only, so a parked Loop kept the requeue and
		// re-announced every quiet window while doing no work and being unable to
		// fix the PVC). Its sandbox is Suspended (loopSandboxStopped), and a resume
		// reconciles again — announcing then if the PVC is still unbound. The
		// budget requeue helper excludes the paused phase the same way
		// (loop_p2d_budget.go).
		memoryRequeue = r.surfaceMemoryPVCUnbound(ctx, loop, memoryPVCName(loop))
	}

	// I284 part 2 / D146 (a) routing: the sandbox's dnsConfig names the
	// forwarder Service's ClusterIP (dnsPolicy None — the forwarder is the
	// only DNS route). The hold is on the SAME readiness fact the
	// DNSForwarderNotReady condition is written from (dnsForwarderReadiness:
	// the Service's ClusterIP AND an owned, Ready forwarder pod) — waiting on
	// the ClusterIP alone would route the sandbox's resolver through
	// kube-proxy DNAT at query time, which is implementation-defined while
	// the pod is absent/restarting. The condition itself is written ONLY by
	// ensureDNSForwarder (which runs before this gate in the same pass); this
	// gate never writes it (the I284B round-1 P1-2 flap: the gate cleared it
	// here and the second ensureDNSForwarder call re-set it True with a
	// second Warning Event). The hold is a short requeue (the forwarder is
	// Ready within a few reconciles of the Service create).
	dnsClusterIP, dnsNotReady, _, dnsErr := r.dnsForwarderReadiness(ctx, loop)
	if dnsErr != nil {
		return 0, dnsErr
	}
	if dnsNotReady && !isTerminalPhase(loop.Status.Phase) && !loopPaused(loop) {
		return time.Second, nil
	}

	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, desired, func() error {
		// C1 (ADR-0006 item 4): the sandbox pod is a zero-credential, hardened
		// boundary. No SA token automount; the agent is non-root, drops all caps,
		// cannot escalate privilege, is seccomp-constrained, and runs a read-only
		// rootfs with only /workspace + scratch writable. The agent container's
		// own hardening lives in agentPodSpec; here the pod-level pieces (no SA
		// token, fsGroup ownership of the writable emptyDirs) are set.
		nonRootFSGroup := int64(65532)
		falseP := false
		// D33 (P1): the proxy + model access exist only when a model endpoint is
		// configured. With no endpointSecretRef the agent runs with no model — no
		// proxy pod, no key, no COX_MODEL_BASE_URL (never a half-configured
		// proxy that would make the pod InvalidConfiguration on an empty secret).
		hasModel := loop.Spec.Agent.EndpointSecretRef != ""
		// Honor spec.suspend and the Paused phase (P2f): a suspended OR a
		// Paused Loop must not run a Running sandbox. The suspension gate is
		// the core of P2f: desired OperatingMode = Suspended iff
		// spec.suspend || phase==Paused (a budget- or stall-paused Loop has
		// spec.suspend=false — the gate still suspends it). pauseBlocked (the
		// item-F refusal) keeps the sandbox Running so the in-flight delivery
		// completes.
		desired.Spec.OperatingMode = r.sandboxOperatingMode(loop, pauseBlocked)
		// The suspension gate cascade (B2, D30, D35a, I42b, D41c, I42c, I42f,
		// D38) holds the sandbox Suspended fail-closed when a required
		// dependency is not Ready or a workspace restore is in progress. It
		// runs every reconcile (level-based, order-independent — it reads the
		// live objects, the I42c review P2 pattern) and is extracted into
		// sandboxSuspendedByGate for the gocyclo budget.
		if r.sandboxSuspendedByGate(ctx, loop) {
			desired.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
		}
		// C6b (P1 #2) + D33: the sandbox pod carries the coxswain.io/loop label
		// (KubeArmorPolicy selector) and the D33 agent component label
		// (NetworkPolicy podSelector). MERGE into the map (maps.Copy) so both
		// compose — an assignment would clobber whichever was set first.
		if desired.Spec.PodTemplate.ObjectMeta.Labels == nil {
			desired.Spec.PodTemplate.ObjectMeta.Labels = map[string]string{}
		}
		maps.Copy(desired.Spec.PodTemplate.ObjectMeta.Labels, map[string]string{verifyLoopLabel: loop.Name})
		maps.Copy(desired.Spec.PodTemplate.ObjectMeta.Labels, agentPodLabels(loop.Name))
		// A1 (D52): the sandbox pod carries a REQUIRED node affinity
		// (kubearmor.io/enforcer=bpf by default), so the scheduler guarantees
		// the BPF-LSM fact (fact 2) wherever the pod lands. The affinity uses
		// the configured BPF label (not hard-coded) and is applied only when
		// NOT --allow-unenforced (a kind cluster without KubeArmor labels must
		// not have its sandboxes wedged Pending).
		if r.Enforcer != nil {
			applyBPFNodeAffinity(r.Enforcer, &desired.Spec.PodTemplate.Spec)
		}
		// C2 + D101: the sandbox template carries the CURRENT Loop node
		// placement every pass (set AND clear — F93b): a flag change re-places
		// the existing sandbox via the template update, and dropping the flags
		// clears the stale placement.
		r.applyLoopPlacement(&desired.Spec.PodTemplate.Spec)
		// I36: the agent and any future sidecars do not share a process
		// namespace (no nsenter / /proc/<pid> cross-container access).
		noShare := false
		desired.Spec.PodTemplate.Spec.ShareProcessNamespace = &noShare
		desired.Spec.PodTemplate.Spec.AutomountServiceAccountToken = &falseP
		// I284 part 2 / D146 (a) routing: the sandbox's DNS resolves through
		// the per-Loop forwarder (dnsPolicy None — the forwarder is the only
		// DNS route; the netpol fence blocks the direct kube-dns path). The
		// forwarder records every query (the Q4 audit) and forwards to the
		// cluster DNS. The searches are the ClusterFirst defaults — with
		// dnsPolicy None the kubelet does not inject them, and without them
		// a short in-cluster name (gitea.samples.svc) never gets the
		// resolvable cluster.local expansion (the I284B kind finding: the
		// shipped sample's repo URL came back NXDOMAIN). ndots:1 keeps the
		// resolver's absolute-name query sequence stable (KubeArmor's
		// matchDNSQueries matches query names, not the nameserver).
		//
		// The stamp is conditional on the ClusterIP being known: an empty
		// nameserver under dnsPolicy None would leave the pod with no DNS at
		// all. (The gate above holds non-terminal/non-paused Loops until the
		// forwarder is Ready; a terminal/paused Loop skips the gate and its
		// sandbox is Suspended anyway, so it runs with the default resolver
		// config rather than a broken None one.)
		if dnsClusterIP != "" {
			desired.Spec.PodTemplate.Spec.DNSPolicy = corev1.DNSNone
			desired.Spec.PodTemplate.Spec.DNSConfig = &corev1.PodDNSConfig{
				Nameservers: []string{dnsClusterIP},
				Searches:    dnsSearchesClusterFirst(loop.Namespace),
				Options:     dnsNdotsOneOption(),
			}
		}
		// I35: fsGroup so the /workspace + /scratch emptyDir volumes are owned by
		// the agent's UID (writable). Set on the pod security context.
		desired.Spec.PodTemplate.Spec.SecurityContext = &corev1.PodSecurityContext{
			FSGroup: &nonRootFSGroup,
		}
		// The agent container + phase-init / copy-in init containers + pod
		// volumes (S3a: the git credential is no longer a volume on this pod —
		// I284: it is mounted into the <loop>-clone Job's pod only).
		// P5a (D66): the shared memory PVC (per (namespace, git URL)) is read
		// into the workspace's .coxswain/memory/ by a copy-in init container —
		// ONLY when the PVC is Bound (the bound-vs-unbound decision is computed
		// OUTSIDE the mutate func above; the mutate func must not emit the
		// Event or write the annotation twice, because CreateOrUpdate may
		// call it twice).
		containers, initContainers, volumes := agentPodSpec(ctx, r, loop, hasModel)
		if memoryBound && memoryPVCName(loop) != "" {
			initContainers, volumes = appendMemoryCopyIn(initContainers, volumes, true, memoryPVCName(loop), r)
		}
		desired.Spec.PodTemplate.Spec.Containers = containers
		desired.Spec.PodTemplate.Spec.InitContainers = initContainers
		desired.Spec.PodTemplate.Spec.Volumes = volumes
		// D33: the model-creds Secret is mounted into the per-Loop proxy pod
		// (ensureProxy), NOT the sandbox pod. The agent holds no key (C2).
		// Set the controller owner ref here, on the (possibly server-populated)
		// object. Returns AlreadyOwnedError if a different controller already
		// owns it (I2: never take over a foreign sandbox).
		return controllerutil.SetControllerReference(loop, desired, r.Scheme)
	})
	if err != nil {
		return 0, err
	}

	// Phase 0 done-when: the controller logs the sandbox it created/updated.
	// Log at V(1) when nothing changed so a steady-state reconcile is quiet
	// (P3 tidy-up); created/updated still logs at info.
	if op == controllerutil.OperationResultNone {
		log.V(1).Info("ensured loop sandbox",
			"sandbox", desired.Name,
			"operation", op,
			"loop", loop.Name,
		)
	} else {
		log.Info("ensured loop sandbox",
			"sandbox", desired.Name,
			"operation", op,
			"loop", loop.Name,
		)
	}
	return memoryRequeue, nil
}

// modelProxyHold is the D35a gate (F84): true while the Loop's model proxy pod
// is not Ready, with the hold SURFACED as ModelProxyNotReady (condition + one
// Warning Event on the transition) and cleared once the pod is Ready. No
// endpoint means no proxy and no hold.
//
// Three things clear it: the pod becoming Ready (`clearModelProxyNotReady`,
// here), an endpoint going away (`NoEndpoint`, the budget step in
// loop_p2d_budget.go — not this gate), and a terminal phase (`LoopTerminal`,
// cleared in Reconcile by clearModelProxyHoldForTerminal — F84c, so it does not
// depend on the other gates).
func (r *LoopReconciler) modelProxyHold(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	if loop.Spec.Agent.EndpointSecretRef == "" {
		return false
	}
	// F84b/F84c: a terminal Loop is never held for its proxy (its sandbox is
	// Suspended for the terminal phase itself, loopSandboxStopped). The CLEAR is
	// not here: Reconcile clears it unconditionally, because this gate is only
	// reached when the restore and D30 gates pass.
	if isTerminalPhase(loop.Status.Phase) {
		return false
	}
	proxyPod := &corev1.Pod{}
	perr := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: proxyPodName(loop.Name)}, proxyPod)
	if perr != nil {
		// F84c: the read error is logged (not put in the condition message, which
		// must stay stable — modelProxyNotReady returns it as a separate detail).
		logf.FromContext(ctx).V(1).Info("model proxy pod read failed", "loop", loop.Name, "err", perr)
	}
	notReady, why, detail := modelProxyNotReady(proxyPod, loop, perr)
	if !notReady {
		clearModelProxyNotReady(loop)
		return false
	}
	r.surfaceModelProxyNotReady(loop, why, detail)
	return true
}

// modelProxyNotReady reads the D35a gate's fact: the model proxy pod is not
// Ready for this Loop, and why. A read error is the same hold (fail-closed),
// but the message distinguishes the two shapes (F84b: it must not state a
// cause it has not observed — an apiserver error is not "it does not exist").
//
// It returns the CONDITION phrase (why — stable for a given shape) separately
// from a human detail (the raw error). F84c: an error string must never reach a
// setCondition message, because setCondition compares message text — a proxy
// alternating "connection refused" / "context deadline exceeded" / "Forbidden"
// would re-stamp the condition's LastTransitionTime and write status every pass.
func modelProxyNotReady(pod *corev1.Pod, loop *coxv1alpha1.Loop, err error) (notReady bool, why, detail string) {
	switch {
	case err != nil:
		if apierrors.IsNotFound(err) {
			return true, "it does not exist yet", ""
		}
		return true, "it could not be read", truncate(300, err.Error())
	case !metav1.IsControlledBy(pod, loop):
		return true, "it is not owned by this Loop", ""
	case !isPodReady(pod):
		if timedOut, _ := fenceWaitTimedOut(pod); timedOut {
			// A fixed phrase (F84c): the termination message rides on no
			// condition. The kubelet keeps retrying fence-wait.
			return true, "its fence-wait ran out of budget (the node's kubelet stayed reachable under its NetworkPolicy: check that the CNI enforces NetworkPolicy)", ""
		}
		if pod.Status.PodIP == "" {
			return true, "it has no pod IP (not scheduled or not started)", ""
		}
		return true, "it is not Ready", ""
	}
	return false, "", ""
}

// surfaceModelProxyNotReady (F84) records the D35a hold as a condition
// (ModelProxyNotReady, True) and emits ONE Warning Event on the transition. The
// message is stable for a given phase/reason (no age, no counts, and — F84c — no
// error text) so a held Loop does not rewrite its status every reconcile; the
// read-error detail rides on the Event, which is transition-gated anyway.
func (r *LoopReconciler) surfaceModelProxyNotReady(loop *coxv1alpha1.Loop, why, detail string) {
	msg := fmt.Sprintf("the model proxy pod %s is not Ready: %s; the sandbox is held Suspended until it is (the model proxy is the agent's only model egress)",
		proxyPodName(loop.Name), why)
	was := conditionTruePresent(loop, coxv1alpha1.ModelProxyNotReadyCondition)
	setCondition(loop, coxv1alpha1.ModelProxyNotReadyCondition, metav1.ConditionTrue, "ModelProxyNotReady", msg)
	if !was && r.Recorder != nil {
		evMsg := msg
		if detail != "" {
			evMsg += " (the read error was: " + detail + ")"
		}
		r.Recorder.Eventf(loop, corev1.EventTypeWarning, "ModelProxyNotReady", "%s", evMsg)
	}
}

// clearModelProxyHoldForTerminal is the terminal clear (F84b, F84c): a finished
// Loop is not held for its model proxy, so the condition must not outlive the
// work it describes (the R34 I120(b) class). Called from Reconcile before every
// hold that can return early (validateStep, the restore/b2 step, D30/35a) — its
// result is discarded there because the condsBefore snapshot predates the call,
// so conditionsChanged persists it — and from the deleting path, which ORs the
// flag into the write it already makes. Only the two genuine error returns
// (applyEffectivePolicyAndConditions, the restore step) leave it in memory,
// which is correct — they retry.
//
// Two notes on what that placement buys, and what is pinned by a spec:
//   - the restore-hold (b2Hold) half is PLACEMENT-guaranteed and not spec-pinned
//     (the F84 table's fixture sets no restoreFrom, so b2Hold is false there; a
//     mutation that moves the call below b2GatedBootstrap still passes). The
//     comment is the record, by the F48g precedent;
//   - the validateStep half IS spec-pinned (a Failed Loop with a missing policy
//     reference: F84c's "a missing policy cannot keep the hold" spec), because
//     that path persists status while it holds.
//
// The terminal test lives here rather than in Reconcile to keep Reconcile inside
// its gocyclo budget; modelProxyHold only refuses to hold at a terminal phase
// (it never clears).
func clearModelProxyHoldForTerminal(loop *coxv1alpha1.Loop) bool {
	if !isTerminalPhase(loop.Status.Phase) {
		return false
	}
	if !conditionTruePresent(loop, coxv1alpha1.ModelProxyNotReadyCondition) {
		return false
	}
	setCondition(loop, coxv1alpha1.ModelProxyNotReadyCondition, metav1.ConditionFalse,
		modelProxyTerminalReason,
		fmt.Sprintf("the Loop is %s, so the model proxy hold no longer applies", loop.Status.Phase))
	return true
}

// modelProxyTerminalReason is the ModelProxyNotReady reason a terminal Loop's
// clear uses (F84b): distinct from Ready, because the pod may well not be.
const modelProxyTerminalReason = "LoopTerminal"

// clearModelProxyNotReady clears a recorded hold once the proxy pod is Ready.
func clearModelProxyNotReady(loop *coxv1alpha1.Loop) {
	if conditionTruePresent(loop, coxv1alpha1.ModelProxyNotReadyCondition) {
		setCondition(loop, coxv1alpha1.ModelProxyNotReadyCondition, metav1.ConditionFalse, "Ready",
			"the model proxy pod is Ready; the sandbox is not held for it")
	}
}

// sandboxSuspendedByGate reports whether any of the sandbox's suspension
// gates holds (the sandbox must be Suspended, fail-closed): the B2 restore
// hold (R-B2 design point (b)) runs FIRST — while the workspace restore is
// in progress (the Restore condition False, reason StoppingSandbox or
// DeletingPVC) the sandbox must STAY suspended: the restore step stopped it
// (spec-level suspension is a request; the pod may still be draining) and a
// flip back to Running mid-restore would remount the PVC the restore is
// about to delete (pvc-protection would hold the delete until the pod is
// gone again). The hold clears with the one-shot marker (True/Restored): from
// the next reconcile the sandbox is built as usual on the restored content
// (the A2 PVC-resume path). Then the D30/D35a/I42b/D41c/I42c/I42f/D38 gates:
// the enforcement engine, the model proxy pod, the egress proxy pod, the
// tool proxies, the NetworkPolicy conflict set, the KubeArmorPolicy conflict
// set, and the CNI self-test. Every gate reads the LIVE objects (the I42c
// review P2 pattern: order-independent — the gate runs every reconcile,
// before the resources it gates are ensured, so it cannot rely on an
// in-pass conflict set). A real read error FAILS CLOSED (Suspended), never
// skips the gate. Extracted from ensureSandbox for the gocyclo budget; the
// semantics are unchanged (each gate's comment is preserved in its original
// location: ensureSandbox's D30/D35a/I42b/I42c/I42f/D38 gate comments above
// the CreateOrUpdate, and the D41c/foreignKapt comments below).
func (r *LoopReconciler) sandboxSuspendedByGate(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	if r.b2RestoreHoldSuspended(loop) {
		return true
	}
	// B3 (PLAN-BETA / PLAN.md Phase 4): hold the sandbox Suspended while the
	// Loop is at AwaitingApproval in Manual mode (the plan approval gate's
	// hold: the runner's one-shot container would otherwise re-run Planning
	// on every pod recycle, re-reading the claim and re-asking the gate — a
	// churn the operator's hold must prevent). The hold is ONLY in Manual
	// mode: Auto mode never enters AwaitingApproval (the S4 behaviour
	// advances Planning -> Implementing directly), so the hold is a no-op
	// there. The sandbox is the only pod the runner runs in; the verify Job
	// is independent and is not relevant at AwaitingApproval.
	if r.approvalHoldPhase(loop) {
		return true
	}
	// D30 (C6b): if the engine is not enforcing and AllowUnenforced is not
	// set, hold the sandbox Suspended (fail-closed). The D30 gate applies in
	// ADDITION to the C6a policy-validity gate (validateAgentPolicies): an
	// invalid policy suspends via suspendSandboxIfRunning, and unenforced
	// also suspends here. I46: the gate reads the OBSERVED result (the
	// Enforcer's, or EnforcementUnverified when there is no Enforcer), never
	// the flag; the escape hatch is applied here, so a flag-set but
	// unenforced (or unverifiable) engine still lets the sandbox run while
	// the condition records what was observed.
	if observed, _ := r.enforcementStatus(ctx, loop); !observed && !r.AllowUnenforced {
		return true
	}
	// D35a: the proxy pod must be Ready and owned by the Loop. F84: the hold is
	// SURFACED (condition + one Warning Event on the transition) — the budget
	// read treats this shape as "no reading yet" (proxy.ErrNotReady), so
	// BudgetReadingStale cannot fire on a proxy that never comes up.
	if r.modelProxyHold(ctx, loop) {
		return true
	}
	// I42b: the egress proxy pod must be Ready and owned by the Loop when the
	// effective policy has network allows. Same gate pattern as D35a. Fails
	// closed: a transient error reading the AgentPolicies holds the sandbox
	// Suspended (reconcile requeues), never skips the gate.
	// F55 (1): the first clone of an EXTERNAL repo (I284: the <loop>-clone
	// Job's pod) traverses the egress proxy even with no network allows
	// (F42), and ensureEgressProxy creates the proxy for that shape, so the
	// gate waits for the proxy while the clone is pending (baseCommit empty
	// — once pinned, the init-clone term drops). F70: only when a clone will
	// actually run — a completed fork's workspace already carries the init
	// marker (see egressProxyGateApplies).
	if r.egressProxyGateApplies(ctx, loop) {
		egPod := &corev1.Pod{}
		errE := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: egressProxyPodName(loop.Name)}, egPod)
		if errE != nil || !metav1.IsControlledBy(egPod, loop) || !isPodReady(egPod) {
			return true
		}
	}
	// D41c: the tool proxies must all be Ready and owned by the Loop when the
	// effective policy has ≥1 tool (the owned+Ready gate, D35a pattern;
	// order-independent like the I42b/I42c-review gates — it reads the live
	// objects). Fails closed on a transient read error
	// (toolProxyGatesSuspended returns true), never skips.
	if r.toolProxyGatesSuspended(ctx, loop) {
		return true
	}
	// I42c review P2 (round 3): the NetworkPolicy gate must be
	// ORDER-INDEPENDENT (ensureSandbox runs before ensureNetworkPolicy, so
	// the conflict set there would flap the next reconcile back to Running).
	// Read the live objects: hold Suspended when any of this Loop's netpol
	// names exists and is NOT controlled by the Loop (same gate pattern as
	// D35a). Absent netpols are not a conflict (ensureNetworkPolicy creates
	// them); a real read error FAILS CLOSED (Suspended), consistent with
	// needsEgressProxy.
	if foreignNetPols(ctx, r, loop) {
		return true
	}
	// F42: the agent NetworkPolicy is the agent's only fence (ingress
	// deny-all, DNS-only egress). An ABSENT agent netpol holds the sandbox
	// Suspended too (the netpols are ensured after ensureSandbox, so without
	// this the agent would run unfenced until they exist or if the create
	// fails). Order-independent: it reads the live object.
	if agentNetPolMissing(ctx, r, loop) {
		return true
	}
	// I42f review P2 (round 1): the KubeArmorPolicy gate mirrors the
	// NetworkPolicy gate above (reviewer: "like NetworkPolicyConflict").
	// Hold Suspended when any of this Loop's KubeArmorPolicy names exists
	// and is NOT controlled by the Loop. createOrUpdateKapt refuses to take
	// over a foreign policy (errForeignKapt) and the KubeArmorPolicyConflict
	// condition is set by applyEffectivePolicyAndConditions on the sentinel;
	// this gate is the order-independent hold (it runs before the
	// Enforcer.Apply of the same reconcile, so it must read the live
	// objects). Same fail-closed semantics: a real read error holds
	// Suspended.
	if foreignKaptPolicies(ctx, r, loop) {
		return true
	}
	// D38: the CNI self-test gate (network layer, analogous to the D30 eBPF
	// gate above). Unknown (no probe result yet; except D142(a), below),
	// CNIUnenforced, and
	// ProbeUnavailable all hold the sandbox Suspended (fail-closed) unless
	// AllowUnenforcedNetwork is set. The condition is set in
	// applyEffectivePolicyAndConditions (order-independent, like the
	// PolicyEnforced condition).
	//
	// D142(a) (I273): before the FIRST probe result a new leader's holder is
	// Unknown. A sandbox that already runs with NetworkEnforced=True recorded
	// keeps running (only creation is held); the first result re-gates it.
	// The D142(a) early return sits AFTER the clone gate below: the clone hold
	// is a safety property (the clone pod holds the RWO workspace PVC), so the
	// narrow pre-probe running window must never release a sandbox whose clone
	// is not done.
	// I284 / D146 (a): hold the sandbox Suspended FAIL-CLOSED while the FIRST
	// clone is not done — status.baseCommit is empty in any state (the Job
	// not created yet, the clone in progress, a terminal failure surfaced as
	// WorkspaceCloneFailed, or the evidence-gone case: a Succeeded Job whose
	// pod was deleted before the SHA was read back — the agent must not run
	// with no pinned base) — and, once baseCommit is recorded, while a live
	// clone pod still exists (it holds the RWO workspace PVC; the sandbox
	// must not be scheduled onto it even after status.baseCommit is recorded,
	// e.g. an operator restart between the record and the pod delete).
	// Order-independent (it reads the live objects): the clone Job is ensured
	// AFTER ensureSandbox in the same reconcile, so the gate must not assume
	// the Job exists. Fails closed on a read error (a hold is the safe
	// direction: the PVC is RWO). This gate is LAST so the gates above still
	// run and surface their conditions (e.g. ModelProxyNotReady — F93a: an
	// early return here hid the proxy hold behind the clone hold).
	if r.cloneGateSuspended(ctx, loop) {
		return true
	}
	if r.cniPreProbeRunning(ctx, loop) {
		return false
	}
	run, _, _, _ := r.cniNetworkStatus()
	return !run
}

// cniPreProbeRunning reports whether the D38 gate must let an EXISTING sandbox
// keep running because the holder has no probe result yet (D142(a), I273).
// All of these must hold:
//   - the holder is still Unknown (a new leader before its first probe);
//   - the escape hatch is off (with it on, the old EnforcementDisabled path
//     already lets the Loop run);
//   - the Loop records NetworkEnforced=True/CNIEnforced;
//   - the Sandbox exists and its operating mode is Running.
//
// A sandbox that does not exist yet is still held (fail-closed for every new
// pod). There is deliberately NO age bound on the recorded True: the window is
// bounded by the first probe result (a probe error or timeout becomes
// ProbeUnavailable, prober.go probeOnce, and the probe timeout defaults to
// 120 s), and that first result re-gates every Loop (ProbeRunnable.retage).
// The same predicate makes the NetworkEnforced write skip (see
// applyEffectivePolicyAndConditions), so the recorded True is not replaced by
// Unknown before the first result.
func (r *LoopReconciler) cniPreProbeRunning(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	if r.CNIProber == nil || r.AllowUnenforcedNetwork ||
		r.CNIProber.LatestResult().Reason != cni.ReasonUnknown {
		return false
	}
	recorded := false
	for i := range loop.Status.Conditions {
		c := loop.Status.Conditions[i]
		if c.Type == cni.NetworkEnforcedCondition {
			recorded = c.Status == metav1.ConditionTrue && c.Reason == string(cni.ReasonCNIEnforced)
			break
		}
	}
	if !recorded {
		return false
	}
	sbx := &sandboxv1beta1.Sandbox{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, sbx); err != nil {
		return false // absent or unreadable: fail closed
	}
	return sbx.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeRunning
}

// sandboxDesiredPhaseAnnotation is the annotation the operator stamps on the
// Sandbox with the phase it was built for. ensureSandbox deletes+requeues when
// the annotation differs from status.desiredPhase (a phase advance), so the
// phase-init container re-writes .coxswain/desired-phase on the recreated pod.
// A no-change re-reconcile leaves the Sandbox untouched (I43-friendly).
const sandboxDesiredPhaseAnnotation = "coxswain.io/desired-phase"

// sandboxName returns the Loop's Sandbox name: <loop>-sandbox. The Loop name
// is CEL-validated to be a DNS-1035 label of at most 55 chars (D20), so this
// is always a valid DNS-1035 label <= 63 chars and needs no truncation.
func sandboxName(loopName string) string {
	return loopName + "-sandbox"
}

// workspacePVCName returns the Loop's workspace PVC name: <loop>-workspace.
// One per-Loop RWO volume backs the sandbox's 'workspace' mount so the
// workspace SURVIVES the per-phase pod recycle (the S4 review P1: a fresh
// emptyDir per phase wiped PLAN.md and the Implementing edits, so each phase
// started from the untouched base). The Loop is the controller owner, so the
// PVC is garbage-collected with the Loop.
func workspacePVCName(loopName string) string {
	return loopName + "-workspace"
}

// workspacePVCSpec returns the Loop's workspace PVC: RWO (one sandbox at a
// time per Loop), sized by spec.workspace.sizeLimit (1Gi when unset, T-68),
// default StorageClass (nil = the cluster default; in kind the local-path
// provisioner, WaitForFirstConsumer). The operator creates it idempotently
// before the sandbox is built; the checkpoint restore path reuses it, so a
// restored PVC keeps the Loop's size.
func workspacePVCSpec(loop *coxv1alpha1.Loop) *corev1.PersistentVolumeClaim {
	size := resource.MustParse("1Gi")
	if v := loop.Spec.Workspace.SizeLimit; v != "" {
		// The CRD pattern admits only parseable quantities.
		size = resource.MustParse(v)
	}
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      workspacePVCName(loop.Name),
			Namespace: loop.Namespace,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: size,
				},
			},
		},
	}
}

// ensureWorkspacePVC creates the Loop's workspace PVC if it does not exist
// (idempotent: an existing PVC is left BYTE-IDENTICAL — no spec rewrite, no
// resourceVersion churn on a no-change reconcile; a phase recycle must NOT
// replace it, I43). The controller owner ref is set inside the mutate func
// (the same I2 pattern as the sandbox) so the PVC is GC'd with the Loop.
// A foreign (non-Loop) owner is never taken over: SetControllerReference
// returns AlreadyOwnedError and the error is surfaced (the sandbox's I2
// behaviour). Returns an error only on a real read failure or a foreign owner.
func (r *LoopReconciler) ensureWorkspacePVC(ctx context.Context, loop *coxv1alpha1.Loop) error {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      workspacePVCName(loop.Name),
			Namespace: loop.Namespace,
		},
	}
	err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: workspacePVCName(loop.Name)}, pvc)
	if apierrors.IsNotFound(err) {
		pvc.Spec = workspacePVCSpec(loop).Spec
		if cerr := controllerutil.SetControllerReference(loop, pvc, r.Scheme); cerr != nil {
			return fmt.Errorf("set owner on new workspace PVC %s/%s: %w", loop.Namespace, workspacePVCName(loop.Name), cerr)
		}
		if cerr := r.Create(ctx, pvc); cerr != nil {
			return fmt.Errorf("create workspace PVC %s/%s: %w", loop.Namespace, workspacePVCName(loop.Name), cerr)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read workspace PVC %s/%s: %w", loop.Namespace, workspacePVCName(loop.Name), err)
	}
	// An existing PVC is left untouched EXCEPT the controller owner ref (the
	// CreateOrUpdate-style re-assert). The update fires ONLY when the ref is
	// not already the Loop's (an ownerless PVC after a manual owner-ref strip,
	// say) — a no-change reconcile writes nothing (no resourceVersion churn),
	// so a phase recycle never rewrites the PVC (I43).
	if metav1.IsControlledBy(pvc, loop) {
		return nil
	}
	if err := controllerutil.SetControllerReference(loop, pvc, r.Scheme); err != nil {
		return fmt.Errorf("set owner on workspace PVC %s/%s: %w", loop.Namespace, workspacePVCName(loop.Name), err)
	}
	if err := r.Update(ctx, pvc); err != nil {
		return fmt.Errorf("update workspace PVC owner %s/%s: %w", loop.Namespace, workspacePVCName(loop.Name), err)
	}
	return nil
}

// ensureLoopArtifacts ensures the per-Loop resources the sandbox needs before
// it is built. Currently just the workspace PVC (S4 review P1, R17): a fresh
// emptyDir per phase wiped PLAN.md and the Implementing edits, so the workspace
// is a per-Loop RWO PVC (<loop>-workspace, ensureWorkspacePVC) that survives
// the per-phase pod recycle; the sandbox's 'workspace' volume references it.
// Kept as a helper because Reconcile was at gocyclo 31.
func (r *LoopReconciler) ensureLoopArtifacts(ctx context.Context, loop *coxv1alpha1.Loop) error {
	if err := r.ensureWorkspacePVC(ctx, loop); err != nil {
		return err
	}
	// P5a (Phase 5, D66): the shared memory PVC (per (namespace, git URL))
	// the sandbox's copy-in init container reads. Idempotent; a repo-less
	// Loop has none (memoryPVCName "").
	return r.ensureMemoryPVC(ctx, loop)
}

// syncBaseCommitAtEntry is the Reconcile-entry call for
// restorePinnedBaseCommit: a bare call (no error branch in Reconcile, which is
// at its cyclomatic-complexity budget) that logs rather than fails on a read
// error. The trailing-write guard (finalizeLoopStatus) is the one that hard
// fails, so a transient read failure here degrades to a logged warning rather
// than a requeue. This is DEFENCE IN DEPTH on top of the API-level CEL
// transition rule on status.baseCommit (ADR-0005 D10): the rule rejects any
// clear of a pinned baseCommit regardless of this guard, so a read failure
// here does not silently drop the pin — the trailing status write that would
// carry a stale (empty) baseCommit is refused by the apiserver.
func (r *LoopReconciler) syncBaseCommitAtEntry(ctx context.Context, loop *coxv1alpha1.Loop) {
	if err := r.restorePinnedBaseCommit(ctx, loop); err != nil {
		logf.FromContext(ctx).Error(err, "Could not sync baseCommit at reconcile entry; continuing with the in-memory value")
	}
}

// restorePinnedBaseCommit syncs loop.Status.BaseCommit from the non-cached
// apiReader when the in-memory copy is empty but the API has it pinned. This
// is DEFENCE IN DEPTH on top of the API-level CEL transition rule on
// status.baseCommit (`self == oldSelf || oldSelf == ""`, ADR-0005 D10): the
// rule rejects ANY clear of a pinned baseCommit — from every one of the
// operator's status write sites and from a human — so the pin cannot be dropped
// regardless of this guard. The guard's job is to keep the operator's OWN full
// status replace from carrying a stale (empty) baseCommit, so that replace
// does not 422 / fail against the rule (a stale cache read at the Reconcile
// entry would otherwise write back the stale value and the pass would error).
// baseCommit is immutable once set (ADR-0005 D10), so the only correct
// reconciliation is "if the API has it, the in-memory copy must have it too".
// A read error is returned to the caller (fail the pass and requeue) rather
// than silently writing a possibly-stale status.
//
// Round 3 of the #572 review: the stored object at rv 5027 genuinely lost
// baseCommit between a pinned read and a later status write, but the writer
// that cleared it is UNKNOWN — the incident's timeline does not fit the
// operator's graft sites (the Loop was phase Failed; F93a returns early on a
// terminal phase; the only quiet marker is from 05:58). This guard and the
// CEL rule are defence in depth against the HAZARD (a full status replace
// carrying a stale status with a current resourceVersion), not a fix for a
// shown writer.
//
// A repo-less Loop (spec.workspace.repo == "") never gets a baseCommit, so the
// uncached apiReader re-read is skipped (no wasted GET on every reconcile).
func (r *LoopReconciler) restorePinnedBaseCommit(ctx context.Context, loop *coxv1alpha1.Loop) error {
	if loop.Status.BaseCommit != "" || r.apiReader == nil || loop.Spec.Workspace.Repo == "" {
		return nil
	}
	fresh := &coxv1alpha1.Loop{}
	if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(loop), fresh); err != nil {
		return fmt.Errorf("re-read Loop for the baseCommit clobber guard: %w", err)
	}
	if fresh.Status.BaseCommit != "" {
		logf.FromContext(ctx).Info("restoring pinned baseCommit into this pass's status to avoid clobbering it",
			"loop", loop.Name, "baseCommit", fresh.Status.BaseCommit)
		loop.Status.BaseCommit = fresh.Status.BaseCommit
	}
	return nil
}

// recordBaseCommitFromClone records status.baseCommit from the clone Job pod's
// container termination message (the S3 baseCommit pattern; ADR-0005 D10
// immutable once set). I284 / D146 (a): the clone moved out of the sandbox pod
// into the <loop>-clone Job, so the read-back now reads the clone pod. It
// returns (pending, changed): pending is true when the clone is still running
// (the final return requeues on it) and changed is true when the SHA was
// recorded this reconcile. Extracted from Reconcile for gocyclo; the semantics
// (bounded requeue, log-only on a failed clone, no early return) are unchanged.
func (r *LoopReconciler) recordBaseCommitFromClone(ctx context.Context, loop *coxv1alpha1.Loop) (bool, bool) {
	if loop.Spec.Workspace.Repo == "" || loop.Status.BaseCommit != "" {
		return false, false
	}
	sha, done, err := r.resolveBaseCommit(ctx, loop)
	switch {
	case err != nil && done:
		// The clone container terminated with a non-SHA message (the clone
		// failed). Log it; the requeue is bounded (it only fires while the
		// clone has NOT terminated; a permanently-failed clone would not
		// change on a requeue, so once done we stop requeuing for baseCommit).
		logf.FromContext(ctx).V(1).Info("workspace baseCommit read failed",
			"loop", loop.Name, "err", err)
		return false, false
	case done && sha != "":
		// The clone container terminated with a valid SHA: record it
		// (immutable, D10).
		loop.Status.BaseCommit = sha
		return false, true
	default:
		// The clone is still running (container not terminated yet, or the
		// pod is not yet registered, or a transient read error). Do NOT return
		// here — the other status changes from this reconcile must still be
		// persisted by the caller.
		if err != nil {
			logf.FromContext(ctx).V(1).Info("workspace baseCommit not yet readable",
				"loop", loop.Name, "err", err)
		}
		return true, false
	}
}

// newLimit returns a pointer to the parsed quantity, for the emptyDir sizeLimit
// fields (I36 P3, R13). It is a two-statement wrapper so golangci-lint's
// modernize newexpr checker (which flags one-line pointer wrappers) does not
// flag it, while still giving a named, self-documenting helper.
func newLimit(q string) *resource.Quantity {
	p := new(resource.Quantity)
	*p = resource.MustParse(q)
	return p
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

// nextPhase is the operator's *claim-driven* phase-transition table (B1). It
// is a pure function of the operator's current phase and the phase the runner
// reported having finished (observedPhase). It advances one step when
// observedPhase is the immediate-next phase after current:
//
//	Pending -> Planning -> Implementing -> Verifying
//
// It never returns Succeeded or Failed. Every exit out of Verifying (→ Succeeded,
// → Implementing, → Failed:*) is evidence-gated and decided by
// verifyOutcome(job) in B3 from the verify Job's container exit codes — never by
// the runner's report (ADR-0004: observedPhase is a claim; ADR-0005: no gate
// decision on a claim). Terminal phases and unrecognised / skip-ahead reports
// leave the phase unchanged.
func nextPhase(current, reported coxv1alpha1.LoopPhase) coxv1alpha1.LoopPhase {
	switch current {
	case coxv1alpha1.LoopPhasePending:
		if reported == coxv1alpha1.LoopPhasePlanning {
			return coxv1alpha1.LoopPhasePlanning
		}
	case coxv1alpha1.LoopPhasePlanning:
		if reported == coxv1alpha1.LoopPhaseImplementing {
			return coxv1alpha1.LoopPhaseImplementing
		}
	case coxv1alpha1.LoopPhaseImplementing:
		if reported == coxv1alpha1.LoopPhaseVerifying {
			return coxv1alpha1.LoopPhaseVerifying
		}
		// Verifying, Succeeded, Failed: no claim-driven exit. Verifying's exit is
		// evidence-gated (B3); Succeeded/Failed are terminal.
	}
	return current
}

// TamperedVerifyReason is the terminal Failed reason recorded when a protected
// path changed between the operator-pinned baseCommit and verifiedCommit
// (ADR-0005 D10). It is set before any acceptance check runs.
const TamperedVerifyReason = "TamperedVerify"

// SubvertedVerifyReason (F60, D17.1) is the terminal Failed reason recorded
// when the verify canary detected in-process subversion: the test binary
// ignored the forced t.Fatal (exited 0 despite the generated canary test
// failing — the round-8 os.Exit(0)/testing.M probe). It is set before any
// acceptance check is trusted: the agent's own code made the test binary
// dishonest, so every check's exit code is untrustworthy. Terminal, like
// TamperedVerify: the Loop is Failed and no new verify Job is created.
const SubvertedVerifyReason = "SubvertedVerify"

// TestsRemovedReason (F94a) is the terminal Failed reason recorded when the
// verify canary exited 46: HEAD has no *_test.go but the base commit HAD
// tests, so the agent removed every test (go test would pass vacuously).
// Terminal, like SubvertedVerify: the agent's own commit made the evidence
// dishonest, so no acceptance check is trustworthy and no new verify Job is
// created (a re-run would import the same pin).
const TestsRemovedReason = "TestsRemoved"

// VerifyToolchainMismatchReason (T-32, ADR-0015) is the terminal Failed
// reason recorded when the verify canary exited 47: a tested package's
// go.mod (or its `toolchain` directive) requires a Go NEWER than the verify
// image's own toolchain, decided by the canary's file-read check (the F60
// doctrine — never a grep of go test's output). DETERMINISTIC (the F65
// digest-pinned verify image is immutable and the go.mod is the agent's
// committed pin, so both inputs are fixed across retries — a retry is
// provably futile) and NON-SUBVERSION (a module that cannot load is not a
// module that hid its tests — the I49-class misread the ADR rules out;
// pre-T-32 this exact signature ended in SubvertedVerify, the T-29 kind run
// r3 false positive). The condition/Event message names BOTH versions and
// the fix (R26 I90: name the cause and the remedy). Terminal, like
// SubvertedVerify: the Loop is Failed and no new verify Job is created.
const VerifyToolchainMismatchReason = "VerifyToolchainMismatch"

// CanarySkippedCondition is the condition Type recorded when the verify
// canary is SKIPPED because the Loop declared a non-Go repo
// (spec.verify.preset == "none"). The canary (D17.1) is a Go negative
// control: it runs a generated Go test, so it has no meaning for a repo
// with no Go tests. Skipping it (instead of running it and letting it exit
// 44 → wedge in Verifying forever) is the I90 fallback — surfaced with a
// condition so the skip is visible to `kubectl cox describe`.
// Status True + reason CanaryNotApplicable means the canary was
// intentionally omitted from the verify Job; the acceptance checks run
// without the negative control.
const CanarySkippedCondition = "CanarySkipped"

// CanaryNotApplicableReason is the condition reason recorded when the canary
// is skipped for a non-Go repo (preset none). The canary is a Go negative
// control; a repo with no Go tests has nothing to canary.
const CanaryNotApplicableReason = "CanaryNotApplicable"

// NoTestsInRepoReason (F94 s4) is the CanarySkipped condition reason recorded
// when the canary RAN (preset go) but exited 0 with its skip marker (the repo
// has no *_test.go at the base or verified commit, so there was nothing to
// canary). Distinct from CanaryNotApplicableReason (the operator omitted the
// canary init for preset none): here the canary ran, ran clean, and self-
// reported the skip — the acceptance checks ran without the Go negative
// control and the skip is surfaced with the same condition (I90).
const NoTestsInRepoReason = "NoTestsInRepo"

// PinNotDescendantReason is the terminal Failed reason recorded when the verify
// Job's import-agent init refused the pinned commit because it is not a
// descendant of status.baseCommit (F43).
const PinNotDescendantReason = "PinNotDescendant"

func (r *LoopReconciler) cleanupProxy(ctx context.Context, loop *coxv1alpha1.Loop) error {
	log := logf.FromContext(ctx)
	// Delete the proxy pod (only if we control it, I2: never take over a
	// foreign object).
	pod := &corev1.Pod{}
	err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: proxyPodName(loop.Name)}, pod)
	if err == nil {
		if !metav1.IsControlledBy(pod, loop) {
			log.Info("proxy pod exists but is not controlled by this Loop; not deleting",
				"proxy", proxyPodName(loop.Name), "loop", loop.Name)
		} else if delErr := r.Delete(ctx, pod); delErr != nil && !apierrors.IsNotFound(delErr) {
			return fmt.Errorf("delete proxy pod %s/%s: %w", loop.Namespace, proxyPodName(loop.Name), delErr)
		} else {
			log.Info("deleted proxy pod (endpointSecretRef absent)", "proxy", proxyPodName(loop.Name), "loop", loop.Name)
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get proxy pod %s/%s: %w", loop.Namespace, proxyPodName(loop.Name), err)
	}

	// Delete the proxy Service (only if we control it).
	svc := &corev1.Service{}
	err = r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: proxyServiceName(loop.Name)}, svc)
	if err == nil {
		if !metav1.IsControlledBy(svc, loop) {
			log.Info("proxy Service exists but is not controlled by this Loop; not deleting",
				"proxy", proxyServiceName(loop.Name), "loop", loop.Name)
		} else if delErr := r.Delete(ctx, svc); delErr != nil && !apierrors.IsNotFound(delErr) {
			return fmt.Errorf("delete proxy Service %s/%s: %w", loop.Namespace, proxyServiceName(loop.Name), delErr)
		} else {
			log.Info("deleted proxy Service (endpointSecretRef absent)", "proxy", proxyServiceName(loop.Name), "loop", loop.Name)
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get proxy Service %s/%s: %w", loop.Namespace, proxyServiceName(loop.Name), err)
	}
	return nil
}

// sandboxName returns the Loop's Sandbox name (<loop>-sandbox). The name is
// CEL-validated to be a DNS-1035 label of at most 55 chars (D20), so this
// is always a valid DNS-1035 label <= 63 chars and needs no truncation.

func (r *LoopReconciler) ensureProxy(ctx context.Context, loop *coxv1alpha1.Loop) error {
	log := logf.FromContext(ctx)
	ns := loop.Namespace
	loopName := loop.Name

	// --- proxy Service ---
	svcDesired := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      proxyServiceName(loopName),
			Namespace: ns,
		},
	}
	svcOp, err := controllerutil.CreateOrUpdate(ctx, r.Client, svcDesired, func() error {
		return mutateModelProxyService(r.Scheme, loop, svcDesired)
	})
	if err != nil {
		return fmt.Errorf("ensure proxy service %s/%s: %w", ns, proxyServiceName(loopName), err)
	}

	// --- proxy pod (R15 fix: Get/create/delete, never Update a Pod spec) ---
	// Build the desired pod spec first, then hash it. The hash covers the
	// actual spec (image, command, limits, volumes), so any operator upgrade
	// that changes the spec produces a different hash.
	podDesired := r.buildProxyPod(loop, loopName, ns, r.proxyImage())
	// Set the Loop as the controller owner (D33: GC with the Loop).
	if ownerErr := controllerutil.SetControllerReference(loop, podDesired, r.Scheme); ownerErr != nil {
		return fmt.Errorf("set owner ref on proxy pod %s/%s: %w", ns, proxyPodName(loopName), ownerErr)
	}
	proxySpecHash := proxyPodSpecHash(podDesired)
	podDesired.Annotations = map[string]string{proxySpecHashAnnotation: proxySpecHash}

	existingPod := &corev1.Pod{}
	err = r.Get(ctx, client.ObjectKey{Namespace: ns, Name: proxyPodName(loopName)}, existingPod)
	// D35b: a foreign <loop>-proxy must not be opened or deleted (I2).
	if err == nil && !metav1.IsControlledBy(existingPod, loop) {
		setCondition(loop, "ProxyConflict", metav1.ConditionTrue, "ForeignProxy",
			fmt.Sprintf("foreign proxy pod in %s/%s; sandbox held Suspended", ns, proxyPodName(loopName)))
		log.Info("proxy pod is foreign; setting ProxyConflict",
			"proxy", proxyPodName(loopName), "loop", loopName)
		return nil
	}
	if apierrors.IsNotFound(err) {
		// Pod doesn't exist: create it.
		if createErr := r.Create(ctx, podDesired); createErr != nil {
			return fmt.Errorf("create proxy pod %s/%s: %w", ns, proxyPodName(loopName), createErr)
		}
		log.Info("ensured loop proxy (created)",
			"proxy", proxyPodName(loopName), "namespace", ns, "loop", loopName)
	} else if err != nil {
		return fmt.Errorf("get proxy pod %s/%s: %w", ns, proxyPodName(loopName), err)
	} else if existingPod.Annotations[proxySpecHashAnnotation] != proxySpecHash {
		// Pod exists but the spec hash doesn't match: delete and requeue.
		// A bare Pod's spec is immutable, so we can't Update it. Deleting
		// triggers the Owns(Pod) watch, which re-reconciles and creates the
		// new pod. Only delete if we control it (I2: never take over a
		// foreign object).
		if !metav1.IsControlledBy(existingPod, loop) {
			log.Info("proxy pod spec drift detected but pod is not controlled by this Loop; not deleting",
				"proxy", proxyPodName(loopName), "loop", loopName)
		} else {
			log.Info("proxy pod spec drift detected, deleting for recreation",
				"proxy", proxyPodName(loopName), "loop", loopName)
			// P2d: a final read of the endpoint BEFORE the recreate (the P2b
			// drift path): the last-known cumulative count lands on
			// status.budget, so the recreate's bootID change is the visible,
			// bounded loss — not an unrecorded one. A read failure here is not
			// fatal: the recreate proceeds and the next reconcile reads the
			// fresh boot (the loss is still bounded by the previous successful
			// read, or is the full boot if there was none).
			if fr, rerr := r.resolveProxyUsageRead(ctx, loop); rerr == nil && fr != nil {
				r.applyUsageReading(ctx, loop, *fr)
			}
			if delErr := r.Delete(ctx, existingPod); delErr != nil && !apierrors.IsNotFound(delErr) {
				return fmt.Errorf("delete drifted proxy pod %s/%s: %w", ns, proxyPodName(loopName), delErr)
			}
		}
		// Requeue so the next pass creates the new pod (the delete is
		// asynchronous; the pod may not be gone yet).
		return nil // the Owns(Pod) watch will trigger a re-reconcile
	}
	// Pod exists and hash matches: nothing to do.
	podOp := controllerutil.OperationResultNone

	if svcOp == controllerutil.OperationResultNone && podOp == controllerutil.OperationResultNone {
		log.V(1).Info("ensured loop proxy (no change)",
			"proxy", proxyPodName(loopName),
			"namespace", ns,
			"loop", loopName,
		)
	}
	// D35b: clear ProxyConflict when the controller's own proxy is in place.
	if loop.Spec.Agent.EndpointSecretRef != "" {
		hadConflict := false
		for _, c := range loop.Status.Conditions {
			if c.Type == "ProxyConflict" && c.Status == metav1.ConditionTrue {
				hadConflict = true
			}
		}
		if hadConflict {
			setCondition(loop, "ProxyConflict", metav1.ConditionFalse, "Resolved",
				"the foreign proxy pod is gone")
		} else {
			setCondition(loop, "ProxyConflict", metav1.ConditionFalse, "NoConflict",
				"no foreign proxy pod detected")
		}
	}
	return nil
}

// newLimit returns a pointer to the parsed quantity, for the emptyDir sizeLimit
// fields (I36 P3, R13). It is a two-statement wrapper so golangci-lint's
// modernize newexpr checker (which flags one-line pointer wrappers) does not
// flag it, while still giving a named, self-documenting helper.

// proxyNdotsOneDNSConfig returns the pod dnsConfig both operator-owned proxy
// pods carry (review P1, R16 D39): ndots:1 so the proxy resolvers send
// absolute names for in-cluster names without search-suffix expansion. With
// the default ndots:5, the first query for a bare single-label name is the
// search-expanded <name>.<ns>.svc.cluster.local form; the KubeArmorPolicy
// allowlist carries the expanded form (EmitModelProxyKubeArmorPolicy) but
// ndots:1 keeps the resolver's primary candidate on the absolute name.
func proxyNdotsOneDNSConfig() *corev1.PodDNSConfig {
	ndotsVal := "1"
	return &corev1.PodDNSConfig{
		Options: []corev1.PodDNSConfigOption{{Name: "ndots", Value: &ndotsVal}},
	}
}

func (r *LoopReconciler) buildProxyPod(loop *coxv1alpha1.Loop, loopName, ns, image string) *corev1.Pod {
	// The Loop's own model proxy (D33): the agent's endpoint and credential
	// Secret, the agent proxy's name and labels.
	return r.buildModelProxyPod(loop, proxyPodName(loopName), ns, proxyLabels(loopName),
		modelEndpointValue(loop), loop.Spec.Agent.EndpointSecretRef, image)
}

// buildModelProxyPod builds the model-proxy pod shape shared by the Loop's
// own proxy (buildProxyPod, D33) and the Judge's proxy (J5b, D132). It reads
// ONLY its parameters for the endpoint and the credential Secret — the
// caller decides which endpoint and which Secret the pod carries, so the
// Judge's proxy can never carry the agent's endpoint or Secret (the label
// trap: the Loop's proxy Service selects proxyLabels, so the Judge's pod
// must NOT carry them or the Loop's Service would route agent calls to the
// Judge's endpoint).
func (r *LoopReconciler) buildModelProxyPod(loop *coxv1alpha1.Loop, podName, ns string, labels map[string]string, endpoint, secretRef, image string) *corev1.Pod {
	loopName := loop.Name
	secretMode := readOnlyMode
	falseP := false
	trueP := true
	readOnlyRootfs := true
	proxyUID := int64(65533)
	proxyGID := int64(65533)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: ns,
			Labels:    labels,
		},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: &falseP,
			DNSConfig:                    proxyNdotsOneDNSConfig(),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsUser:  &proxyUID,
				RunAsGroup: &proxyGID,
			},
			Containers: []corev1.Container{{
				Name:  "proxy",
				Image: image,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:              resource.MustParse("100m"),
						corev1.ResourceMemory:           resource.MustParse("128Mi"),
						corev1.ResourceEphemeralStorage: resource.MustParse("100Mi"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10m"),
						corev1.ResourceMemory: resource.MustParse("32Mi"),
					},
				},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &falseP,
					RunAsNonRoot:             &trueP,
					RunAsUser:                &proxyUID,
					RunAsGroup:               &proxyGID,
					ReadOnlyRootFilesystem:   &readOnlyRootfs,
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
					SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
				// (D33 acceptance) and forwards to MODEL_ENDPOINT. The metering proxy
				// (P2b, ADR-0009) reads the 0444 model-creds Secret at startup and
				// exits 1 if no readable key file is found (the ..data atomic-mount
				// entry is skipped), then forwards to MODEL_ENDPOINT, metering the
				// usage into the proxy-usage emptyDir file and serving it on the usage
				// port (9090).
				Env: []corev1.EnvVar{
					{
						Name:  "MODEL_ENDPOINT",
						Value: endpoint,
					},
					{
						Name:  "MODEL_CRED_FILE",
						Value: "/model-creds/.data/model-key",
					},
					{
						Name:  "PROXY_PORT_USAGE",
						Value: "9090",
					},
					{
						Name:  "PROXY_USAGE_FILE",
						Value: proxyUsageFile,
					},
					{
						Name:  envLoopName,
						Value: loopName,
					},
					{
						Name:  envLoopNS,
						Value: ns,
					},
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: modelCredsVolume, MountPath: "/model-creds", ReadOnly: true},
					// The cumulative usage counter lives here (emptyDir, per-pod);
					// the proxy writes atomically (temp + rename) so a read never
					// sees a torn file. It does NOT carry the credential.
					{Name: proxyUsageVolume, MountPath: "/var/lib/proxy-usage"},
				},
			}},
			Volumes: []corev1.Volume{
				{
					Name: modelCredsVolume,
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName:  secretRef,
							DefaultMode: &secretMode,
						},
					},
				},
				// The cumulative usage counter (P2b, ADR-0009): an emptyDir the proxy
				// writes atomically (temp + rename). Per-pod (a pod recreation
				// starts a fresh boot — the operator treats a new bootID as a fresh
				// start).
				{
					Name: proxyUsageVolume,
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{},
					},
				},
			},
		},
	}
	// fence-wait (D38): the proxy holds the model credential, so nothing in
	// it starts before its own NetworkPolicy is up.
	r.prependFenceWait(&pod.Spec, proxyUID, proxyGID)
	// C2 + D101: the model proxy pod carries the CURRENT Loop node placement
	// (D101: it is Loop-scoped infrastructure — leaving it on the default
	// pool is an invisible surprise). The pod's spec-hash delete+recreate
	// contract (ensureModelProxyPod) covers the placement, so a flag change
	// recreates the pod on the new pool.
	r.applyLoopPlacement(&pod.Spec)
	return pod
}

// proxyPodSpecHash computes a stable hash of the proxy pod's desired spec
// (R15 fix: hash the actual pod spec, not a literal string). The hash is
// stored on the pod as the proxySpecHashAnnotation; on a mismatch the operator
// deletes and recreates the pod (spec.volumes is immutable on a bare Pod).

func proxyPodSpecHash(pod *corev1.Pod) string {
	// Hash the spec only (not the metadata, which includes the annotation we're
	// computing — that would be a circular dependency).
	data, err := json.Marshal(pod.Spec)
	if err != nil {
		// The spec is a Go struct of known types; marshaling should never fail.
		// If it does, return a fixed hash so the pod is never deleted.
		return toolProxyUnhashable
	}
	h := sha256.New()
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func proxyLabels(loopName string) map[string]string {
	return map[string]string{
		policy.ComponentLabelKey: policy.ComponentProxyLabel,
		"coxswain.io/proxy-for":  loopName,
	}
}

// proxyImage returns the model proxy pod image. It is the reconciler's
// ProxyImage field (settable in tests and future slices; a manager flag
// --proxy-image is a candidate for a future C2b), or a working stand-in
// (golang:1.26) when unset. The stand-in has POSIX sh, head, and sleep —
// enough for the D33 kind-run acceptance (the model-creds read + sleep
// infinity).

func proxyPodName(loopName string) string {
	return loopName + proxyPodNameSuffix
}

func proxyServiceName(loopName string) string {
	return fmt.Sprintf(proxyServiceNameFmt, loopName)
}

// proxyServiceURL is the in-cluster Service URL the agent's COX_MODEL_BASE_URL
// points at (D33): http://<loop>-proxy.<namespace>.svc.<clusterDomain>:8080.
// The per-Loop Service identity is also what makes the proxy's activity-audit
// records attributable to the Loop (D35). The cluster domain is the
// reconciler's ClusterDomain field (default cluster.local, R16 I44 item 2).
func (r *LoopReconciler) proxyServiceURL(loopName, namespace string) string {
	return fmt.Sprintf("http://%s.%s.svc.%s:%d", proxyServiceName(loopName), namespace, r.clusterDomain(), proxyPort)
}

// judgeProxyServiceURL is the in-cluster Service URL the Judge's
// COX_JUDGE_BASE_URL points at when the Judge has an endpoint of its own
// (J5b, D132): http://<loop>-jproxy.<namespace>.svc.<clusterDomain>:8080.
// The Judge's proxy pod carries the Judge's labels (judgeProxyLabels), NOT
// proxyLabels, so the Loop's own proxy Service never selects it — the Judge
// call reaches the Judge's own proxy + credential, metered into the Loop's
// totals.
func (r *LoopReconciler) judgeProxyServiceURL(loopName, namespace string) string {
	return fmt.Sprintf("http://%s.%s.svc.%s:%d", judgeProxyName(loopName), namespace, r.clusterDomain(), proxyPort)
}

// egressProxyServiceURL is the in-cluster URL the agent's *_PROXY env vars
// point at (I42d): http://<loop>-egress-proxy.<namespace>.svc.<clusterDomain>:3128.
// The egress proxy enforces the hostname:port allowlist at the HTTP CONNECT / SNI
// / Host layer (ADR-0007); the agent routes external egress through it and
// model calls bypass it via NO_PROXY.
func (r *LoopReconciler) egressProxyServiceURL(loopName, namespace string) string {
	return fmt.Sprintf("http://%s.%s.svc.%s:%d", egressProxyServiceName(loopName), namespace, r.clusterDomain(), egressProxyPort)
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

// toolProxyNetpolPeer returns the agent sandbox NetworkPolicy's egress peer
// for one tool proxy (D41d): a podSelector matching the tool proxy's disjoint
// label set (the tool proxy is a sibling of the agent, not a child of the
// model proxy / egress proxy).
func toolProxyNetpolPeer(loopName, toolName string) networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{
			MatchLabels: toolProxyLabels(loopName, toolName),
		},
	}
}

// Proxy env-var names (the operator's, emitted on the agent + model-proxy +
// workspace-init pods so their HTTP(S) egress routes through the egress proxy
// and the model proxy). goconst: each name appears in several builders.
const (
	envHTTPSProxy    = "HTTPS_PROXY"
	envHttpsProxy    = "https_proxy"
	envHTTPProxy     = "HTTP_PROXY"
	envHttpProxy     = "http_proxy"
	envNoProxy       = "NO_PROXY"
	envNoProxyLower  = "no_proxy"
	envAllProxy      = "ALL_PROXY"
	envAllProxyLower = "all_proxy"
)

// noProxyLocal is the loopback NO_PROXY value (the egress proxy's NO_PROXY
// carries it so a client never proxies to the proxy itself). A constant so
// the egressNOProxy + deliverProxyEnv + verifyProxyEnv call sites do not
// each carry the literal (goconst: three occurrences trips the linter).
const noProxyLocal = "localhost,127.0.0.1"

// ipFamilyPreferDualStack is the k8s-default Service IPFamilyPolicy (valid on
// both single- and dual-stack clusters). A package-level var so the proxy and
// egress proxy Service mutateFuncs can take its address (the constant is not
// addressable). The operator sets it explicitly so a pre-existing (headless)
// Service's apiserver-defaulted IPFamilyPolicy (RequireDualStack, which a
// single-stack cluster rejects) is not inherited into the operator's Update.
var ipFamilyPreferDualStack = corev1.IPFamilyPolicyPreferDualStack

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

// clusterDomain returns the reconciler's cluster domain (default
// policy.DefaultClusterDomain when ClusterDomain is unset, R16 I44 item 2:
// one source of truth for the default).
func (r *LoopReconciler) clusterDomain() string {
	if r.ClusterDomain != "" {
		return r.ClusterDomain
	}
	return policy.DefaultClusterDomain
}

// ProxyServiceFQDN returns the per-Loop proxy Service FQDN the agent resolves
// via DNS to reach the model proxy (D33: <loop>-proxy.<ns>.svc). Built from
// proxyServiceName (the controller's name) — NOT a literal (R16 I44 item 1).
// It is what policy.Translate puts on the agent's DNS allowlist, and is wired
// into the KubeArmorEnforcer at construction (main.go) so the enforcer cannot
// build the FQDN from a literal of its own.
func ProxyServiceFQDN(loopName, namespace string) string {
	return proxyServiceName(loopName) + "." + namespace + ".svc"
}

// EgressProxyServiceFQDN returns the per-Loop egress proxy Service FQDN the
// agent resolves via DNS to reach the egress proxy (I42d:
// <loop>-egress-proxy.<ns>.svc). Built from egressProxyServiceName (the
// controller's name) — NOT a `-egress-proxy.` literal (R16 I44 item 1). It is
// what the agent's DNS allowlist carries so a rename cannot desync the
// allowlist from the URL the agent dials.
func EgressProxyServiceFQDN(loopName, namespace string) string {
	return egressProxyServiceName(loopName) + "." + namespace + ".svc"
}

// ToolProxyServiceFQDN returns the per-Loop tool proxy Service FQDN the agent
// resolves via DNS to reach the tool proxy (D41d: <loop>-tool-<name>.<ns>.svc).
// Built from toolProxyServiceName (the controller's name) — NOT a
// `-tool-` literal (R16 I44 item 1, D41d). It is what the agent's DNS
// allowlist carries so a rename cannot desync the allowlist from the URL the
// agent dials (COX_TOOL_<NAME>_URL).
func ToolProxyServiceFQDN(loopName, namespace, toolName string) string {
	return toolProxyServiceName(loopName, toolName) + "." + namespace + ".svc"
}

// isOperatorProxyEnv reports whether name is one of the operator-owned proxy
// env names (I42d).
func isOperatorProxyEnv(name string) bool {
	_, ok := operatorProxyEnvNames[name]
	return ok
}

// operatorProxyNames returns the uppercase + lowercase forms of each given
// uppercase proxy env name (I42d) — the two forms the operator emits/reserves
// for that name.
func operatorProxyNames(names ...string) []string {
	out := make([]string, 0, len(names)*2)
	for _, n := range names {
		out = append(out, n, strings.ToLower(n))
	}
	return out
}

// proxyLabels is the label set the per-Loop proxy pod carries and the proxy
// Service selects on (D33). The Service selects ONLY these labels, so no other
// pod in the namespace can be reached through <loop>-proxy (D29: this Loop's
// key is only usable by this Loop's agent; D34's NetworkPolicy enforces the
// rest).

const (
	// proxyPodNameSuffix / proxyServiceNameFmt are the per-Loop proxy pod and
	// Service names: <loop>-proxy (one each, owner-referenced to the Loop so
	// both are GC'd with it).
	proxyPodNameSuffix  = "-proxy"
	proxyServiceNameFmt = "%s-proxy"
	// proxySpecHashAnnotation records the hash of the desired proxy pod spec
	// on the pod itself (P2, R15: operator upgrades change the spec; a bare
	// Pod's spec is immutable, so the operator deletes and recreates the pod
	// when the hash mismatches).
	proxySpecHashAnnotation       = "coxswain.io/proxy-spec-hash"
	proxyPort               int32 = 8080
	// proxyUsagePort is the port the metering proxy's operator-only usage
	// endpoint listens on (P2b, ADR-0009). The operator (the controller-manager
	// pod in the operator namespace) reads the cumulative usage from this
	// port; the proxy pod's usage-port ingress is allowed ONLY from the
	// operator namespace / controller-manager (never the agent, which has no
	// SA token).
	proxyUsagePort   int32 = 9090
	proxyUsageVolume       = "proxy-usage"
	proxyUsageFile         = "/var/lib/proxy-usage/usage.json"
	// env name + label constants (goconst: they recur across the proxy pod env,
	// the usage-port netpol ingress, and the operator's usage reader).
	envLoopName        = "LOOP_NAME"
	envLoopNS          = "LOOP_NAMESPACE"
	kubeNSLabelKey     = "kubernetes.io/metadata.name"
	controllerMgrLabel = "controller-manager"
)

// ensureProxyOrCleanup (D33) creates the per-Loop proxy pod + Service when a
// model endpoint is configured, and deletes them when it is not.
func (r *LoopReconciler) ensureProxyOrCleanup(ctx context.Context, loop *coxv1alpha1.Loop) error {
	if loop.Spec.Agent.EndpointSecretRef != "" {
		return r.ensureProxy(ctx, loop)
	}
	return r.cleanupProxy(ctx, loop)
}

// egressProxyPort is the port the egress proxy listens on (3128, the standard
// HTTP CONNECT proxy port).
const egressProxyPort int32 = 3128

// derivedNameFits is the DNS-1035 metadata.name budget a derived object name
// must fit under (Kubernetes rejects anything longer).
const derivedNameBudget = 63

// derivedName returns a DNS-1035 object name for a derived object: the loop
// name plus the given suffix, UNCHANGED when the full name fits the
// derivedNameBudget (every Loop except near-max names — the upgrade must not
// orphan the existing '<loop>-egress-proxy' Deployment/Service/netpol by
// renaming it). Only when the full name would EXCEED the budget (a 55-char
// Loop name + "-egress-proxy" = 69) is the loop name truncated to
// budget-len(suffix)-len(hash)-2 and a 9-char hash of the full loop+suffix
// string appended, so '<prefix>-<hash><suffix>' stays <= 63 and is stable
// (deterministic) across reconciles. The truncation keeps the leading part
// of the name human-readable and the hash makes it unique per Loop.
func derivedName(loopName, suffix string) string {
	if full := loopName + suffix; len(full) <= derivedNameBudget {
		return full
	}
	// Truncate the loop name to leave room for the hash + suffix + the two
	// separators: budget - len(suffix) - 9 (hash) - 1 (the hash's leading -).
	prefixLen := derivedNameBudget - len(suffix) - 9 - 1
	hash := shortHash(loopName + suffix)
	return loopName[:prefixLen] + "-" + hash + suffix
}

// shortHash returns a 9-char lowercase hex SHA-256 prefix of s — stable
// (deterministic) across reconciles and long enough to keep per-Loop names
// unique after truncation.
func shortHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])[:9]
}

// egressProxyPodName returns the egress proxy pod name for a Loop (D20:
// '<loop>-egress-proxy', truncated+hashed only for the near-max names that
// would exceed the 63-char DNS-1035 budget).
func egressProxyPodName(loopName string) string { return derivedName(loopName, "-egress-proxy") }

// mutateEgressProxyService is the mutateFn for the egress proxy Service
// (called by controllerutil.CreateOrUpdate inside ensureEgressProxy). It is a
// named function (not an inline closure) so the F11 spec can call it directly
// on a Service with an apiserver-assigned ClusterIP and assert the operator
// does NOT reset it (the regression that caused the reconcile storm).
//
// F11: it only resets Spec.ClusterIP="" on the CREATE path (the existing
// object has no resourceVersion — CreateOrUpdate loads the existing object
// into svcDesired before calling this, so a create is detected by an empty
// resourceVersion). On the UPDATE path the apiserver-assigned ClusterIP is
// left alone; resetting it to "" would make the before/after objects differ
// (existing has the IP, the desired has ""), so CreateOrUpdate would Update
// the Service on EVERY reconcile, firing the Owns(&Service) watch and
// re-triggering the Loop (a reconcile storm). The operator does NOT manage
// IPFamilyPolicy or IPFamilies (F11): the apiserver defaults them correctly
// for the operator's non-headless (ClusterIP-type) Service. Managing them
// (resetting IPFamilies to nil on every pass, as the pre-F11 code did) made
// the before/after objects differ (the apiserver-defaulted ["IPv4"] vs nil)
// and CreateOrUpdate Update the Service on every reconcile — the F11 storm
// (measured: 140 "op:updated" in 2 min). Removing them from the mutateFn
// stops the storm and avoids the envtest IPv6 error (PreferDualStack +
// ipFamilies=["IPv4"] re-validation on the update path expanded to [IPv4,
// IPv6], invalid in the IPv4-only envtest apiserver).
func mutateEgressProxyService(scheme *runtime.Scheme, loop *coxv1alpha1.Loop, svcDesired *corev1.Service) error {
	svcDesired.Labels = egressProxyLabels(loop.Name)
	svcDesired.Spec.Ports = []corev1.ServicePort{{
		Name:       httpPortName,
		Port:       egressProxyPort,
		TargetPort: intstr.FromInt32(egressProxyPort),
		Protocol:   corev1.ProtocolTCP,
	}}
	svcDesired.Spec.Selector = egressProxyLabels(loop.Name)
	svcDesired.Spec.Type = corev1.ServiceTypeClusterIP
	// F11: reset the fields the operator does NOT manage (ClusterIP, IPFamilyPolicy,
	// IPFamilies) in exactly two cases: (a) the CREATE path (the existing object
	// has no resourceVersion — CreateOrUpdate loads the existing object before
	// calling this mutateFn, so a create is detected by an empty
	// resourceVersion), so a pre-existing (possibly headless) Service does not
	// leak a defaulted ClusterIP or a headless IPFamilyPolicy/IPFamilies into
	// the operator's ClusterIP Service; and (b) the HEADLESS-ADOPTION case (the
	// existing Service has ClusterIP="None" — the D33 pattern: a pre-existing
	// headless Service with the egress-proxy name that the operator adopts by
	// resetting it to a ClusterIP Service; its apiserver-defaulted IPFamilyPolicy
	// may be RequireDualStack, invalid on a single-stack cluster, so it MUST be
	// reset to PreferDualStack on adoption). On the UPDATE path of the operator's
	// OWN (non-headless, ClusterIP-assigned) Service these are left alone: the
	// apiserver-assigned ClusterIP and the apiserver-defaulted IPFamilies (e.g.
	// ["IPv4"]) are already correct, and resetting them would make the
	// before/after objects differ, so CreateOrUpdate would Update the Service on
	// EVERY reconcile, firing the Owns(&Service) watch and re-triggering the
	// Loop (the F11 storm — the real cause, measured on the live kind cluster:
	// the apiserver defaults IPFamilies to ["IPv4"] on the created Service; the
	// pre-F11 code reset it to nil on every pass, so the before/after differed
	// (ipFamilies ["IPv4"] vs nil) and the update fired on every reconcile —
	// 140 "op:updated" in 2 min).
	if svcDesired.ResourceVersion == "" || svcDesired.Spec.ClusterIP == serviceClusterIPNone {
		svcDesired.Spec.ClusterIP = ""
		svcDesired.Spec.IPFamilyPolicy = &ipFamilyPreferDualStack
		svcDesired.Spec.IPFamilies = nil
	}
	return controllerutil.SetControllerReference(loop, svcDesired, scheme)
}

// mutateModelProxyService is the mutateFn for the model proxy Service (D33,
// called by controllerutil.CreateOrUpdate inside ensureProxy). It shares the
// F11 fix with the egress proxy Service: only reset Spec.ClusterIP="" on the
// CREATE path; on the update path the apiserver-assigned ClusterIP is left
// alone so a no-op reconcile is "unchanged" (not "updated" — the storm). The
// operator does NOT manage IPFamilyPolicy or IPFamilies (F11): the apiserver
// defaults them correctly for the operator's non-headless (ClusterIP-type)
// Service. Managing them (resetting IPFamilies to nil on every pass, as the
// pre-F11 code did) made the before/after objects differ and CreateOrUpdate
// Update the Service on every reconcile — the F11 storm (measured: 140
// "op:updated" in 2 min). See mutateEgressProxyService for the full
// rationale.
func mutateModelProxyService(scheme *runtime.Scheme, loop *coxv1alpha1.Loop, svcDesired *corev1.Service) error {
	svcDesired.Labels = proxyLabels(loop.Name)
	svcDesired.Spec.Ports = []corev1.ServicePort{{
		Name:       httpPortName,
		Port:       proxyPort,
		TargetPort: intstr.FromInt32(proxyPort),
		Protocol:   corev1.ProtocolTCP,
	}}
	svcDesired.Spec.Selector = proxyLabels(loop.Name)
	// ClusterIP (the default): no external exposure; only in-cluster callers
	// (the agent, via COX_MODEL_BASE_URL) reach it. D34's NetworkPolicy then
	// restricts who may call it.
	svcDesired.Spec.Type = corev1.ServiceTypeClusterIP
	// F11: reset ClusterIP, IPFamilyPolicy, and IPFamilies in exactly two cases:
	// (a) the CREATE path (the existing object has no resourceVersion), and (b)
	// the HEADLESS-ADOPTION case (the existing Service has ClusterIP="None" — the
	// D33 pattern: a pre-existing headless Service that the operator adopts by
	// resetting it to a ClusterIP Service; its apiserver-defaulted IPFamilyPolicy
	// may be RequireDualStack, invalid on a single-stack cluster, so it MUST be
	// reset to PreferDualStack on adoption). On the UPDATE path of the operator's
	// OWN (non-headless, ClusterIP-assigned) Service these are left alone; resetting
	// them would make the before/after objects differ and CreateOrUpdate would
	// Update the Service on every reconcile (the F11 storm — the real cause,
	// measured: 140 "op:updated" in 2 min, from the IPFamilies reset). See
	// mutateEgressProxyService for the full rationale.
	if svcDesired.ResourceVersion == "" || svcDesired.Spec.ClusterIP == serviceClusterIPNone {
		svcDesired.Spec.ClusterIP = ""
		svcDesired.Spec.IPFamilyPolicy = &ipFamilyPreferDualStack
		svcDesired.Spec.IPFamilies = nil
	}
	return controllerutil.SetControllerReference(loop, svcDesired, scheme)
}

// egressProxyServiceName returns the egress proxy Service name for a Loop.
func egressProxyServiceName(loopName string) string { return derivedName(loopName, "-egress-proxy") }

// egressProxyLabels returns the egress proxy pod + Service labels. These are
// DISJOINT from the model proxy labels (D33) and from the agent pod labels
// (C6b). The egress proxy must NOT carry coxswain.io/loop (the KubeArmorPolicy
// selector) or app.kubernetes.io/component=agent (the agent NetworkPolicy
// selector), or the agent's exec/network rules would bind to the egress proxy
// pod. The egress proxy gets its own component label + egress-proxy-for label.
func egressProxyLabels(loopName string) map[string]string {
	return map[string]string{
		labelAppName:                   "coxswain-egress-proxy",
		"app.kubernetes.io/instance":   loopName,
		policy.ComponentLabelKey:       netpolEgressProxyComponent,
		labelPartOf:                    partOfCoxswain,
		"coxswain.io/egress-proxy-for": loopName,
	}
}

// needsEgressProxy reports whether the egress proxy is required for the gate:
// either the effective policy has network allows, or the effective policy
// could not be read. A read error fails CLOSED (P2 review: err == nil &&
// hasAllows would skip the gate on a transient Get error — with the gate
// skipped and ensureEgressProxy returning the same error, the sandbox could
// be set Running on a later reconcile of the error window). The sandbox gate
// uses this as "require the egress proxy to be Ready"; the error case keeps
// the sandbox Suspended and the reconcile requeues on the error.
func needsEgressProxy(ctx context.Context, r *LoopReconciler, loop *coxv1alpha1.Loop) bool {
	_, hasAllows, err := r.effectivePolicyNetwork(ctx, loop)
	return err != nil || hasAllows
}

// effectivePolicyNetwork returns the union of the network allows across the
// Loop's referenced AgentPolicies (the egress proxy's allowlist, I42b). The
// second return value (hasAllows) is false when there are no network allows
// (the egress proxy is not needed). In learn mode (every referenced policy auditOnly) it is true even with no allows (D110). Errors are returned (never swallowed):
// a missing or unreadable referenced policy makes the egress-proxy gate fail
// closed (P3 review: a second copy of the union that swallowed Get errors
// would create the egress proxy with a nil union if the ordering with
// validateAgentPolicies ever changed).
func (r *LoopReconciler) effectivePolicyNetwork(ctx context.Context, loop *coxv1alpha1.Loop) ([]string, bool, error) {
	union, err := r.effectivePolicy(ctx, loop)
	if err != nil {
		return nil, false, err
	}
	// D110 (P6b-4): learn mode needs the egress proxy even with no network
	// allows — it blocks every host and records the connects suggest learns.
	return union.Network, union.NeedsEgress(), nil
}

// egressProxyImage returns the egress proxy pod image. It is the reconciler's
// EgressProxyImage field (set by the manager's --egress-proxy-image flag, A5),
// or the egress proxy stand-in when unset.
func (r *LoopReconciler) egressProxyImage() string {
	if r.EgressProxyImage != "" {
		return r.EgressProxyImage
	}
	return "coxswain-egress-proxy:standin"
}

// dnsForwarderImage is the per-Loop DNS forwarder pod image (I284 part 2).
// In production the operator passes the operator image (the same image the
// manager, egress proxy and model proxy use — it carries every cmd/ binary
// including dns-forwarder); the container command is the dns-forwarder binary.
// The default (empty) is a stand-in for envtests (envtest does not schedule
// pods, so the stand-in is never actually run).
func (r *LoopReconciler) dnsForwarderImage() string {
	if r.DNSForwarderImage != "" {
		return r.DNSForwarderImage
	}
	return "coxswain-controller:standin"
}

// buildEgressProxyPod builds the egress proxy pod spec (I42b). The pod carries
// the effective policy's network allows as EGRESS_POLICY_JSON, the effective
// policy hash as EGRESS_POLICY_HASH, and the operator's pod/service CIDRs as
// POD_CIDR / SERVICE_CIDR. UID/GID 65534 (nobody); no SA token; no model
// creds; no HTTPS_PROXY / HTTP_PROXY (I42d sets those on the agent container).
func (r *LoopReconciler) buildEgressProxyPod(loopName, ns, image string, networkAllows []string, policyHash string, podCIDR, serviceCIDR string) *corev1.Pod {
	falseP := false
	trueP := true
	readOnlyRootfs := true
	uid := int64(65534)
	gid := int64(65534)

	// Serialize the network allows as a JSON array for the egress proxy.
	policyJSON, _ := json.Marshal(networkAllows)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      egressProxyPodName(loopName),
			Namespace: ns,
			Labels:    egressProxyLabels(loopName),
		},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: &falseP,
			DNSConfig:                    proxyNdotsOneDNSConfig(),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsUser:  &uid,
				RunAsGroup: &gid,
			},
			Containers: []corev1.Container{{
				Name:  netpolEgressProxyComponent,
				Image: image,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:              resource.MustParse("100m"),
						corev1.ResourceMemory:           resource.MustParse("128Mi"),
						corev1.ResourceEphemeralStorage: resource.MustParse("100Mi"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10m"),
						corev1.ResourceMemory: resource.MustParse("32Mi"),
					},
				},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &falseP,
					RunAsNonRoot:             &trueP,
					RunAsUser:                &uid,
					RunAsGroup:               &gid,
					ReadOnlyRootFilesystem:   &readOnlyRootfs,
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
					SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
				Env: []corev1.EnvVar{
					{Name: "EGRESS_POLICY_JSON", Value: string(policyJSON)},
					{Name: "EGRESS_POLICY_HASH", Value: policyHash},
					{Name: envLoopName, Value: loopName},
					{Name: envLoopNS, Value: ns},
					{Name: envPodCIDR, Value: podCIDR},
					{Name: envServiceCIDR, Value: serviceCIDR},
				},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						TCPSocket: &corev1.TCPSocketAction{
							Port: intstr.FromInt32(egressProxyPort),
						},
					},
					InitialDelaySeconds: 1,
					PeriodSeconds:       5,
				},
				LivenessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						TCPSocket: &corev1.TCPSocketAction{
							Port: intstr.FromInt32(egressProxyPort),
						},
					},
					InitialDelaySeconds: 3,
					PeriodSeconds:       10,
				},
			},
			}},
	}
	// fence-wait (D38): the egress proxy's policy is 0.0.0.0/0 minus the
	// carve-outs; nothing in it starts before that policy is up.
	r.prependFenceWait(&pod.Spec, uid, gid)
	// C2 + D101: the egress proxy pod carries the CURRENT Loop node
	// placement (it is Loop-scoped infrastructure, like the model proxy).
	r.applyLoopPlacement(&pod.Spec)
	return pod
}

// egressProxyPodSpecHash computes a stable hash of the egress proxy pod's
// desired spec (D33 pattern: hash the actual pod spec, store as annotation,
// delete+recreate on mismatch).
func egressProxyPodSpecHash(pod *corev1.Pod) string {
	data, err := json.Marshal(pod.Spec)
	if err != nil {
		return "unhashable"
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// ensureEgressProxy creates the egress proxy pod + Service when the effective
// policy has network allows (I42b). No-op when there are no network allows.
// The pod is gated on the D35a pattern: owned by the Loop + Ready.
// workspaceInitNeedsProxy reports whether the first clone of
// spec.workspace.repo must traverse the egress proxy (S6): the repo is set,
// its host is EXTERNAL (repoPeer nil — no expressible NetworkPolicy repo
// rule: an external FQDN or an unmapped bare name), and the first clone is
// still pending (status.baseCommit empty — the <loop>-clone Job's pod is then
// the workspace initialiser; I284 / D146 (a) moved it out of the sandbox pod).
// An in-cluster repo (repoPeer non-nil) uses the direct repo-peer rule and
// never the proxy; a Loop past the first clone (baseCommit pinned) has no
// clone pod and no git egress.
func (r *LoopReconciler) workspaceInitNeedsProxy(loop *coxv1alpha1.Loop) bool {
	return loop.Spec.Workspace.Repo != "" && loop.Status.BaseCommit == "" &&
		repoPeer(loop.Spec.Workspace.Repo, r.serviceNamespaceFromHost) == nil
}

// workspaceInitProxyHost is the repo host to add to the egress proxy's SNI
// allowlist for the workspace init clone (S6): the repo URL's host when the
// init clone traverses the proxy (workspaceInitNeedsProxy); "" otherwise.
// A port-carrying allow (the egress proxy's allow form is host:port, like
// the AgentPolicy network allows) is emitted so the proxy matches the port
// the git client dials (workspaceRepoPort).
func (r *LoopReconciler) workspaceInitProxyHost(loop *coxv1alpha1.Loop) string {
	if !r.workspaceInitNeedsProxy(loop) {
		return ""
	}
	host := workspaceRepoHost(loop.Spec.Workspace.Repo)
	if host == "" {
		return ""
	}
	port := workspaceRepoPort(loop.Spec.Workspace.Repo)
	if port > 0 {
		return fmt.Sprintf("%s:%d", host, port)
	}
	return host
}

// egressProxyGateApplies reports whether the sandbox must wait for the egress
// proxy pod: the effective policy has network allows (needsEgressProxy), or
// ensureEgressProxy creates the proxy for the workspace-init clone.
//
// F70: the workspace-init term is scoped to a clone that will RUN. A restore
// completed for the Loop's current spec target leaves the workspace carrying
// the init marker (a fork's PVC comes from the source's snapshot, so
// /workspace/.coxswain/base-commit is already there and the init script prints
// "workspace already initialised" and exits 0 before any clone). Waiting for
// the proxy in that shape waits for a clone that never happens: on an install
// where the proxy cannot come up (the F56 empty --egress-proxy-image, or a
// broken registry) the fork was held Suspended for ever with no condition
// naming it. The verify/deliver clone-base still traverses the proxy for an
// external repo, so the proxy (and its pod) is still created for a fork; this
// changes only whether the SANDBOX waits for it. The term is the F35
// target-keyed marker, so an unrelated spec edit cannot re-arm the wait.
func (r *LoopReconciler) egressProxyGateApplies(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	if needsEgressProxy(ctx, r, loop) {
		return true
	}
	if !r.workspaceInitProxyCreated(loop) {
		return false
	}
	return !restoreCompletedForSpec(loop)
}

// workspaceInitProxyCreated reports whether ensureEgressProxy adds the
// workspace-init host (and so creates the proxy) for this Loop. The sandbox
// gate and ensureEgressProxy both use it, so the gate can never wait for a
// proxy that is never created (F55 review: a repo URL with an empty host, e.g.
// https://:8080/repo.git, passes admission, has workspaceInitNeedsProxy true
// but no host to allow).
func (r *LoopReconciler) workspaceInitProxyCreated(loop *coxv1alpha1.Loop) bool {
	return r.workspaceInitProxyHost(loop) != ""
}

// verifyProxyHost is the repo host to add to the egress proxy's SNI allowlist
// for the verify Job's clone-base fetch (D61, I42): the repo URL's host:port
// when the verify Job's clone-base traverses the proxy (verifyNeedsProxy — an
// EXTERNAL repo host, github.com, ...). An in-cluster repo (repoPeer non-nil)
// returns "" (the direct repo-peer rule covers it, no proxy hop). It is NOT
// phase-gated (unlike a per-phase gate) so the egress proxy's SNI allowlist —
// and therefore the proxy pod's spec and spec-hash — is STABLE across phase
// transitions (no pod recreation churn): the verify host is the same string
// as the deliver host for the same repo, so it dedupes with deliverEgressProxy
// Hosts in ensureEgressProxy. The port is the repo port (git dials it), so the
// proxy matches the connection.
func (r *LoopReconciler) verifyProxyHost(loop *coxv1alpha1.Loop) string {
	if !r.verifyNeedsProxy(loop) {
		return ""
	}
	host := workspaceRepoHost(loop.Spec.Workspace.Repo)
	if host == "" {
		return ""
	}
	port := workspaceRepoPort(loop.Spec.Workspace.Repo)
	if port > 0 {
		return fmt.Sprintf("%s:%d", host, port)
	}
	return host
}

// egressProxyAllows is the egress proxy's SNI allowlist and whether the proxy
// exists at all: the AgentPolicy network allows plus the external-repo hosts
// of the workspace-init clone, the verify clone-base and the deliver push.
// ensureEgressProxy creates the proxy from it and ensureNetworkPolicy fences
// that proxy from it, so the two can never disagree (homelab run 2026-11-25:
// the netpol used to follow the AgentPolicy allows only, so an external-repo
// Loop with no allows got an egress proxy with NO NetworkPolicy). One read of the referenced
// AgentPolicies for the whole path (P3: no second union that swallows Get
// errors). Fails closed: a transient error propagates and the reconcile
// requeues; it must not be treated as "no allows".
func (r *LoopReconciler) egressProxyAllows(ctx context.Context, loop *coxv1alpha1.Loop) ([]string, bool, error) {
	networkAllows, hasAllows, err := r.effectivePolicyNetwork(ctx, loop)
	if err != nil {
		return nil, false, fmt.Errorf("resolve egress proxy network allows for %s/%s: %w", loop.Namespace, loop.Name, err)
	}
	// S6: the first clone's fetch of an EXTERNAL repo (github.com, ...) also
	// traverses the proxy — I284: in the <loop>-clone Job's pod — so the repo
	// host joins the allowlist even when the AgentPolicy declares no network
	// allows. An in-cluster repo (repoPeer non-nil) keeps the direct repo-peer
	// rule and
	// adds no host.
	if r.workspaceInitProxyCreated(loop) {
		networkAllows = append(networkAllows, r.workspaceInitProxyHost(loop))
		hasAllows = true
	}
	// D61 (I42): the verify Job's clone-base fetch traverses the egress proxy
	// for an EXTERNAL repo host (github.com, ...) — the verify NetworkPolicy
	// allows egress to the egress-proxy pod and the proxy's SNI allowlist must
	// carry the repo host. An in-cluster repo (repoPeer non-nil) keeps the
	// direct repo-peer rule and adds no host.
	if host := r.verifyProxyHost(loop); host != "" {
		networkAllows = append(networkAllows, host)
		hasAllows = true
	}
	// S6 (deliver hosts): the deliver Job's git push + provider API traverse the
	// proxy for an external repo host (github.com, ...). The SNI allowlist must
	// carry the repo host AND api.github.com for a GitHub delivery
	// (deliverAllowlistHosts); an in-cluster repo adds no host (the direct
	// repo-peer rule). A deliver host implies the proxy is needed even when the
	// AgentPolicy declares no network allows (hasAllows). ADR-0014 part 1:
	// these hosts are PHASE-INDEPENDENT (delivered-by-configuration, not
	// deliveryExpected) so the allowlist — and the proxy pod's spec-hash — is
	// stable across the Verifying -> Succeeded flip (no pod recreation churn
	// under the deliver Job; the T-21 finding).
	for _, host := range r.deliverAllowlistHosts(loop) {
		if host != "" {
			networkAllows = append(networkAllows, host)
			hasAllows = true
		}
	}
	// Dedupe the allowlist (order-preserving): the verify + deliver + workspace
	// init hosts can overlap for the same repo (verifyProxyHost and
	// deliverAllowlistHosts both carry github.com:443 for a github.com
	// PullRequest delivery). A duplicate host would change the proxy pod's
	// EGRESS_POLICY_JSON env and spec-hash, churning the pod (spec drift ->
	// delete + recreate) and breaking the S6 "allowlist is exactly {...}" spec
	// (ConsistOf counts elements, so a duplicate trips it). The SNI allowlist
	// is a set — duplicates are semantically identical.
	seen := map[string]bool{}
	uniqueAllows := networkAllows[:0]
	for _, h := range networkAllows {
		if seen[h] {
			continue
		}
		seen[h] = true
		uniqueAllows = append(uniqueAllows, h)
	}
	networkAllows = uniqueAllows
	return networkAllows, hasAllows, nil
}

// egressProxyExpected reports whether the Loop has (or is about to have) an
// egress proxy, so ensureNetworkPolicy fences it. A read error counts as
// expected: fail closed, keep the proxy's NetworkPolicy.
func (r *LoopReconciler) egressProxyExpected(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	_, created, err := r.egressProxyAllows(ctx, loop)
	return err != nil || created
}

func (r *LoopReconciler) ensureEgressProxy(ctx context.Context, loop *coxv1alpha1.Loop) error {
	log := logf.FromContext(ctx)
	networkAllows, hasAllows, err := r.egressProxyAllows(ctx, loop)
	if err != nil {
		return err
	}
	if !hasAllows {
		// No network allows: no egress proxy needed. Clean up if one exists.
		// P3: clear a stale EgressProxyConflict here too — if a foreign pod once
		// held the name and the allows are later removed, the D35b clear below
		// is unreachable on this early return, so the condition would report a
		// conflict that no longer applies. S6 caveat: a pinned baseCommit with
		// an external repo (no init clone) and no delivery keeps the repo
		// host out of the allowlist, so the proxy is cleaned up here.
		if hadEgressConflict(loop) {
			setCondition(loop, "EgressProxyConflict", metav1.ConditionFalse, "Resolved",
				"the egress proxy is no longer required (no network allows)")
		}
		return r.cleanupEgressProxy(ctx, loop)
	}

	ns := loop.Namespace
	loopName := loop.Name

	// --- egress proxy Service ---
	svcDesired := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      egressProxyServiceName(loopName),
			Namespace: ns,
		},
	}
	svcOp, err := controllerutil.CreateOrUpdate(ctx, r.Client, svcDesired, func() error {
		return mutateEgressProxyService(r.Scheme, loop, svcDesired)
	})
	if err != nil {
		return fmt.Errorf("ensure egress proxy service %s/%s: %w", ns, egressProxyServiceName(loopName), err)
	}
	log.V(1).Info("ensured loop egress proxy service", "op", svcOp, "service", egressProxyServiceName(loopName))

	// --- egress proxy pod (Get/create/delete, never Update a Pod spec) ---
	// Compute the effective policy hash for the EGRESS_POLICY_HASH env var.
	policyHash, _, hashErr := r.effectivePolicyHash(ctx, loop)
	if hashErr != nil {
		return fmt.Errorf("compute egress proxy policy hash for %s/%s: %w", ns, loopName, hashErr)
	}
	podDesired := r.buildEgressProxyPod(loopName, ns, r.egressProxyImage(), networkAllows, policyHash, r.PodCIDR, r.ServiceCIDR)
	if ownerErr := controllerutil.SetControllerReference(loop, podDesired, r.Scheme); ownerErr != nil {
		return fmt.Errorf("set owner ref on egress proxy pod %s/%s: %w", ns, egressProxyPodName(loopName), ownerErr)
	}
	egressSpecHash := egressProxyPodSpecHash(podDesired)
	podDesired.Annotations = map[string]string{proxySpecHashAnnotation: egressSpecHash}

	existingPod := &corev1.Pod{}
	err = r.Get(ctx, client.ObjectKey{Namespace: ns, Name: egressProxyPodName(loopName)}, existingPod)
	// EgressProxyConflict (P2 review): a separate condition type from the model
	// proxy's ProxyConflict (D35), so the two proxies never overwrite each
	// other on a Loop that runs both. A foreign <loop>-egress-proxy must not be
	// opened or deleted (I2).
	if err == nil && !metav1.IsControlledBy(existingPod, loop) {
		setCondition(loop, "EgressProxyConflict", metav1.ConditionTrue, "ForeignEgressProxy",
			fmt.Sprintf("foreign egress proxy pod in %s/%s; sandbox held Suspended", ns, egressProxyPodName(loopName)))
		log.Info("egress proxy pod is foreign; setting EgressProxyConflict",
			"egressProxy", egressProxyPodName(loopName), "loop", loopName)
		return nil
	}
	if apierrors.IsNotFound(err) {
		if createErr := r.Create(ctx, podDesired); createErr != nil {
			return fmt.Errorf("create egress proxy pod %s/%s: %w", ns, egressProxyPodName(loopName), createErr)
		}
		log.Info("ensured loop egress proxy (created)",
			"egressProxy", egressProxyPodName(loopName), "namespace", ns, "loop", loopName)
	} else if err != nil {
		return fmt.Errorf("get egress proxy pod %s/%s: %w", ns, egressProxyPodName(loopName), err)
	} else if existingPod.Annotations[proxySpecHashAnnotation] != egressSpecHash {
		// Spec drift: delete and recreate (the Owns(Pod) watch triggers re-reconcile).
		if !metav1.IsControlledBy(existingPod, loop) {
			log.Info("egress proxy pod spec drift detected but pod is not controlled by this Loop; not deleting",
				"egressProxy", egressProxyPodName(loopName), "loop", loopName)
		} else {
			log.Info("egress proxy pod spec drift detected, deleting for recreation",
				"egressProxy", egressProxyPodName(loopName), "loop", loopName)
			if delErr := r.Delete(ctx, existingPod); delErr != nil && !apierrors.IsNotFound(delErr) {
				return fmt.Errorf("delete drifted egress proxy pod %s/%s: %w", ns, egressProxyPodName(loopName), delErr)
			}
		}
		return nil
	}

	// D35b pattern: clear EgressProxyConflict when the controller's own egress
	// proxy is in place (no foreign pod occupies the name). The PolicyRefs
	// guard is unnecessary here: this path only runs with allows, which
	// implies PolicyRefs is non-empty.
	if hadEgressConflict(loop) {
		setCondition(loop, "EgressProxyConflict", metav1.ConditionFalse, "Resolved",
			"the foreign egress proxy pod is gone")
	}

	return nil
}

// hadEgressConflict reports whether the Loop has an active
// EgressProxyConflict=True/ForeignEgressProxy condition.
func hadEgressConflict(loop *coxv1alpha1.Loop) bool {
	for _, c := range loop.Status.Conditions {
		if c.Type == "EgressProxyConflict" && c.Status == metav1.ConditionTrue && c.Reason == "ForeignEgressProxy" {
			return true
		}
	}
	return false
}

// hadNetpolConflict reports whether the Loop has an active
// NetworkPolicyConflict=True/ForeignNetworkPolicy condition (I42c: the
// clearing at the end of ensureNetworkPolicy must only fire when a conflict
// was previously recorded, otherwise it would write a spurious Resolved).
func hadNetpolConflict(loop *coxv1alpha1.Loop) bool {
	for _, c := range loop.Status.Conditions {
		if c.Type == "NetworkPolicyConflict" && c.Status == metav1.ConditionTrue && c.Reason == "ForeignNetworkPolicy" {
			return true
		}
	}
	return false
}

// hadKaptConflict reports whether the Loop has an active
// KubeArmorPolicyConflict=True/ForeignKubeArmorPolicy condition (I42f review
// P2: the clearing after a successful Enforcer.Apply must only fire when a
// conflict was previously recorded, same hadNetpolConflict pattern).
func hadKaptConflict(loop *coxv1alpha1.Loop) bool {
	for _, c := range loop.Status.Conditions {
		if c.Type == "KubeArmorPolicyConflict" && c.Status == metav1.ConditionTrue && c.Reason == "ForeignKubeArmorPolicy" {
			return true
		}
	}
	return false
}

// cleanupEgressProxy deletes the egress proxy pod + Service when the effective
// policy has no network allows (I42b). No-op when they don't exist.
// --- D41c (ADR-0008): tool proxies — one credentialed proxy pod + Service
// per tool in the effective policy union, per Loop. ---

const (
	// toolProxyUID/GID (ADR-0008): distinct from agent 65532, model proxy
	// 65533, egress proxy 65534.
	toolProxyUID int64 = 65535
	toolProxyGID int64 = 65535

	// toolProxyPort is the port the tool proxy listens on (ADR-0008: the
	// generic HTTP tool proxy listens on :8080).
	toolProxyPort int32 = 8080

	// toolProxySpecHashAnnotation records the hash of the desired tool proxy
	// pod spec (D41c: hash the full desired pod spec; on mismatch the pod is
	// deleted and recreated — a bare Pod's spec is immutable, I42b review
	// P3 pattern).
	toolProxySpecHashAnnotation = "coxswain.io/tool-proxy-spec-hash"

	// toolCredsMountPath is where the tool credential Secret is mounted into
	// the tool proxy container ONLY (D41c: <path>/<name>; the agent sandbox
	// pod never carries it — the zero-credential property, ADR-0006/0008).
	toolCredsMountPath = "/tool-cred"

	// toolCredsVolumeName is the tool proxy pod's credential volume name.
	toolCredsVolumeName = "tool-creds"

	// toolProxyForeignReason is the ProxyConflict condition reason a foreign
	// <loop>-tool-<name> pod sets (D41c; distinct from ForeignProxy /
	// ForeignEgressProxy so the three proxies never overwrite each other on
	// one Loop).
	toolProxyForeignReason = "ForeignToolProxy"
)

// toolProxyPodName / toolProxyServiceName return the per-tool proxy names:
// <loop>-tool-<name> (derivedName for the near-max names, like the egress
// proxy). The Service name is stable across pod recreates (the agent's env
// URL depends on it — D41d).
func toolProxyPodName(loopName, toolName string) string {
	return derivedName(loopName, "-tool-"+toolName)
}

func toolProxyServiceName(loopName, toolName string) string {
	return derivedName(loopName, "-tool-"+toolName)
}

// toolProxyLabels returns the tool proxy pod + Service label set. These are
// DISJOINT from the model proxy, the egress proxy and the agent: NO
// coxswain.io/loop (the agent KubeArmorPolicy selector) and NO agent
// component label, so the agent's exec / network / KubeArmor rules never
// bind to a tool proxy pod (same regression guard as D33/I42b spec 7).
const (
	// labelPartOf is the app.kubernetes.io/part-of label key.
	labelPartOf = "app.kubernetes.io/part-of"

	// toolProxyUnhashable is the spec-hash value when the Pod spec is
	// unhashable (should not happen in practice).
	toolProxyUnhashable = "unhashable"

	// envPodCIDR / envServiceCIDR are the env var names for the pod and
	// service CIDRs (used by the egress proxy and tool proxy pods).
	envPodCIDR     = "POD_CIDR"
	envServiceCIDR = "SERVICE_CIDR"
)

const (
	// toolProxyForLabel / toolNameLabel are the tool proxy's identifying
	// labels (D41c). The tool proxy labels are disjoint from the model
	// proxy, egress proxy and agent pods (no coxswain.io/loop, no agent
	// component label).
	toolProxyForLabel = "coxswain.io/tool-proxy-for"
	toolNameLabel     = "coxswain.io/tool"
)

func toolProxyLabels(loopName, toolName string) map[string]string {
	return map[string]string{
		labelAppName:                 "coxswain-tool-proxy",
		"app.kubernetes.io/instance": loopName,
		policy.ComponentLabelKey:     policy.ComponentToolProxyLabel,
		labelPartOf:                  partOfCoxswain,
		toolProxyForLabel:            loopName,
		toolNameLabel:                toolName,
	}
}

// toolProxyImage returns the tool proxy pod image: the reconciler's
// ToolProxyImage field (settable in tests; a manager flag
// --tool-proxy-image is a candidate for a future slice) or the Go dev
// stand-in (golang:1.26) when unset (the cmd/tool-proxy binary is the
// D41a/D41d surface; the D41e kind e2e kind-loads an image under a
// ToolProxyImage override).
// toolProxyImage returns the tool proxy pod image: the reconciler's
// ToolProxyImage field when set, else the local dev stand-in (the same
// pattern as egressProxyImage / proxyImage — the stand-in image is built +
// kind-loaded by the e2e scripts under that tag). The stand-in runs the real
// cmd/tool-proxy binary (rule engine, credential injection, audit), so the
// e2e exercises the real rule engine without a published image.
func (r *LoopReconciler) toolProxyImage() string {
	if r.ToolProxyImage != "" {
		return r.ToolProxyImage
	}
	return "coxswain-tool-proxy:standin"
}

// effectivePolicyTools returns the deduped tool union across the Loop's
// referenced AgentPolicies (D41c): a tool present in ANY referenced policy
// is expected; identical definitions dedup to one (the union is over tools,
// like network / exec / files). Returns (tools, error); error propagates
// (fail-closed: a transient read error must never be treated as "no tools"
// — the gate and the ensure path both fail closed).
// effectivePolicyTools returns the deduped tool union across the Loop's
// referenced policies (P6a: resolved through resolvePolicyRefs so a
// ClusterAgentPolicy ref contributes its tools the same way a namespaced
// AgentPolicy ref does — the single resolver feeds every effective-policy
// read).
func (r *LoopReconciler) effectivePolicyTools(ctx context.Context, loop *coxv1alpha1.Loop) ([]coxv1alpha1.ToolSpec, error) {
	union := make([]coxv1alpha1.ToolSpec, 0)
	res, err := r.resolvePolicyRefs(ctx, loop)
	if err != nil {
		return nil, err
	}
	for i := range res.specs {
		union = append(union, res.specs[i].Tools...)
	}
	return dedupTools(union), nil
}

// dedupTools collapses the tool union: the first occurrence of each name
// wins (identical definitions are the idempotent dedup case; a conflicting
// definition is rejected upstream by validateAgentPolicies — ToolConflict —
// so it never reaches here).
func dedupTools(union []coxv1alpha1.ToolSpec) []coxv1alpha1.ToolSpec {
	seen := make(map[string]bool, len(union))
	out := make([]coxv1alpha1.ToolSpec, 0, len(union))
	for _, t := range union {
		if seen[t.Name] {
			continue
		}
		seen[t.Name] = true
		out = append(out, t)
	}
	return out
}

// conflictingTool names the first tool (by name) whose spec differs across
// the union entries with that name. Empty union / single definitions → ("",
// false).
func conflictingTool(union []coxv1alpha1.ToolSpec) (string, bool) {
	byName := make(map[string][]coxv1alpha1.ToolSpec, len(union))
	for _, t := range union {
		byName[t.Name] = append(byName[t.Name], t)
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	slices.SortFunc(names, func(a, b string) int { return strings.Compare(a, b) })
	for _, n := range names {
		entries := byName[n]
		if len(entries) < 2 {
			continue
		}
		for i := 1; i < len(entries); i++ {
			if !toolSpecEqual(entries[0], entries[i]) {
				return n, true
			}
		}
	}
	return "", false
}

// toolSpecEqual reports whether two tool definitions are identical (same
// upstream, credentialSecretRef, and rules). DeepEqual covers the slice /
// struct fields (D41c: identical definitions dedup, different ones
// conflict).
func toolSpecEqual(a, b coxv1alpha1.ToolSpec) bool {
	return reflect.DeepEqual(a, b)
}

// buildToolProxyPod builds the desired tool proxy pod for one tool (D41c):
// the model proxy pod shape (buildProxyPod) with the D41c differences —
// image from toolProxyImage, UID/GID 65535, the TOOL_* env, the credential
// Secret mounted read-only into THIS container only (when set, /tool-cred/
// <name> mode 0444 + TOOL_CREDENTIAL_FILE), and TCP 8080 liveness /
// readiness. The agent sandbox pod never carries the credential (asserted
// by the envtest spec 3).
func (r *LoopReconciler) buildToolProxyPod(loopName, ns, image string, tool coxv1alpha1.ToolSpec, policyHash, podCIDR, serviceCIDR string) *corev1.Pod {
	falseP := false
	trueP := true
	readOnlyRootfs := true
	uid := toolProxyUID
	gid := toolProxyGID
	secretMode := readOnlyMode

	rulesJSON, _ := json.Marshal(tool.Rules)

	env := []corev1.EnvVar{
		{Name: "TOOL_NAME", Value: tool.Name},
		{Name: "TOOL_UPSTREAM", Value: tool.Upstream},
		{Name: "TOOL_RULES_JSON", Value: string(rulesJSON)},
		{Name: "TOOL_POLICY_HASH", Value: policyHash},
		{Name: envLoopName, Value: loopName},
		{Name: envLoopNS, Value: ns},
		{Name: "POD_CIDR", Value: podCIDR},
		{Name: "SERVICE_CIDR", Value: serviceCIDR},
	}
	var mounts []corev1.VolumeMount
	var volumes []corev1.Volume
	if tool.CredentialSecretRef.Name != "" {
		// The credential Secret is mounted read-only into the tool proxy
		// container ONLY (D41c). The volume projects only the referenced
		// key (Items: [{Key: <ref.key>, Path: "credential"}]) so the proxy
		// sees exactly one file at /tool-cred/credential, never the
		// Secret's other keys. No SubPath: a SubPath on a Secret volume
		// selects an entry INSIDE the volume (whose top level is the
		// keys), so subPath: <secret-name> would mount an empty directory
		// and the proxy would log.Fatalf on a missing credential. The
		// projected-key mount updates on rotation (subPath mounts never
		// do).
		//
		// It is never a volume or env on the sandbox pod (the
		// zero-credential property, ADR-0006/0008 — asserted by the
		// envtest spec 3).
		env = append(env, corev1.EnvVar{
			Name:  "TOOL_CREDENTIAL_FILE",
			Value: toolCredsMountPath + "/credential",
		})
		mounts = append(mounts, corev1.VolumeMount{
			Name:      toolCredsVolumeName,
			MountPath: toolCredsMountPath,
			ReadOnly:  true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: toolCredsVolumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  tool.CredentialSecretRef.Name,
					Items:       []corev1.KeyToPath{{Key: tool.CredentialSecretRef.Key, Path: "credential"}},
					DefaultMode: &secretMode,
				},
			},
		})
	}

	tcpProbe := func() corev1.ProbeHandler {
		return corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(toolProxyPort)}}
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      toolProxyPodName(loopName, tool.Name),
			Namespace: ns,
			Labels:    toolProxyLabels(loopName, tool.Name),
		},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: &falseP,
			DNSConfig:                    proxyNdotsOneDNSConfig(),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsUser:    &uid,
				RunAsGroup:   &gid,
				RunAsNonRoot: &trueP,
			},
			Containers: []corev1.Container{{
				Name:  policy.ComponentToolProxyLabel,
				Image: image,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:              resource.MustParse("100m"),
						corev1.ResourceMemory:           resource.MustParse("128Mi"),
						corev1.ResourceEphemeralStorage: resource.MustParse("100Mi"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10m"),
						corev1.ResourceMemory: resource.MustParse("32Mi"),
					},
				},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &falseP,
					RunAsNonRoot:             &trueP,
					RunAsUser:                &uid,
					RunAsGroup:               &gid,
					ReadOnlyRootFilesystem:   &readOnlyRootfs,
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
					SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
				Env:            env,
				VolumeMounts:   mounts,
				ReadinessProbe: &corev1.Probe{ProbeHandler: tcpProbe(), InitialDelaySeconds: 1, PeriodSeconds: 5},
				LivenessProbe:  &corev1.Probe{ProbeHandler: tcpProbe(), InitialDelaySeconds: 3, PeriodSeconds: 10},
			}},
			Volumes: volumes,
		},
	}
	// fence-wait (D38): the tool proxy holds the tool credential and its
	// policy is 0.0.0.0/0 minus the carve-outs; nothing in it starts before
	// that policy is up.
	r.prependFenceWait(&pod.Spec, uid, gid)
	// C2 + D101: the tool proxy pod carries the CURRENT Loop node placement
	// (it is Loop-scoped infrastructure, like the model proxy).
	r.applyLoopPlacement(&pod.Spec)
	return pod
}

// toolProxyPodSpecHash computes a stable hash of the tool proxy pod's desired
// spec (D41c: hash the full desired pod spec, the proxyPodSpecHash pattern).
func toolProxyPodSpecHash(pod *corev1.Pod) string {
	data, err := json.Marshal(pod.Spec)
	if err != nil {
		return "unhashable"
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// hasToolConflict reports whether the Loop has an active
// ProxyConflict=True/ForeignToolProxy condition (the hadEgressConflict
// pattern: the clear at the end of ensureToolProxies must only fire when a
// conflict was previously recorded).
func hasToolConflict(loop *coxv1alpha1.Loop) bool {
	for _, c := range loop.Status.Conditions {
		if c.Type == "ProxyConflict" && c.Status == metav1.ConditionTrue && c.Reason == toolProxyForeignReason {
			return true
		}
	}
	return false
}

// needsToolProxy reports whether the tool-proxy sandbox gate must hold:
// the effective policy has ≥1 tool, OR the effective policy could not be
// read (fail-closed, the needsEgressProxy pattern — a read error must never
// skip the gate). A transient read error keeps the sandbox Suspended and the
// reconcile requeues on the error.
func needsToolProxy(ctx context.Context, r *LoopReconciler, loop *coxv1alpha1.Loop) bool {
	tools, err := r.effectivePolicyTools(ctx, loop)
	return err != nil || len(tools) > 0
}

// ensureToolProxies provisions, gates and drift-corrects one tool proxy pod
// + Service per tool in the effective policy union (D41c). It is
// ensureProxy/ensureEgressProxy with the tool loop: Service per tool (stable
// name, owned by the Loop), pod per tool (Get/create/delete — never Update a
// bare Pod's spec), the ProxyConflict/ForeignToolProxy foreign-object gate
// (the foreign pod is NOT deleted, I2), the spec-hash drift annotation
// (delete-and-recreate), and cleanup of tools no longer in the union.
func (r *LoopReconciler) ensureToolProxies(ctx context.Context, loop *coxv1alpha1.Loop) error {
	log := logf.FromContext(ctx)
	ns := loop.Namespace
	loopName := loop.Name

	// One read of the referenced AgentPolicies (fail-closed: a transient
	// error propagates — it must not be treated as "no tools", which would
	// clean up live proxies).
	tools, err := r.effectivePolicyTools(ctx, loop)
	if err != nil {
		return fmt.Errorf("resolve tool union for %s/%s: %w", ns, loopName, err)
	}
	if len(tools) == 0 {
		// No tools: clean up any existing tool proxies (D41c cleanup
		// direction) and clear a stale conflict (the hadEgressConflict
		// pattern: the ensure-path clear is unreachable on this early
		// return, so a stale ForeignToolProxy would outlive the tools).
		if err := r.cleanupToolProxies(ctx, loop); err != nil {
			return err
		}
		if hasToolConflict(loop) {
			setCondition(loop, "ProxyConflict", metav1.ConditionFalse, "Resolved",
				"no tool proxies are required (no tools in the effective policy)")
		}
		return nil
	}

	// The tool proxy's TOOL_POLICY_HASH env (the effective policy hash,
	// ADR-0008: a record is attributable to the exact policy generation).
	policyHash, _, hashErr := r.effectivePolicyHash(ctx, loop)
	if hashErr != nil {
		return fmt.Errorf("compute tool proxy policy hash for %s/%s: %w", ns, loopName, hashErr)
	}

	expected := make(map[string]bool, len(tools))
	for _, tool := range tools {
		expected[tool.Name] = true

		// --- tool proxy Service (stable name: the agent's env URL depends on
		// it, D41d) ---
		svcDesired := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
			Name:      toolProxyServiceName(loopName, tool.Name),
			Namespace: ns,
		}}
		svcOp, svcErr := controllerutil.CreateOrUpdate(ctx, r.Client, svcDesired, func() error {
			svcDesired.Labels = toolProxyLabels(loopName, tool.Name)
			svcDesired.Spec.Ports = []corev1.ServicePort{{
				Name:       httpPortName,
				Port:       toolProxyPort,
				TargetPort: intstr.FromInt32(toolProxyPort),
				Protocol:   corev1.ProtocolTCP,
			}}
			svcDesired.Spec.Selector = toolProxyLabels(loopName, tool.Name)
			svcDesired.Spec.Type = corev1.ServiceTypeClusterIP
			return controllerutil.SetControllerReference(loop, svcDesired, r.Scheme)
		})
		if svcErr != nil {
			return fmt.Errorf("ensure tool proxy service %s/%s: %w", ns, toolProxyServiceName(loopName, tool.Name), svcErr)
		}
		log.V(1).Info("ensured loop tool proxy service", "op", svcOp, "service", toolProxyServiceName(loopName, tool.Name), "tool", tool.Name)

		// --- tool proxy pod (Get/create/delete, never Update a Pod spec) ---
		podDesired := r.buildToolProxyPod(loopName, ns, r.toolProxyImage(), tool, policyHash, r.PodCIDR, r.ServiceCIDR)
		if ownerErr := controllerutil.SetControllerReference(loop, podDesired, r.Scheme); ownerErr != nil {
			return fmt.Errorf("set owner ref on tool proxy pod %s/%s: %w", ns, toolProxyPodName(loopName, tool.Name), ownerErr)
		}
		toolSpecHash := toolProxyPodSpecHash(podDesired)
		podDesired.Annotations = map[string]string{toolProxySpecHashAnnotation: toolSpecHash}

		existingPod := &corev1.Pod{}
		perr := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: toolProxyPodName(loopName, tool.Name)}, existingPod)
		// Foreign-object gate (D41c, I2): a pod named <loop>-tool-<name> not
		// controlled by the Loop → ProxyConflict=True/ForeignToolProxy. It is
		// NOT deleted; the owned+Ready gate in ensureSandbox holds the
		// sandbox Suspended.
		if perr == nil && !metav1.IsControlledBy(existingPod, loop) {
			setCondition(loop, "ProxyConflict", metav1.ConditionTrue, toolProxyForeignReason,
				fmt.Sprintf("foreign tool proxy pod in %s/%s; sandbox held Suspended", ns, toolProxyPodName(loopName, tool.Name)))
			log.Info("tool proxy pod is foreign; setting ProxyConflict",
				"toolProxy", toolProxyPodName(loopName, tool.Name), "loop", loopName)
			continue
		}
		if apierrors.IsNotFound(perr) {
			if createErr := r.Create(ctx, podDesired); createErr != nil {
				return fmt.Errorf("create tool proxy pod %s/%s: %w", ns, toolProxyPodName(loopName, tool.Name), createErr)
			}
			log.Info("ensured loop tool proxy (created)",
				"toolProxy", toolProxyPodName(loopName, tool.Name), "namespace", ns, "loop", loopName, "tool", tool.Name)
			continue
		}
		if perr != nil {
			return fmt.Errorf("get tool proxy pod %s/%s: %w", ns, toolProxyPodName(loopName, tool.Name), perr)
		}
		// Owned pod: the spec-hash drift annotation drives delete-and-recreate
		// (D41c; the Service name stays stable).
		if existingPod.Annotations[toolProxySpecHashAnnotation] != toolSpecHash {
			log.Info("tool proxy pod spec drift detected, deleting for recreation",
				"toolProxy", toolProxyPodName(loopName, tool.Name), "loop", loopName, "tool", tool.Name)
			if delErr := r.Delete(ctx, existingPod); delErr != nil && !apierrors.IsNotFound(delErr) {
				return fmt.Errorf("delete drifted tool proxy pod %s/%s: %w", ns, toolProxyPodName(loopName, tool.Name), delErr)
			}
			// The Owns(Pod) watch re-reconciles and creates the new pod.
			continue
		}
		log.V(1).Info("ensured loop tool proxy (no change)", "toolProxy", toolProxyPodName(loopName, tool.Name), "tool", tool.Name)
	}

	// Cleanup: tools no longer in the union (D41c). The agent env/netpol
	// entries (D41d/D41e) follow via their own gates next reconcile.
	if err := r.cleanupStaleToolProxies(ctx, loop, expected); err != nil {
		return err
	}

	// Clear the conflict when no foreign tool proxy pod occupies any expected
	// name (the hadEgressConflict pattern).
	if hasToolConflict(loop) {
		foreign := false
		for name := range expected {
			pod := &corev1.Pod{}
			if gerr := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: toolProxyPodName(loopName, name)}, pod); gerr == nil && !metav1.IsControlledBy(pod, loop) {
				foreign = true
				break
			}
		}
		if !foreign {
			setCondition(loop, "ProxyConflict", metav1.ConditionFalse, "Resolved",
				"the foreign tool proxy pod is gone")
		}
	}
	return nil
}

// cleanupToolProxies deletes every <loop>-tool-* pod + Service owned by the
// Loop (D41c cleanup: the effective policy has no tools). Foreign objects are
// never deleted (I2).
func (r *LoopReconciler) cleanupToolProxies(ctx context.Context, loop *coxv1alpha1.Loop) error {
	log := logf.FromContext(ctx)
	ns := loop.Namespace

	// Discover by the tool proxy labels (not by name: the tool set is not
	// known here — list the namespace-scoped Pods/Services the operator
	// owns for this Loop). A List error on a SCOPED (namespace) cache (the
	// podBlindClient envtest behaviour, the S4 spec) leaves the List empty
	// (nothing to clean up this pass) instead of erroring — the controller's
	// real cache (a namespaced cache from the manager) lists fine; the
	// reconcile continues. The gate still holds on the owned+Ready check
	// (which uses Gets, not Lists), so a missing cache never skips a gate.
	listOwned := func(list client.ObjectList) {
		if err := r.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{
			toolProxyForLabel: loop.Name,
		}); err != nil {
			log.Error(err, "list tool proxy objects; continuing (nothing cleaned up this pass)", "namespace", ns, "loop", loop.Name)
			return
		}
	}
	pods := &corev1.PodList{}
	listOwned(pods)
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !metav1.IsControlledBy(pod, loop) {
			continue
		}
		if delErr := r.Delete(ctx, pod); delErr != nil && !apierrors.IsNotFound(delErr) {
			return fmt.Errorf("delete tool proxy pod %s/%s: %w", ns, pod.Name, delErr)
		}
		log.Info("cleaned up tool proxy pod (no tools in the effective policy)",
			"toolProxy", pod.Name, "loop", loop.Name)
	}

	svcs := &corev1.ServiceList{}
	listOwned(svcs)
	for i := range svcs.Items {
		svc := &svcs.Items[i]
		if !metav1.IsControlledBy(svc, loop) {
			continue
		}
		if delErr := r.Delete(ctx, svc); delErr != nil && !apierrors.IsNotFound(delErr) {
			return fmt.Errorf("delete tool proxy service %s/%s: %w", ns, svc.Name, delErr)
		}
		log.Info("cleaned up tool proxy service (no tools in the effective policy)",
			"toolProxy", svc.Name, "loop", loop.Name)
	}
	return nil
}

// cleanupStaleToolProxies deletes the tool proxy pod + Service for each tool
// name the operator previously owned that is NO LONGER in the effective
// union (D41c cleanup). Expected names are left alone. A List error on a
// SCOPED (namespace) cache (the podBlindClient envtest behaviour, the S4
// spec) leaves the List empty (nothing to clean up this pass) instead of
// erroring — the controller's real cache (a namespaced cache from the
// manager) lists fine; the reconcile continues. The gate still holds on
// the owned+Ready check (which uses Gets, not Lists), so a missing cache
// never skips a gate.
func (r *LoopReconciler) cleanupStaleToolProxies(ctx context.Context, loop *coxv1alpha1.Loop, expected map[string]bool) error {
	log := logf.FromContext(ctx)
	ns := loop.Namespace

	listOwned := func(list client.ObjectList) {
		if err := r.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{
			toolProxyForLabel: loop.Name,
		}); err != nil {
			log.Error(err, "list tool proxy objects; continuing (nothing cleaned up this pass)", "namespace", ns, "loop", loop.Name)
			return
		}
	}
	pods := &corev1.PodList{}
	listOwned(pods)
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !metav1.IsControlledBy(pod, loop) {
			continue
		}
		toolName := pod.Labels[toolNameLabel]
		if toolName == "" || expected[toolName] {
			continue
		}
		if delErr := r.Delete(ctx, pod); delErr != nil && !apierrors.IsNotFound(delErr) {
			return fmt.Errorf("delete stale tool proxy pod %s/%s: %w", ns, pod.Name, delErr)
		}
		log.Info("cleaned up stale tool proxy pod (tool removed from the effective policy)",
			"toolProxy", pod.Name, "loop", loop.Name)
	}

	svcs := &corev1.ServiceList{}
	listOwned(svcs)
	for i := range svcs.Items {
		svc := &svcs.Items[i]
		if svc.Labels[toolNameLabel] == "" || expected[svc.Labels[toolNameLabel]] || !metav1.IsControlledBy(svc, loop) {
			continue
		}
		if delErr := r.Delete(ctx, svc); delErr != nil && !apierrors.IsNotFound(delErr) {
			return fmt.Errorf("delete stale tool proxy service %s/%s: %w", ns, svc.Name, delErr)
		}
		log.Info("cleaned up stale tool proxy service (tool removed from the effective policy)",
			"toolProxy", svc.Name, "loop", loop.Name)
	}
	return nil
}

// toolProxyGatesSuspended (D41c owned+Ready gate, the D35a pattern) reports
// whether the sandbox must be held Suspended because a tool proxy is
// expected but not (owned + Ready). Transient read errors fail CLOSED (the
// gate holds; the reconcile requeues) — they never skip the gate.
func (r *LoopReconciler) toolProxyGatesSuspended(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	tools, err := r.effectivePolicyTools(ctx, loop)
	if err != nil || len(tools) == 0 {
		return err != nil // read error → fail closed; no tools → no gate
	}
	for _, tool := range tools {
		pod := &corev1.Pod{}
		if gerr := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: toolProxyPodName(loop.Name, tool.Name)}, pod); gerr != nil {
			// Absent or unreadable: not Ready → the gate holds.
			return true
		}
		if !metav1.IsControlledBy(pod, loop) || !isPodReady(pod) {
			return true
		}
	}
	return false
}

func (r *LoopReconciler) cleanupEgressProxy(ctx context.Context, loop *coxv1alpha1.Loop) error {
	log := logf.FromContext(ctx)
	ns := loop.Namespace
	loopName := loop.Name

	// Delete the pod if it exists and is owned by the Loop.
	pod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: egressProxyPodName(loopName)}, pod); err == nil {
		if metav1.IsControlledBy(pod, loop) {
			if delErr := r.Delete(ctx, pod); delErr != nil && !apierrors.IsNotFound(delErr) {
				return fmt.Errorf("delete egress proxy pod %s/%s: %w", ns, egressProxyPodName(loopName), delErr)
			}
			log.Info("cleaned up egress proxy pod (no network allows)",
				"egressProxy", egressProxyPodName(loopName), "loop", loopName)
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get egress proxy pod %s/%s: %w", ns, egressProxyPodName(loopName), err)
	}

	// Delete the Service if it exists and is owned by the Loop.
	svc := &corev1.Service{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: egressProxyServiceName(loopName)}, svc); err == nil {
		if metav1.IsControlledBy(svc, loop) {
			if delErr := r.Delete(ctx, svc); delErr != nil && !apierrors.IsNotFound(delErr) {
				return fmt.Errorf("delete egress proxy service %s/%s: %w", ns, egressProxyServiceName(loopName), delErr)
			}
			log.Info("cleaned up egress proxy service (no network allows)",
				"egressProxy", egressProxyServiceName(loopName), "loop", loopName)
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get egress proxy service %s/%s: %w", ns, egressProxyServiceName(loopName), err)
	}
	return nil
}

// modelProxyEgress is the agent's egress rule to the model proxy (F42): it
// exists only when there is a model proxy (spec.agent.endpointSecretRef set).
// The returned slice is non-nil either way.
func modelProxyEgress(loop *coxv1alpha1.Loop, proxyPeer networkingv1.NetworkPolicyPeer) []networkingv1.NetworkPolicyEgressRule {
	rules := []networkingv1.NetworkPolicyEgressRule{}
	if loop.Spec.Agent.EndpointSecretRef != "" {
		rules = append(rules, networkingv1.NetworkPolicyEgressRule{
			To:    []networkingv1.NetworkPolicyPeer{proxyPeer},
			Ports: []networkingv1.NetworkPolicyPort{{Port: intstrPtr32(8080), Protocol: new(corev1.ProtocolTCP)}},
		})
	}
	return rules
}

func (r *LoopReconciler) ensureNetworkPolicy(ctx context.Context, loop *coxv1alpha1.Loop) error {
	ns := loop.Namespace
	loopName := loop.Name
	agentLabels := agentPodLabels(loopName)
	proxyL := proxyLabels(loopName)
	egressProxyL := egressProxyLabels(loopName)
	proxyPeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: proxyL},
	}
	egressProxyPeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: egressProxyL},
	}
	agentPeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: agentLabels},
	}
	// F8 (dogfood 2 finding): the verify and deliver Job pods ALSO traverse the
	// egress proxy (D61, I42d: the clone-base init container fetches an external
	// repo through the proxy). Their labels are coxswain.io/verify-for=<loop> /
	// coxswain.io/deliver-for=<loop> (they carry NO app.kubernetes.io/component
	// = agent label), so the agent-only ingress peer above does not admit them
	// and the proxy times out the clone-base fetch (the F8 dogfood: verify stuck
	// in Verifying, clone-base exit 128). Admit the verify + deliver pods (by
	// their for-label) so the proxy can accept their traffic. (The D61 proof
	// passed only because the D61 VM's egress proxy netpol did not apply the
	// agent-only ingress restriction to the verify pod in the same way the
	// kind-coxswain-snap build does; the agent-only peer is the defect.)
	verifyPeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{verifyForLabel: loopName}},
	}
	deliverPeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{deliverForLabel: loopName}},
	}
	// I284 / D146 (a): the clone Job's pod ALSO traverses the egress proxy
	// (an external repo's first clone fetches through it — the same F8 shape
	// as the verify/deliver pods above). Its label is
	// coxswain.io/clone-for=<loop>; without this peer the proxy times out
	// the clone fetch.
	clonePeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{cloneForLabel: loopName}},
	}
	// P5c (R31 kind finding): the memory-writer Job's curator call goes to
	// this SAME model proxy pod (its egress netpol allows the proxy pod,
	// loop_memory_writer_job.go), so the proxy's INGRESS must admit the
	// writer pod too. The writer pod carries coxswain.io/memory-write-for=
	// <loop> (memoryWriterJobLabels), which matches neither the agent peer
	// (app.kubernetes.io/component=agent) nor the loop label alone (the
	// writer pod's full label set is the memory-write-for label). Without
	// this peer the curator call times out at the proxy and every lesson
	// is dropped with "curator unavailable" (the kind evidence:
	// .samples/p5c-kind/memory-writer-logs.txt).
	memoryWriterPeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{memoryWriteForLabelKey: loopName}},
	}
	// J1d (#467 kind proof): the Judge Job's verdict call goes to this SAME
	// model proxy pod (its egress netpol allows the proxy pod,
	// loop_judge_job.go), so the proxy's INGRESS must admit the judge pod
	// too — the P5c defect for the memory writer, same shape. The judge pod
	// carries coxswain.io/judge-for=<loop> (judgeJobLabels), which matches
	// neither the agent peer (app.kubernetes.io/component=agent) nor the
	// memory-writer peer. Without this peer the judge call times out at the
	// proxy and every verdict is recorded JudgeUnavailable (the kind
	// evidence: the termmsg "call failed: Post … context deadline
	// exceeded").
	judgePeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{judgeForLabel: loopName}},
	}
	// I42c: the agent's egress to the egress proxy is expected only when the
	// egress proxy is expected (network allows present); with no network
	// allows the agent's egress stays model-proxy + DNS (D34).
	egressExpected := needsEgressProxy(ctx, r, loop)
	agentEgress := modelProxyEgress(loop, proxyPeer)
	if egressExpected {
		agentEgress = append(agentEgress, networkingv1.NetworkPolicyEgressRule{
			To:    []networkingv1.NetworkPolicyPeer{egressProxyPeer},
			Ports: []networkingv1.NetworkPolicyPort{{Port: intstrPtr32(egressProxyPort), Protocol: new(corev1.ProtocolTCP)}},
		})
	}
	// I284 part 2 / D146 (a) routing: the agent's DNS egress goes to the
	// per-Loop forwarder (not the direct kube-dns path — the forwarder's
	// netpol fence blocks the direct route; the forwarder records every query
	// and forwards to the cluster DNS). The forwarder pod is in the same
	// namespace as the agent; the podSelector selects it by component + the
	// per-Loop for-label.
	dnsForwarderPeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{
				policy.ComponentLabelKey: dnsForwarderComponent,
				alerts.DNSForwarderLabel: loopName,
			},
		},
	}
	// The forwarder peer gets the forwarder POD port (5353), not the service
	// port (53): NetworkPolicy is evaluated on the post-DNAT tuple — the
	// sandbox resolves via the forwarder Service (ClusterIP:53) and kube-proxy
	// rewrites it to the pod's 5353 before Calico's policy sees the packet.
	// A 53 rule here matches nothing and drops every DNS query (the kind
	// run showed the agent pod's egress chain dropping them all).
	agentEgress = append(agentEgress, networkingv1.NetworkPolicyEgressRule{
		To:    []networkingv1.NetworkPolicyPeer{dnsForwarderPeer},
		Ports: dnsForwarderIngressPorts(),
	})
	// I284 / D146 (a): the first clone no longer runs in this pod (it used to
	// be the init-workspace init container, whose repo egress rule was
	// pod-wide — the agent container could reach the repo host for the whole
	// Loop's life). The clone now runs in the dedicated operator-owned Job
	// <loop>-clone, which carries the repo egress in ITS OWN netpol
	// (<loop>-clone-netpol, ensureCloneNetworkPolicy): this policy has NO
	// repo rule, for any repo shape (docs/I284A-CLONE-JOB.md).

	// D41d: the agent's egress to the tool proxies (one egress rule per tool
	// in the effective policy, port 8080 TCP to the tool proxy's disjoint
	// label set). No tools -> no extra egress rule.
	if ep, err := r.effectivePolicy(ctx, loop); err == nil && len(ep.Tools) > 0 {
		for _, t := range ep.Tools {
			agentEgress = append(agentEgress, networkingv1.NetworkPolicyEgressRule{
				To:    []networkingv1.NetworkPolicyPeer{toolProxyNetpolPeer(loop.Name, t.Name)},
				Ports: []networkingv1.NetworkPolicyPort{{Port: intstrPtr32(toolProxyPort), Protocol: new(corev1.ProtocolTCP)}},
			})
		}
	}

	// Agent pod NetworkPolicy: ingress deny-all (P1-2: R13 says "Ingress:
	// none" — the agent pod must be unreachable from every other pod,
	// including other Loops' agents), egress to this Loop's proxy + DNS.
	//
	// P2 (R17 R18): the AgentPolicy `network` allows are NOT translated
	// into egress rules. The naive port-only approach is rejected (I42,
	// docs/REVIEW-PHASE1-R14.md): a port-only rule is "any host on that
	// port," which is the exfiltration path. I42 is resolved by an
	// operator-owned per-Loop egress proxy that enforces the hostname:port
	// allowlist at the HTTP CONNECT / SNI / Host layer (ADR-0007, "I42
	// resolution"). Until that slice lands, agent egress stays proxy + DNS
	// (fail-closed).
	// I42c review P2 (round 2): a FOREIGN NetworkPolicy of the same name is
	// never overwritten. A conflict (errForeignNetpol from createOrUpdateNP)
	// sets NetworkPolicyConflict=True/ForeignNetworkPolicy and holds the
	// sandbox Suspended (fail-closed: the agent's netpol may not be the one
	// the operator built). Reconcile does not error-loop: the sandbox gate in
	// ensureSandbox (order-independent, round 3) is what actually holds it
	// Suspended across reconciles; a non-conflict error below still returns
	// and requeues.
	var foreignConflict bool
	mapForeign := func(npName string, err error) error {
		if !errors.Is(err, errForeignNetpol) {
			return err
		}
		foreignConflict = true
		setCondition(loop, "NetworkPolicyConflict", metav1.ConditionTrue, "ForeignNetworkPolicy",
			"NetworkPolicy "+npName+" exists but is not controlled by this Loop; left untouched")
		return nil
	}

	agentNP := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      loopName + "-agent-netpol",
			Namespace: ns,
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: agentLabels},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{},
			Egress:      agentEgress,
		},
	}
	if _, err := r.createOrUpdateNP(ctx, loop, agentNP); err != nil {
		if merr := mapForeign(agentNP.Name, err); merr != nil {
			return merr
		}
	}

	// Proxy pod NetworkPolicy: ingress from this Loop's agent on 8080, PLUS the
	// operator (controller-manager in the operator namespace) on the usage port
	// (9090, P2b, ADR-0009), egress to the model endpoint peer + cluster DNS.
	// The usage-port ingress is allowed ONLY from the operator namespace /
	// controller-manager — NEVER the agent (which has no SA token). If the
	// operator namespace is unset (tests) the usage ingress rule is omitted
	// (fail-closed: the usage endpoint is unreachable rather than wide-open).
	proxyNP := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      loopName + "-proxy-netpol",
			Namespace: ns,
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: proxyL},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{
					// The model proxy admits the Loop's agent, the memory-writer
					// Job's curator call, AND the Judge Job's verdict call on
					// 8080 (each of their only network calls is a POST to this
					// proxy; F8 admits the verify + deliver pods to the egress
					// proxy above, not this proxy).
					From:  []networkingv1.NetworkPolicyPeer{agentPeer, memoryWriterPeer, judgePeer},
					Ports: []networkingv1.NetworkPolicyPort{{Port: intstrPtr32(8080), Protocol: new(corev1.ProtocolTCP)}},
				},
			},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{
					To:    []networkingv1.NetworkPolicyPeer{dnsPeer()},
					Ports: dnsPorts(),
				},
			},
		},
	}
	// P2b (ADR-0009): the operator reads the cumulative usage from the proxy's
	// usage port. The source is the operator namespace + the controller-manager
	// pod (label control-plane=controller-manager). Fail-closed: with no
	// operator namespace the rule is omitted (the usage endpoint stays
	// unreachable rather than wide-open).
	if r.OperatorNamespace != "" {
		operatorPeer := networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{kubeNSLabelKey: r.OperatorNamespace},
			},
			PodSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"control-plane": controllerMgrLabel},
			},
		}
		proxyNP.Spec.Ingress = append(proxyNP.Spec.Ingress, networkingv1.NetworkPolicyIngressRule{
			From:  []networkingv1.NetworkPolicyPeer{operatorPeer},
			Ports: []networkingv1.NetworkPolicyPort{{Port: intstrPtr32(proxyUsagePort), Protocol: new(corev1.ProtocolTCP)}},
		})
	}
	// P2 (R16 review): the model endpoint is a non-secret Loop spec field
	// (agent.modelEndpoint), not read from the Secret (which would require
	// cluster-wide secrets RBAC and a cluster-wide Secret informer).
	if loop.Spec.Agent.ModelEndpoint != "" {
		if peer := modelPeer(loop.Spec.Agent.ModelEndpoint, r.serviceNamespaceFromHost); peer != nil {
			port := intstrPtr32(int32(modelEndpointPort(loop.Spec.Agent.ModelEndpoint)))
			proxyNP.Spec.Egress = append(proxyNP.Spec.Egress, networkingv1.NetworkPolicyEgressRule{
				To:    []networkingv1.NetworkPolicyPeer{*peer},
				Ports: []networkingv1.NetworkPolicyPort{{Port: port, Protocol: new(corev1.ProtocolTCP)}},
			})
		}
	}
	if _, err := r.createOrUpdateNP(ctx, loop, proxyNP); err != nil {
		if merr := mapForeign(proxyNP.Name, err); merr != nil {
			return merr
		}
	}

	// I42c: the egress proxy NetworkPolicy exists whenever the egress
	// proxy does (egressProxyAllows, the same union ensureEgressProxy creates
	// the proxy from: AgentPolicy allows OR an external-repo clone/verify/
	// deliver host). A read error fails closed: the netpol is kept (a policy
	// for a pod that is not there is harmless; a proxy with no policy is
	// unfenced). Ingress: only from this Loop's agent and Job pods on 3128.
	// Egress: the external world with carve-outs (the proxy dials any port the
	// allow specifies; the application layer enforces the port) + DNS.
	egressProxyFenced := r.egressProxyExpected(ctx, loop)
	if egressProxyFenced {
		egressProxyNP := &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      loopName + "-egress-proxy-netpol",
				Namespace: ns,
			},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: egressProxyL},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
				Ingress: []networkingv1.NetworkPolicyIngressRule{
					{
						// F8 (dogfood 2 finding): admit the agent AND the verify/deliver
						// Job pods (the latter also traverse the proxy, D61/I42d).
						// The agent-only peer blocked the verify clone-base fetch (the F8
						// dogfood: verify stuck in Verifying, clone-base exit 128).
						// I284: the clone Job's pod too (the first clone's external fetch).
						From:  []networkingv1.NetworkPolicyPeer{agentPeer, verifyPeer, deliverPeer, clonePeer},
						Ports: []networkingv1.NetworkPolicyPort{{Port: intstrPtr32(egressProxyPort), Protocol: new(corev1.ProtocolTCP)}},
					},
				},
				Egress: []networkingv1.NetworkPolicyEgressRule{
					{
						// Egress rule 1: external v4 with carve-outs (no port
						// restriction). The except list is derived from the egress
						// binary's own resolved-IP carve-outs (I42a,
						// egress.CarveOutCIDRsV4) plus the cluster's POD_CIDR and
						// SERVICE_CIDR (from the operator's config), so the two
						// layers cannot drift.
						To: []networkingv1.NetworkPolicyPeer{
							{
								IPBlock: &networkingv1.IPBlock{
									CIDR:   "0.0.0.0/0",
									Except: egressCarveOutCIDRs(r.PodCIDR, r.ServiceCIDR),
								},
							},
						},
					},
					{
						// Egress rule 1b (I42c review P3): the v6 mirror (plan's
						// "v6 mirror" rule) so an allowed host that resolves
						// AAAA-first works on a dual-stack cluster. Derived from the
						// egress binary's v6 carve-outs (egress.CarveOutCIDRsV6).
						To: []networkingv1.NetworkPolicyPeer{
							{
								IPBlock: &networkingv1.IPBlock{
									CIDR:   "::/0",
									Except: egress.CarveOutCIDRsV6(),
								},
							},
						},
					},
					{
						To:    []networkingv1.NetworkPolicyPeer{dnsPeer()},
						Ports: dnsPorts(),
					},
				},
			},
		}
		if _, err := r.createOrUpdateNP(ctx, loop, egressProxyNP); err != nil {
			if merr := mapForeign(egressProxyNP.Name, err); merr != nil {
				return merr
			}
		}
	}

	// I42c: clean up the egress proxy NetworkPolicy when the egress proxy is
	// no longer expected. (The egress proxy netpol is created only when
	// egressProxyFenced, above; cleanup runs in the ELSE branch — a call
	// inside the if-block would delete the netpol just created.)
	if !egressProxyFenced {
		if merr := r.cleanupEgressProxyNetpol(ctx, loop); merr != nil {
			return merr
		}
	}

	// D41d: the tool proxy NetworkPolicies (one per tool in the effective
	// policy). Ingress: only from this Loop's agent on 8080. Egress: external
	// with carve-outs (the tool proxy dials the upstream's port only — the
	// application layer enforces the request rules) + DNS. No tools -> no
	// tool netpols (and cleanup of stale ones).
	if tools, err := r.effectivePolicyTools(ctx, loop); err == nil {
		expected := make(map[string]bool, len(tools))
		for _, t := range tools {
			expected[t.Name] = true
			toolNP := &networkingv1.NetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:      toolProxyNetpolName(loopName, t.Name),
					Namespace: ns,
					// The identifying label (disjoint from the agent's
					// coxswain.io/loop) the cleanup List and the foreign gate
					// key on. Without it, cleanupStaleToolProxyNetpols's
					// LabelSelector finds nothing and stale netpols leak.
					Labels: map[string]string{toolProxyForLabel: loopName, toolNameLabel: t.Name},
				},
				Spec: networkingv1.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{MatchLabels: toolProxyLabels(loopName, t.Name)},
					PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
					Ingress: []networkingv1.NetworkPolicyIngressRule{
						{
							From:  []networkingv1.NetworkPolicyPeer{agentPeer},
							Ports: []networkingv1.NetworkPolicyPort{{Port: intstrPtr32(toolProxyPort), Protocol: new(corev1.ProtocolTCP)}},
						},
					},
					Egress: []networkingv1.NetworkPolicyEgressRule{
						{
							// Egress rule 1: external v4 with carve-outs (no port
							// restriction). The tool proxy dials the upstream's port
							// only; the application layer enforces the request rules.
							To: []networkingv1.NetworkPolicyPeer{
								{
									IPBlock: &networkingv1.IPBlock{
										CIDR:   "0.0.0.0/0",
										Except: egressCarveOutCIDRs(r.PodCIDR, r.ServiceCIDR),
									},
								},
							},
						},
						{
							// Egress rule 1b: the v6 mirror (dual-stack).
							To: []networkingv1.NetworkPolicyPeer{
								{
									IPBlock: &networkingv1.IPBlock{
										CIDR:   "::/0",
										Except: egress.CarveOutCIDRsV6(),
									},
								},
							},
						},
						{
							To:    []networkingv1.NetworkPolicyPeer{dnsPeer()},
							Ports: dnsPorts(),
						},
					},
				},
			}
			if _, err := r.createOrUpdateNP(ctx, loop, toolNP); err != nil {
				if merr := mapForeign(toolNP.Name, err); merr != nil {
					return merr
				}
			}
		}
		// Cleanup runs on EVERY reconcile (not only when the tool set is
		// empty): a tool removed from a multi-tool set must have its netpol
		// deleted while the others' remain (the cleanupStaleToolKapt pattern).
		if merr := r.cleanupStaleToolProxyNetpols(ctx, loop, expected); merr != nil {
			return merr
		}
	}

	// I42c review P2 (round 3): the conflict is resolved once no createOrUpdateNP
	// hit a foreign netpol this reconcile. Clear NetworkPolicyConflict to
	// False/Resolved when it was previously True and no conflict ran (the
	// hadEgressConflict pattern); the live-objects gate in ensureSandbox is the
	// source of truth for suspension, so a stale condition cannot wedge it.
	if !foreignConflict && hadNetpolConflict(loop) {
		setCondition(loop, "NetworkPolicyConflict", metav1.ConditionFalse, "Resolved",
			"all per-Loop NetworkPolicies are controlled by this Loop")
	}
	if foreignConflict {
		if err := r.Status().Update(ctx, loop); err != nil {
			return fmt.Errorf("update Loop status (NetworkPolicyConflict): %w", err)
		}
		return nil
	}
	return nil
}

// foreignKaptPolicies reports whether any of this Loop's KubeArmorPolicies
// exists and is NOT controlled by the Loop (I42f review P2: the sandbox gate
// that holds the sandbox Suspended on a foreign KubeArmorPolicy must be
// order-independent of Enforcer.Apply, so it reads the live objects itself).
// It fails CLOSED on a real read error (true: hold Suspended; consistent with
// foreignNetPols). An ABSENT policy is not a conflict (Enforcer.Apply creates
// it). The three names are the KubeArmorPolicy names the Enforcer emits for
// this Loop (C6b agent policy + I42f proxy policies).
func foreignKaptPolicies(ctx context.Context, r *LoopReconciler, loop *coxv1alpha1.Loop) bool {
	names := []string{"coxswain-" + loop.Name, "coxswain-" + loop.Name + "-proxy", "coxswain-" + loop.Name + "-egress-proxy"}
	// D41d: the tool proxy kapt names (one per tool in the effective policy).
	// A foreign tool proxy kapt holds the sandbox Suspended.
	if tools, err := r.effectivePolicyTools(ctx, loop); err == nil {
		for _, t := range tools {
			names = append(names, "coxswain-"+loop.Name+"-tool-"+t.Name)
		}
	}
	for _, name := range names {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(engine.KubeArmorGVK)
		err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: name}, obj)
		if apierrors.IsNotFound(err) {
			continue
		}
		// KubeArmor CRD absent: not a conflict only under --allow-unenforced
		// (D38). In production a missing KubeArmor CRD is a real read error
		// that fails closed (holds Suspended) so a misinstall does not
		// silently disable the inner fence (reviewer P1 on b25f77e).
		if meta.IsNoMatchError(err) && r.AllowUnenforced {
			continue
		}
		if err != nil {
			return true
		}
		if !metav1.IsControlledBy(obj, loop) {
			return true
		}
	}
	return false
}

// toolProxyNetpolName returns the tool proxy NetworkPolicy name (D41d):
// <loop>-tool-<name>-netpol.
func toolProxyNetpolName(loopName, toolName string) string {
	return derivedName(loopName, "-tool-"+toolName+"-netpol")
}

// cleanupStaleToolProxyNetpols deletes the tool proxy NetworkPolicies for each
// tool this Loop previously owned that is NO LONGER in the current tool set
// (D41d cleanup, the cleanupStaleToolKapt pattern). It runs on EVERY reconcile
// — not only when the tool set is empty — so removing one of several tools
// deletes that tool's netpol while the others' remain. A FOREIGN netpol
// occupying the name is left alone (I2 never-take-over).
func (r *LoopReconciler) cleanupStaleToolProxyNetpols(ctx context.Context, loop *coxv1alpha1.Loop, expected map[string]bool) error {
	list := &networkingv1.NetworkPolicyList{}
	if err := r.List(ctx, list, client.InNamespace(loop.Namespace), client.MatchingLabels{"coxswain.io/tool-proxy-for": loop.Name}); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("list tool proxy netpols: %w", err)
	}
	for i := range list.Items {
		np := &list.Items[i]
		// The netpol name is <loop>-tool-<name>-netpol; the tool name is the
		// part between "-tool-" and "-netpol" (the expected map is keyed by
		// tool name, mirroring cleanupStaleToolKapt).
		toolName := strings.TrimSuffix(np.Name, "-netpol")
		toolName = strings.TrimPrefix(toolName, loop.Name+"-tool-")
		if expected[toolName] {
			continue
		}
		if !metav1.IsControlledBy(np, loop) {
			// Foreign object: leave it alone (never take over, I2/I42b).
			continue
		}
		if err := r.Delete(ctx, np); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete tool proxy netpol %s/%s: %w", loop.Namespace, np.Name, err)
		}
	}
	return nil
}

// persistNetPolFailure persists the AgentNetworkPolicyReady=False condition
// (F42) so the failure is visible (kubectl cox describe) before the requeue.
func (r *LoopReconciler) persistNetPolFailure(ctx context.Context, loop *coxv1alpha1.Loop, changed bool) {
	if !changed {
		return
	}
	if err := r.Status().Update(ctx, loop); err != nil {
		logf.FromContext(ctx).V(1).Info("Could not persist the NetworkPolicy failure condition", "error", err.Error())
	}
}

// agentNetPolMissing reports whether this Loop's agent NetworkPolicy is absent
// or unreadable (F42: fail closed). A FOREIGN one is foreignNetPols's concern.
//
// F55 (2): the cache is allowed to say "present" but not "absent". A netpol
// the operator created a moment ago may not be in the informer yet, and a
// false "absent" flips a Running sandbox to Suspended (stopping in-flight
// work), so an absent/error from the cache is confirmed with the uncached
// apiReader before the gate holds.
func agentNetPolMissing(ctx context.Context, r *LoopReconciler, loop *coxv1alpha1.Loop) bool {
	np := &networkingv1.NetworkPolicy{}
	key := client.ObjectKey{Namespace: loop.Namespace, Name: loop.Name + "-agent-netpol"}
	err := r.Get(ctx, key, np)
	if err != nil && r.apiReader != nil {
		err = r.apiReader.Get(ctx, key, np)
	}
	return err != nil
}

// ensureAgentNetPolBeforeSandbox is the F42 early ensure. When the netpol was
// absent and the Loop's sandbox already exists (an upgrade of a pre-F42
// Loop), it emits one Normal Event once the netpol is created: the fence now
// applies to a running pod (F55 (2b)).
func (r *LoopReconciler) ensureAgentNetPolBeforeSandbox(ctx context.Context, loop *coxv1alpha1.Loop) {
	wasMissing := agentNetPolMissing(ctx, r, loop)
	if nerr := r.ensureNetworkPolicy(ctx, loop); nerr != nil {
		logf.FromContext(ctx).V(1).Info("Could not ensure NetworkPolicy before the sandbox", "error", nerr.Error())
		return
	}
	if !wasMissing || r.Recorder == nil {
		return
	}
	sb := &sandboxv1beta1.Sandbox{}
	if r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, sb) == nil {
		r.Recorder.Event(loop, corev1.EventTypeNormal, "AgentEgressFenced",
			"The agent NetworkPolicy now applies to this Loop's running sandbox: agent egress is now fenced to DNS and the proxies")
	}
}

// foreignNetPols reports whether any of this Loop's NetworkPolicies exists
// and is NOT controlled by the Loop (I42c review P2 round 3: the sandbox
// gate that holds the sandbox Suspended on a foreign netpol must be
// order-independent of ensureNetworkPolicy, so it reads the live objects
// itself). It fails CLOSED on a real read error (true: hold Suspended;
// consistent with needsEgressProxy): the reconcile requeues on the same
// error, so a transient failure is not terminal. An ABSENT netpol is not a
// conflict (ensureNetworkPolicy creates it).
func foreignNetPols(ctx context.Context, r *LoopReconciler, loop *coxv1alpha1.Loop) bool {
	names := []string{loop.Name + "-agent-netpol", loop.Name + "-proxy-netpol", loop.Name + "-egress-proxy-netpol"}
	// D41d: the tool proxy netpol names (one per tool in the effective
	// policy). A foreign tool proxy netpol holds the sandbox Suspended.
	if tools, err := r.effectivePolicyTools(ctx, loop); err == nil {
		for _, t := range tools {
			names = append(names, toolProxyNetpolName(loop.Name, t.Name))
		}
	}
	for _, name := range names {
		np := &networkingv1.NetworkPolicy{}
		err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: name}, np)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return true
		}
		if !metav1.IsControlledBy(np, loop) {
			return true
		}
	}
	return false
}

// cleanupEgressProxyNetpol (I42c review P2) deletes the egress proxy
// NetworkPolicy when the egress proxy is no longer expected (the network
// allows went away). I42b's cleanupEgressProxy deletes the pod and Service; the
// netpol must go too, or it is drift the reconciler should own (and, with the
// P1 update fix, it would otherwise keep a stale except list). A FOREIGN netpol
// occupying the name is left alone (I2/I42b never-take-over: only delete when
// the netpol is controlled by this Loop).
func (r *LoopReconciler) cleanupEgressProxyNetpol(ctx context.Context, loop *coxv1alpha1.Loop) error {
	np := &networkingv1.NetworkPolicy{}
	err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: loop.Name + "-egress-proxy-netpol"}, np)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get egress proxy NetworkPolicy %s/%s: %w", loop.Namespace, loop.Name, err)
	}
	if !metav1.IsControlledBy(np, loop) {
		// Foreign object: leave it alone (never take over, I2/I42b).
		return nil
	}
	if err := r.Delete(ctx, np); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete egress proxy NetworkPolicy %s/%s: %w", loop.Namespace, loop.Name, err)
	}
	logf.FromContext(ctx).Info("cleaned up egress proxy NetworkPolicy (no network allows)",
		"networkPolicy", np.Name, "loop", loop.Name)
	return nil
}

// agentPodLabels is the label set the agent (sandbox) pod carries (D34):
// the per-Loop identity (coxswain.io/loop) plus the agent component. The
// per-Loop NetworkPolicy podSelector and the proxy's ingress peer select
// EXACTLY this set, so policies never leak across Loops in a namespace.
// C6b's KubeArmorPolicy selector also keys on coxswain.io/loop, so the two
// slices compose on the same label.

// createOrUpdateNP creates or updates a NetworkPolicy.
//
// I42c review P2 (round 2): the fixed createOrUpdateNP re-asserts the desired
// spec on an existing NetworkPolicy; it must NOT do so for a FOREIGN object
// occupying the name (the P1 fix would otherwise overwrite someone else's
// netpol with the Loop's). When the live object exists and is not controlled
// by the Loop, the mutate returns errForeignNetpol (sentinel) and the object
// is left untouched; the caller maps the sentinel to a NetworkPolicyConflict
// condition and holds the sandbox Suspended.
var errForeignNetpol = errors.New("NetworkPolicy is owned by another controller (foreign)")

func (r *LoopReconciler) createOrUpdateNP(ctx context.Context, loop *coxv1alpha1.Loop, np *networkingv1.NetworkPolicy) (controllerutil.OperationResult, error) {
	// I42c review P1: the desired spec must be applied inside the mutate
	// func. controllerutil.CreateOrUpdate first Gets the live object into np
	// (overwriting the spec we built), then runs the mutate; a no-op mutate
	// sees DeepEqual(existing, obj) and returns OperationResultNone, freezing
	// an existing NetworkPolicy's spec on the first reconcile (adds/removes
	// of network allows and POD_CIDR/SERVICE_CIDR changes would never
	// propagate). Capture the desired spec beforehand and re-assert it.
	desired := np.DeepCopy()
	return controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		// P2 (round 2): a foreign netpol of the same name is left untouched
		// (never take over, I2/I42b). controllerutil.CreateOrUpdate has
		// populated np's object meta from the Get, so np.CreationTimestamp
		// is zero only when it was the one we just created.
		if !np.CreationTimestamp.IsZero() && !metav1.IsControlledBy(np, loop) {
			return errForeignNetpol
		}
		if err := controllerutil.SetControllerReference(loop, np, r.Scheme); err != nil {
			return fmt.Errorf("set owner ref on NetworkPolicy %s: %w", np.Name, err)
		}
		np.Spec = *desired.Spec.DeepCopy()
		if np.Labels == nil {
			np.Labels = map[string]string{}
		}
		maps.Copy(np.Labels, desired.Labels)
		return nil
	})
}

// netpolAgentComponent is the app.kubernetes.io/component label value for
// the agent pod (D34 NetworkPolicy uses this to select the agent pod).

func dnsPeer() networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{kubeNSLabelKey: "kube-system"},
		},
		PodSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{
				"k8s-app": "kube-dns",
			},
		},
	}
}

// dnsPorts returns the DNS egress/ingress port set (53 UDP + TCP).

func dnsPorts() []networkingv1.NetworkPolicyPort {
	return []networkingv1.NetworkPolicyPort{
		{Port: intstrPtr32(53), Protocol: new(corev1.ProtocolUDP)},
		{Port: intstrPtr32(53), Protocol: new(corev1.ProtocolTCP)},
	}
}

// dnsSearchesClusterFirst returns the search domains the kubelet would inject
// for a ClusterFirst pod in ns. A pod with dnsPolicy None does NOT get them
// injected, so the operator stamps them itself (the forwarder-routed
// sandbox/verify pods): without the suffixed forms, a short in-cluster name
// (gitea.samples.svc) has no resolvable expansion and is NXDOMAIN — the
// shipped sample's repo URL is exactly such a short name (the I284B kind
// finding).
func dnsSearchesClusterFirst(ns string) []string {
	return []string{ns + ".svc.cluster.local", "svc.cluster.local", "cluster.local"}
}

// dnsNdotsOneOption returns the ndots:1 dnsConfig option. ndots:1 keeps the
// resolver's query sequence for absolute in-cluster Service names stable
// (the KubeArmor matchDNSQueries allowlist is names, not nameservers).
func dnsNdotsOneOption() []corev1.PodDNSConfigOption {
	v := "1"
	return []corev1.PodDNSConfigOption{{Name: "ndots", Value: &v}}
}

// egressCarveOutCIDRs is the except list for the egress proxy's external
// egress ipBlock (0.0.0.0/0 minus these). It is DERIVED from
// internal/egress.CarveOutCIDRsV4 (the egress binary's own resolved-IP
// carve-outs, I42a) plus the cluster's POD_CIDR and SERVICE_CIDR (from the
// operator's config, not per-Loop discovery), so the netpol layer and the
// egress binary layer cannot drift (I42c review P2: a second hand-written v4
// list had already lost 100.64.0.0/10). An empty POD_CIDR / SERVICE_CIDR
// contributes no entry (the operator was not configured with those CIDRs).
func egressCarveOutCIDRs(podCIDR, serviceCIDR string) []string {
	cidrs := append([]string{}, egress.CarveOutCIDRsV4()...)
	if podCIDR != "" {
		cidrs = append(cidrs, podCIDR)
	}
	if serviceCIDR != "" {
		cidrs = append(cidrs, serviceCIDR)
	}
	return cidrs
}

// modelPeer is the NetworkPolicy peer for the proxy's model egress (P1-4,
// R16 review). NetworkPolicy cannot match DNS names, so:
//   - a bare in-cluster Service name (single-label, same namespace as the
//     policy): a podSelector over all pods in that namespace — the tightest
//     selector that resolves the name without needing to watch Services. The
//     hostname-level precision (only this host, not the whole namespace) is
//     enforced by the proxy's KubeArmor policy (D35) which CAN match the DNS
//     query. Recorded as a known limit in ADR-0007 alongside I41.
//   - a numeric IP: an exact ipBlock /32.
//   - anything else (external FQDN that does not resolve here): no peer —
//     the model egress rule is omitted entirely (fail-closed), and the
//     hostname-level allow belongs to D35's KubeArmor proxy policy.
func modelPeer(endpoint string, nsFromHost func(string) (string, bool)) *networkingv1.NetworkPolicyPeer {
	host := endpoint
	if strings.Contains(endpoint, "://") {
		if u, err := neturl.Parse(endpoint); err == nil && u.Host != "" {
			host = u.Host
		}
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if ip := net.ParseIP(host); ip != nil {
		cidr := ip.String() + "/32"
		return &networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}}
	}
	if len(host) > 0 && host[0] != '.' && !strings.Contains(host, ".") {
		return &networkingv1.NetworkPolicyPeer{
			PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{}},
		}
	}
	// P5c proxy egress: the model endpoint is a same-cluster Service FQDN
	// (svc.ns.svc or svc.ns.svc.<clusterDomain>). The loop proxy must be able
	// to dial it, so allow egress to the Service's namespace (via the
	// kubernetes.io/metadata.name label, set by the API server on every
	// namespace). A service name with a single dot (svc.ns) is not a valid
	// in-cluster FQDN and is treated as nil (fail-closed). This mirrors
	// repoPeer's FQDN handling for the workspace git egress. nsFromHost is
	// domain-aware (r.serviceNamespaceFromHost), so clusters with a custom
	// cluster domain are handled the same as the default cluster.local.
	if ns, ok := nsFromHost(host); ok {
		return &networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"kubernetes.io/metadata.name": ns},
			},
		}
	}
	return nil
}

// repoPeer is the NetworkPolicy peer for the sandbox pod's workspace init
// container's git egress (S3a), fail-closed: a numeric IP host is an ipBlock
// /32; an in-cluster Service FQDN (host ending ".svc" or
// ".svc.cluster.local", the only hosts the CRD allows over plain http://) is
// a namespaceSelector over the Service's namespace (matchLabels
// kubernetes.io/metadata.name — set by the API server on every namespace) on
// the repo port; anything else (external FQDN, a bare single-label name)
// is nil — the repo egress rule is omitted (fail-closed) and the clone
// relies on the egress proxy (if present) or fails. A bare single-label
// name is deliberately NOT mapped (unlike modelPeer's same-namespace
// podSelector): the repo URL names an explicit host, and widening it to
// "every pod in this namespace" would open git egress to the whole
// namespace instead of the named Service's namespace. The repo is a
// non-secret Loop spec field (workspace.repo).
func repoPeer(repoURL string, nsFromHost func(string) (string, bool)) *networkingv1.NetworkPolicyPeer {
	host := workspaceRepoHost(repoURL)
	if ip := net.ParseIP(host); ip != nil {
		cidr := ip.String() + "/32"
		return &networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}}
	}
	if ns, ok := nsFromHost(host); ok {
		return &networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"kubernetes.io/metadata.name": ns},
			},
		}
	}
	return nil
}

// serviceNamespaceFromHost maps an in-cluster Service hostname
// "<svc>.<ns>.svc" or "<svc>.<ns>.svc.<clusterDomain>" to the namespace the
// Service's pods live in (the CRD only allows these hosts over http://, so
// the operator can always express the egress rule on an enforcing CNI). The
func (r *LoopReconciler) serviceNamespaceFromHost(host string) (string, bool) {
	cd := r.clusterDomain()
	var labels string
	switch {
	case strings.HasSuffix(host, ".svc."+cd):
		labels = strings.TrimSuffix(host, ".svc."+cd)
	case strings.HasSuffix(host, ".svc"):
		labels = strings.TrimSuffix(host, ".svc")
	default:
		return "", false
	}
	// labels is now "<svc>.<ns>" (dots in the Service name are illegal, so
	// the namespace is everything after the first '.').
	i := strings.IndexByte(labels, '.')
	if i <= 0 || i == len(labels)-1 || strings.IndexByte(labels[i+1:], '.') >= 0 {
		return "", false
	}
	return labels[i+1:], true
}

// workspaceRepoHost returns the host (no port, no path) of a git repo URL
// (S3a). It handles https://, http://, and scp-style (user@host:path) URLs —
// the three the CRD pattern allows. Returns "" when unparseable (the caller
// then adds no repo rule, fail-closed).
func workspaceRepoHost(repoURL string) string {
	if strings.Contains(repoURL, "://") {
		if u, err := neturl.Parse(repoURL); err == nil {
			if h, _, err2 := net.SplitHostPort(u.Host); err2 == nil {
				return h
			}
			return u.Host
		}
		return ""
	}
	// scp-style: user@host:path (no scheme). The host is between '@' and the
	// LAST ':' (the path may itself contain ':').
	if at := strings.LastIndexByte(repoURL, '@'); at >= 0 {
		repoURL = repoURL[at+1:]
	}
	if colon := strings.LastIndexByte(repoURL, ':'); colon > 0 {
		return repoURL[:colon]
	}
	return repoURL
}

// workspaceRepoPort returns the TCP port the workspace clone's git
// client dials (S3a): the explicit port in the URL, or the scheme default
// (443 for https, 80 for http, 22 for scp-style). 0 means unknown — the
// caller adds no repo rule (fail-closed).
func workspaceRepoPort(repoURL string) int {
	if strings.Contains(repoURL, "://") {
		if u, err := neturl.Parse(repoURL); err == nil {
			if u.Port() != "" {
				if p, err2 := strconv.Atoi(u.Port()); err2 == nil {
					return p
				}
				return 0
			}
			if u.Scheme == "https" {
				return 443
			}
			if u.Scheme == "http" {
				return 80
			}
			return 0
		}
		return 0
	}
	// scp-style (user@host:path) defaults to ssh port 22.
	return 22
}

// ensureNetworkPolicy creates the per-Loop NetworkPolicies (D34):
//  1. Agent pod: ingress deny-all; egress only to THIS Loop's proxy on 8080
//     and the per-Loop DNS forwarder pod on 5353 (I284 part 2 / D146 (a) —
//     the forwarder records and forwards every query to cluster DNS; the
//     agent's direct kube-dns path is fenced off).
//  2. Proxy pod: ingress only from THIS Loop's agent on 8080; egress only to
//     the model endpoint peer (pod selector or ipBlock) and cluster DNS.
//
// Every selector and peer is per-Loop (P1-1, R16 review): the agent pod
// carries coxswain.io/loop=<loop> + the agent component label (set on the
// Sandbox pod template by ensureSandbox), the proxy pod carries
// coxswain.io/proxy-for=<loop> (D33). Two Loops in one namespace therefore
// get two disjoint policy pairs and no cross-Loop traffic is allowed.
//
// Both policies are owner-ref'd to the Loop so they are GC'd with it.

func agentPodLabels(loopName string) map[string]string {
	return map[string]string{
		"coxswain.io/loop":       loopName,
		policy.ComponentLabelKey: netpolAgentComponent,
	}
}

// intstrPtr32 returns a pointer to an intstr.IntOrString with the given int.

// ensureProxy creates the Loop's per-Loop model-proxy pod + Service (D33,
// replaces the C2a sidecar). It is idempotent. The model-creds Secret is
// mounted read-only into the proxy pod ONLY (C2/ADR-0006 item 2); the agent
// pod never sees the key. Both objects are controller-owned by the Loop so
// they are garbage-collected with it (a deleted Loop never leaves a live
// proxy holding a key behind).

// modelEndpointValue returns the model endpoint as a full URL for the proxy's
// MODEL_ENDPOINT env var. A bare host:port (no scheme) gets "http://"
// prefixed (httputil.NewSingleHostReverseProxy requires a full URL).
func modelEndpointValue(loop *coxv1alpha1.Loop) string {
	eps := loop.Spec.Agent.ModelEndpoint
	if eps == "" {
		return ""
	}
	if strings.HasPrefix(eps, "http://") || strings.HasPrefix(eps, "https://") {
		return eps
	}
	return "http://" + eps
}

func modelEndpointPort(rawURL string) int {
	// If it looks like a URL (has a scheme), parse it as such.
	if strings.Contains(rawURL, "://") {
		if u, err := neturl.Parse(rawURL); err == nil {
			if p, err2 := strconv.Atoi(u.Port()); err2 == nil {
				return p
			}
			return 0
		}
	}
	// Otherwise treat it as host:port.
	if _, p, err := net.SplitHostPort(rawURL); err == nil {
		if ip, err2 := strconv.Atoi(p); err2 == nil {
			return ip
		}
	}
	return 0
}

// createOrUpdateNP creates or updates a NetworkPolicy.

func intstrPtr32(v int32) *intstr.IntOrString {
	ips := intstr.FromInt32(v)
	return &ips
}

// modelEndpointPort extracts the port from a model endpoint (host:port or URL).

const (
	// netpolAgentComponent is the component label the D34 agent NetworkPolicy
	// selects on (alongside coxswain.io/loop). It aliases the policy package's
	// component constant (R16 I45: one source of truth for the label value,
	// shared with the I45 ValidatingAdmissionPolicy pin).
	netpolAgentComponent = policy.ComponentAgentLabel
	// netpolEgressProxyComponent is the component label value (and the egress
	// proxy container name) the I42b egress proxy pod uses. It aliases the
	// policy package's component constant (R16 I44 item 3: one source of truth
	// for the label value, so a rename cannot desync the selector from the pod).
	netpolEgressProxyComponent = policy.ComponentEgressProxyLabel
	// netpolProxyForLabel is the per-Loop label the D34 proxy NetworkPolicy
	// uses to scope to a specific Loop.
	netpolProxyForLabel = "coxswain.io/proxy-for"
)

// isPodReady reports whether a Pod has the PodReady condition set to True
// (D35a: the sandbox must not be Running until the proxy pod is Ready).
func isPodReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// applyEnforcementWrites runs the enforcement WRITE side of the policy apply
// (the Enforcer.Apply + the KubeArmorPolicyConflict handling + the
// KaptSpecHash record). It is extracted from applyEffectivePolicyAndConditions
// so the deleting path (finalizeB2DeleteStep) can run it BEST-EFFORT (F12):
// in a terminating namespace the KubeArmorPolicy writes are Forbidden, and a
// deleting Loop's enforcement is moot (the sandbox is torn down with the
// Loop) — the write failure must NOT block the CleaningUp work (the B1
// finalizer removal), or the namespace hangs in Terminating. The live path
// calls this through applyEffectivePolicyAndConditions and propagates every
// error (the live path is unchanged).
func (r *LoopReconciler) applyEnforcementWrites(ctx context.Context, loop *coxv1alpha1.Loop, effective policy.EffectivePolicy) error {
	// I42f review P2 (round 1): a foreign KubeArmorPolicy occupying one of
	// the Loop's policy names is NEVER overwritten (createOrUpdateKapt's
	// errForeignKapt sentinel). The same pattern as I42c's
	// NetworkPolicyConflict: set KubeArmorPolicyConflict=True/
	// ForeignKubeArmorPolicy and hold the sandbox Suspended (the
	// order-independent gate in ensureSandbox reads the live objects).
	// Reconcile does not error-loop.
	// The egress proxy's KubeArmorPolicy carries the proxy's whole allowlist
	// (egressProxyAllows: the network allows plus the external repo's clone,
	// verify and deliver hosts), so KubeArmor allows the DNS lookups the
	// proxy makes. If it cannot be computed, EgressProxyHosts stays empty and
	// the policy falls back to the network allows: stricter, never wider.
	if hosts, expected, err := r.egressProxyAllows(ctx, loop); err == nil && expected {
		effective.EgressProxyHosts = hosts
	}
	applyErr := r.enforcementApply(ctx, loop, effective)
	if applyErr != nil && errors.Is(applyErr, engine.ErrForeignKapt) {
		setCondition(loop, "KubeArmorPolicyConflict", metav1.ConditionTrue, "ForeignKubeArmorPolicy",
			"a KubeArmorPolicy controlled by another controller occupies a coxswain-<loop> name; left untouched")
		return r.Status().Update(ctx, loop)
	}
	// A conflict was resolved this reconcile (a previously foreign policy
	// is gone or now Loop-owned): clear it to False/Resolved when it was
	// previously set (the hadNetpolConflict pattern).
	if hadKaptConflict(loop) {
		setCondition(loop, "KubeArmorPolicyConflict", metav1.ConditionFalse, "Resolved",
			"all per-Loop KubeArmorPolicies are controlled by this Loop")
		if err := r.Status().Update(ctx, loop); err != nil {
			return fmt.Errorf("update Loop status (KubeArmorPolicyConflict resolved): %w", err)
		}
	}
	if applyErr != nil {
		return applyErr
	}
	// A1 (D52 fact 3): record the KaptSpecHash so the static enforcement
	// check can recompute it from the live policy and detect a tampered or
	// stale spec.
	if loop.Status.Policy == nil {
		loop.Status.Policy = &coxv1alpha1.PolicyStatus{}
	}
	loop.Status.Policy.KaptSpecHash = r.Enforcer.KaptSpecHash(loop, effective)
	return nil
}

// enforcementApply is the Enforcer.Apply seam (F12): a deleting-path envtest
// spec injects a client that returns Forbidden on the KubeArmorPolicy write
// without a real unstructured round-trip (the envtest cluster has no
// KubeArmorPolicy CRD). It defaults to the Enforcer's own Apply (the live
// behaviour); the seam is only used by the deleting-path spec. When both the
// seam and the Enforcer are nil, it is a no-op (nil Enforcer = no
// enforcement, the envtest default).
func (r *LoopReconciler) enforcementApply(ctx context.Context, loop *coxv1alpha1.Loop, effective policy.EffectivePolicy) error {
	if r.ApplyEnforcementWritesFn != nil {
		return r.ApplyEnforcementWritesFn(ctx, loop, effective)
	}
	if r.Enforcer == nil {
		return nil
	}
	return r.Enforcer.Apply(ctx, loop, effective)
}

// priorPolicyEnforced is the PolicyEnforced condition's current status and
// reason ("" when the condition is absent). It backs the F92 transition gate:
// the EngineUnavailable Warning Event fires when the observation CHANGES, not
// on every reconcile of a Loop that stays held.
func priorPolicyEnforced(loop *coxv1alpha1.Loop) (metav1.ConditionStatus, string) {
	for i := range loop.Status.Conditions {
		c := &loop.Status.Conditions[i]
		if c.Type == string(PolicyEnforcedCondition) {
			return c.Status, c.Reason
		}
	}
	return "", ""
}

// recordAuditOnlyIgnored is D108 (P6b): a Loop that references an enforcing
// policy AND auditOnly policies enforces the union; the ignored auditOnly
// names are recorded in status.policy, with one Warning Event each time the
// set changes (not every pass).
func (r *LoopReconciler) recordAuditOnlyIgnored(loop *coxv1alpha1.Loop, ignored []string) {
	var prev []string
	if loop.Status.Policy != nil {
		prev = loop.Status.Policy.AuditOnlyIgnored
	}
	if slices.Equal(prev, ignored) {
		return
	}
	if loop.Status.Policy == nil {
		loop.Status.Policy = &coxv1alpha1.PolicyStatus{}
	}
	loop.Status.Policy.AuditOnlyIgnored = ignored
	if len(ignored) > 0 && r.Recorder != nil {
		r.Recorder.Eventf(loop, corev1.EventTypeWarning, "AuditOnlyIgnored",
			"auditOnly has no effect: an enforcing policy is also referenced, so the Loop enforces the union of the allows (D108); ignored: %s", strings.Join(ignored, ", "))
	}
}

// applyEffectivePolicyAndConditions (C6b+I41+D30) resolves the effective
// policy, applies it through the Enforcer, records the hash, and sets the
// PolicyTranslationLossy and PolicyEnforced conditions.
// applyEffectivePolicyAndConditions returns kaptCRDMissing: the write path hit a
// MISSING KubeArmorPolicy CRD and the error was tolerated (F92). The caller turns
// that into a bounded requeue, so the Loop recovers on its own once KubeArmor is
// installed instead of waiting for an unrelated event (F92 P2-2).
func (r *LoopReconciler) applyEffectivePolicyAndConditions(ctx context.Context, loop *coxv1alpha1.Loop) (bool, error) {
	effective, err := r.effectivePolicy(ctx, loop)
	if err != nil {
		return false, err
	}
	// fix/watch-kubearmorpolicy (owner D55 2026-10-12): the Kapt spec-hash
	// gate must be ORDER-INDEPENDENT (read-before-write), like the C6b and
	// D41c gates. Capture the enforcement observation (the live Kapt's spec
	// hash + ownership, via Enforcing) BEFORE Enforcer.Apply overwrites the
	// spec with the canonical one. PolicyEnforced is set from this PRE-Apply
	// observation (not from a post-Apply read), so a tamper is observed as
	// held on the detecting pass (PolicyEnforced=False/Reason=KaptTampered,
	// sandbox Suspended) rather than being silently repaired and read True in
	// the same pass. The operator still converges the spec (Apply below); the
	// held state is the detecting pass, and the gate reopens on the
	// subsequent pass that reads the canonical spec (the watch re-fires on
	// the operator's own repair write).
	// Captured unconditionally (before the Enforcer nil check) so the
	// PolicyEnforced condition always reflects the pre-Apply observation.
	preApplyEnf, preApplyRs := r.enforcementStatus(ctx, loop)
	// F92: set when the write path hit a MISSING KubeArmorPolicy CRD. The
	// enforcer's own Enforcing() observation can report a different reason for
	// the same cluster (e.g. NodeNotEnforcing first, when the nodes carry no
	// BPF-LSM label), so the tolerated write error is the only place that knows
	// the CRD is absent; the condition message names it.
	kaptCRDMissing := false
	if r.Enforcer != nil {
		if err := r.applyEnforcementWrites(ctx, loop, effective); err != nil {
			// F92: a MISSING KubeArmorPolicy CRD is a permanent cluster fact,
			// not a transient write failure. Returning it here (as the code
			// used to) aborted Reconcile at the top-level call before ANY
			// status write: a fresh Loop kept status: {} — no phase, no
			// condition, no Event — for ever, and the failure was visible only
			// in the operator log (AGENTS R26 I90: a fallback must surface its
			// failure). Tolerate exactly that shape and fall through: the
			// condition half below records PolicyEnforced=False /
			// EngineUnavailable, the D30 gate holds the sandbox Suspended, and
			// the status is persisted by the caller. Every other error
			// (Forbidden, an API blip) still returns and retries.
			if !meta.IsNoMatchError(err) {
				return false, err
			}
			logf.FromContext(ctx).Info("The KubeArmorPolicy CRD is not installed; the sandbox will be held Suspended (D30 fail-closed)",
				"loop", loop.Name)
			kaptCRDMissing = true
		}
	}
	setPolicyTranslationLossy(loop, r.translationLossAllows(ctx, loop, effective))
	if enf, rs := preApplyEnf, preApplyRs; enf {
		if effective.AuditOnly {
			// P6b learn mode: the engine is working, but the agent policy is
			// spec.action Audit — it records, it does not block.
			setCondition(loop, string(PolicyEnforcedCondition), metav1.ConditionFalse, "AuditOnly",
				"learn mode (P6b): every referenced policy is auditOnly, so the eBPF engine records the agent's activity but does not block it (spec.action Audit)")
		} else {
			setCondition(loop, string(PolicyEnforcedCondition), metav1.ConditionTrue, "Enforcing",
				"the eBPF engine is enforcing the Loop's effective policy")
		}
	} else {
		// I46: the condition describes what was OBSERVED, not the flag. The
		// observed reason (the Enforcer's own, or EnforcementUnverified) is
		// kept; the escape hatch, when set, is named as the reason the Loop
		// runs despite the observation.
		// F92: the previous observation, so the EngineUnavailable Warning Event
		// fires on the transition only (a Loop held Suspended re-reconciles on the
		// requeue cadence; one Event per transition, not per pass).
		prevStatus, prevReason := priorPolicyEnforced(loop)
		var msg string
		switch rs {
		case engine.ReasonEnforcementUnverified:
			// I46: two shapes share this reason. Enforcer nil (envtest / engine
			// not wired at all): "no engine probe". Real KubeArmor Enforcer with
			// the I32 relay not yet wired: the engine IS installed, the probe is
			// missing. The condition is Unknown either way — it asserts nothing
			// about the cluster and names the flag as the only reason the Loop
			// runs.
			if r.Enforcer == nil {
				msg = "no engine probe (no Enforcer wired); the Loop runs because --allow-unenforced is set (dev escape hatch)"
			} else {
				msg = "engine installed, no enforcement probe yet (I32); the Loop runs only because --allow-unenforced is set (dev escape hatch)"
			}
		case engine.ReasonEngineUnavailable:
			// F92: name the real cause. "Enforcer not installed" was the wrong
			// half: the engine IS wired, but the KubeArmorPolicy CRD (or the
			// engine read) is not there — what a plain `make deploy` on a
			// cluster without KubeArmor produces.
			msg = "the KubeArmorPolicy CRD is not installed (or the engine read failed); the sandbox is held Suspended (D30 fail-closed); install KubeArmor or set --allow-unenforced"
		default:
			msg = "engine not enforcing the Loop policy (" + rs + "); sandbox held Suspended (D30 fail-closed)"
		}
		if r.AllowUnenforced && rs != engine.ReasonEnforcementUnverified {
			msg += "; the Loop runs because --allow-unenforced is set (dev escape hatch)"
		}
		// F92: name the missing CRD whenever the write path saw it, whatever
		// reason the Enforcing() observation reported (the EngineUnavailable
		// message above already names it).
		if kaptCRDMissing && rs != engine.ReasonEngineUnavailable {
			msg += " (the KubeArmorPolicy CRD is not installed)"
		}
		status := metav1.ConditionFalse
		// I46: an unverified engine (no probe) is Unknown — it asserts nothing
		// about the cluster — regardless of the flag (the flag is named in the
		// message; without it the sandbox is still held Suspended by the gate).
		if rs == engine.ReasonEnforcementUnverified {
			status = metav1.ConditionUnknown
		}
		setCondition(loop, string(PolicyEnforcedCondition), status, rs, msg)
		// F92: surface a missing engine on the OBJECT, not only in the log. A
		// missing KubeArmorPolicy CRD without --allow-unenforced leaves the
		// sandbox held Suspended and the Loop otherwise idle; without this Event
		// the only trace was the operator's log (R26 I90). Gated on the
		// transition (the previous observation differed), so a Loop that stays in
		// this state does not re-emit on every pass.
		if (rs == engine.ReasonEngineUnavailable || kaptCRDMissing) && (prevStatus != status || prevReason != rs) {
			if r.Recorder != nil {
				r.Recorder.Eventf(loop, corev1.EventTypeWarning, PolicyEnforcementUnavailableEventReason, "%s", msg)
			}
		}
	}
	r.recordAuditOnlyIgnored(loop, effective.AuditOnlyIgnored)
	// D38: the NetworkEnforced condition (network layer, analogous to
	// PolicyEnforced). The escape hatch is AllowUnenforcedNetwork (separate
	// from AllowUnenforced — the two flags are independent). A condition
	// change emits a Kubernetes Event (design point 3).
	// D142(a): before the first probe result a recorded True on a running
	// sandbox is not rewritten to Unknown (cniPreProbeRunning).
	if _, reason, status, msg := r.cniNetworkStatus(); status != "" && !r.cniPreProbeRunning(ctx, loop) {
		if r.networkEnforcedChanged(loop, status, string(reason), msg) {
			setCondition(loop, cni.NetworkEnforcedCondition, status, string(reason), msg)
			r.emitNetworkEnforcedEvent(loop, status, string(reason), msg)
		}
	}
	return kaptCRDMissing, nil
}

// applyEffectivePolicyAndConditionsBestEffort is the DELETING-path variant of
// applyEffectivePolicyAndConditions (F12): it resolves the effective policy
// and records the conditions (the same PolicyEnforced / NetworkEnforced /
// PolicyTranslationLossy conditions the live path records), but runs the
// enforcement writes BEST-EFFORT. In a terminating namespace the
// KubeArmorPolicy writes are Forbidden; a deleting Loop's enforcement is moot
// (the sandbox is torn down with the Loop), so the write failure is logged +
// emitted as a Warning Event and NEVER returned — the CleaningUp work (the B1
// finalizer removal) must not be blocked. The live path keeps
// applyEffectivePolicyAndConditions (every error propagates).
//
// The condition half of applyEffectivePolicyAndConditions is read-only (it
// reads the live Kapt via enforcementStatus and the cni status; it sets
// conditions on the in-memory loop object, which the caller persists via the
// finalizeLoopStatus write), so a write failure after the conditions are set
// does not corrupt the record.
func (r *LoopReconciler) applyEffectivePolicyAndConditionsBestEffort(ctx context.Context, loop *coxv1alpha1.Loop) {
	effective, err := r.effectivePolicy(ctx, loop)
	if err != nil {
		logf.FromContext(ctx).Info("Deleting Loop: the effective policy resolution failed (best-effort; the CleaningUp work proceeds — F12)",
			"loop", loop.Name, "err", err.Error())
		if r.Recorder != nil {
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, "PolicyEnforcementSkipped",
				"effective policy resolution failed on the deleting path (best-effort, F12): %s", err)
		}
		return // best-effort: never block CleaningUp
	}
	preApplyEnf, preApplyRs := r.enforcementStatus(ctx, loop)
	if r.Enforcer != nil {
		if err := r.applyEnforcementWrites(ctx, loop, effective); err != nil {
			// Tolerate the write failure (a terminating namespace's
			// Forbidden is the expected case; any other write failure is
			// moot on a deleting Loop too). The conditions are still set
			// below (best-effort: the in-memory object is persisted by the
			// caller's finalizeLoopStatus write).
			logf.FromContext(ctx).Info("Deleting Loop: the KubeArmorPolicy enforcement write failed (best-effort; the CleaningUp work proceeds — F12)",
				"loop", loop.Name, "err", err.Error())
			if r.Recorder != nil {
				r.Recorder.Eventf(loop, corev1.EventTypeWarning, "PolicyEnforcementSkipped",
					"KubeArmorPolicy enforcement write failed on the deleting path (best-effort, F12): %s", err)
			}
			// Continue to the condition recording (best-effort: the write
			// failed, but the conditions are still recorded so the record
			// is not silently lost).
		}
	}
	setPolicyTranslationLossy(loop, r.translationLossAllows(ctx, loop, effective))
	if enf, rs := preApplyEnf, preApplyRs; enf {
		setCondition(loop, string(PolicyEnforcedCondition), metav1.ConditionTrue, "Enforcing",
			"the eBPF engine is enforcing the Loop's effective policy")
	} else {
		var msg string
		switch rs {
		case engine.ReasonEnforcementUnverified:
			if r.Enforcer == nil {
				msg = "no engine probe (no Enforcer wired); the Loop runs because --allow-unenforced is set (dev escape hatch)"
			} else {
				msg = "engine installed, no enforcement probe yet (I32); the Loop runs only because --allow-unenforced is set (dev escape hatch)"
			}
		case engine.ReasonEngineUnavailable:
			// F92: same wording as the live path — the engine is wired, the
			// KubeArmorPolicy CRD (or the engine read) is what is missing.
			msg = "the KubeArmorPolicy CRD is not installed (or the engine read failed); the sandbox is held Suspended (D30 fail-closed); install KubeArmor or set --allow-unenforced"
		default:
			msg = "engine not enforcing the Loop policy (" + rs + "); sandbox held Suspended (D30 fail-closed)"
		}
		if r.AllowUnenforced && rs != engine.ReasonEnforcementUnverified {
			msg += "; the Loop runs because --allow-unenforced is set (dev escape hatch)"
		}
		status := metav1.ConditionFalse
		if rs == engine.ReasonEnforcementUnverified {
			status = metav1.ConditionUnknown
		}
		setCondition(loop, string(PolicyEnforcedCondition), status, rs, msg)
	}
	// D142(a): before the first probe result a recorded True on a running
	// sandbox is not rewritten to Unknown (cniPreProbeRunning).
	if _, reason, status, msg := r.cniNetworkStatus(); status != "" && !r.cniPreProbeRunning(ctx, loop) {
		if r.networkEnforcedChanged(loop, status, string(reason), msg) {
			setCondition(loop, cni.NetworkEnforcedCondition, status, string(reason), msg)
			r.emitNetworkEnforcedEvent(loop, status, string(reason), msg)
		}
	}
}

// ensureProxyAndNetPolicies runs the D33 proxy, D34 NetworkPolicy, and D35
// condition snapshot. It returns whether the Loop's conditions changed.
func (r *LoopReconciler) ensureProxyAndNetPolicies(ctx context.Context, loop *coxv1alpha1.Loop) (bool, error) {
	condsBefore := make([]metav1.Condition, len(loop.Status.Conditions))
	copy(condsBefore, loop.Status.Conditions)

	if terminalQuiescent(loop) {
		// T-71: a finished Loop's proxy, egress proxy, DNS forwarder and tool
		// proxies are not ensured (teardownTerminalPods deletes the pods); only
		// the clone Job and the NetworkPolicies keep their own gates.
		if err := r.ensureCloneJob(ctx, loop); err != nil {
			return false, err
		}
		if err := r.ensureNetPoliciesIfConfigured(ctx, loop); err != nil {
			return !equality.Semantic.DeepEqual(condsBefore, loop.Status.Conditions), err
		}
		return !equality.Semantic.DeepEqual(condsBefore, loop.Status.Conditions), nil
	}

	if err := r.ensureProxyOrCleanup(ctx, loop); err != nil {
		return false, err
	}
	// I42b: the egress proxy pod + Service (gated on network allows).
	if err := r.ensureEgressProxy(ctx, loop); err != nil {
		return false, err
	}
	// I284 part 2 / D146 (a): the per-Loop DNS forwarder pod + Service +
	// NetworkPolicy (ALWAYS runs: every Loop's sandbox + verify resolve
	// through it — the forwarder is the sandbox's only DNS route + the audit
	// source). Surfaced as the DNSForwarderNotReady condition.
	if err := r.ensureDNSForwarder(ctx, loop); err != nil {
		return false, err
	}
	// I284 / D146 (a): the clone Job + its NetworkPolicy (gated on a first
	// clone being needed: repo set, baseCommit empty). The egress proxy is
	// ensured first (an external repo's clone traverses it).
	if err := r.ensureCloneJob(ctx, loop); err != nil {
		return false, err
	}
	// D41c: the per-tool proxy pod + Service (gated on the effective tool
	// union; ToolConflict / ToolUpstreamInCluster fail closed upstream in
	// validateAgentPolicies, so a conflict never reaches here).
	if err := r.ensureToolProxies(ctx, loop); err != nil {
		return false, err
	}
	if err := r.ensureNetPoliciesIfConfigured(ctx, loop); err != nil {
		return !equality.Semantic.DeepEqual(condsBefore, loop.Status.Conditions), err
	}
	return !equality.Semantic.DeepEqual(condsBefore, loop.Status.Conditions), nil
}

// agentNetPolReadyCondition is the condition recording that the agent
// NetworkPolicy could not be ensured (F42). While it is False the sandbox is
// held Suspended (the agent netpol is the agent's only fence).
const (
	agentNetPolReadyCondition = "AgentNetworkPolicyReady"
	agentNetPolEnsureFailed   = "NetworkPolicyEnsureFailed"
)

// ensureNetPoliciesIfConfigured ensures the per-Loop NetworkPolicies. F42: it
// ALWAYS runs. The agent NetworkPolicy carries the ingress deny-all and the
// DNS-only egress, so a Loop with no model endpoint and no network allows
// still needs it (skipping it left the agent with open ingress and egress).
// Only the model-proxy egress rule and the model-proxy NetworkPolicy are gated
// on spec.agent.endpointSecretRef (inside ensureNetworkPolicy).
//
// A failure is surfaced (a False AgentNetworkPolicyReady condition and a
// Warning Event) before the error is returned; the sandbox stays Suspended
// meanwhile (agentNetPolMissing).
func (r *LoopReconciler) ensureNetPoliciesIfConfigured(ctx context.Context, loop *coxv1alpha1.Loop) error {
	if err := r.ensureNetworkPolicy(ctx, loop); err != nil {
		msg := "could not ensure the agent NetworkPolicy; sandbox held Suspended: " + err.Error()
		setCondition(loop, agentNetPolReadyCondition, metav1.ConditionFalse, agentNetPolEnsureFailed, msg)
		if r.Recorder != nil {
			r.Recorder.Event(loop, corev1.EventTypeWarning, agentNetPolEnsureFailed, msg)
		}
		return err
	}
	// Clear a previously-set failure; do not add the condition otherwise.
	for i := range loop.Status.Conditions {
		if loop.Status.Conditions[i].Type == agentNetPolReadyCondition {
			setCondition(loop, agentNetPolReadyCondition, metav1.ConditionTrue, "Ensured", "the agent NetworkPolicy is in place")
		}
	}
	return nil
}

// conditionReasonUnknown is the reason setCondition substitutes when a caller
// passes a reason the condition schema cannot store (F89, F89b): empty, over
// the CRD's maxLength, or not matching the CRD's pattern.
//
// The value collides with cni.ReasonUnknown (internal/cni/cni.go), which
// legitimately lands on the NetworkEnforced condition when the probe has no
// result yet: a stored "Unknown" cannot be told apart from a substituted one.
// That collision is harmless *because* the comparison path normalises the
// caller's reason before comparing (networkEnforcedChanged), so both sides
// speak the same stored vocabulary — do not "fix" it by renaming one of them.
const conditionReasonUnknown = "Unknown"

// conditionReasonRe mirrors the reason schema controller-gen renders for
// metav1.Condition (config/crd/bases/coxswain.wattu.com_loops.yaml: the
// conditions item's reason has maxLength 1024, minLength 1 and this pattern;
// the Helm chart's CRD copy carries the same). It is a copy of a generated
// schema and cannot be made single-source cheaply: controller-gen owns the
// CRD.
//
// What the specs catch when the two drift apart (R38 I142, mutation runs in
// the PR of T-145):
//   - A looser CRD: no spec in this package fails. The operator substitutes
//     an unstorable reason before it writes, so the API server never sees one.
//   - A tighter CRD: the F89b envtest fails only when the CRD rejects a reason
//     that its Reconcile specs store (PodFailed, for example). It passes when
//     the CRD only stops accepting '_', ',' and ':'.
//   - A looser pattern here (^.*$): three of the four F89b specs fail, and
//     three rows of the F91b table.
var conditionReasonRe = regexp.MustCompile(`^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$`)

const conditionReasonMaxLen = 1024

// F91b (R37 I140): the length unit is BYTES (len) and that is exact here, not a
// bug. The pattern above is ASCII-only, so for every reason this guard accepts
// len(reason) and the rune count are the same number and cannot disagree; a
// multi-byte reason (500 CJK characters, say) is rejected by the PATTERN, never
// by the length, so the "the condition schema cannot store" message is true for
// it too. Keep len(): utf8.RuneCountInString would change nothing for any
// storable input, and no spec could fail when it is reverted. The F91b
// table's multi-byte row fails if the pattern here admits non-ASCII; the unit
// then becomes meaningful and this note is the marker.

// storableConditionReason reports whether the CRD will accept reason on a status
// write. An unstorable reason is not cosmetic: the API server rejects the WHOLE
// update, so a caller that passes one loses every other field it set in the same
// pass (F89: status.agent.infraAttempts).
func storableConditionReason(reason string) bool {
	return reason != "" &&
		len(reason) <= conditionReasonMaxLen &&
		conditionReasonRe.MatchString(reason)
}

// normalizeReason is the ONE place a caller's reason becomes a stored reason:
// setCondition applies it before the upsert, and networkEnforcedChanged applies
// it before comparing stored-vs-supplied, so a substituted value is not read
// back as a change on every pass (F89b).
func normalizeReason(reason string) string {
	if !storableConditionReason(reason) {
		return conditionReasonUnknown
	}
	return reason
}

// setCondition upserts a condition on the Loop's status. The condition's Type
// is a string (a terminal phase like "Failed", or a non-phase condition type
// like "PolicyEnforced" or "PolicyValid"). It is the operator's audit record
// (ADR-0004); the runner never writes it.
//
// It also guards the reason: a reason the CRD cannot store is substituted with
// conditionReasonUnknown rather than losing the whole write (F89 for the empty
// case; F89b for a non-empty value the pattern rejects — pod.status.reason is
// free text, and the repo's own example is "Low on ephemeral-storage",
// loop_s4_phase.go's podStatusMessage). Sanitising happens ONLY when the value
// is unstorable: rewriting a storable value would rewrite the kubelet's own
// evidence, and the source helper (sandboxFailureReason) keeps that evidence in
// the message when it has to substitute.
//
// Four condition writers in this package bypass this function by calling
// meta.SetStatusCondition directly (loop_checkpoint.go: the checkpoint
// conditions; loop_restore.go: the restore condition) and get no protection.
// All of them currently pass constants; route a new dynamic reason through
// setCondition, or normaliseReason explicitly.
func setCondition(loop *coxv1alpha1.Loop, condType string, status metav1.ConditionStatus, reason, message string) {
	reason = normalizeReason(reason)
	now := metav1.Now()
	for i := range loop.Status.Conditions {
		if loop.Status.Conditions[i].Type == condType {
			if loop.Status.Conditions[i].Reason == reason &&
				loop.Status.Conditions[i].Message == message &&
				loop.Status.Conditions[i].Status == status {
				return // unchanged
			}
			loop.Status.Conditions[i].Status = status
			loop.Status.Conditions[i].Reason = reason
			loop.Status.Conditions[i].Message = message
			loop.Status.Conditions[i].LastTransitionTime = now
			return
		}
	}
	loop.Status.Conditions = append(loop.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: now,
	})
}

// sandboxImage returns the configured sandbox image, or a sensible Go dev default.
func (r *LoopReconciler) sandboxImage() string {
	if r.SandboxImage != "" {
		return r.SandboxImage
	}
	return "docker.io/library/golang:1.26"
}

// workspaceGitImage returns the image the workspace clone container runs
// (S3a; I284: the <loop>-clone Job's pod).
// The operator selects it via --workspace-git-image (r.WorkspaceGitImage); the
// default is a minimal, trusted git image. Never the Loop's image.
func (r *LoopReconciler) workspaceGitImage() string {
	if r.WorkspaceGitImage != "" {
		return r.WorkspaceGitImage
	}
	return "docker.io/alpine/git:v2.54.0"
}

// deliverPushImage returns the image the deliver Job's push container runs
// (S6). The push must both `git push` AND create the pull request via the
// provider's HTTPS API (curl). It therefore needs an image with git + curl +
// ca-certificates — the runner image (--runner-image, golang-based with
// git, curl, and ca-certificates) is the operator-configured, trustworthy
// choice. It deliberately does NOT reuse workspaceGitImage(): the default
// alpine/git is git-only (no curl, and its BusyBox wget does not tunnel
// HTTPS via an http proxy — verified: a CONNECT proxy logged zero requests
// while wget reached api.github.com directly), so it cannot do the GitHub
// PR-create hop through the egress proxy. When the operator has not set
// --runner-image (envtests / minimal setups), fall back to the git image so
// the Job still builds; such a delivery's PR-create would fail at runtime
// (curl: not found), which the operator reads back as DeliveryFailed.
func (r *LoopReconciler) deliverPushImage() string {
	if r.RunnerImage != "" {
		return r.RunnerImage
	}
	return r.workspaceGitImage()
}

// workspaceInitContainer builds the workspace clone container (S3a, GAP 1;
// I284 / D146 (a): the <loop>-clone Job's pod — buildCloneJob renames it to
// "clone", which the baseCommit read-back keys on). It runs the operator's
// --workspace-git-image (default alpine/git — trusted, never the Loop's
// image), clones spec.workspace.repo @ ref into the 'workspace' volume, and
// writes the resolved commit SHA to baseCommitFile on that volume (which the
// operator reads back from the container's termination message and pins to
// status.baseCommit, immutable once set, ADR-0005 D10).
//
// ADR-0006 (zero credentials in the agent): the git credential Secret
// (spec.workspace.gitCredentialSecret — a standard kubernetes.io/basic-auth
// Secret with keys 'username' and 'password', the same shape as the samples
// 'samples-git-cred') is mounted read-only into THIS container ONLY, at
// /workspace-creds/. Only the fetch needs it: the script builds a Basic-auth
// header from the mounted files and, right before the fetch, exports it as
// git's GIT_CONFIG_COUNT/KEY_0/VALUE_0 env (http.extraHeader; T-83,
// gitBasicAuthEnv). The token is in the clone script's process env, never on
// any process argv (/proc/<pid>/cmdline, which KubeArmor records — the old
// '-c http.extraHeader=...' flag put it there). Nothing is written and
// nothing is persisted: the env lives only in that shell and its git
// children (git's credential helpers were not usable here: the 'store'
// helper writes a lock and erases the entry on success, which a read-only
// mount refuses with 'unable to get credential storage lock', and an inline
// '!sh -c' helper is not parsed by busybox ash). The agent's workspace
// carries no credential and the agent container never mounts the credential
// volume (asserted by the S3a envtest spec).
func (r *LoopReconciler) workspaceInitContainer(loop *coxv1alpha1.Loop) corev1.Container {
	gitImage := r.workspaceGitImage()
	var initMounts []corev1.VolumeMount
	if loop.Spec.Workspace.GitCredentialSecret != "" {
		initMounts = []corev1.VolumeMount{
			{Name: workspaceVolumeName, MountPath: agentWorkspaceMount},
			// The volume's items mapping (agentPodSpec) already restricts the
			// mount to the keys 'username' and 'password' at
			// /workspace-creds/{username,password}; no SubPath (a SubPath naming
			// a missing key would mount an empty directory).
			{Name: workspaceCredsVolume, MountPath: workspaceCredsMount, ReadOnly: true},
		}
	} else {
		initMounts = []corev1.VolumeMount{{Name: workspaceVolumeName, MountPath: agentWorkspaceMount}}
	}
	c := r.buildWorkspaceInitContainer(loop, gitImage, initMounts)
	// S6: an EXTERNAL repo host (github.com, ...) gets no expressible
	// NetworkPolicy repo rule (repoPeer nil — NetworkPolicy cannot name
	// hostnames), so the first clone's git fetch traverses the operator's
	// egress proxy. The proxy's SNI allowlist carries the repo host
	// (workspaceInitProxyHost in ensureEgressProxy), and the proxy pod +
	// Service are expected whenever the init clone is (workspaceInitNeeds
	// Proxy). The standard proxy env vars (both cases) cover git + busybox
	// curl (the git image's busybox honors lowercase). In-cluster repos
	// (repoPeer non-nil) keep the direct path — no proxy env.
	if r.workspaceInitNeedsProxy(loop) {
		proxyURL := r.egressProxyServiceURL(loop.Name, loop.Namespace)
		c.Env = append(c.Env,
			corev1.EnvVar{Name: envHTTPSProxy, Value: proxyURL},
			corev1.EnvVar{Name: envHttpsProxy, Value: proxyURL},
			corev1.EnvVar{Name: envHTTPProxy, Value: proxyURL},
			corev1.EnvVar{Name: envHttpProxy, Value: proxyURL},
		)
	}
	return c
}

func (r *LoopReconciler) buildWorkspaceInitContainer(loop *coxv1alpha1.Loop, gitImage string, mounts []corev1.VolumeMount) corev1.Container {
	repo := loop.Spec.Workspace.Repo
	ref := loop.Spec.Workspace.Ref
	if ref == "" {
		ref = "HEAD"
	}
	// The credential is detected from the SPEC, not from the mount count
	// (the len(mounts) == 2 check was fragile: any second mount would
	// silently switch the credential on). When a gitCredentialSecret is
	// declared, the fetch gets a Basic-auth header built by the script from
	// the mounted files (authLine, below), exported right before the fetch as
	// git's GIT_CONFIG_* env (gitBasicAuthEnv, T-83) — never a -c flag, which
	// would put the token on the process argv. Nothing is written and nothing
	// is persisted (the credential helpers were not usable: 'store' writes a
	// lock and erases the entry on success, a read-only mount refuses that;
	// an inline '!sh -c' helper is not parsed by busybox ash).
	authLine := ""
	if loop.Spec.Workspace.GitCredentialSecret != "" {
		authLine = "AUTH=$(printf '%s:%s' \"$(cat " + workspaceCredsMount + "/" + workspaceCredsUsernameKey + ")\" \"$(cat " + workspaceCredsMount + "/" + workspaceCredsPasswordKey + ")\" | base64 -w 0)\n" +
			gitBasicAuthEnv + "\n"
	}
	// GIT_TERMINAL_PROMPT=0: never prompt (the clone container has no TTY; a
	// missing credential must fail the clone, not hang).
	// safe.directory=/workspace: the emptyDir volume is owned by root (or an
	// arbitrary uid) while the clone container runs as 65532; without this git
	// refuses the repo with 'detected dubious ownership' (no config-file write
	// needed — the per-command -c is honoured on every invocation).
	safeDir := "-c safe.directory=/workspace"
	// S4 review P1 (R18): this script runs the first clone (baseCommit empty)
	// on a FRESH per-Loop PVC. Once the clone is done the operator never
	// rebuilds a pod with the clone container + credential volume — but a NEW
	// clone pod on the same PVC can still run (a Job retry, or a re-run after
	// the operator deletes the clone Job) — and in the evidence-loss race a
	// prior successful clone may already sit on the PVC. Two sub-cases:
	//   - I77 (R24 option (a)): a COMPLETED clone leaves the success marker
	//     .coxswain/base-commit holding a 40-hex SHA that exists in the
	//     repo (and possibly the agent's own commits and uncommitted work
	//     built on it). The script SKIPS the wipe and the clone (no agent
	//     work is deleted), writes the marker SHA to the termination log, and
	//     exits 0.
	//   - I73: an INTERRUPTED first run leaves checked-out files but NO
	//     success marker (the marker is written only after checkout), so
	//     the script must still wipe ALL contents — a partial wipe leaves
	//     files behind, so a restart's checkout fails with 'untracked
	//     working tree files would be overwritten by checkout' and the Loop
	//     wedges (seen on the live I54 run).
	// The clone fails loud (set -eu) so the operator's read-back rejects a
	// non-SHA termination message.
	script := `#!/bin/sh
set -eu
export GIT_TERMINAL_PROMPT=0
DEST=/workspace
REPO=` + shellQuote(repo) + `
REF=` + shellQuote(ref) + `
# I77: a COMPLETED clone (a prior successful run of this script) left the
# success marker .coxswain/base-commit. It is written only AFTER checkout
# (below), so a marker that is 40 lowercase hex means the workspace holds a
# completed clone — and possibly the agent's own commits and uncommitted work
# built on it. A NEW clone pod on the same PVC (a Job retry, or a re-run after
# the operator deleted the clone Job) must NOT wipe or re-clone:
# skip, write the marker SHA to the termination log (the operator's read-back
# is still a SHA-shaped value) and exit 0. Without this guard the wipe below
# deletes the agent's work (I77).
# The marker is validated by SHAPE ONLY (case on 0-9a-f), with NO git
# invocation: this clone container has the git credential mounted while
# /workspace/.git is agent-controlled, and running git against it could let
# agent-planted hooks or git config execute while the credential is present
# (S4 P1 / ADR-0006). A truncated or corrupted marker is not 40 lowercase
# hex, so the shape check falls through to the wipe; whether the SHA names a
# commit in the repo is the operator's read-back job, not the script's.
# Residual trust (documented only, R24 review): if this runs while
# status.baseCommit is still empty (a restart racing the operator's first
# read-back), the SHA recorded to the termination log is an agent-writable
# value. In practice the operator records the first init's SHA within a
# reconcile, so the race window is a single restart.
if [ -f "${DEST}/.coxswain/base-commit" ]; then
  MARKER=$(head -n1 "${DEST}/.coxswain/base-commit")
  case "${MARKER}" in
  *[!0-9a-f]* | '') ;;
  *) if [ "${#MARKER}" -eq 40 ]; then
    echo "${MARKER}" > /dev/termination-log
    echo "workspace already initialised at ${MARKER}"
    exit 0
  fi ;;
  esac
fi
# No shape-valid success marker: either a first run or an interrupted first
# run (I73: checked-out files, no .coxswain/base-commit, or a marker that is
# not 40 lowercase hex — a truncated or corrupted write). The volume is a
# MOUNT POINT (cannot be rm -rf'd). Wipe ALL contents of the mount (including
# dotfiles such as .git and .coxswain) so the clone starts clean — but never
# the mount point itself. mindepth 1 keeps the mount point itself.
if [ -d "${DEST}" ]; then find "${DEST}" -mindepth 1 -maxdepth 1 -exec rm -rf {} + 2>/dev/null || true; fi
mkdir -p "${DEST}"

git ` + safeDir + ` init "${DEST}"
git -C "${DEST}" ` + safeDir + ` remote add origin "${REPO}"
` + authLine + `  git ` + safeDir + ` -C "${DEST}" -c user.name=coxswain -c user.email=coxswain@localhost fetch origin "${REF}"
git -C "${DEST}" ` + safeDir + ` checkout --detach FETCH_HEAD
mkdir -p "${DEST}/.coxswain"
SHA=$(git -C "${DEST}" ` + safeDir + ` rev-parse HEAD)
# Write the resolved SHA to the base-commit file AND to the termination log.
# The termination log is the operator's PRIMARY read-back: the operator reads
# pod.status.containerStatuses[name=clone].state.terminated.message
# via its APIReader path (no exec/kubelet/new RBAC needed — D38 pattern).
# The .coxswain/base-commit file is kept as a debugging aid (the same value).
# A clone failure exits non-zero (set -eu) and the termination message is the
# last output line (e.g. a git error), which the operator rejects (not a SHA).
git -C "${DEST}" ` + safeDir + ` rev-parse HEAD > "${DEST}/.coxswain/base-commit"
git -C "${DEST}" ` + safeDir + ` rev-parse HEAD > /dev/termination-log
echo "workspace initialised at $(cat "${DEST}/.coxswain/base-commit")"
`
	nonRootUID := int64(65532)
	nonRootGID := int64(65532)
	falseP := false
	trueP := true
	readOnlyRootfs := true
	return corev1.Container{
		Name:      workspaceInitContainerName,
		Image:     gitImage,
		Command:   []string{verifySh, "-c", script},
		Resources: verifyTrustedResources(),
		// No HOME env: the per-command -c flags need no HOME, and the init
		// container has no writable home mount (readOnlyRootfs, /workspace is
		// the workspace). (A HOME=/workspace + git config --global would
		// persist a credential into the agent's workspace — see the P1 leak
		// note above.)
		VolumeMounts: mounts,
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &falseP,
			RunAsNonRoot:             &trueP,
			RunAsUser:                &nonRootUID,
			RunAsGroup:               &nonRootGID,
			ReadOnlyRootFilesystem:   &readOnlyRootfs,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
}

// shellQuote quotes a string for safe embedding in an sh -c script (S3a).
// The repo/ref are CRD-validated (a pattern), but quote them anyway so an
// unusual-but-valid value cannot inject shell. An apostrophe cannot appear
// inside single quotes, so each one becomes: close the quote, a
// backslash-escaped apostrophe, reopen the quote. F37: it was replaced by
// three apostrophes, which leaves the string open after one apostrophe and
// lets two inject commands.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// kubeletLiteral escapes text for a container's command or env value so that the
// container receives it as written. The kubelet rewrites both: "$$" becomes
// "$", and "$(NAME)" becomes the value of env var NAME when the container has
// one. Doubling every "$" undoes that.
func kubeletLiteral(s string) string {
	return strings.ReplaceAll(s, "$", "$$")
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

// proxyImage returns the model proxy pod image. It is the reconciler's
// ProxyImage field (settable in tests and future slices; a manager flag
// --proxy-image is a candidate for a future C2b), or the metering model proxy
// (coxswain-proxy:metering) when unset. The metering proxy (P2b, ADR-0009) is
// a Go reverse proxy that reads the model-creds Secret at startup, forwards to
// MODEL_ENDPOINT, meters the usage into the proxy-usage emptyDir, and serves
// the operator-only /coxswain/usage endpoint on 9090.
func (r *LoopReconciler) proxyImage() string {
	if r.ProxyImage != "" {
		return r.ProxyImage
	}
	return "coxswain-proxy:metering"
}

// loopPolicyRefsFieldIndex is a field index on Loop.spec.policyRefs, used by
// the AgentPolicy watch's map function to efficiently find the Loops that
// reference a given AgentPolicy (R15 round 4 P2).
const loopPolicyRefsFieldIndex = "spec.policyRefs"

// SetupWithManager sets up the controller with the Manager.
func (r *LoopReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// B3 (PLAN-BETA / PLAN.md Phase 4): wire the plan approval gate (the
	// OS8 seam). The S4 build ships autoApprovePhaseGate as the default
	// (the zero value of the phaseGate field, the option B: no approval
	// gate — the owner's bar is the verify loop, not a human sign-off);
	// B3 replaces it with the approval gate so the Manual-mode hold is
	// exercised. In Auto mode (spec.approval.mode == Auto, the default) the
	// gate is a no-op (the S4 behaviour is preserved); in Manual mode it
	// holds the Planning -> AwaitingApproval advance until the user's
	// approve annotation is consumed (the operator sets the PlanApproved
	// condition from it; cox approve writes the annotation).
	r.wireApprovalGate()
	// S3a: wire the baseCommit read-back to the operator's non-cached client
	// (APIReader). The clone pod is NOT in the manager's Pod cache (the cache
	// is scoped to ProxyComponentSelector), so a cached Get returns NotFound
	// and the read-back silently skips. The APIReader hits the API server
	// directly, so the clone pod's container termination message (the clone's
	// resolved commit SHA) is always readable. This is the same pattern the
	// D38 CNI probe uses (no exec/kubelet/new RBAC needed).
	if r.apiReader == nil {
		r.apiReader = mgr.GetAPIReader()
	}
	// I42e + I42c: read the cluster's pod/service CIDRs from the environment
	// (set at deployment, e.g. kind/k3s exposes these as --pod-network-cidr /
	// --service-cluster-ip-range flags). Empty values mean the CIDR cases are
	// not checked (the CRD CEL rule still catches .svc / localhost).
	if r.PodCIDR == "" {
		r.PodCIDR = os.Getenv("POD_CIDR")
	}
	if r.ServiceCIDR == "" {
		r.ServiceCIDR = os.Getenv("SERVICE_CIDR")
	}
	// I42c review P2: validate the CIDRs. A v6 or comma-separated dual-stack
	// value, or a typo, would be put into a v4 ipBlock.except entry; the API
	// server would reject the NetworkPolicy and every reconcile would error.
	// Fail fast at startup instead (fail-closed: an invalid value must not be
	// silently dropped into the netpol).
	for name, val := range map[string]string{"POD_CIDR": r.PodCIDR, "SERVICE_CIDR": r.ServiceCIDR} {
		if val == "" {
			continue
		}
		p, err := netip.ParsePrefix(val)
		if err != nil || !p.Addr().Is4() {
			return fmt.Errorf("%s must be a single IPv4 CIDR (got %q; err: %v)", name, val, err)
		}
	}
	// P3 (I42e review): make an unset CIDR config visible. When either is
	// empty the IP-in-pod/service-CIDR cases of findInClusterNetworkAllow are
	// skipped, so an in-cluster allow given as a bare IP literal in that range
	// is not caught by the first layer (only the egress proxy's resolved-IP
	// backstop is). Log once at startup so a misconfigured install is obvious.
	if r.PodCIDR == "" || r.ServiceCIDR == "" {
		logf.Log.Info("POD_CIDR / SERVICE_CIDR unset: the IP-in-pod/service-CIDR in-cluster-allow check is disabled; an in-cluster allow given as a bare IP in that range is caught only by the egress proxy's resolved-IP backstop",
			"podCIDR", r.PodCIDR, "serviceCIDR", r.ServiceCIDR)
	}

	// Field index: Loop.spec.policyRefs (R15 round 4 P2: the AgentPolicy
	// watch's map function uses this index to find the Loops that reference
	// a given AgentPolicy, avoiding a namespace-wide list per event).
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &coxv1alpha1.Loop{}, loopPolicyRefsFieldIndex,
		func(obj client.Object) []string {
			loop, ok := obj.(*coxv1alpha1.Loop)
			if !ok {
				return nil
			}
			return loop.Spec.PolicyRefs
		}); err != nil {
		return fmt.Errorf("index Loop.spec.policyRefs: %w", err)
	}
	b := ctrl.NewControllerManagedBy(mgr).
		For(&coxv1alpha1.Loop{}).
		Owns(&sandboxv1beta1.Sandbox{}).
		// D33: the operator owns the per-Loop proxy pod + Service (ensureProxy).
		Owns(&corev1.Pod{}).
		Owns(&corev1.Service{}).
		// B3: the operator owns the per-Loop verify Job (ensureVerifyJob).
		Owns(&batchv1.Job{}).
		// Watch AgentPolicy: when a referenced policy is created, edited, or
		// deleted, re-reconcile the Loops that reference it (R15 round 4 P2:
		// a policy created after its Loop must not leave the Loop stuck at
		// PolicyNotFound; a policy edit must refresh the recorded hash).
		Watches(&coxv1alpha1.AgentPolicy{}, handler.EnqueueRequestsFromMapFunc(
			r.agentPolicyToLoopRequests))
	// Watch ClusterAgentPolicy: a cluster policy is referenced across
	// namespaces, so the map lists ALL namespaces (a ClusterAgentPolicy edit,
	// including a narrowing one, must refresh every referencing Loop's
	// recorded hash).
	b = b.Watches(&coxv1alpha1.ClusterAgentPolicy{}, handler.EnqueueRequestsFromMapFunc(
		r.clusterAgentPolicyToLoopRequests))
	// The operator owns the per-Loop KubeArmorPolicy (A1/D52 fact 3, name
	// "coxswain-<loop>"). Watch it so a tamper (a spec change after the
	// operator applied the canonical policy) re-reconciles the Loop at once
	// and the Enforcing() spec-hash check re-runs — without the watch, a
	// tamper is only seen on an unrelated reconcile, and the D30 gate can
	// stay open on a mismatched spec.
	//
	// fix/watch-kubearmorpolicy (PR #129) — the KubeArmorPolicy CRD is NOT
	// shipped by install.yaml (KubeArmor installs it). The watch must be
	// registered ONLY IF the RESTMapper resolves engine.KubeArmorGVK at
	// setup: on a cluster without KubeArmor (a --allow-unenforced dev setup,
	// the Calico cluster), the kind is absent and an unconditional watch
	// makes the manager fail to start ("no matches for kind"), breaking
	// cmd/main.go's promise that a missing KubeArmor CRD is tolerated (no-op)
	// under the --allow-unenforced escape hatch. If the CRD is absent, log
	// and skip the watch: the D30 gate already fails closed without
	// enforcement (PolicyEnforced=False / NodeNotEnforcing, sandbox
	// Suspended), so skipping the watch is safe.
	// The KubeArmorPolicy is unstructured (the operator uses
	// unstructured.Unstructured + engine.KubeArmorGVK), so the watch is on an
	// unstructured object with that GVK.
	if _, kaptMapErr := mgr.GetRESTMapper().RESTMapping(engine.KubeArmorGVK.GroupKind()); kaptMapErr != nil {
		logf.Log.Info("KubeArmorPolicy CRD not present (RESTMapper does not resolve "+kaptGVKStr(engine.KubeArmorGVK)+"): the per-Loop KubeArmorPolicy watch is not registered. The D30 enforcement gate fails closed without enforcement (PolicyEnforced=False, sandbox Suspended); a tamper is detected only on an unrelated reconcile until KubeArmor installs the CRD.",
			"gvk", kaptGVKStr(engine.KubeArmorGVK), "err", kaptMapErr)
	} else {
		kaptWatch := &unstructured.Unstructured{}
		kaptWatch.SetGroupVersionKind(engine.KubeArmorGVK)
		b = b.Watches(kaptWatch, handler.EnqueueRequestsFromMapFunc(
			r.kubeArmorPolicyToLoopRequests))
	}
	// D59/B1: watch the per-Loop checkpoint VolumeSnapshots so a snapshot
	// state change (the snapshot controller marking it ready, or a delete
	// completing) re-reconciles the Loop that owns it (the finalizer's GC
	// and the retention GC both re-read on the next reconcile). Like the
	// KubeArmorPolicy watch, it is registered ONLY if the RESTMapper
	// resolves the CRD at setup (I88): on a cluster without the snapshot CRD
	// the kind is absent and an unconditional watch makes the manager fail
	// to start. The map is by the coxswain.wattu.com/loop label (the
	// operator's own label on the snapshot object — a foreign or unrelated
	// snapshot maps to nothing).
	if _, snapMapErr := mgr.GetRESTMapper().RESTMapping(volumeSnapshotGVK.GroupKind()); snapMapErr != nil {
		logf.Log.Info("VolumeSnapshot CRD not present (RESTMapper does not resolve snapshot.storage.k8s.io/v1/VolumeSnapshot): the per-Loop checkpoint watch is not registered. Checkpoints are not taken (the CheckpointsAvailable condition is False, reason VolumeSnapshotCRDMissing; D59 BestEffort carries on with the A2 PVC-resume, Required fails at start).")
	} else {
		snapWatch := &unstructured.Unstructured{}
		snapWatch.SetGroupVersionKind(volumeSnapshotGVK)
		b = b.Watches(snapWatch, handler.EnqueueRequestsFromMapFunc(
			r.volumeSnapshotToLoopRequests))
	}
	// D38: watch the CNI probe re-gate source (design point 3a). A probe result
	// change enqueues every Loop so it re-reads the cached result and re-gates.
	// Skipped when nil (envtest: the result is read on each reconcile anyway).
	if r.CNIRegateSource != nil {
		b = b.WatchesRawSource(r.CNIRegateSource)
	}
	// B5a: register the loops-active custom Collector. It counts Loops per
	// non-terminal phase from the cache at scrape time, replacing the old
	// GaugeVec (which left stale labels for phases a Loop had already left).
	// The collector uses the manager's cached client (mgr.GetClient()), so
	// List is a fast in-memory operation.
	if err := metrics.Registry.Register(NewLoopsActiveCollector(mgr.GetClient())); err != nil {
		// If the collector is already registered (e.g. a re-run), ignore the
		// AlreadyRegisteredError. Other errors are fatal.
		if !strings.Contains(err.Error(), "already registered") {
			return fmt.Errorf("register loops-active collector: %w", err)
		}
	}
	return b.Named("loop").
		Complete(r)
}

// volumeSnapshotToLoopRequests maps a checkpoint VolumeSnapshot to the Loop
// that owns it (B1), by the operator's coxswain.wattu.com/loop label. A
// snapshot without the label (a foreign or unrelated snapshot) maps to
// nothing.
func (r *LoopReconciler) volumeSnapshotToLoopRequests(_ context.Context, obj client.Object) []reconcile.Request {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	loopName, ok := u.GetLabels()["coxswain.wattu.com/loop"]
	if !ok || loopName == "" {
		return nil
	}
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{
			Namespace: u.GetNamespace(),
			Name:      loopName,
		},
	}}
}

// agentPolicyToLoopRequests maps an AgentPolicy to the Loops in its namespace
// whose spec.policyRefs contains its name. Used by the AgentPolicy watch to
// re-reconcile the affected Loops when the policy changes (R15 round 4 P2).
// The field index on spec.policyRefs (registered in SetupWithManager and in
// the envtest suite) makes this an O(1) lookup.
func (r *LoopReconciler) agentPolicyToLoopRequests(ctx context.Context, obj client.Object) []reconcile.Request {
	ap, ok := obj.(*coxv1alpha1.AgentPolicy)
	if !ok {
		return nil
	}
	loops := &coxv1alpha1.LoopList{}
	if err := r.List(ctx, loops,
		client.InNamespace(ap.Namespace),
		client.MatchingFields{loopPolicyRefsFieldIndex: ap.Name},
	); err != nil {
		logf.FromContext(ctx).Error(err, "list Loops by policyRefs index for AgentPolicy watch",
			"policy", ap.Name, "namespace", ap.Namespace)
		return nil
	}
	requests := make([]reconcile.Request, 0, len(loops.Items))
	for i := range loops.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: loops.Items[i].Namespace,
				Name:      loops.Items[i].Name,
			},
		})
	}
	return requests
}

// clusterAgentPolicyToLoopRequests maps a ClusterAgentPolicy to the Loops in
// ALL namespaces whose spec.policyRefs contains its name (a ClusterAgentPolicy
// is cluster-scoped, so it can be referenced from any namespace). Same field
// index as agentPolicyToLoopRequests; the only difference is the absence of
// client.InNamespace.
func (r *LoopReconciler) clusterAgentPolicyToLoopRequests(ctx context.Context, obj client.Object) []reconcile.Request {
	cap, ok := obj.(*coxv1alpha1.ClusterAgentPolicy)
	if !ok {
		return nil
	}
	loops := &coxv1alpha1.LoopList{}
	if err := r.List(ctx, loops,
		client.MatchingFields{loopPolicyRefsFieldIndex: cap.Name},
	); err != nil {
		logf.FromContext(ctx).Error(err, "list Loops by policyRefs index for ClusterAgentPolicy watch",
			"policy", cap.Name)
		return nil
	}
	requests := make([]reconcile.Request, 0, len(loops.Items))
	for i := range loops.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: loops.Items[i].Namespace,
				Name:      loops.Items[i].Name,
			},
		})
	}
	return requests
}

// kubeArmorPolicyToLoopRequests maps a KubeArmorPolicy (unstructured,
// engine.KubeArmorGVK) to the Loop it belongs to, so a tamper re-reconciles
// that Loop at once (the D30 gate's Enforcing() spec-hash check re-runs).
// The operator names the per-Loop Kapt "coxswain-<loopName>" (A1/D52 fact 3,
// ensureKapt + foreignKaptPolicies). A Kapt whose name is not prefixed
// "coxswain-" (a foreign or unrelated policy) maps to nothing.
func (r *LoopReconciler) kubeArmorPolicyToLoopRequests(_ context.Context, obj client.Object) []reconcile.Request {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	name := u.GetName()
	const prefix = "coxswain-"
	if !strings.HasPrefix(name, prefix) {
		return nil
	}
	loopName := strings.TrimPrefix(name, prefix)
	if loopName == "" {
		return nil
	}
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{
			Namespace: u.GetNamespace(),
			Name:      loopName,
		},
	}}
}

// kaptGVKStr renders a schema.GroupVersionKind as "group/version/Kind" for
// log messages. fix/watch-kubearmorpolicy (PR #129): used by the CRD-gated
// watch log so an operator on a cluster without KubeArmor sees which GVK was
// not found (the KubeArmorPolicy GVK has a non-empty group, so it renders as
// "security.kubearmor.com/v1beta1/KubeArmorPolicy").
func kaptGVKStr(gvk schema.GroupVersionKind) string {
	return gvk.Group + "/" + gvk.Version + "/" + gvk.Kind
}

// suspendSandboxIfRunning sets the sandbox's operatingMode to Suspended if it
// is currently Running. Called when a Loop's AgentPolicy becomes invalid
// (R15 round 3: an already-running sandbox must be suspended, not left
// as-is). If the sandbox doesn't exist, this is a no-op.
func (r *LoopReconciler) suspendSandboxIfRunning(ctx context.Context, loop *coxv1alpha1.Loop) error {
	sb := &sandboxv1beta1.Sandbox{}
	key := client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}
	if err := r.Get(ctx, key, sb); err != nil {
		if apierrors.IsNotFound(err) {
			return nil // no sandbox to suspend
		}
		return fmt.Errorf("get sandbox %s: %w", key, err)
	}
	if sb.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeSuspended {
		return nil // already suspended
	}
	sb.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	if err := r.Update(ctx, sb); err != nil {
		return fmt.Errorf("suspend sandbox %s: %w", key, err)
	}
	logf.FromContext(ctx).Info("suspended sandbox (policy invalid)", "sandbox", sandboxName(loop.Name), "loop", loop.Name)
	return nil
}

// policyValidationResult is the outcome of validating a Loop's referenced
// AgentPolicies before the sandbox is created or the eBPF engine is reached.
type policyValidationResult struct {
	// valid is true when all referenced policies exist and have canonical
	// exec paths.
	valid bool
	// reason is the metav1.ConditionReason (NonCanonicalExecPath or
	// PolicyNotFound) when valid is false.
	reason string
	// message is the human-readable explanation.
	message string
	// transientReadError is true when the failure was a transient read error
	// (the caller requeues without failing the Loop).
	transientReadError bool
	// policyNameCollisions (P6a, D98): the policyRefs names that name BOTH a
	// namespaced AgentPolicy and a ClusterAgentPolicy (namespaced wins in the
	// resolution; the set is surfaced by agentPoliciesValid via the
	// transition-gated PolicyNameCollision Warning Event, never rejected).
	policyNameCollisions []string
}

// findInClusterNetworkAllow (I42e) delegates to the pure policy check. It
// catches an in-cluster network allow — an in-cluster name (mirroring the CRD
// CEL rule, so pre-rule objects and future CRD drift are caught), a loopback /
// unspecified / link-local hostname, or an IP literal inside the operator's
// pod/service CIDR — before the egress proxy is created.
func (r *LoopReconciler) findInClusterNetworkAllow(allows []string) (string, bool) {
	return policy.FindInClusterNetworkAllow(allows, r.PodCIDR, r.ServiceCIDR)
}

// findInClusterToolUpstream (D41, ADR-0008) catches an in-cluster tool
// upstream. The upstream is a base URL (scheme://host[:port][/prefix]); the
// check extracts the host and runs the same in-cluster logic as
// FindInClusterNetworkAllow (in-cluster name, loopback / unspecified /
// link-local IP, IP-in-pod/service-CIDR). Returns the offending upstream URL
// and true when any tool upstream is in-cluster. A userinfo-carrying URL
// (https://user:pass@host, D41b review) is rejected too: the embedded
// credential would bypass the tool proxy's credential boundary, so the
// upstream is malformed (toolUpstreamHost returns "") and flagged.
func (r *LoopReconciler) findInClusterToolUpstream(tools []coxv1alpha1.ToolSpec) (string, bool) {
	for _, t := range tools {
		if t.Upstream == "" {
			continue // the CEL rule requires upstream to be non-empty
		}
		u, err := neturl.Parse(t.Upstream)
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue // malformed URL; the proxy rejects it at dial time
		}
		if u.User != nil && u.User.String() != "" {
			return t.Upstream, true // userinfo: embedded credential (exfiltration path)
		}
		host := strings.ToLower(u.Hostname())
		if host == "" {
			continue
		}
		// Reuse the same in-cluster check as network allows. The host is a
		// bare hostname (no port), so I can check it directly against the
		// in-cluster hostname / IP ranges.
		if policy.IsInClusterHostname(host) {
			return t.Upstream, true
		}
		// IP literal inside the operator's pod/service CIDR (the only case
		// that needs operator config). The standard-range check above already
		// covers the RFC1918 / loopback / link-local / CGNAT ranges.
		if ip := net.ParseIP(host); ip != nil {
			for _, cidr := range []string{r.PodCIDR, r.ServiceCIDR} {
				if cidr == "" {
					continue
				}
				if _, ipnet, err := net.ParseCIDR(cidr); err == nil && ipnet.Contains(ip) {
					return t.Upstream, true
				}
			}
		}
	}
	return "", false
}

// toolUpstreamHost extracts the host part of a tool upstream URL
// (scheme://host[:port][/prefix]) via url.Parse (D41b review: string slicing
// mis-parses userinfo / query / fragment). Returns "" when the URL is
// malformed (no scheme, no host) or carries userinfo (https://user@host:
// the embedded credential is the exfiltration path the tool proxy exists
// to block — rejected, not parsed around). The host is lowercased and
// trailing-dot-trimmed (matching the network allow host extraction).
func toolUpstreamHost(upstream string) string {
	u, err := neturl.Parse(upstream)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	if u.User != nil && u.User.String() != "" {
		return "" // userinfo: the controller check rejects it (ToolUpstreamInCluster)
	}
	host := strings.ToLower(u.Hostname())
	return strings.TrimSuffix(host, ".")
}

// validateAgentPolicies checks that every referenced AgentPolicy exists and
// has canonical exec paths and no in-cluster network allows (I42e).
// Returns a policyValidationResult. The
// transientReadError field is true when the policy could not be read due to a
// transient error (not a NotFound), in which case the caller should requeue.
// R15 round 3: a missing or unreadable referenced policy is treated as
// not-valid (PolicyNotFound), not ignored (fail-closed).
// I42e: an in-cluster network allow (localhost / IP in pod/service CIDR) is
// rejected with reason InClusterAllow (PolicyValid=False + sandbox suspend,
// same fail-closed pattern as C6a's PolicyNotFound).
// Runs BEFORE ensureSandbox so a bad policy never creates a sandbox pod.
// validateAgentPolicies is the controller-level policy validation (the
// second line of defence after the CRD CEL rule): it walks every referenced
// policy's exec list (the eBPF translation's input) and rejects
// non-canonical paths. (P6a: it resolves refs through resolvePolicyRefs so a
// ClusterAgentPolicy ref is validated identically, and carries the D98
// collision set onto the success result so agentPoliciesValid can surface
// it.)
func (r *LoopReconciler) validateAgentPolicies(ctx context.Context, loop *coxv1alpha1.Loop) policyValidationResult {
	res, rerr := r.resolvePolicyRefs(ctx, loop)
	if rerr != nil {
		if apierrors.IsNotFound(rerr) {
			// Neither scope named the ref: the EXISTING unknown-policy gate
			// (fail-closed, unchanged by P6a).
			return policyValidationResult{valid: false, reason: "PolicyNotFound",
				message: fmt.Sprintf("%s not found (referenced by policyRefs)", rerr.Error())}
		}
		// Unreadable (transient error): fail closed, requeue.
		return policyValidationResult{valid: false, reason: "PolicyNotFound",
			message:            rerr.Error(),
			transientReadError: true}
	}
	unionNetwork := make([]string, 0)
	unionExec := make([]string, 0)
	unionTools := make([]coxv1alpha1.ToolSpec, 0)
	for i, name := range loop.Spec.PolicyRefs {
		spec := &res.specs[i]
		for _, e := range spec.Exec {
			if isNonCanonicalPath(e) {
				return policyValidationResult{valid: false, reason: "NonCanonicalExecPath",
					message: nonCanonicalExecMessage(res.kinds[i], name, e)}
			}
		}
		unionExec = append(unionExec, spec.Exec...)
		unionNetwork = append(unionNetwork, spec.Network...)
		unionTools = append(unionTools, spec.Tools...)
	}
	// D41c (ADR-0008): a union conflict — the same tool name with different
	// specs across the referenced policies — is unsolvable (which upstream /
	// credential / rules would the proxy serve?) and fails closed with
	// PolicyValid=False reason ToolConflict, the same fail-closed pattern as
	// the network union (C6a). Identical definitions are the idempotent
	// dedup case: one proxy.
	if conflicting, ok := conflictingTool(unionTools); ok {
		return policyValidationResult{valid: false, reason: "ToolConflict",
			message: fmt.Sprintf("AgentPolicy tool %q is declared with different specs across the referenced policies; a tool union conflict is unsolvable (drop one definition or make them identical)", conflicting)}
	}
	// D46 (owner decision (c)): exec fencing does not apply to the agent in
	// the MVP (the runner's shell tool calls spawn an open-ended set of
	// binaries, so an exact-path allow-list cannot describe an agent shell —
	// see ADR-0007's D46 section). A referenced exec list that omits the
	// runner's shell is a wedging misconfiguration (observed: 30 minutes of
	// no output under an enforcing Block policy), so it fails fast here
	// instead: the sandbox is never started. The check is over the UNION of
	// the referenced policies' exec lists — the same list the KubeArmor
	// translation allows.
	// I42e: reject in-cluster network allows. The CRD CEL rule handles the
	// .svc / .svc.cluster.local / localhost / 127.0.0.1 name cases at
	// admission; the controller catches the same name cases (mirrored, so pre-
	// rule objects and future CRD drift are caught), the other loopback /
	// unspecified / link-local forms, and the IP-in-pod/service-CIDR cases
	// (which need the operator's CIDR config).
	if offending, ok := r.findInClusterNetworkAllow(unionNetwork); ok {
		return policyValidationResult{valid: false, reason: "InClusterAllow",
			message: fmt.Sprintf("AgentPolicy network allow %q names an in-cluster target (.svc / .svc.cluster.local / cluster.local, localhost, a loopback / unspecified / link-local IP, or an IP in the pod or service CIDR); the agent's external egress is enforced by the egress proxy and an in-cluster target is an SSRF path", offending)}
	}
	// D41 (ADR-0008): reject in-cluster tool upstreams. The CRD CEL rule
	// handles the .svc / .svc.cluster.local / localhost / 127.0.0.1 name
	// cases at admission; the controller catches the same name cases
	// (mirrored, so pre-rule objects and future CRD drift are caught), the
	// other loopback / unspecified / link-local forms, and the
	// IP-in-pod/service-CIDR cases (which need the operator's CIDR config).
	if offending, ok := r.findInClusterToolUpstream(unionTools); ok {
		return policyValidationResult{valid: false, reason: "ToolUpstreamInCluster",
			message: fmt.Sprintf("AgentPolicy tool upstream %q names an in-cluster target (.svc / .svc.cluster.local / cluster.local, localhost, a loopback / unspecified / link-local IP, or an IP in the pod or service CIDR); an in-cluster tool upstream is an SSRF path", offending)}
	}
	// D46: the runner executes every tool call via "/bin/sh -c" (the non-runner
	// stand-in command is "sh -c sleep infinity"), so any referenced exec list
	// must include the runner's shell or the agent cannot run at all.
	// D154 (b): an adapter the operator declared shell-free
	// (--agent-harness name=image,shell=none) execs no shell at all, so its
	// exec list may fence the shell out of the whole sandbox pod — the
	// exemption is keyed on the Loop's harness, which the operator attested
	// shell-free. The operator's own init containers are shell-free too
	// (D154 (a), the coxswain-init binary), so the exemption does not wedge
	// the sandbox under a Block policy. An undeclared harness (including the
	// reference runner, harness empty) still passes through the check.
	harnessDeclaredShellFree := loop.Spec.Agent.Harness != "" && r.AgentHarnessShellFree[loop.Spec.Agent.Harness]
	if !harnessDeclaredShellFree && missingShellInExecList(unionExec) {
		return policyValidationResult{valid: false, reason: "ExecListMissingShell",
			message: fmt.Sprintf("D46: an agent exec list (%q) does not include the runner's shell %q (the runner runs every tool call via %q -c); exec fencing does not apply to the agent in the MVP — drop the agent exec list or add the shell. Exec fencing stays for the operator-owned proxies; per-tool agent proxies (no general shell) are the D41 follow-on", unionExec, runnerShellPath, runnerShellBase)}
	}
	return policyValidationResult{valid: true, policyNameCollisions: res.collisions}
}

// isNonCanonicalPath returns true if the path is non-canonical: it contains
// a '.' or '..' segment, a '//' (double slash), or ends with a '/'. The eBPF
// engine and the filesystem normalize such paths, so a non-canonical path
// that looks outside the writable mounts could resolve to one (e.g.
// "/usr/../tmp/git" or "/./tmp/git"). The CRD CEL XValidation catches the
// common case at admission (with items:MaxLength bounding the string length);
// the controller is the second line of defence (catches everything).
func isNonCanonicalPath(p string) bool {
	if strings.Contains(p, "..") {
		return true
	}
	// Catch '.' segments: "/./tmp/git" resolves to "/tmp/git".
	if strings.Contains(p, "/./") {
		return true
	}
	if strings.Contains(p, "//") {
		return true
	}
	if len(p) > 1 && strings.HasSuffix(p, "/") {
		return true
	}
	return false
}

// nonCanonicalExecMessage is the NonCanonicalExecPath PolicyValid gate's
// message. It names the RESOLVED kind (a `policyRefs` name with no
// namespaced AgentPolicy resolves to a ClusterAgentPolicy — the message must
// say which one; see P6a follow-ups, reviewer's finding K) and is a pure
// helper so the kind-naming is unit-testable without an API server (the
// CRD's CEL XValidation blocks seeding a non-canonical exec through the API
// in every write form, so no envtest spec can drive this gate end-to-end).
func nonCanonicalExecMessage(kind, name, path string) string {
	return fmt.Sprintf("%s %s: exec entry %q is non-canonical (no ., .., //, or trailing /)", kind, name, path)
}

// ensureVerifyJobIfActive is the ensureVerifyJob call gated on phase !=
// Paused, extracted to keep Reconcile within the gocyclo budget.
func (r *LoopReconciler) ensureVerifyJobIfActive(ctx context.Context, loop *coxv1alpha1.Loop) error {
	if loopPaused(loop) {
		return nil
	}
	// B2 fix: while the restore hold is active (the Restore condition is False,
	// reason StoppingWorkloads, StoppingSandbox, or DeletingPVC), do NOT create
	// a new verify Job. The verify Job mounts the workspace PVC, and a new
	// verify Job would re-mount the PVC (or a Terminating PVC) and hold it via
	// kubernetes.io/pvc-protection, stalling the restore. The restore must
	// complete (the hold clears with the True/Restored marker) before a new
	// verify Job is created.
	if r.b2RestoreHoldSuspended(loop) {
		return nil
	}
	return r.ensureVerifyJob(ctx, loop)
}

// ensureObservedGeneration sets loop.Status.ObservedGeneration to
// loop.Generation when they differ, returning whether it changed.
func (r *LoopReconciler) ensureObservedGeneration(loop *coxv1alpha1.Loop) bool {
	if loop.Status.ObservedGeneration != loop.Generation {
		loop.Status.ObservedGeneration = loop.Generation
		return true
	}
	return false
}

// ensureVerifyJobAndNetPolicies is the ensureVerifyJobIfActive +
// ensureVerifyNetworkPolicy pair, extracted to keep Reconcile within the
// gocyclo budget.
func (r *LoopReconciler) ensureVerifyJobAndNetPolicies(ctx context.Context, loop *coxv1alpha1.Loop) error {
	if err := r.ensureVerifyJobIfActive(ctx, loop); err != nil {
		return err
	}
	return r.ensureVerifyNetworkPolicy(ctx, loop)
}

// reconcileRequeueAfter is the trailing requeue decision, extracted to keep
// Reconcile within the gocyclo budget. The wall-clock RequeueAfters this
// reconcile can set: the 5s work requeue below, the P2d budget window, the
// R39 I144 memory-PVC re-announce window, and the F92 CRD-missing window. The
// EARLIEST of the last three wins, so none of them waits on a longer timer
// (the Event's re-announce, or the F92 re-check, while a budget window is
// ticking). The F92 window is NOT the shortest by construction — a
// nearly-elapsed wall clock returns the time it has left, and so does the
// memory-PVC re-announce window (surfaceMemoryPVCUnbound returns the remaining
// time in its five-minute quiet window, which can be seconds) — so it takes
// part in the same comparison instead of returning first (pi3 prereview-308
// finding 2). Note what the budget window is: it is the WALL-CLOCK remaining
// only (loop_p2d_budget.go sets it under maxWallClock; a token- or cost-only
// budget leaves it 0), so a token cap does not by itself produce a window.
// Its argument is the caller's f92HeldRequeue decision, which excludes a
// terminal Loop.
func (r *LoopReconciler) reconcileRequeueAfter(baseCommitSeeded bool, baseCommitPending, claimReadPending, verifyRequeue, deliverRequeue bool, budgetRequeue, memoryRequeue time.Duration, kaptCRDMissing bool) ctrl.Result {
	if !baseCommitSeeded && (baseCommitPending || claimReadPending || verifyRequeue || deliverRequeue) {
		return ctrl.Result{RequeueAfter: workRequeue}
	}
	// F92 P2-2: a Loop held because the KubeArmorPolicy CRD is missing is
	// otherwise idle (its spec does not change and nothing it references
	// changes when KubeArmor is installed), so it would stay held until some
	// unrelated event. Requeue on a bounded window: installing KubeArmor (or
	// restarting the operator) is then picked up within it. next is the earlier
	// of that window and the budget window (the memory window is compared
	// against it below).
	next := budgetRequeue
	if kaptCRDMissing && (next == 0 || kaptCRDMissingRequeue < next) {
		next = kaptCRDMissingRequeue
	}
	if memoryRequeue > 0 && (next == 0 || memoryRequeue < next) {
		return ctrl.Result{RequeueAfter: memoryRequeue}
	}
	if next > 0 {
		return ctrl.Result{RequeueAfter: next}
	}
	return ctrl.Result{}
}

// isTerminalPhase reports whether the given phase is a terminal phase
// (Succeeded or Failed). Paused is NOT terminal (the Loop can be resumed).
// Used by the loops-active gauge maintenance (B5a).
func isTerminalPhase(phase coxv1alpha1.LoopPhase) bool {
	return phase == coxv1alpha1.LoopPhaseSucceeded || phase == coxv1alpha1.LoopPhaseFailed
}
