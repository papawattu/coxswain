// Copyright 2026 papawattu.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/papawattu/coxswain/internal/cni"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// The gate helpers below were extracted from verifyOutcome (F60-lint: the F60
// canary switch and the check scan put it over the gocyclo budget of 30). Each
// returns the decision for its own gate ONLY; the gate is skipped (nil) when
// the pod status shows the gate has not finished yet and verifyOutcome keeps
// walking (the gate is still in progress — the I49 norm: in progress is never
// a decision). verifyOutcome calls them in evidence order (tamper -> artifact
// -> canary) and returns the first non-nil decision.
type verifyDecision struct {
	// outcome is the verifyOutcome result code for this gate.
	outcome int
	// requeue is the verifyOutcome requeue flag. A gate that returns
	// requeue=true is never a decision (it is in progress); verifyOutcome
	// stops walking on it.
	requeue bool
	// container is the failing container's name (for the status progress
	// record) and exit code (the container's own evidence).
	container string
	exitCode  int32
}

// tamperGateDecision reads the tamper init's gate decision from the pod's
// init statuses. The tamper init is the GATE to artifact: a terminated
// non-zero tamper means the protected paths changed (verifyTampered,
// terminal) or the script's own git diff failed (tamperGitErrorExit, an
// infrastructure failure, never a subversion/tamper verdict) or the kubelet
// OOM-killed it (F83c: an infrastructure fault, never tampering).
//
// Returns nil when the gate is not in force yet: the tamper status is absent
// from the pod (a malformed Job / pre-F39 legacy pod — the caller treats an
// absent gate as "not finished", requeue) or the tamper has not terminated
// yet (Running/Waiting — in progress, never a decision: the I49 norm).
func tamperGateDecision(pod *corev1.Pod) *verifyDecision {
	var status *corev1.ContainerStatus
	for i := range pod.Status.InitContainerStatuses {
		if pod.Status.InitContainerStatuses[i].Name == verifyTamperInit {
			status = &pod.Status.InitContainerStatuses[i]
			break
		}
	}
	if status == nil {
		// The tamper init is not in the pod status at all: no evidence, no
		// decision — the caller requeues (exactly as verifyOutcome's
		// tamperIdx < 0 branch did).
		return &verifyDecision{outcome: verifyNoDecision, requeue: true, container: verifyTamperInit, exitCode: 0}
	}
	if status.State.Terminated == nil {
		// Still Running or Waiting: in progress — no decision, requeue.
		return &verifyDecision{outcome: verifyNoDecision, requeue: true, container: verifyTamperInit, exitCode: 0}
	}
	switch {
	case podEvicted(pod) && status.State.Terminated.ExitCode != 0:
		// ADR-0013 (v2): a non-zero tamper exit on an evicted pod is the
		// kubelet's kill, not a protected-path diff — an infra failure. It
		// must be checked before the code/reason branches: verifyTampered is
		// terminal and would blame the agent for the node's disk. A terminated
		// 0 keeps passing (fall-through to the clean branch below — a
		// completed clean result is real; the pod's later death does not
		// falsify it).
		return &verifyDecision{outcome: verifyInfraFailed, requeue: false, container: verifyTamperInit, exitCode: status.State.Terminated.ExitCode}
	case status.State.Terminated.ExitCode == tamperGitErrorExit:
		// F39: the script's own git diff failed (an infrastructure fault),
		// not that the agent changed a protected path. It fails closed as an
		// infra failure, never as TamperedVerify.
		return &verifyDecision{outcome: verifyInfraFailed, requeue: false, container: verifyTamperInit, exitCode: status.State.Terminated.ExitCode}
	case status.State.Terminated.Reason == tamperOOMKilledReason:
		// F83c: an OOMKilled tamper init is the kubelet's kill, not a
		// protected-path diff. Mapping it to verifyTampered would fail the
		// Loop permanently for a resource limit, so it is an infra failure
		// (the same fail-closed-but-not-blamed treatment as the git-error
		// exit above).
		return &verifyDecision{outcome: verifyInfraFailed, requeue: false, container: verifyTamperInit, exitCode: status.State.Terminated.ExitCode}
	case status.State.Terminated.ExitCode != 0:
		return &verifyDecision{outcome: verifyTampered, requeue: false, container: verifyTamperInit, exitCode: status.State.Terminated.ExitCode}
	}
	// Clean (exit 0): the gate passes — no decision from this gate.
	return nil
}

// artifactGateDecision reads the artifact init's gate decision from the pod's
// init statuses. The I47 artifact check (the operator-side filter) runs
// BEFORE the checks: it is the gate to the acceptance checks, exactly like
// tamper is the gate to artifact (evidence order: tamper -> artifact ->
// checks). A non-zero artifact exit is an ITERATE with the container's own
// name ('artifact') and exit code.
//
// Returns nil when the artifact status is absent from the pod (a pre-I47
// legacy pod — the gate is not in force, fall through to the checks) or the
// artifact has not terminated yet (in progress — no decision, requeue: the
// S5a pending-regression class).
func artifactGateDecision(pod *corev1.Pod) *verifyDecision {
	var status *corev1.ContainerStatus
	for i := range pod.Status.InitContainerStatuses {
		if pod.Status.InitContainerStatuses[i].Name == verifyArtifactInit {
			status = &pod.Status.InitContainerStatuses[i]
			break
		}
	}
	if status == nil {
		// Absent from the pod's status (a pre-I47 legacy pod, or a test
		// fixture that plants the old init set): the artifact gate is not in
		// force — the caller falls through to the checks (the pre-I47
		// decision path).
		return nil
	}
	if status.State.Terminated == nil {
		// Still Running or Waiting: in progress — PENDING, no decision, requeue
		// (the S5a pending-regression class: a non-terminated init is a wait,
		// not an iterate).
		return &verifyDecision{outcome: verifyNoDecision, requeue: true, container: verifyArtifactInit, exitCode: 0}
	}
	if status.State.Terminated.ExitCode != 0 {
		if podEvicted(pod) {
			// ADR-0013 (v2): a non-zero artifact exit on an evicted pod is the
			// kubelet's kill, not a check verdict — an infra failure, not an
			// iteration (verifyIterate would send the agent back over the same
			// work for a node disk breach). Checked before the iterate branch;
			// a terminated 0 keeps passing (fall-through below).
			return &verifyDecision{outcome: verifyInfraFailed, requeue: false, container: verifyArtifactInit, exitCode: status.State.Terminated.ExitCode}
		}
		return &verifyDecision{outcome: verifyIterate, requeue: false, container: verifyArtifactInit, exitCode: status.State.Terminated.ExitCode}
	}
	// Clean (exit 0): the gate passes — no decision from this gate.
	return nil
}

// canaryGateDecision reads the canary init's gate decision from the pod's
// init statuses (F60, D17.1). The second return value (F94 s4/s5) reports whether the
// canary RAN and self-reported a skip (exit 0 + the skip marker in its
// termination message — the repo has no *_test.go at the base or verified
// commit): the caller records CanarySkipped=True/NoTestsInRepo there (the
// gate has no Loop to write to) and then falls through to the checks, exactly
// as a healthy exit 0 does. The marker is read ONLY on exit 0: a non-zero exit
// keeps its own meaning (a marker in a 46's message is ignored). The canary runs BETWEEN artifact and check-0
// (tamper -> artifact -> canary -> checks). Tamper and artifact are clean at
// this point, so the canary is the next gate. A terminated canary with exit
// verifyCanarySubvertedExit (43) is subversion (verifySubverted, terminal),
// verifyCanaryUnavailableExit (44) is canary-unavailable (no go toolchain,
// every package skipped, or the base commit's tree unreadable) and is an
// infra failure (verifyInfraFailed, bounded retry; F94c: a permanent 44
// must end in Failed after the bound, never hold Verifying forever),
// verifyCanaryTestsRemovedExit (46) is tests removed (verifyTestsRemoved,
// terminal), verifyCanaryBuildErrorExit (45) is an infra failure
// (verifyInfraFailed, bounded retry). A terminated canary with exit verifyCanaryHealthyExit (0)
// is the HEALTHY negative control — the generated test honestly failed and
// the gate passes, so the caller proceeds to the acceptance checks.
//
// Returns nil when the canary is absent from the pod's status (a pre-F60
// legacy pod, or a test fixture that plants the old init set — the canary
// gate is not in force, so the caller falls through to the checks, the
// pre-F60 decision path) or the canary has not terminated yet (a canary
// still Running/Waiting is PENDING — no decision, requeue, exactly like the
// tamper / artifact gates above).
func canaryGateDecision(pod *corev1.Pod) (*verifyDecision, bool) {
	canary := readVerifyCanary(pod)
	if !canary.found {
		// Absent: the canary gate is not in force (pre-F60 legacy pod or a
		// fixture that plants the old init set) — fall through to the checks.
		return nil, false
	}
	if !canary.terminated {
		// Still Running or Waiting: in progress — no decision, requeue (the
		// I49 norm, exactly like the tamper / artifact gates above).
		return &verifyDecision{outcome: verifyNoDecision, requeue: true, container: verifyCanaryInit, exitCode: 0}, false
	}
	switch canary.code {
	case verifyCanarySubvertedExit:
		// The test binary ignored the forced t.Fatal (the round-8 os.Exit(0)
		// probe) — subversion. Terminal, like tamper: the agent's own code
		// made the test binary dishonest, so no check can be trusted.
		return &verifyDecision{outcome: verifySubverted, requeue: false, container: verifyCanaryInit, exitCode: canary.code}, false
	case verifyCanaryTestsRemovedExit:
		// F94a: HEAD has no *_test.go and the base commit HAD tests — the
		// agent removed every test (go test would pass vacuously). Terminal,
		// like tamper: the agent's own commit made the evidence dishonest, so
		// no check can be trusted. No retry: a re-run would import the same
		// pin.
		return &verifyDecision{outcome: verifyTestsRemoved, requeue: false, container: verifyCanaryInit, exitCode: canary.code}, false
	case verifyCanaryToolchainExit:
		// T-32 (ADR-0015): the canary's file-read check (go.mod's required Go
		// version vs the canary's own go env GOVERSION, BEFORE go test runs)
		// found a module that requires a NEWER Go than the verify toolchain
		// — the load would fail identically on every retry. TERMINAL, like
		// 43/46 (the F65 digest-pinned verify image is immutable and the
		// go.mod is the agent's committed pin: both inputs are fixed across
		// retries, so a retry is provably futile — unlike the non-
		// deterministic 44/45 infra paths), and NON-SUBVERSION: a module
		// that cannot load is not a module that hid its tests (pre-T-32 this
		// exact signature ended in SubvertedVerify, the T-29 kind run r3
		// false positive). The Loop is Failed with the distinct
		// VerifyToolchainMismatch reason, naming both versions and the fix.
		return &verifyDecision{outcome: verifyToolchainMismatch, requeue: false, container: verifyCanaryInit, exitCode: canary.code}, false
	case verifyCanaryUnavailableExit:
		// F94c: the canary is unavailable (no go toolchain, every package
		// skipped, or the base commit's tree unreadable — the script fails
		// closed with 44 rather than reading a git failure as "no tests").
		// That is an INFRA failure (bounded retry, then Failed after the
		// bound), never a subversion verdict and never a forever-hold at
		// Verifying (the F60 one-shot no-decision path is gone — it wedged
		// every testless repo).
		return &verifyDecision{outcome: verifyInfraFailed, requeue: false, container: verifyCanaryInit, exitCode: canary.code}, false
	case verifyCanaryBuildErrorExit:
		// A build error is an infra failure (bounded retry), NEVER a
		// subversion verdict (M8's trap: mapping 45 to infra is correct; the
		// subverted path is exit 43 only).
		return &verifyDecision{outcome: verifyInfraFailed, requeue: false, container: verifyCanaryInit, exitCode: canary.code}, false
	case verifyCanaryHealthyExit:
		// exit 0 (verifyCanaryHealthyExit): the generated test honestly failed,
		// the negative control held. The gate passes — no decision from this
		// gate, the caller proceeds to the acceptance checks. SPOOF LIMIT: the
		// marker below is the canary's termination message, and the AGENT's own
		// test code runs inside the canary container (the canary test is
		// generated against the agent's package) and could write
		// verifyCanarySkipMarker to its termination file to forge the skip. A
		// spoofed marker yields only a misleading CanarySkipped condition —
		// NO verdict change, because exit 0 already proceeds to the acceptance
		// checks (a subverted binary is caught by the exit-43 path, not by the
		// skip marker).
		// The gate has no Loop to write to, so the skip is only FLAGGED on
		// the decision (canarySkipped, F94 s5 — per call, not a package
		// global); applyVerifyOutcome records it once the decision is final.
		// Fall through to the checks, exactly as a healthy exit 0 does.
		return nil, strings.Contains(canary.message, verifyCanarySkipMarker)
	default:
		// OOMKilled (the kubelet killed the canary at its memory limit) or any
		// other unrecognized non-zero code: an INFRA failure (bounded retry),
		// never a subversion verdict and never a silent fall-through. The
		// script can exit with SIGKILL (137) without the OOMKilled reason
		// (the kubelet kills at the limit; the exit code alone does not say
		// why). A terminated canary with a code outside 0/43/44/45 means the
		// canary process died without reporting a defined outcome, and the
		// checks must NOT run on that evidence (the negative control failed
		// to run — proceeding would let a subverted binary pass silently,
		// exactly the wedge observed on kind: a 137 canary + check-0 waiting
		// requeued forever, the jobFailed flag ignored once a pod exists).
		// F58's rule for OOM-killed checks applies here: resource-limit
		// deaths are infra, not the agent's work.
		return &verifyDecision{outcome: verifyInfraFailed, requeue: false, container: verifyCanaryInit, exitCode: canary.code}, false
	}
}

// podEvicted reports whether the kubelet evicted the pod (status.reason =
// "Evicted"). Both an emptyDir sizeLimit breach (the scratch bound) and a
// node-pressure eviction set the same reason, and both are infra: the run is
// incomplete and the operator's answer for a scratch-bound one is the
// tmpSizeLimit spec field, not a blamed container. The pod's own
// status.message carries the kubelet's account (the evicted volume and its
// limit) when it matters, and no message parsing is needed for the decision
// (ADR-0013: the reason is the complete signal). The vendored API has no
// corev1.PodReasonEvicted constant, so the literal is used (the F58 eviction
// specs use the same).
func podEvicted(pod *corev1.Pod) bool {
	return pod != nil && pod.Status.Reason == "Evicted"
}

// checkGateDecision reads the check inits' gate decision from the pod's init
// statuses (check-0 .. check-<checkCount-1). A terminated check with a
// non-zero exit is an ITERATE with the check's own name and exit code. An
// OOM-killed check (the kubelet's OOMKilled reason, F58) is an INFRA failure
// (bounded retry, never an iterate — the exit code 137 is SIGKILL in both,
// so the reason is what separates a resource limit from a check that killed
// itself): it is decided BEFORE the code!=0 branch.
//
// Returns nil when no decision is reached: a check's status is absent from
// the pod (a malformed Job with fewer inits than expected — no evidence) or
// a check is still Running/Waiting (in progress — no decision, requeue:
// treating it as a failure is the S5a regression that iterated a passing
// run to Failed:MaxIterationsExceeded with the misleading text
// 'check-0 failed (exit 0)'). When all checks terminated with exit 0 the
// decision is verifySucceeded (the whole evidence ran clean).
func checkGateDecision(pod *corev1.Pod, checkCount int) *verifyDecision {
	for i := range checkCount {
		name := fmt.Sprintf("check-%d", i)
		check := readVerifyCheck(pod, name)
		if !check.found {
			// The check init is not in the pod status at all (the Job pod has
			// fewer inits than expected — a malformed Job). No evidence: the
			// caller takes no decision and requeues.
			return &verifyDecision{outcome: verifyNoDecision, requeue: true}
		}
		if !check.terminated {
			// Not terminated: the check is still running or waiting (kubelet
			// has not advanced it yet). That is PENDING, not a failure —
			// exactly like a non-terminated tamper: take no decision and
			// requeue.
			return &verifyDecision{outcome: verifyNoDecision, requeue: true}
		}
		code, oom := check.code, check.oom
		// ADR-0013 (T-20): the pod-level eviction is decided BEFORE the exit
		// code is interpreted — an evicted pod's run is INCOMPLETE, so a
		// terminated check is an infra failure however it exited: 137 (the
		// kubelet's kill), 1 (the script died mid-write), or even 0 (the check
		// finished, but the verdict is not — a later check never ran). It goes
		// to verifyInfraFailed (bounded infra retry, then
		// Failed:VerifyInfraFailed) with the check's own name and code so the
		// message can carry the pod's eviction message and the
		// spec.verify.tmpSizeLimit pointer — never as a blamed failing check.
		// A check still Running on an evicted pod is untouched (the
		// !check.terminated arm above): in-progress stays a no-decision
		// requeue (I49; F58's evicted-pod-while-Running spec).
		if podEvicted(pod) {
			return &verifyDecision{outcome: verifyInfraFailed, requeue: false, container: name, exitCode: code}
		}
		// F58: an OOM-killed check is the kubelet killing the container at
		// its memory limit, not the agent's work failing — the same
		// fail-closed-but-not-blamed rule F83c applies to the tamper init.
		// It goes to verifyInfraFailed (a bounded infra retry, then
		// Failed:VerifyInfraFailed) BEFORE the code!=0 branch, because the
		// OOM exit code is 137 and would otherwise be reported as 'check-k
		// failed (exit 137)' — burning an iteration and a stall entry for a
		// resource limit.
		if oom {
			return &verifyDecision{outcome: verifyInfraFailed, requeue: false, container: name, exitCode: code}
		}
		if code != 0 {
			return &verifyDecision{outcome: verifyIterate, requeue: false, container: name, exitCode: code}
		}
	}
	// Every check terminated with exit 0: the whole evidence ran clean.
	return &verifyDecision{outcome: verifySucceeded, requeue: false}
}

// The verifyOutcome action helpers below were extracted from
// applyVerifyOutcome (F60-lint: the F60 subverted / canary-unavailable
// cases put it over the gocyclo budget of 30). They are the switch cases
// verbatim — each mutates the Loop's status exactly as the case did and
// returns (changed, requeue).

// applyVerifySucceeded is the applyVerifyOutcome verifySucceeded case: the
// last verify passed, so the failure summary is cleared and the Loop either
// holds at Verifying until delivery settles (deliveryEnabled, P5f) or
// advances to Succeeded.
func (r *LoopReconciler) applyVerifySucceeded(loop *coxv1alpha1.Loop) (bool, bool) {
	// B4: clear the failure summary (the last verify passed — the failure
	// is resolved; the next planning prompt must not carry a stale summary).
	clearLastFailureSummary(loop)
	setLastCheckFailure(loop, "")
	// ADR-0011 (J1c3): when the advisory Judge is enabled, hold at Verifying
	// (reason Judging) until the Judge Job is terminal. The Judge is advisory
	// (D122): it never changes Succeeded, only records a verdict and — for a
	// false verdict — holds the delivered PR to a draft. The hold clears
	// status.judge (a fresh Judge run) and the existing delivery-hold path
	// takes over after the Judge settles (ensureJudgeAndSettle releases it).
	if judgeEnabled(loop) {
		loop.Status.Judge = nil
		loop.Status.JudgeSummary = judgeSummary(loop)
		setCondition(loop, string(coxv1alpha1.LoopPhaseVerifying), metav1.ConditionTrue,
			coxv1alpha1.ReasonVerifyingJudging,
			"verify passed; holding Succeeded until the Judge Job (ADR-0011) reports")
		return true, false
	}
	if deliveryEnabled(loop) {
		// P5f (I98, D69 option i): hold at Verifying (reason Delivering)
		// until the Delivered condition is terminal; Succeeded (phase and
		// desiredPhase) is set by settleDeliveryHold.
		setCondition(loop, string(coxv1alpha1.LoopPhaseVerifying), metav1.ConditionTrue,
			coxv1alpha1.ReasonVerifyingDelivering,
			"verify passed; holding Succeeded until delivery (Delivered condition) is terminal")
		return true, false
	}
	loop.Status.Phase = coxv1alpha1.LoopPhaseSucceeded
	loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseSucceeded
	// B5a: terminal transition — bump the completion counter and clear the
	// active gauge.
	bumpLoopCompletion("succeeded", "verify_passed")
	return true, false
}

// applyVerifyNotDescendant is the applyVerifyOutcome verifyNotDescendant
// case (F43): the pinned commit does not descend from baseCommit. Terminal
// and distinct from TamperedVerify / VerifyInfraFailed (no retry: a re-run
// would import the same pin).
func (r *LoopReconciler) applyVerifyNotDescendant(loop *coxv1alpha1.Loop) (bool, bool) {
	if loop.Status.Phase == coxv1alpha1.LoopPhaseVerifying {
		setCondition(loop, string(coxv1alpha1.LoopPhaseFailed), metav1.ConditionTrue,
			PinNotDescendantReason, "the pinned commit is not a descendant of baseCommit (the runner's headCommit claim was refused)")
		loop.Status.Phase = coxv1alpha1.LoopPhaseFailed
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseFailed
		bumpLoopCompletion("failed", "pin_not_descendant")
		if r.Recorder != nil {
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, PinNotDescendantReason,
				"the pinned commit %s is not a descendant of baseCommit %s; failing the Loop",
				loop.Status.CurrentVerify.VerifiedCommit, loop.Status.BaseCommit)
		}
		return true, false
	}
	return false, false
}

// applyVerifyTampered is the applyVerifyOutcome verifyTampered case: the
// tamper verdict (the tamper init terminated with a protected path changed
// between baseCommit and verifiedCommit). Terminal: fail the Loop with the
// distinct TamperedVerify reason.
func (r *LoopReconciler) applyVerifyTampered(loop *coxv1alpha1.Loop) (bool, bool) {
	if loop.Status.Phase == coxv1alpha1.LoopPhaseVerifying {
		setCondition(loop, string(coxv1alpha1.LoopPhaseFailed), metav1.ConditionTrue,
			TamperedVerifyReason, "a protected path changed between baseCommit and verifiedCommit")
		loop.Status.Phase = coxv1alpha1.LoopPhaseFailed
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseFailed
		// B5a: terminal transition — bump the completion counter and clear the
		// active gauge.
		bumpLoopCompletion("failed", "tampered")
		return true, false
	}
	return false, false
}

// applyVerifySubverted is the applyVerifyOutcome verifySubverted case (F60,
// D17.1): the canary detected in-process subversion — the test binary
// ignored the forced t.Fatal (exit 43, the round-8 os.Exit(0) probe).
// Terminal, like TamperedVerify: the agent's own code made the test binary
// dishonest, so no acceptance check is trustworthy. Fail the Loop with the
// distinct SubvertedVerify reason; no new verify Job is created (a re-run
// would import the same subverted commit).
func (r *LoopReconciler) applyVerifySubverted(loop *coxv1alpha1.Loop) (bool, bool) {
	if loop.Status.Phase == coxv1alpha1.LoopPhaseVerifying {
		setCondition(loop, string(coxv1alpha1.LoopPhaseFailed), metav1.ConditionTrue,
			SubvertedVerifyReason,
			"the verify canary detected in-process subversion: the test binary ignored the forced failure (round-8 probe)")
		loop.Status.Phase = coxv1alpha1.LoopPhaseFailed
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseFailed
		// B5a: terminal transition — bump the completion counter and clear the
		// active gauge.
		bumpLoopCompletion("failed", "subverted")
		if r.Recorder != nil {
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, SubvertedVerifyReason,
				"the verify canary detected in-process subversion (the test binary ignored the forced failure); failing the Loop")
		}
		return true, false
	}
	return false, false
}

// applyVerifyTestsRemoved is the applyVerifyOutcome verifyTestsRemoved case
// (F94a): the canary exited 46 — HEAD has no *_test.go and the base commit
// HAD tests, so the agent removed every test (go test would pass vacuously).
// Terminal, like TamperedVerify / SubvertedVerify: the agent's own commit
// made the evidence dishonest, so no acceptance check is trustworthy. Fail
// the Loop with the distinct TestsRemoved reason; no new verify Job is
// created (a re-run would import the same pin).
func (r *LoopReconciler) applyVerifyTestsRemoved(loop *coxv1alpha1.Loop) (bool, bool) {
	if loop.Status.Phase == coxv1alpha1.LoopPhaseVerifying {
		setCondition(loop, string(coxv1alpha1.LoopPhaseFailed), metav1.ConditionTrue,
			TestsRemovedReason,
			fmt.Sprintf("the verify canary found no *_test.go at HEAD but the base commit %s had tests: the agent removed every test", loop.Status.BaseCommit))
		loop.Status.Phase = coxv1alpha1.LoopPhaseFailed
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseFailed
		// B5a: terminal transition — bump the completion counter and clear the
		// active gauge.
		bumpLoopCompletion("failed", "tests_removed")
		if r.Recorder != nil {
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, TestsRemovedReason,
				"the verify canary found no *_test.go at HEAD but the base commit %s had tests; failing the Loop", loop.Status.BaseCommit)
		}
		return true, false
	}
	return false, false
}

// applyVerifyToolchainMismatch is the applyVerifyOutcome
// verifyToolchainMismatch case (T-32, ADR-0015): the canary exited 47 — a
// tested package's go.mod (or its `toolchain` directive) requires a Go
// NEWER than the verify image's own toolchain, by the canary's file-read
// check (a FILE read, the F60 doctrine — never a grep of go test's output).
// Terminal, like applyVerifySubverted (the F65 digest-pinned verify image is
// immutable and the go.mod is the agent's committed pin: both inputs are
// fixed across retries, so a retry is provably futile) and NON-SUBVERSION
// (a module that cannot load is not a module that hid its tests — the
// I49-class misread the ADR rules out). Fail the Loop with the distinct
// VerifyToolchainMismatch reason, naming BOTH versions (extracted from the
// canary's termination message, which the canary writes like the F94 skip
// marker / the tamper diffhash — D79(b); a static fallback when the message
// is unreadable — the verdict is never downgraded) and the fix (R26 I90:
// name the cause and the remedy).
func (r *LoopReconciler) applyVerifyToolchainMismatch(loop *coxv1alpha1.Loop, pod *corev1.Pod) (bool, bool) {
	if loop.Status.Phase == coxv1alpha1.LoopPhaseVerifying {
		versions := "the canary's termination message carried no versions (unreadable)"
		if pod != nil {
			if m := verifyToolchainMismatchRe.FindStringSubmatch(readVerifyCanary(pod).message); m != nil {
				versions = fmt.Sprintf("go >= %s required, verify toolchain is %s", m[1], m[2])
			}
		}
		setCondition(loop, string(coxv1alpha1.LoopPhaseFailed), metav1.ConditionTrue,
			VerifyToolchainMismatchReason,
			fmt.Sprintf("the verify canary found a Go toolchain mismatch (%s): the module's go.mod requires a newer Go than the digest-pinned verify toolchain — toolchain mismatch, not a subversion verdict. Fix: raise the pinned verify image to the required version, align the runner's toolchain, or lower the module's go directive", versions))
		loop.Status.Phase = coxv1alpha1.LoopPhaseFailed
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseFailed
		// B5a: terminal transition — bump the completion counter and clear the
		// active gauge.
		bumpLoopCompletion("failed", "toolchain_mismatch")
		if r.Recorder != nil {
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, VerifyToolchainMismatchReason,
				"the verify canary found a Go toolchain mismatch (%s), not subversion; failing the Loop", versions)
		}
		return true, false
	}
	return false, false
}

// verifyToolchainMismatchRe extracts the two versions from the canary's
// exit-47 termination line ("... requires go >= REQ, verify toolchain is
// LOCALGO — ..."): group 1 is the required version, group 2 the verify
// toolchain's version. The canary's echo lines are operator-generated (the
// agent's code cannot rewrite the canary script's output — its probes run
// INSIDE the go test -json capture, not the container's stream), so the
// message is trusted input; a mangled message degrades to the static
// fallback in applyVerifyToolchainMismatch (the verdict is the exit CODE).
var verifyToolchainMismatchRe = regexp.MustCompile(`requires go >= ([0-9]+(?:\.[0-9]+)*), verify toolchain is ([0-9]+(?:\.[0-9]+)*)`)

// applyVerifyIterate is the applyVerifyOutcome verifyIterate case: a failing
// acceptance check sends the Loop BACK (the stall gate is evaluated first,
// BEFORE the budget/maxIterations cap — stall wins: a capped loop that is
// ALSO stalled is Failed:Stalled, not Failed:MaxIterationsExceeded). When
// the cap is hit the Loop is Failed:MaxIterationsExceeded (terminal, the
// hot-loop guard) instead of iterating. The destination is onVerifyFail:
// Implement (the default) iterates back to Implementing; Plan re-plans back
// to Planning with the failure summary fed into the next planning prompt.
//
// The iteration is STILL incremented either way (the stall detector and
// maxIterations count iterations across re-plans — a re-plan is not a reset;
// the cap applies to both destinations). The pin is cleared either way (the
// next run produces a new headCommit and re-pins on the next advance). With
// approval.mode Manual the re-plan goes through AwaitingApproval again (the
// claim-driven advance: the runner's next Planning claim, once the user
// approves, advances to Implementing — the gate's hold re-enters on the new
// plan). The operator is the sole writer of status (ADR-0004).
func (r *LoopReconciler) applyVerifyIterate(ctx context.Context, loop *coxv1alpha1.Loop, pod *corev1.Pod, failedCheck string, checkExitCode int32) (bool, bool) {
	onVerifyFail := loop.Spec.Verify.OnVerifyFail
	if onVerifyFail == "" {
		onVerifyFail = coxv1alpha1.OnVerifyFailImplement // the CRD default
	}
	// T-119: record the failure for the next Implementing run. This is before
	// the stall gate because a stall Pause resumes at Implementing too. On the
	// Plan path it is cleared: the new plan already answers this failure, and
	// an older one must not reach the run after it.
	failure := ""
	if onVerifyFail == coxv1alpha1.OnVerifyFailImplement {
		failure = r.checkFailureText(loop, pod, failedCheck, checkExitCode)
	}
	setLastCheckFailure(loop, failure)
	// P2e stall gate (evaluated BEFORE the budget/maxIterations cap —
	// stall wins). Read the failing check's raw output (the readCheckOutput
	// seam / terminationMessage), normalise it, append the StallEntry
	// (dedup'd by jobName), and evaluate the stall decision. A fire applies
	// the stall action (Fail / Pause / Continue); a non-fire falls through
	// to the iterate below.
	if r.applyStallGate(ctx, loop, pod, failedCheck) {
		return true, false
	}
	// B4 (PLAN-BETA B4; PLAN.md Phase 6 remainder): onVerifyFail selects the
	// destination on a failed verify. Implement (the default) iterates back
	// to Implementing (the agent re-works the failing check, which it reads
	// from .coxswain/verify-feedback). Plan sends the Loop back to PLANNING with the failure
	// summary fed into the next planning prompt (reusing B3's plan-feedback
	// channel, .coxswain/plan-feedback, written by the phase-init from the
	// durable status field status.verify.lastFailureSummary).
	nextIter := max(loop.Status.Iteration+1, 2)
	cap := loop.Spec.Loop.MaxIterations
	if cap <= 0 {
		cap = defaultMaxIterations
	}
	if nextIter > cap {
		// The cap is hit: the last allowed iteration's check failed. Fail
		// the Loop (terminal) instead of iterating again — this is the
		// hot-loop guard (a failing check without a cap would create
		// verify-N jobs in a tight loop). The cap applies to BOTH the
		// iterate (Implementing) and the re-plan (Planning) paths: a
		// re-plan does not bypass it (the increment is the same either way,
		// so the cap is reached at the same iteration).
		setCondition(loop, string(coxv1alpha1.LoopPhaseFailed), metav1.ConditionTrue,
			MaxIterationsExceededReason,
			fmt.Sprintf("acceptance check %s failed (exit %d) on iteration %d; the maxIterations cap (%d) is reached",
				failedCheck, checkExitCode, loop.Status.Iteration, cap))
		loop.Status.Phase = coxv1alpha1.LoopPhaseFailed
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseFailed
		// B5a: terminal transition — bump the completion counter and clear the
		// active gauge.
		bumpLoopCompletion("failed", "max_iterations")
		return true, false
	}
	loop.Status.Iteration = nextIter
	// B5a: count the iteration increment (the iterate and re-plan paths both
	// increment status.iteration; this is the "iterations per Loop" metric
	// from PLAN-BETA B5).
	bumpIteration()
	from := loop.Status.Phase // Verifying — the ACTUAL previous phase (OS5)
	// Clear the current pin: the next run will produce a new headCommit and
	// re-pin on the next advance (the fresh Job is created for THAT pin only).
	// Applies to BOTH the iterate (Implementing) and the re-plan (Planning)
	// paths.
	loop.Status.CurrentVerify = nil
	// F83d (P3-5): the tamper record is per-pin, so it goes with the pin.
	// Without this the previous pin's verdict stays on display for the WHOLE
	// next Implementing run (the record is only re-stamped at the next
	// advance, and the record writer runs before this decision in the same
	// pass) — exactly the window P3-5 names, and the delivered-PR-body
	// renderer reads it with no pin guard.
	clearTamperRecord(loop.Status.Verify)
	// F52 B2 follow-up (pi3 early-343 P3-1): the settle record on the
	// Verifying condition (False, reason Delivered / DeliveryFailed /
	// VerifySettled) describes the iteration that settled. This attempt
	// FAILED and the Loop is iterating, so the record is stale — clear it
	// with the rest of the per-pin state (the line above) instead of
	// leaving "verify passed, delivered" on a Loop that is going back to
	// Implementing or Planning.
	clearCondition(loop, string(coxv1alpha1.LoopPhaseVerifying))
	// OS1: record the failing check into progress. The progress block is the operator's structured record; this is
	// the operator's own evidence (the verify Job pod's exit codes), not a
	// runner claim.
	if loop.Status.Progress == nil {
		loop.Status.Progress = &coxv1alpha1.ProgressStatus{}
	}
	loop.Status.Progress.LastResultStatus = fmt.Sprintf("check-failed: %s (exit %d)", failedCheck, checkExitCode)
	loop.Status.Progress.Iteration = loop.Status.Iteration
	switch onVerifyFail {
	case coxv1alpha1.OnVerifyFailPlan:
		// B4: re-plan — back to Planning with the failure summary fed into
		// the next planning prompt (the B3 plan-feedback channel). The
		// failure summary is made DURABLE on status.verify.lastFailureSummary
		// (the operator's record; the phase-init reads it to write .coxswain/
		// plan-feedback). The summary names the failing check, its exit code,
		// and (when readable) the check's raw output tail (reusing the
		// readCheckOutputSeam the stall gate already read — no second read).
		loop.Status.Phase = coxv1alpha1.LoopPhasePlanning
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhasePlanning
		// I42b: increment planAttempt so a stale Planning success claim
		// from a prior attempt is rejected by advancePhaseFromClaim (the
		// claim's planAttempt does not match the new status.planAttempt).
		loop.Status.PlanAttempt++
		// F38 (gates P1-1): the re-plan invalidates the prior approval, as
		// the rejection path does (loop_approval.go). Left in place, the
		// stale approved hash opens the Planning -> Implementing gate for a
		// plan the user never saw.
		if conditionTruePresent(loop, coxv1alpha1.PlanApprovedCondition) {
			clearCondition(loop, coxv1alpha1.PlanApprovedCondition)
		}
		if loop.Status.Verify == nil {
			loop.Status.Verify = &coxv1alpha1.VerifyStatus{}
		}
		loop.Status.Verify.LastFailureSummary = verifyFailureSummary(pod, failedCheck, checkExitCode)
		// OS5: the re-plan is a distinct Event with the correct from-phase
		// (Verifying -> Planning, never the stale phase a leftover claim
		// would imply). The failing check + exit code ride in the message.
		r.emitVerifyReplanEvent(loop, from, failedCheck, checkExitCode, nextIter)
		return true, false
	default: // OnVerifyFailImplement (the default)
		// Back to Implementing, iteration+1 — NOT a new verify Job (the Job
		// is created only for a fresh pin at the next advance). The failing
		// check reaches the next Implementing run through
		// status.verify.lastCheckFailure, recorded above.
		loop.Status.Phase = coxv1alpha1.LoopPhaseImplementing
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseImplementing
		// OS5: the iterate is a distinct Event with the correct from-phase
		// (Verifying -> Implementing, never the stale phase a leftover claim
		// would imply). The failing check + exit code ride in the message.
		r.emitVerifyIteratedEvent(loop, from, failedCheck, checkExitCode, nextIter)
		return true, false
	}
}

// The verifyOutcome evidence helpers below were extracted from verifyOutcome
// (F60-lint: the trusted-init walk and the recordCheckResults recording loop
// added branches on top of the F60 canary switch and the check scan, so the
// two functions sat over the gocyclo budget of 30). Each returns the decision
// for its own concern ONLY; verifyOutcome / applyVerifyOutcome call them in
// the same order as before and return what they return.

// trustedInitDecision walks the trusted inits (fence-wait, clone-base,
// import-agent) — the inits that run BEFORE the evidence inits — and returns
// their decision.
// A terminated non-zero trusted init is an infra failure naming the failed
// container (I65: the checks never ran, so the failure says nothing about
// the agent's work). The import-agent's verifyNotDescendantExit (F43) is
// terminal and distinct: the pinned commit is not a descendant of
// baseCommit, so the pin is the agent's claim and cannot be an honest one.
//
// Returns nil when no decision is reached: no trusted init is in the pod's
// init statuses at all (nothing to walk — the caller continues to the
// tamper gate) or a trusted init is still Running/Waiting (in progress — the
// I49 norm: no decision, requeue, even if the Job condition is already
// Failed: a backoff-retry is in flight for a Never-restart Job the pod is
// still settling; the next poll decides).
func trustedInitDecision(pod *corev1.Pod) *verifyDecision {
	for j := range pod.Status.InitContainerStatuses {
		ics := &pod.Status.InitContainerStatuses[j]
		// fence-wait (D38) runs first and is trusted too: a failed fence-wait
		// (its budget ran out) means nothing after it ran — an infra
		// failure naming fence-wait, never a verdict on the agent's work.
		if ics.Name != cni.FenceWaitContainerName && ics.Name != verifyCloneBaseInit && ics.Name != verifyImportAgentInit {
			continue
		}
		if ics.State.Terminated != nil && ics.Name == verifyImportAgentInit &&
			ics.State.Terminated.ExitCode == verifyNotDescendantExit {
			return &verifyDecision{outcome: verifyNotDescendant, requeue: false, container: ics.Name, exitCode: ics.State.Terminated.ExitCode}
		}
		if ics.State.Terminated != nil && ics.State.Terminated.ExitCode != 0 {
			return &verifyDecision{outcome: verifyInfraFailed, requeue: false, container: ics.Name, exitCode: ics.State.Terminated.ExitCode}
		}
		if ics.State.Terminated == nil {
			// Still Running or Waiting: the evidence inits cannot have started.
			// No decision, requeue — even if the Job condition is already
			// Failed (a backoff-retry is in flight for a Never-restart Job the
			// pod is still settling; the next poll decides).
			return &verifyDecision{outcome: verifyNoDecision, requeue: true}
		}
	}
	// No trusted-init decision (none present, or all terminated 0): the
	// caller continues to the tamper gate.
	return nil
}

// checkOutputsMaxBytes caps the check output one status records (T-73).
const checkOutputsMaxBytes = 16 * 1024

// recordCheckOutputs replaces status.verify.checkOutputs with what each check
// printed, read from its termination message (the operator's own record, no
// pod log). Outputs fill the total cap in check order, whole or not at all.
func (r *LoopReconciler) recordCheckOutputs(loop *coxv1alpha1.Loop, pod *corev1.Pod, checkCount int) {
	outputs := make([]coxv1alpha1.VerifyCheckOutput, 0, checkCount)
	total := 0
	for i := range checkCount {
		name := fmt.Sprintf("check-%d", i)
		output, ran := r.readCheckOutputSeam(pod, name)
		record := coxv1alpha1.VerifyCheckOutput{Check: name, State: coxv1alpha1.CheckOutputNotRecorded}
		if ran && total+len(output) <= checkOutputsMaxBytes {
			total += len(output)
			record.Output, record.State = output, coxv1alpha1.CheckOutputComplete
			if checkOutputTruncated(output) {
				record.State = coxv1alpha1.CheckOutputTruncated
			}
		}
		outputs = append(outputs, record)
	}
	loop.Status.Verify.CheckOutputs = outputs
}

// recordCheckResults records the check exit codes into
// status.verify.lastCheckResults (one per acceptance check, in order). It
// was extracted from applyVerifyOutcome (F60-lint: the nested found/notRun
// branches added complexity). A check that did not run (the pod status lacks
// it) or is still running (not terminated) is recorded as -1 as a sentinel
// (the API server rejects nil).
func recordCheckResults(pod *corev1.Pod, loop *coxv1alpha1.Loop, checkCount int) {
	if pod == nil {
		return
	}
	results := make([]*int32, checkCount)
	for i := range checkCount {
		name := fmt.Sprintf("check-%d", i)
		found := false
		for j := range pod.Status.InitContainerStatuses {
			if pod.Status.InitContainerStatuses[j].Name == name {
				if pod.Status.InitContainerStatuses[j].State.Terminated != nil {
					code := pod.Status.InitContainerStatuses[j].State.Terminated.ExitCode
					results[i] = &code
				} else {
					// The check is still running (not terminated): record -1
					// as a sentinel (the API server rejects nil).
					notRun := int32(-1)
					results[i] = &notRun
				}
				found = true
				break
			}
		}
		if !found {
			// The check did not run: record -1 as a sentinel.
			notRun := int32(-1)
			results[i] = &notRun
		}
	}
	loop.Status.Verify.LastCheckResults = results
}
