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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// ApprovalMode selects how a Loop's plan is approved before it may move
// from Planning to Implementing (PLAN-BETA B3; PLAN.md Phase 4).
type ApprovalMode string

const (
	// ApprovalModeAuto is the default: no approval hold. The phase machine
	// advances Planning -> Implementing as soon as the runner completes the
	// Planning phase.
	ApprovalModeAuto ApprovalMode = "Auto"
	// ApprovalModeManual adds an AwaitingApproval hold after Planning:
	// the operator parks the Loop in AwaitingApproval when the runner
	// completes Planning, and advances only when the PlanApproved condition
	// is set (by the user, via cox approve). A plan change after approval
	// (PlanApproved.planHash != the new plan's hash) clears the condition and
	// re-enters the hold.
	ApprovalModeManual ApprovalMode = "Manual"
)

// OnVerifyFailAction is what happens when a verify's acceptance check FAILS
// (PLAN-BETA B4; PLAN.md Phase 6 remainder). It selects where the Loop goes
// when a check does not pass: Implement (the default) iterates back to
// Implementing (the agent re-works the failing check); Plan re-plans (the
// agent goes back to Planning with the failure summary fed into the next
// plan).
type OnVerifyFailAction string

const (
	// OnVerifyFailImplement is the default: a failed verify iterates back to
	// Implementing. The failed check's command, exit code and output tail go
	// into the next implementing prompt (status.verify.lastCheckFailure, T-119).
	OnVerifyFailImplement OnVerifyFailAction = "Implement"
	// OnVerifyFailPlan re-plans: a failed verify goes back to Planning with
	// the failure summary fed into the next planning prompt (reusing B3's
	// plan-feedback channel). The iteration is STILL incremented (the stall
	// detector and maxIterations count iterations across re-plans — a
	// re-plan is not a reset).
	OnVerifyFailPlan OnVerifyFailAction = "Plan"
)

// OnRejectAction is what happens when the user rejects the plan with a
// reason (PLAN-BETA B3; PLAN.md Phase 4).
type OnRejectAction string

const (
	// OnRejectReplan is the default: the operator sets PlanRejected and
	// re-enters Planning; the rejection reason is written to the workspace
	// for the next Planning prompt (fed into the re-plan).
	OnRejectReplan OnRejectAction = "Replan"
	// OnRejectFail is terminal: the operator sets PlanRejected and the Loop
	// is Failed with the PlanRejected reason.
	OnRejectFail OnRejectAction = "Fail"
)

// Approval holds the user-facing plan-approval settings (PLAN-BETA B3;
// PLAN.md Phase 4). It is operator-side only — the user sets it on the Loop
// spec; the operator reads it to decide whether to hold the phase machine
// at AwaitingApproval.
type Approval struct {
	// mode selects whether the plan requires explicit approval. Auto (the
	// default) never holds; Manual holds at AwaitingApproval until the
	// PlanApproved condition is set.
	// +kubebuilder:validation:Enum=Auto;Manual
	// +kubebuilder:default=Auto
	// +optional
	Mode ApprovalMode `json:"mode,omitempty"`

	// onReject is the operator's action when the PlanRejected condition is
	// True (the operator sets it from the user's one-shot reject
	// annotation). Replan (default) re-enters Planning with the rejection
	// reason fed to the next plan; Fail terminates the Loop as
	// Failed:PlanRejected.
	// +kubebuilder:validation:Enum=Replan;Fail
	// +kubebuilder:default=Replan
	// +optional
	OnReject OnRejectAction `json:"onReject,omitempty"`
}

// LoopPhase is the phase of a Loop's state machine.
// The full transition table is defined in docs/PLAN.md (Phase 1 implements it).
// +kubebuilder:validation:Enum=Pending;Planning;AwaitingApproval;Implementing;Verifying;Succeeded;Failed;Paused;CleaningUp
type LoopPhase string

const (
	LoopPhasePending          LoopPhase = "Pending"
	LoopPhasePlanning         LoopPhase = "Planning"
	LoopPhaseAwaitingApproval LoopPhase = "AwaitingApproval"
	LoopPhaseImplementing     LoopPhase = "Implementing"
	LoopPhaseVerifying        LoopPhase = "Verifying"
	// LoopPhaseSucceeded is the terminal success phase: a Verify result of
	// "pass". No more phase-machine work happens for this Loop (the one-shot
	// fork is done; no re-tasking - ADR-0003). The agent's workspace artifact
	// is the product; with spec.delivery.mode PullRequest, the deliver Job
	// then pushes the verified commit and opens the PR (S6) and records it in
	// status.delivery + the Delivered condition.
	LoopPhaseSucceeded  LoopPhase = "Succeeded"
	LoopPhaseFailed     LoopPhase = "Failed"
	LoopPhasePaused     LoopPhase = "Paused"
	LoopPhaseCleaningUp LoopPhase = "CleaningUp"
)

// DeliveredCondition is the S6 delivery condition type (phase Succeeded +
// spec.delivery.mode == PullRequest only). True + reason Delivered = the
// verified commit is pushed and the PR is open (see
// status.delivery). False + reason DeliveryFailed = the deliver Job
// definitively failed (init/push container failed); the deliver Job is not
// retried (one Job per verifiedCommit, backoffLimit 0) - the operator
// re-runs delivery by clearing status.delivery + the condition. False +
// reason InProgress = the deliver Job has not terminated yet. No condition
// (absent) = delivery not requested (mode None / unset).
const DeliveredCondition = "Delivered"

// Delivery condition reasons.
const (
	// ReasonDelivered: the verified commit is pushed and the PR is open.
	ReasonDelivered = "Delivered"
	// ReasonVerifyingDelivering: the reason on the Verifying condition while
	// the Loop passed verify and is held at phase Verifying until Delivered is
	// terminal (P5f, I98). Succeeded is set only after.
	ReasonVerifyingDelivering = "Delivering"
	// ReasonVerifyingJudging: the reason on the Verifying condition while the
	// Loop passed verify and the advisory Judge Job (ADR-0011) is running. The
	// hold releases when the Judge Job is terminal (verdict recorded), then the
	// delivery hold (if enabled) or Succeeded takes over.
	ReasonVerifyingJudging = "Judging"
	// ReasonDeliveryInProgress: the deliver Job has not terminated yet.
	ReasonDeliveryInProgress = "InProgress"
	// ReasonDeliveryFailed: the deliver Job definitively failed (an init or
	// the push container exited non-zero, or the push container reported a
	// rejection such as "refusing to push to the base branch").
	ReasonDeliveryFailed = "DeliveryFailed"
)

// CheckpointPolicy is how hard a Loop requires volume-snapshot checkpoints
// (D59, PLAN-BETA B1; PLAN.md Phase 3 says checkpoints are mandatory, but
// D59's owner decision makes that opt-in so installs on clusters without a
// snapshot CSI — including default kind — are not blocked).
type CheckpointPolicy string

const (
	// CheckpointPolicyBestEffort is the default: take a VolumeSnapshot of the
	// workspace PVC after a verify, passed or failed, when the cluster can (the
	// VolumeSnapshot CRD exists and the PVC's CSI driver has a
	// VolumeSnapshotClass). When it cannot (no CRD, or no VolumeSnapshotClass
	// for the PVC's CSI driver), the operator sets
	// CheckpointsAvailable=False with the named reason and carries on with the
	// A2 PVC-resume (the workspace PVC itself survives controller/sandbox
	// restarts). The condition is a VISIBLE fallback (I90: fallbacks surface
	// their failure before they degrade), never a silent one.
	CheckpointPolicyBestEffort CheckpointPolicy = "BestEffort"
	// CheckpointPolicyRequired fails the Loop at start (terminal
	// Failed:CheckpointUnavailable) when checkpoints are not possible (no
	// VolumeSnapshot CRD, or no VolumeSnapshotClass for the PVC's CSI driver).
	// This is PLAN.md Phase 3's mandatory-checkpoint semantics, applied only
	// to the Loops that ask for it.
	CheckpointPolicyRequired CheckpointPolicy = "Required"
)

// Workspace defines where a Loop's code comes from and how it is
// authenticated. The sandbox clones repo at ref on start and works on a
// single branch per Loop (docs/CONTEXT.md: "Workspace").
type Workspace struct {
	// repo is the git URL to clone. Accepts HTTPS (`https://…`), plain HTTP
	// (`http://…`, for in-cluster git servers such as a kind Gitea dev
	// fixture), SSH (`ssh://…`), and scp-style (`user@host:path`) remotes —
	// the init container's git client handles all four. Must be non-empty and
	// match the pattern.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^(https://|http://|ssh://|[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:).+`
	Repo string `json:"repo"`

	// ref is the branch, tag, or commit to check out. Defaults to the repo's
	// default branch when empty.
	//
	// The pattern is a character WHITELIST (F68), and it is defence in depth:
	// the value reaches the workspace and clone scripts as a git argument,
	// shell-quoted (F37), so the allowed set is the only set. Empty is allowed
	// (it means "the default branch", see above). Otherwise the characters are
	// [A-Za-z0-9._/@+] and '-', which excludes every shell metacharacter
	// ($ ; | & ` ' " < > ( ) { } ! space) and git's own forbidden ref
	// characters (~ ^ : ? * [ \) — but note that this is a whitelist, not an
	// assertion of git's structural rules: names git refuses on its own
	// (`a..b`, `x.lock`, a trailing `/`) can pass here and fail at clone time
	// with git's error, and any character not listed is refused here even if
	// git would accept it. The FIRST character may not be '-': a flag-only
	// ref-shaped argument (`-f`, `--all`, `--force`) is parsed by git as an
	// OPTION to the clone fetch. The first class is therefore the second class
	// minus '-', and the whole pattern is optional so that "" stays valid.
	// +optional
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9._/@+][A-Za-z0-9._/@+-]*)?$`
	Ref string `json:"ref,omitempty"`

	// gitCredentialSecret is the name of a Secret in the Loop's namespace
	// holding git credentials. It MUST be a standard kubernetes.io/basic-auth
	// Secret carrying the keys 'username' and 'password' (the same shape as the
	// samples 'samples-git-cred'); the workspace init container mounts ONLY
	// those two keys and passes them to the fetch as a Basic-auth
	// http.extraHeader (nothing is written or persisted).
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	GitCredentialSecret string `json:"gitCredentialSecret,omitempty"`

	// sizeLimit is the requested capacity of the Loop's workspace PVC (the RWO
	// volume the sandbox mounts at /workspace: the clone, the agent's working
	// tree and the phase artifacts). When set, the operator requests the PVC
	// at this size (workspacePVCSpec), and the checkpoint restore path
	// recreates it at the same size (the restore reuses workspacePVCSpec, so
	// the restore keeps the Loop's size). When unset, the platform default
	// (1Gi) applies. T-68: the A0.2 step 4 probe (docs/ADOPTION-DEFECTS.md)
	// filled the fixed 1Gi mid-compile (git index write "Out of diskspace"),
	// so compile-heavy work should declare ~2-4Gi.
	//
	// Immutable once set, like the tmpSizeLimit fields (T-20/T-26): changing
	// or removing it is rejected, because the operator never rewrites an
	// existing PVC's spec, so a new value could not take effect on it — a
	// human recreates the Loop (or a fork) with the larger size. Adding it to
	// a Loop created without it is accepted, but the existing PVC keeps its
	// size; only a PVC created afterwards (a restore) uses the added value.
	// No min/max bounds.
	// +optional
	// +kubebuilder:validation:Pattern="^[0-9]+(Mi|Gi|T)?$"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="sizeLimit is immutable (the workspace PVC size cannot change)"
	SizeLimit string `json:"sizeLimit,omitempty"`
}

// VerifyConfig declares the acceptance checks — the only gate to Succeeded.
// In Phase 0 these are recorded but not executed (execution lands in Phase 1).
type VerifyConfig struct {
	// acceptanceChecks are user-authored shell commands run in the workspace.
	// Exit code 0 is a pass. These are the ONLY gate that can flip a Loop to
	// Succeeded; their source files are protected paths.
	//
	// Bounds (F68): at most 16 checks, each 1..4096 bytes and containing a
	// non-whitespace character. The checks run SERIALLY inside one verify Job
	// whose activeDeadlineSeconds is 900 (F53) — the deadline is per Job, not
	// per check — so 16 is the point where one hung check still leaves the rest
	// a realistic share of the budget. The contents stay unrestricted (a check
	// is a shell command and quoting is shellQuote's job, F37); only blank and
	// absurdly long entries are rejected here.
	// +listType=atomic
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=4096
	// +kubebuilder:validation:items:Pattern=`\S`
	AcceptanceChecks []string `json:"acceptanceChecks,omitempty"`

	// preset selects the per-language protected-path glob set used by the
	// TamperedVerify glob diff (ADR-0005 D16). The operator cannot infer the
	// repo's language, so the preset is explicit. "go" (the default) expands to
	// **/*_test.go, **/testdata/**, go.mod, go.sum; "none" uses only
	// protectedPaths; "protectedPathsOverride" or preset none replaces the set
	// entirely.
	// +kubebuilder:validation:Enum=go;none
	// +kubebuilder:default=go
	// +optional
	Preset string `json:"preset,omitempty"`

	// protectedPaths are glob patterns of paths the agent must not change
	// (ADR-0005 D10). They ADD to the preset's glob set; a change to any of
	// them between baseCommit and verifiedCommit is TamperedVerify (terminal).
	// A check that calls `make` should list `Makefile` here explicitly.
	// +listType=atomic
	// +optional
	ProtectedPaths []string `json:"protectedPaths,omitempty"`

	// protectedPathsOverride, when true, replaces the preset's glob set with
	// only protectedPaths (ADR-0005 D16). Equivalent to preset: none.
	// +optional
	ProtectedPathsOverride bool `json:"protectedPathsOverride,omitempty"`

	// onVerifyFail is the operator's action when a verify's acceptance check
	// FAILS (PLAN-BETA B4; PLAN.md Phase 6 remainder). Implement (the
	// default) iterates back to Implementing with the failed check's command,
	// exit code and output tail in the next implementing prompt
	// (status.verify.lastCheckFailure). Plan sends the Loop back to
	// Planning with the failure summary fed into the next planning prompt
	// (reusing B3's plan-feedback channel, .coxswain/plan-feedback, written
	// by the phase-init from the durable status field
	// status.verify.lastFailureSummary). A re-plan still increments the
	// iteration (the stall detector and maxIterations count iterations across
	// re-plans — a re-plan is not a reset); with approval.mode Manual the
	// re-plan goes through AwaitingApproval again (the new plan needs
	// approval).
	// +kubebuilder:validation:Enum=Implement;Plan
	// +kubebuilder:default=Implement
	// +optional
	OnVerifyFail OnVerifyFailAction `json:"onVerifyFail,omitempty"`

	// image is the container image the check-* acceptance-check containers
	// run (S5a: the acceptance checks are user commands that may need a
	// toolchain — `go test` needs a Go image, not the operator's git image).
	// It is separate from the trusted git image the clone-base / import-agent /
	// tamper containers run, which never runs user commands. The image MUST
	// carry a POSIX shell (the checks run via /bin/sh -c), safe.directory
	// support is carried by env, not the image. When empty, the operator uses
	// its default check image (the controller's --verify-image flag when set,
	// else a built-in Go image so `go build` / `go test` checks work out of
	// the box).
	// +optional
	Image string `json:"image,omitempty"`

	// resources sets the CPU, memory and ephemeral-storage resources of the
	// check-* containers — the acceptance-check inits, the only containers in
	// the verify Job that run agent-authored code (the checks run over the
	// agent's tree, F58). It does NOT move the trusted inits (clone-base,
	// import-agent, tamper, artifact) or the no-op main: they run operator
	// scripts on the operator's own images and keep the operator's constants.
	//
	// The operator defaults are requests cpu 250m / memory 256Mi and limits
	// cpu 2 / memory 2Gi (plus an ephemeral-storage request 8Gi / limit 8Gi for
	// the scratch — the pair tracks the 8Gi default scratch since T-91): enough for the shipped samples' `go build` / `go test` with
	// a cold cache, small enough that a runaway check cannot take the node.
	// The values are merged PER RESOURCE NAME over those defaults, so setting
	// only limits.memory keeps every other default — including the
	// operator-owned ephemeral-storage entry. A resource name set here WINS for
	// that name (the merge has no operator-wins exception, ephemeral-storage
	// included): the hard disk bound is the per-check emptyDir SizeLimit, which
	// this field cannot change, so a LOWER ephemeral-storage limit only makes
	// the kubelet evict the check sooner and a higher one does not give it more
	// room. There is no cap on the values upward: the Loop author owns the
	// checks (D21), and a heavier toolchain raises them here.
	//
	// LOWERING a limit is supported and repaired: because each name merges
	// independently, a request could otherwise end up ABOVE its own limit (the
	// default requests are 250m cpu / 256Mi memory / 8Gi ephemeral-storage), and
	// a container whose request exceeds its limit is an INVALID Job — the API
	// server rejects it and the Loop would sit in Verifying with no Event. So
	// after the merge, for each resource name whose effective request exceeds
	// its effective limit, the operator lowers the REQUEST to the limit (it
	// never raises a request and never moves a limit):
	// limits.memory: 128Mi runs the check with 128Mi/128Mi, and
	// limits.ephemeral-storage: 512Mi with 512Mi/512Mi. Raising a request WITHOUT
	// raising the limit therefore changes nothing: requests.memory: 4Gi alone
	// runs the check at the default 2Gi limit (lowered to 2Gi/2Gi), so a check
	// that needs more room raises limits.memory.
	//
	// Only `requests` and `limits` are honoured. `claims` (ResourceClaim) is
	// IGNORED: a claim is resolved through the pod's own claim set, which the
	// operator's Job template does not carry, so a claim could never be
	// satisfied here — setting one has no effect rather than building an
	// unschedulable Job. The schema accepts it because the field is a whole
	// ResourceRequirements; the operator copies only the two maps.
	//
	// The scratch emptyDir bound is spec.verify.tmpSizeLimit, NOT part of this
	// field (ADR-0013): the emptyDir SizeLimit is what actually caps the disk
	// a check can write (an ephemeral-storage limit only makes the kubelet
	// evict sooner), so raising the scratch is a tmpSizeLimit, not a resources
	// entry here. This field still wins per resource name for the containers'
	// cpu/memory/ephemeral-storage pair (the ephemeral pair defaults to
	// tmpSizeLimit, so a lowered limit below the scratch is held —
	// VerifyScratchValid=False). A check the kubelet OOM-kills or evicts is
	// never blamed on the agent: it is a verify INFRA failure (an infra
	// retry, then Failed:VerifyInfraFailed), and the fix is to raise
	// limits.memory or tmpSizeLimit, not the check command.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// tmpSizeLimit is the SizeLimit of the verify Job's scratch emptyDir
	// volumes (ADR-0013): the per-check /tmp (check-tmp-<i>), the canary's
	// check-tmp-canary, the tamper init's tamper-tmp and the scan init's
	// bounded "scan" volume — every emptyDir that carried the platform
	// default. When set, the operator sizes all of them at this value and
	// raises the check containers' DEFAULT ephemeral-storage request/limit
	// pair to it as well (the pair tracks the scratch: the request makes the
	// scheduler account for the scratch the check can actually use, and the
	// limit makes the kubelet evict THIS pod — not the node's neighbours —
	// when it is full). When unset, the platform default (8Gi since T-91) applies:
	// 8Gi fits two cold `go build` / `go test` checks of a real
	// Kubernetes-operator monorepo (the t23 eval failed with a 4Gi override,
	// and the pre-T-91 1Gi default is far below that).
	//
	// Bounded by the check container's ephemeral-storage limit: when
	// spec.verify.resources.limits.ephemeral-storage is set LOWER than this
	// value, the Loop is held in validateStep (VerifyScratchValid=False + a
	// Warning Event naming both values and the fix) — a sizeLimit above the
	// container's limit is meaningless, the pod limit fires first. (The
	// default pair follows this value, so an unset resources cannot exceed it.)
	// Immutable: the verify Job's pod template is immutable and the operator
	// never mutates a running Job, so a new value applies to the next verify
	// Job (a new pin) at the earliest — a human recreates the Loop (or a fork)
	// with the larger size, like the agent-side tmpSizeLimit.
	// +optional
	// +kubebuilder:validation:Pattern="^[0-9]+(Mi|Gi|T)?$"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="tmpSizeLimit is immutable (the verify Job's emptyDir sizeLimit cannot change)"
	TmpSizeLimit string `json:"tmpSizeLimit,omitempty"`

	// judge opts the Loop into the advisory Judge (ADR-0011): after the
	// acceptance checks pass, a Judge Job is asked whether the change meets
	// the goal without gaming the acceptance. It is ADVISORY — it is never
	// the only gate and never changes Succeeded (D122). It is never
	// defaulted: a Loop without it behaves exactly as before (no Judge Job,
	// no JudgeVerdict condition, no model call).
	// +optional
	Judge *JudgeConfig `json:"judge,omitempty"`
}

// JudgeConfig declares the opt-in advisory Judge (ADR-0011). The Judge runs
// after the acceptance checks pass, through the Loop's model proxy (D123),
// and its verdict is advisory: a false verdict holds the delivered PR to a
// draft, nothing more. The XValidation on the type enforces the ADR's
// "no default" line: an enabled Judge must carry its cap — {enabled: true}
// without maxTokens is rejected at admission. The rule is attached to the
// TYPE (not a field): a field-level rule would set self to the scalar field
// (the CEL compiler rejects field selection on a bool or int), while on the
// type self is the JudgeConfig object.
// +kubebuilder:validation:XValidation:rule="!self.enabled || has(self.maxTokens)",message="maxTokens is required when the Judge is enabled"
// +kubebuilder:validation:XValidation:rule="has(self.modelEndpoint) == has(self.endpointSecretRef)",message="judge modelEndpoint and endpointSecretRef must be set together"
type JudgeConfig struct {
	// enabled turns the Judge on for this Loop. Never defaulted — without it
	// (or with it false) no Judge Job is created and nothing in the phase
	// machine or the PR draft computation changes (ADR-0011, D122).
	Enabled bool `json:"enabled"`

	// maxTokens caps the Judge's model call output: the Judge sets the model
	// request's max_tokens to this cap (the 256 KiB diff cap bounds the
	// input, ADR-0011). No default: an enabled Judge without a cap is
	// incomplete and is rejected at admission (the XValidation above), not
	// silently capped — enforced by the object-level XValidation on the type
	// (a field-level rule cannot reference sibling fields: self would be the
	// scalar). An explicit maxTokens: 0 is never admitted for an enabled
	// Judge: YAML 0 fails Minimum=1, and a Go zero value is omitted and
	// fails the XValidation.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=32768
	// +optional
	MaxTokens int64 `json:"maxTokens,omitempty"`

	// model is the model the Judge asks for, through the Loop's own model
	// proxy and endpoint (D132). Empty means the Loop's spec.agent.model
	// (D123). A Judge on a different endpoint is J5b.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Model string `json:"model,omitempty"`

	// modelEndpoint is the Judge's own model server (host:port), reached
	// through the Judge's own model proxy (<loop>-jproxy), metered into the
	// Loop's totals (D132, ADR-0009). Empty = the Loop's proxy and endpoint.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9]([a-z0-9.-]*[a-z0-9])?:[0-9]{1,5}$"
	// +kubebuilder:validation:XValidation:rule="self == '' || int(self.split(':')[1]) > 0 && int(self.split(':')[1]) <= 65535",message="modelEndpoint port must be 1-65535"
	// +kubebuilder:validation:XValidation:rule="self == '' || self == oldSelf",message="judge modelEndpoint is immutable (the Judge proxy NetworkPolicy cannot change)"
	// +optional
	ModelEndpoint string `json:"modelEndpoint,omitempty"`

	// endpointSecretRef names the Secret with the Judge endpoint's API key,
	// mounted only into the Judge's proxy. Set together with modelEndpoint.
	// Immutable for the same reason as the Loop's spec.agent.endpointSecretRef
	// (the proxy pod's spec.volumes is immutable). No key-removal parent rule
	// for this pair: both field rules allow the empty value (self == ''), so
	// removing the key is the designed "no judge endpoint of its own" state,
	// not an immutability bypass.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:XValidation:rule="self == '' || self == oldSelf",message="judge endpointSecretRef is immutable (the Judge proxy pod's spec.volumes cannot change)"
	// +optional
	EndpointSecretRef string `json:"endpointSecretRef,omitempty"`
}

// CheckOutputState says how much of a check's output was recorded (T-73).
// +kubebuilder:validation:Enum=complete;truncated;not-recorded
type CheckOutputState string

const (
	// CheckOutputComplete: output is everything the check printed.
	CheckOutputComplete CheckOutputState = "complete"
	// CheckOutputTruncated: output is a marker line and the end of what the
	// check printed.
	CheckOutputTruncated CheckOutputState = "truncated"
	// CheckOutputNotRecorded: there was no record to read, or it did not fit
	// the total cap; output is empty.
	CheckOutputNotRecorded CheckOutputState = "not-recorded"
)

// VerifyCheckOutput is one acceptance check's recorded output (T-73).
type VerifyCheckOutput struct {
	// check is the verify Job's check container name (check-<i>, the index
	// into spec.verify.acceptanceChecks).
	// +kubebuilder:validation:MaxLength=16
	Check string `json:"check"`

	// output is the recorded output; empty for a silent check.
	// +kubebuilder:validation:MaxLength=4096
	// +optional
	Output string `json:"output,omitempty"`

	// state says how much of the output this is.
	State CheckOutputState `json:"state"`
}

// VerifyStatus is the operator's record of the last verify run's evidence
// (ADR-0005 D14). The values are kubelet-recorded container exit codes from
// the verify Job's pod, never result.json claims. The object's presence means
// the operator has read a verify Job's pod at least once — the object is never
// cleared (a new pin clears the per-pin fields instead), so presence does NOT
// mean the CURRENT iteration's Job was seen. `iteration` names the iteration
// whose outcome was applied; it is not cleared when a new pin is set, so it is
// the outcome signal the checkpoint step keys off (F83d).
//
// Integrity note (ADR-0005 D12, corrected by F47): loops/status is NOT
// operator-only. The editor role grants update/patch on it so cox approve and
// cox reject can write the approval conditions, which also means anyone bound
// to that role can write any status field. The operator writes valid values,
// and every consumer that ACTS on a status value must validate it first: the
// checkpoint GC and the lost-PVC restore check the name shape and that the
// VolumeSnapshot carries this Loop's label before deleting or restoring from
// it. The tamper decision (F83c) reads the verify Job's pod, never this
// status: the recorded evidence here is provenance for `cox describe` and the
// delivered PR body, so a status write alone cannot fail a Loop. Narrowing
// the editor role is an owner decision.
type VerifyStatus struct {
	// verifiedCommit is the SHA the evidence was measured at (ADR-0005 D11). The
	// operator copies the pin it wrote on entering Verifying
	// (status.currentVerify.verifiedCommit), so it always equals the pin it was
	// recorded under (F83c): the freshness of the evidence is enforced by
	// reading the verify Job's pod, not by comparing this field.
	// +optional
	VerifiedCommit string `json:"verifiedCommit,omitempty"`

	// jobName is reserved and not currently written: the verify Job's name is
	// derivable from the Loop name and iteration (verifyJobName), so it is not
	// recorded, and the pod-to-Job binding is the UID (tamperJobUID). Writing it
	// would allocate status.verify on every Verifying reconcile before any
	// evidence exists (F83d).
	// +optional
	JobName string `json:"jobName,omitempty"`

	// iteration is the Loop iteration the verify ran at (recorded when the
	// verify outcome is applied). The checkpoint for this verify is named
	// checkpoint-<loop>-iter-<iteration>. The operator records it so the
	// checkpoint step can key off the recorded outcome (not the current
	// iteration, which may have been incremented on the iterate path).
	// nil means no completed verify has been recorded yet (iteration 0 is a
	// valid recorded value, so an int with omitempty would be ambiguous).
	// +optional
	Iteration *int32 `json:"iteration,omitempty"`

	// tamperJobUID is the UID of the verify Job whose pod produced
	// tamperExitCode (F83): provenance for the record. The tamper DECISION reads
	// the verify Job's pod itself (verifyOutcome), never this status, so a
	// status write cannot fail a Loop (F83c).
	// +optional
	TamperJobUID string `json:"tamperJobUID,omitempty"`

	// tamperExitCode is the tamper-check init container's exit code. A NON-NIL
	// value means the operator copied it from a TERMINATED tamper init container
	// (0 = clean, non-zero = a protected path differs between baseCommit and
	// verifiedCommit). nil means no evidence (never ran, Job crashed before the
	// tamper container finished, or status was lost) — and nil is NEVER treated
	// as clean (D24 fail-closed). The tamper decision does not read this field
	// (F83c): it reads the verify Job's pod (verifyOutcome), so this is the
	// operator's record of what that read produced, and the source of the
	// delivered PR body's tamper line (loop_deliver_description.go). Nothing
	// else reads it today (F83d).
	// +optional
	TamperExitCode *int32 `json:"tamperExitCode,omitempty"`

	// lastCheckResults carries the per-check exit codes from the last verify run
	// (one entry per acceptance check, in order) to feed forward (B3). A nil entry
	// means that check did not run (I14 NotRun); a non-nil 0 means it ran and
	// passed. B3 distinguishes the two.
	//
	// The operator records a still-running or never-run check as the -1 sentinel
	// (the API server rejects a nil element): -1 means "no exit code yet" — the
	// check is still running, or it was not in the pod status at all — and is NOT
	// a pass. The B1 milestone check treats any non-zero entry (including -1) as
	// "the verify did not pass", so a -1 entry never flips a checkpoint into a
	// milestone.
	// +listType=atomic
	// +optional
	LastCheckResults []*int32 `json:"lastCheckResults,omitempty"`

	// lastFailureSummary is the DURABLE operator summary of the most recent
	// FAILED verify check (PLAN-BETA B4; PLAN.md Phase 6 remainder). It is set
	// by the operator when a verify's acceptance check fails AND
	// spec.verify.onVerifyFail is Plan (the re-plan action): the phase-init
	// container reads it to write .coxswain/plan-feedback (reusing B3's
	// plan-feedback channel — the same file the user's rejection reason rides
	// in) so the next planning prompt addresses the failure. It is CLEARED when
	// the Loop leaves the re-plan (a verify succeeds, or a check fails again
	// with a fresh summary overwriting the prior — the operator sets it fresh
	// on every failed verify, so a stale summary from a prior iteration never
	// leaks into a later plan). An empty value means no failed-verify summary
	// to feed (the plan-feedback file is removed, the same as B3's empty
	// rejection reason). The operator is the sole writer (ADR-0004); the
	// runner never writes status.
	// +optional
	LastFailureSummary string `json:"lastFailureSummary,omitempty"`

	// lastCheckFailure is what the next Implementing run is told about the most
	// recent failed verify when spec.verify.onVerifyFail is Implement (T-119):
	// the check's command, its exit code and the end of its output (at most 2048
	// bytes of it). The phase-init container writes it to
	// .coxswain/verify-feedback. A new failure replaces it. A passing verify, a
	// re-plan (onVerifyFail Plan) and a rollback clear it. The output is what the
	// agent's code made the check print, so it is untrusted text.
	// +optional
	LastCheckFailure string `json:"lastCheckFailure,omitempty"`

	// checkOutputs is the operator's record of what each acceptance check
	// printed on the PASSING verify of verifiedCommit (T-73), one entry per
	// check, read from the verify pod's termination messages (never a pod
	// log, never a runner claim). It is written in the same status write as
	// the pass, replaced as a whole, and cleared with the other per-pin
	// evidence. The output is what the agent's code made the check print, so
	// it is untrusted text. The delivered PR body shows it only when
	// verifiedCommit names the current pin.
	// +listType=map
	// +listMapKey=check
	// +kubebuilder:validation:MaxItems=16
	// +optional
	CheckOutputs []VerifyCheckOutput `json:"checkOutputs,omitempty"`

	// dyingCheck is the name of the verify container (an acceptance check
	// check-<i>, or a gate init) that was LAST OBSERVED RUNNING while the verify
	// Job's pod was alive (T-90 AC1). The operator records it durably on every
	// Verifying reconcile in which the pod is present and a check has not yet
	// terminated, and overwrites it when the running check changes. It survives
	// the pod's deletion: when the Job's activeDeadlineSeconds kill removes the
	// pod before the operator's decision read, the dying-check clause still
	// names the check that hung. Untrusted text is never stored here (the name
	// is an operator-generated container name, not check output).
	// +optional
	DyingCheck string `json:"dyingCheck,omitempty"`

	// dyingCheckTail is the last output of dyingCheck as the operator read it
	// while the pod was alive (T-90 AC1): the tail of dyingCheck's container
	// log, clipped, captured when the running check changed. It is the durable
	// fallback for the dying-check clause when the pod (and its log) is already
	// gone at decision time. The log text is what the check printed, so it is
	// untrusted text; the operator only clips and carries it, never acts on it.
	// +optional
	DyingCheckTail string `json:"dyingCheckTail,omitempty"`

	// infraAttempts is the number of verify Job attempts the operator has made
	// for this verifiedCommit after a verify INFRASTRUCTURE failure (I65):
	// a trusted init (clone-base / import-agent) terminated non-zero, or the
	// Job went Failed with no check ever running. It is a per-verified-commit
	// attempt count, exactly like tamperExitCode and lastCheckResults: it
	// rides the pin's evidence record and is NOT an iteration (an infra failure
	// says nothing about the agent's work and must not burn a
	// maxIterations cycle). The operator recreates the Job a bounded number of
	// times (the verifyInfraRetries cap, the controller's constant) and fails
	// the Loop with the VerifyInfraFailed reason once the bound is exhausted.
	//
	// I65 P1-A: it counts at most ONE attempt per Job UID (see infraJobUID).
	// The operator's infra-retry deletes the failed Job (background
	// propagation) and recreates it with the SAME NAME on the next reconcile;
	// on a real cluster the old Job's pod lingers until the GC removes it,
	// and without the UID guard every reconcile would re-read that stale
	// failed pod and burn another attempt (one flake burning every retry
	// before a single retried Job runs).
	//
	// Reset rule for the attempt counters in this API (F48e; the same rule
	// applies to status.agent.infraAttempts, whose boundaries are listed on
	// that field): a count is ended only at an EPISODE BOUNDARY the operator
	// decides on — here, a new pin (advancePhaseFromClaim zeroes the count and
	// this UID guard when the verifiedCommit changes). It is NEVER ended
	// because the counted object's UID changed: the operator's own retry
	// recreates the object (a new verify Job, a new Sandbox), so a "the UID
	// differs, reset" rule makes the bound unreachable by construction. That
	// was the F6/F48b defect: the retry re-emitted "attempt 1 of 3" on every
	// recreate and the bound never tripped. The UID guard has the OPPOSITE
	// job: it stops a re-read of the SAME failed object from counting (and so
	// from deleting it) twice.
	// +kubebuilder:validation:Minimum=0
	// +optional
	InfraAttempts int32 `json:"infraAttempts,omitempty"`

	// infraJobUID is the UID of the verify Job whose infra-failure was most
	// recently counted into infraAttempts (I65 P1-A). It is the "one attempt
	// per Job UID" guard: the operator increments infraAttempts only when the
	// failing Job's UID differs from the one already recorded here. A
	// recreated Job has a new UID (the operator's infra-retry deletes the
	// failed Job and ensureVerifyJob creates a fresh one), so the first
	// infra-failure on the new Job is counted (the stale pod of the old Job
	// does not re-count), while a re-read of the SAME failing Job (the pod
	// lingering, the reconcile re-running) does not double-count. An empty
	// value means no attempt has been counted yet.
	// +optional
	InfraJobUID string `json:"infraJobUID,omitempty"`
}

// CurrentVerifyStatus is the operator's pin of the current iteration's verified
// commit (D11/D27). The operator writes verifiedCommit on entering Verifying
// (resolved from the branch head it read itself, never from the agent). A stale
// pin cannot be re-used as evidence because the verify pod is bound to the
// current Job by UID (status.verify.tamperJobUID is provenance only — F83c).
type CurrentVerifyStatus struct {
	// verifiedCommit is the SHA the operator resolved from the Loop branch head
	// at Verifying start and pinned for this iteration (D11). The verify Job
	// checks out exactly this SHA, and the F83 writer records the same value in
	// status.verify.verifiedCommit (the record is provenance; it is not what
	// decides — F83c).
	// +optional
	VerifiedCommit string `json:"verifiedCommit,omitempty"`
}

// PolicyStatus is the operator's record of the effective AgentPolicy for the
// agent (ADR-0007 Q2). It is set by the operator only; the agent has no write
// path to it.
type PolicyStatus struct {
	// effectiveHash is the SHA-256 of the canonical effective allows (the union
	// of the allows across every AgentPolicy the Loop references, with the
	// platform-minimum endpoints). It lets the decision audit show what the agent
	// was allowed to do in each iteration (D32). Empty when no policy is applied.
	// +optional
	EffectiveHash string `json:"effectiveHash,omitempty"`

	// kaptSpecHash is the SHA-256 of the canonical JSON of the rendered
	// KubeArmorPolicy spec (the agent Kapt). The operator records it when it
	// applies the policy; the static enforcement check (A1) recomputes it from
	// the live policy and compares, so a tampered or stale spec is detected
	// (D52 fact 3). Empty when no policy is applied.
	// +optional
	KaptSpecHash string `json:"kaptSpecHash,omitempty"`

	// blockedCount is the number of actions the engine has blocked for this Loop
	// (ADR-0007 Q5 / C8). It is derived by the operator from the engine's alert
	// stream; a relay outage must surface as "unknown", not zero (I32). When the
	// audit stream is degraded (a gap or outage) the count is a proven lower
	// bound and the PolicyBlocked condition message says so (ADR-0016 layer 2). +optional
	BlockedCount *int64 `json:"blockedCount,omitempty"`

	// auditOnlyIgnored names the auditOnly policies whose flag had no effect
	// because an enforcing policy is also referenced (P6b, D108: the Loop
	// enforces the union of the allows). Empty when learn mode applies or no
	// policy is auditOnly.
	// +optional
	AuditOnlyIgnored []string `json:"auditOnlyIgnored,omitempty"`
}

// LoopSettings holds the loop-level knobs.
type LoopSettings struct {
	// maxIterations caps the plan→implement→verify cycles.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=10
	MaxIterations int `json:"maxIterations,omitempty"`

	// stallAfter is the number of CONSECUTIVE verify-failure iterations (with
	// identical normalised failing output, P2e) before the stall detector
	// fires. nil or 0 reads as the PLAN.md default of 3 (the CRD does not
	// default it; the operator's effectiveStallConfig does — P2c).
	// +kubebuilder:validation:Minimum=1
	// +optional
	StallAfter *int32 `json:"stallAfter,omitempty"`

	// modelTimeoutSeconds bounds ONE model request from the agent runner (F46).
	// Absent uses the runner default (120s). The runner retries a timed-out
	// request up to 3 more times with 2s/4s/8s backoff, so the worst case is
	// 4 x this value + 14s. Raise it for a slow self-hosted model; the
	// operator passes it to the agent container as COX_MODEL_TIMEOUT.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600
	// +optional
	ModelTimeoutSeconds *int32 `json:"modelTimeoutSeconds,omitempty"`

	// shellTimeoutSeconds is the time limit for ONE shell command that the
	// agent runs (T-133). Absent uses the runner default (300s). At the limit
	// the runner stops the command and tells the agent why. Raise it for a
	// repository that takes longer to build or test; a command that hangs then
	// wastes up to this long. Only the reference runner reads it; the operator
	// passes it to the agent container as COX_SHELL_TIMEOUT.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600
	// +optional
	ShellTimeoutSeconds *int32 `json:"shellTimeoutSeconds,omitempty"`

	// maxSteps caps the model rounds (one model call + one shell command each)
	// per phase run of the agent runner (T-28). Absent uses the runner default
	// (25). A run that reaches the cap without a final answer exits blocked
	// ("maxSteps reached without a final answer"); the operator counts and caps
	// that blocked claim (the PhaseBlocked hold, bounded and surfaced as a
	// condition), so a run that cannot finish the phase fails the Loop in a
	// bounded time rather than restarting forever. Raise it for goals that need
	// a longer agent session; the operator passes it to the agent container as
	// COX_MAX_STEPS.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=500
	// +optional
	MaxSteps *int32 `json:"maxSteps,omitempty"`

	// planMaxBytes caps the PLAN.md the planning run writes (T-29). The
	// runner cuts a longer answer at the cap and ends the cut file with a
	// visible truncation marker. Absent uses the runner default (16384
	// bytes). Raise it for long plans; the operator passes it to the agent
	// container as COX_PLAN_MAX_BYTES (the runner fails at startup on a
	// value outside this range).
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65536
	// +optional
	PlanMaxBytes *int32 `json:"planMaxBytes,omitempty"`

	// stallAction is the action taken when the stall detector fires.
	// +kubebuilder:validation:Enum=Fail;Pause;Continue
	// +kubebuilder:default=Fail
	// +optional
	StallAction StallAction `json:"stallAction,omitempty"`
}

// StallAction is the action the stall detector takes when it fires (P2c/P2e).
// +kubebuilder:validation:Enum=Fail;Pause;Continue
type StallAction string

const (
	// StallActionFail fails the Loop (phase Failed, reason Stalled).
	StallActionFail StallAction = "Fail"
	// StallActionPause pauses the Loop (phase Paused, pausedReason Stall).
	StallActionPause StallAction = "Pause"
	// StallActionContinue keeps the Loop running (the Stalled condition is
	// True, the phase is unchanged).
	StallActionContinue StallAction = "Continue"
)

// BudgetExceededAction is the action taken when any spec.budget cap is hit
// (P2c/P2d).
// +kubebuilder:validation:Enum=Pause;Fail
type BudgetExceededAction string

const (
	// BudgetExceededActionPause pauses the Loop (phase Paused,
	// pausedReason Budget).
	BudgetExceededActionPause BudgetExceededAction = "Pause"
	// BudgetExceededActionFail fails the Loop (phase Failed, reason
	// BudgetExceeded).
	BudgetExceededActionFail BudgetExceededAction = "Fail"
)

// DecimalString is a decimal number as a string (e.g. "0.0021"), used for
// budget money and price values where a float would lose or add precision.
type DecimalString string

// ModelPrices is the per-Loop override of the cluster-wide model prices
// (P2c, item 11). Precedence for the cost derivation (P2d): the Loop's
// modelPrices > the coxswain-model-prices ConfigMap > (no prices → the cost
// cap is inert, fail-closed).
type ModelPrices struct {
	// promptUsdPerMtok is the prompt price in USD per million tokens
	// (decimal string, e.g. "0.30").
	// +kubebuilder:validation:Pattern=`^\d+(\.\d+)?$`
	// +kubebuilder:validation:MinLength=1
	// +optional
	PromptUsdPerMtok DecimalString `json:"promptUsdPerMtok,omitempty"`

	// completionUsdPerMtok is the completion price in USD per million tokens
	// (decimal string, e.g. "1.20").
	// +kubebuilder:validation:Pattern=`^\d+(\.\d+)?$`
	// +kubebuilder:validation:MinLength=1
	// +optional
	CompletionUsdPerMtok DecimalString `json:"completionUsdPerMtok,omitempty"`
}

// BudgetConfig is the Loop's token/time/cost budget (P2c). All caps are
// optional; the operator's budget decision (P2d) only evaluates caps that
// are set.
type BudgetConfig struct {
	// maxTokens is the total prompt + completion tokens across the Loop's
	// life. nil means no token cap.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxTokens *int64 `json:"maxTokens,omitempty"`

	// maxWallClock is the accumulated ACTIVE time cap as a Go duration
	// string (e.g. "1h30m"). The time counts, except when the Loop is
	// paused, finished, waits for an approval, or waits for you to repair
	// its configuration. While the Loop waits for the Judge or for its
	// delivery, the limit does not stop it. nil means no wall-clock cap.
	// The pattern admits only Go duration parts (no commas, no signs, no
	// bare numbers — the operator seam's ParseMaxWallClock is the final gate
	// and rejects sub-second caps).
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$`
	// +optional
	MaxWallClock string `json:"maxWallClock,omitempty"`

	// maxCostUsd is the derived-cost cap in USD as a decimal string (e.g.
	// "0.50"). The cost is derived (P2d) from the token counts and the
	// prices, not measured. nil means no cost cap.
	// +kubebuilder:validation:Pattern=`^\d+(\.\d+)?$`
	// +kubebuilder:validation:MinLength=1
	// +optional
	MaxCostUsd DecimalString `json:"maxCostUsd,omitempty"`

	// onExceeded is the action when ANY cap is hit.
	// +kubebuilder:validation:Enum=Pause;Fail
	// +kubebuilder:default=Pause
	// +optional
	OnExceeded BudgetExceededAction `json:"onExceeded,omitempty"`

	// modelPrices is the per-Loop override of the cluster-wide
	// coxswain-model-prices ConfigMap (item 11). Precedence: this field
	// > the ConfigMap > (no prices → the cost cap is inert, fail-closed).
	// +optional
	ModelPrices *ModelPrices `json:"modelPrices,omitempty"`
}

// LoopSpec defines the desired state of a Loop.
// AgentConfig selects the agent image and model for a Loop's sandbox.
// The agent holds no credentials (ADR-0006): endpointSecretRef holds the model
// base URL + API key and is mounted only into the model-proxy sidecar; the
// agent container is hardened (no SA token automount, runAsNonRoot, drop all
// caps, seccomp, read-only rootfs) and talks to the model over localhost.
//
// +kubebuilder:validation:XValidation:rule="has(self.endpointSecretRef) == has(self.modelEndpoint)",message="endpointSecretRef and modelEndpoint must be set together (a Loop with a model Secret must also name the model endpoint)"
// +kubebuilder:validation:XValidation:rule="!(has(self.harness) && has(self.image))",message="set at most one of harness and image"
//
// Key-removal immutability guard: a field-level transition rule
// (self == oldSelf) is evaluated only while the key is PRESENT in the new
// object, so removing the key (a JSON-patch remove, a merge-patch null, or a
// replace without the key) skipped the rule and silently reset the field to
// its zero value. These parent-object rules close that path for the fields
// that have no designed emptying: while the key was present before, it must
// be present again with the same value. They stay on this type even though
// LoopSpec (below) adds agent-guarded rules for the same two fields: a
// key-level removal reports the rule here, and the LoopSpec rules cover what
// a rule on this optional type cannot - removal of the whole spec.agent
// object, which skips every rule here.
//
// endpointSecretRef and modelEndpoint are deliberately NOT guarded: removing
// both keys is the designed "unconfigure the model endpoint" transition —
// the proxy pod/Service and the model proxy KubeArmorPolicy are cleaned up
// when the endpoint is no longer configured (the D33 proxy-pod spec, R15
// round 4, and the I42f KubeArmorPolicy cleanup spec assert it). For
// modelEndpoint the field rule also allows the empty value (self == oldSelf
// || self == ""); the has==has rule above rejects an asymmetric removal of
// the endpoint/secretRef pair.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.harness) || (has(self.harness) && self.harness == oldSelf.harness)",message="harness is immutable (removing the key is rejected)"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.tmpSizeLimit) || (has(self.tmpSizeLimit) && self.tmpSizeLimit == oldSelf.tmpSizeLimit)",message="tmpSizeLimit is immutable (removing the key is rejected)"
type AgentConfig struct {
	// image is the agent container image (e.g. the reference conformance runner
	// or an adapter for an external agent). Required when agent is set.
	// +optional
	Image string `json:"image,omitempty"`

	// harness selects an agent adapter by name (D147, docs/PLAN-AGENT-ADAPTERS.md),
	// for example "pi", "opencode", "codex", "claude-code" or "hermes". The
	// operator maps the name to an image it pins (--agent-harness name=image)
	// and runs the adapter in that image, so a Loop can run only images the
	// operator lists. Empty runs the reference runner (--runner-image). A name
	// the operator does not list holds the Loop with no sandbox
	// (RunnerAvailable=False, reason UnknownHarness). Set at most one of harness
	// and image. Immutable: the sandbox's image is fixed for the Loop's life.
	// +optional
	// +kubebuilder:validation:MaxLength=40
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="harness is immutable"
	Harness string `json:"harness,omitempty"`

	// model is the model name/identifier the proxy uses when calling the endpoint.
	// +optional
	Model string `json:"model,omitempty"`

	// endpointSecretRef is the name of a Secret in the Loop's namespace holding
	// the model base URL + API key. It is mounted only into the proxy pod
	// (D33), never the agent container.
	//
	// Immutable (P2, R15 review on PR #12): the proxy is a bare Pod and
	// spec.volumes is immutable, so changing this field after creation would
	// make CreateOrUpdate's Update fail. The operator rejects the change at
	// admission; a new secret requires a new Loop.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="endpointSecretRef is immutable (the proxy pod's spec.volumes cannot change)"
	EndpointSecretRef string `json:"endpointSecretRef,omitempty"`

	// modelEndpoint is the model server's in-cluster address (host:port,
	// e.g. "vllm:8000"). It is NOT secret — only the API key is. D34 uses it
	// to build the proxy pod's NetworkPolicy egress rule (NetworkPolicy
	// cannot match DNS names, only pod/namespace selectors or IP blocks).
	// Immutable for the same reason as endpointSecretRef: it changes the
	// proxy NetworkPolicy, and the D33 spec-hash contract keeps things
	// simple by not allowing post-creation changes.
	//
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf || self == ''",message="modelEndpoint is immutable"
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9]([a-z0-9.-]*[a-z0-9])?:[0-9]{1,5}$"
	// +kubebuilder:validation:XValidation:rule="self == '' || int(self.split(':')[1]) > 0 && int(self.split(':')[1]) <= 65535",message="modelEndpoint port must be 1-65535"
	ModelEndpoint string `json:"modelEndpoint,omitempty"`

	// env carries literal-only environment variables for the agent container
	// (I34: a valueFrom/secretKeyRef form is not expressible here, so a Loop
	// author cannot inject a Secret into the agent). Names are limited to
	// avoid the platform-owned COX_* namespace (the operator sets
	// COX_MODEL_BASE_URL in C2; a Loop must not point the agent past the proxy).
	// +kubebuilder:validation:MaxItems=64
	// P3 (R13): a map list keyed on name so the API server rejects duplicate env
	// names (an atomic list silently let [{FOO,a},{FOO,b}] through and the
	// kubelet kept the last one).
	// +listType=map
	// +listMapKey=name
	// +optional
	Env []AgentEnvVar `json:"env,omitempty"`

	// tmpSizeLimit is the optional size limit for the agent's /tmp emptyDir
	// volume (F5, dogfood: the original 100Mi default was too small for
	// agentic work — the agent's pip/npm caches, build artifacts, and scratch
	// files easily exceed it; the platform default is now 1Gi). Go's build
	// and module caches live here too (T-26: the operator sets
	// GOCACHE=/tmp/go-build and GOMODCACHE=/tmp/go-mod, because the agent's
	// HOME is the 350Mi scratch and caches at their defaults would fill it
	// and evict the pod). When set, the
	// operator uses this value instead of the platform default (1Gi). The
	// value must be a Kubernetes resource quantity (e.g. "500Mi", "2Gi").
	// No separate admission bound: the agent container's ephemeral-storage
	// limit is DERIVED from this value (350Mi + tmpSizeLimit + 256Mi, the
	// sandbox scratch + /tmp + writable-layer headroom), so raising this value
	// raises the pod's limit with it — the scratch and the cap move together.
	// Immutable: the emptyDir sizeLimit is part of the sandbox pod spec, which
	// is immutable after creation (same reason as endpointSecretRef).
	// +optional
	// +kubebuilder:validation:Pattern="^[0-9]+(Mi|Gi|T)?$"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="tmpSizeLimit is immutable (the sandbox pod's emptyDir sizeLimit cannot change)"
	TmpSizeLimit string `json:"tmpSizeLimit,omitempty"`
}

// AgentEnvVar is a literal-only environment variable for the agent container
// (I34, REVIEW-PHASE1-R10). It deliberately does NOT carry the
// corev1.EnvVar's valueFrom field, so it cannot reference a Secret or ConfigMap
// — a Loop author cannot thereby inject a credential into the untrusted agent
// (ADR-0006). Names must not start with the platform-owned COX_ prefix (the
// operator sets COX_MODEL_BASE_URL in C2; a Loop must not point the agent past
// the proxy). Enforced by a CEL rule because Kubernetes structural schemas use
// RE2 (no negative lookahead) and prune unknown fields rather than rejecting
// them.
type AgentEnvVar struct {
	// name of the environment variable.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('COX_')",message="agent env names must not use the platform-owned COX_ prefix (I34)"
	Name string `json:"name"`

	// value is the literal value.
	// +kubebuilder:validation:MaxLength=16384
	// +optional
	Value string `json:"value,omitempty"`
}

// Approval is the user-facing plan-approval block (PLAN-BETA B3; PLAN.md
// Phase 4). See the type's own fields.

// A Loop is one-shot and single-goal (docs/adr/0003).
//
// Key-removal immutability guard (same mechanism as AgentConfig's): a
// field-level transition rule is evaluated only while the key is present in
// the new object, so removing restoreFrom or forkOf (a JSON-patch remove, a
// merge-patch null, or a replace without the key) skipped the field rule and
// silently cleared the field. spec itself is required (it cannot be removed),
// so these object-level rules run on every update: while either key was
// present before, it must be present again with the same value. The harness
// and tmpSizeLimit guards live here as well as on AgentConfig: a rule on the
// optional AgentConfig type is skipped when the whole spec.agent object is
// removed, while a LoopSpec rule also runs on that removal (it is rejected,
// and the values survive).
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.agent) || !has(oldSelf.agent.harness) || (has(self.agent) && has(self.agent.harness) && self.agent.harness == oldSelf.agent.harness)",message="agent.harness is immutable (removing spec.agent is rejected)"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.agent) || !has(oldSelf.agent.tmpSizeLimit) || (has(self.agent) && has(self.agent.tmpSizeLimit) && self.agent.tmpSizeLimit == oldSelf.agent.tmpSizeLimit)",message="agent.tmpSizeLimit is immutable (removing spec.agent is rejected)"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.restoreFrom) || (has(self.restoreFrom) && self.restoreFrom == oldSelf.restoreFrom)",message="restoreFrom is immutable (removing the key is rejected)"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.forkOf) || (has(self.forkOf) && self.forkOf == oldSelf.forkOf)",message="forkOf is immutable (removing the key is rejected)"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.workspace.sizeLimit) || (has(self.workspace.sizeLimit) && self.workspace.sizeLimit == oldSelf.workspace.sizeLimit)",message="workspace.sizeLimit is immutable (the workspace PVC size cannot change)"
type LoopSpec struct {
	// goal is the natural-language objective for this Loop.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Goal string `json:"goal"`

	// workspace is where the code comes from and how it is authenticated.
	// +kubebuilder:validation:Required
	Workspace Workspace `json:"workspace"`

	// verify declares the acceptance checks (the only gate to Succeeded).
	// +optional
	Verify VerifyConfig `json:"verify,omitempty"`

	// agent selects the agent image and model the sandbox runs. The agent holds
	// no credentials (ADR-0006): the model key in endpointSecretRef is mounted
	// only into the proxy sidecar, and the agent talks to the model through
	// localhost. The agent container is hardened by the operator (C1).
	// +optional
	Agent AgentConfig `json:"agent,omitempty"`

	// Delivery configures what happens to a SUCCESSFUL, VERIFIED Loop
	// (phase Succeeded): mode None (default) leaves the verified commit on
	// the agent's workspace PVC; mode PullRequest pushes the verified commit
	// to spec.workspace.repo on branch <branchPrefix><loop-name> and opens a
	// pull request (draft by default). S6.
	// +optional
	Delivery *DeliveryConfig `json:"delivery,omitempty"`

	// policyRefs is the list of AgentPolicy names (in the Loop's namespace) whose
	// allows the agent may use. The effective policy is the union of their allows
	// (ADR-0007 Q2). With no policyRefs the agent runs default-deny (the platform
	// minimum only). +optional
	PolicyRefs []string `json:"policyRefs,omitempty"`

	// loop holds iteration and phase-timeout settings.
	// +optional
	// +kubebuilder:default={}
	Loop LoopSettings `json:"loop,omitempty"`

	// approval is the user's plan-approval settings (PLAN-BETA B3; PLAN.md
	// Phase 4). The operator reads spec.approval.mode to decide whether to
	// hold the phase machine at AwaitingApproval after Planning, and
	// spec.approval.onReject to decide the action when the PlanRejected
	// condition is True (Replan = re-plan with the reason, Fail =
	// terminal).
	// An empty/zero value reads as Auto (no approval hold).
	// +optional
	Approval *Approval `json:"approval,omitempty"`

	// suspend, when true, pauses the Loop at its current phase.
	// +optional
	Suspend bool `json:"suspend,omitempty"`

	// budget caps the Loop's token, active-time and derived-cost totals
	// (P2c); P2d applies onExceeded when any cap is hit. nil means no
	// budget caps.
	// +optional
	Budget *BudgetConfig `json:"budget,omitempty"`

	// checkpoints selects the checkpoint policy (D59, PLAN-BETA B1). An
	// empty value reads as BestEffort (the CRD default): after each
	// verify, passed or failed, the operator takes a VolumeSnapshot of the workspace
	// PVC named checkpoint-<loop>-iter-<N> when the cluster can, and
	// otherwise sets CheckpointsAvailable=False and carries on with the A2
	// PVC-resume. Required makes checkpoints mandatory: without a
	// VolumeSnapshot CRD or a VolumeSnapshotClass for the PVC's CSI driver
	// the Loop fails at start (terminal Failed:CheckpointUnavailable).
	// +kubebuilder:validation:Enum=BestEffort;Required
	// +kubebuilder:default=BestEffort
	// +optional
	Checkpoints CheckpointPolicy `json:"checkpoints,omitempty"`

	// restoreFrom is the ROLLBACK target (B2, PLAN-BETA / PLAN.md Phase 3):
	// "iter-N" names the checkpoint checkpoint-<loop>-iter-<N> the operator
	// restores the workspace PVC from. The checkpoint must EXIST (a recorded
	// status.checkpoints entry whose VolumeSnapshot is present) and be
	// ReadyToUse (status.boundSnapshotVolumeReadyToUse of the snapshot is
	// true); an unknown or not-ready iter is rejected VISIBLY (a
	// RestoreRejected condition plus an Event, never a silent ignore). The
	// operator deletes and recreates the workspace PVC with
	// spec.dataSource = the VolumeSnapshot, then resumes the A2 path from
	// the restored content. Immutable (PVC dataSource is immutable): a
	// change is rejected at admission; a different rollback target is a
	// fork.
	// +kubebuilder:validation:Pattern=`^iter-[0-9]+$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="restoreFrom is immutable (a different rollback target is a fork)"
	// +optional
	RestoreFrom string `json:"restoreFrom,omitempty"`

	// forkOf seeds this Loop from ANOTHER Loop's checkpoint (B2, PLAN-BETA /
	// PLAN.md Phase 3; ADR-0003: a fork, not a re-task). forkOf.loop is the
	// source Loop's name (any namespace; the operator reads the source
	// snapshot by name in THIS Loop's namespace) and forkOf.iteration names
	// the source checkpoint iteration. At start the operator restores this
	// Loop's OWN workspace PVC from the source snapshot
	// checkpoint-<loop>-iter-<N> (PVC spec.dataSource = the VolumeSnapshot);
	// the fork then runs a normal one-shot Loop on that content: its own
	// branch, its own deliver, its own PR. A fork is a one-shot Loop
	// (ADR-0003: forks, not re-tasks). The source Loop may be deleted after
	// the fork's restore: a restored PVC owns its content, not the source
	// snapshot, so the fork is independent (the source's snapshot GC is
	// documented and tested — the source's finalizer still deletes its
	// snapshots in CleaningUp; the fork's PVC survives that delete because
	// the PVC content was materialised at restore).
	// Immutable (a fork target is a seeding decision made at creation).
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="forkOf is immutable (it seeds the workspace PVC from the source snapshot at creation)"
	ForkOf *ForkOf `json:"forkOf,omitempty"`
}

// ForkOf names the checkpoint a new Loop is seeded from (B2). The fork
// restores its own workspace PVC from the source snapshot and then runs
// independently (own branch, own deliver, own PR; ADR-0003 one-shot).
type ForkOf struct {
	// loop is the source Loop's name (the checkpoint name is
	// checkpoint-<loop>-iter-<iteration>). Same namespace as the fork.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Loop string `json:"loop"`

	// iteration is the source checkpoint's iteration (the
	// checkpoint-<loop>-iter-<iteration> name component). Iteration 0 is
	// a valid checkpoint (the first verify; the same lesson as B1's iter-0).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=0
	Iteration int `json:"iteration"`
}

// CheckpointStatus is one VolumeSnapshot the operator took of the Loop's
// workspace PVC after a verify, passed or failed (B1, PLAN-BETA). The snapshot
// outlives the sandbox pod and is the durability record behind
// status.checkpoint (the latest).
type CheckpointStatus struct {
	// iteration is the iteration the checkpoint was taken at (the iteration
	// whose verify just finished): 0 is the first verify's checkpoint, then
	// 2, 3 … (F90).
	Iteration int `json:"iteration"`

	// name is the VolumeSnapshot's name: checkpoint-<loop>-iter-<iteration>
	// (B1). It is unique per Loop (iteration numbers are never reused), so
	// the name is the operator's record of what exists on the cluster.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// milestone is true when the verify of this checkpoint passed. A failed
	// verify also writes a checkpoint, which is not a milestone. The cleanup
	// keeps the last 3 checkpoints, every milestone, and every checkpoint that
	// a fork still needs (label coxswain.wattu.com/fork-of on the snapshot). It
	// deletes the others and removes their entries.
	Milestone bool `json:"milestone"`

	// verifiedCommit is the commit the verify that took this checkpoint passed,
	// recorded at snapshot time. A completed rollback re-pins it and verifies
	// the restored tree (T-80). Entries taken before this field existed have
	// none, and a rollback to one is rejected (RestoreReasonNoVerifiedCommit).
	// +optional
	VerifiedCommit string `json:"verifiedCommit,omitempty"`

	// at is the operator's record of when the snapshot was taken (the
	// operator's clock, set when the snapshot object is recorded).
	At metav1.Time `json:"at"`
}

// LoopStatus defines the observed state of a Loop.
//
// baseCommit is immutable once set (ADR-0005 D10): the field-level
// transition rule on status.baseCommit is evaluated only when the key is
// present in the incoming payload, so removing the key (a JSON-patch `remove`
// or a merge-patch `null`) would bypass it. This status-level rule covers the
// removal: once the stored value is present and non-empty, the incoming
// status must carry the same value. The rule is written with
// `size(oldSelf.baseCommit) == 0` instead of `oldSelf.baseCommit == ""` (the
// identical comparison for a string) because gofmt rewrites a pair of
// consecutive apostrophes in a top-level doc comment to a typographic quote
// and would corrupt the CEL rule.
// Remaining edge (documented, not enforced): removing the whole /status
// (e.g. a JSON-patch `remove /status`) still bypasses it, because a rule on
// the status property is not evaluated when the status property is absent
// from the payload.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.baseCommit) || size(oldSelf.baseCommit) == 0 || (has(self.baseCommit) && self.baseCommit == oldSelf.baseCommit)",message="baseCommit cannot be removed once set"
type LoopStatus struct {
	// phase is the current phase of the state machine.
	// +kubebuilder:default=Pending
	// +optional
	Phase LoopPhase `json:"phase,omitempty"`

	// iteration is the count of plan→implement→verify cycles run: 0 for the
	// first run; the first verify RETRY is 2 (1 is skipped — the iterate
	// advances to max(iteration+1, 2)), then 3, 4 … (F90).
	// +kubebuilder:default=0
	// +optional
	Iteration int `json:"iteration,omitempty"`

	// planAttempt is the count of Planning runs: 0 on the first Planning run,
	// incremented on every re-entry to Planning (a rejection re-plan or an
	// onVerifyFail=Plan re-plan) — F90. The runner echoes it from
	// .coxswain/plan-attempt into its claim; advancePhaseFromClaim ignores a
	// claim whose planAttempt does not match status.planAttempt, so a stale
	// Planning success claim from a prior attempt cannot satisfy the new
	// Planning phase (I42b).
	// +kubebuilder:default=0
	// +optional
	PlanAttempt int `json:"planAttempt,omitempty"`

	// desiredPhase is the phase the operator has asked the runner to be in.
	// It will also be copied to .coxswain/desired-phase for the runner to read
	// (Phase 1 runner/exec wiring slice, not yet implemented).
	// The operator is the sole writer of Loop status (ADR-0004); the runner
	// never sets this — it only reports observedPhase in result.json.
	// +optional
	DesiredPhase LoopPhase `json:"desiredPhase,omitempty"`

	// observedPhase is the operator's record of the phase the runner reported
	// in result.json. It is the input to the transition table (B1). The runner
	// never writes this field directly (ADR-0004).
	// +optional
	ObservedPhase LoopPhase `json:"observedPhase,omitempty"`

	// baseCommit is the SHA resolved from spec.workspace.ref at Loop start and
	// pinned for the Loop's life (ADR-0005 D10). It is one of the two operator-
	// pinned SHAs the TamperedVerify glob diff compares; the agent has no write
	// path to it. Immutable once set: a clear (set to empty) or a change is
	// rejected by the field-level transition rule below, and a key removal is
	// rejected by the status-level rule on the enclosing status object — so a
	// clear from any status writer, including a human `kubectl edit`, is
	// refused with a 422 Invalid instead of silently dropping the pinned SHA.
	// oldSelf is the stored value, so `self == oldSelf` (no change) and
	// `oldSelf == ''` (the first pin, empty -> set) are allowed; a set value ->
	// a different value (including empty) is rejected. The operator's
	// in-process guard (restorePinnedBaseCommit) is defence in depth on top of
	// these rules.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf || oldSelf == ''",message="baseCommit is immutable once set (a clear would drop the pinned SHA, ADR-0005 D10)"
	// +optional
	BaseCommit string `json:"baseCommit"`

	// baseCommit deliberately has no omitempty (implementation rationale, kept
	// out of the CRD description above): the field has to be present in every
	// status-update payload (even when empty) so the apiserver evaluates the
	// field-level XValidation transition rule. With omitempty a clear would
	// omit the field, the rule would not be evaluated, and a full status
	// replace could drop the pinned SHA.

	// verify carries the operator's record of the last verify run's evidence
	// (ADR-0005 D14): the tamper-check container's exit code (0 = clean) and the
	// per-check exit codes. These are kubelet-recorded, not result.json claims;
	// in envtest (no Job controller) the B-slice tests set them directly.
	// +optional
	Verify *VerifyStatus `json:"verify,omitempty"`

	// judge is the operator's record of the advisory Judge's verdict
	// (ADR-0011): the fixed-shape reply the Judge Job reported via its
	// termination message — a boolean, a 0-100 score, and a one-line reason.
	// nil until the Judge Job has reported (or the operator has recorded an
	// unavailable Judge); the JudgeVerdict condition mirrors it (True /
	// False / Unknown with reason JudgeUnavailable). Written by the operator
	// only; the agent has no write path (ADR-0004).
	// +optional
	Judge *JudgeStatus `json:"judge,omitempty"`

	// handoff is what the agent CLAIMS about its last implementing run: what
	// it left undone, the issues it found, and the commands it ran. The
	// operator screened it for secrets and bounded it, but did not check it:
	// it is not evidence and never affects a gate (ADR-0004). nil until the
	// handoff was read, once the Loop has finished or waits for its delivery;
	// the HandoffRecorded condition says why there is none.
	// +optional
	Handoff *HandoffStatus `json:"handoff,omitempty"`

	// judgeSummary is the one-word Judge signal shown in `kubectl get loop`
	// (D131, D138): the most serious of Suspicious (the S1 diff scan) >
	// False > Truncated > Unknown > True. Empty when there is no Judge and
	// no scan hit. The JudgeVerdict condition keeps the detail.
	// +kubebuilder:validation:Enum=Suspicious;False;Truncated;Unknown;True
	// +optional
	JudgeSummary string `json:"judgeSummary,omitempty"`

	// currentVerify is the operator's pin of the CURRENT iteration's verified
	// commit, written by the operator on entering Verifying (D11) and used to
	// bind the verify evidence to the commit being verified. It is deliberate
	// that this equals verify.verifiedCommit whenever the record was written by
	// the operator (F83c): the two are stamped from the same pin, and a stale pin
	// cannot be re-used as evidence because the verify pod is bound to the
	// current Job by UID (status.verify.tamperJobUID is provenance only, D27).
	// +optional
	CurrentVerify *CurrentVerifyStatus `json:"currentVerify,omitempty"`

	// Delivery records the delivery outcome (S6) once the deliver Job
	// completes: the branch, the pushed commit (== the verifiedCommit), and
	// the opened PR's number and URL. nil until delivery has run. Set for
	// phase Succeeded Loops with spec.delivery.mode == PullRequest (one
	// deliver Job per verifiedCommit; the operator re-reads the push
	// container's termination message each reconcile until it is valid or
	// the Job definitively failed). Written by the operator only.
	// +optional
	Delivery *DeliverStatus `json:"delivery,omitempty"`

	// conditions represent the current state of the Loop resource.
	// Each condition has a unique type and reflects the status of a specific
	// aspect of the resource. Status is one of True, False, or Unknown.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// observedGeneration is the spec generation last reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// policy is the operator's record of the effective AgentPolicy for the
	// agent (ADR-0007 Q2): the union of the allows across every AgentPolicy the
	// Loop references (spec.policyRefs[]). effectiveHash is the SHA-256 of the
	// canonical effective allows, so the decision audit shows what the agent was
	// allowed to do (D32); it is set by the operator, never the agent. +optional
	Policy *PolicyStatus `json:"policy,omitempty"`

	// budget is the operator's record of the Loop's accumulated budget
	// consumption (P2c; P2d accumulates it from the model proxy endpoint).
	// nil until the first read.
	// +optional
	Budget *BudgetStatus `json:"budget,omitempty"`

	// configurationHold is set while the Loop waits for the user to repair its
	// configuration: a policy, a Secret, the model fields, the harness or the
	// scratch size for verify. A condition names the cause.
	// +optional
	ConfigurationHold *ConfigurationHoldStatus `json:"configurationHold,omitempty"`

	// stallHistory is the ring of the last 10 verify-failure iterations
	// (one StallEntry per failed verify Job, atomic list, P2c/P2e). The
	// stall detector (P2e) needs only the recent consecutive run.
	// +listType=atomic
	// +optional
	StallHistory []StallEntry `json:"stallHistory,omitempty"`

	// pausedFrom is the phase the Loop left on entering Paused (P2f);
	// cleared on resume.
	// +optional
	PausedFrom LoopPhase `json:"pausedFrom,omitempty"`

	// pausedReason is WHY the Loop is paused (P2c, item 4): spec.suspend
	// resumes only a Suspend pause; a Stall or Budget pause resumes via the
	// coxswain.io/resume annotation (P2f). Cleared on resume.
	// +optional
	PausedReason PausedReason `json:"pausedReason,omitempty"`

	// checkpoint is the operator's record of the LATEST checkpoint taken
	// after a verify, passed or failed (B1, PLAN-BETA). nil until the first
	// verify has taken one (or is being taken). It is the restore
	// point B2's PVC-recovery path reads. Same shape as the entries of
	// status.checkpoints (the latest entry).
	// +optional
	Checkpoint *CheckpointStatus `json:"checkpoint,omitempty"`

	// checkpoints is the status list of the checkpoints the operator has
	// taken for this Loop and still keeps (B1, PLAN-BETA): the last 3, every
	// milestone (a passed verify), and every one that a fork still needs. The
	// rest are GC'd (their VolumeSnapshots deleted). Written by the operator
	// only; the agent has no write path (ADR-0004).
	// +listType=atomic
	// +optional
	Checkpoints []CheckpointStatus `json:"checkpoints,omitempty"`

	// progress is the operator's structured progress record (R19 OS1),
	// populated from the runner's ADR-0004 claim (the agent container's
	// termination message) plus the operator's own pin. It is a CLAIM, not a
	// gate input (ADR-0005): size-limited and strict-parsed on read, and no
	// gate reads it. Written only when the operator has actually read a claim;
	// nil before the first claim. +optional
	Progress *ProgressStatus `json:"progress,omitempty"`

	// approval is the operator's record of the plan-approval state (B3,
	// PLAN-BETA / PLAN.md Phase 4). lastRejectionReason is the most recent
	// rejection reason the user set (via `cox reject --reason`), DURABLE across
	// the Replan transition: the PlanRejected condition is CLEARED on the
	// same reconcile the operator re-enters Planning (the re-plan starts
	// fresh), but the phase-init container (the operator's sole writer of the
	// .coxswain/plan-feedback file) must still carry the reason into the next
	// planning prompt. Writing the reason to the durable status field (not the
	// transient condition) is what makes the handoff survive the clear. Set by
	// the operator's Replan branch; the phase-init reads it. The runner never
	// writes it (ADR-0004: the operator is the sole writer of status). +optional
	Approval *ApprovalStatus `json:"approval,omitempty"`

	// agent is the operator's record of the sandbox pod's infrastructure state
	// (F6, dogfood finding): the attempt count for a sandbox pod that FAILED
	// without a claim (evicted, OOMKilled, or the agent container terminated
	// without a claim — a pod failure, not the agent's work) and the Sandbox
	// UID the last counted failure was read from (the "one attempt per
	// Sandbox UID" guard, exactly the I65 P1-A infraJobUID pattern). nil until
	// the first counted sandbox failure. Written by the operator only.
	// +optional
	Agent *AgentStatus `json:"agent,omitempty"`

	// phaseBlock is the operator's bounded blocked-claim count for the
	// current phase+iteration episode (I47 follow-up, PR #570). The
	// blocked-claim hold (the runner's last claim is status=blocked and the
	// advance waits for the next agent run's claim) is indefinite by
	// design — the remedy is agent or human action on the workspace — so a
	// pathological episode (the I47 commit-cap deadlock: every run leaves a
	// too-big untracked file and the commit keeps refusing) would otherwise
	// hold the Loop forever with no visible reason. The count makes the
	// hold visible and bounded: attempts below the bound are held (with the
	// PhaseBlocked condition); at the bound the Loop fails terminally with
	// the distinct PhaseBlocked reason (the F6/I65 pattern) — or the
	// distinct StepBudgetExhausted reason when the episode's blocked claims
	// are the runner's step-budget exhaustion (T-111: a consumer reading the
	// reason can tell "raise spec.loop.maxSteps or shrink the goal" from
	// "fix the workspace"). It is removed
	// when the episode resolves (a success claim, or a special-case claim
	// that takes over the hold) and, on any terminal failure by ANOTHER
	// reason, cleared with the stale surface; when the bound itself fails
	// the Loop it is kept on the status as the audit trail of the episode
	// (the PhaseBlocked-terminated Failed condition names it).
	// +optional
	PhaseBlock *PhaseBlockStatus `json:"phaseBlock,omitempty"`
}

// PhaseBlockStatus is the operator's bounded blocked-claim count (I47
// follow-up, PR #570). It is keyed to a phase+iteration episode: a claim
// from a DIFFERENT episode starts a fresh count (a new verify-iterate or a
// re-plan is a new failure the bound is not meant to absorb). Within an
// episode the count is keyed to the TERMINATION's identity (lastCountedClaim):
// the operator never acknowledges claims, and the live reader falls back to
// the agent container's LastTerminationState while the restarted agent runs,
// so the SAME blocked claim is re-read on every reconcile until a new
// termination replaces it; the count advances only when the termination
// identity changes (a new FinishedAt, or a recreated pod with a new UID),
// the way the F6 sandbox count dedupes by identity rather than by time.
type PhaseBlockStatus struct {
	// episode is "<status.iteration>/<claim.observedPhase>" — the identity
	// of the blocked-claim episode the attempts count belongs to.
	// +optional
	Episode string `json:"episode,omitempty"`

	// attempts is the number of DISTINCT blocked terminations counted for
	// this episode (a re-read of the same termination never counts again,
	// whatever the clock does).
	// +optional
	Attempts int32 `json:"attempts,omitempty"`

	// lastCountedClaim is the identity of the termination the operator last
	// counted: "<pod UID>/<container name>/<the termination's
	// FinishedAt>". The key deliberately omits the RestartCount-derived
	// incarnation (the kubelet raises RestartCount only when it starts a new
	// instance, so it flips between the State.Terminated read and the
	// LastTerminationState fallback read of the same termination). A re-read of
	// the same termination (the LastTerminationState fallback while the
	// restarted agent runs, a pod event, or an operator restart with the same
	// pod state) does not count; a new termination for the same episode does.
	// +optional
	LastCountedClaim string `json:"lastCountedClaim,omitempty"`
}

// AgentStatus is the operator's record of the sandbox pod's infra-failure
// retry state (F6). It mirrors VerifyStatus.infraAttempts/infraJobUID: the
// bounded, visible retry for a sandbox pod that failed without a phase claim.
// The pod's workspace survives on the PVC (the workspace volume is the
// per-Loop <loop>-workspace PVC), so a recreation re-clones/continues from
// the same state — the retry is a fresh Sandbox (the operator never mutates
// a running one), and an exhausted bound fails the Loop with the distinct
// SandboxFailed reason.
type AgentStatus struct {
	// infraAttempts is the number of sandbox pods the operator has counted as
	// failed-without-a-claim in the CURRENT RUN (F6, F48g). A run is one
	// (status.iteration, status.desiredPhase) pair: the operator recreates the
	// Sandbox a bounded number of times (the sandboxInfraRetries cap, the
	// controller's constant) and fails the Loop with the SandboxFailed reason
	// once the bound is exhausted. The count is reset when the run changes (a
	// verify iterate/re-plan, an approval advance — see infraEpisode), when a
	// restore or an A2 rebuild of the workspace ends the episode (the workspace
	// the counted failures described is gone), and when a phase claim the
	// operator accepts ends it early, so a failure episode cannot consume a
	// later run's retry budget. A retry recreate does NOT reset it: the retry is
	// inside the run. The reset rule itself is the one on
	// status.verify.infraAttempts: an operator-decided episode boundary ends
	// the count; a UID change never does (the UID guard only prevents double
	// counting the same Sandbox) — F48e.
	// +kubebuilder:validation:Minimum=0
	// +optional
	InfraAttempts int32 `json:"infraAttempts,omitempty"`

	// infraSandboxUID is the UID of the Sandbox whose failed pod was most
	// recently counted into infraAttempts (F6, the I65 P1-A UID guard): the
	// operator increments infraAttempts only when the failing Sandbox's UID
	// differs from the one recorded here. A recreated Sandbox has a new UID,
	// so its first counted failure IS counted (the retry), while a re-read of
	// the SAME failing Sandbox does not double-count. An empty value means no
	// attempt has been counted yet.
	// +optional
	InfraSandboxUID string `json:"infraSandboxUID,omitempty"`

	// infraEpisode identifies the run infraAttempts belongs to, as
	// "<iteration>/<desiredPhase>" (F48g). The operator zeroes the count when
	// the run key changes, so an episode cannot leak into a later run — the
	// transitions that start a new run without a phase claim (the verify
	// iterate/re-plan, an approval advance, a rollback) are covered without a
	// per-transition hook. empty means no episode is in progress (the count is
	// 0 and nothing has been counted since the last clear).
	// +kubebuilder:validation:MaxLength=64
	// +optional
	InfraEpisode string `json:"infraEpisode,omitempty"`

	// configErrorPodUID is the UID of the sandbox pod that currently has a
	// container in CreateContainerConfigError (I120). It says which pod
	// configErrorSince belongs to: a new pod gets a new grace time. Empty when
	// the operator's last look at the pod found no such error.
	// +optional
	ConfigErrorPodUID string `json:"configErrorPodUID,omitempty"`

	// configErrorSince is when the operator first saw CreateContainerConfigError
	// on the pod in configErrorPodUID (I120). The error counts into infraAttempts
	// only when it has lasted for the grace time (60 seconds) after this moment.
	// It is cleared when the error goes away, so an error that comes back gets a
	// new grace time.
	// +optional
	ConfigErrorSince *metav1.Time `json:"configErrorSince,omitempty"`
}

// ApprovalStatus is the operator's record of the plan-approval state (B3,
// PLAN-BETA / PLAN.md Phase 4). It is written only by the operator (ADR-0004);
// the user's approval/rejection is on the status CONDITIONS (PlanApproved /
// PlanRejected), and this struct is the operator's DURABLE copy of the
// rejection reason that survives the Replan clear.
type ApprovalStatus struct {
	// lastRejectionReason is the most recent rejection reason the user set
	// (the PlanRejected condition's message, "Rejected: <reason>"). It is
	// DURABLE: set by the operator's Replan branch on the reconcile that
	// re-enters Planning, and read by the phase-init container to write
	// .coxswain/plan-feedback (the runner's planning-prompt read channel). The
	// PlanRejected condition is cleared on the same reconcile (the re-plan
	// starts fresh), so the condition alone would not survive to the
	// phase-init — this field does. Empty before the first rejection. +optional
	LastRejectionReason string `json:"lastRejectionReason,omitempty"`
}

// ProgressStatus is the operator's structured progress record (R19 OS1). The
// fields the runner CANNOT set for itself (lastActivityTime, the generation/
// commit pins) are the operator's own; the rest are copied from the claim
// unchanged (size-limited, strict-parsed, never a gate input — ADR-0005).
type ProgressStatus struct {
	// phase is the phase the claim named (the runner's reported
	// observedPhase, validated against the operator's enum).
	// +optional
	Phase LoopPhase `json:"phase,omitempty"`

	// lastActivityTime is the operator's record of when the last claim arrived
	// (the agent container's finish time, kubelet-recorded — not the runner's
	// clock).
	// +optional
	LastActivityTime *metav1.Time `json:"lastActivityTime,omitempty"`

	// iteration is the iteration the claim named (the runner's record of the
	// .coxswain/iteration it read; the operator's own status.iteration is the
	// authoritative count).
	// +optional
	Iteration int `json:"iteration,omitempty"`

	// lastResultStatus is the claim's status (success/blocked) for the last
	// phase run.
	// +optional
	LastResultStatus string `json:"lastResultStatus,omitempty"`

	// blockedReason is the claim's reason when lastResultStatus is blocked
	// (size-limited on read).
	// +optional
	BlockedReason string `json:"blockedReason,omitempty"`

	// planAttempt is the claim's planAttempt (the re-plan counter the runner
	// read from .coxswain/plan-attempt; 0 for the first plan). Including this
	// in progressEqual means a re-plan claim (same phase, iteration, status
	// but a new planAttempt) triggers a progress write, which refreshes
	// lastActivityTime on the claim-driven advance.
	// +optional
	PlanAttempt int `json:"planAttempt,omitempty"`

	// observedGeneration is the spec generation the pin the operator read the
	// claim against (the operator's pin, not the claim's — a claim can never
	// name a generation for itself).
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// baseCommit is the commit pin the operator read the claim against (the
	// status.baseCommit pin, D10 — the claim cannot set it for itself).
	// +optional
	BaseCommit string `json:"baseCommit,omitempty"`

	// lessonsAvailable (P5b, PLAN-PHASE5.md: "the claim carries only a
	// lessonsAvailable boolean (present on disk)") is the runner's signal that
	// it wrote .coxswain/lessons.json on the workspace volume for this run. The
	// lessons FILE is the transport (a workspace file, not the 4096-byte claim);
	// this boolean is the only lesson-related thing that rides the claim. The
	// memory-writer gate reads it: the operator creates the memory-writer Job
	// only when the Loop terminated with lessonsAvailable true (an old terminal
	// Loop with no lessons file must not get a retroactive write).
	// +optional
	LessonsAvailable bool `json:"lessonsAvailable,omitempty"`

	// handoffAvailable is the claim that .coxswain/handoff.json is on the
	// workspace volume. A Loop without it gets no handoff-read Job.
	// +optional
	HandoffAvailable bool `json:"handoffAvailable,omitempty"`
}

// BudgetExceededReason names the cap that was hit (P2c/P2d); empty until
// status.budget.exceeded is true.
// +kubebuilder:validation:Enum=Tokens;WallClock;Cost
type BudgetExceededReason string

const (
	// BudgetExceededTokens: the maxTokens cap was hit.
	BudgetExceededTokens BudgetExceededReason = "Tokens"
	// BudgetExceededWallClock: the maxWallClock cap was hit.
	BudgetExceededWallClock BudgetExceededReason = "WallClock"
	// BudgetExceededCost: the maxCostUsd cap was hit.
	BudgetExceededCost BudgetExceededReason = "Cost"
)

// PausedReason is WHY a Loop is paused (P2c, item 4). It makes resume
// well-defined: spec.suspend=false resumes ONLY a Suspend pause; a Stall or
// Budget pause resumes via the coxswain.io/resume annotation (P2f). The
// owner's escape for an un-raisable budget is a fork (ADR-0003).
// +kubebuilder:validation:Enum=Suspend;Stall;Budget
type PausedReason string

const (
	// PausedReasonSuspend: the operator set spec.suspend=true.
	PausedReasonSuspend PausedReason = "Suspend"
	// PausedReasonStall: the stall detector fired with stallAction=Pause.
	PausedReasonStall PausedReason = "Stall"
	// PausedReasonBudget: a budget cap was hit with onExceeded=Pause.
	PausedReasonBudget PausedReason = "Budget"
)

// JudgeProxyUsage is the last-read state of the Judge proxy's cumulative
// usage counters (J5b, D141), the Judge proxy's counterpart of the
// BudgetStatus last* fields.
type JudgeProxyUsage struct {
	// lastBootID is the Judge proxy boot ID the last-read counters came from.
	// +optional
	LastBootID string `json:"lastBootID,omitempty"`
	// lastPromptTokens is the last-read cumulative prompt-token counter.
	// +optional
	LastPromptTokens int64 `json:"lastPromptTokens,omitempty"`
	// lastCompletionTokens is the last-read cumulative completion-token counter.
	// +optional
	LastCompletionTokens int64 `json:"lastCompletionTokens,omitempty"`
	// lastRequests is the last-read cumulative request counter (all forwarded
	// requests, metered plus unmetered).
	// +optional
	LastRequests int64 `json:"lastRequests,omitempty"`
	// lastUnmeteredRequests is the last-read cumulative unmetered-request counter.
	// +optional
	LastUnmeteredRequests int64 `json:"lastUnmeteredRequests,omitempty"`
}

// ConfigurationHoldStatus is the operator's record of a hold for a wrong configuration.
type ConfigurationHoldStatus struct {
	// since is when the hold started.
	Since metav1.Time `json:"since"`

	// agentStoppedAt is when the operator stopped the agent. The time from then
	// until the repair is not active time.
	// +optional
	AgentStoppedAt *metav1.Time `json:"agentStoppedAt,omitempty"`
}

// BudgetStatus is the operator's record of the Loop's accumulated budget
// consumption (P2c; the counts are accumulated by P2d from the model proxy
// endpoint, ADR-0009). The last* fields carry the last-READ CUMULATIVE
// counter values the operator's delta logic consumes (item 2): when the
// proxy pod is recreated the counters reset, and bootIDChanged flags it.
type BudgetStatus struct {
	// promptTokens is the accumulated prompt-token total across boot-ID
	// changes.
	// +optional
	PromptTokens int64 `json:"promptTokens,omitempty"`

	// completionTokens is the accumulated completion-token total across
	// boot-ID changes.
	// +optional
	CompletionTokens int64 `json:"completionTokens,omitempty"`

	// requests is the accumulated number of requests the proxy forwarded to
	// the upstream (metered plus unmetered).
	// +optional
	Requests int64 `json:"requests,omitempty"`

	// unmeteredRequests is the CUMULATIVE count of requests the proxy could
	// not meter (item 3: a count, not a last-request flag).
	// +optional
	UnmeteredRequests int64 `json:"unmeteredRequests,omitempty"`

	// costUsd is the derived cost in USD as a decimal string (P2d: derived
	// from the token counts and the prices, never measured).
	// +optional
	CostUsd string `json:"costUsd,omitempty"`

	// activeSeconds is the accumulated ACTIVE time in seconds (item 10).
	// Time spent Paused is not counted: the accumulation stops while the
	// Loop is paused (P2d) and lastActiveStamp is reset to now on resume
	// (P2f) so the first post-resume reconcile does not add the pause's
	// duration.
	// +optional
	ActiveSeconds int64 `json:"activeSeconds,omitempty"`

	// exceeded is true when any spec.budget cap is hit. It is sticky until
	// re-evaluated on resume (item 5 — P2f's resume re-evaluates the
	// current caps against the current counts; raising a cap clears it).
	// +optional
	Exceeded bool `json:"exceeded,omitempty"`

	// exceededReason names the cap that was hit (Tokens|WallClock|Cost);
	// empty until exceeded is true.
	// +optional
	ExceededReason BudgetExceededReason `json:"exceededReason,omitempty"`

	// lastBootID is the proxy bootID the last-read counters came from
	// (item 2). Empty before the first read.
	// +optional
	LastBootID string `json:"lastBootID,omitempty"`

	// lastPromptTokens is the last-READ CUMULATIVE prompt-token counter
	// from the proxy (item 2) — the operator's delta logic consumes it.
	// +optional
	LastPromptTokens int64 `json:"lastPromptTokens,omitempty"`

	// lastCompletionTokens is the last-READ CUMULATIVE completion-token
	// counter from the proxy (item 2).
	// +optional
	LastCompletionTokens int64 `json:"lastCompletionTokens,omitempty"`

	// lastRequests is the last-READ CUMULATIVE request counter from the proxy
	// (item 2; all forwarded requests, metered plus unmetered).
	// +optional
	LastRequests int64 `json:"lastRequests,omitempty"`

	// lastUnmeteredRequests is the last-READ CUMULATIVE unmetered-request
	// counter from the proxy (item 2).
	// +optional
	LastUnmeteredRequests int64 `json:"lastUnmeteredRequests,omitempty"`

	// judgeProxy is the Judge proxy's own delta state (J5b, D141): the Judge
	// proxy (<loop>-jproxy) exists only while the Judge Job runs, and its
	// usage is folded into the SAME totals above with its own boot-ID delta
	// (a new jproxy for a later verify has a new boot ID, so its counters
	// are added in full and never subtracted). Absent until a Judge proxy
	// has been read.
	// +optional
	JudgeProxy *JudgeProxyUsage `json:"judgeProxy,omitempty"`

	// bootIDChanged is true (sticky) when a proxy pod recreate wiped the
	// counters between reads (the honest-limit marker, P2a): the
	// accumulated totals jumped back relative to the last-read values.
	// +optional
	BootIDChanged bool `json:"bootIDChanged,omitempty"`

	// lastActiveStamp is the last reconcile's active-time accumulation point
	// (item E). The operator sets it to now on every non-paused reconcile
	// and resets it to now on resume (P2f), so the first post-resume
	// reconcile does not add the pause's duration to activeSeconds.
	// +optional
	LastActiveStamp *metav1.Time `json:"lastActiveStamp,omitempty"`

	// lastUsageReadAt is when the operator last SUCCESSFULLY read the model
	// proxy's usage endpoint (F44). The token and cost caps decide on the
	// last successful read, so a stale value here means "the caps are
	// evaluating old numbers" — the absence of a cap firing is then not
	// evidence that usage is low. Empty before the first good read.
	// +optional
	LastUsageReadAt *metav1.Time `json:"lastUsageReadAt,omitempty"`

	// consecutiveReadFailures counts usage reads that failed since the last
	// good one (F44). At or past the operator's threshold the
	// BudgetReadingStale condition is set; a good read resets it to 0.
	// +optional
	ConsecutiveReadFailures int32 `json:"consecutiveReadFailures,omitempty"`
}

// StallEntry is one verify-failure iteration's record in status.stallHistory
// (P2c/P2e). jobName is the dedup key (item 6): a re-read of the same verify
// Job appends no entry.
type StallEntry struct {
	// iteration is the iteration number of the failing verify run: 0 for the
	// first run, then 2, 3 … (1 is skipped — F90).
	Iteration int `json:"iteration"`

	// jobName is the verify Job's name (<loop>-verify-<iteration>) — the
	// dedup key (item 6).
	// +kubebuilder:validation:MinLength=1
	JobName string `json:"jobName"`

	// hash is the SHA-256 hex of the normalised failing output (P2e).
	Hash string `json:"hash"`

	// diffHash is the SHA-256 hex of the agent's diff baseCommit..verifiedCommit
	// EXCLUDING the protected paths (D79(b)): N consecutive failures with the
	// same diffHash are a stall even when the failing output varies. Empty
	// when the verify Job did not report one (an older Job, no tamper step).
	// +optional
	DiffHash string `json:"diffHash,omitempty"`

	// normalisationVersion is the version of the normalisation the hash was
	// computed with (the P2e constant). A change resets the consecutive run
	// (a v1 and a v2 hash of the same output must not be conflated).
	// +kubebuilder:validation:MinLength=1
	NormalisationVersion string `json:"normalisationVersion"`

	// check is the failing check's name.
	Check string `json:"check"`

	// at is the verify Job pod's finish time (kubelet-recorded).
	At metav1.Time `json:"at"`
}

// JudgeStatus is the operator's record of the advisory Judge's verdict
// (ADR-0011). The Judge's reply has a fixed shape (the same verdict pattern
// as the Memory Curator, ADR-0002): a boolean, a 0-100 score, and a
// one-line reason of at most 200 characters. Anything outside that shape —
// a parse failure, a longer reason, a missing boolean — counts as
// unavailable, which the operator records as a JudgeVerdict=Unknown
// condition with reason JudgeUnavailable (D124); the boolean stays nil.
type JudgeStatus struct {
	// verdict is the Judge's boolean answer: did the change meet the goal
	// without gaming the acceptance? nil = Unknown (the Judge was not run or
	// was unavailable) — distinct from the boolean, never read as a pass or
	// a fail (D122/D124).
	// +optional
	Verdict *bool `json:"verdict,omitempty"`

	// score is the Judge's confidence score, 0-100 (part of the fixed shape;
	// recorded as-is, never re-interpreted by the operator).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	Score int32 `json:"score,omitempty"`

	// reason is the Judge's one-line reason, at most 200 characters. A
	// longer reason is a malformed reply (unavailable), not a truncated
	// record: the operator records the fixed shape, never prose.
	// +kubebuilder:validation:MaxLength=200
	// +optional
	Reason string `json:"reason,omitempty"`

	// truncated is true when the diff handed to the Judge exceeded the 256
	// KiB cap and was truncated to its first 256 KiB: the verdict is
	// recorded on that fact (ADR-0011).
	// +optional
	Truncated bool `json:"truncated,omitempty"`

	// at is the Judge Job pod's finish time (kubelet-recorded), set when the
	// verdict is recorded.
	// +optional
	At *metav1.Time `json:"at,omitempty"`
}

// HandoffStatus is the agent's handoff: unverified claims, screened for secrets
// and bounded by the operator.
type HandoffStatus struct {
	// notDone is what the agent says it left undone.
	// +kubebuilder:validation:MaxItems=5
	// +kubebuilder:validation:items:MaxLength=300
	// +optional
	NotDone []string `json:"notDone,omitempty"`

	// issues is the problems the agent says it found outside the goal.
	// +kubebuilder:validation:MaxItems=5
	// +kubebuilder:validation:items:MaxLength=300
	// +optional
	Issues []string `json:"issues,omitempty"`

	// commands is the last shell commands of the run, oldest first. Only the
	// reference runner's built-in engine records them.
	// +kubebuilder:validation:MaxItems=10
	// +optional
	Commands []HandoffCommand `json:"commands,omitempty"`

	// commandsRun is how many commands the run made in all.
	// +kubebuilder:validation:Minimum=0
	// +optional
	CommandsRun int32 `json:"commandsRun,omitempty"`

	// withheld is how many entries the operator dropped because they look like
	// they contain a secret.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Withheld int32 `json:"withheld,omitempty"`

	// truncated is true when an entry was cut or dropped to fit the limits.
	// +optional
	Truncated bool `json:"truncated,omitempty"`
}

// HandoffCommand is one shell command and its exit code, as claimed.
type HandoffCommand struct {
	// command is the command line, on one line.
	// +kubebuilder:validation:MaxLength=200
	Command string `json:"command"`

	// exitCode is the command's exit code; -1 when a timeout or a signal ended
	// it.
	ExitCode int32 `json:"exitCode"`
}

// Loop condition types (the DeliveredCondition pattern).
const (
	// HandoffRecordedCondition says what became of the handoff of a Loop that has
	// finished or waits for its delivery:
	// True (Recorded) when status.handoff holds the agent's claims, False when
	// there is none (Missing) or it could not be read (Unavailable), Unknown
	// (Reading) while the handoff-read Job runs. It never affects the phase.
	HandoffRecordedCondition = "HandoffRecorded"
	// PlanApprovedCondition (PLAN-BETA B3; PLAN.md Phase 4) is the plan
	// approval signal. The operator is the SOLE writer: it sets it to True
	// with reason Approved and a message that carries the SHA-256 of the
	// plan, consumed from the user's one-shot coxswain.io/approve
	// annotation (cox approve writes the annotation — the operator parses
	// the hash from the annotation, does NOT compute the hash itself, and a
	// missing/incorrect hash is the operator's decision, not the user's
	// mistake). When the plan changes (a fresh Planning run re-writes
	// PLAN.md), the operator clears the condition and the Loop re-enters
	// AwaitingApproval (the plan the user approved is no longer the one on
	// the disk).
	//
	// The user does not write this condition (before D85 the CLI set it;
	// since D85 the CLI patches only the annotation, and the editor role's
	// loops/status grant is get-only). The operator clears the condition
	// when the plan changes and re-stamps LastTransitionTime. Rejection is
	// PlanRejected, a separate condition.
	PlanApprovedCondition = "PlanApproved"
	// PlanRejectedCondition (PLAN-BETA B3; PLAN.md Phase 4) is the rejection
	// signal. The operator is the sole writer: it sets it to True with
	// reason Rejected and a message that carries the reason, consumed from
	// the user's one-shot coxswain.io/reject annotation (cox reject
	// --reason writes the annotation — the operator parses the reason from
	// the annotation — a missing/empty
	// reason is the operator's decision to treat as Replan with an empty
	// reason, not a hard fail). The operator's action on it depends on
	// spec.approval.onReject: Replan re-enters Planning (the operator writes
	// the reason to the workspace for the next plan); Fail is terminal
	// (the operator sets the Loop to Failed:PlanRejected). The operator
	// clears the condition when the re-plan completes (so the Loop can be
	// rejected again on the new plan) and when the Loop transitions out of
	// AwaitingApproval for a non-rejection reason.
	PlanRejectedCondition = "PlanRejected"
	// StalledCondition is True when the stall detector has fired (P2e).
	StalledCondition = "Stalled"
	// BudgetExceededCondition is True when status.budget.exceeded is true
	// (P2d).
	BudgetExceededCondition = "BudgetExceeded"
	// PausedCondition is True while the phase is Paused; the message names
	// the pausedReason (P2f).
	PausedCondition = "Paused"
	// ModelAvailableCondition is True while the model backend is reachable
	// (I89). It is set to False (reason=ModelUnavailable) when the runner
	// claim carries ModelUnavailable in its blocked reason — the model
	// backend timed out after bounded retries. It is set back to True when
	// a subsequent claim succeeds (the model recovered).
	ModelAvailableCondition = "ModelAvailable"
	// MeteringDegradedCondition (F44) is True while the model proxy is
	// forwarding requests it could not meter (a response without a parseable
	// usage object, e.g. an upstream that ignores include_usage). Those
	// requests are NOT counted toward the token or cost caps. It returns to
	// False when a later read shows no new unmetered request. Surfacing
	// only: it does not hold the Loop.
	MeteringDegradedCondition = "MeteringDegraded"
	// SandboxNotStartingCondition (F48) is True while the sandbox pod has been
	// Pending for several minutes with no container started (e.g. a Secret
	// volume whose Secret does not exist: the kubelet reports it only as a
	// FailedMount Event). It returns to False once the pod starts, and (reason
	// SandboxStopped) when the Loop is Paused or terminal (I279): the operator
	// stops the sandbox then, so the condition no longer applies. Surfacing
	// only: it does not fail the Loop. Since F48b the volume case is bounded:
	// a FailedMount / FailedAttachVolume / FailedMapVolume Event on the pod
	// past sandboxMountGrace counts as a sandbox infra failure (AgentFailed=True
	// with the kubelet's reason, retried sandboxInfraRetries times, then
	// Failed:SandboxFailed). A wedge that produces no such Event is still only
	// surfaced here.
	SandboxNotStartingCondition = "SandboxNotStarting"
	// SandboxFenceNotReadyCondition is True while the sandbox pod's fence-wait
	// init container has run out of budget (reason FenceNotReady): the node's
	// kubelet stayed reachable under the Loop's NetworkPolicy, so the CNI has
	// not fenced the pod and the agent is held (the kubelet retries fence-wait).
	// It returns to False (reason FenceUp) once fence-wait passes or the pod is
	// gone, and (reason SandboxStopped) when the Loop is Paused or terminal
	// (I279): the operator stops the sandbox then, so the condition no longer
	// applies. Surfacing only: the sandbox already fails closed.
	SandboxFenceNotReadyCondition = "SandboxFenceNotReady"
	// SandboxEnforcementNotProvenCondition (ADR-0017) is True while the agent is
	// held because nothing showed that KubeArmor enforces the exec and files lists
	// of the policy on its container. Reason NoRefusal: the runner tried until its
	// limit, and the kubelet starts it again. Reason ProofPathAllowed: a list allows
	// the path that the runner tries, so there can be no proof. It returns to False
	// with reason Proven, PodGone (the pod is gone or replaced), PolicyChanged, or
	// SandboxStopped (the Loop is Paused or terminal). It does not fail the Loop.
	SandboxEnforcementNotProvenCondition = "SandboxEnforcementNotProven"

	// WorkspaceCloneFailedCondition (I284 / D146 (a)) signals that the clone
	// Job (<loop>-clone) — which runs the FIRST git clone of the workspace
	// repo (baseCommit empty) — has failed TERMINALLY (the Job controller set
	// the JobFailed condition — retries exhausted or the active deadline
	// passed — or the evidence is gone: a Succeeded Job whose pod was deleted
	// before status.baseCommit was recorded). The sandbox is held Suspended by
	// the clone gate (cloneGateSuspended) until the failure is cleared (the
	// USER deletes the clone Job to re-run the clone; the operator surfaces the
	// failure and keeps the failed Job in place as evidence — it never deletes
	// it). One Warning Event
	// on the transition (the F84 pattern: the hold is visible on the object,
	// not silent).
	WorkspaceCloneFailedCondition = "WorkspaceCloneFailed"
	// BudgetReadingStaleCondition (F44) is True while the operator cannot
	// read the model proxy's usage endpoint (consecutive failures at or past
	// the threshold): the token and cost caps are evaluating the last
	// successful reading, so they cannot fire on new spend. It returns to
	// False on the next good read. A proxy pod that is not up yet (absent, no
	// pod IP, inside proxyUsageStartGrace) is not a failure and is not counted
	// (F84). Surfacing only: it does not hold the Loop.
	BudgetReadingStaleCondition = "BudgetReadingStale"
	// ModelProxyNotReadyCondition (F84) is True while the D35a gate is holding
	// the sandbox Suspended because the Loop's model proxy pod is not Ready (it
	// does not exist, is not owned by the Loop, or is still starting). Without
	// it the hold is silent: the budget read treats the shape as "no reading
	// yet" (proxy.ErrNotReady), so BudgetReadingStale cannot fire on a proxy
	// that never comes up. The message names the pod and the phase. Cleared
	// (False/Ready) once the pod is Ready, and (False/NoEndpoint) when the Loop
	// has no model endpoint. Surfacing only: the hold itself is unchanged.
	ModelProxyNotReadyCondition = "ModelProxyNotReady"
	// ProxyNotReadyCondition (T-233) is True while the egress proxy (I42b) or
	// any tool proxy (D41c) is not owned+Ready and the sandbox is held
	// Suspended for it. Before T-233 those two gates were silent: the sandbox
	// was suspended with no condition and no Event naming the proxy, so a Loop
	// whose egress image could not pull looked exactly like a healthy one in
	// `kubectl get loop` and `cox describe`. ONE condition covers both gate
	// pairs; its message names every not-Ready proxy with a stable reason
	// phrase, and the Reason encodes the shape: "Starting" while every
	// not-Ready proxy is merely starting (the normal first start is NOT a
	// fault: no Event, no fault language), "ProxyNotReady" once at least one
	// proxy is in a fault shape (cannot pull its image, crashing, rejected
	// configuration, not owned, unreadable). ONE Warning Event rides the
	// escalation into the fault shape; the raw kubelet/error detail rides on
	// the Event only, never on the condition message (F84c). Cleared
	// (False/Ready) once every required proxy is Ready, (False/NotRequired)
	// when the Loop no longer requires an egress or tool proxy, and
	// (False/LoopTerminal) when the Loop is terminal (F84c). A Loop with no
	// network allows and no tools never gets the condition at all. The model
	// proxy keeps its own condition (ModelProxyNotReady). Surfacing only: the
	// hold itself — the same reads, the same fail-closed direction — is
	// unchanged.
	ProxyNotReadyCondition = "ProxyNotReady"
	// BudgetHoldCondition (D77, R30: owner chose (b) for maxCost / (a) for
	// maxTokens) is True while a maxCost Loop's usage reading is stale
	// (BudgetReadingStale == True, F44): the cost cap cannot be enforced
	// without a fresh reading, and the owner's choice for maxCost is to HOLD
	// (the phase advance and any new sandbox/iteration are blocked; a running
	// sandbox is suspended) while the proxy and the usage read keep running
	// so a recovered reading releases the hold automatically (False,
	// reason ReadingFresh). maxTokens-only Loops are never held: for them a
	// stale reading is surfaced only (F44).
	BudgetHoldCondition = "BudgetHold"
	// RunnerAvailableCondition (F56) reports whether the sandbox will actually
	// run the operator's runner. It is False/RunnerImageUnset when neither
	// --runner-image nor spec.agent.image is set: agentPodSpec then keeps the
	// container's `sh -c sleep infinity` stand-in, so the Loop looks Running and
	// never advances, and before F56 nothing on the object said so (the only
	// trace was the missing runner in the operator's flags). It is True/
	// RunnerImageSet when the runner runs, and True/AgentImagePinned when
	// spec.agent.image is set to some other image — that image's stand-in is the
	// documented debugging opt-out (see the RunnerImage field), so it is not a
	// degradation. Surfacing only: the fallback itself is unchanged, and the
	// condition never fails the Loop.
	RunnerAvailableCondition = "RunnerAvailable"
	// AgentFailedCondition (F6, dogfood finding) is True while the operator
	// is deciding what to do about a sandbox pod that FAILED without a phase
	// claim (evicted, OOMKilled, or the agent container terminated without a
	// claim — the silent-Planning wedge F6 fixes). The condition's reason is
	// the pod's failure reason (Evicted / OOMKilled / Error / … — the
	// pod.status.reason / pod condition reason when set, falling back to the
	// container's termination reason; `PodFailed` when the kubelet recorded
	// neither) and its message carries the kubelet
	// message ("Usage of EmptyDir volume tmp exceeds the limit 100Mi").
	// `PodFailed` is also the reason when the kubelet recorded a reason the
	// condition schema cannot store (pod.status.reason is free text; e.g.
	// "Low on ephemeral-storage") — the kubelet's text stays in the message
	// then, so the evidence is not lost (F89, F89b).
	// F48: it is also set, with reason CreateContainerConfigError, when a
	// container NEVER STARTED because the kubelet could not configure it; the
	// message then says "has not started (waiting: ...)", not "terminated".
	// It is set to False / Recovered by the first reconcile pass after it
	// went True (no claim is required) and set True again in that same pass
	// if the failure is still detected, so False / Recovered means the
	// failure check found no failure (or its pod read failed and gave no
	// decision; a later pass sets it True again if the failure is detected),
	// not that the agent has made progress;
	// it is removed once the bounded retry is
	// exhausted (the distinct SandboxFailed Failed-condition carries the
	// durable record). The condition is a SURFACE (I90), not a gate input:
	// the phase machine does not read it (ADR-0005 is preserved — the only
	// thing that advances the phase is a valid claim).
	AgentFailedCondition = "AgentFailed"
	// PhaseBlockedCondition (I47 follow-up, design note I47-COMMIT-BLOCK-SURFACE.md,
	// PR #570) records that the operator is HOLDING a phase on a blocked
	// claim: the runner's last claim for the phase is status=blocked (the
	// motivating case is the commitWorkspace size-cap refusal — a new file
	// over the 1 MiB cap — but any non-special blocked claim is surfaced),
	// and no advance can happen until the next agent run produces a success
	// claim. True carries the runner's blockedReason in the message (so
	// `kubectl cox describe` names the offender — the offending file and the
	// cap), and one Warning Event (reason PhaseBlocked) fires per transition
	// into True. It is cleared (removed) when the phase produces a success
	// claim. It is cleared (removed) on the terminal transition too: once
	// the bounded count exhausts, the distinct Failed condition (reason
	// PhaseBlocked, or StepBudgetExhausted for a step-budget episode — the
	// runner's one-line maxSteps refusal, T-111) carries the durable record,
	// mirroring F6's AgentFailed handling. The PlanMismatch / PlanChanged
	// and ModelUnavailable blocked claims keep their own existing handling
	// and never set it. The condition is a SURFACE (I90) plus the input to
	// the bounded count (status.phaseBlock): the phase machine itself still
	// advances only on a valid claim (ADR-0005); the bounded count's
	// terminal failure is a SEPARATE decision the operator makes once the
	// hold has lasted too long (the F6/I65 bounded-failure pattern mirrored
	// onto the blocked-claim hold).
	PhaseBlockedCondition = "PhaseBlocked"
	// CheckpointsAvailableCondition (B1, D59) records whether volume-snapshot
	// checkpoints are possible for this Loop. True + reason Available = the
	// VolumeSnapshot CRD exists and the workspace PVC's CSI driver has a
	// VolumeSnapshotClass (checkpoints are taken after each verify,
	// passed or failed). False + a named reason (VolumeSnapshotCRDMissing / NoSnapshotClassForDriver,
	// or SnapshotCreateFailed) = checkpoints are NOT being taken; the Loop
	// carries on with the A2 PVC-resume under BestEffort (a VISIBLE fallback,
	// I90), while under Required the Loop is already terminal
	// Failed:CheckpointUnavailable (the gate runs at start, before any
	// phase work). Absent = the check has not run yet (the PVC's
	// provisioner/driver is not known until the PVC has a storageClass).
	CheckpointsAvailableCondition = "CheckpointsAvailable"
	// RestoreCondition (B2, PLAN-BETA) records the workspace PVC's restore
	// state for spec.restoreFrom (rollback) and spec.forkOf (fork seeding).
	// True + reason Restored = the workspace PVC was recreated from the
	// named checkpoint and the Loop resumed (A2 path). False + a named
	// reason = the restore was rejected or has not succeeded yet:
	// RestoreSourceMissing (the named checkpoint's VolumeSnapshot does not
	// exist), RestoreSourceUntrusted (a fork's source snapshot does not carry
	// the source Loop's label), RestoreSourceNotReady (the snapshot is not
	// ReadyToUse — the restore is DEFERRED, retried each reconcile, and is NOT
	// a terminal
	// rejection), RestoreRejected (the spec is malformed or the restore
	// failed). Absent = no restore was requested and the PVC was never lost.
	// A PVC lost with no usable checkpoint carries on with the A2 PVC-resume
	// — that is surfaced by the Restore condition False reason
	// NoUsableCheckpoint + the WorkspaceRestoreUnavailable Event (I90).
	RestoreCondition = "Restore"
	// PlanMismatchCondition (I93, R29 P2) SURFACES the runner's plan-hash
	// mismatch at Implementing start (R29 I93: the runner detects that the
	// current PLAN.md differs from the approved hash, or is missing with a
	// non-empty approved hash, BEFORE any agent work, and claims a
	// PlanMismatch block). The operator sets it to True (reason
	// PlanHashMismatch) with the two hashes in the message when the claim
	// carries PlanMismatch=true; it is cleared (to False, reason Cleared)
	// once the Loop leaves AwaitingApproval (a re-approval re-releases the
	// hold). It is a SURFACE (I90: visible via `kubectl cox describe`), not
	// a gate input — the phase machine does not read it (ADR-0005 is
	// preserved: the re-hold comes from clearing the PlanApproved condition
	// + the approval gate, the condition only surfaces the mismatch).
	PlanMismatchCondition = "PlanMismatch"
	// SecretsUsableCondition (R30 D76/D102) records whether every Secret the
	// Loop names is opted in for use by the operator. The operator mounts or
	// presents the three Secret references a Loop names (spec.workspace.
	// gitCredentialSecret, spec.agent.endpointSecretRef, and the referenced
	// AgentPolicies' tools credentialSecretRef) — before ANY object that uses
	// a Secret is created, the operator checks that each exists and carries
	// the label coxswain.io/usable: "true". The check reads Secret METADATA
	// ONLY through the manager's API reader (never the cached client — a
	// cached Get on Secrets would start a cluster-wide list/watch the operator
	// has no RBAC for). True + reason OptedIn = every named Secret is opted
	// in and the Loop proceeds. False + a named reason = the Loop is HELD
	// (no sandbox, no verify/deliver Job, no proxy objects) and requeued:
	// NamespaceNotEnabled (the operator has no secrets get grant in the
	// Loop's namespace — the D102 opt-in RoleBinding is missing),
	// SecretNotFound (the named Secret does not exist), SecretNotOptedIn
	// (the Secret exists but its coxswain.io/usable label is missing or not
	// "true"). True + reason NoSecrets = the Loop names no Secret; the
	// condition is set (never absent) so the absence never means "unchecked".
	SecretsUsableCondition = "SecretsUsable"
	// JudgeVerdictCondition (ADR-0011) mirrors status.judge: True or False
	// with the recorded verdict, Unknown (reason JudgeUnavailable) when the
	// Judge Job errored, timed out, or reported a malformed reply (D124).
	// Advisory only (D122): nothing downstream reads it as a pass or a fail
	// — the false verdict's only effect is to hold the delivered PR to a
	// draft, whatever spec.delivery.draft says.
	JudgeVerdictCondition = "JudgeVerdict"
	// ReasonJudgeUnavailable is the reason on the JudgeVerdict condition when
	// the Judge is unavailable (an error, timeout, or malformed reply): the
	// verdict is Unknown, the Loop proceeds, and Succeeded is recorded as if
	// the Judge had not run (D124; R26 I90 surfaces the failure via a
	// Warning Event as well).
	ReasonJudgeUnavailable = "JudgeUnavailable"
	// VerifyScratchValidCondition (ADR-0013, T-20) reports whether
	// spec.verify.tmpSizeLimit fits inside the check container's
	// ephemeral-storage limit. A scratch sizeLimit above the pod's ephemeral
	// ceiling is meaningless (the pod limit fires first), so validateStep
	// holds the Loop with this condition (False, VerifyScratchLimit) plus a
	// Warning Event naming both values and the fix: no sandbox, no verify Job
	// until the spec is corrected.
	VerifyScratchValidCondition = "VerifyScratchValid"
	// VerifySuspiciousCondition (D135, ADR-0005 D17.2): the diff scan's
	// advisory flag.
	VerifySuspiciousCondition     = "VerifySuspicious"
	ReasonSubversionPatternInDiff = "SubversionPatternInDiff" // True
	ReasonNoSubversionPattern     = "NoSubversionPattern"     // False
	ReasonScanUnavailable         = "ScanUnavailable"         // Unknown
	// DNSForwarderNotReadyCondition (I284 part 2 / D146 (a)) is True while the
	// Loop's DNS forwarder pod (coxswain-dns-<loop>) is not Ready: the sandbox
	// and the verify Job resolve through it (their dnsPolicy is None + dnsConfig
	// names the forwarder Service), so an absent or starting forwarder means
	// the agent's code cannot resolve anything (the forwarder is the ONLY DNS
	// route; the netpol fence blocks the direct kube-dns route). It follows the
	// ModelProxyNotReady pattern (F84): surfaced as a condition + one Warning
	// Event on the transition, cleared (False/Ready) once the pod is Ready.
	// Surfacing only: the hold itself (the sandbox Suspended while the forwarder
	// is not Ready) is unchanged.
	DNSForwarderNotReadyCondition = "DNSForwarderNotReady"
)

// SecretsUsable condition reasons (the named values on the condition).
type SecretsUsableReason string

const (
	// SecretsUsableReasonOptedIn: every named Secret exists and carries the
	// opt-in label.
	SecretsUsableReasonOptedIn = "OptedIn"
	// SecretsUsableReasonNoSecrets: the Loop names no Secret (the condition
	// is True so the absence never means "unchecked").
	SecretsUsableReasonNoSecrets = "NoSecrets"
	// SecretsUsableReasonNamespaceNotEnabled: the operator's Get on a named
	// Secret returned Forbidden — the D102 per-namespace opt-in RoleBinding
	// (the coxswain-secret-reader ClusterRole bound to the operator's
	// ServiceAccount in the Loop's namespace) is missing.
	SecretsUsableReasonNamespaceNotEnabled = "NamespaceNotEnabled"
	// SecretsUsableReasonSecretNotFound: the named Secret does not exist in
	// the Loop's namespace.
	SecretsUsableReasonSecretNotFound = "SecretNotFound"
	// SecretsUsableReasonSecretNotOptedIn: the named Secret exists but its
	// coxswain.io/usable label is missing or not "true".
	SecretsUsableReasonSecretNotOptedIn = "SecretNotOptedIn"
	// SecretsUsableReasonSecretReadFailed: the operator could not read a named
	// Secret, so the condition is Unknown.
	SecretsUsableReasonSecretReadFailed = "SecretReadFailed"
)

// B2 restore condition reasons (the RestoreCondition's named reasons;
// I90: fallbacks and rejections are named and visible, never silent).
const (
	// RestoreReasonRestored: the workspace PVC was restored from the named
	// checkpoint (the restore completed this Loop's life).
	RestoreReasonRestored = "Restored"
	// RestoreReasonSourceMissing: the named checkpoint's VolumeSnapshot does
	// not exist (the checkpoint was GC'd, or the name/iter is unknown).
	// Terminal: the operator does not retry (the object is gone).
	RestoreReasonSourceMissing = "RestoreSourceMissing"
	// RestoreReasonSourceUntrusted: a VolumeSnapshot with the name of the
	// fork's source checkpoint exists, but it does not carry the source Loop's
	// label, so Coxswain did not take it (I123). The fork is refused, like
	// RestoreSourceMissing, and the snapshot is not changed.
	RestoreReasonSourceUntrusted = "RestoreSourceUntrusted"
	// RestoreReasonCRDMissing: the named checkpoint cannot be resolved
	// because the VolumeSnapshot CRD (snapshot.storage.k8s.io) is not
	// installed on this cluster — so no checkpoint exists to be missing.
	// Terminal, like RestoreSourceMissing, but its own reason: the message
	// must not claim the snapshot "was never taken or was GC'd" when the
	// operator never looked for one (F52 A1). The value is the reason the
	// CheckpointsAvailable condition already uses for the same cause.
	RestoreReasonCRDMissing = "VolumeSnapshotCRDMissing"
	// RestoreReasonSourceNotReady: the named checkpoint's VolumeSnapshot
	// exists but is not ReadyToUse yet (the snapshot-controller has not
	// finished). NOT terminal: the operator defers the restore and retries
	// each reconcile (the in-progress state — no restore decision, I49).
	RestoreReasonSourceNotReady = "RestoreSourceNotReady"
	// RestoreReasonRejected: the restore spec is malformed or a restore
	// attempt failed (visible, never a silent ignore).
	RestoreReasonRejected = "RestoreRejected"
	// RestoreReasonNoVerifiedCommit: a rollback was refused because the
	// checkpoint has no trustworthy record of the commit it holds (a legacy,
	// malformed, missing or foreign status.checkpoints entry), so the restored
	// tree could not be re-verified. Nothing was stopped or deleted (T-80).
	RestoreReasonNoVerifiedCommit = "NoVerifiedCommit"
	// RestoreReasonNoUsableCheckpoint: the workspace PVC was LOST and no
	// usable checkpoint exists (the latest recorded checkpoint's
	// VolumeSnapshot is absent — GC'd or never taken). The Loop falls back
	// to the A2 PVC-resume (the PVC is recreated EMPTY) — a VISIBLE
	// fallback, not a silent ignore (I90).
	RestoreReasonNoUsableCheckpoint = "NoUsableCheckpoint"
	// RestoreReasonStoppingSandbox: the ROLLBACK restore is in progress —
	// the sandbox was just suspended (a mounted PVC is held by
	// kubernetes.io/pvc-protection until the pod is gone; the A2 kill path
	// stops it the same way). NOT terminal: the operator deletes the PVC on
	// the next reconcile, once the sandbox is stopped, and recreates it from
	// the snapshot (in-progress state, I49).
	RestoreReasonStoppingSandbox = "StoppingSandbox"
	// RestoreReasonStoppingWorkloads: the ROLLBACK restore is in progress —
	// the Loop-owned verify and deliver Jobs are being deleted (the delete is
	// async — the Job controller deletes the Pods; the PVC is held by
	// kubernetes.io/pvc-protection while any Loop-owned pod mounts it; the
	// sandbox is stopped once the Jobs are gone). NOT terminal (in-progress
	// state, I49).
	RestoreReasonStoppingWorkloads = "StoppingWorkloads"
	// RestoreReasonDeletingPVC: the ROLLBACK restore is in progress — the
	// sandbox is stopped and the workspace PVC delete has been issued (the
	// delete is async; the PVC may still be present with a deletionTimestamp)
	// and the PVC is recreated from the snapshot once it is gone. NOT
	// terminal (in-progress state, I49).
	RestoreReasonDeletingPVC = "DeletingPVC"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Iteration",type=integer,JSONPath=`.status.iteration`
// +kubebuilder:printcolumn:name="Judge",type=string,JSONPath=`.status.judgeSummary`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// D20: the Loop name names the Sandbox (and its Service, if one is enabled),
// so it must be a DNS-1035 label (lowercase, start with a letter, no dots) of
// at most 55 chars (63 - len("-sandbox")). The per-Sandbox Service is opt-in
// (spec.service: true, D22) and Coxswain does not set it, but a stricter name
// costs nothing and is still required if a Service is ever enabled (e.g. a
// runner health endpoint). Loop names are normally DNS-1123 subdomains
// (dots/digits/253 chars allowed), so this is enforced at admission rather
// than left to a later Service-create failure.
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$') && size(self.metadata.name) <= 55",message="Loop name must be a DNS-1035 label of at most 55 characters (it names the Sandbox, and its Service if one is enabled)"
// S3 (review P1): a plain http:// repo URL may only point at an in-cluster
// host. Plain http sends any git credentials in cleartext (a
// spec.workspace.gitCredentialSecret would leak over the wire), so an
// http://host not ending in the in-cluster service suffixes is rejected at
// admission. https:// and ssh:// are unrestricted. The host is the first
// segment of the path after "http://", up to the first "/"; a port suffix is
// stripped. The in-cluster suffixes are ".svc" (the cluster-internal
// service-domain short form) and ".svc.cluster.local" (the FQDN form); a
// custom clusterDomain would use the latter shape.
// +kubebuilder:validation:XValidation:rule="!has(self.spec.workspace.repo) || !self.spec.workspace.repo.startsWith('http://') || (self.spec.workspace.repo.split('http://')[1].split('/')[0].split(':')[0].endsWith('.svc') || self.spec.workspace.repo.split('http://')[1].split('/')[0].split(':')[0].endsWith('.svc.cluster.local'))",message="workspace.repo: plain http:// is only allowed for in-cluster hosts (ending in .svc or .svc.cluster.local); use https:// for external hosts (git credentials would be sent in cleartext)"

// Loop is the Schema for the loops API.
type Loop struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of Loop
	// +required
	Spec LoopSpec `json:"spec"`

	// status defines the observed state of Loop
	// +optional
	Status LoopStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// LoopList contains a list of Loop
type LoopList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []Loop `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &Loop{}, &LoopList{})
		return nil
	})
}
