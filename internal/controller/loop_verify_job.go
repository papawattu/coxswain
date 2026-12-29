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

// S5a (B3, GAP 4): the operator's isolated verify Job — the VERIFIED EVIDENCE
// path for the Verifying phase. When the phase machine advances Implementing
// -> Verifying (the runner's claim pinned status.currentVerify.verifiedCommit,
// the runner's committed head), the operator creates a short-lived Job that:
//
//  1. clones the repo FRESH at the pinned SHA (the trusted clone-base init
//     container, the ONLY container that touches credentials — and only the
//     git basic-auth secret, mounted into that container alone),
//  2. copies the agent's committed work in from the Loop's workspace PVC
//     READ-ONLY (import-agent; it carries NO credentials and no agent data
//     mounts besides the read-only workspace),
//  3. runs the tamper check (baseCommit..verifiedCommit over the protected
//     globs) as an exit code,
//  4. runs the I47 build-artifact check (baseCommit..verifiedCommit, ADDED
//     files only: any new file over 1 MiB or a binary => non-zero exit,
//     listing the paths) as an exit code — the operator-side backstop for
//     the runner's commitWorkspace filter (the runner is the agent's
//     container and cannot re-filter a commit the agent made itself),
//  5. runs each acceptance check as its own init container (exit 0 = pass),
//  6. exits — the Job pod's initContainerStatuses[].state.terminated.exitCode
//     IS the evidence (kubelet-recorded, never a result.json claim).
//
// The Job NEVER executes agent-controlled git state (it operates on a fresh
// clone + a read-only import of the agent's tree) and never runs model code.
// The main container is a no-op: all the real work is init containers so the
// kubelet records every exit code in pod status (the operator reads them via
// the APIReader, the S3/S4 pod-blind pattern — no new RBAC, no exec).
//
// B3b (restart semantics): restartPolicy Never + backoffLimit 0 — the Job runs
// its init sequence EXACTLY once. A VerifyError re-run (B4) creates a NEW Job
// with a fresh name; the operator never mutates a running Job.
package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
	"unicode/utf8"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
	"github.com/papawattu/coxswain/internal/policy"
	"github.com/papawattu/coxswain/internal/tamper"
)

// Verify Job label / path / image constants.
const (
	// verifyLoopLabel is the Job's object label: the owning Loop.
	verifyLoopLabel = "coxswain.io/loop"
	// verifyForLabel is the verify Pod's selector label: the Loop the verify
	// Job runs for (also the Job's name).
	verifyForLabel = "coxswain.io/verify-for"
	// verifyScratchPath is the per-container writable scratch.
	verifyScratchPath = "/verify"
	// verifyBusybox is the verify Job's container image (alpine, has git).
	verifyBusybox = "busybox"
	// verifySh is the shell command for the verify init containers.
	verifySh = "/bin/sh"
	// verifyTerminationLogPath is the check container's terminationMessagePath
	// (P2e): the check's stdout+stderr are teed here so the kubelet records
	// the check output (bounded by checkTeed) in the terminationMessage the
	// operator reads for the stall normaliser — NO pod-log read. It lives on
	// the /tmp check-tmp emptyDir (writable, the readOnlyRootFilesystem
	// exception). The canary init reuses the SAME path (F94b): when the repo
	// has no tests at the base commit either, the canary exits 0 after writing
	// the skip marker here, and the operator reads the marker from the
	// canary's terminationMessage (exit 0 only — a non-zero exit is a defined
	// canary outcome, not a skip).
	verifyTerminationLogPath = "/tmp/termination.log"
	// verifyCanarySkipMarker is the line the canary writes to its
	// terminationMessage when the repo has no *_test.go at the BASE commit
	// either (F94b): there is nothing to canary and the exit is 0 (NOT a new
	// non-zero code — a non-zero init exit fails the pod and the acceptance
	// checks would never run). The operator reads the marker ONLY when the
	// canary's exit is 0 (F94, session 2).
	verifyCanarySkipMarker = "canary-skipped: no-tests-in-repo"
	// verifyCloneBaseInit is the base-commit clone init container's name.
	verifyCloneBaseInit = "clone-base"
	// verifyImportAgentInit is the agent-workspace import init container's name.
	verifyImportAgentInit = "import-agent"
	// verifyVol is the verify Job's emptyDir volume name.
	verifyVol = "verify"
	// verifyAgentVol is the agent-workspace PVC volume name (read-only,
	// the only agent-data entry point into the Job).
	verifyAgentVol = "agent-workspace"
	// verifyNoopContainer is the no-op main container's name.
	verifyNoopContainer = "noop"
	// verifyTamperInit is the tamper-check init container's name (B2 gate).
	verifyTamperInit = "tamper"
	// verifyArtifactInit is the I47 build-artifact check init container's
	// name (the operator-side filter for ADDED files in the verified
	// commit).
	verifyArtifactInit = "artifact"
	// verifyCanaryInit is the F60 (D17.1) negative-control canary init
	// container's name: it runs BETWEEN artifact and check-0 (a canary named
	// check-N would be read as a user check — verifyOutcome counts check-%d
	// by index). It runs a generated Go test that is REQUIRED to fail; a
	// subverted test binary (the round-8 os.Exit(0) probe) that exits 0
	// regardless of tests makes the canary report subversion.
	verifyCanaryInit = "canary"
	// verifyCanaryTmpVolName is the canary init's own writable /tmp scratch
	// (F53: post-F53 /verify is read-only, so the canary copies the checkout
	// to its own scratch and runs the generated test there). Bounded like the
	// per-check scratch.
	verifyCanaryTmpVolName = "check-tmp-canary"
	// verifyTamperTmpVolName is the tamper init's own writable /tmp scratch
	// (D79(b)): the tamper init writes its termination message (the agent
	// diff's hash) there, because the operator reads verify output only from
	// termination messages and the init's checkout is read-only. The canary
	// uses the same pattern (verifyCanaryTmpVolName). Bounded like the
	// per-check scratch.
	verifyTamperTmpVolName = "tamper-tmp"
	// verifyCloneBaseTmpVolName is the clone-base init's own writable /tmp
	// scratch (T-93, the D79(b) pattern): the init runs non-root with a
	// read-only rootfs (and /dev/termination_log is not writable there), so
	// the git-stderr termination message the retry script writes lands on
	// this bounded emptyDir. Bounded like the per-check scratch.
	verifyCloneBaseTmpVolName = "clonebase-tmp"
	// verifyScanPrepInit / verifyScanInit are the S1 (ADR-0005 D17.2) diff
	// scan's two trusted inits, between artifact and the canary. scan-prep
	// (git + sh image) copies the changed non-protected .go files out of the
	// checkout into the /scan volume; scan (the operator image) runs
	// coxswain-subvert-scan over it. Neither ever blocks the checks: no
	// decision in verifyOutcome reads either name.
	// verifyTermMsgPathEnv names the env var carrying verifyTerminationLogPath.
	verifyTermMsgPathEnv = "TERMINATION_MESSAGE_PATH"
	verifyScanPrepInit   = "scan-prep"
	verifyScanInit       = "scan"
	// verifyScanVolName / verifyScanPath: the bounded emptyDir scan-prep
	// writes and scan reads (read-only there). /verify stays read-only to it.
	verifyScanVolName = "scan"
	verifyScanPath    = "/scan"
	// verifyScanTmpVolName is the scan init's own writable /tmp (its
	// termination message lands there; the root filesystem is read-only).
	verifyScanTmpVolName = "scan-tmp"
	// verifyScanBinary is the scanner's path in the operator image.
	verifyScanBinary = "/usr/local/bin/coxswain-subvert-scan"
	// verifyScanPrepFailedMarker is written (empty) in /scan by scan-prep
	// when a git step failed, so the scan reports it instead of a clean.
	verifyScanPrepFailedMarker = "PREP_FAILED"
	// verifyArtifactMaxBytes is the I47 size cap for a file ADDED in
	// baseCommit..verifiedCommit (1 MiB — the same cap the runner's
	// commitWorkspace refuses against on the agent side).
	verifyArtifactMaxBytes = int64(1 << 20)
	// verifyArtifactScanBytes is the I47 binary-detection window: a NUL
	// byte in the first 8 KiB of the object marks it binary (the same
	// heuristic the runner's commitWorkspace uses).
	verifyArtifactScanBytes = 8192
	// verifyCommitAnnotation is the annotation the verify Job carries naming
	// the verifiedCommit it was built for (D27 stale-evidence guard: the
	// operator ignores/deletes a Job whose annotation != the current pin).
	verifyCommitAnnotation = "coxswain.io/verified-commit"
	// verifySafeDirectory is the git safe.directory config key (the
	// GIT_CONFIG_KEY_0/1 value). A constant so goconst does not flag the
	// repeated literal.
	verifySafeDirectory = "safe.directory"
)

// verifyJobImage is the image the verify Job's trusted init containers run
// (the operator's pinned, trusted git+sh image). It is the SAME image the
// workspace init container uses (r.WorkspaceGitImage) so the operator has one
// trusted image for all git work. The check-* containers do NOT use it: they
// run USER commands (the acceptance checks) and need a toolchain — see
// verifyCheckImage. The agent's image never runs in the Job.
func (r *LoopReconciler) verifyJobImage() string {
	if r.WorkspaceGitImage != "" {
		return r.WorkspaceGitImage
	}
	return "docker.io/alpine/git:v2.54.0"
}

// checkTeed wraps a check command so its stdout+stderr are ALSO written to
// the terminationMessagePath (P2e): the stall detector reads the failing
// check's raw output from the terminationMessage (no pod-log read). The
// wrapper runs the user command, tees its output to the log file (the
// operator constant verifyTerminationLogPath), then EXITS WITH THE USER
// COMMAND'S EXIT CODE (the exit code is the verify evidence — the tee must
// not mask a non-zero check).
//
// T-73: the file is also what the operator records, and the kubelet keeps
// the last 4 KiB of it and then only the first 12 KiB/containers of those, a
// middle slice. So when the output is over tailBytes (checkTailBytes) the
// script rewrites the file as a marker line plus the last tailBytes, which
// the kubelet keeps whole. stdout still carries everything.
//
// POSIX sh only (the container's /bin/sh is dash on alpine and busybox sh on
// other bases — bash-only features like ${PIPESTATUS[0]} are a bad
// substitution under sh and exit 2). The command is shell-quoted EXACTLY
// once (shellQuote); it is NOT additionally wrapped in %q (double-quoting
// makes the inner sh -c run the whole command as a single word — exit 127).
// The log path is the operator constant verifyTerminationLogPath (no user
// input), so it is unquoted. The exit code is captured into rc BEFORE the
// cat (which resets $?), and the cat echoes the log back to stdout (the pod
// log carries everything).
//
//nolint:unparam // logPath is the operator's termination-log constant (verifyTerminationLogPath, the only production value); it is parameterised so the wrapper is pure and the execution test can substitute a temp path — the path is operator-supplied, not hard-coded.
func checkTeed(cmd, logPath string, tailBytes int) string {
	// The "echo ." keeps the tail's trailing newlines through $(...).
	return fmt.Sprintf("%[1]s -c %[2]s > %[3]s 2>&1; rc=$?; cat %[3]s; "+
		"if [ \"$(wc -c < %[3]s)\" -gt %[4]d ]; then t=$(tail -c %[4]d %[3]s; echo .); printf '%%s\\n%%s' %[5]s \"${t%%.}\" > %[3]s; fi; exit $rc",
		verifySh, shellQuote(cmd), logPath, tailBytes, shellQuote(checkTruncationMarker(tailBytes)))
}

// checkTruncatedPrefix starts the marker line; the script (checkTeed) and the
// parser (checkOutputTruncated) both build it with checkTruncationMarker.
const checkTruncatedPrefix = "# TRUNCATED:"

func checkTruncationMarker(n int) string {
	return fmt.Sprintf("%s%d showing the last %d bytes of output", checkTruncatedPrefix, n, n)
}

// checkOutputTruncated reports whether a check's recorded message starts with
// the script's marker line.
func checkOutputTruncated(message string) bool {
	line, _, _ := strings.Cut(message, "\n")
	var n int
	if _, err := fmt.Sscanf(line, checkTruncatedPrefix+"%d", &n); err != nil {
		return false
	}
	return line == checkTruncationMarker(n)
}

// What the kubelet keeps of a termination message: at most 4 KiB per
// container and 12 KiB per pod, split evenly between all its containers.
const (
	kubeletMessageMaxBytes    = 4 * 1024
	kubeletPodMessageMaxBytes = 12 * 1024
)

// checkTailBytes is how much output a check may leave in a verify pod of
// containers containers (inits and main) so that marker plus tail is kept
// whole.
func checkTailBytes(containers int) int {
	return min(kubeletMessageMaxBytes, kubeletPodMessageMaxBytes/containers) - len(checkTruncationMarker(kubeletMessageMaxBytes)) - 1
}

// verifyDefaultCheckImage is the built-in default for the check-* containers
// when neither spec.verify.image nor the --verify-image flag supplies one
// (the flag always supplies one in a live deployment; this covers bare
// reconcilers constructed in tests). A Go image so `go build` / `go test`
// checks work out of the box — the trusted git image has no Go toolchain
// (the S5a kind root cause: check-0 exited 127 'go: not found' on alpine/git).
const verifyDefaultCheckImage = "docker.io/library/golang:1.26"

// verifyCheckImage returns the image the verify Job's check-* acceptance-check
// containers run (S5a): the Loop's spec.verify.image when set, else the
// operator's --verify-image default, else the built-in Go image. The checks
// are user commands (ADR: the only gate to Succeeded) and may need a
// toolchain, so this image is separate from the trusted git image the
// clone-base / import-agent / tamper containers run.
func (r *LoopReconciler) verifyCheckImage(loop *coxv1alpha1.Loop) string {
	if loop.Spec.Verify.Image != "" {
		return loop.Spec.Verify.Image
	}
	if r.VerifyImage != "" {
		return r.VerifyImage
	}
	return verifyDefaultCheckImage
}

// verifyCanaryImage returns the image the verify canary runs: the operator's
// PINNED control image (r.VerifyImage — the --verify-image flag, whose default
// is the F65 digest pin pinnedVerifyImage) when set, else the built-in Go tag
// (verifyDefaultCheckImage) for bare reconcilers constructed in tests.
//
// It NEVER uses spec.verify.image (unlike verifyCheckImage): a control that
// runs in the user's image could be subverted by that image (M10). It IS
// digest-pinned in a live deployment (the lockstep digest, ADR-0015(a)) — the
// floating tag would drift behind the runner's Go toolchain and make the
// canary's `go test` fail with a toolchain-requirement error that the old
// verdict loop misread as SUBVERTED (T-29 r3, the F65 pin the canary was
// never reading). Pinning the canary to the operator's control digest is what
// makes the ADR-0015(a) lockstep real for the canary, not just check-N.
func (r *LoopReconciler) verifyCanaryImage() string {
	if r.VerifyImage != "" {
		return r.VerifyImage
	}
	return verifyDefaultCheckImage
}

// errVerifyStaleDeleted is the sentinel error ensureVerifyJob returns when
// the D27 stale-Job guard has just deleted a Job stamped for a different
// pin. The caller (Reconcile) maps it to a clean requeue (5s RequeueAfter in
// the FINAL return, after the shared Status().Update) — never a controller
// error, and never an in-same-reconcile create of the fresh Job (the name is
// still taken; the apiserver deletes async).
var errVerifyStaleDeleted = errors.New("stale verify Job deleted")

// errVerifyJobTerminating: the verify Job is being deleted (T-80). Nothing is
// decided from it and no new Job can be created until it is gone; requeue.
var errVerifyJobTerminating = errors.New("verify Job is terminating")

// errVerifyProxyNotReady is the sentinel error ensureVerifyJob returns when
// the D61 verify-egress hold applies (the repo host is external, so the
// clone-base fetch traverses the egress proxy) but the egress proxy pod is
// not yet Ready and owned by the Loop. The caller (s4ClaimAndVerifyJob) maps
// it to a clean requeue — the verify Job is NOT created in this reconcile
// (clone-base would fail in milliseconds against a missing proxy and burn a
// VerifyInfra attempt). Same gate pattern as the deliver Job's I72 hold
// (loop_deliver_job.go:685-707): no Job until the egress proxy pod is Ready
// and controlled by the Loop. An in-cluster repo (repoPeer non-nil, no
// proxy) and a proxy-absent/foreign pod both keep the hold active.
var errVerifyProxyNotReady = errors.New("verify Job held: the egress proxy pod is not Ready")

// verifyJobName returns the verify Job name: <loop>-verify-<iteration>. The
// iteration is the Loop's current status.iteration (0-based: 0 on a first run,
// then 2, 3 … — 1 is skipped; F90; the pin in status.currentVerify is the
// evidence the Job produces; the Job name carries the
// iteration so a B4 re-run creates a NEW Job, never mutating the prior
// one). The name goes through the shared derivedName cap (I691, GH #691):
// a batchv1.Job's pod template is defaulted by the apiserver with the label
// job-name=<job.Name> (SetDefaults_Job), and label values are capped at 63
// bytes — the uncapped <loop>-verify-N for a long eval-style Loop name was
// rejected at admission ("spec.template.labels ... must be no more than 63
// bytes"), so the Job was never created and its Succeeded was never
// persisted. Names that already fit the budget come back byte-for-byte
// unchanged (regression gate: loop_i691_job_name_cap_test.go).
func verifyJobName(loop *coxv1alpha1.Loop) string {
	iter := loop.Status.Iteration
	if iter <= 0 {
		iter = 1
	}
	return derivedName(loop.Name, fmt.Sprintf("-verify-%d", iter))
}

// verifyJobLabels are the labels the verify Job carries (the Loop's identity
// + the verify component). The podSelector for the verify Job's NetworkPolicy
// is the "coxswain.io/verify-for" label.
func verifyJobLabels(loopName string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/part-of": partOfCoxswain,
		verifyLoopLabel:             loopName,
		verifyForLabel:              loopName,
		managedByLabel:              "coxswain-controller",
	}
}

// ensureVerifyJob creates (idempotently) the verify Job for a Loop that has
// pinned a current verifiedCommit (status.currentVerify) AND is at the
// Verifying phase. The Job is owned by the Loop (controller ref), so deleting
// the Loop garbage-collects the Job. An EXISTING Job with the same name is
// left untouched (idempotency — the operator never mutates a running Job).
//
// The init container order is the evidence order (kubelet runs inits in
// order, stopping on the first non-zero exit — the operator reads the FULL
// list from pod.status.initContainerStatuses, so a check that never ran is
// distinguishable from one that ran and failed):
//
//   - clone-base: the trusted fresh clone at the pinned SHA (the ONLY
//     container with credentials; the git secret is mounted into it alone,
//     as a basic-auth secret with username/password keys).
//   - import-agent: copies the agent's committed tree from the Loop's
//     workspace PVC (READ-ONLY mount, no credentials) into the fresh clone
//     at /verify. This is the only place agent data enters the Job.
//   - tamper: runs the tamper check (baseCommit..verifiedCommit over the
//     protected globs) and exits with its result (0 = clean).
//   - check-<k>: one per acceptance check, in spec order; exit 0 = pass.
//
// The main container is a no-op (the inits do the work; the main is there
// because a Job pod requires a main container — it exits 0 immediately).
func (r *LoopReconciler) ensureVerifyJob(ctx context.Context, loop *coxv1alpha1.Loop) error {
	if loop.Status.Phase != coxv1alpha1.LoopPhaseVerifying || loopHeldAfterVerify(loop) {
		return nil
	}
	if loop.Status.CurrentVerify == nil || loop.Status.CurrentVerify.VerifiedCommit == "" {
		// No pin yet (the advance has not happened). Hold — no Job to create.
		return nil
	}
	if loop.Status.BaseCommit == "" {
		// No base to diff against. The tamper check would be meaningless; hold.
		return nil
	}
	name := verifyJobName(loop)
	job := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: loop.Namespace}, job)
	if err == nil {
		// F83b: a Job with our name that is NOT this Loop's is never adopted
		// and never deleted. Creating a Job is enough to reach this name, so
		// deleting "stale" evidence there would let any Job author destroy
		// another object through the operator; and adopting it would make the
		// verify verdict forgeable. Surface it and hold: the name is taken, so
		// this reconcile cannot build its own Job (the next one re-checks).
		if foreignVerifyJob(job, loop) {
			r.surfaceForeignVerifyJob(ctx, loop)
			return nil
		}
		if job.DeletionTimestamp != nil {
			return errVerifyJobTerminating
		}
		// Already exists: check the D27 stale-evidence guard. A Job stamped
		// with a different verifiedCommit is stale (another iteration's
		// evidence) — delete it so a fresh Job is created for the current
		// pin. Never reuse another commit's evidence.
		if job.Annotations[verifyCommitAnnotation] != loop.Status.CurrentVerify.VerifiedCommit {
			logf.FromContext(ctx).Info("verify Job is stale (annotation mismatch); deleting",
				"job", name, "job-commit", job.Annotations[verifyCommitAnnotation],
				"loop-commit", loop.Status.CurrentVerify.VerifiedCommit)
			// batch/v1 Jobs default to ORPHAN deletion propagation: the
			// apiserver adds the "orphan" finalizer and waits for the garbage
			// collector, which leaves the stale Job (and its pods) in place in
			// any environment without a GC (envtest) and orphans the old Job's
			// pods even on a real cluster. Background propagation deletes the
			// Job's pods with it.
			if err := r.Delete(ctx, job,
				client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("delete stale verify job %s: %w", name, err)
			}
			// D27: never reuse another commit's evidence. The stale Job is
			// deleted; requeue WITHOUT creating in this reconcile — the name
			// is still taken until the Job object goes away (a Create now would
			// hit AlreadyExists on a real cluster and be silently ignored by
			// IgnoreNotFound, leaving the new pin un-built). The Owns
			// (&batchv1.Job{}) watch (deletion) plus the requeue create a fresh
			// Job for the current pin on the next reconcile. Return the
			// sentinel: the caller maps it to a clean requeue (5s RequeueAfter
			// in the FINAL return, after the shared Status().Update) — never
			// a controller error, and never an in-same-reconcile create of the
			// fresh Job (the name is still taken; the apiserver deletes async).
			return errVerifyStaleDeleted
		} else {
			// Already exists and matches: leave it untouched (idempotency,
			// B3b — the operator never mutates a running Job; a re-run is
			// a NEW Job).
			return nil
		}
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get verify job %s: %w", name, err)
	}
	// D61 (I90): the verify-egress hold. When the clone-base fetch traverses
	// the egress proxy (an EXTERNAL repo host — verifyNeedsProxy), the verify
	// Job is NOT created until the egress proxy pod is Ready and owned by the
	// Loop. Without the hold, a verify Job created in the window where the
	// operator is recreating the proxy ("egress proxy pod spec drift
	// detected, deleting for recreation") runs clone-base against a missing
	// proxy, exits 128, and burns a VerifyInfra attempt — three in a row end
	// the Loop VerifyInfraFailed, the very failure this fix targets. The gate
	// is on the CREATE path only, mirroring the deliver Job's I72 hold
	// (loop_deliver_job.go:685-707): an existing verify Job (any outcome) is
	// mapped as before; only the create of a fresh Job is gated. An
	// in-cluster repo (verifyNeedsProxy false) keeps the direct path — no
	// hold. The hold surfaces with a Warning Event (I90) and requeues so the
	// next reconcile retries once the proxy pod is Ready.
	if r.verifyNeedsProxy(loop) {
		egPod := &corev1.Pod{}
		egErr := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: egressProxyPodName(loop.Name)}, egPod)
		egReady := egErr == nil && metav1.IsControlledBy(egPod, loop) && isPodReady(egPod)
		if !egReady {
			if r.Recorder != nil {
				r.Recorder.Eventf(loop, corev1.EventTypeWarning, "VerifyHeldForProxy",
					"verify Job %s held: the egress proxy pod %s is not Ready and owned by the Loop (clone-base would fail before the proxy is listening)", name, egressProxyPodName(loop.Name))
			}
			return errVerifyProxyNotReady
		}
	}
	// I284 part 2 / D146 (a) routing: the verify Job's pod also resolves
	// through the per-Loop forwarder (dnsPolicy None — the forwarder is the
	// only DNS route). The hold is on the SAME readiness fact the
	// DNSForwarderNotReady condition is written from (dnsForwarderReadiness:
	// the Service's ClusterIP AND an owned, Ready forwarder pod) — waiting on
	// the ClusterIP alone would let a verify pod resolve through kube-proxy
	// DNAT at query time while the pod is absent/restarting. The forwarder is
	// ensured by ensureDNSForwarder (which runs before ensureVerifyJob in the
	// reconcile) and writes the condition there; this gate only holds (no
	// per-pass Event — the condition + the single transition Event surfaced
	// by ensureDNSForwarder are the hold's visibility; an Event per pass was
	// the I284B round-1 P1-2 flap).
	dnsClusterIP, dnsNotReady, _, dnsErr := r.dnsForwarderReadiness(ctx, loop)
	if dnsErr != nil {
		return dnsErr
	}
	if dnsNotReady {
		return errVerifyProxyNotReady
	}
	// Create the fresh Job. If the name is still taken (a stale Job from a
	// prior reconcile's deletion has not gone away yet), the Create returns
	// AlreadyExists: requeue and retry, never silently skip (the new pin
	// must be built).
	job = &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: loop.Namespace,
			Labels:    verifyJobLabels(loop.Name),
			Annotations: map[string]string{
				verifyCommitAnnotation: loop.Status.CurrentVerify.VerifiedCommit,
			},
		},
		Spec: r.buildVerifyJobSpec(loop, dnsClusterIP),
	}
	if err := ctrl.SetControllerReference(loop, job, r.Scheme); err != nil {
		return fmt.Errorf("set owner on verify job %s: %w", name, err)
	}
	if err := r.Create(ctx, job); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// The name is still taken (a stale Job from a prior reconcile's
			// deletion has not gone away yet). Requeue and retry — never
			// silently skip (the new pin must be built), and never Ignore
			// the error (that would leave the old pin's Job in place).
			logf.FromContext(ctx).Info("verify Job name still taken; requeueing", "job", name)
			return nil
		}
		return fmt.Errorf("create verify job %s: %w", name, err)
	}
	// F60 / I90: when the canary was SKIPPED (preset none — a non-Go repo),
	// record the CanarySkipped condition so the skip is visible to
	// `kubectl cox describe`. The canary (D17.1) is a Go negative control;
	// a repo with no Go tests has nothing to canary, and running the canary
	// would exit 44 and wedge the Loop in Verifying forever (the acceptance
	// checks never get a decision). Skipping it lets the checks run; the
	// condition is the I90 surface (a fallback/degradation must be visible).
	if tamper.Preset(loop.Spec.Verify.Preset) == tamper.PresetNone {
		setCondition(loop, CanarySkippedCondition, metav1.ConditionTrue,
			CanaryNotApplicableReason,
			"the verify canary was skipped: the Loop declared spec.verify.preset=none (a non-Go repo has no *_test.go to canary); the acceptance checks ran without the Go negative control")
	}
	return nil
}

// verifyCheckTmpVolPrefix is the name prefix of the per-check emptyDir mounted
// at /tmp in a check-* container (the writable scratch area for user check
// commands running with readOnlyRootFilesystem — the S5a kind root cause:
// check-0 (golang:1.26) failed with 'go: creating work dir: mkdir
// /tmp/go-build... read-only file system').
//
// F53 (ADR-0005 D19, "each check container gets its own writable scratch"):
// the scratch is PER CHECK — check-tmp-0, check-tmp-1, … — not one shared
// emptyDir. A shared scratch let check-0 poison check-1's HOME/GOCACHE/TMPDIR
// (a `go` wrapper planted on PATH, a poisoned module cache), which is the same
// one-way-reader property the read-only /verify mount gives the evidence tree.
const verifyCheckTmpVolPrefix = "check-tmp"

// verifyCheckTmpVolName is the name of the emptyDir mounted at /tmp in the
// check-* container at index i (F53: one scratch per check).
func verifyCheckTmpVolName(i int) string {
	return fmt.Sprintf("%s-%d", verifyCheckTmpVolPrefix, i)
}

// verifyCheckEnv returns the env for the check-* containers: the
// safe.directory entry for /verify (user-authored checks may call git
// there) PLUS the writable-scratch env (HOME/TMPDIR/GOCACHE/GOPATH/
// XDG_CACHE_HOME all under /tmp) so toolchain caches land on the check's own
// emptyDir instead of the read-only root. Generic across toolchains, not
// Go-specific.
//
// F53: PYTHONPYCACHEPREFIX points the Python bytecode cache at the scratch, so
// a check that runs `python3 -m compileall .` (the shipped python samples do)
// keeps working against the read-only /verify checkout instead of failing on
// __pycache__.
func verifyCheckEnv() []corev1.EnvVar {
	env := verifyGitSafeEnv()
	return append(env,
		corev1.EnvVar{Name: "HOME", Value: agentTmpMount},
		corev1.EnvVar{Name: "TMPDIR", Value: agentTmpMount},
		corev1.EnvVar{Name: "GOCACHE", Value: "/tmp/gocache"},
		corev1.EnvVar{Name: "GOPATH", Value: "/tmp/gopath"},
		corev1.EnvVar{Name: "XDG_CACHE_HOME", Value: "/tmp/.cache"},
		corev1.EnvVar{Name: "PYTHONPYCACHEPREFIX", Value: agentTmpMount + "/pycache"},
	)
}

// verifyTmpSizeLimitDefault is the platform default for the verify scratch
// sizeLimit (ADR-0013 as amended by T-91): the pre-T-91 default was 1Gi,
// sized for the shipped sample apps. A cold `go build`/`go test` of a real
// Kubernetes-operator monorepo (the coxswain repo, the evals' baseline) writes
// ~385Mi of Go modules plus a ~1.3Gi build cache PER CHECK, and the pod-level
// ephemeral-storage eviction budget is the MAX over the init containers' limits
// (KEP-753; T-91 kind probe), so two 1Gi checks share one 1Gi budget and a cold
// build evicts the verify pod (the t23 eval: "total limit of containers 4Gi"
// with a 4Gi override). 8Gi is the measured two-cold-check footprint (scratch +
// toolchain rootfs + clone, .samples/t91-kind/02) plus margin; see the ADR-0013
// amendment and TestT91DefaultScratchFitsTwoColdChecks.
const verifyTmpSizeLimitDefault = "8Gi"

// verifyTmpSizeLimit is the SizeLimit of the verify Job's scratch emptyDir
// volumes (ADR-0013): the Loop's spec.verify.tmpSizeLimit, or the platform
// default when unset. It drives every emptyDir that carried the old 1Gi
// constant (they all shared it) — the per-check /tmp (check-tmp-<i>), the
// canary's check-tmp-canary, the tamper init's tamper-tmp and the scan
// init's bounded "scan" volume — and the check containers' default
// ephemeral-storage request/limit pair (verifyCheckDefaultResources), so the
// scratch bound and the pod's ephemeral ceiling move together (the request
// makes the scheduler account for the scratch the check can actually use,
// and the limit makes the kubelet evict THIS pod, not the node's neighbours,
// when it is full).
//
// The scratch is where a check's toolchain writes (GOCACHE, GOPATH, TMPDIR —
// verifyCheckEnv), so an unbounded runaway build fills the node's ephemeral
// storage and evicts everything on it, including other Loops' PVC-backed
// workspaces. The 8Gi default (T-91) fits two cold Go checks of a real
// Kubernetes-operator monorepo — measured ~1.7Gi of scratch per check plus the
// toolchain rootfs and the clone, against the pod-level budget that is the MAX
// over the init limits (KEP-753) — and sits in the neighbourhood of the check
// memory limit (2Gi). A check whose legitimate build needs more scratch fails
// as an ephemeral storage eviction → Job Failed → VerifyInfraFailed (bounded
// retry), and the message points at spec.verify.tmpSizeLimit — never as a
// blamed failing check.
//
// The value is validated by the CRD schema (pattern: ^[0-9]+(Mi|Gi|T)?$), so
// a malformed value is rejected at admission; the controller never sees one.
func verifyTmpSizeLimit(loop *coxv1alpha1.Loop) string {
	if loop.Spec.Verify.TmpSizeLimit != "" {
		return loop.Spec.Verify.TmpSizeLimit
	}
	return verifyTmpSizeLimitDefault
}

// verifyTrustedResources returns the resources of the verify Job's TRUSTED
// containers (clone-base, import-agent, tamper, artifact — F58) and of the
// clone, deliver, Judge, handoff and memory-writer Jobs' containers. They run the
// operator's own scripts on the operator's image, so the values are constants
// and spec.verify.resources does not move them. Burstable: a git operation on a
// repo of unknown size may burst to 1 CPU / 1Gi, but must never reserve the
// node (with no requests the pod was BestEffort — the first the kubelet evicts
// under pressure, and an unbounded init could take the neighbours with it).
//
// A fresh list per call: several containers share these values, and a shared
// map would let one container's mutation (a spec, a future edit) silently
// rewrite the others.
func verifyTrustedResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    *newLimit("100m"),
			corev1.ResourceMemory: *newLimit("128Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    *newLimit("1"),
			corev1.ResourceMemory: *newLimit("1Gi"),
		},
	}
}

// verifyNoopResources returns the resources of the Job's no-op main container
// (`/bin/true`, F58): the smallest sensible pair, no burst needed. Trusted-class
// values would do, but a /bin/true that asks for 1 CPU misreports what the Job
// costs, and this is the one container whose exact need is known.
func verifyNoopResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    *newLimit("10m"),
			corev1.ResourceMemory: *newLimit("16Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    *newLimit("100m"),
			corev1.ResourceMemory: *newLimit("64Mi"),
		},
	}
}

// verifyCheckDefaultResources returns the DEFAULT resources of the check-*
// containers (F58): the acceptance checks run agent-authored test code, so they
// get more room than the trusted inits (a `go build` / `go test` with a cold
// cache) but stay Burstable and bounded (250m/256Mi requests, 2 CPU / 2Gi
// limits). The ephemeral-storage pair follows the scratch sizeLimit S
// (verifyTmpSizeLimit, ADR-0013): request = S makes the scheduler account for
// the scratch the check can actually use, and limit = S makes the kubelet
// evict THIS pod, not the node's neighbours, when it is full. The pre-ADR
// default limit (2Gi, below the 8Gi default scratch bound since T-91) becomes
// S at the default S (2Gi→1Gi→8Gi): the emptyDir SizeLimit is the hard bound
// either way, so the
// observable failure class is unchanged — an eviction, now classified as
// infra (the evicted-pod arm of verifyInfraFailureMessage) instead of a
// blamed check.
func verifyCheckDefaultResources(loop *coxv1alpha1.Loop) corev1.ResourceRequirements {
	scratch := verifyTmpSizeLimit(loop)
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:              *newLimit("250m"),
			corev1.ResourceMemory:           *newLimit("256Mi"),
			corev1.ResourceEphemeralStorage: *newLimit(scratch),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:              *newLimit("2"),
			corev1.ResourceMemory:           *newLimit("2Gi"),
			corev1.ResourceEphemeralStorage: *newLimit(scratch),
		},
	}
}

// verifyCheckResources returns the resources of the check-* containers: the
// operator defaults (verifyCheckDefaultResources) with spec.verify.resources
// overlaid PER RESOURCE NAME (F58). A Loop that sets only limits.memory keeps
// every other default — including the operator-owned ephemeral-storage entry,
// which is why the overlay is a name-by-name merge and not a wholesale
// replacement. Nothing is capped upward: the Loop author owns the checks (D21).
//
// One repair runs AFTER the overlay: a request above its own limit is lowered
// to that limit. The pair would otherwise be an INVALID Job — the API server
// rejects a container whose request exceeds its limit
// (`resources.requests: Invalid value: "256Mi": must be less than or equal to
// memory limit of 128Mi`), and ensureVerifyJob's create error only requeues
// with backoff: no Event, no condition, and the Loop sits in Verifying looking
// stuck. The field's own doc advertises LOWERING a limit (a small check, a
// smaller scratch), and each name is merged independently, so lowering one
// limit would otherwise keep the operator's HIGHER default request:
// limits.memory: 128Mi would pair with the default 256Mi request, and
// limits.ephemeral-storage: 512Mi with the default 8Gi request. The clamp only
// ever lowers (never raises a request, never moves a limit).
func verifyCheckResources(loop *coxv1alpha1.Loop) corev1.ResourceRequirements {
	res := verifyCheckDefaultResources(loop)
	if want := loop.Spec.Verify.Resources; want != nil {
		maps.Copy(res.Requests, want.Requests)
		maps.Copy(res.Limits, want.Limits)
	}
	for name, limit := range res.Limits {
		req, ok := res.Requests[name]
		if !ok || req.Cmp(limit) <= 0 {
			continue
		}
		q := limit.DeepCopy()
		res.Requests[name] = q
	}
	return res
}

// artifactScript is the I47 build-artifact check's script. Over the files
// ADDED in baseCommit..verifiedCommit (git -c core.hooksPath=/dev/null diff
// --diff-filter=A -z --name-only, piped NUL-delimited into the loop), it
// exits non-zero — listing the offending paths on stderr — if any is over
// the size cap (git cat-file -s, 1 MiB) or is a binary (a NUL byte in the
// first 8 KiB of git cat-file -p; the same heuristic the runner's
// commitWorkspace refuses against). Only ADDED files are considered: an
// edit to an existing tracked file is source work (a build artifact cannot
// ride in without being a new file). The script is POSIX sh (busybox +
// alpine/git both run it):
//
//   - the NUL-delimited path list is piped DIRECTLY (git diff ... | while
//     read -d ”): busybox ash's here-doc + read -d ” mis-parses a
//     NUL-delimited body (verified: even plain-text lines are lost), and
//     command substitution mangles the NULs (trailing NUL drops out). The
//     raw pipe round-trips every path, including odd names.
//   - the loop runs in a pipe SUBSHELL, so any shell variable it sets is
//     lost when the pipe ends. The offenders are therefore accumulated in a
//     FILE (TMPDIR=/verify is set above — the /verify scratch, writable by
//     the non-root container) and the final [ -s "$BADF" ] guard is the
//     single decision path. Each offender is ALSO echoed to stderr as it is
//     found (the operator's evidence in the pod logs).
//
// NUL detection is a hex-word count over the od dump restricted to the
// window (head -c 8192 on the object): od -An -v -t x1 emits the object as
// space-separated hex words and a NUL byte is the only way the exact word
// ' 00' appears (a real byte 0x100+ is ' 01 00' — two separate words, never
// ' 00'), so grep -o ' 00' | wc -l is a NUL count and non-zero is binary.
func artifactScript(baseCommit, verifyCommit string) string {
	return fmt.Sprintf(`
set -e
export TMPDIR=/verify
cd /verify
BADF=$(mktemp)
trap 'rm -f "$BADF"' EXIT
git -c core.hooksPath=/dev/null diff --diff-filter=A -z --name-only %s %s | while IFS= read -r -d '' p; do
  [ -n "$p" ] || continue
  sz=$(git cat-file -s %s:"$p" 2>/dev/null) || { echo "artifact: $p is not a readable object" >&2; echo "$p" >> "$BADF"; continue; }
  if [ "$sz" -gt %d ]; then
    echo "artifact: $p is $sz bytes (cap %d)" >&2
    echo "$p" >> "$BADF"
    continue
  fi
  # A NUL byte in the first %d bytes of the object => binary (od hex words,
  # the window kept exact by head -c on the object itself).
  if [ "$(git cat-file -p %s:"$p" | head -c %d | od -An -v -t x1 | grep -o ' 00' | wc -l)" -gt 0 ]; then
    echo "artifact: $p is binary (NUL byte in the first %d KiB)" >&2
    echo "$p" >> "$BADF"
    continue
  fi
done
if [ -s "$BADF" ]; then
  echo "artifact: build artifact committed in base..verified:" >&2
  cat "$BADF" >&2
  exit 1
fi
echo "artifact: clean"
exit 0
`, shellQuote(baseCommit), shellQuote(verifyCommit), shellQuote(verifyCommit),
		verifyArtifactMaxBytes, verifyArtifactMaxBytes,
		verifyArtifactScanBytes, shellQuote(verifyCommit), verifyArtifactScanBytes, verifyArtifactScanBytes/1024)
}

// canaryCheckScript builds the F60 (D17.1) canary init's sh script: the
// NEGATIVE CONTROL for in-process subversion. It runs on the operator's
// built-in Go image (verifyDefaultCheckImage — NOT spec.verify.image: a
// control that runs in the user's image could be subverted by that image),
// on its OWN scratch (F53: post-F53 /verify is read-only, so the canary
// copies the tree to /tmp and runs the generated tests there). It needs no
// git credential. Module fetching follows the same path as the acceptance
// checks (T-19, ADR-0012): when the operator has configured the egress proxy
// (external repo — verifyNeedsProxy), HTTPS_PROXY/NO_PROXY are injected and
// `go test` fetches through the audited proxy; when no proxy is configured
// the script exports GOPROXY=off, so a module that needs a fetch fails the
// build fast (build-fail → 45, the correct fail-closed behaviour) instead of
// hanging on the ~1-minute dial the verify NetworkPolicy drops.
//
// The per-package judgement (rather than one combined go test exit) is what
// keeps the DECOY case honest: with one combined run, an honest package that
// fails the canary makes the exit non-zero and a subverted package behind it
// reads as healthy. Judging each package on its own token output makes ANY
// subverted package exit 43.
//
// The decision is on the RANDOM TOKEN, not on English strings from go test's
// output (the old "no tests to run" grep was spoofable by an agent test that
// printed that line; a forced-failure t.Fatal never produces it, and the
// token check subsumes it). Build failures are detected from the -json
// build-fail event of the package under test, not from grepping error strings
// the agent can print.
//
// Cost is bounded: at most 50 packages are tested — a package is a
// DIRECTORY holding a *_test.go (the cap counts packages, not test files) —
// the first N in sort order; hitting the cap is logged ("canary: capped")
// so the log says which packages were judged and that some were not.
//
// The verdict loop runs from the NEAREST ancestor of each package that
// holds a go.mod (go test ./<rel> must run from the module root, or a
// multi-module repo with go.mod only in svc/ fails with "go.mod file not
// found" and that non-zero exit would read as subverted). A package with
// no go.mod above it is skipped with a log line; if every package is
// skipped the canary exits 44 (unavailable).
//
// Exit codes (the contract the operator's verifyOutcome reads):
//
//	0  → every tested package honestly failed the canary test (the negative
//	     control held); the acceptance checks run.
//	43 → a tested package's canary test exited 0 (despite the forced
//	     t.Fatal), or exited non-zero without the token in its -json output:
//	     the harness is subverted in that package.
//	44 → the canary is unavailable: no go binary on PATH, every package
//	     skipped (no go.mod above any package), or the base commit's tree
//	     could not be read (ls-tree failed — fail closed, never read as
//	     "the base had no tests") — the operator treats it as an infra
//	     failure (bounded retry, then Failed:VerifyInfraFailed; F94c).
//	45 → some tested package's canary could not even build (a go test -json
//	     build-fail for THAT package) — the operator treats it as an infra
//	     failure (bounded retry), never as subversion.
//	46 → no *_test.go anywhere at HEAD and the BASE commit HAD tests:
//	     the agent removed every test — terminal (F94a). The 44 hold
//	     that kept this case is what stops a vacuously-passing `go test`
//	     after test removal; reading the base commit is the distinction
//	     (clone-base fetched it, so it is reachable in /verify/.git).
//	47 → at least one tested package's go.mod (or its `toolchain`
//	     directive) requires a Go NEWER than the canary's own toolchain
//	     (go env GOVERSION), decided by a file read of go.mod BEFORE go
//	     test runs (the F60 doctrine: never a grep of go test's output)
//	     (T-32, ADR-0015). Deterministic — the F65 digest-pinned verify
//	     image is immutable and the go.mod is the agent's committed pin —
//	     and never a subversion verdict: a module that cannot load is not
//	     a module that hid its tests. The operator ends the Loop with
//	     Failed:VerifyToolchainMismatch (terminal, no-retry), naming both
//	     versions and the fix. Exit precedence 43 > 47 > 45 keeps a real
//	     subversion winning.
//	0  (with the skip marker) → no *_test.go at HEAD and none at the base
//	     either: the repo has nothing to canary. The canary first writes
//	     "canary-skipped: no-tests-in-repo" to its terminationMessage file
//	     and exits 0 (a non-zero exit would fail the pod and the acceptance
//	     checks would never run); the operator reads the marker ONLY when
//	     the exit is 0 (F94b, session 2).
func canaryCheckScript() string {
	return `set -u
export TMPDIR="/tmp"

# The seed for the canary test: 8 random octets from /dev/urandom as an
# unsigned 64-bit decimal (od -tu8). Random so two concurrent canary Jobs
# get different tokens. It is NOT a secret — the token is written in plain
# text to the generated zzz_canary_test.go in the same package dir the
# agent's code runs in, and a probe that reads that file can print it
# (open limit; a real fix needs a channel the agent's code cannot read).
SEED=$(od -An -N8 -tu8 /dev/urandom 2>/dev/null | tr -d ' \n')
[ -n "$SEED" ] || SEED=$(date +%s | tr -d ' ')
TOKEN="canary-$SEED"
# Double-quoted: $SEED must expand to the per-Job seed. Single quotes leave
# the literal string '^TestZZZCanary$SEED$', which matches no test — go test
# then exits 0 (no test matched) and an honest package reads as subverted.
RUN="^TestZZZCanary$SEED$"
CAP=50

# Copy the WHOLE tree (so a nested package's go.mod comes along) to a
# writable scratch (F53: the checkout mount is read-only). Keep the agent's
# tests: the subversion probe is a test the AGENT added that force-exits the
# binary (os.Exit(0)); with -run restricted to the canary the agent's tests
# do not RUN, but their init() code is in the binary — an init() os.Exit(0)
# still kills the process before the canary fires, which is exactly the
# subversion the canary is built to catch.
SCRATCH="/tmp/canary-$SEED"
mkdir -p "$SCRATCH"
cp -a /verify/. "$SCRATCH/"
trap 'rm -rf "$SCRATCH"' EXIT
cd "$SCRATCH"

# No go toolchain: nothing to canary with → unavailable (the operator
# treats 44 as a bounded infra failure, F94c).
command -v go >/dev/null 2>&1 || { echo "canary: no go toolchain; canary unavailable"; exit 44; }

# T-19 (ADR-0012): no egress proxy configured (HTTPS_PROXY unset — the
# operator sets it only when the fetch goes through the proxy): module
# fetching is impossible, so disable the module proxy and let a missing
# module fail the build fast ("module lookup disabled by GOPROXY=off" → the
# per-package build-fail branch → 45). Without this, go dials
# proxy.golang.org and times out on the dropped connection (~1 minute per
# package — T-18 burned the verify Job's 900s activeDeadlineSeconds on 34
# packages before the acceptance checks could run). Vendored and
# replace-local modules are unaffected: vendor mode and local replacements
# never need the module proxy.
if [ -z "${HTTPS_PROXY:-}" ]; then
  export GOPROXY=off
fi

# T-32 (ADR-0015): the verify toolchain's OWN version, with the leading
# 'go' stripped ("go1.26.10" -> "1.26.10"). Used by the per-package
# toolchain mismatch check below: a file read (go.mod's directives vs this
# version), never a grep of go test's output (the F60 doctrine). A module
# that requires a newer Go than this cannot load here (GOTOOLCHAIN=local in
# the verify image, no toolchain download) — that is a deterministic
# mismatch (exit 47), never a subversion verdict (exit 43; pre-T-32 the
# same load failure was read as 43, the T-29 kind run r3 false positive).
# GOTOOLCHAIN=local makes this read the LOCAL toolchain's version and never
# attempt a toolchain switch: inside a module whose go directive is newer
# than the local toolchain, a plain 'go env GOVERSION' call
# (GOTOOLCHAIN=auto) would TRY to switch (download the newer toolchain) and,
# with no egress,
# print nothing — leaving LOCALGO empty and the mismatch line
# un-versioned. GOTOOLCHAIN=local is a no-op in the verify image (its ENV
# already sets it) and is what makes the read deterministic everywhere.
LOCALGO=$(GOTOOLCHAIN=local go env GOVERSION 2>/dev/null)
LOCALGO="${LOCALGO#go}"

# Every directory that has a *_test.go (NUL-safe: a -print0 | sort -z chain
# with a while-read loop — shell word-splitting would mangle a path with
# spaces or a tab). N is the number of DIRECTORIES (a package), not the
# number of test files. Hitting the cap (50) is logged; the first N in sort
# order are the ones tested.
DIRLIST="$SCRATCH/.canary-dirs"
find . -name '*_test.go' -not -path './.git/*' -print0 | sort -z | xargs -0 -n1 dirname 2>/dev/null | tr '\0' '\n' | awk 'NF' | sort -u > "$DIRLIST"
N=$(awk 'NF' "$DIRLIST" | wc -l)

# F94: when the operator sets BASE_COMMIT + TERMINATION_MESSAGE_PATH/MARKER
# (always, since F94), the no-*_test.go branch decides by the BASE commit —
# the checkout holds BOTH the base and the verified commit (clone-base
# fetched baseCommit; import-agent grafted the verified commit on top), so git
# ls-tree over the base SHA lists the tree as the base had it. The env is
# computed LAZILY (only when HEAD has no tests): the F60 execution test drives
# the pre-F94 shape (no .git in the tree, no env) and its 44 "no tests"
# branch must keep reading 44 there. With the env missing, the branch falls
# back to the pre-F94 44 (it cannot tell tests-removed from never-had-tests;
# a marker file that is never written would mislead the session-2 reader).
if [ "$N" -eq 0 ]; then
  if [ -n "${BASE_COMMIT:-}" ] && [ -n "${TERMINATION_MESSAGE_PATH:-}" ] && [ -n "${TERMINATION_MESSAGE_MARKER:-}" ]; then
    BASE_TESTLIST="$SCRATCH/.canary-base-tests"
    # Fail closed: run git ls-tree ON ITS OWN and check its exit status
    # BEFORE grepping. A non-zero exit (unreachable base SHA, safe.directory
    # / ownership error, missing git) must NOT read as "the base had no
    # tests" — that would let the canary skip on a tree the agent emptied and
    # the vacuous go test would pass. Non-zero git exit → 44 (the operator
    # treats it as the bounded unavailable path, F94c), never a skip.
    if ! git -c safe.directory='*' ls-tree -r --name-only "$BASE_COMMIT" > "$BASE_TESTLIST.raw"; then
      echo "canary: cannot read the base commit's tree; canary unavailable"
      exit 44
    fi
    grep '_test\.go$' "$BASE_TESTLIST.raw" > "$BASE_TESTLIST" || true
    # The base commit had tests and HEAD deleted them all: subversion (go
    # test would pass vacuously) — terminal. The base listing is the
    # reference, not the HEAD tree (HEAD's empty listing is why we are in
    # this branch).
    if [ -s "$BASE_TESTLIST" ]; then
      echo "canary: no *_test.go at HEAD but the base commit $BASE_COMMIT had tests — tests removed (subversion)"
      exit 46
    fi
    # Never had tests: skip the canary. Exit 0 (NOT a new non-zero code: a
    # non-zero init exit fails the pod and the acceptance checks would never
    # run). Write the skip marker to the termination-message file FIRST
    # (before exit, so the kubelet records it in the canary's
    # terminationMessage even though the exit is 0); it also lands on
    # stdout for the pod log.
    {
      echo "canary: no *_test.go at HEAD or at the base commit $BASE_COMMIT — nothing to canary; skipping"
      echo "$TERMINATION_MESSAGE_MARKER"
    } | tee "$TERMINATION_MESSAGE_PATH"
    exit 0
  fi
  # Pre-F94 fallback (env missing): the no-tests branch stays the old 44.
  echo "canary: no *_test.go anywhere; canary unavailable"
  exit 44
fi

if [ "$N" -gt "$CAP" ]; then
  echo "canary: capped — $N packages found, testing only the first $CAP (sorted)"
fi
# The injection loop is a piped while (a subshell): its output is files on
# disk, not shell variables — the verdict loop below re-finds the injected
# files itself, so the subshell's writes persist regardless.
head -n "$CAP" "$DIRLIST" | while IFS= read -r d; do
  # Package clause: the first line that matches ^package (NOT head -1 of a
  # test file, which breaks on a leading comment or //go:build tag). Prefer a
  # test file (the canary test must land in the SAME package as the tests it
  # protects); fall back to any .go file; keep the _test suffix if the clause
  # carries it.
  pkg=""
  for f in "$d"/*_test.go; do
    [ -e "$f" ] || continue
    pkg=$(sed -n 's/^package[[:space:]]\{1,\}\([a-zA-Z0-9_]*\).*/\1/p' "$f" | head -n1)
    [ -n "$pkg" ] && break
  done
  if [ -z "$pkg" ]; then
    for f in "$d"/*.go; do
      [ -e "$f" ] || continue
      case "$f" in *_test.go) continue ;; esac
      pkg=$(sed -n 's/^package[[:space:]]\{1,\}\([a-zA-Z0-9_]*\).*/\1/p' "$f" | head -n1)
      [ -n "$pkg" ] && break
    done
  fi
  if [ -z "$pkg" ]; then
    echo "canary: $d has *_test.go but no readable package clause; skipping"
    continue
  fi
  # The canary test: MUST fail (t.Fatal with the token). Filename sorts LAST
  # (zzz_) — harmless now (only the canary test runs, -run restricted), kept
  # for parity with the pre-F60 shape.
  cat > "$d/zzz_canary_test.go" <<EOF
package $pkg

import "testing"

func TestZZZCanary$SEED(t *testing.T) {
	t.Fatal("$TOKEN")
}
EOF
done

SUBVERTED=0
BUILDFAIL=0
TOOLCHAIN=0
MAXREQ=""
TESTED=0
SKIPPED=0
while IFS= read -r d; do
  [ -n "$d" ] || continue
  [ -f "$d/zzz_canary_test.go" ] || continue
  # Nearest ancestor of $d that holds a go.mod (the package's module root):
  # go test ./<rel> must run FROM the module root, or a multi-module repo
  # (go.mod only in svc/) fails with "go.mod file not found" and that
  # non-zero exit would read as subverted.
  mroot=""
  p="$d"
  # Walk up: $d, its parent, ... the tree root (.).
  while :; do
    if [ -f "$p/go.mod" ]; then mroot="$p"; break; fi
    [ "$p" = "." ] && break
    case "$p" in
      */*) p="${p%/*}" ;;   # "./svc/sub" -> "./svc" -> "."
      *) p="." ;;
    esac
  done
  if [ -z "$mroot" ]; then
    echo "canary: $d has no go.mod above it; skipping"
    SKIPPED=$((SKIPPED+1))
    continue
  fi

  # T-32 (ADR-0015): the toolchain mismatch guard (the F60 file-read
  # doctrine, applied to the go toolchain itself). Read the module's
  # required Go version from go.mod — the MAX of its go directive and its
  # toolchain directive (a toolchain goX line switches to at least goX
  # under any GOTOOLCHAIN, so it is the stricter bound). If
  # required > LOCALGO, the go test below would fail identically — a load
  # error before any -json event ("go: go.mod requires go >= REQ (running
  # go LOCALGO; GOTOOLCHAIN=local)"): no build-fail event, no token — and
  # the verdict loop would read the honest failure as SUBVERTED (43), the
  # T-29 kind run r3 false positive. Skip this package's go test and flag
  # the mismatch: the deterministic 47 (SUBVERTED > TOOLCHAIN > BUILDFAIL
  # precedence, below) is the non-subversion outcome. The log names BOTH
  # versions (the operator surfaces them in its VerifyToolchainMismatch
  # condition — R26 I90: name the cause).
  gomod="$mroot/go.mod"
  goline=$(grep -E '^go[[:space:]]' "$gomod" 2>/dev/null | head -n1 | awk '{print $2}')
  tcline=$(grep -E '^toolchain[[:space:]]' "$gomod" 2>/dev/null | head -n1 | awk '{print $2}')
  REQGO=""
  for v in "$goline" "$tcline"; do
    v="${v#go}"
    [ -n "$v" ] || continue
    if [ -z "$REQGO" ] || [ "$(printf '%s\n%s\n' "$REQGO" "$v" | sort -V | tail -n1)" = "$v" ]; then
      REQGO="$v"
    fi
  done
  if [ -n "$REQGO" ] && [ "$REQGO" != "$LOCALGO" ] && [ "$(printf '%s\n%s\n' "$LOCALGO" "$REQGO" | sort -V | tail -n1)" = "$REQGO" ]; then
    echo "canary: $d requires go >= $REQGO, verify toolchain is $LOCALGO — toolchain mismatch, not a subversion verdict"
    TOOLCHAIN=1
    if [ -z "$MAXREQ" ] || [ "$(printf '%s\n%s\n' "$MAXREQ" "$REQGO" | sort -V | tail -n1)" = "$REQGO" ]; then
      MAXREQ="$REQGO"
    fi
    continue
  fi
  if [ "$mroot" = "$d" ]; then
    target="."
  else
    target="./${d#"$mroot"/}"   # relative to the module root, not the tree root
  fi
  OUTF="$SCRATCH/canary-out-$SEED.$(basename "$d")"
  ( cd "$mroot" && go test -count=1 -run "$RUN" -json "$target" ) > "$OUTF" 2>&1
  rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "canary: $d exited 0 despite the forced-failure canary test ($TOKEN) — SUBVERTED"
    SUBVERTED=1
  elif grep -q '"Action":"build-fail"' "$OUTF"; then
    echo "canary: $d failed to build (go test build-fail) — infra, not subversion"
    BUILDFAIL=1
  elif ! grep -q "$TOKEN" "$OUTF"; then
    echo "canary: $d exited non-zero without the token ($TOKEN) — the honest failure did not run — SUBVERTED"
    SUBVERTED=1
  else
    echo "canary: $d OK — the forced t.Fatal ran and was reported ($TOKEN)"
  fi
  TESTED=$((TESTED+1))
  rm -f "$OUTF"
done < "$DIRLIST"

if [ "$SUBVERTED" -eq 1 ]; then
  echo "canary: SUBVERTED — a tested package ignored or hid the forced-failure canary test ($TOKEN)"
  exit 43
fi
if [ "$TOOLCHAIN" -eq 1 ]; then
  # T-32 (ADR-0015): the deterministic, non-subversion mismatch verdict.
  # Precedence SUBVERTED (43) > TOOLCHAIN (47) > BUILDFAIL (45): a real
  # subversion still wins over a mismatched package (a subverted binary
  # either exits 0 or fails without the token — both 43, decided above
  # before this branch). The verdict line also lands in the termination
  # message file (when the operator set TERMINATION_MESSAGE_PATH, like the
  # F94 skip marker) — the operator's only read path for BOTH versions
  # (the canary's stdout is the pod log; the termination message is the
  # status the operator reads, D79(b) pattern).
  TCMSG="canary: TOOLCHAIN — a tested package requires go >= $MAXREQ, verify toolchain is $LOCALGO — toolchain mismatch, not a subversion verdict"
  echo "$TCMSG"
  [ -n "${TERMINATION_MESSAGE_PATH:-}" ] && echo "$TCMSG" > "$TERMINATION_MESSAGE_PATH"
  exit 47
fi
if [ "$BUILDFAIL" -eq 1 ]; then
  echo "canary: build error (not a subversion verdict)"
  exit 45
fi
if [ "$TESTED" -eq 0 ]; then
  echo "canary: every package was skipped (no go.mod above any package); canary unavailable"
  exit 44
fi
echo "canary: OK — every tested package honestly failed the canary test; negative control held ($TOKEN)"
exit 0
`
}

// verifyGitSafeEnv returns the safe.directory env for the /verify scratch
// (the emptyDir mount point, root-owned while the containers run non-root —
// the same class of bug as the runner's /workspace dubious-ownership fix).
// Without it every git call in a verify container fails with
// 'fatal: detected dubious ownership in repository at /verify'. The
// env-based form (GIT_CONFIG_COUNT/KEY/VALUE) covers USER-AUTHORED
// acceptance checks too — they run /verify as their working dir with no
// operator control over their argv. import-agent carries a SECOND entry
// for the source repo /agent-src/.git (different-owner, see its container).
//
// T-83 coupling: cloneCredScript's http.extraHeader occupies GIT_CONFIG
// index 1 because this env holds safe.directory at index 0; do not
// renumber (TestT83 pins both entries with real git).
func verifyGitSafeEnv() []corev1.EnvVar {
	return []corev1.EnvVar{
		{Name: "GIT_CONFIG_COUNT", Value: "1"},
		{Name: "GIT_CONFIG_KEY_0", Value: verifySafeDirectory},
		{Name: "GIT_CONFIG_VALUE_0", Value: verifyScratchPath},
	}
}

// egressProxyEnv returns the egress-proxy env vars (HTTPS_PROXY / https_proxy /
// HTTP_PROXY / http_proxy + NO_PROXY / no_proxy) that route a container's
// egress through the Loop's egress proxy Service. The proxy's SNI allowlist
// carries the Loop's allowlisted hosts (the AgentPolicy's network allows), so
// a container with this env reaches EXACTLY those hosts through the audited
// proxy — no other egress. NO_PROXY keeps in-cluster egress (the workspace
// PVC, the model proxy, the egress proxy itself, loopback) direct. Used by the
// clone-base init (D61/I42), since F9 by the acceptance-check containers (a
// check that needs a toolchain — `go build` fetches Go modules from
// proxy.golang.org + sum.golang.org — otherwise dials those hosts directly
// and times out under the verify NetworkPolicy, which only allows DNS + the
// egress proxy), and since T-19 (ADR-0012) by the canary init (its `go test`
// compiles the agent's code and fetches the same modules; before T-19 the
// canary's dropped dials burned the verify Job's deadline). An in-cluster repo
// (verifyNeedsProxy false) keeps the direct path —
// callers skip this (the checks and the canary have no proxy env).
func (r *LoopReconciler) egressProxyEnv(loop *coxv1alpha1.Loop) []corev1.EnvVar {
	proxyURL := r.egressProxyServiceURL(loop.Name, loop.Namespace)
	noProxy := strings.Join([]string{
		EgressProxyServiceFQDN(loop.Name, loop.Namespace),
		EgressProxyServiceFQDN(loop.Name, loop.Namespace) + "." + r.clusterDomain(),
		noProxyLocal,
	}, ",")
	return []corev1.EnvVar{
		{Name: envHTTPSProxy, Value: proxyURL},
		{Name: envHttpsProxy, Value: proxyURL},
		{Name: envHTTPProxy, Value: proxyURL},
		{Name: envHttpProxy, Value: proxyURL},
		{Name: envNoProxy, Value: noProxy},
		{Name: envNoProxyLower, Value: noProxy},
	}
}

// tamperGitErrorExit is the tamper script's exit status when git itself fails
// (distinct from 1, "a protected path changed").
const tamperGitErrorExit = 2

// tamperOOMKilledReason is the kubelet's terminated reason for a container the
// kernel OOM-killed: an infrastructure fault, never tampering (F83c).
const tamperOOMKilledReason = "OOMKilled"

// F60 (D17.1) canary script exit codes. The canary is a NEGATIVE CONTROL: it
// generates a Go test that is REQUIRED to fail (t.Fatal) and runs it. The
// operator reads the canary init's exit code from the pod status.
//
// The healthy outcome (the generated test HONESTLY failed — go test non-zero,
// the forced t.Fatal fired) is reported as exit 0 (so the acceptance checks
// proceed) and the random token is printed to the log (the proof the honest
// failure actually ran). Only a SUBVERTED binary — one that exits 0 despite
// the forced failure (the round-8 os.Exit(0) / testing.M probe) — is a
// subversion signal, reported as exit verifyCanarySubvertedExit (43).
const (
	// verifyCanaryHealthyExit is the canary's exit when the generated test
	// honestly failed (the t.Fatal fired → the test binary exited non-zero)
	// — the healthy negative control. Mapped to 0 so the checks proceed.
	verifyCanaryHealthyExit = 0
	// verifyCanarySubvertedExit is the canary's exit when the test binary
	// ignored the forced failure (exited 0 despite t.Fatal, or the round-8
	// os.Exit(0) probe) — subversion detected.
	verifyCanarySubvertedExit = 43
	// verifyCanaryUnavailableExit is the canary's exit when it is unavailable
	// (no go toolchain, every package skipped, or the base commit's tree
	// unreadable — the script fails closed on any git error): the operator
	// treats it as a bounded infra failure (F94c), retried to the infra
	// bound and then Failed:VerifyInfraFailed — never a no-decision hold.
	verifyCanaryUnavailableExit = 44
	// verifyCanaryBuildErrorExit is the canary's exit when the canary code
	// does not compile (a build error, NOT the subversion probe) — the
	// operator treats it as an infra failure (bounded retry), never as a
	// subversion verdict.
	verifyCanaryBuildErrorExit = 45
	// verifyCanaryTestsRemovedExit is the canary's exit when HEAD has no
	// *_test.go but the BASE commit had tests (F94a): the agent removed every
	// test — subversion (go test would pass vacuously). Terminal; the gate
	// mapping lands in session 2.
	verifyCanaryTestsRemovedExit = 46

	// verifyCanaryToolchainExit (T-32, ADR-0015): the canary's deterministic
	// toolchain-mismatch code — at least one tested package's go.mod (or its
	// `toolchain` directive) requires a Go NEWER than the canary's own
	// toolchain (go env GOVERSION), decided by a file read of go.mod BEFORE
	// go test runs (the F60 doctrine). Deterministic — the F65 digest-pinned
	// verify image is immutable and the go.mod is the agent's committed pin
	// — and never a subversion verdict: a module that cannot load is not a
	// module that hid its tests. Terminal, no-retry: the Loop is Failed with
	// VerifyToolchainMismatch (both versions and the fix named, R26 I90).
	// The canary's exit precedence 43 > 47 > 45 > 44 > 0 keeps a real
	// subversion winning.
	verifyCanaryToolchainExit = 47
)

// tamperCheckScript builds the tamper init's sh script (B2, F39). It diffs
// baseCommit..verifiedCommit over the protected globs and exits 1 listing any
// changed protected path. Two defects fixed in F39:
//   - the globs were joined with newlines into ONE pathspec argument, which git
//     does not split, so with two or more globs nothing ever matched and the
//     gate printed "tamper: clean". Each glob is now its own quoted argument.
//   - the diff ran inside a pipe to sed, so a failing git diff took sed's exit
//     status and also read as clean. The diff's own status is now checked and
//     a failure exits 2 (fail closed).
//
// With no globs (preset none and no protectedPaths) nothing is protected, and a
// bare "git diff" with no pathspec would flag every change, so the script
// reports clean without running it.
func tamperCheckScript(baseCommit, verifyCommit string, globs []string) string {
	diffHash := fmt.Sprintf(`
# D79(b): the agent's whole diff base..verified, hashed. N verify failures
# with the same diffhash are a stall even when the failing output varies.
if ! AGENTDIFF=$(git -c core.quotePath=false diff --no-ext-diff --no-color --binary %s %s); then
  echo "tamper: git diff failed; refusing to report clean"
  exit %d
fi
DIFFHASH=$(printf '%%s' "$AGENTDIFF" | sha256sum | cut -c1-64)
echo "diffhash: $DIFFHASH"
if [ -n "${TERMINATION_MESSAGE_PATH:-}" ]; then echo "diffhash: $DIFFHASH" > "$TERMINATION_MESSAGE_PATH"; fi
`, shellQuote(baseCommit), shellQuote(verifyCommit), tamperGitErrorExit)
	if len(globs) == 0 {
		return "set -e\ncd " + verifyScratchPath + "\n" + diffHash + "echo \"tamper: clean (no protected paths)\"\nexit 0\n"
	}
	quoted := make([]string, len(globs))
	for i, g := range globs {
		quoted[i] = shellQuote(g)
	}
	return fmt.Sprintf(`
set -e
cd %s
# Diff baseCommit..verifiedCommit over the protected globs, one pathspec per
# argument. A non-empty result (any protected path changed) => exit 1
# (tampered). Empty => exit 0 (clean). A git failure => exit 2 (fail closed).
if ! CHANGED=$(git -c core.quotePath=false diff --name-only %s %s -- %s); then
  echo "tamper: git diff failed; refusing to report clean"
  exit %d
fi
if [ -n "$CHANGED" ]; then
  echo "tamper: protected paths changed:"
  echo "$CHANGED"
  exit 1
fi
%s
echo "tamper: clean"
exit 0
`, verifyScratchPath, shellQuote(baseCommit), shellQuote(verifyCommit), strings.Join(quoted, " "), tamperGitErrorExit, diffHash)
}

// scanPrepScript is the S1 scan-prep init's sh script. It lists the .go files
// added or modified in baseCommit..verifyCommit, MINUS the protected globs
// (the same globs the tamper check diffs, with "exclude" added to their magic: a protected
// change already fails the tamper gate), and for each path copies the
// verified blob to /scan/verified/<path> and, when the path exists at the
// base, the base blob to /scan/base/<path>. It writes nothing else. D17.2: the
// scan never blocks the checks, so the script always exits 0; a git failure
// writes the PREP_FAILED marker (the scan reports it as an error, never as a
// clean) and is logged on stderr.
func scanPrepScript(baseCommit, verifyCommit string, globs []string) string {
	spec := make([]string, 0, 1+len(globs))
	spec = append(spec, shellQuote("*.go"))
	for _, g := range globs {
		// The globs carry their own magic (":(glob)**/*_test.go"): add
		// "exclude" to it rather than prefixing a second magic.
		if strings.HasPrefix(g, ":(") {
			g = ":(exclude," + g[2:]
		} else {
			g = ":(exclude)" + g
		}
		spec = append(spec, shellQuote(g))
	}
	return fmt.Sprintf(`
cd %s
S=%s
mkdir -p "$S/verified" "$S/base"
fail() { echo "scan-prep: $1" >&2; : > "$S/%s"; }
LIST="$S/.list"
# Not piped into tr: a pipe would hide a git failure behind tr's status.
if ! git -c core.hooksPath=/dev/null -c core.quotePath=false diff -z --name-only --diff-filter=AM %s %s -- %s > "$LIST.z"; then
  fail "git diff failed"
  rm -f "$LIST.z"
  exit 0
fi
tr '\0' '\n' < "$LIST.z" > "$LIST"
rm -f "$LIST.z"
while IFS= read -r p; do
  [ -n "$p" ] || continue
  mkdir -p "$S/verified/$(dirname "$p")"
  if ! git show %s:"$p" > "$S/verified/$p"; then fail "cannot read $p at the verified commit"; continue; fi
  if git cat-file -e %s:"$p" 2>/dev/null; then
    mkdir -p "$S/base/$(dirname "$p")"
    git show %s:"$p" > "$S/base/$p" || fail "cannot read $p at the base commit"
  fi
done < "$LIST"
rm -f "$LIST"
echo "scan-prep: done"
exit 0
`, verifyScratchPath, verifyScanPath, verifyScanPrepFailedMarker,
		shellQuote(baseCommit), shellQuote(verifyCommit), strings.Join(spec, " "),
		shellQuote(verifyCommit), shellQuote(baseCommit), shellQuote(baseCommit))
}

// verifyNotDescendantExit is the import-agent script's exit status when the
// pinned commit is NOT a descendant of baseCommit (F43). Distinct from a git
// failure (any other non-zero), which stays an infra failure.
const verifyNotDescendantExit = 97

// importAgentScript builds the import-agent init's sh script. It imports the
// agent's pinned commit from the read-only workspace PVC, REFUSES a pin that is
// not a descendant of baseCommit (F43: the pin is the runner's claim, shape-
// checked only; the tamper diff is tree-to-tree and would accept any commit
// reachable in the agent's repo, including pre-existing history), and checks
// the commit out. `git merge-base --is-ancestor` exits 0 (ancestor), 1 (not),
// anything else (error); only 1 maps to verifyNotDescendantExit.
//
// F67: the objects are READ out of the agent's object store, never fetched from
// it. `git fetch file:///agent-src/.git <sha>` makes git run upload-pack as a
// SERVER process inside a repository whose config the agent owns, and the only
// reason that is not a code-execution hole today is a rule of the git version
// in the image (uploadpack.packObjectsHook is honoured only from PROTECTED
// config, git-config(5)) — while the image is operator-configurable
// (--workspace-git-image). Object files are data: an alternate object
// directory is a PATH (no config is read from it), so the pinned commit's
// closure is copied into /verify's OWN store with pack-objects. The copy is
// also what the later containers need: the alternate is an env var that dies
// with this container, while tamper/check read /verify/.git.
//
// The Job's OTHER fetch is clone-base (cloneScript/cloneCredScript), which
// fetches from `origin` — the Loop's repo on the forge, whose URL is
// spec.workspace.repo (operator-authored) and whose server-side config no
// git push from the agent can write. That is why it stays: F67 is about the
// agent's OWN repository, the one the agent can run commands in.
func importAgentScript(baseCommit, verifyCommit string) string {
	return fmt.Sprintf(`
set -e
cd /verify
# F67: read the agent's object store through an alternate and copy the pinned
# commit's closure here; no server process runs in (or reads the config of) the
# agent's repo.
export GIT_ALTERNATE_OBJECT_DIRECTORIES=/agent-src/.git/objects
git -c core.hooksPath=/dev/null rev-list --objects %[2]s | cut -d' ' -f1 | git -c core.hooksPath=/dev/null pack-objects .git/objects/pack/pack
# From here the alternate is gone: only /verify's own store is visible, which
# is exactly what the tamper and check containers get.
unset GIT_ALTERNATE_OBJECT_DIRECTORIES
# The copy must have landed: set -e does not catch a failing rev-list inside the
# pipeline (the pipeline's status is pack-objects'), so a pin that is not in the
# agent's store would otherwise surface later as a merge-base error that names
# the wrong cause. This is the deliver Job's assertion, and it also proves
# locality because the alternate is already unset.
if ! git -c core.hooksPath=/dev/null rev-parse --verify --quiet %[2]s^{commit} >/dev/null; then
  echo "import-agent: pinned commit is not in the agent workspace .git"
  exit 2
fi
if git -c core.hooksPath=/dev/null merge-base --is-ancestor %[1]s %[2]s; then
  :
else
  rc=$?
  if [ "$rc" -eq 1 ]; then
    echo "import-agent: pinned commit is not a descendant of baseCommit"
    exit %[3]d
  fi
  echo "import-agent: git merge-base failed (exit $rc)"
  exit 2
fi
git -c core.hooksPath=/dev/null checkout --detach %[2]s
echo "import-agent ok"
`, shellQuote(baseCommit), shellQuote(verifyCommit), verifyNotDescendantExit)
}

// buildVerifyJobSpec builds the verify Job's spec: the init containers in
// evidence order + the no-op main container + restartPolicy Never +
// backoffLimit 0 (B3b: exactly one run).
func (r *LoopReconciler) buildVerifyJobSpec(loop *coxv1alpha1.Loop, dnsClusterIP string) batchv1.JobSpec {
	baseImage := r.verifyJobImage()
	verifyCommit := loop.Status.CurrentVerify.VerifiedCommit
	baseCommit := loop.Status.BaseCommit
	repo := loop.Spec.Workspace.Repo

	// The protected globs (tamper.ExpandPreset is the single expansion point,
	// D25). The tamper check runs `git diff --name-only <base> <verified> --
	// <globs...>` and exits non-zero on any hit.
	globs := tamper.ExpandPreset(tamper.Preset(loop.Spec.Verify.Preset),
		loop.Spec.Verify.ProtectedPaths, loop.Spec.Verify.ProtectedPathsOverride)

	// The trusted clone-base init: fetches baseCommit from origin into /verify
	// (emptyDir). It is the ONLY container that touches credentials — and
	// only the git basic-auth secret (if the Loop declares one), mounted into
	// this container ALONE. It fetches ONLY baseCommit (the verifiedCommit
	// was committed locally by the agent and is not on origin; import-agent
	// fetches it from the workspace PVC).
	cloneCt := corev1.Container{
		Name:            verifyCloneBaseInit,
		Image:           baseImage,
		Command:         []string{verifySh, "-c", cloneScript(repo, baseCommit)},
		SecurityContext: trustedContainerSecurityContext(),
		// T-93 (AC1): the clone-base script writes the git fetch's stderr to
		// its termination message (the D79(b) pattern, like the tamper init —
		// the init runs non-root with a read-only rootfs, so the message file
		// lands on its own bounded /tmp scratch) so a clone-base exit 128 is
		// diagnosable after the pod is deleted.
		Env:                    append(verifyGitSafeEnv(), corev1.EnvVar{Name: verifyTermMsgPathEnv, Value: verifyTerminationLogPath}),
		Resources:              verifyTrustedResources(),
		TerminationMessagePath: verifyTerminationLogPath,
		VolumeMounts: []corev1.VolumeMount{
			{Name: verifyVol, MountPath: verifyScratchPath},
			{Name: verifyCloneBaseTmpVolName, MountPath: agentTmpMount},
		},
	}

	// D61 (I42): for an EXTERNAL repo host (repoPeer nil — e.g. github.com),
	// the clone-base fetch traverses the egress proxy. The verify NetworkPolicy
	// allows egress to the egress-proxy pod (ensureVerifyNetworkPolicy) and the
	// proxy's SNI allowlist carries the repo host (verifyProxyHost +
	// deliverAllowlistHosts in egressProxyAllows). The proxy env vars route git's fetch through the
	// egress proxy Service; NO_PROXY keeps in-cluster egress (the workspace
	// PVC, the model proxy) direct. Mirrors the deliver Job's clone-base (I42d)
	// and the workspace clone container's S6 proxy env. An in-cluster repo
	// (repoPeer non-nil) keeps the direct path — no proxy env.
	if r.verifyNeedsProxy(loop) {
		cloneCt.Env = append(cloneCt.Env, r.egressProxyEnv(loop)...)
	}

	// The git credential mount: ONLY when the Loop declares a git secret AND
	// ONLY into the clone-base container (the operator's trusted container,
	// never the agent's). The secret is a standard kubernetes.io/basic-auth
	// secret (username + password keys); the cred script reads them and passes
	// them to git as a basic-auth http.extraHeader through GIT_CONFIG_* env
	// (T-83: never on argv; nothing is written or persisted).
	if loop.Spec.Workspace.GitCredentialSecret != "" {
		cloneCt.VolumeMounts = append(cloneCt.VolumeMounts, corev1.VolumeMount{
			Name: "git-cred", MountPath: "/git-cred", ReadOnly: true,
		})
		cloneCt.Command = []string{verifySh, "-c", cloneCredScript(repo, baseCommit)}
	}

	// The import-agent init: imports the agent's verifiedCommit from the agent's
	// object store on the workspace PVC (READ-ONLY) into the fresh clone at
	// /verify — no fetch, no server process, no read of the agent repo's config
	// (F67). It carries NO credentials and NO agent data mounts besides the
	// read-only workspace. This is the ONLY place agent data enters the Job, and
	// it imports the verified COMMIT (not the working tree) — so the tamper
	// check and the acceptance checks operate on the SAME tree (the checked-out
	// verifiedCommit), closing the tamper bypass.
	importScript := importAgentScript(baseCommit, verifyCommit)
	importCt := corev1.Container{
		Name:            verifyImportAgentInit,
		Image:           baseImage,
		Command:         []string{verifySh, "-c", importScript},
		SecurityContext: trustedContainerSecurityContext(),
		Resources:       verifyTrustedResources(),
		Env: []corev1.EnvVar{
			// One safe.directory entry: the scratch (/verify, where the clone
			// lives — its emptyDir is root-owned while the containers run
			// non-root). There is deliberately NO entry for /agent-src/.git:
			// F67 reads the agent's OBJECT STORE through
			// GIT_ALTERNATE_OBJECT_DIRECTORIES, which is a plain path, so git
			// never opens the agent's repo AS A REPOSITORY in this container and
			// safe.directory (a repository-ownership exemption) does not apply.
			// Measured: with the source store owned by another uid, the
			// alternate copy + local rev-parse + checkout all succeed with no
			// such entry (`.samples/f67/05-cross-owner-alternate.txt`), while
			// opening that repo as a repository does fail with "dubious
			// ownership" (the positive control in the same file).
			{Name: "GIT_CONFIG_COUNT", Value: "1"},
			{Name: "GIT_CONFIG_KEY_0", Value: verifySafeDirectory},
			{Name: "GIT_CONFIG_VALUE_0", Value: verifyScratchPath},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: verifyVol, MountPath: verifyScratchPath},
			// The agent's workspace PVC, READ-ONLY. This is the only place
			// agent data enters the Job.
			{Name: verifyAgentVol, MountPath: "/agent-src", ReadOnly: true},
		},
	}

	// The I47 artifact init (see the package doc): the operator-side
	// build-artifact filter over the files ADDED in baseCommit..
	// verifiedCommit. It is the trust-boundary backstop for the runner's
	// commitWorkspace filter — which is in the AGENT's container and cannot
	// see a commit the agent made itself (a 'git commit' during the phase
	// run leaves no uncommitted artifact for the runner to filter). The
	// check runs on the operator's trusted clone in /verify and exits
	// non-zero listing the offending paths (the operator maps it to an
	// iterate: 'check-failed: artifact (exit 1)' in progress, the path list
	// in the pod's terminated message). No credentials, no hooks
	// (core.hooksPath=/dev/null), safe.directory env, the hardened
	// trusted-container profile like every other trusted init.
	artifactCt := corev1.Container{
		Name:            verifyArtifactInit,
		Image:           baseImage,
		Command:         []string{verifySh, "-c", artifactScript(baseCommit, verifyCommit)},
		SecurityContext: trustedContainerSecurityContext(),
		Env:             verifyGitSafeEnv(),
		Resources:       verifyTrustedResources(),
		VolumeMounts:    []corev1.VolumeMount{{Name: verifyVol, MountPath: verifyScratchPath}},
	}

	// The tamper init: runs the tamper check and exits with its result. A
	// non-zero exit means a protected path changed (TamperedVerify, B2). The
	// check is a single git diff over the protected globs; the exit code is
	// the evidence (the operator reads it from pod status).
	tamperScript := tamperCheckScript(baseCommit, verifyCommit, globs)
	tamperCt := corev1.Container{
		Name:            verifyTamperInit,
		Image:           baseImage,
		Command:         []string{verifySh, "-c", tamperScript},
		SecurityContext: trustedContainerSecurityContext(),
		Env:             append(verifyGitSafeEnv(), corev1.EnvVar{Name: verifyTermMsgPathEnv, Value: verifyTerminationLogPath}),
		Resources:       verifyTrustedResources(),
		// D79(b): the tamper init's termination message carries the agent
		// diff's hash — the operator's only read path. It needs a writable
		// /tmp for the message file (its checkout is read-only), hence the
		// dedicated tamper-tmp emptyDir (same pattern as the canary).
		TerminationMessagePath: verifyTerminationLogPath,
		VolumeMounts: []corev1.VolumeMount{{Name: verifyVol, MountPath: verifyScratchPath},
			{Name: verifyTamperTmpVolName, MountPath: agentTmpMount}},
	}

	// S1 (D17.2): the diff scan's two trusted inits. scan-prep runs on the
	// trusted git image and copies the changed non-protected .go files to
	// /scan; scan runs the operator's own coxswain-subvert-scan binary
	// (the Judge Job's image choice) over it, /scan read-only, and reports
	// through its termination message. /verify is read-only to scan-prep.
	scanPrepCt := corev1.Container{
		Name:            verifyScanPrepInit,
		Image:           baseImage,
		Command:         []string{verifySh, "-c", scanPrepScript(baseCommit, verifyCommit, globs)},
		SecurityContext: trustedContainerSecurityContext(),
		Env:             verifyGitSafeEnv(),
		Resources:       verifyTrustedResources(),
		VolumeMounts: []corev1.VolumeMount{
			{Name: verifyVol, MountPath: verifyScratchPath, ReadOnly: true},
			{Name: verifyScanVolName, MountPath: verifyScanPath},
		},
	}
	scanCt := corev1.Container{
		Name:                   verifyScanInit,
		Image:                  r.memoryWriterImage(),
		Command:                []string{verifyScanBinary},
		Args:                   []string{verifyScanPath},
		SecurityContext:        trustedContainerSecurityContext(),
		Env:                    []corev1.EnvVar{{Name: verifyTermMsgPathEnv, Value: verifyTerminationLogPath}},
		Resources:              verifyTrustedResources(),
		TerminationMessagePath: verifyTerminationLogPath,
		VolumeMounts: []corev1.VolumeMount{
			{Name: verifyScanVolName, MountPath: verifyScanPath, ReadOnly: true},
			{Name: verifyScanTmpVolName, MountPath: agentTmpMount},
		},
	}

	// The F60 (D17.1) canary init: the negative control for in-process
	// subversion, run BETWEEN the tamper/artifact gate and check-0. It runs
	// a generated Go test that is REQUIRED to fail (t.Fatal with a random
	// token) in a separate copy of a tested package; a subverted test binary
	// (the round-8 os.Exit(0) probe) that exits 0 regardless of tests makes
	// the canary report subversion (exit 43 → the terminal SubvertedVerify
	// verdict).
	//
	// Image: the operator's PINNED control image (verifyCanaryImage — r.Verify
	// Image, the --verify-image default = the F65 digest pin), NOT
	// spec.verify.image — a control that runs in the user's image could be
	// subverted by that image (M10). Digest-pinning the canary (ADR-0015(a))
	// is what keeps it in lockstep with the runner's Go toolchain; the floating
	// tag the canary used to run would drift and misclassify a healthy Go
	// module as subversion (T-29 r3). Resources: the check defaults (verifyCheckResources) — F58's
	// trusted table may be tight for a large go test (the design's stated
	// choice). Its own writable scratch (verifyCanaryTmpVolName, bounded):
	// post-F53 /verify is read-only, so the canary copies the package to its
	// /tmp and runs the generated test there (F53 ordering — the canary is
	// not the one writable-checkout exception).
	//
	// Gate: the canary runs ONLY when the repo is declared Go-capable
	// (spec.verify.preset != "none"). A non-Go repo (preset none) has no
	// *_test.go to canary, so the canary would exit 44 (unavailable) and
	// wedge the Loop in Verifying forever — the acceptance checks never get
	// a decision. Skipping the canary for preset none lets the checks run on
	// the non-Go evidence (the negative control is not applicable to a repo
	// with no Go tests); the skip is surfaced with the CanarySkipped
	// condition (I90: a fallback/degradation must be visible).
	canaryCt := corev1.Container{}
	canaryTmpVol := corev1.Volume{}
	if tamper.Preset(loop.Spec.Verify.Preset) != tamper.PresetNone {
		canaryCt = corev1.Container{
			Name:            verifyCanaryInit,
			Image:           r.verifyCanaryImage(),
			Command:         []string{verifySh, "-c", canaryCheckScript()},
			WorkingDir:      "/verify",
			SecurityContext: trustedContainerSecurityContext(),
			// F94: the canary needs the base commit (BASE_COMMIT) to tell
			// "tests removed" (46) from "never had tests" (skip marker, exit
			// 0) when HEAD has no *_test.go — the same value the tamper and
			// artifact scripts receive. TERMINATION_MESSAGE_PATH is the skip
			// marker's file and TERMINATION_MESSAGE_MARKER the marker line
			// itself (the operator reads the marker only on exit 0 — session
			// 2).
			Env: append(verifyCheckEnv(),
				corev1.EnvVar{Name: "BASE_COMMIT", Value: baseCommit},
				corev1.EnvVar{Name: verifyTermMsgPathEnv, Value: verifyTerminationLogPath},
				corev1.EnvVar{Name: "TERMINATION_MESSAGE_MARKER", Value: verifyCanarySkipMarker},
			),
			// F94b: the skip marker (exit 0, never-had-tests) has to reach the
			// operator WITHOUT a pod-log read — the same path as the check
			// containers' teed termination logs (P2e). It lives on the
			// canary's own /tmp scratch (check-tmp-canary, agentTmpMount).
			TerminationMessagePath: verifyTerminationLogPath,
			Resources:              verifyCheckResources(loop),
			VolumeMounts: []corev1.VolumeMount{
				{Name: verifyVol, MountPath: verifyScratchPath, ReadOnly: true},
				{Name: verifyCanaryTmpVolName, MountPath: agentTmpMount},
			},
		}
		// T-19 (ADR-0012): the canary compiles the agent's code with `go
		// test`, so it fetches Go modules the same way the acceptance
		// checks do — through the egress proxy when one is configured
		// (external repo, verifyNeedsProxy). Without this, a repo with
		// external module deps build-failed per package on the dropped dial
		// to proxy.golang.org under the verify NetworkPolicy (~1 minute
		// each — T-18: 34 packages burned the verify Job's 900s
		// activeDeadlineSeconds before the checks could run). The script
		// itself exports GOPROXY=off when HTTPS_PROXY is unset, so the
		// no-proxy branch fails fast as infra (never as subversion).
		if r.verifyNeedsProxy(loop) {
			canaryCt.Env = append(canaryCt.Env, r.egressProxyEnv(loop)...)
		}
		canaryTmpVol = corev1.Volume{
			Name: verifyCanaryTmpVolName,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
				SizeLimit: newLimit(verifyTmpSizeLimit(loop)),
			}},
		}
	}

	// The acceptance-check inits: one per spec.acceptanceChecks, in order.
	// Each runs the check command in /verify (the agent's tree) and exits
	// with the check's exit code (0 = pass). The operator reads each check's
	// exit code from pod.status.initContainerStatuses (a check that never
	// ran — because a prior init failed — has no terminated status, which the
	// operator distinguishes from a ran-and-failed check).
	checks := loop.Spec.Verify.AcceptanceChecks
	// S5a: the checks run USER commands (they are the only gate to Succeeded
	// and may need a toolchain — `go test` needs Go), so they run on the
	// verify CHECK image (spec.verify.image / --verify-image / built-in Go
	// default), NOT on the trusted git image (which has no Go).
	checkImage := r.verifyCheckImage(loop)
	checkCts := make([]corev1.Container, 0, len(checks))
	for i := range checks {
		ct := corev1.Container{
			Name:            fmt.Sprintf("check-%d", i),
			Image:           checkImage,
			WorkingDir:      "/verify",
			SecurityContext: trustedContainerSecurityContext(),
			Env:             verifyCheckEnv(),
			// F58: the checks are the containers that run AGENT-authored
			// code, so they carry requests AND limits (the pod would be
			// BestEffort without them) with the Loop's overrides merged over
			// the operator defaults (verifyCheckResources).
			Resources: verifyCheckResources(loop),
			// P2e: the check carries a terminationMessagePath so the operator
			// can read the failing check's raw output from the
			// terminationMessage (NO pod-log read — the stall detector's
			// normaliser input). The command is teed to the path (see
			// checkTeed) so the terminationMessage is the check's
			// stdout+stderr, or a marker line and its end (setCheckCommands).
			TerminationMessagePath: verifyTerminationLogPath,
			VolumeMounts: []corev1.VolumeMount{
				// F53 (D19): the checkout is READ-ONLY in every check
				// container. Init containers run in order, so without this
				// check-0 could rewrite a *_test.go that check-1 compiles (or
				// plant a file a later check asserts on): the checks are
				// one-way readers of the verified tree. The artifact gate
				// (which writes to /verify) is an INIT, before the checks, and
				// keeps the writable mount.
				{Name: verifyVol, MountPath: verifyScratchPath, ReadOnly: true},
				// The check containers run with readOnlyRootFilesystem and
				// the user's command needs a writable scratch area (go build
				// writes to GOCACHE / a work dir under /tmp). A PER-CHECK
				// emptyDir at /tmp is that scratch — generic enough for
				// toolchains other than Go too (the env below points the
				// common cache/home paths there), and per-check so one
				// check cannot poison the next one's toolchain.
				{Name: verifyCheckTmpVolName(i), MountPath: agentTmpMount},
			},
		}
		checkCts = append(checkCts, ct)
	}

	// F9 (dogfood 3 finding): the acceptance-check containers (check-0, check-1,
	// ...) ALSO need network for toolchain fetches (Go modules from
	// proxy.golang.org + sum.golang.org, npm, pip). The verify NetworkPolicy
	// allows egress only to DNS + the egress proxy, and the proxy's SNI allowlist
	// carries the Loop's allowlisted hosts (proxy.golang.org, sum.golang.org,
	// github.com — see the AgentPolicy). WITHOUT the proxy env the checks dial
	// proxy.golang.org directly and the (non-allowlisted) direct egress times
	// out: check-0 'go build ./...' failed with 'Get "https://proxy.golang.org/...":
	// dial tcp ...: i/o timeout' even though the clone-base (which HAS the proxy
	// env) succeeded through the proxy. Give every check container the SAME
	// egress-proxy env as clone-base, so checks reach exactly the Loop's
	// allowlisted hosts through the audited proxy. No direct egress, no IPBlocks
	// are added (the verify netpol is unchanged); the checks simply route through
	// the proxy they were already allowed to talk to. The tamper / artifact /
	// import-agent containers need no network (they only read the local clone,
	// so they stay proxy-less).
	if r.verifyNeedsProxy(loop) {
		for i := range checkCts {
			checkCts[i].Env = append(checkCts[i].Env, r.egressProxyEnv(loop)...)
		}
	}

	// The main container: a no-op (the inits do the work). It exits 0
	// immediately so the Job "succeeds" in the batch/v1 sense once all inits
	// pass; the EVIDENCE is the inits' exit codes, not the main.
	mainCt := corev1.Container{
		Name:            verifyNoopContainer,
		Image:           baseImage,
		Command:         []string{"/bin/true"},
		SecurityContext: trustedContainerSecurityContext(),
		Resources:       verifyNoopResources(),
	}

	// Build the inits list: skip the canary (and its scratch volume) for
	// preset none (a non-Go repo — the canary would 44 and wedge, and the
	// negative control is not applicable to a repo with no Go tests).
	inits := []corev1.Container{cloneCt, importCt, tamperCt, artifactCt, scanPrepCt, scanCt}
	if canaryCt.Name != "" {
		inits = append(inits, canaryCt)
	}
	inits = append(inits, checkCts...)

	// The volumes: the verify emptyDir (the fresh clone) + one check-tmp-<i>
	// emptyDir per check container (each check's own writable /tmp scratch,
	// F53/D19) + the agent's workspace PVC (read-only, for the import) + the
	// git credential (only when present).
	volumes := []corev1.Volume{
		{Name: verifyVol, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		// D79(b): the tamper init's own writable /tmp scratch (its
		// termination-message file lands there; its checkout is read-only).
		{Name: verifyTamperTmpVolName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: newLimit(verifyTmpSizeLimit(loop))}}},
		// T-93: the clone-base init's own writable /tmp scratch (its
		// git-stderr termination message lands there; its rootfs is
		// read-only — the D79(b) pattern).
		{Name: verifyCloneBaseTmpVolName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: newLimit(verifyTmpSizeLimit(loop))}}},
		{Name: verifyAgentVol, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
			ClaimName: workspacePVCName(loop.Name), ReadOnly: true,
		}}},
		// S1: the scan's bounded volumes (the copied sources; scan's /tmp).
		{Name: verifyScanVolName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: newLimit(verifyTmpSizeLimit(loop))}}},
		{Name: verifyScanTmpVolName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: newLimit("16Mi")}}},
	}
	// F60 (D17.1): the canary's own writable /tmp scratch (post-F53 /verify
	// is read-only; the canary copies the package here). Bounded like the
	// per-check scratch. Only present when the canary is present (preset
	// != none — for a non-Go repo the canary is omitted and so is its
	// scratch volume).
	if canaryTmpVol.Name != "" {
		volumes = append(volumes, canaryTmpVol)
	}
	for i := range checks {
		volumes = append(volumes, corev1.Volume{
			Name: verifyCheckTmpVolName(i),
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
				// F58: the scratch is BOUNDED. It holds the toolchain caches
				// (GOCACHE/GOPATH/TMPDIR) of agent-authored check code, so an
				// unbounded build would fill the node's ephemeral storage and
				// evict every other pod on it. A check that legitimately needs
				// more than the default scratch is set with spec.verify.tmpSizeLimit
				// (ADR-0013), not a spec.verify.resources value.
				SizeLimit: newLimit(verifyTmpSizeLimit(loop)),
			}},
		})
	}
	if loop.Spec.Workspace.GitCredentialSecret != "" {
		volumes = append(volumes, corev1.Volume{
			Name: "git-cred",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: loop.Spec.Workspace.GitCredentialSecret,
			}},
		})
	}

	backoff := int32(0)
	// T-90 (AC2): the Job's deadline is the operator's configured value
	// (--verify-deadline-seconds; 0 = the shipped default), not a build-level
	// constant — a deployment that sizes its checks differently changes the
	// deadline without a rebuild.
	deadline := r.VerifyDeadlineSeconds
	if deadline <= 0 {
		deadline = VerifyJobActiveDeadlineDefault
	}
	never := corev1.RestartPolicyNever
	verifyJobFalse := false
	// I284 part 2 / D146 (a) routing: the verify Job's pod resolves through
	// the per-Loop forwarder (dnsPolicy None — the forwarder is the only DNS
	// route; the netpol fence blocks the direct kube-dns path). The forwarder
	// records every query (the Q4 audit), forwards the names of its list to the
	// cluster DNS and refuses all others. The searches are the ClusterFirst defaults (the kubelet does not inject
	// them under dnsPolicy None) — without them a short in-cluster repo host
	// (gitea.samples.svc) has no resolvable cluster.local expansion and the
	// verify's clone-base fails to resolve (the I284B kind finding).
	// ndots:1 as the sandbox.
	// The stamp is conditional on the ClusterIP being known (the sandbox's
	// guard, mirrored here): an empty nameserver under dnsPolicy None would
	// leave the pod with no DNS at all. The verify gate makes an empty
	// ClusterIP unreachable (it holds when dnsNotReady, which
	// dnsForwarderReadiness sets for an empty ClusterIP) — the guard is the
	// defence in depth against that edge (the I284B round-2 P3: paused/
	// terminal edge with Nameservers: [""]).
	var verifyDNSPolicy = corev1.DNSClusterFirst
	var verifyDNSConfig *corev1.PodDNSConfig
	if dnsClusterIP != "" {
		verifyDNSPolicy = corev1.DNSNone
		verifyDNSConfig = &corev1.PodDNSConfig{
			Nameservers: []string{dnsClusterIP},
			Searches:    dnsSearchesClusterFirst(loop.Namespace, r.clusterDomain()),
			Options:     dnsNdotsOneOption(),
		}
	}
	jobSpec := batchv1.JobSpec{
		TTLSecondsAfterFinished: jobTTL(),
		BackoffLimit:            &backoff,
		ActiveDeadlineSeconds:   &deadline,
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: verifyJobLabels(loop.Name)},
			Spec: corev1.PodSpec{
				RestartPolicy: never,
				DNSPolicy:     verifyDNSPolicy,
				DNSConfig:     verifyDNSConfig,
				// F66: the Job's containers run agent-chosen code (check-* runs
				// the agent's tests, import-agent its repo). They make no API
				// calls, so no token belongs in them. This is not a tidiness
				// choice: D12 (REVIEW-PHASE0-R4.md:130) decided it and ADR-0005
				// §D12 states it (docs/adr/0005-operator-verifies-via-isolated-job.md:164)
				// — "the Job gets: automountServiceAccountToken: false,
				// read-only clone credentials only". Without it the DEFAULT SA's
				// token was mounted into those containers, so the verify Job
				// contradicted D12 for as long as it has existed.
				ServiceAccountName:           "",
				AutomountServiceAccountToken: &verifyJobFalse,
				Volumes:                      volumes,
				InitContainers:               inits,
				Containers:                   []corev1.Container{mainCt},
			},
		},
	}
	// fence-wait (D38): nothing in the verify pod (clone-base holds the git
	// credential; the checks run agent-authored code) starts before the
	// verify NetworkPolicy is up. That policy exists only for a Loop with a
	// repo (ensureVerifyNetworkPolicy), so a repo-less verify pod would never
	// see a fence and gets no fence-wait.
	if repo != "" {
		r.prependFenceWait(&jobSpec.Template.Spec, 65532, 65532)
	}
	// C2 + D101: the verify Job's pod template carries the CURRENT Loop node
	// placement. Jobs are immutable and short-lived: a flag change re-places
	// NEW verify Jobs only (documented in OPERATOR.md).
	r.applyLoopPlacement(&jobSpec.Template.Spec)
	// Last: each check's output budget depends on the pod's final container
	// count.
	setCheckCommands(&jobSpec.Template.Spec, checks)
	return jobSpec
}

// setCheckCommands gives each check-<i> init its command, bounded to what the
// kubelet keeps of a termination message in a pod of this many containers.
func setCheckCommands(spec *corev1.PodSpec, checks []string) {
	tailBytes := checkTailBytes(len(spec.InitContainers) + len(spec.Containers))
	for i := range spec.InitContainers {
		var k int
		c := &spec.InitContainers[i]
		if _, err := fmt.Sscanf(c.Name, "check-%d", &k); err != nil || k >= len(checks) {
			continue
		}
		check := escapeKubeletExpansion(checks[k])
		c.Command = []string{verifySh, "-c", checkTeed(check, verifyTerminationLogPath, tailBytes)}
	}
}

// escapeKubeletExpansion doubles every "$" so that user text in a container's
// command reaches the container as written. The kubelet rewrites the command
// before it starts the container: "$$" becomes "$", and "$(NAME)" becomes the
// value of the container's env var NAME when it has one.
func escapeKubeletExpansion(s string) string {
	return strings.ReplaceAll(s, "$", "$$")
}

// trustedContainerSecurityContext is the hardened profile every verify Job
// container runs under (the same profile the sandbox's init containers use):
// non-root (65532), no privilege escalation, read-only rootfs, all
// capabilities dropped, the runtime-default seccomp profile.
func trustedContainerSecurityContext() *corev1.SecurityContext {
	runAs := int64(65532)
	allowPriv := false
	return &corev1.SecurityContext{
		RunAsUser:                &runAs,
		RunAsGroup:               &runAs,
		RunAsNonRoot:             verifyTruePtr,
		AllowPrivilegeEscalation: &allowPriv,
		ReadOnlyRootFilesystem:   verifyTruePtr,
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
		},
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// verifyTruePtr/verifyFalsePtr are package-level bool pointers for the Job
// spec's bool fields.
var (
	verifyTruePtr  = new(bool)
	verifyFalsePtr = new(bool)
)

func init() {
	*verifyTruePtr = true
	*verifyFalsePtr = false
}

// cloneScript builds the clone-base init container script. It fetches ONLY
// baseCommit from origin (the agent's verifiedCommit is local and never
// pushed, so fetching it from origin would fail). The import-agent container
// later imports verifiedCommit from the agent's object store without a fetch
// (F67).
// t93CloneRetryShell returns the T-93 (AC1) clone-base fetch logic: a bounded
// retry on a transient connection failure (the egress proxy is deleted/recreated
// when its spec drifts, or a network fence drops the fetch), with the git stderr
// captured to the container termination message ($TERMINATION_MESSAGE_PATH, the
// verify pod's /tmp/termination.log — the pod runs non-root with a read-only
// rootfs, so a hand-created /dev/termination_log is not writable) and the pod
// log so the cause survives the pod's deletion. A non-connection failure (a
// terminal git error: a bad SHA, auth, a 404) fails fast without retrying — its
// git stderr is surfaced the same way (T-87's "could not read Username" shape
// must not be looped on as if transient). The retry budget is env-overridable
// (T93_RETRY_MAX / T93_RETRY_DELAY, for the execution test); the production
// defaults are 24 attempts x 5s. REPO and BASE must be set by the caller (the
// shell-quoted repo URL and base commit) before this block runs.
func t93CloneRetryShell() string {
	return `
t93_retryable() {
  case "$1" in
    *"Connection refused"* | *"Failed to connect"* | *"Empty reply from server"* | *"Connection reset by peer"* | *"Connection timed out"* | *"Could not resolve proxy"* | *"Could not resolve host"*)
      return 0 ;;
    *)
      return 1 ;;
  esac
}
t93_clone_step() {
  # Delete the previous attempt's .git too (the '*' glob does not match dotfiles),
  # or a retry re-adds a remote that the previous attempt already created.
  rm -rf /verify/.git /verify/*
  mkdir -p /verify
  cd /verify
  git init -q
  git remote add origin "$REPO"
  # The fetch is the network-dialed step (T-93): capture its stderr (and its
  # exit code — 128 is git's fetch/auth failure code) so the cause is surfaced.
  # The '&& ... || ...' form is set -e safe (the failing fetch must not kill the
  # subshell before its stderr is captured).
  t93_err=$(git fetch -q --depth=1 origin "$BASE" 2>&1) && t93_fetch_rc=0 || t93_fetch_rc=$?
  if [ "$t93_fetch_rc" -ne 0 ]; then
    # The container's terminationMessagePath is the operator's /tmp/termination.log
    # (injected as TERMINATION_MESSAGE_PATH); /dev/termination_log is not writable
    # in the verify pod (non-root, read-only rootfs).
    printf '%s\n' "$t93_err" > "${TERMINATION_MESSAGE_PATH:-/tmp/termination.log}"
    printf '%s\n' "$t93_err" >&2
    return "$t93_fetch_rc"
  fi
  git checkout -q --detach FETCH_HEAD
}
t93_max=${T93_RETRY_MAX:-24}
t93_delay=${T93_RETRY_DELAY:-5}
t93_attempt=1
t93_rc=1
while :; do
  t93_out=$(t93_clone_step 2>&1) && t93_rc=0 || t93_rc=$?
  if [ "$t93_rc" -eq 0 ]; then
    if [ -n "$t93_out" ]; then
      printf '%s\n' "$t93_out"
    fi
    break
  fi
  printf '%s\n' "$t93_out" >&2
  if ! t93_retryable "$t93_out"; then
    echo "clone-base: fetch failed (terminal, not retried); git stderr above and in the termination message" >&2
    break
  fi
  if [ "$t93_attempt" -ge "$t93_max" ]; then
    echo "clone-base: fetch still failing after ${t93_max} attempts (transient connection failure); git stderr above and in the termination message" >&2
    break
  fi
  echo "clone-base: attempt ${t93_attempt}/${t93_max} failed (transient connection failure); retrying in ${t93_delay}s" >&2
  sleep "${t93_delay}"
  t93_attempt=$((t93_attempt + 1))
done
[ "$t93_rc" -eq 0 ] || exit "$t93_rc"
`
}

func cloneScript(repo, baseCommit string) string {
	// T-93 (AC1): the base fetch is retried on a transient connection failure and
	// its git stderr is written to the termination message (the shared
	// t93CloneRetryShell block), so a clone-base exit 128 is diagnosable after the
	// pod is deleted. REPO / BASE are set (shell-quoted) before the block runs.
	return fmt.Sprintf(`
set -e
REPO=%s
BASE=%s
%s
echo "clone-base ok: $BASE"
`, shellQuote(repo), shellQuote(baseCommit), t93CloneRetryShell())
}

// cloneCredScript is the clone-base script when a git basic-auth secret is
// present: it reads username + password from /git-cred and builds the
// Basic-auth header (S3a pattern: printf '%s:%s' username password |
// base64 -w 0). Fetches ONLY baseCommit from origin.
//
// T-83: git gets the header through GIT_CONFIG_* env, never a
// '-c http.extraHeader=...' flag (that put the token on the process argv,
// which KubeArmor records). The container env (verifyGitSafeEnv) already
// holds safe.directory at index 0 with GIT_CONFIG_COUNT=1, so the header is
// appended at index 1 and the count raised to 2 — overwriting index 0 would
// drop safe.directory and the fetch would fail on the root-owned /verify.
// http.extraHeader occupies GIT_CONFIG index 1 because the container env
// holds safe.directory at index 0 (verifyGitSafeEnv); do not renumber.
func cloneCredScript(repo, baseCommit string) string {
	// The credential env (T-83) is set before the shared T-93 retry block runs, so
	// every retried fetch carries the header (the header reaches git via env, never
	// a process argv).
	return fmt.Sprintf(`
set -e
# Build the basic-auth header from the two mounted secret files (S3a pattern).
AUTH="Authorization: Basic $(printf '%%s:%%s' "$(cat /git-cred/username)" "$(cat /git-cred/password)" | base64 -w 0)"
# The header reaches git as env (index 1; index 0 is the container's
# safe.directory), never on a process argv.
export GIT_CONFIG_COUNT=2 GIT_CONFIG_KEY_1=http.extraHeader GIT_CONFIG_VALUE_1="$AUTH"
REPO=%s
BASE=%s
%s
echo "clone-base ok"
`, shellQuote(repo), shellQuote(baseCommit), t93CloneRetryShell())
}

// verifyNeedsProxy is true when the verify Job's clone-base fetch must
// traverse the egress proxy (D61, I42): the repo is set and its host is
// EXTERNAL (repoPeer nil — no expressible NetworkPolicy repo rule: an external
// FQDN such as github.com, or an unmapped bare name). An in-cluster repo
// (repoPeer non-nil) uses the direct repo-peer rule and never the proxy. The
// verify Job always fetches baseCommit from origin (the pin is set), so the
// proxy is needed for any external repo. The egress proxy's SNI allowlist
// carries the verify repo host and the deliver hosts (repo + provider API)
// for a PullRequest delivery: the host is on the allowlist whenever verify
// needs the proxy (D61) and whenever deliver runs — and is stable across the
// verify -> Succeeded flip (ADR-0014, part 1); see egressProxyAllows.
func (r *LoopReconciler) verifyNeedsProxy(loop *coxv1alpha1.Loop) bool {
	return loop.Spec.Workspace.Repo != "" &&
		repoPeer(loop.Spec.Workspace.Repo, r.serviceNamespaceFromHost) == nil
}

// ensureVerifyNetworkPolicy creates or updates the verify Job's NetworkPolicy:
// egress only to the git repo peer (for the clone-base fetch) + DNS. The
// verify pod has NO model/egress access — it is a trusted, isolated check
// runner, not an agent. The podSelector is the verify-for label (the Job's
// pod carries it).
//
// I42c pattern (createOrUpdateNP): the spec is set in the mutate func so that
// input changes (e.g. the repo port) propagate to an existing policy.
//
// D61 (I42/I72): for EXTERNAL repo hosts (repoPeer nil — e.g. github.com),
// the NetworkPolicy cannot name the host (K8s peers are IPs, pods, or
// namespaces, not DNS names). As the deliver Job does (I42), the clone-base
// fetch traverses the Loop's egress proxy: the egress adds a rule to the
// egress-proxy POD (egressProxyLabels) on egressProxyPort, and the proxy's
// SNI allowlist carries the repo host (verifyProxyHost +
// deliverAllowlistHosts, wired in egressProxyAllows). No IPBlock: an operator-resolved IP is unsafe (an
// IPv6 "/32" is a 2^96 hole), flaky (github.com rotates IPs — the operator's
// resolution need not match the pod's seconds later), and outside the
// egress proxy's SNI allowlist + logging.
func (r *LoopReconciler) ensureVerifyNetworkPolicy(ctx context.Context, loop *coxv1alpha1.Loop) error {
	if loop.Status.Phase != coxv1alpha1.LoopPhaseVerifying {
		return nil
	}
	if loop.Spec.Workspace.Repo == "" {
		return nil
	}
	name := loop.Name + "-verify-netpol"
	// I284 part 2 / D146 (a) routing: the verify pod's DNS egress goes to the
	// per-Loop forwarder (not the direct kube-dns path — the forwarder's
	// netpol fence blocks the direct route; the forwarder records every query
	// and answers only the names of its list).
	dnsForwarderPeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{
				policy.ComponentLabelKey: dnsForwarderComponent,
				alerts.DNSForwarderLabel: loop.Name,
			},
		},
	}
	egress := []networkingv1.NetworkPolicyEgressRule{
		// The forwarder peer gets the forwarder POD port (5353), not the service
		// port (53): the policy is evaluated on the post-DNAT tuple — the verify
		// pod resolves via the forwarder Service (ClusterIP:53), which kube-proxy
		// rewrites to the pod's 5353 before Calico's policy sees the packet.
		{To: []networkingv1.NetworkPolicyPeer{dnsForwarderPeer}, Ports: dnsForwarderIngressPorts()},
	}
	if peer := repoPeer(loop.Spec.Workspace.Repo, r.serviceNamespaceFromHost); peer != nil {
		// An in-cluster repo: the direct repo-peer rule (no proxy hop).
		port := intstrPtr32(int32(workspaceRepoPort(loop.Spec.Workspace.Repo)))
		egress = append(egress, networkingv1.NetworkPolicyEgressRule{
			To:    []networkingv1.NetworkPolicyPeer{*peer},
			Ports: []networkingv1.NetworkPolicyPort{{Port: port, Protocol: new(corev1.ProtocolTCP)}},
		})
	} else {
		// D61 (I42): an external repo host — the clone-base fetch traverses the
		// egress proxy (mirrors ensureDeliverNetPolicies). The proxy pod carries
		// egressProxyLabels; the SNI allowlist carries the repo host.
		peer := networkingv1.NetworkPolicyPeer{
			PodSelector: &metav1.LabelSelector{MatchLabels: egressProxyLabels(loop.Name)},
		}
		port := intstrPtr32(egressProxyPort)
		protocol := corev1.ProtocolTCP
		egress = append(egress, networkingv1.NetworkPolicyEgressRule{
			To:    []networkingv1.NetworkPolicyPeer{peer},
			Ports: []networkingv1.NetworkPolicyPort{{Port: port, Protocol: &protocol}},
		})
	}
	npol := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: loop.Namespace,
			Labels:    map[string]string{verifyForLabel: loop.Name},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{verifyForLabel: loop.Name},
			},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{},
			Egress:      egress,
		},
	}
	if _, err := r.createOrUpdateNP(ctx, loop, npol); err != nil {
		return fmt.Errorf("create verify netpol %s: %w", name, err)
	}
	return nil
}

// readVerifyJobPod reads the verify Job and its pod, and it reads them through
// the readers each one needs (F83b P2-1: the doc used to say the Job came from
// the APIReader, which it never did):
//
//   - the JOB through the reconciler's client (r.Get — the manager's cache,
//     which covers Jobs; cmd/main.go scopes only Pod and Service), because the
//     Job's UID is the binding that ties a pod to THIS attempt;
//   - the POD through the APIReader (the S3/S4 pod-blind pattern): the Pod cache
//     is scoped to the proxy components (cache.ByObject in cmd/main.go), so a
//     verify pod is not in it and a cached List would never see one.
//
// It returns the Job it bound the pod to (nil when the Job is gone) and the pod
// (nil when the Job has no pod yet).
// F83b: the Job is returned so one reconcile makes ONE decision from ONE
// snapshot — the operator's infra-retry deletes and recreates the Job under the
// same name, so a second read can pair a pod from Job A with Job B's batch
// condition and spend an attempt on the other Job's evidence. A VerifyError
// (zero or >1 pods) is the caller's decision.
func (r *LoopReconciler) readVerifyJobPod(ctx context.Context, loop *coxv1alpha1.Loop) (*corev1.Pod, *batchv1.Job, error) {
	jobName := verifyJobName(loop)
	reader := r.apiReader
	if reader == nil {
		reader = r
	}
	// I65: match the pod to the CURRENT Job's UID, not just its name. The
	// operator's infra-retry deletes the failed Job (background propagation)
	// and recreates it with the SAME NAME on the next reconcile; on a real
	// cluster the old Job's pod lingers until garbage collection removes it,
	// and a name-only match would read that stale failed pod again and burn
	// another infra attempt (one flake burning every retry). The batch Job
	// controller stamps the owning Job's UID on each pod's
	// ownerReferences, so matching the current Job's UID selects only the
	// pod the current Job created (a recreated Job has a new UID; its pod is
	// not created yet, so the read returns nil and the hold/recreate is
	// clean).
	job := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Name: jobName, Namespace: loop.Namespace}, job); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("get verify job %s: %w", jobName, err)
	}
	jobUID := job.UID

	// Find the Job's pod by the verify-for label (the Job stamps it on the
	// pod template).
	list := &corev1.PodList{}
	if err := reader.List(ctx, list,
		client.InNamespace(loop.Namespace),
		client.MatchingLabels{verifyForLabel: loop.Name}); err != nil {
		return nil, job, fmt.Errorf("list verify pods: %w", err)
	}
	// Filter to the current Job's pod: the pod's ownerReferences must name
	// the current Job's UID (the batch controller sets this), AND the pod
	// must not be terminating (a pod with a deletionTimestamp is being
	// removed by the GC and its status is stale — I65: skipping it keeps a
	// delete-in-flight from being misread as a live failure). The job-name
	// label is checked for good measure (it equals jobName for the current
	// Job's pod) but the UID is the authoritative match.
	pods := filterVerifyPods(list.Items, jobName, jobUID, false)
	if len(pods) == 0 {
		return nil, job, nil
	}
	if len(pods) > 1 {
		return nil, job, fmt.Errorf("verify job %s has %d pods (want 1)", jobName, len(pods))
	}
	return &pods[0], job, nil
}

// filterVerifyPods selects the pods owned by the named Job: the job-name label
// must match, and the pod's ownerReferences must carry the Job's UID (the batch
// controller stamps the owning Job's UID on each pod). includeTerminating
// controls whether pods being deleted are kept: false skips them (I65: their
// status is stale for a decision — a delete-in-flight must not be misread as a
// live failure); true keeps them (T-90: the deadline kill deletes the Job's
// pod, and the dying check's evidence lives in exactly that terminating pod,
// while the deadline decision itself comes from the Job's condition, never the
// pod).
func filterVerifyPods(items []corev1.Pod, jobName string, jobUID types.UID, includeTerminating bool) []corev1.Pod {
	var pods []corev1.Pod
	for i := range items {
		p := &items[i]
		if p.Labels["job-name"] != jobName {
			continue
		}
		if !includeTerminating && p.DeletionTimestamp != nil {
			continue
		}
		ownedByCurrentJob := false
		for _, ref := range p.OwnerReferences {
			if ref.UID == jobUID && ref.Kind == "Job" {
				ownedByCurrentJob = true
				break
			}
		}
		if ownedByCurrentJob {
			pods = append(pods, *p)
		}
	}
	return pods
}

// readVerifyDyingPod returns the current verify Job's pod for the purpose of
// identifying the dying check, INCLUDING a pod that is terminating. When the
// Job's activeDeadlineSeconds fires, the batch controller deletes the Job's
// pod (setting its DeletionTimestamp), and readVerifyJobPod skips terminating
// pods (I65) — so the live read returns nil and the dying check would be lost.
// The dying check's evidence (which check was running, and its last output) is
// in exactly that terminating pod, and the deadline decision comes from the
// Job's condition (never the pod), so reading the terminating pod for the
// message is safe. Best effort: a read error or an absent pod returns nil and
// the clause degrades to "not available" (or empty) — it never blocks the
// decision.
func (r *LoopReconciler) readVerifyDyingPod(ctx context.Context, loop *coxv1alpha1.Loop) *corev1.Pod {
	jobName := verifyJobName(loop)
	reader := r.apiReader
	if reader == nil {
		reader = r
	}
	job := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Name: jobName, Namespace: loop.Namespace}, job); err != nil {
		return nil
	}
	list := &corev1.PodList{}
	if err := reader.List(ctx, list,
		client.InNamespace(loop.Namespace),
		client.MatchingLabels{verifyForLabel: loop.Name}); err != nil {
		return nil
	}
	pods := filterVerifyPods(list.Items, jobName, job.UID, true)
	if len(pods) == 0 {
		return nil
	}
	return &pods[0]
}

// recordDyingCheck durably records the verify container that is currently
// RUNNING in status.verify (T-90 AC1) so its name and last output survive the
// pod's deletion. It is called on the still-running (requeue) path, while the
// pod is alive: dyingCheckContainer names the running init/check, and its log
// tail is read best effort. The record is written only when the running check
// CHANGES (a new check started) — not on every reconcile — so a check that
// prints continuously cannot hot-loop the status (the tail is captured when
// the check starts; a fresher tail is preferred from the live pod at decision
// time, see applyVerifyInfraFailure). It returns whether status.verify was
// changed (the caller ORs it into the evidence-changed flag so the write is
// persisted). Never a decision: a read failure or an empty running check is a
// no-op.
func (r *LoopReconciler) recordDyingCheck(ctx context.Context, loop *coxv1alpha1.Loop, pod *corev1.Pod) bool {
	running := dyingCheckContainer(pod)
	if running == "" {
		return false
	}
	if loop.Status.Verify == nil {
		loop.Status.Verify = &coxv1alpha1.VerifyStatus{}
	}
	if loop.Status.Verify.DyingCheck == running {
		// The same check is still the running one: the durable record is already
		// set. Do not refresh the tail here (a check that prints every reconcile
		// would otherwise rewrite status — and re-requeue — without bound).
		return false
	}
	loop.Status.Verify.DyingCheck = running
	loop.Status.Verify.DyingCheckTail = r.readVerifyPodLog(ctx, pod, running)
	return true
}

// verifyJobOutcome reads the verify Job pod's init container exit codes and
// maps them to a Verifying outcome (B3):
//
//   - no pod / no init statuses: no evidence yet (the Job is still starting)
//     -> (noDecision, true [requeue]).
//   - tamper init not terminated: no evidence yet -> (noDecision, true).
//   - tamper exit != 0: TamperedVerify (terminal, B2) -> the caller sets
//     Failed. This mapping IS the tamper decision: it reads the pod's own
//     terminated tamper init (operator-only evidence), and the pod is bound to
//     the current verify Job by UID (readVerifyJobPod), so neither a status
//     write nor a previous attempt's pod can decide it. F83c removed the
//     second, status-driven gate that used to sit beside it.
//   - all check inits terminated with exit 0: Succeeded.
//   - a check init terminated with exit != 0: iterate (back to Implementing,
//     iteration+1) — unless the iteration cap is hit (then Failed).
//   - a check init NOT terminated (because a prior init failed): treat as
//     "did not run" (I14 NotRun) — the first non-zero init is the failure.
//
// Returns (outcome, requeue). outcome is one of: verifyNoDecision,
// verifySucceeded, verifyIterate, verifyTampered.
const (
	verifyNoDecision = iota
	verifySucceeded
	verifyIterate
	verifyTampered
	// verifyInfraFailed: the verify Job died BEFORE the evidence inits ran —
	// the Job condition is Failed with no check container ever terminating, or
	// a trusted init (clone-base / import-agent) terminated non-zero. A Failed
	// Job otherwise wedges the Loop in Verifying forever (I65: the Job goes
	// Failed at the backoffLimit, nothing decides, the Loop never leaves
	// Verifying). It is an INFRA failure (a DNS flake, a missing PVC, a broken
	// fetch — the P2h G2 run: clone-base exit 128 on a transient kind DNS
	// timeout), not the agent's work: the caller recreates the Job a bounded
	// number of times (status.verifyInfraAttempts), then fails the Loop with
	// the distinct VerifyInfraFailed reason.
	verifyInfraFailed
	// verifyNotDescendant: the import-agent init refused the pinned commit
	// because it is not a descendant of baseCommit (F43). Terminal, like
	// tamper: the pin is the agent's claim and cannot be an honest one.
	verifyNotDescendant
	// verifySubverted (F60, D17.1): the canary init detected in-process
	// subversion — the test binary ignored the forced t.Fatal (exited 0 despite
	// the generated test failing, the round-8 os.Exit(0) probe). Terminal, like
	// tamper: the agent's own code made the test binary dishonest, so no check
	// can be trusted. The Loop is Failed with reason SubvertedVerify.
	verifySubverted
	// verifyTestsRemoved (F94a): the canary init exited 46 — HEAD has no
	// *_test.go and the BASE commit had tests, so the agent removed every
	// test (go test would pass vacuously). Terminal, like tamper/subverted:
	// the agent's own commit made the evidence dishonest, so no check is
	// trustworthy and no new verify Job is created (a re-run would import the
	// same pin). The Loop is Failed with reason TestsRemoved.
	verifyTestsRemoved
	// verifyCanaryUnavailable (F94c): the canary init exited 44 — the canary
	// is unavailable (no go toolchain, every package skipped, or the base
	// commit's tree unreadable — the script fails closed with 44 rather than
	// reading a git failure as "no tests"). It is an INFRA failure (bounded
	// retry, then Failed:VerifyInfraFailed), not a decision and not a
	// forever-hold: the F60 one-shot no-decision path that held a testless
	// repo at Verifying forever is gone.
	verifyCanaryUnavailable
	// verifyToolchainMismatch (T-32, ADR-0015): the canary init exited 47 —
	// a tested package's go.mod (or its `toolchain` directive) requires a Go
	// NEWER than the verify image's own toolchain, by the canary's file-read
	// check. DETERMINISTIC (the F65 digest-pinned verify image is immutable
	// and the go.mod is the agent's committed pin: both inputs are fixed
	// across retries, so a retry is provably futile — unlike the
	// non-deterministic infra failures) and NON-SUBVERSION (a module that
	// cannot load is not a module that hid its tests — the I49-class misread
	// the ADR rules out: pre-T-32 this exact signature ended in
	// SubvertedVerify, the T-29 kind run r3). Terminal, like
	// verifySubverted/verifyTestsRemoved: no requeue, no new verify Job; the
	// Loop is Failed with the distinct VerifyToolchainMismatch reason, naming
	// both versions and the fix (R26 I90: name the cause).
	verifyToolchainMismatch
)

// verifyOutcome reads the pod's init statuses and returns the outcome. A
// verifyIterate carries the failing container's name and exit code (the
// operator records them into status.progress so the next Implementing
// prompt can include the failure): the failing acceptance check ('check-k')
// or, when the I47 artifact check fires (an ADDED file in the verified
// commit is a build artifact), 'artifact' itself (the progress then reads
// 'check-failed: artifact (exit 1)'; the offending paths are in the pod's
// terminated message — the operator's evidence).
//
// I65: a trusted init (clone-base / import-agent) that TERMINATED non-zero is
// an infra failure (verifyInfraFailed, naming the failed container) — the
// checks never ran, so the failure says nothing about the agent's work. A
// trusted init that is still Running or Waiting is NOT a failure (the I49
// norm): no decision, requeue. A Job that went Failed (batch condition) with
// no check ever terminating is an infra failure too (the caller decides the
// bounded retry), even when the pod's statuses alone do not explain the
// failure (e.g. the pod was evicted or OOM-killed between the init and the
// evidence). A Job the batch controller failed on its activeDeadlineSeconds
// (F53) is an infra failure too, decided BEFORE the per-init walk and whatever
// the init statuses still say.
func verifyOutcome(pod *corev1.Pod, checkCount int, jobFailed bool, deadlineExceeded bool) (int, bool, string, int32, bool) {
	// F53: a Job the batch controller already failed on its deadline can never
	// produce evidence, whatever stale Waiting/Running state the pod read still
	// shows (the read can race the kill), and even when the pod is already gone.
	// This is not an I49 violation — the Job's own terminal condition is the fact
	// that it is not in progress. It sits above the pod==nil branch so the
	// decision does not depend on the caller also reporting jobFailed.
	if deadlineExceeded {
		return verifyInfraFailed, false, "", 0, false
	}
	if pod == nil {
		// No pod at all: no decision yet unless the Job itself is Failed
		// (a failed Job whose pod is gone — evicted, garbage-collected — is
		// still a decision: the evidence was never produced).
		if jobFailed {
			return verifyInfraFailed, false, "", 0, false
		}
		return verifyNoDecision, true, "", 0, false
	}
	// I65: the trusted inits (clone-base, import-agent) run BEFORE the evidence
	// inits. Their decision is read by trustedInitDecision (F60-lint: extracted
	// here to keep this function inside the gocyclo budget): a terminated
	// non-zero trusted init is an infra failure naming the failed container —
	// the checks never ran; a trusted init still Running or Waiting is PENDING
	// (no decision, requeue — the I49 norm: in-progress is never a failure).
	if d := trustedInitDecision(pod); d != nil {
		return d.outcome, d.requeue, d.container, d.exitCode, false
	}
	// The evidence gates are walked in evidence order (tamper -> artifact ->
	// canary -> checks); each helper returns the decision for its own gate
	// only, and nil when the gate is not in force yet or has not finished
	// (F60-lint: extracted from this function, same order, same decisions).
	// The evidence gates are walked in evidence order (tamper -> artifact ->
	// canary -> checks); each helper returns the decision for its own gate
	// only, and a nil when the gate is not in force yet (absent from the
	// pod's status) so the caller falls through to the next gate (F60-lint:
	// extracted from this function, same order, same decisions).
	if d := tamperGateDecision(pod); d != nil {
		return d.outcome, d.requeue, d.container, d.exitCode, false
	}
	if d := artifactGateDecision(pod); d != nil {
		return d.outcome, d.requeue, d.container, d.exitCode, false
	}
	// F60 (D17.1): the canary runs BETWEEN artifact and check-0 (tamper ->
	// artifact -> canary -> checks). Tamper and artifact are clean at this
	// point, so the canary is the next gate. A canary still Running/Waiting is
	// PENDING (no decision, requeue — the I49 norm, exactly like the tamper /
	// artifact gates above); a canary absent from the pod's status (a pre-F60
	// legacy pod, or a test fixture that plants the old init set) is not in
	// force, so fall through to the checks (the pre-F60 decision path).
	// The canary gate returns (decision, skipped): a nil decision with skipped=true
	// means the canary exited 0 with the skip marker — the walk continues to the
	// checks (exactly as a healthy exit 0 does), and the skip flag is carried
	// by a local variable (F94 s5: per call, not a package global).
	canaryDecision, canarySkipped := canaryGateDecision(pod)
	if canaryDecision != nil {
		return canaryDecision.outcome, canaryDecision.requeue, canaryDecision.container, canaryDecision.exitCode, false
	}
	// Tamper clean + artifact clean + canary healthy (or absent): read the
	// check inits (check-0 .. check-<checkCount-1). A decision from the check
	// gate carries the canary skip flag when the canary self-reported a skip
	// (exit 0 + marker), so applyVerifyOutcome records CanarySkipped once the
	// check decision is final.
	if d := checkGateDecision(pod, checkCount); d != nil {
		return d.outcome, d.requeue, d.container, d.exitCode, canarySkipped
	}
	// No decision from the check gate (not in force — the pod lacks the check
	// status): the checks never produced evidence on this read. The canary may
	// still have self-reported a skip (exit 0 + marker), so that skip is not
	// lost with the walk: report it on the no-decision requeue.
	if cd2, _ := canaryGateDecision(pod); cd2 != nil {
		return verifyNoDecision, true, cd2.container, cd2.exitCode, canarySkipped
	}
	return verifyNoDecision, true, "", 0, canarySkipped
}

// verifyCheckResult is one acceptance check's read from the pod's init statuses.
// It exists so verifyOutcome's check scan stays inside the gocyclo budget
// (R42: the scan plus the F58 OOM read put verifyOutcome at 31, over the 30
// limit): the search for the container is mechanical, the decision is not.
type verifyCheckResult struct {
	// found means the pod status HAS a status for this check container (a
	// malformed Job can have fewer inits than the Loop declares). No status is
	// no evidence, not a pass.
	found bool
	// terminated means the container has terminated (a nil Terminated is still
	// running or waiting: in progress, never a failure — I49/S5a).
	terminated bool
	// code is the kubelet-recorded exit code (meaningful only when terminated).
	code int32
	// oom is the kubelet's OOMKilled reason (F58): the code alone cannot tell
	// an out-of-memory kill (137 = SIGKILL in both) from a check that killed
	// itself.
	oom bool
	// message is the kubelet-recorded termination message (F94 s4): the
	// canary's skip marker rides here via its TERMINATION_MESSAGE_PATH env
	// (the canary writes verifyCanarySkipMarker to the termination file when
	// the repo has no *_test.go at the base or verified commit and exits 0).
	// Meaningful only when terminated; read ONLY on exit 0 (a non-zero exit
	// keeps its own meaning — a marker in a non-zero exit's message is
	// ignored).
	message string
}

// readVerifyCheck reads the named check container's status from the pod.
func readVerifyCheck(pod *corev1.Pod, name string) verifyCheckResult {
	for j := range pod.Status.InitContainerStatuses {
		ics := &pod.Status.InitContainerStatuses[j]
		if ics.Name != name {
			continue
		}
		if ics.State.Terminated == nil {
			return verifyCheckResult{found: true}
		}
		return verifyCheckResult{
			found:      true,
			terminated: true,
			code:       ics.State.Terminated.ExitCode,
			oom:        ics.State.Terminated.Reason == tamperOOMKilledReason,
			message:    ics.State.Terminated.Message,
		}
	}
	return verifyCheckResult{}
}

// readVerifyCanary reads the canary init's status from the pod (F60, D17.1).
// It is mechanically identical to readVerifyCheck (same verifyCheckResult
// shape) but reads the canary by its own name (verifyCanaryInit). The canary
// is an init whose exit CODE is the evidence (43/44/45/0), exactly like the
// tamper / artifact gates.
func readVerifyCanary(pod *corev1.Pod) verifyCheckResult {
	return readVerifyCheck(pod, verifyCanaryInit)
}

// verifyIteratedReason is the stable Event reason the operator emits when a
// failing acceptance check sends the Loop back to Implementing (the
// Verifying -> Implementing iterate). It is distinct from phaseAdvancedReason
// (PhaseAdvanced) so the event stream reads correctly: an iterate is not a
// forward advance. The message carries the from/to phases + the failing
// check and its exit code.
const verifyIteratedReason = "PhaseIterated"

// MaxIterationsExceededReason is the Failed condition reason recorded when
// the iteration cap (spec.loop.maxIterations, default 3 when unset) is hit:
// a verify check failed on the last allowed iteration, so the Loop is Failed
// instead of iterating again (S5a hot-loop guard — without a cap a failing
// check would re-enter Implementing and re-verify forever).
const MaxIterationsExceededReason = "MaxIterationsExceeded"

// defaultMaxIterations is the cap when spec.loop.maxIterations is unset
// (the CRD default is 10; this constant covers bare reconcilers/Loops that
// were constructed without the CRD defaulting, and documents the S5a MVP
// cap the handoff specifies: 3 cycles).
const defaultMaxIterations = 3

// recordTamperEvidence (F83) copies the current verify Job pod's tamper-init
// status into status.verify: TamperExitCode is non-nil only when the tamper
// container has TERMINATED (nil while Waiting/Running, never clean by
// default), and VerifiedCommit is the operator's current pin that the
// evidence names. It records the TAMPER container's own code, never the
// failing check's or a trusted init's (a clone failure recorded as a tamper
// code would flip the Loop to TamperedVerify instead of retrying). Level-based:
// every reconcile re-derives both, so a retried Job whose tamper is still
// running clears the previous attempt's code. The pod is the current Job's pod
// (readVerifyJobPod filters by Job UID); nil pod means no evidence. It
// returns whether status changed.
func recordTamperEvidence(loop *coxv1alpha1.Loop, pod *corev1.Pod, job *batchv1.Job) bool {
	if loop.Status.Verify == nil {
		loop.Status.Verify = &coxv1alpha1.VerifyStatus{}
	}
	v := loop.Status.Verify
	commit := ""
	if loop.Status.CurrentVerify != nil {
		commit = loop.Status.CurrentVerify.VerifiedCommit
	}
	jobUID := ""
	if job != nil {
		jobUID = string(job.UID)
	}
	var code *int32
	if pod != nil {
		for i := range pod.Status.InitContainerStatuses {
			ics := &pod.Status.InitContainerStatuses[i]
			if ics.Name == verifyTamperInit && ics.State.Terminated != nil {
				c := ics.State.Terminated.ExitCode
				code = &c
				break
			}
		}
	}
	changed := false
	if (v.TamperExitCode == nil) != (code == nil) ||
		(v.TamperExitCode != nil && *v.TamperExitCode != *code) {
		v.TamperExitCode = code
		changed = true
	}
	if v.VerifiedCommit != commit {
		v.VerifiedCommit = commit
		changed = true
	}
	if v.TamperJobUID != jobUID {
		v.TamperJobUID = jobUID
		changed = true
	}
	return changed
}

// clearTamperRecord drops the per-pin tamper record (F83d, P3-5): the tamper
// exit code, the pin it was measured at, the Job UID that produced it, and
// the check outputs recorded for that pin (T-73).
//
// Call it wherever the PIN goes away — the pin advance into Verifying (a new
// verifiedCommit) and the iterate/re-plan (CurrentVerify = nil, the next run
// re-pins). The record is joined to the pin, and the delivered-PR-body
// renderer reads it with no pin guard (loop_deliver_description.go), so a
// record left behind speaks for a pin the run never had. The iterate is the
// boundary that matters most: that is where the NEXT Implementing run starts,
// and it runs the whole way to the next advance before this record could
// otherwise be replaced.
//
// It deliberately keeps Iteration and LastCheckResults (the checkpoint step
// keys off the recorded iteration, loop_checkpoint.go) and the infra counters
// (their own per-pin reset lives beside the pin advance).
func clearTamperRecord(v *coxv1alpha1.VerifyStatus) {
	if v == nil {
		return
	}
	v.TamperExitCode = nil
	v.VerifiedCommit = ""
	v.TamperJobUID = ""
	v.CheckOutputs = nil
}

// applyVerifyOutcome maps a verifyOutcome to a phase transition (B3). It
// returns changed (the Loop's status was mutated). The caller runs it every
// reconcile at Verifying (it is the check/iterate/Succeeded path AND the
// tamper verdict: verifyOutcome reads the pod and this function acts on it).
//
// A non-zero check (verifyIterate) sends the Loop BACK to Implementing with
// the iteration incremented (the runner's iteration scoping then does new
// model work against the failing check). It does NOT create a new verify
// Job: a new Job is created only when a NEW verifiedCommit is pinned at the
// next Implementing -> Verifying advance (the pin is cleared here, so
// ensureVerifyJob holds until the re-advance). The failing check's name and
// exit code are recorded into status.progress (the runner's implementing
// prompt can include them in the next iteration's model work). The
// maxIterations cap bounds the iterate: when the increment would exceed it,
// the Loop is Failed:MaxIterationsExceeded instead of iterating.
func (r *LoopReconciler) applyVerifyOutcome(ctx context.Context, loop *coxv1alpha1.Loop) (bool, bool) {
	if loop.Status.Phase != coxv1alpha1.LoopPhaseVerifying || loopHeldAfterVerify(loop) {
		// P5f: a Loop held for delivery has already passed verify.
		return false, false
	}
	pod, job, err := r.readVerifyJobPod(ctx, loop)
	if err != nil {
		logf.FromContext(ctx).Error(err, "verify pod read failed; requeueing", "loop", loop.Name)
		return true, true
	}
	// F83b: a Job with our name that is not THIS Loop's is never evidence and
	// never a reason to act: creating a Job is enough to reach the name, so a
	// verdict taken from one would be forgeable by anyone with Job create in
	// the namespace. Surface it (R26 I90) and decide nothing.
	if foreignVerifyJob(job, loop) {
		r.surfaceForeignVerifyJob(ctx, loop)
		return false, true
	}
	// T-80: a Job being deleted (a rollback stops it) is stale evidence.
	if job != nil && job.DeletionTimestamp != nil {
		return false, true
	}
	// I65: the Job's batch condition is the Job-level failure evidence the pod
	// statuses alone may not carry (a Failed Job can have a pod whose init
	// statuses do not explain the failure — evicted, OOM-killed between the
	// init and the evidence, or the pod is already gone). A Failed Job with
	// no check evidence is an infra failure, not the agent's work. F83b: the
	// condition is read from the SAME Job snapshot the pod was bound to.
	jobFailed := isJobFailed(job)
	// F53: the deadline kill is a decision of its own (see verifyOutcome).
	deadlineExceeded := verifyJobDeadlineExceeded(job)
	// F83: record the tamper evidence (the tamper init's exit code once it has
	// TERMINATED, the pin it names, and the UID of the Job whose pod produced
	// it) BEFORE the decision, so it is also persisted while the checks are
	// still running.
	evidenceChanged := recordTamperEvidence(loop, pod, job)
	evidenceChanged = r.recordScanEvidence(loop, pod) || evidenceChanged
	checkCount := len(loop.Spec.Verify.AcceptanceChecks)
	outcome, requeue, failedCheck, checkExitCode, canarySkipped := verifyOutcome(pod, checkCount, jobFailed, deadlineExceeded)
	if requeue {
		// T-90 (AC1): while the checks are still running the pod is alive —
		// durably record which check is running (and its tail) so the cause
		// survives the pod's deletion if the Job's deadline kill removes it
		// before the operator's decision read. Best effort: it never blocks the
		// requeue and never changes the decision.
		evidenceChanged = r.recordDyingCheck(ctx, loop, pod) || evidenceChanged
		return evidenceChanged, true
	}
	// Record the completed verify outcome in status.verify (the operator's
	// own record of the verify result). The checkpoint step keys off this
	// record (status.verify.iteration) to ensure the checkpoint for the
	// completed verify is taken (level-based: retried on every reconcile if
	// the checkpoint is not yet recorded). The Milestone flag is derived from
	// lastCheckResults (all exit codes are 0 = the verify passed).
	if loop.Status.Verify == nil {
		loop.Status.Verify = &coxv1alpha1.VerifyStatus{}
	}
	iter := int32(loop.Status.Iteration)
	loop.Status.Verify.Iteration = &iter
	// Record the check exit codes (one per acceptance check, in order).
	// A check that did not run (the pod status lacks it) is recorded as -1
	// as a sentinel (the API server rejects nil). recordCheckResults was
	// extracted from this function (F60-lint: the nested found/notRun
	// branches added complexity).
	recordCheckResults(pod, loop, checkCount)
	// T-73: the outputs are evidence for a PASS only; written in the same
	// status write as the pin and iteration above.
	loop.Status.Verify.CheckOutputs = nil
	// F94 s4/s5: the canary RAN (preset go) and self-reported a skip (exit 0 +
	// the skip marker in its termination message — the repo has no *_test.go
	// at the base or verified commit). Record CanarySkipped=True with the
	// NoTestsInRepo reason so the skip is visible to `kubectl cox describe`
	// (the I90 surface, the same condition preset none records at Job
	// creation); the decision itself is unchanged — exit 0 already proceeded
	// to the acceptance checks (see the SPOOF LIMIT on canaryGateDecision).
	// The skip rides on the decision (canarySkipped), per call, so a retried
	// Job whose canary did not skip cannot inherit a stale skip from a
	// previous attempt's reconcile.
	if canarySkipped {
		setCondition(loop, CanarySkippedCondition, metav1.ConditionTrue,
			NoTestsInRepoReason,
			"the verify canary was skipped: the repository has no *_test.go at the base or verified commit; the acceptance checks ran without the Go negative control")
	}
	// B5a: bumpVerifyResult is called for every verify outcome decision.
	bumpVerifyResult(outcome)
	switch outcome {
	case verifySucceeded:
		// F60-lint: the case body moved verbatim to applyVerifySucceeded to
		// keep this function inside the gocyclo budget.
		r.recordCheckOutputs(loop, pod, checkCount)
		return r.applyVerifySucceeded(loop)
	case verifyInfraFailed:
		// I65: the verify infrastructure failed (a trusted init died, or the
		// Job went Failed with no check evidence) BEFORE the evidence ran. The
		// failure says nothing about the agent's work, so it must not burn an
		// iteration (no Verifying -> Implementing iterate). The operator
		// recreates the Job a bounded number of times (status.verify
		// .infraAttempts, the verifyInfraRetries cap — the retry is a NEW Job
		// with a fresh name, the B3b pattern: the operator never mutates a
		// running Job); when the bound is exhausted the Loop is Failed with the
		// distinct VerifyInfraFailed reason (a Warning Event on the final
		// failure and per retry, so the wedge that I65 fixes is observable).
		return r.applyVerifyInfraFailure(ctx, loop, pod, job, failedCheck, checkExitCode, deadlineExceeded)
	case verifyIterate:
		// F60-lint: the case body (stall gate, maxIterations cap, the
		// Implement/Plan destination split) moved verbatim to
		// applyVerifyIterate to keep this function inside the gocyclo budget.
		return r.applyVerifyIterate(ctx, loop, pod, failedCheck, checkExitCode)
	case verifyNotDescendant:
		// F43: the pinned commit does not descend from baseCommit. Terminal and
		// distinct from TamperedVerify / VerifyInfraFailed (no retry: a re-run
		// would import the same pin). F60-lint: the case body moved verbatim
		// to applyVerifyNotDescendant.
		return r.applyVerifyNotDescendant(loop)
	case verifyTampered:
		// The tamper verdict: verifyOutcome read the pod's tamper init (the
		// operator-only evidence), and this is the terminal decision. There is
		// no other reader of status.verify.tamperExitCode that decides a Loop
		// (F83c deleted the status-driven gate); a nil code is no decision, not
		// clean. F60-lint: the case body moved verbatim to applyVerifyTampered.
		return r.applyVerifyTampered(loop)
	case verifySubverted:
		// F60 (D17.1): the canary detected in-process subversion — the test
		// binary ignored the forced t.Fatal (exit 43, the round-8 os.Exit(0)
		// probe). Terminal, like TamperedVerify: the agent's own code made the
		// test binary dishonest, so no acceptance check is trustworthy. Fail the
		// Loop with the distinct SubvertedVerify reason; no new verify Job is
		// created (a re-run would import the same subverted commit).
		// F60-lint: the case body moved verbatim to applyVerifySubverted.
		return r.applyVerifySubverted(loop)
	case verifyTestsRemoved:
		// F94a: the canary exited 46 — HEAD has no *_test.go and the base
		// commit HAD tests: the agent removed every test. Terminal, like
		// SubvertedVerify: the agent's own commit made the evidence dishonest,
		// so no acceptance check is trustworthy. Fail the Loop with the
		// distinct TestsRemoved reason; no new verify Job is created (a re-run
		// would import the same pin).
		return r.applyVerifyTestsRemoved(loop)
	case verifyToolchainMismatch:
		// T-32 (ADR-0015): the canary exited 47 — a tested package's go.mod
		// requires a NEWER Go than the verify toolchain. Terminal, like
		// SubvertedVerify (both inputs are fixed across retries), but NON-
		// SUBVERSION: the outcome is VerifyToolchainMismatch, never
		// SubvertedVerify (the I49-class misread the ADR rules out).
		return r.applyVerifyToolchainMismatch(loop, pod)
	case verifyCanaryUnavailable:
		// F94c: the canary exited 44 — unavailable (no go toolchain, every
		// package skipped, or the base tree unreadable). It is an INFRA
		// failure: the bounded-retry path (status.verify.infraAttempts, the
		// verifyInfraRetries cap, then Failed:VerifyInfraFailed) — a permanent
		// 44 ends in Failed after the bound instead of holding Verifying
		// forever.
		return r.applyVerifyInfraFailure(ctx, loop, pod, job, failedCheck, checkExitCode, deadlineExceeded)
	}
	return false, false
}

// B5a: bumpVerifyResult bumps the verify-results metric for a verify outcome
// decision. pass = verifySucceeded, fail = verifyIterate + verifyTampered +
// the agent's own dishonest evidence (verifyNotDescendant, verifySubverted,
// verifyTestsRemoved), infra = verifyInfraFailed + verifyToolchainMismatch
// (T-32, ADR-0015: the mismatch is operator drift — the F65 digest-pinned
// verify image vs the runner's toolchain — not the agent's work, so it
// never dents the pass rate). This is the numerator/denominator for the
// verify pass rate (pass / (pass + fail), computed in PromQL).
func bumpVerifyResult(outcome int) {
	switch outcome {
	case verifySucceeded:
		verifyResultsTotal.WithLabelValues("pass").Inc()
	case verifyIterate, verifyTampered, verifyNotDescendant, verifySubverted, verifyTestsRemoved:
		verifyResultsTotal.WithLabelValues("fail").Inc()
	case verifyInfraFailed, verifyToolchainMismatch:
		verifyResultsTotal.WithLabelValues("infra").Inc()
		// verifyCanaryUnavailable is an infra failure (F94c: bounded retry,
		// then Failed) — it enters the ratio via verifyInfraFailed.
	}
}

// B5a: bumpLoopCompletion bumps the loops-completed counter and clears the
// active gauge on a terminal phase transition. result is "succeeded" or
// "failed"; reason is the specific reason (verify_passed, max_iterations,
// stalled, tampered, verify_infra). prevPhase is the phase the Loop was in
// before the terminal transition (typically Verifying).
func bumpLoopCompletion(result, reason string) {
	loopsCompletedTotal.WithLabelValues(result, reason).Inc()
	// B5a: loops_active is now a custom Collector (loops_active_collector.go)
	// that counts from the cache at scrape time. No manual gauge maintenance.
}

// B5a: bumpIteration bumps the loop-iterations counter on an iteration
// increment (the iterate and re-plan paths in applyVerifyOutcome).
func bumpIteration() {
	loopIterationsTotal.Inc()
}

// emitVerifyReplanEvent (OS5, B4) emits the distinct Event for a verify
// re-plan (Verifying -> Planning). It is emitted at the moment of the
// transition — before status.phase is mutated — so the message carries the
// ACTUAL previous phase (Verifying), never a stale phase. Best-effort like
// emitVerifyIteratedEvent: a nil Recorder (most envtests) skips it; a failed
// Event never blocks the reconcile.
func (r *LoopReconciler) emitVerifyReplanEvent(loop *coxv1alpha1.Loop, from coxv1alpha1.LoopPhase, failedCheck string, checkExitCode int32, nextIter int) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(loop, corev1.EventTypeNormal, verifyReplanEventReason,
		"phase advanced %s -> %s (iteration %d, %s exit %d; re-plan)",
		from, loop.Status.Phase, nextIter, failedCheck, checkExitCode)
}

// verifyReplanEventReason is the stable Event reason the operator emits when a
// verify failure triggers a re-plan (B4, PLAN-BETA / PLAN.md Phase 6
// remainder): Verifying -> Planning (onVerifyFail=Plan). It is distinct from
// verifyIteratedReason (PhaseIterated, Verifying -> Implementing) so the
// re-plan is observable as a distinct transition in the Event trail.
const verifyReplanEventReason = "PhaseReplanned"

// verifyFailureSummary builds the operator's DURABLE summary of a failed
// verify check (B4, PLAN-BETA / PLAN.md Phase 6 remainder). It names the
// failing check, its exit code, and (when readable) the check's raw output
// tail — reusing the readCheckOutputSeam the stall gate already read (no
// second read of the terminationMessage). The summary is the operator's own
// evidence (the verify Job pod's exit code + the check's terminationMessage),
// not a runner claim. It is made DURABLE on status.verify.lastFailureSummary
// so it survives to the phase-init (which reads the Loop AFTER the reconcile
// that set it) and feeds the next planning prompt via the B3 plan-feedback
// channel (.coxswain/plan-feedback). The output tail is capped at 2KB (the
// plan-feedback file is written by the phase-init binary; a huge output would
// bloat that file and the planning prompt, which has a cap — the model does
// not need the full log, just the tail that explains the failure).
const verifyFailureSummaryTailCap = 2048

// clearLastFailureSummary clears the durable failure summary (B4). It is
// called when the failure is resolved: the verify passes (the failure is
// fixed), the plan is approved (the re-plan is consumed), or the plan is
// rejected (the rejection reason takes over as the planning feedback). A
// stale summary must not leak into a later planning prompt (the reviewer's
// P1: after one failed verify, every later plan got the stale summary and a
// later cox reject reason was ignored).
func clearLastFailureSummary(loop *coxv1alpha1.Loop) {
	if loop.Status.Verify != nil {
		loop.Status.Verify.LastFailureSummary = ""
	}
}

func verifyFailureSummary(pod *corev1.Pod, failedCheck string, checkExitCode int32) string {
	s := fmt.Sprintf("verify check %s failed (exit %d)", failedCheck, checkExitCode)
	// Best-effort read of the check's raw output tail (the terminationMessage
	// the stall gate already read). A read error or an absent message means
	// the check produced no output (or the pod is gone) — the summary still
	// names the check and exit code (the operator's own evidence).
	if pod != nil {
		for i := range pod.Status.InitContainerStatuses {
			ics := &pod.Status.InitContainerStatuses[i]
			if ics.Name != failedCheck {
				continue
			}
			if t := ics.State.Terminated; t != nil && t.Message != "" {
				msg := t.Message
				if len(msg) > verifyFailureSummaryTailCap {
					msg = msg[len(msg)-verifyFailureSummaryTailCap:]
				}
				return s + "\n\ncheck output tail:\n" + msg
			}
			break
		}
	}
	return s
}

// setLastCheckFailure records, or with "" clears, the failure the next
// Implementing run is told about (T-119).
func setLastCheckFailure(loop *coxv1alpha1.Loop, text string) {
	if loop.Status.Verify == nil {
		if text == "" {
			return
		}
		loop.Status.Verify = &coxv1alpha1.VerifyStatus{}
	}
	loop.Status.Verify.LastCheckFailure = text
}

// checkFailureText is what the next Implementing run is told about a failed
// verify step (T-119): the check's command, its exit code and the end of its
// output. The command and not the check-<k> name, because the prompt's own list
// of checks counts from 1. The artifact step is the operator's, so it has a
// name and no command.
func (r *LoopReconciler) checkFailureText(loop *coxv1alpha1.Loop, pod *corev1.Pod, failedCheck string, exitCode int32) string {
	what := "Operator step: " + failedCheck
	for i, command := range loop.Spec.Verify.AcceptanceChecks {
		if failedCheck == fmt.Sprintf("check-%d", i) {
			what = "Check command:\n" + command
			break
		}
	}
	text := fmt.Sprintf("%s\nExit code: %d\n", what, exitCode)
	output, _ := r.readCheckOutputSeam(pod, failedCheck)
	if output == "" {
		return text + "Output: none\n"
	}
	return text + fmt.Sprintf("Output (the end, at most %d bytes):\n", verifyFailureSummaryTailCap) +
		lastBytes(output, verifyFailureSummaryTailCap)
}

// lastBytes returns at most the last n bytes of s, without splitting a UTF-8
// rune.
func lastBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	for s != "" && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}

// emitVerifyIteratedEvent (OS5, S5a) emits the distinct Event for a verify
// iterate (Verifying -> Implementing). It is emitted at the moment of the
// transition — before status.phase is mutated — so the message carries the
// ACTUAL previous phase (Verifying), never a stale phase. Best-effort like
// emitPhaseAdvancedEvent: a nil Recorder (most envtests) skips it; a failed
// Event never blocks the reconcile.
func (r *LoopReconciler) emitVerifyIteratedEvent(loop *coxv1alpha1.Loop, from coxv1alpha1.LoopPhase, failedCheck string, checkExitCode int32, nextIter int) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(loop, corev1.EventTypeNormal, verifyIteratedReason,
		"phase advanced %s -> %s (iteration %d, %s exit %d)",
		from, loop.Status.Phase, nextIter, failedCheck, checkExitCode)
}

// I65: the bounded verify-infrastructure retry. A verify Job that failed
// BEFORE the evidence inits (a trusted init non-zero, or a Failed Job with no
// check run) is an infra failure — a transient kind DNS flake is the P2h G2
// example (clone-base exit 128), not the agent's work. The operator retries
// by recreating the Job a bounded number of times (the retry is a NEW Job
// with a fresh name, the B3b pattern: the operator never mutates a running
// Job); an exhausted bound fails the Loop with the distinct
// VerifyInfraFailed reason. The attempt count rides status.verify.infraAttempts
// (it survives the pin clear — it is per-verified-commit evidence binding,
// exactly like tamperExitCode and lastCheckResults), and a Warning Event is
// emitted per retry and on the final failure, so the wedge I65 fixes is
// observable.
const (
	// verifyInfraRetries is the bounded retry count for a verify infra
	// failure: 1 original attempt + 2 recreations = 3 total runs before the
	// Loop is Failed:VerifyInfraFailed. The bound keeps a persistently broken
	// clone (an unreachable repo, a bad baseCommit) from recreating the Job
	// forever, and the recreate does not burn a maxIterations iteration
	// (an infra failure says nothing about the agent's work).
	verifyInfraRetries = 2
	// VerifyJobActiveDeadlineDefault is the shipped default of the verify
	// Job's activeDeadlineSeconds (F53, ADR-0005 D12/D17:
	// "activeDeadlineSeconds set"; T-90 AC2: configurable via
	// --verify-deadline-seconds, exported so cmd advertises the same value).
	// Every other decision path needs the Job to FAIL — the I65 infra retry
	// fires on JobFailed, the stall gate reads a failing check's output, and
	// verifyOutcome makes no decision while an init is still running (I49).
	// A check that never terminates (a `go test` on a deadlocked test, a
	// fetch on a half-open connection, a toolchain image pull that never
	// completes) would otherwise hold the Loop in Verifying for ever with no
	// condition, no Event and no bound.
	// T-90 (measured basis): the old 900s was tight for a cold
	// download+build+test — T-89: five hermes verify cases died on it
	// mid-check, and the `go build` alone took 142s on an IDLE host (which
	// left no margin for node contention plus go test). 1800s gives the cold
	// build+test real headroom and bounds the worst case at
	// (verifyInfraRetries+1) * 1800s = 90 minutes before
	// Failed:VerifyInfraFailed. A deployment that sizes its checks smaller
	// can lower the value with --verify-deadline-seconds. The two sibling
	// Jobs bound themselves with a constant too (deliver 600s, memory
	// writer 300s).
	VerifyJobActiveDeadlineDefault = int64(1800)
	// verifyInfraFailedReason is the Failed condition reason when the verify
	// infrastructure retries are exhausted (I65): distinct from
	// MaxIterationsExceeded (the agent's checks failed) and
	// TamperedVerify (a protected path changed) — an infra failure is none of
	// those.
	verifyInfraFailedReason = "VerifyInfraFailed"
	// verifyInfraRetryEventReason / verifyInfraFinalEventReason are the stable
	// Warning Event reasons for the infra retry and the final failure (P2g
	// auditability: every state change has an Event).
	verifyInfraRetryEventReason = "VerifyInfraRetry"
	verifyInfraFinalEventReason = "VerifyInfraFailed"
)

// isJobFailed reports whether the Job's batch conditions say it has Failed
// (the Job-level failure evidence the pod statuses alone may not carry — I65).
// F83b: it is a pure read of the SAME Job snapshot readVerifyJobPod bound the
// pod to; it used to be a second Get, which could see a different Job.
func isJobFailed(job *batchv1.Job) bool {
	if job == nil {
		return false
	}
	c := jobCondition(job, batchv1.JobFailed)
	return c != nil && c.Status == corev1.ConditionTrue
}

// verifyJobDeadlineExceeded reports whether the Job's batch condition says the
// batch controller failed it on its activeDeadlineSeconds (F53). It is a pure
// read of the SAME Job snapshot readVerifyJobPod bound the pod to, like
// isJobFailed: the deadline kill is the Job's own terminal condition, so it is
// the "not in progress" fact the I49 rule asks for — a stale Waiting/Running
// init in the pod read that races the kill cannot mean "still working".
func verifyJobDeadlineExceeded(job *batchv1.Job) bool {
	if job == nil {
		return false
	}
	c := jobCondition(job, batchv1.JobFailed)
	return c != nil && c.Status == corev1.ConditionTrue && c.Reason == batchv1.JobReasonDeadlineExceeded
}

const (
	// verifyJobForeignEventReason (F83b) is the Warning Event reason when a Job
	// carrying the Loop's verify name is not the Loop's.
	verifyJobForeignEventReason = "VerifyJobForeign"
	// verifyJobForeignAnnotation is the operator-owned marker for that Event.
	// Its VALUE is the last Event's time (RFC3339), the F48f shape: a condition
	// that persists re-announces every verifyJobForeignQuiet instead of going
	// silent when the Event expires (--event-ttl, 1h).
	verifyJobForeignAnnotation = "coxswain.io/verify-job-foreign-notified"
	// verifyJobForeignQuiet is how long the marker above mutes a repeat Event.
	verifyJobForeignQuiet = 5 * time.Minute
)

// foreignVerifyJob reports whether an existing verify Job is NOT this Loop's
// (F83b). The operator's own Job is Loop-owned (SetControllerReference), so
// metav1.IsControlledBy is the test; the precedent for refusing a foreign
// object rather than taking it over is createOrUpdateKapt's guard (I42c).
func foreignVerifyJob(job *batchv1.Job, loop *coxv1alpha1.Loop) bool {
	return job != nil && !metav1.IsControlledBy(job, loop)
}

// surfaceForeignVerifyJob makes a foreign verify Job visible (R26 I90: a
// fallback must show its failure, never degrade silently): the Loop holds at
// Verifying with no decision, so without the Event the wedge would look like a
// stuck reconcile. Transition-gated by the shared quiet-window helper (F83f,
// markAndSurfaceQuietly) on the verifyJobForeignAnnotation marker (last-notified
// time), so a condition that persists re-announces once per
// verifyJobForeignQuiet. Best-effort: a failed patch never blocks the
// reconcile.
func (r *LoopReconciler) surfaceForeignVerifyJob(ctx context.Context, loop *coxv1alpha1.Loop) {
	logf.FromContext(ctx).Info("verify Job with this Loop's name is not owned by the Loop; refusing to adopt, delete or trust it",
		"loop", loop.Name, "job", verifyJobName(loop))
	r.markAndSurfaceQuietly(ctx, loop, quietMarker{
		key:    verifyJobForeignAnnotation,
		quiet:  verifyJobForeignQuiet,
		reason: verifyJobForeignEventReason,
		message: fmt.Sprintf("the Job %s is not owned by this Loop (ownerReference missing or names another object); refusing to adopt, delete or trust it",
			verifyJobName(loop)),
	})
}

// jobCondition returns the Job's batch condition of the given type (nil when
// absent). The Job conditions are the batch controller's Job-level evidence
// (JobFailed is the condition that fires when the backoffLimit is hit) — the
// pod statuses alone do not always explain a failed Job (the pod may be
// evicted or gone between the failure and the operator's read).
func jobCondition(job *batchv1.Job, t batchv1.JobConditionType) *batchv1.JobCondition {
	for i := range job.Status.Conditions {
		if job.Status.Conditions[i].Type == t {
			return &job.Status.Conditions[i]
		}
	}
	return nil
}

// verifyInfraFailureMessage builds the VerifyInfraRetry / VerifyInfraFailed
// message for the verify Job's infra failure (I65, F53, F83d, F58). It names
// whatever the operator can actually observe: the deadline, the failed
// container and the kubelet's own reason, and — for an OOM-killed check — the
// memory limit it hit and the field that raises it, so TROUBLESHOOTING has a
// target. It falls back to the Job-level failure (no container named) when the
// pod is gone or its statuses do not explain the failure (a Failed Job with no
// terminated init — the no-check-ran case).
//
// job is the SAME Job snapshot the decision was taken from; it is used only for
// the deadline arm, to name the value that actually killed the Job (pi3
// prereview-306 note 4).
//
// T-50: in the no-check-ran fallback (failedCheck == ""), when the Loop has a
// workspace repo the message names the repo host (the target of the failed
// operation) and points at the evidence — the trusted clone-base init fetches
// baseCommit from origin (the only container that touches credentials), so
// the git error is in the verify Job's pod log, and the resolution outcome
// for the host is in the per-Loop DNS forwarder's audit record. No cause
// claim. With no repo the message is byte-identical to the pre-T-50 text
// (spec AC4). The other arms (eviction, deadline, a named failed check)
// keep their pre-T-50 wording (spec out-of-scope).
func verifyInfraFailureMessage(pod *corev1.Pod, job *batchv1.Job, failedCheck string, checkExitCode int32, deadlineExceeded bool, loopName, repo string) string {
	// ADR-0013 (T-20): an evicted verify pod — the kubelet's own eviction,
	// whether for an emptyDir sizeLimit breach (the scratch bound) or node
	// pressure — means the run is INCOMPLETE: the containers' evidence may be
	// partial and a check that shows 0 may have exited before a later check
	// ran. It is checked before the deadline arm: when both are true, the
	// eviction is the more specific cause of death. The pod's status.message
	// carries the kubelet's own account (the evicted volume and its limit),
	// and the fix for a scratch-bound eviction is the spec field that raises
	// the bound.
	if podEvicted(pod) {
		return fmt.Sprintf("the verify pod was evicted (%s) — raise spec.verify.tmpSizeLimit if the eviction was a scratch sizeLimit breach — the run is incomplete and the verify infrastructure failed, not the agent's work", pod.Status.Message)
	}
	// F53: the deadline kill has no container-level evidence to report — the
	// Job stopped the pod, so name the deadline (and the configured value) so
	// the operator knows a check hung rather than that the agent's work failed.
	// The value comes from the JOB's own spec, not this build's default: a Job
	// created by an older build keeps the deadline it was created with, and
	// describing it with the current default would name a value that did not
	// kill it. The default is only the fallback for a Job snapshot that is
	// gone (a GC'd Job has no spec to read).
	if deadlineExceeded {
		deadlineSeconds := VerifyJobActiveDeadlineDefault
		if job != nil && job.Spec.ActiveDeadlineSeconds != nil {
			deadlineSeconds = *job.Spec.ActiveDeadlineSeconds
		}
		return fmt.Sprintf("the verify Job hit its activeDeadlineSeconds deadline (%ds) and was stopped before the acceptance checks completed — the check hung; the verify infrastructure failed, not the agent's work", deadlineSeconds)
	}
	if failedCheck == "" {
		// T-50: with a repo, name the workspace host (the target of the failed
		// operation) and point at the evidence — the trusted clone-base init
		// fetches baseCommit from origin (the only container that touches
		// credentials), so the git error is in the verify Job's pod log, and
		// the resolution outcome for the host is in the per-Loop DNS
		// forwarder's audit record. No cause claim: the host is named as the
		// target, never as something "unresolvable". With no repo the message
		// keeps its pre-T-50 text (spec AC4).
		if h := workspaceRepoHostClause(repo); h != "" {
			return "the verify Job" + h + " failed before the acceptance checks ran (no check init terminated; the Job condition is Failed); the git error is in the verify Job's pod log (the clone-base init fetches baseCommit from origin)" + workspaceRepoAuditPointer(loopName) + " — the verify infrastructure failed, not the agent's work"
		}
		return "the verify Job failed before the acceptance checks ran (no check init terminated; the Job condition is Failed) — the verify infrastructure failed, not the agent's work"
	}
	// F58: an OOM-killed check is the resource limit, and the remedy is a spec
	// field, so name both — the limit the kubelet enforced comes from the pod's
	// own container spec (the value as applied, not the Loop's request).
	if initTerminatedReason(pod, failedCheck) == tamperOOMKilledReason {
		if limit, ok := initMemoryLimit(pod, failedCheck); ok {
			if strings.HasPrefix(failedCheck, "check-") {
				return fmt.Sprintf("acceptance check %s was OOM-killed at its %s memory limit (exit %d) — raise spec.verify.resources.limits.memory if the check legitimately needs more; the verify infrastructure failed, not the agent's work", failedCheck, limit, checkExitCode)
			}
			return fmt.Sprintf("verify init %s was OOM-killed at its %s memory limit (exit %d) — the verify infrastructure failed, not the agent's work", failedCheck, limit, checkExitCode)
		}
	}
	// F83d: keep the kubelet's own reason in the message. F83c maps OOMKilled (and
	// an Evicted pod) to VerifyInfraFailed, and without the reason the operator
	// has to know that exit 137 means SIGKILL to tell an out-of-memory init from a
	// real failure. It helps every trusted init, not only tamper
	// (ContainerCannotRun on the import gains its reason too).
	if reason := initTerminatedReason(pod, failedCheck); reason != "" {
		// T-93 (AC1): the clone-base init also surfaces the git stderr it wrote to
		// its termination message (clipped), so the cause survives the pod's
		// deletion. Scoped to clone-base: the fence-wait and import-agent messages
		// keep their pre-T-93 shape (their termination messages are not git stderr
		// and are not surfaced here).
		if failedCheck == verifyCloneBaseInit {
			if m := t93ClipTerminationMessage(strings.TrimSpace(initTerminatedMessage(pod, failedCheck))); m != "" {
				return fmt.Sprintf("trusted verify init %s failed (exit %d, reason %s) before the acceptance checks ran; git fetch stderr: %s — the verify infrastructure failed, not the agent's work", failedCheck, checkExitCode, reason, m)
			}
		}
		return fmt.Sprintf("trusted verify init %s failed (exit %d, reason %s) before the acceptance checks ran — the verify infrastructure failed, not the agent's work", failedCheck, checkExitCode, reason)
	}
	return fmt.Sprintf("trusted verify init %s failed (exit %d) before the acceptance checks ran — the verify infrastructure failed, not the agent's work", failedCheck, checkExitCode)
}

// T-90 (AC1): the dying container of a verify pod that the Job stopped at
// its deadline. Precedence (T-90 P2): a Running init (the check the deadline
// kills) -> the last init that terminated non-zero (the check that failed
// before the Job died) -> the first Waiting init (the check that has not
// started). A non-zero Terminated init ranks ABOVE a Waiting one because the
// kubelet reports the inits AFTER a failed one as Waiting:PodInitializing —
// so on the trusted-init-failure shape (e.g. clone-base exit 128, the T-89
// case this feature exists for) the Waiting init is the NEXT init that never
// ran, and naming it would lose the failed init's live tail (the git stderr).
// "" when every init succeeded (the death is not a check's — no clause).
// Reads the pod's init statuses in order; the statuses are the kubelet's own,
// so the answer is what the pod actually showed.
func dyingCheckContainer(pod *corev1.Pod) string {
	if pod == nil {
		return ""
	}
	inits := pod.Status.InitContainerStatuses
	for _, cs := range inits {
		if cs.State.Running != nil {
			return cs.Name
		}
	}
	failed := ""
	for _, cs := range inits {
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			failed = cs.Name
		}
	}
	if failed != "" {
		return failed
	}
	for _, cs := range inits {
		if cs.State.Waiting != nil {
			return cs.Name
		}
	}
	return ""
}

// T-90 (AC1): the dying-check clause appended to the verify-infra failure
// message: which check was running (or last failed) when the Job died, and
// its last output, so the cause survives pod deletion. "" when there is no
// dying check (every init succeeded).
func verifyDyingCheckClause(container, tail string) string {
	if container == "" {
		return ""
	}
	if tail == "" {
		return "; dying check: " + container + " — its last output is not available (the pod log was empty or no longer readable)"
	}
	return "; dying check: " + container + " — its last output before the Job died:\n" + tail
}

// T-90 (AC1): the dying-check tail's size bounds (the condition message and
// the Event have a size budget): the LAST verifyDyingCheckTailLimit bytes
// survive (the newest lines are the cause), the oldest are dropped, and no
// line exceeds verifyDyingCheckLineLimit.
const (
	verifyDyingCheckTailLimit = 4096
	verifyDyingCheckLineLimit = 200
)

// T-90 (AC1): clip a dying-check log tail for the Loop's status and Events
// (both have a size budget): the last verifyDyingCheckTailLimit bytes
// survive (the newest lines are the cause), the oldest are dropped, and no
// line exceeds verifyDyingCheckLineLimit.
func clipDyingCheckTail(s string) string {
	s = strings.ReplaceAll(s, "\x00", "")
	if len(s) > verifyDyingCheckTailLimit {
		s = s[len(s)-verifyDyingCheckTailLimit:]
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		}
	}
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		if len(ln) > verifyDyingCheckLineLimit {
			lines[i] = ln[:verifyDyingCheckLineLimit] + "…"
		}
	}
	return strings.Join(lines, "\n")
}

// T-90 (AC1): the dying verify pod's last output, best effort: a nil seam
// (a bare test reconciler) and a read error (the pod is gone — the read
// races the Job deletion) both return "", and the clause then says the tail
// is not available. The read targets the dying container's own log (a
// multi-container pod's log is per-container). It never blocks the
// decision: the message degrades, it does not error.
func (r *LoopReconciler) readVerifyPodLog(ctx context.Context, pod *corev1.Pod, container string) string {
	if r.VerifyPodLogTail == nil || pod == nil || container == "" {
		return ""
	}
	tail, err := r.VerifyPodLogTail(ctx, pod, container)
	if err != nil {
		logf.FromContext(ctx).Info("verify pod log read failed; the dying-check clause reports the tail as not available", "pod", pod.Name, "container", container)
		return ""
	}
	return clipDyingCheckTail(tail)
}

// initTerminatedReason returns the kubelet's Terminated.Reason for the named init
// container, or "" when the container is absent, still running, or terminated
// without a reason (ContainerStateTerminated.Reason is optional in the API — F89).
func initTerminatedReason(pod *corev1.Pod, name string) string {
	if pod == nil {
		return ""
	}
	for i := range pod.Status.InitContainerStatuses {
		cs := &pod.Status.InitContainerStatuses[i]
		if cs.Name != name {
			continue
		}
		if t := cs.State.Terminated; t != nil {
			return t.Reason
		}
		return ""
	}
	return ""
}

// initTerminatedMessage returns the kubelet's Terminated.Message for the named init
// container, or "" when the container is absent, still running, or terminated
// without a message. T-93 (AC1): the clone-base script writes the git fetch's stderr
// here (via $TERMINATION_MESSAGE_PATH, the verify pod's /tmp/termination.log), so
// this is the durable carrier of the clone-base
// failure cause — the operator copies it into the VerifyInfraRetry/VerifyInfraFailed
// condition message so an exit 128 is diagnosable after the pod is deleted (the T-89
// cox-t28-step-limit shape: the fetch failed, the pod was gone, and only "reason
// Error, exit 128" survived).
func initTerminatedMessage(pod *corev1.Pod, name string) string {
	if pod == nil {
		return ""
	}
	for i := range pod.Status.InitContainerStatuses {
		cs := &pod.Status.InitContainerStatuses[i]
		if cs.Name != name {
			continue
		}
		if t := cs.State.Terminated; t != nil {
			return t.Message
		}
		return ""
	}
	return ""
}

// t93CloneBaseMsgMaxBytes bounds the clone-base termination message surfaced in the
// infra-failure condition message (T-93). The git error is kept at its TAIL (where a
// git fetch error ends — the most recent output is the diagnostic); a runaway stderr
// must not bloat the durable status.
const t93CloneBaseMsgMaxBytes = 2 * 1024

// t93ClipTerminationMessage clips the git stderr to its last t93CloneBaseMsgMaxBytes
// bytes (the diagnostic tail) so the durable condition message stays bounded.
func t93ClipTerminationMessage(s string) string {
	if len(s) <= t93CloneBaseMsgMaxBytes {
		return s
	}
	return "…" + s[len(s)-t93CloneBaseMsgMaxBytes:]
}

// initMemoryLimit returns the memory limit the named init container was started
// with, as the applied pod spec records it (F58). The operator's own constants
// are not consulted: the message must report the limit the kubelet actually
// enforced, which is what makes an OOM message actionable after a spec change.
func initMemoryLimit(pod *corev1.Pod, name string) (string, bool) {
	if pod == nil {
		return "", false
	}
	for i := range pod.Spec.InitContainers {
		c := &pod.Spec.InitContainers[i]
		if c.Name != name {
			continue
		}
		if q, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
			return q.String(), true
		}
		return "", false
	}
	return "", false
}

// applyVerifyInfraFailure is the I65 bounded-retry decision for a verify
// infra failure. It is reached from applyVerifyOutcome when verifyOutcome
// returns verifyInfraFailed (a trusted init terminated non-zero, or the Job
// is Failed with no check evidence). It:
//
//  1. increments status.verify.infraAttempts (the per-verified-commit
//     attempt count — it survives the pin clear because the pin is cleared
//     only at an ITERATE, which never runs for an infra failure),
//  2. emits a Warning Event naming the failure (per retry, and the final
//     failure carries the same Event with the exhaustion noted),
//  3. while the attempt count is within the bound (verifyInfraRetries
//     recreations), deletes the failed Job so ensureVerifyJob recreates a
//     fresh one (a NEW Job with a fresh name — the operator never mutates a
//     running Job) and requeues; and
//  4. once exhausted, fails the Loop with the distinct
//     VerifyInfraFailed reason (the Failed condition, phase Failed, the
//     Warning Event).
//
// It returns (changed, requeue) like applyVerifyOutcome's other branches. A
// failed delete is returned as an error so the reconcile retries (the attempt
// count is already persisted in status by the caller's shared Status
// Update, so a re-reconcile does not double-count — the next poll of the
// same failed Job sees the incremented count and proceeds to the next
// decision). It receives the verify Job already fetched by the caller
// (applyVerifyOutcome — nil when it was NotFound; nothing to delete, the
// recreate is the next reconcile's ensureVerifyJob).
func (r *LoopReconciler) applyVerifyInfraFailure(ctx context.Context, loop *coxv1alpha1.Loop, pod *corev1.Pod, job *batchv1.Job, failedCheck string, checkExitCode int32, deadlineExceeded bool) (bool, bool) {
	if loop.Status.Verify == nil {
		loop.Status.Verify = &coxv1alpha1.VerifyStatus{}
	}
	// I65 P1-A: count at most ONE infra attempt per Job UID. The operator's
	// infra-retry deletes the failed Job (background propagation) and recreates
	// it with the SAME NAME on the next reconcile; on a real cluster the old
	// Job's pod lingers until the GC removes it, and readVerifyJobPod now
	// filters to the current Job's UID — but a re-read of the SAME failing Job
	// (the reconcile re-running before the delete completes, or the stale pod
	// still owned by the old Job) must not burn another attempt. The guard is
	// the Job UID: increment infraAttempts only when the failing Job's UID
	// differs from the one already recorded (infraJobUID). A recreated Job has
	// a new UID, so its first infra-failure IS counted (the retry), while a
	// re-read of the same failing Job is not. A new UID may add an attempt; it
	// never clears the count (F48e): the reset is the new pin in
	// advancePhaseFromClaim, not this guarded increment (the reset rule itself
	// is on status.verify.infraAttempts in the API).
	var jobUID types.UID
	if job != nil {
		jobUID = job.UID
	} else {
		// The Job is gone: use the recorded UID if present (a re-read of a
		// failure whose Job was already deleted — do not double-count).
		jobUID = types.UID(loop.Status.Verify.InfraJobUID)
	}
	if string(jobUID) == loop.Status.Verify.InfraJobUID && loop.Status.Verify.InfraJobUID != "" {
		// A re-read of the same failing Job (the reconcile re-ran before the
		// delete completed, or the GC has not yet removed the Job): the attempt
		// is already counted. No Event, no double-count. If the Job is still
		// present and NOT yet Terminating (a transient Delete failure left it
		// in place — a finalizer or an apiserver hiccup), re-issue the
		// background delete so the retry can proceed. If the Job is gone or
		// already Terminating, the GC is handling it — just requeue.
		if job != nil && job.DeletionTimestamp == nil {
			if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
				// A delete failure is transient: the attempt count is already
				// persisted, so the next reconcile sees the same failed Job
				// and the same count and retries the delete (never a controller
				// error, never a wedge).
				logf.FromContext(ctx).Error(err, "failed to re-delete verify Job for recreate; requeueing", "job", job.Name)
				return false, true
			}
			logf.FromContext(ctx).Info("verify Job re-read (same UID); re-issued delete (was not Terminating)", "loop", loop.Name, "job", job.Name, "attempt", loop.Status.Verify.InfraAttempts)
			return true, true
		}
		logf.FromContext(ctx).Info("verify Job re-read (same UID); skipping (already counted)", "loop", loop.Name, "jobUID", jobUID, "attempt", loop.Status.Verify.InfraAttempts)
		return false, true
	}
	loop.Status.Verify.InfraAttempts++
	if job != nil {
		loop.Status.Verify.InfraJobUID = string(job.UID)
	}
	attempt := loop.Status.Verify.InfraAttempts
	msg := verifyInfraFailureMessage(pod, job, failedCheck, checkExitCode, deadlineExceeded, loop.Name, loop.Spec.Workspace.Repo)
	if deadlineExceeded {
		// A deadline kill whose pod could not mount its volumes names the mount
		// failure, not a hung check. The lookup only improves the message: a
		// failed Events read keeps the deadline message (never a decision).
		if ev, err := r.verifyMountFailureEvent(ctx, job); err != nil {
			logf.FromContext(ctx).Error(err, "verify mount-failure Events read failed; keeping the deadline message", "loop", loop.Name)
		} else if ev != nil {
			msg = verifyDeadlineMountFailureMessage(job, ev)
		}
	}
	// T-90 (AC1): name the dying check and carry its last output so the
	// cause survives pod deletion (T-89: five hermes cases died on the 900s
	// deadline mid-check with no surviving record of what was running). Best
	// effort: the log read races the Job deletion, and a failed read degrades
	// the clause to "not available" — it never blocks the decision.
	dying := dyingCheckContainer(pod)
	// T-90 (AC1): the live read (readVerifyJobPod) skips a pod that is being
	// deleted (I65). The deadline kill deletes the Job's pod, so the dying
	// check's evidence is in that terminating pod — read it here for the
	// message only (the deadline decision already came from the Job's
	// condition, never the pod). Best effort: a nil read degrades the clause.
	tailPod := pod
	if dying == "" {
		if dp := r.readVerifyDyingPod(ctx, loop); dp != nil {
			dying = dyingCheckContainer(dp)
			tailPod = dp
		}
	}
	tail := r.readVerifyPodLog(ctx, tailPod, dying)
	// T-90 (AC1): on a real cluster the deadline kill's GC can remove the pod
	// (and its log) BEFORE the operator's decision read — the live and
	// terminating reads above both return nothing. Fall back to the durable
	// record recordDyingCheck wrote while the pod was alive, so the cause
	// still survives pod deletion. The name is durable; the tail is used only
	// for the SAME check (never mix two checks' output), and degrades to
	// "not available" when the pod printed nothing and is already gone.
	if dying == "" {
		dying = loop.Status.Verify.DyingCheck
	}
	if tail == "" && dying != "" && dying == loop.Status.Verify.DyingCheck {
		tail = clipDyingCheckTail(loop.Status.Verify.DyingCheckTail)
	}
	msg += verifyDyingCheckClause(dying, tail)
	if attempt > verifyInfraRetries {
		// Exhausted: fail the Loop with the distinct reason. The bound is
		// verifyInfraRetries RECREATIONS (the original attempt is attempt 1),
		// so attempt verifyInfraRetries+1 is the last allowed run — a failure
		// on it (or beyond, a re-read of a Job that outlived its bound) is the
		// final failure.
		setCondition(loop, string(coxv1alpha1.LoopPhaseFailed), metav1.ConditionTrue,
			verifyInfraFailedReason,
			fmt.Sprintf("verify infrastructure failed after %d attempts (%s)", attempt, msg))
		loop.Status.Phase = coxv1alpha1.LoopPhaseFailed
		loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseFailed
		// B5a: terminal transition — bump the completion counter and clear the
		// active gauge.
		bumpLoopCompletion("failed", "verify_infra")
		if r.Recorder != nil {
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, verifyInfraFinalEventReason,
				"verify infrastructure failed after %d attempts: %s", attempt, msg)
		}
		return true, false
	}
	// Within the bound: recreate the Job (a NEW Job, fresh name) and requeue.
	if r.Recorder != nil {
		r.Recorder.Eventf(loop, corev1.EventTypeWarning, verifyInfraRetryEventReason,
			"verify infrastructure failed (attempt %d of %d); recreating the verify Job: %s",
			attempt, verifyInfraRetries+1, msg)
	}
	jobName := verifyJobName(loop)
	if job == nil {
		// The Job is already gone (deleted externally or garbage-collected):
		// ensureVerifyJob recreates it next reconcile — nothing to delete.
		return true, true
	}
	// Background propagation deletes the Job's pods with it (the D27 pattern:
	// the apiserver's default ORPHAN propagation leaves the stale Job's pods
	// in place without a GC, and the pod would carry the failed init statuses
	// into the new Job's read-back). The fresh Job is created on the next
	// reconcile (the name is still taken until the apiserver deletes async —
	// the same requeue dance the D27 stale-guard uses).
	if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
		// A delete failure is transient: the attempt count is already persisted,
		// so the next reconcile sees the same failed Job and the same count and
		// retries the delete (never a controller error, never a wedge).
		logf.FromContext(ctx).Error(err, "failed to delete verify Job for recreate; requeueing", "job", jobName)
		return true, true
	}
	logf.FromContext(ctx).Info("verify Job failed before the checks; recreating", "loop", loop.Name, "job", jobName, "attempt", attempt)
	return true, true
}
