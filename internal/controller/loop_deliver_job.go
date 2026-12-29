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

// S6: the deliver Job — the delivery evidence path for a SUCCESSFUL,
// VERIFIED Loop (phase Succeeded + spec.delivery.mode == PullRequest).
//
// The deliver Job reuses the operator's WORKSPACE git credential (basic
// auth) for git, and — for a GitHub delivery — the SAME Secret's password
// as the API Bearer token (the Secret is basic auth with username
// "x-access-token" and password = the token; the API call sends the
// password as a Bearer; Gitea-compatible providers use the same basic pair
// for both git and API). The container layout:
//
//   - clone-base (CREDS): fetch the base ref's commit from the remote into
//     the scratch volume — the PR base's evidence (the base branch's
//     commit) and the remote mirror the push container pushes from.
//   - import-agent (NO CREDS, agent PVC read-only, NO network): fetch the
//     pinned verifiedCommit from the agent's workspace PVC over the file
//     protocol (protocol.file.allow=always, core.hooksPath=/dev/null — the
//     agent's repo could carry hooks the operator must never run), and
//     ASSERT the resolved commit == the pinned verifiedCommit (a mismatch
//     fails the Job — D27 evidence integrity: the deliver Job pushes ONLY
//     the commit the operator verified).
//   - push (CREDS, NO agent PVC): push the imported commit to
//     refs/heads/<prefix><loop> (NEVER --force; refusing a push whose
//     target ref equals baseBranch or main/master), create the pull request
//     via the provider API (provider inferred from the repo host:
//     github.com -> GitHub, everything else -> Gitea-compatible; idempotent
//     — an open PR for the branch is reused, and any OTHER open PR on
//     the delivery branch of an earlier Loop of this name (exactly
//     <prefix><loop>-<8 hex>, T-137) is closed first (T-104: after a successful delivery, at most ONE open PR per
//     Loop name; a lookup or close failure is fail-closed — a deliver error,
//     never a duplicate PR)), and write
//     {branch, commit, prNumber, prURL, superseded} to
//     /dev/termination-log.
//
// Idempotency (one Job per verifiedCommit): the Job is named <loop>-deliver
// and stamped with the coxswain.io/verified-commit annotation (D27-style).
// A Job stamped for a different verifiedCommit is deleted (Background
// propagation) and the reconcile requeues (the name is still taken until
// the async delete lands); a Job for the same one is left alone and its
// outcome is mapped. The PR create is idempotent on the provider side (the
// push container reuses an open PR for the branch, and closes the Loop
// name's superseded open PRs first — T-104).
//
// Outcome read-back: the operator reads the push container's termination
// message via its APIReader (pod-blind, like the S3/S4 read-backs) and
// validates it STRICTLY (parseDeliverTermination: sized; branch == the
// delivery branch; commit == the pinned verifiedCommit; prNumber positive;
// prURL well-formed on the repo host — or github.com for a GitHub delivery —
// with path /pulls/<prNumber>). A valid message is written to
// status.delivery + the Delivered=True condition; a failed init/push
// container is Delivered=False reason DeliveryFailed — the Job is NOT
// retried (backoffLimit 0, one Job per verifiedCommit). A failed delivery
// is re-run by the supported trigger: the coxswain.io/redeliver annotation
// (key PRESENT — any value, even empty) — see ensureDeliverRedeliver.
// Never re-deliver a Loop whose status.delivery is already recorded for its
// current verifiedCommit; re-delivery stays idempotent (the existing open PR
// is reused by the push container).
//
// Re-delivery (I52): a failed delivery is terminal (backoffLimit 0) — the
// operator's supported way back is the coxswain.io/redeliver annotation
// (any value) on a Succeeded Loop whose Delivered condition is
// False/DeliveryFailed. The operator then (ensureDeliverRedeliver, BEFORE
// the Job ensure): deletes the failed deliver Job (Background propagation)
// and clears the Delivered condition (status.delivery is already nil for a
// failed delivery), and Reconcile REMOVES the annotation at the END of the
// same pass — after the trailing status write, so the two Loop writes in
// one reconcile never race. The next reconcile creates a fresh deliver Job
// for the SAME pinned verifiedCommit. An annotation on a Loop whose
// status.delivery is already set for its current verifiedCommit is just
// removed (nothing else changes — never re-deliver an already-delivered
// commit). While a deliver Job is still running (in progress, no outcome
// yet) the annotation is LEFT ALONE: the Job is allowed to finish
// (succeeding records the delivery and the read-back clears the annotation;
// failing leaves the annotation in place so the operator can trigger a
// re-delivery once the Job has failed).
//
// Network: the deliver Job's pod gets its OWN NetworkPolicy
// (<loop>-deliver-np, deliverNetpolName): DNS + the egress proxy (I42) when the repo host
// is external (the push + the provider API traverse the proxy —
// NetworkPolicy cannot name hostnames; the proxy's SNI allowlist carries
// the repo host and, for GitHub, api.github.com). An in-cluster repo keeps
// the direct repo-peer rule (no proxy hop).
package controller

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"

	"github.com/papawattu/coxswain/internal/deliverytitle"
	"github.com/papawattu/coxswain/internal/policy"
)

// deliver Job name/label constants.
const (
	deliverComponent = "deliver"

	// deliverForLabel is the deliver pod's selector label: the Loop the
	// deliver Job was built for. A DISTINCT key from coxswain.io/loop, which
	// the AGENT pod template also carries: a pod-blind client that falls
	// back to r.Client.List would otherwise see the sandbox pod too and
	// refuse the read as "multiple deliver pods" (the S4 mutation spec's
	// failure mode — the S6 read must stay pod-blind). The Job stamps it on
	// the pod template (deliverJobLabels); the deliver pod NetworkPolicy
	// selects on it (deliverJobPodSelector).
	deliverForLabel = "coxswain.io/deliver-for"

	// deliver container names (kubelet records every exit code; the push
	// container is the MAIN container, so its termination message rides in
	// containerStatuses[push]).
	deliverCloneBase = "clone-base"
	deliverImport    = "import-agent"
	deliverPush      = "push"

	// deliver volumes + paths.
	deliverScratchPath = "/deliver"
	deliverScratchVol  = "deliver-scratch"
	deliverAgentVol    = "agent-workspace"
	deliverAgentSrc    = "/agent-src"

	// A4: the deliver description ConfigMap volume (the operator-built facts
	// body) and its mount path in the push container (the push script reads
	// the description.md key; the untrusted agent plan is fenced in by the
	// script itself, from the agent workspace's .coxswain/PLAN.md — the plan
	// is NEVER carried in the operator's ConfigMap).
	deliverDescriptionVol = "deliver-description"
	deliverDescriptionSrc = "/deliver-description"
)

// deliver termination-message limits (strict validation, operator read).
const (
	deliverTermMsgMaxBytes = 4096
	deliverPRURLMaxBytes   = 2048
)

// deliverProvider selects the PR API provider from the repo host
// (github.com -> GitHub; everything else -> Gitea-compatible).
type deliverProvider int

const (
	deliverProviderGitHub deliverProvider = iota
	deliverProviderGitea
)

// draftTitlePrefixFor returns the PR-title prefix for a draft delivery:
// Gitea's PR API ignores the "draft" field (Gitea has no draft PRs), so a
// Gitea draft delivery is marked in the PR title instead ("WIP: "); GitHub
// honours the field and the prefix is empty.
func draftTitlePrefixFor(draft bool, prov deliverProvider) string {
	if draft && prov == deliverProviderGitea {
		return "WIP: "
	}
	return ""
}

func deliverProviderForRepo(repo string) (deliverProvider, string) {
	u, err := url.Parse(repo)
	if err != nil || u.Host == "" {
		return deliverProviderGitea, ""
	}
	host := strings.ToLower(u.Hostname())
	if host == githubHost {
		return deliverProviderGitHub, host
	}
	return deliverProviderGitea, host
}

// deliverRepoOwnerName returns the owner and repo name a spec.workspace.repo
// URL names: the last two path segments (<owner>/<repo>), with a .git suffix
// stripped from the name. The provider API paths (/repos/<owner>/<name>) and
// the PR page paths (/<owner>/<name>/pull[s]/<n>) are derived from it. A repo
// URL without exactly those two segments returns empty values.
func deliverRepoOwnerName(repo string) (owner, name string) {
	u, err := url.Parse(repo)
	if err != nil {
		return "", ""
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(segs) < 2 {
		return "", ""
	}
	name = strings.TrimSuffix(segs[len(segs)-1], ".git")
	owner = segs[len(segs)-2]
	return owner, name
}

// workspaceRepoHostClause returns the host clause the clone/delivery/verify
// failure messages use (" for workspace host <host>"), naming the
// spec.workspace.repo host as the TARGET of the failed operation (T-50, spec
// docs/specs/workspace-repo-failure-surfacing.md). The messages point at the
// evidence (the Job's pod log + the per-Loop DNS forwarder's audit record);
// they make no cause claim. "" when the URL does not parse or has no host
// (spec note 5: no repo, no host — the message keeps its pre-T-50 text).
func workspaceRepoHostClause(repo string) string {
	u, err := url.Parse(repo)
	if err != nil || u.Host == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return ""
	}
	return " for workspace host " + host
}

// workspaceRepoAuditPointer returns the evidence clause the T-50 failure
// messages append when the workspace host is named: the per-Loop DNS
// forwarder's audit record (its pod log) holds the resolution outcome for
// the host. The forwarder exposes only logs (no query API), so the message
// points at the record rather than embedding the rcode (spec note 6). The
// forwarder is unconditional on every operator build since T-47, so the
// pointer never dangles.
func workspaceRepoAuditPointer(loopName string) string {
	return " and the resolution outcome for the host is in the per-Loop DNS forwarder's audit record (the " + dnsForwarderPodName(loopName) + " pod log)"
}

// deliverTerminalFailureMessage builds the Delivered=False/DeliveryFailed
// message for a terminally failed deliver Job. T-50: with a repo it names
// the workspace host and points at the evidence (the deliver Job's pod log
// — the git/push error; the per-Loop DNS forwarder's audit record). With no
// repo it is byte-identical to the pre-T-50 text (spec AC4). The I52
// redeliver guidance is retained in both shapes.
func deliverTerminalFailureMessage(loopName, repo string) string {
	h := workspaceRepoHostClause(repo)
	if h == "" {
		return fmt.Sprintf("deliver Job %s failed (no retry: one Job per verifiedCommit; re-run delivery with the coxswain.io/redeliver annotation — I52)",
			deliverJobName(loopName))
	}
	return fmt.Sprintf("deliver Job %s%s failed (no retry: one Job per verifiedCommit); the git/push error is in the deliver Job's pod log%s; re-run delivery with the coxswain.io/redeliver annotation — I52",
		deliverJobName(loopName), h, workspaceRepoAuditPointer(loopName))
}

// deliverJobName is the deliver Job's name: <loop>-deliver.
// deliverJobName returns the deliver Job name for a Loop (D20: shared
// derivedName helper — '<loop>-deliver', truncated+hashed only for the
// near-max names that would exceed the 63-char DNS-1035 budget).
func deliverJobName(loopName string) string { return derivedName(loopName, "-deliver") }

// ensureDeliver runs the S6 deliver step for one reconcile: ensure the deliver
// Job (create or stale-delete), ensure the deliver pod's NetworkPolicy, and
// read the push container's termination message back into status.delivery. It
// returns (requeue, keep, error): requeue is true when the stale-Job guard
// deleted a Job this reconcile, or when the I72 egress-proxy gate held the Job
// (no Job, no failure — the next reconcile retries the hold), and another
// reconcile is needed to observe the result — the caller maps it to a 5s
// RequeueAfter (like the verify stale guard), no retry loop, no controller
// error. keep (I61) is the explicit redeliver-keep decision: when the deliver
// Job is still in progress and the coxswain.io/redeliver annotation is set
// (the I49 in-progress case), keep is true and the caller (Reconcile, via
// finalizeLoopStatus) skips the end-of-pass removeDeliverAnnotation patch so
// the running Job's annotation is not stripped; the rest of the reconcile is
// unchanged. Extracted from Reconcile so the top-level reconcile stays within
// the gocyclo budget.
func (r *LoopReconciler) ensureDeliver(ctx context.Context, loop *coxv1alpha1.Loop) (bool, bool, error) {
	requeue := false
	keep, err := r.ensureDeliverRedeliver(ctx, loop)
	if err != nil {
		return false, false, err
	}
	if keep {
		// The I49 in-progress case (carried explicitly, I61): the deliver Job
		// is still running, so the annotation must stay in place for the later
		// trigger — the caller (Reconcile) skips the end-of-pass
		// removeDeliverAnnotation patch. The Job is unchanged (not
		// deleted/recreated) and nothing else changes this pass.
		return false, true, nil
	}
	// The deliver description ConfigMap is ensured BEFORE the deliver Job
	// (R27/P1): the push container mounts the volume optional and falls back
	// to the minimal line when it is missing, so if the Job's pod started
	// before the ConfigMap existed, every PR silently degraded to the
	// minimal description. Creating the Job only once the ConfigMap exists
	// (Create/Get succeeded) closes the race.
	//
	// The ensure is otherwise BEST-EFFORT (a genuinely foreign ConfigMap of
	// the same name is left alone). A Forbidden error (the operator lacks
	// the configmaps RBAC for this namespace — a misinstalled/broken
	// cluster) is surfaced (logged at ERROR level + a Warning Event, R26)
	// and deliberately PROCEEDS with the fallback: the delivery must not be
	// blocked by a broken ConfigMap, and the Warning Event tells the
	// operator owner every PR is degrading to the minimal line.
	descCMOK := r.deliverDescriptionConfigReady(ctx, loop)
	if !descCMOK {
		logf.FromContext(ctx).Info("Held the deliver Job: the deliver description ConfigMap is not ready (non-forbidden ensure failure; requeueing)", "loop", loop.Name)
		setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionFalse,
			coxv1alpha1.ReasonDeliveryInProgress,
			"deliver Job held: the deliver description ConfigMap is not ready (the push container would fall back to the minimal line)")
		return true, keep, nil
	}
	if ok, err := r.ensureDeliverJob(ctx, loop); err != nil {
		return false, keep, err
	} else if ok {
		requeue = true
	}
	if err := r.ensureDeliverNetPolicies(ctx, loop); err != nil {
		return false, keep, err
	}
	if err := r.ensureDeliverReadback(ctx, loop); err != nil {
		return false, keep, err
	}
	return requeue, keep, nil
}

// ensureDeliverAndSettle runs ensureDeliver, then (P5f, I98) settles a Loop
// held at Verifying+Delivering to Succeeded once Delivered is terminal,
// setting *changed when it did.
func (r *LoopReconciler) ensureDeliverAndSettle(ctx context.Context, loop *coxv1alpha1.Loop, changed *bool) (bool, bool, error) {
	requeue, keep, err := r.ensureDeliver(ctx, loop)
	if err != nil {
		return false, false, err
	}
	if settleDeliveryHold(loop) {
		*changed = true
	}
	return requeue, keep, nil
}

// deliverDescriptionConfigReady ensures the deliver description ConfigMap
// (the R27/P1 ordering fix: it is called BEFORE the deliver Job is created,
// and returns true only when the ConfigMap exists or the ensure is a
// deliberate fallback path — the Forbidden case, surfaced as a Warning
// Event — so a deliver Job is NEVER created while the ConfigMap is missing
// on a normal (non-Forbidden) path).
func (r *LoopReconciler) deliverDescriptionConfigReady(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	r.lastDeliverDescriptionEnsureErr = nil
	if err := r.ensureDeliverDescriptionConfig(ctx, loop); err != nil {
		if apierrors.IsForbidden(err) {
			logf.FromContext(ctx).Error(err, "Forbidden: could not ensure the deliver description ConfigMap (the operator lacks configmaps RBAC for this namespace; the PR description degrades to the minimal line)", "loop", loop.Name)
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, "DeliveryDescriptionForbidden",
				"could not ensure the deliver description ConfigMap %s: %v (the operator lacks the configmaps RBAC for this namespace; the draft PR description degrades to the minimal line)", deliverDescriptionConfigName(loop.Name), err)
			return true // deliberate fallback: proceed with the minimal line.
		}
		r.lastDeliverDescriptionEnsureErr = err
		logf.FromContext(ctx).Error(err, "Could not ensure the deliver description ConfigMap; the deliver Job is held this pass (requeueing)", "loop", loop.Name)
		return false
	}
	return true
}

// ensureDeliverDescriptionConfig creates (idempotently) the deliver
// description ConfigMap for a Loop whose delivery is expected (the facts body,
// rendered from the Loop's spec/status only — A4), and cleans it up when
// delivery is no longer expected. The push container reads it read-only and
// optional (a transient read failure must not block the Job; the push script
// falls back to the minimal line). The ConfigMap is owned by the Loop (the
// mirror of the deliver netpol lifecycle, I42c-style): a foreign ConfigMap of
// the same name is left alone.
func (r *LoopReconciler) ensureDeliverDescriptionConfig(ctx context.Context, loop *coxv1alpha1.Loop) error {
	if !deliveryExpected(loop) {
		return r.cleanupDeliverDescriptionConfig(ctx, loop)
	}
	// A4 flake (fix/a4-flake): refresh the wall clock IN PLACE on the loop
	// (the operator's job) so the caller's status write persists the
	// refreshed value. deliverDescriptionForLoop is a pure reader (it does
	// NOT refresh); this call is the I95 refresh that makes the body carry
	// the active time measured up to this render. The spec reads the loop
	// back (with the persisted refreshed value) and computes the same body
	// as the operator (no second mutation, no flake).
	refreshDeliverDescriptionBudget(loop)
	cmName := deliverDescriptionConfigName(loop.Name)
	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: cmName}, cm)
	if apierrors.IsNotFound(err) {
		cm = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cmName, Namespace: loop.Namespace},
			Data:       map[string]string{deliverDescriptionDataKey: renderDeliverDescriptionBody(deliverDescriptionForLoop(loop))},
		}
		if err := controllerutil.SetControllerReference(loop, cm, r.Scheme); err != nil {
			return fmt.Errorf("set owner ref on deliver description ConfigMap %s: %w", cmName, err)
		}
		if err := r.Create(ctx, cm); err != nil {
			return fmt.Errorf("create deliver description ConfigMap %s: %w", cmName, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("get deliver description ConfigMap %s/%s: %w", loop.Namespace, loop.Name, err)
	}
	if !metav1.IsControlledBy(cm, loop) {
		return nil // foreign: leave alone
	}
	body := renderDeliverDescriptionBody(deliverDescriptionForLoop(loop))
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	if cm.Data[deliverDescriptionDataKey] != body {
		cm.Data[deliverDescriptionDataKey] = body
		if err := r.Update(ctx, cm); err != nil {
			return fmt.Errorf("update deliver description ConfigMap %s: %w", cmName, err)
		}
	}
	return nil
}

// cleanupDeliverDescriptionConfig deletes the deliver description ConfigMap
// when delivery is no longer expected (the mirror of cleanupDeliverNetpol,
// I42c-style: a foreign ConfigMap of the same name is left alone).
func (r *LoopReconciler) cleanupDeliverDescriptionConfig(ctx context.Context, loop *coxv1alpha1.Loop) error {
	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: deliverDescriptionConfigName(loop.Name)}, cm)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get deliver description ConfigMap %s/%s: %w", loop.Namespace, loop.Name, err)
	}
	if !metav1.IsControlledBy(cm, loop) {
		return nil // foreign: leave alone
	}
	if err := r.Delete(ctx, cm); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete deliver description ConfigMap %s/%s: %w", loop.Namespace, loop.Name, err)
	}
	return nil
}

// deliverNetpolName is the deliver Job pod's NetworkPolicy name: <loop>-
// deliver-np (D20: the short suffix keeps the name within the 63-char
// DNS-1035 budget for a 55-char (the max valid) Loop name).
func deliverNetpolName(loopName string) string { return derivedName(loopName, "-deliver-np") }

// deliverBranchName is the delivery branch: <prefix><loop-name>-<uid8>, where
// uid8 is the first 8 characters of the Loop's metadata.uid (I81).
//
// The uid suffix makes the branch UNIQUE PER LOOP INSTANCE: an earlier Loop of
// the same name (this cluster or another) leaves <prefix><loop-name>-<olduid8>
// on the remote, which used to reject the new Loop's push ("fetch first") and
// made the Loop — and a `cox redeliver` of it — unable to deliver until the
// remote branch was deleted by hand. Branches never collide and nothing is
// overwritten. The first 8 chars (per I81; the review's `<uid[:8]>`) are
// enough to distinguish two same-name Loops (a Kubernetes UID is a UUID, so
// they are 8 lowercase hex characters, 32 bits) and keep the branch name
// short. The superseded check in the push script matches exactly this shape
// (T-137): change the two together.
//
// An empty uid (only the in-process unit tests build Loops without one; the
// reconciler always has a uid set by the API) degrades to <prefix><loop-name>
// so the function never emits a dangling hyphen and a test loop still gets a
// stable branch.
func deliverBranchName(prefix, loopName, uid string) string {
	if len(uid) < 8 {
		return prefix + loopName
	}
	return prefix + loopName + "-" + uid[:8]
}

// deliverBaseBranch resolves spec.delivery.baseBranch (default
// spec.workspace.ref; default "main" when the workspace ref is empty).
func deliverBaseBranch(loop *coxv1alpha1.Loop) string {
	if loop.Spec.Delivery != nil && loop.Spec.Delivery.BaseBranch != "" {
		return loop.Spec.Delivery.BaseBranch
	}
	if loop.Spec.Workspace.Ref != "" {
		return loop.Spec.Workspace.Ref
	}
	return "main"
}

// deliverBranchPrefix resolves spec.delivery.branchPrefix (default
// "coxswain/").
func deliverBranchPrefix(loop *coxv1alpha1.Loop) string {
	if loop.Spec.Delivery != nil && loop.Spec.Delivery.BranchPrefix != "" {
		return loop.Spec.Delivery.BranchPrefix
	}
	return "coxswain/"
}

// deliverDraft resolves spec.delivery.draft (default true). A false Judge
// verdict, a nil verdict (Unknown), a truncated diff (status.judge.
// truncated), or a VerifySuspicious True (the S1 diff scan found a
// subversion pattern, D135) forces a draft whatever spec.delivery.draft
// says (ADR-0011 "Effect (D122, advisory)", amendment D133; D135); a clean
// true verdict or no status.judge leaves spec.delivery.draft exactly as it
// is.
func deliverDraft(loop *coxv1alpha1.Loop) bool {
	if hasConditionTrue(loop, coxv1alpha1.VerifySuspiciousCondition) {
		return true
	}
	if j := loop.Status.Judge; j != nil && (j.Verdict == nil || !*j.Verdict || j.Truncated) {
		return true
	}
	if loop.Spec.Delivery != nil && loop.Spec.Delivery.Draft != nil {
		return *loop.Spec.Delivery.Draft
	}
	return true
}

// redeliverAnnotation is the operator's supported re-delivery trigger
// (I52): any value (typically set by a future `kubectl cox redeliver`) on a
// Loop whose delivery failed restarts delivery for the SAME pinned
// verifiedCommit (the fresh Job reuses the open PR — re-delivery stays
// idempotent).
const redeliverAnnotation = "coxswain.io/redeliver"

// redeliverIgnoredEventReason is the reason of the Warning Event for a
// redeliver annotation that the operator removed without a re-delivery (T-190).
const redeliverIgnoredEventReason = "RedeliverIgnored"

// redeliverEligible reports whether the Loop is a valid re-delivery target
// for the redeliverAnnotation: Succeeded + mode PullRequest + a pinned
// verifiedCommit + repo (deliveryExpected) and NO recorded delivery for the
// current verifiedCommit (status.delivery nil or another commit — status.
// delivery is nil for a failed delivery; a delivery already recorded for
// this commit must NEVER be re-delivered: the annotation is just removed).
func redeliverEligible(loop *coxv1alpha1.Loop) bool {
	return redeliverRefusal(loop) == ""
}

// redeliverRefusal says why a redeliver annotation has no effect on this Loop,
// or returns "" when the Loop is a valid re-delivery target (T-190: the text
// goes to the user in the RedeliverIgnored Event).
func redeliverRefusal(loop *coxv1alpha1.Loop) string {
	switch {
	case !deliveryPhaseActive(loop):
		return fmt.Sprintf("the Loop is %s; redeliver only runs a failed delivery of a Succeeded Loop again", loop.Status.Phase)
	case !deliveryEnabled(loop):
		return "the Loop has nothing to deliver: it needs spec.delivery.mode PullRequest, a repo and a verified commit"
	}
	// This function is the SINGLE guard for re-delivery: it gives a reason
	// when the Loop is already delivered for its current verifiedCommit
	// (status.delivery set + commit matches) or when delivery is not expected
	// (not Succeeded / mode off / no pin / no repo). A single guard so a
	// mutation can target it (I52 acceptance: the "already delivered" check
	// must be mutated to make the second spec FAIL).
	if loop.Status.Delivery != nil && loop.Status.Delivery.Commit == loop.Status.CurrentVerify.VerifiedCommit {
		return fmt.Sprintf("this commit is already delivered (PR #%d); for a new review round, start a new Loop with the same name", loop.Status.Delivery.PRNumber)
	}
	return ""
}

// removeDeliverAnnotation clears the redeliver annotation. It returns
// changed (true when the object was actually updated) and error; an
// already-absent annotation is a no-op. The annotation is considered PRESENT
// when the key exists (even with an empty value), so `coxswain.io/redeliver=`
// (set with no value) also triggers re-delivery. It writes via a metadata
// patch (NOT Status().Patch): a status patch only persists the status
// subresource, so the annotation would never land. It is called by
// Reconcile at the END of the reconcile, AFTER the trailing status write,
// so the two Loop writes in one reconcile never race (the patch's fresh
// re-read sees a resourceVersion that already includes the status write).
// The retry-on-409 (re-read, re-check presence, re-patch) covers a
// concurrent writer (the test or a human) that landed between the re-read
// and the patch — not the reconcile's own writes, which are ordered.
func (r *LoopReconciler) removeDeliverAnnotation(ctx context.Context, loop *coxv1alpha1.Loop) (bool, error) {
	// The I49 in-progress keep decision is carried EXPLICITLY (the redeliverKeep
	// parameter on finalizeLoopStatus), not via an annotation: finalizeLoopStatus
	// skips this end-of-pass patch when keep is true, so the annotation stays in
	// place for a still-running deliver Job (a fresh re-read would otherwise see
	// the key still present and remove the annotation the Job needs for the
	// later trigger).
	if _, ok := loop.Annotations[redeliverAnnotation]; !ok {
		return false, nil
	}
	var changed bool
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		fresh := &coxv1alpha1.Loop{}
		if err := r.Get(ctx, types.NamespacedName{Name: loop.Name, Namespace: loop.Namespace}, fresh); err != nil {
			return err
		}
		if _, ok := fresh.Annotations[redeliverAnnotation]; !ok {
			return nil // already removed (another reconcile or the test)
		}
		updated := fresh.DeepCopy()
		delete(updated.Annotations, redeliverAnnotation)
		if err := r.Patch(ctx, updated, client.MergeFrom(fresh)); err != nil {
			return err
		}
		changed = true
		return nil
	}); err != nil {
		return false, fmt.Errorf("remove %s annotation from %s: %w", redeliverAnnotation, loop.Name, err)
	}
	// T-190: the Event follows the removal, so one request gives one Event,
	// also when an earlier step of the pass fails and the pass runs again.
	if why := redeliverRefusal(loop); changed && why != "" && r.Recorder != nil {
		r.Recorder.Eventf(loop, corev1.EventTypeWarning, redeliverIgnoredEventReason,
			"redeliver request ignored: %s", why)
	}
	return changed, nil
}

// ensureDeliverRedeliver handles the coxswain.io/redeliver annotation (I52,
// the supported re-delivery trigger for a FAILED delivery): a Succeeded
// Loop whose Delivered condition is False/DeliveryFailed with the annotation
// gets the failed deliver Job deleted (Background propagation), the
// Delivered condition cleared, and the annotation removed — the SAME
// reconcile then creates a fresh deliver Job for the same pinned
// verifiedCommit (the push container reuses the existing open PR, so
// re-delivery stays idempotent). A Loop whose status.delivery is already
// set for its current verifiedCommit (already delivered — including the
// in-progress case of a running deliver Job) keeps nothing else touched: the
// annotation is just removed. The annotation on a Loop whose deliver Job is
// still in progress (no outcome recorded yet: Failed=0 AND Succeeded=0) is
// left alone (documented behaviour — I49 in-progress case): the Job is
// allowed to finish; on success the read-back clears the annotation, on
// failure the annotation stays so the operator can re-trigger once the Job
// has failed. A COMPLETED Job (Succeeded=1, Failed=0) is NOT in progress —
// it is deleted and re-run like a failed one when the annotation is present
// (a completed Job whose result was rejected, e.g. an invalid termination
// message, must not be stuck as in progress forever).
func (r *LoopReconciler) ensureDeliverRedeliver(ctx context.Context, loop *coxv1alpha1.Loop) (bool, error) {
	// The annotation is PRESENT when the key exists (even with an empty
	// value): `coxswain.io/redeliver=` (set with no value) must trigger.
	if _, ok := loop.Annotations[redeliverAnnotation]; !ok {
		return false, nil
	}
	// Only a Succeeded Loop with delivery expected + a pinned commit can be
	// re-delivered; anything else (not Succeeded, mode off, no pin, already
	// delivered for this verifiedCommit) leaves everything else untouched —
	// the annotation is just removed (removeDeliverAnnotation at the end of
	// Reconcile, AFTER the trailing status write, so the two Loop writes in
	// one reconcile never race). redeliverEligible is the SINGLE guard for
	// re-delivery (I52: the "already delivered for this verifiedCommit"
	// check lives only here — never re-deliver a Loop whose status.delivery
	// is already set for its current verifiedCommit).
	if !redeliverEligible(loop) {
		logf.FromContext(ctx).Info("Removed redeliver annotation (delivery not eligible for re-delivery)", "loop", loop.Name)
		return false, nil
	}
	// A deliver Job that is still running (no outcome recorded yet) is left
	// alone: the Job is allowed to finish (succeeding records the delivery
	// and clears the annotation via the read-back; failing leaves the
	// annotation so the operator can re-trigger). Only a FAILED deliver Job
	// is a re-delivery target.
	jobName := deliverJobName(loop.Name)
	existing := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Name: jobName, Namespace: loop.Namespace}, existing)
	switch {
	case apierrors.IsNotFound(err):
		// No Job (never created, or already deleted): a fresh Job is
		// created by ensureDeliverJob in this reconcile; just remove the
		// annotation (and clear the stale Delivered condition if present).
	case err != nil:
		return false, fmt.Errorf("get deliver Job %s for redeliver: %w", jobName, err)
	case existing.Status.Failed == 0 && existing.Status.Succeeded == 0 && !deliverJobFailedCondition(existing):
		// In progress (or just created): leave the annotation in place (the
		// documented in-progress behaviour). A COMPLETED Job (Succeeded=1,
		// Failed=0) is NOT in progress — it fell through to the delete path
		// below (a completed Job whose result was rejected — e.g. an invalid
		// termination message — is re-run like a failed one: the fresh Job
		// re-pushes + re-reads the termination message). The reconcile's
		// END-of-pass removeDeliverAnnotation would otherwise remove the
		// annotation for a still-running Job (its fresh re-read sees the key
		// still present), so the keep decision is RETURNED (I61: carried
		// explicitly, not as an in-memory annotation) so the caller skips the
		// end-of-pass patch and leaves the annotation for the running Job.
		logf.FromContext(ctx).Info("Redeliver annotation kept: deliver Job still in progress (I49 in-progress case)",
			"loop", loop.Name, "job", jobName)
		return true, nil
	}
	// A failed Job (or a COMPLETED Job whose result was rejected — Succeeded=1
	// with Delivered=False/DeliveryFailed, e.g. an invalid termination
	// message), or none: delete it (Background propagation) and clear the
	// Delivered condition — the annotation is removed by Reconcile at the END
	// of this pass (removeDeliverAnnotation, after the trailing status write),
	// and the fresh Job for the same pinned verifiedCommit is created by
	// ensureDeliverJob below (in this pass when the Job was already gone; on
	// the next pass after the async delete of a live Job lands). The condition
	// clear rides the Reconcile's own trailing Status().Update (the in-memory
	// change is detected via DeepEqual against condsBefore). Idempotent either
	// way.
	if existing.UID != "" {
		prop := metav1.DeletePropagationBackground
		if err := r.Delete(ctx, existing, &client.DeleteOptions{PropagationPolicy: &prop}); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("delete failed deliver Job %s for redeliver: %w", jobName, err)
		}
		logf.FromContext(ctx).Info("Deleted failed deliver Job for redeliver (Background propagation)",
			"job", jobName, "loop", loop.Name)
	}
	// Clear the Delivered condition (status.delivery is already nil for a
	// failed delivery): the next ensureDeliverJob pass sets it back to
	// InProgress for the fresh Job.
	loop.Status.Conditions = r.deliverClearDeliveredCondition(loop)
	logf.FromContext(ctx).Info("Redeliver triggered: deleted the failed Job and cleared the Delivered condition; the fresh deliver Job is created in this pass (no Job) or on the next pass (failed Job delete async)",
		"loop", loop.Name, "verifiedCommit", loop.Status.CurrentVerify.VerifiedCommit)
	return false, nil
}

// deliverClearDeliveredCondition returns the Loop's conditions with the
// Delivered condition removed (status.delivery is already nil for a failed
// delivery; the next ensureDeliverJob pass sets the condition back to
// InProgress for the fresh Job).
func (r *LoopReconciler) deliverClearDeliveredCondition(loop *coxv1alpha1.Loop) []metav1.Condition {
	conds := make([]metav1.Condition, 0, len(loop.Status.Conditions))
	for _, c := range loop.Status.Conditions {
		if c.Type == coxv1alpha1.DeliveredCondition {
			continue
		}
		conds = append(conds, c)
	}
	return conds
}

// deliveryRequested reports whether this Loop wants delivery and has not
// recorded it yet: phase Succeeded (terminal; no re-tasking) + mode
// PullRequest + a pinned verifiedCommit (delivery is bound to the commit
// the operator verified) + no recorded delivery FOR THIS COMMIT (one Job
// per verifiedCommit; a recorded outcome for another commit is stale
// evidence, not idempotency).
//
// Idempotency is commit-scoped (status.delivery.commit == the pinned
// verifiedCommit -> skip), not "status.delivery != nil -> skip": a Loop
// that re-verifies after a recorded delivery pins a NEW verifiedCommit and
// MUST re-deliver (the stale guard deletes the old Job); the old recorded
// outcome must not suppress the new one. A failed delivery for the SAME
// commit is re-run by the operator's redeliverAnnotation (I52,
// ensureDeliverRedeliver).
//
// While a workspace restore is IN PROGRESS the answer is no (F77's F3.3 half):
// the pin names the workspace the restore is replacing, so a Job created now
// would deliver a commit the restored PVC will not hold. Without this term the
// gate re-created the Job on every in-progress pass — stopWorkloadsForRestore
// deletes it and ensureDeliverAndSettle (which runs after the restore step, not
// behind its hold) created it again in the same pass, because the pin is
// deliberately kept until the completion. The completion clears the pin
// (clearVerifyPinAtRestore) before the deliver step runs, so the queued delivery
// is dropped. A rollback then re-pins the restored commit at phase Verifying,
// where delivery stays closed until that commit's verify passes.
func deliveryRequested(loop *coxv1alpha1.Loop) (bool, string) {
	return deliveryRequestedIgnoringRestoreHold(loop, false)
}

// deliveryRequestedIgnoringRestoreHold is deliveryRequested with the
// in-progress-restore term optionally skipped. The restore term is evaluated
// LAST on purpose: ensureDeliverJob asks again with it skipped, and a true
// answer then means the restore hold is the ONLY thing refusing delivery —
// which is when the hold is surfaced as a Delivered condition (R26 I90: a
// degradation must be visible, like the I72 proxy hold beside it).
func deliveryRequestedIgnoringRestoreHold(loop *coxv1alpha1.Loop, ignoreRestoreHold bool) (bool, string) {
	if !deliveryPhaseActive(loop) {
		return false, "phase is not Succeeded (or the Verifying delivery hold)"
	}
	if loop.Spec.Delivery == nil || loop.Spec.Delivery.Mode != coxv1alpha1.DeliveryModePullRequest {
		return false, "delivery mode is not PullRequest"
	}
	if loop.Status.CurrentVerify == nil || loop.Status.CurrentVerify.VerifiedCommit == "" {
		return false, "no verifiedCommit pinned (status.currentVerify)"
	}
	if loop.Spec.Workspace.Repo == "" {
		return false, "spec.workspace.repo is empty"
	}
	if loop.Status.Delivery != nil && loop.Status.Delivery.Commit == loop.Status.CurrentVerify.VerifiedCommit {
		return false, "delivery already recorded for this verifiedCommit (status.delivery.commit)"
	}
	if !ignoreRestoreHold && restoreStepInProgress(loop) {
		return false, "a workspace restore is in progress (the pin names the workspace it replaces)"
	}
	return true, ""
}

// deliveryExpected is deliveryRequested minus the "already recorded" check
// (the deliver Job's NetworkPolicy is expected while the Job exists — phase
// Succeeded + mode PullRequest + a pinned commit, whether or not
// status.delivery is set; it is cleaned up only when the Loop is no longer
// Succeeded or the mode flips off).
func deliveryExpected(loop *coxv1alpha1.Loop) bool {
	return deliveryPhaseActive(loop) && deliveryEnabled(loop)
}

// deliveryEnabled reports whether this Loop will deliver once verified:
// mode PullRequest + a pinned verifiedCommit + a repo (the phase-independent
// half of deliveryExpected; P5f uses it at verify time to decide whether to
// hold Succeeded).
func deliveryEnabled(loop *coxv1alpha1.Loop) bool {
	if loop.Spec.Delivery == nil || loop.Spec.Delivery.Mode != coxv1alpha1.DeliveryModePullRequest {
		return false
	}
	return loop.Status.CurrentVerify != nil && loop.Status.CurrentVerify.VerifiedCommit != "" &&
		loop.Spec.Workspace.Repo != ""
}

// loopHoldingForDelivery (P5f, I98, D69 option i) reports whether the Loop
// passed verify but is held at phase Verifying (condition Verifying=True,
// reason Delivering) until the Delivered condition is terminal.
// NOTE: the hold is carried ONLY by this condition's reason; the operator is
// its single writer (verify outcome sets it, settleDeliveryHold clears it).
// Any new writer of the Verifying condition must preserve or deliberately
// clear the Delivering reason, or the hold is lost/stuck.
func loopHoldingForDelivery(loop *coxv1alpha1.Loop) bool {
	if loop.Status.Phase != coxv1alpha1.LoopPhaseVerifying {
		return false
	}
	for i := range loop.Status.Conditions {
		c := &loop.Status.Conditions[i]
		if c.Type == string(coxv1alpha1.LoopPhaseVerifying) {
			return c.Status == metav1.ConditionTrue && c.Reason == coxv1alpha1.ReasonVerifyingDelivering
		}
	}
	return false
}

// deliveryPhaseActive reports whether the Loop is in a phase where the deliver
// Job runs: Succeeded, or the P5f Verifying+Delivering hold.
func deliveryPhaseActive(loop *coxv1alpha1.Loop) bool {
	return loop.Status.Phase == coxv1alpha1.LoopPhaseSucceeded || loopHoldingForDelivery(loop)
}

// deliveryTerminal reports whether the Delivered condition is terminal: True,
// or False with a reason other than InProgress (DeliveryFailed, D64), or a
// delivery already recorded for the pinned verifiedCommit.
func deliveryTerminal(loop *coxv1alpha1.Loop) bool {
	if loop.Status.Delivery != nil && loop.Status.CurrentVerify != nil &&
		loop.Status.Delivery.Commit == loop.Status.CurrentVerify.VerifiedCommit {
		return true
	}
	for i := range loop.Status.Conditions {
		c := &loop.Status.Conditions[i]
		if c.Type == coxv1alpha1.DeliveredCondition {
			return c.Status == metav1.ConditionTrue ||
				(c.Status == metav1.ConditionFalse && c.Reason == coxv1alpha1.ReasonDeliveryFailed)
		}
	}
	return false
}

// verifyHoldSettledReason is the False reason on the Verifying condition once a
// held Loop's hold is released and there is no Delivered condition to name the
// outcome (spec.delivery was cleared mid-hold): verify passed, the hold is over.
// With a Delivered condition present its own reason (Delivered / DeliveryFailed)
// is carried over instead (F52 B2).
const verifyHoldSettledReason = "VerifySettled"

// settleDeliveryHold (P5f) moves a held Loop (Verifying+Delivering) to
// Succeeded once the Delivered condition is terminal (True, or False — D64: a
// failed delivery is still Succeeded). It sets both phase and desiredPhase and
// releases the hold condition (set False, not deleted — F52 B2). Returns true
// when it changed the Loop.
func settleDeliveryHold(loop *coxv1alpha1.Loop) bool {
	if !loopHoldingForDelivery(loop) {
		return false
	}
	// A hold whose delivery is no longer enabled (spec.delivery cleared or the
	// repo removed mid-hold; spec.delivery has no immutability rule) has no
	// deliver Job and no Delivered condition to wait for: it settles like a
	// delivery-off Loop instead of holding forever.
	if deliveryEnabled(loop) && !deliveryTerminal(loop) {
		return false
	}
	// F52 B2: the hold's marker is Verifying=True + reason Delivering
	// (loopHoldingForDelivery), so setting the condition False releases the hold
	// exactly as deleting the entry did — and the record that the Loop passed
	// verify stays visible in `kubectl cox describe` afterwards.
	verifyReason, verifyMessage := verifyHoldSettledReason,
		"verify passed and the Loop is Succeeded (delivery is no longer enabled)"
	if c := apimeta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.DeliveredCondition); c != nil {
		verifyReason = c.Reason
		verifyMessage = "verify passed and the Loop is Succeeded (delivery: " + c.Reason + ")"
	}
	setCondition(loop, string(coxv1alpha1.LoopPhaseVerifying), metav1.ConditionFalse, verifyReason, verifyMessage)
	loop.Status.Phase = coxv1alpha1.LoopPhaseSucceeded
	loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseSucceeded
	bumpLoopCompletion("succeeded", "verify_passed")
	return true
}

// deliverOutcome is the validated delivery outcome (the operator's record
// for status.delivery + the Delivered condition).
//
// T-104: Superseded carries the superseded PRs the push CLOSED (the
// one-open-PR-per-Loop-name invariant) — the operator records each in a
// Loop Event (the closure record beside the delivered PR's durable
// record, status.delivery).
type deliverOutcome struct {
	Branch     string
	Commit     string
	PRNumber   int64
	PRURL      string
	Superseded []int64
}

// ensureDeliverJob builds (idempotently) the deliver Job for a Loop that
// wants delivery, and maps its outcome: a just-created or in-progress Job
// requeues; a completed Job requeues (the termination message is read +
// validated on the next pass); a failed Job is terminal (Delivered=False
// reason DeliveryFailed — no retry). A Job stamped for a DIFFERENT
// verifiedCommit is deleted (Background propagation) and the reconcile
// requeues (D27 stale guard, like the verify Job's errVerifyStaleDeleted).
// deliverRestoreHoldMessage is the Delivered condition's message while a
// workspace restore holds delivery (F77's F3.3 half, R26 I90). Its prefix is the
// marker clearRestoreDeliverHold matches, so this file never removes a
// Delivered condition another path set.
const deliverRestoreHoldMessage = "deliver Job held: a workspace restore is in progress (the pinned commit names the workspace the restore is replacing, so no delivery is made for it while the restore runs)"

// clearRestoreDeliverHold removes the hold this file published once it no
// longer applies — the restore completed (a rollback re-pins the restored
// commit and verifies it again; a fork seed or lost-PVC restore leaves no pin)
// or was rejected. Only OUR message is removed: a
// Delivered=False set by the I72 proxy hold or by a Job outcome stays.
func clearRestoreDeliverHold(loop *coxv1alpha1.Loop) {
	c := apimeta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.DeliveredCondition)
	if c == nil || c.Reason != coxv1alpha1.ReasonDeliveryInProgress || c.Message != deliverRestoreHoldMessage {
		return
	}
	apimeta.RemoveStatusCondition(&loop.Status.Conditions, coxv1alpha1.DeliveredCondition)
}

func (r *LoopReconciler) ensureDeliverJob(ctx context.Context, loop *coxv1alpha1.Loop) (bool, error) {
	if ok, _ := deliveryRequested(loop); !ok {
		// R26 I90: a restore in progress holds the delivery VISIBLY. Without
		// this the Loop sat delivery-blocked with only the Restore condition to
		// explain it (a stuck DeletingPVC would look like nothing was wrong).
		// The I72 proxy hold below sets the same condition for the same reason;
		// the second ask with the restore term skipped proves the hold is the
		// ONLY refusal, so a Loop that never pinned a commit (or already
		// delivered one) gets no Delivered condition from this path.
		if held, _ := deliveryRequestedIgnoringRestoreHold(loop, true); held && restoreStepInProgress(loop) {
			setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionFalse,
				coxv1alpha1.ReasonDeliveryInProgress, deliverRestoreHoldMessage)
		} else {
			clearRestoreDeliverHold(loop)
		}
		return false, nil
	}
	jobName := deliverJobName(loop.Name)
	verified := loop.Status.CurrentVerify.VerifiedCommit

	existing := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Name: jobName, Namespace: loop.Namespace}, existing)
	switch {
	case apierrors.IsNotFound(err):
		// T-79: a failed Job is deleted by its TTL after 24h. The recorded
		// DeliveryFailed stands (one Job per verifiedCommit, D64): only the
		// redeliver annotation, which clears the condition, runs it again.
		if deliveryFailed(loop) {
			return false, nil
		}
		// I72: hold the deliver Job until the egress proxy is Ready when
		// delivery traverses the proxy. The clone-base container fetches the
		// base ref's commit over the network (through the egress proxy for an
		// external repo host); if the proxy pod is not Ready yet, clone-base
		// fails in milliseconds and delivery goes terminally Delivered=False/
		// DeliveryFailed (backoffLimit 0, one Job per verifiedCommit — the
		// operator does not retry). Same gate pattern as the sandbox's I42b
		// gate (loop_controller.go: the egress proxy pod must be owned by the
		// Loop and Ready). An in-cluster repo (repoPeer covers the push) keeps
		// the direct path and needs no proxy, so the gate applies only when
		// the deliver Job routes through the proxy (deliverNeedsProxyHosts
		// non-empty). The gate is on the CREATE path only: an existing deliver
		// Job (any outcome) is mapped as before — a Failed Job stays
		// Delivered=False/DeliveryFailed even while the egress proxy is not
		// Ready (the outcome, not the proxy, is the terminal state).
		if r.deliverNeedsProxyHosts(loop) != "" {
			egressPod := &corev1.Pod{}
			errE := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: egressProxyPodName(loop.Name)}, egressPod)
			egReady := errE == nil && metav1.IsControlledBy(egressPod, loop) && isPodReady(egressPod)
			if !egReady {
				setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionFalse,
					coxv1alpha1.ReasonDeliveryInProgress,
					"deliver Job held: the egress proxy pod is not Ready (clone-base would fail before the proxy is listening)")
				return true, nil
			}
		}
		// The PR description shows the agent's handoff claims, and a PR's body is
		// set once, when it is created: wait for them, for a bounded time.
		if handoffHoldsDelivery(loop, time.Now()) {
			setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionFalse,
				coxv1alpha1.ReasonDeliveryInProgress, deliverHandoffHoldMessage)
			return true, nil
		}
		job := r.buildDeliverJob(loop)
		if err := controllerutil.SetControllerReference(loop, job, r.Scheme); err != nil {
			return false, fmt.Errorf("set owner ref on deliver Job %s: %w", jobName, err)
		}
		if err := r.Create(ctx, job); err != nil {
			return false, fmt.Errorf("create deliver Job %s: %w", jobName, err)
		}
		logf.FromContext(ctx).Info("Created deliver Job", "job", jobName, "loop", loop.Name,
			"verifiedCommit", verified, "branch", deliverBranchName(deliverBranchPrefix(loop), loop.Name, string(loop.UID)))
		setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionFalse,
			coxv1alpha1.ReasonDeliveryInProgress, "deliver Job in progress")
		return true, nil
	case err != nil:
		return false, fmt.Errorf("get deliver Job %s: %w", jobName, err)
	default:
		// D27 stale guard: a Job stamped for a different verifiedCommit is
		// stale evidence — delete it (the annotation pins what it was built
		// for) and requeue (the name is still taken until the async delete
		// lands; the next pass recreates).
		if existing.Annotations[verifyCommitAnnotation] != verified {
			prop := metav1.DeletePropagationBackground
			if err := r.Delete(ctx, existing, &client.DeleteOptions{PropagationPolicy: &prop}); err != nil && !apierrors.IsNotFound(err) {
				return false, fmt.Errorf("delete stale deliver Job %s: %w", jobName, err)
			}
			logf.FromContext(ctx).Info("Deleted stale deliver Job (verifiedCommit mismatch)",
				"job", jobName, "stamped", existing.Annotations[verifyCommitAnnotation], "current", verified)
			return true, nil
		}
		return r.deliverJobOutcome(loop, existing)
	}
}

// deliveryFailed reports a recorded terminal DeliveryFailed.
func deliveryFailed(loop *coxv1alpha1.Loop) bool {
	c := apimeta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.DeliveredCondition)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == coxv1alpha1.ReasonDeliveryFailed
}

// deliverJobOutcome maps a same-commit deliver Job to (requeue, error):
// in progress -> Delivered=False InProgress + requeue; succeeded -> requeue
// (the termination message is read + validated on the next pass); failed ->
// Delivered=False reason DeliveryFailed + requeue (terminal: the Job is NOT
// retried — backoffLimit 0, one Job per verifiedCommit; the operator
// re-runs delivery with the coxswain.io/redeliver annotation — I52).
func (r *LoopReconciler) deliverJobOutcome(loop *coxv1alpha1.Loop, job *batchv1.Job) (bool, error) {
	switch {
	case job.Status.Succeeded > 0:
		setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionFalse,
			coxv1alpha1.ReasonDeliveryInProgress, "deliver Job succeeded; reading the push container's termination message")
		return true, nil
	case job.Status.Failed > 0 || deliverJobFailedCondition(job):
		setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionFalse,
			coxv1alpha1.ReasonDeliveryFailed,
			deliverTerminalFailureMessage(loop.Name, loop.Spec.Workspace.Repo))
		return true, nil
	default:
		setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionFalse,
			coxv1alpha1.ReasonDeliveryInProgress, "deliver Job in progress")
		return true, nil
	}
}

// deliverJobActiveDeadlineSeconds bounds the deliver Job (P5f, I98): a hung
// clone/push would otherwise hold the Loop at Verifying/Delivering forever.
// A deadline-exceeded Job gets the JobFailed condition (reason
// DeadlineExceeded) and maps to Delivered=False/DeliveryFailed (terminal,
// D64; re-run with coxswain.io/redeliver).
const deliverJobActiveDeadlineSeconds = int64(600)

// deliverJobFailedCondition reports whether the Job carries a true Failed
// condition (e.g. DeadlineExceeded), which can be set while status.failed is 0.
func deliverJobFailedCondition(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// buildDeliverJob builds the deliver Job (owned by the Loop, annotated with
// the verifiedCommit it was built for — D27 stale guard).
func (r *LoopReconciler) buildDeliverJob(loop *coxv1alpha1.Loop) *batchv1.Job {
	verified := loop.Status.CurrentVerify.VerifiedCommit
	jobName := deliverJobName(loop.Name)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: loop.Namespace,
			Labels:    deliverJobLabels(loop.Name),
			Annotations: map[string]string{
				verifyCommitAnnotation: verified,
			},
		},
		Spec: r.buildDeliverJobSpec(loop),
	}
}

// deliverJobLabels is the deliver Job's label set (the deliver pod
// NetworkPolicy selects on this; the Job stamps it on the pod template).
func deliverJobLabels(loopName string) map[string]string {
	return map[string]string{
		managedByLabel:           partOfCoxswain,
		policy.ComponentLabelKey: deliverComponent,
		deliverForLabel:          loopName,
	}
}

// buildDeliverJobSpec builds the deliver Job's spec: the init containers in
// order (clone-base, import-agent) + the push container (the MAIN container
// — its termination message rides in containerStatuses[push], read by the
// operator via the APIReader). backoffLimit 0 (one Job per verifiedCommit;
// a failure is not retried), RestartPolicy Never.
func (r *LoopReconciler) buildDeliverJobSpec(loop *coxv1alpha1.Loop) batchv1.JobSpec {
	verified := loop.Status.CurrentVerify.VerifiedCommit
	branch := deliverBranchName(deliverBranchPrefix(loop), loop.Name, string(loop.UID))
	base := deliverBaseBranch(loop)

	inits := []corev1.Container{
		r.deliverCloneBaseContainer(loop),
		r.deliverImportAgentContainer(loop),
	}
	main := r.deliverPushContainer(loop, verified, branch, base)

	volumes := []corev1.Volume{
		{Name: deliverScratchVol, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		// The agent's workspace PVC read-only (import-agent fetches the
		// pinned commit from it). Mounted into import-agent ONLY (the push
		// container never mounts the agent PVC).
		{Name: deliverAgentVol, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
			ClaimName: workspacePVCName(loop.Name), ReadOnly: true,
		}}},
	}
	if loop.Spec.Workspace.GitCredentialSecret != "" {
		volumes = append(volumes, corev1.Volume{
			Name: workspaceCredsVolume,
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: loop.Spec.Workspace.GitCredentialSecret,
				Items:      deliverCredItems(),
			}},
		},
			// T-83: the push container's curl config file (the provider API
			// header, read with -K, never on argv). Memory-backed so the token
			// never lands on node disk; mounted in the push container only.
			corev1.Volume{
				Name:         deliverAuthVol,
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
			})
	}
	// A4: the operator-built facts body (the deliver description ConfigMap,
	// <loop>-deliver-description). Mounted into the push container ONLY
	// (read-only, optional — optional so a transient ConfigMap read failure
	// never blocks the Job; the push script falls back to a minimal line when
	// the key is missing). The ConfigMap is ensured in this reconcile BEFORE
	// the Job is created (ensureDeliver), so it exists by the time the push
	// runs.
	volumes = append(volumes, corev1.Volume{
		Name: deliverDescriptionVol,
		VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: deliverDescriptionConfigName(loop.Name)},
			Optional:             &deliverTrue,
		}},
	})

	backoff := int32(0)
	deadline := deliverJobActiveDeadlineSeconds
	never := corev1.RestartPolicyNever
	deliverJobFalse := false
	jobSpec := batchv1.JobSpec{
		TTLSecondsAfterFinished: jobTTL(),
		BackoffLimit:            &backoff,
		ActiveDeadlineSeconds:   &deadline,
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: deliverJobLabels(loop.Name)},
			Spec: corev1.PodSpec{
				RestartPolicy: never,
				// F66: the deliver Job's containers run agent-chosen code
				// (clone-base, import-agent fetch from the agent's repo and the
				// push runs the agent's tree). They make no API calls, so no
				// token belongs in them. D12 (REVIEW-PHASE0-R4.md:130) names the
				// VERIFY Job; this is the deliberate extension to the deliver Job
				// — it also holds the push credential, so it is the last pod that
				// should carry an API token. Without the field the DEFAULT SA's
				// token was mounted into those containers alongside that
				// credential.
				ServiceAccountName:           "",
				AutomountServiceAccountToken: &deliverJobFalse,
				Volumes:                      volumes,
				InitContainers:               inits,
				Containers:                   []corev1.Container{main},
			},
		},
	}
	// C2 + D101: the deliver Job's pod template carries the CURRENT Loop node
	// placement (Jobs are immutable and short-lived: a flag change re-places
	// NEW deliver Jobs only — documented in OPERATOR.md).
	// fence-wait (D38): nothing in the deliver pod (the push holds the git
	// credential) starts before the deliver NetworkPolicy is up.
	r.prependFenceWait(&jobSpec.Template.Spec, deliverNonRootUID, deliverNonRootUID)
	r.applyLoopPlacement(&jobSpec.Template.Spec)
	return jobSpec
}

// deliverCredItems restricts the git-cred Secret mount to the two keys
// (username, password) — the same shape as the workspace creds mount.
func deliverCredItems() []corev1.KeyToPath {
	return []corev1.KeyToPath{
		{Key: workspaceCredsUsernameKey, Path: workspaceCredsUsernameKey},
		{Key: workspaceCredsPasswordKey, Path: workspaceCredsPasswordKey},
	}
}

// deliverCredLines returns the git containers' basic-auth lines (the
// workspace clone container's pattern): the header is built from the mounted
// files and exported as git's GIT_CONFIG_* env (gitBasicAuthEnv, T-83), so
// every later git call in the script sends it and none carries it on argv.
// Nothing is persisted; the inline 'credential.helper' forms are not usable:
// the 'store' helper writes a lock a read-only mount refuses, and a '!sh -c'
// helper is not parsed by busybox ash.
func deliverCredLines(creds bool) string {
	if !creds {
		return ""
	}
	return "AUTH=$(printf '%s:%s' \"$(cat /workspace-creds/" + workspaceCredsUsernameKey + ")\" \"$(cat /workspace-creds/" + workspaceCredsPasswordKey + ")\" | base64 -w 0)\n" +
		gitBasicAuthEnv + "\n"
}

// deliverSafeDir is the per-command safe.directory flag for the scratch
// path (the volume is owned by an arbitrary uid while the container runs as
// 65532 — without it git refuses the repo as 'detected dubious ownership').
func deliverSafeDir() string { return "-c safe.directory=" + deliverScratchPath }

// deliverSafeDirs is the per-command safe.directory flags for BOTH the
// scratch path and the agent-src .git (import-agent needs both).
func deliverSafeDirs() string {
	return "-c safe.directory=" + deliverScratchPath + " -c safe.directory=" + deliverAgentSrc + "/.git"
}

// T-21 (ADR-0014 part 2): the deliver Job's proxy-dialed network steps retry
// on a connection failure. The egress proxy is deleted and recreated when its
// spec drifts, and the T-18 homelab run proved the recreation lands exactly
// in the deliver window (clone-base dialed the proxy 14s after the operator
// deleted the pod and died: connection refused, one attempt, backoffLimit 0).
// The retry is bounded so a genuinely-down proxy still fails the Job: up to
// deliverProxyRetryAttempts attempts, deliverProxyRetryDelaySeconds apart
// (~120s total, inside the Job's 600s active deadline).
const (
	deliverProxyRetryAttempts     = 24
	deliverProxyRetryDelaySeconds = 5
)

// deliverProxyRetryShell is the bounded-retry helper the proxy-routed deliver
// scripts wrap their network steps in (T-21, ADR-0014 part 2): dpr_run runs a
// shell function ($1) in a subshell capturing its combined output; on success
// it re-emits the output and returns 0; on a CONNECTION failure (the
// egress-proxy-down signature: refused/reset/timeout/DNS — the proxy's
// delete/recreate window) it retries up to the budget (24 attempts, 5s apart,
// ~120s); on a terminal failure (a non-connection error — auth, a refusal, a
// provider error — or the budget exhausted) it prints the captured output and
// returns the failure, with the ADR's termination line when the budget is
// exhausted. Rendered ONLY when the Job routes through the egress proxy
// (deliverNeedsProxyHosts non-empty): an in-cluster repo has no proxy to
// churn, so its scripts keep the direct, un-retried path (byte-unchanged).
func deliverProxyRetryShell() string {
	return `# T-21 (ADR-0014): the egress proxy is deleted and recreated when its spec
# drifts; the recreation window leaves CONNECTs refused. A network step that
# fails on that signature is retried (bounded, below); a non-connection
# failure (auth, a refusal, a provider error) is NOT a proxy symptom and fails
# fast, un-retried.
dpr_retryable() {
  case "$1" in
    *"Connection refused"* | *"Failed to connect"* | *"Empty reply from server"* | *"Connection reset by peer"* | *"Connection timed out"* | *"Could not resolve proxy"* | *"Could not resolve host"*)
      return 0 ;;
    *)
      return 1 ;;
  esac
}
dpr_attempts=` + strconv.Itoa(deliverProxyRetryAttempts) + `
dpr_delay=` + strconv.Itoa(deliverProxyRetryDelaySeconds) + `
# dpr_run <function>: run the function with the retry budget; its combined
# output is re-emitted on stdout on success, and printed on failure.
dpr_run() {
  dpr_attempt=1
  while :; do
    dpr_out=$("$1" 2>&1) && dpr_rc=0 || dpr_rc=$?
    if [ "$dpr_rc" -eq 0 ]; then
      if [ -n "${dpr_out}" ]; then
        printf '%s\n' "${dpr_out}"
      fi
      return 0
    fi
    if ! dpr_retryable "${dpr_out}"; then
      printf '%s\n' "${dpr_out}" >&2
      return "$dpr_rc"
    fi
    if [ "$dpr_attempt" -ge "$dpr_attempts" ]; then
      printf '%s\n' "${dpr_out}" >&2
      echo "egress proxy unavailable for 120s (proxy may be restarting; check the operator log)" >&2
      return 1
    fi
    dpr_first=$(printf '%s\n' "${dpr_out}" | grep -v '^[[:space:]]*$' | tail -n 1)
    echo "deliver: attempt ${dpr_attempt}/${dpr_attempts} failed (connection failure; the egress proxy may be restarting): ${dpr_first}; retrying in ${dpr_delay}s" >&2
    sleep "${dpr_delay}"
    dpr_attempt=$((dpr_attempt + 1))
  done
}
`
}

// deliverCloneBaseContainer fetches the BASE ref's commit from the remote
// into the scratch volume (the PR base's evidence + the remote mirror the
// push pushes from). Carries the git credential (basic auth).
func (r *LoopReconciler) deliverCloneBaseContainer(loop *coxv1alpha1.Loop) corev1.Container {
	base := deliverBaseBranch(loop)
	repo := loop.Spec.Workspace.Repo
	creds := loop.Spec.Workspace.GitCredentialSecret != ""
	authLine := deliverCredLines(creds)
	safe := deliverSafeDir()
	hooks := " -c core.hooksPath=/dev/null"
	env := r.deliverProxyEnv(loop)
	if r.deliverNeedsProxyHosts(loop) != "" {
		// T-21 (ADR-0014 part 2): the fetch dials the egress proxy; a proxy
		// recreation leaves it down for the window, and the Job is terminal
		// (backoffLimit 0) — so the whole clone step runs under the bounded
		// retry. The step is idempotent: it wipes and re-inits the scratch
		// .git on every attempt (a retried fetch re-runs the whole step).
		script := `#!/bin/sh
set -eu
export GIT_TERMINAL_PROMPT=0
DEST=` + deliverScratchPath + `
REPO=` + shellQuote(repo) + `
BASE=` + shellQuote(base) + `
` + authLine + deliverProxyRetryShell() + `# The clone step: wipe + re-init + fetch + detach. Idempotent — the fetch
# is the proxy-dialed step; init/remote/checkout are local and re-run
# before every fetch attempt.
clone_step() {
  # The volume is a MOUNT POINT (cannot be rm -rf'd); wipe its contents.
  if [ -d "${DEST}/.git" ]; then rm -rf "${DEST}/.git"; fi
  mkdir -p "${DEST}"
  git ` + safe + hooks + ` init "${DEST}"
  git -C "${DEST}" ` + safe + hooks + ` remote add origin "${REPO}"
  git ` + safe + hooks + ` -C "${DEST}" fetch origin "${BASE}"
  git -C "${DEST}" ` + safe + hooks + ` checkout --detach FETCH_HEAD
}
dpr_run clone_step || {
  echo "deliver clone-base: the base fetch failed (see the attempt log above); refusing to import or push"
  exit 1
}
echo "deliver clone-base: base ${BASE} at $(git -C "${DEST}" ` + safe + hooks + ` rev-parse HEAD)"
`
		return r.deliverCloneBaseContainerRendered(script, creds, env)
	}
	// The in-cluster (or no-proxy) path: the script is byte-identical to the
	// pre-T-21 text (no retry helper — there is no proxy to churn).
	script := `#!/bin/sh
set -eu
export GIT_TERMINAL_PROMPT=0
DEST=` + deliverScratchPath + `
REPO=` + shellQuote(repo) + `
BASE=` + shellQuote(base) + `
# The volume is a MOUNT POINT (cannot be rm -rf'd); wipe its contents.
if [ -d "${DEST}/.git" ]; then rm -rf "${DEST}/.git"; fi
mkdir -p "${DEST}"
git ` + safe + hooks + ` init "${DEST}"
git -C "${DEST}" ` + safe + hooks + ` remote add origin "${REPO}"
` + authLine + `git ` + safe + hooks + ` -C "${DEST}" fetch origin "${BASE}"
git -C "${DEST}" ` + safe + hooks + ` checkout --detach FETCH_HEAD
echo "deliver clone-base: base ${BASE} at $(git -C "${DEST}" ` + safe + hooks + ` rev-parse HEAD)"
`
	return r.deliverCloneBaseContainerRendered(script, creds, env)
}

// deliverCloneBaseContainerRendered assembles the clone-base container from
// the rendered script (the two render paths above share it).
func (r *LoopReconciler) deliverCloneBaseContainerRendered(script string, creds bool, env []corev1.EnvVar) corev1.Container {
	mounts := []corev1.VolumeMount{
		{Name: deliverScratchVol, MountPath: deliverScratchPath},
	}
	if creds {
		mounts = append(mounts, corev1.VolumeMount{Name: workspaceCredsVolume, MountPath: workspaceCredsMount, ReadOnly: true})
	}
	return corev1.Container{
		Name:         deliverCloneBase,
		Image:        r.workspaceGitImage(),
		Resources:    verifyTrustedResources(),
		Env:          env,
		Command:      []string{verifySh, "-c", script},
		VolumeMounts: mounts,
		SecurityContext: &corev1.SecurityContext{
			RunAsUser:                &[]int64{deliverNonRootUID}[0],
			RunAsGroup:               &[]int64{deliverNonRootUID}[0],
			RunAsNonRoot:             &deliverTrue,
			AllowPrivilegeEscalation: &deliverFalse,
			ReadOnlyRootFilesystem:   &deliverTrue,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
}

// deliverImportAgentContainer imports the pinned verifiedCommit from the
// agent's workspace PVC (read-only) into the scratch volume's EXISTING base
// clone (the clone-base init left /deliver checked out at the base). NO
// credential, NO network, NO server process in the agent's repo (F67: the
// objects are READ through an alternate object store and copied with
// pack-objects — a fetch would run upload-pack under the agent's repo config),
// no hooks (core.hooksPath=/dev/null), and the resolved commit is ASSERTED ==
// the pinned verifiedCommit (a mismatch fails the Job — D27 evidence
// integrity: the deliver Job pushes ONLY the commit the operator verified).
// The copy brings the agent commit's parent chain (base..pinned), so the push
// container's PR has the base's objects. (The S6 first-pass script wiped +
// re-inited the scratch .git here, leaving clone-base's checked-out files as
// untracked — the pinned checkout aborted on them; kind run gocli-task1,
// 2026-10-03.)
func (r *LoopReconciler) deliverImportAgentContainer(loop *coxv1alpha1.Loop) corev1.Container {
	verified := loop.Status.CurrentVerify.VerifiedCommit
	script := `#!/bin/sh
set -eu
export GIT_TERMINAL_PROMPT=0
SRC=` + deliverAgentSrc + `
DEST=` + deliverScratchPath + `
PINNED=` + shellQuote(verified) + `
PLAN_SRC=${SRC}/.coxswain/PLAN.md
PLAN_DST=${DEST}/plan.md
PLAN_MAX=` + strconv.Itoa(deliverPlanCopyMaxBytes) + `
# The agent's plan (.coxswain/PLAN.md on the workspace PVC) is agent data
# that is EXCLUDED from the agent commit (I80/D51 — the commit never carries
# it), so it can never exist in the ${DEST} checkout. The push container does
# not mount the agent PVC, so the plan is CARRIED into the scratch volume
# OUTSIDE the git tree (${DEST}/plan.md, a sibling of the checkout) where the
# push container reads it from disk. It is treated as untrusted, agent-
# controlled data: copied only if it is a REGULAR FILE and NOT A SYMLINK
# (a symlinked PLAN.md is agent-controlled — it could point anywhere on the
# PVC — and is never followed), and capped at read time (head -c to the cap
# plus slack; the push python truncates to the whole-line cap).
if [ -f "${PLAN_SRC}" ] && [ ! -L "${PLAN_SRC}" ]; then
  head -c "${PLAN_MAX}" "${PLAN_SRC}" > "${PLAN_DST}"
  echo "deliver import-agent: carried the agent plan to ${PLAN_DST} (capped at ${PLAN_MAX} bytes)"
else
  rm -f "${PLAN_DST}"
  echo "deliver import-agent: no agent plan (absent or a symlink) — the push renders the no-plan line"
fi
# The base clone (clone-base's work) must exist: import into it, never wipe
# or re-init (wiping .git leaves the checked-out base files untracked and
# the pinned checkout aborts on them).
if [ ! -d "${DEST}/.git" ]; then
  echo "deliver import-agent: ${DEST} is not a git repo (clone-base must run first); refusing"
  exit 1
fi
# F67: import the pinned commit's objects WITHOUT a fetch. A git fetch
# from file://${SRC}/.git runs upload-pack inside the agent's repo, where git
# obeys THAT repository's config; the only thing that stops the exec-capable
# keys today (uploadpack.packObjectsHook) is a rule of the git version in the
# image, and the image is operator-configurable. Object files are plain data:
# read the agent's object store through an alternate (a PATH — no config is
# read from it) and copy the pinned commit's closure into ${DEST}'s OWN store,
# which is also what the push container needs (it does not mount the agent
# PVC, and the alternate does not outlive this container).
export GIT_ALTERNATE_OBJECT_DIRECTORIES="${SRC}/.git/objects"
if ! (
  cd "${DEST}" &&
  git -c core.hooksPath=/dev/null ` + deliverSafeDirs() + ` rev-list --objects "${PINNED}" \
    | cut -d' ' -f1 \
    | git -c core.hooksPath=/dev/null ` + deliverSafeDirs() + ` pack-objects .git/objects/pack/pack
); then
  echo "deliver import-agent: could not copy the pinned commit's objects out of the agent workspace; refusing"
  exit 1
fi
unset GIT_ALTERNATE_OBJECT_DIRECTORIES
# The pinned commit must now resolve from ${DEST}'s OWN store (the alternate
# is gone). A rev-parse --verify <sha>^{commit} — not a bare rev-parse, which
# echoes any 40-hex string without checking the object exists, making the old
# "fetched != pinned" comparison vacuous. A pin that is not in the agent's
# .git, or a copy that did not land, fails the Job here: never push a tree the
# operator did not verify (D27).
GOT=$(git -c core.hooksPath=/dev/null ` + deliverSafeDirs() + ` -C "${DEST}" rev-parse --verify --quiet "${PINNED}^{commit}") || {
  echo "deliver import-agent: pinned ${PINNED} is not in the agent workspace .git; refusing"
  exit 1
}
if [ "$GOT" != "${PINNED}" ]; then
  echo "deliver import-agent: pinned ${PINNED} != imported ${GOT}; refusing"
  exit 1
fi
git -c core.hooksPath=/dev/null ` + deliverSafeDirs() + ` -C "${DEST}" checkout -q --detach "${PINNED}"
echo "deliver import-agent: imported ${PINNED} from the agent workspace PVC"
`
	return corev1.Container{
		Name:      deliverImport,
		Image:     r.workspaceGitImage(),
		Resources: verifyTrustedResources(),
		Command:   []string{verifySh, "-c", script},
		VolumeMounts: []corev1.VolumeMount{
			{Name: deliverScratchVol, MountPath: deliverScratchPath},
			// The agent workspace PVC read-only (the exact bytes the verify
			// Job trusted into status.currentVerify).
			{Name: deliverAgentVol, MountPath: deliverAgentSrc, ReadOnly: true},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsUser:                &[]int64{deliverNonRootUID}[0],
			RunAsGroup:               &[]int64{deliverNonRootUID}[0],
			RunAsNonRoot:             &deliverTrue,
			AllowPrivilegeEscalation: &deliverFalse,
			ReadOnlyRootFilesystem:   &deliverTrue,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
}

// deliverPushAPIAuthExpr is the push script's provider-API auth setup
// (emitted after the AUTH assignment — a reference above it dies under set
// -u; see the script's comment). T-83: the header goes into a curl config
// file on the memory-backed deliver-auth volume, written with shell builtins
// only (umask + printf: no process argv ever holds the token) and read by
// every curl call with -K (deliverCurlAuthFlag) — a -H argument would be on
// the process argv, which KubeArmor records. GitHub: the Secret's PASSWORD
// as a Bearer token; Gitea: the basic pair as a Basic header ($AUTH). The
// file is mode 0600 (umask 077, in a subshell so the rest of the script
// keeps its umask). The header value is double-quoted in curl's config
// syntax; a base64 token or a GitHub token holds no '"' or '\'. No
// credential: no file.
func deliverPushAPIAuthExpr(creds bool, prov deliverProvider) string {
	if !creds {
		return ""
	}
	value := "Basic $AUTH"
	if prov == deliverProviderGitHub {
		value = "Bearer $(cat /workspace-creds/" + workspaceCredsPasswordKey + ")"
	}
	return "( umask 077; printf 'header = \"%s\"\\n' \"Authorization: " + value + "\" > " + deliverCurlConfig + " )\n"
}

// deliverCurlAuthFlag is the push script's curl auth argument (T-83): -K and
// the config file path (deliverPushAPIAuthExpr), never the header itself.
// No credential: no flag (the old empty -H "" is gone).
func deliverCurlAuthFlag(creds bool) string {
	if !creds {
		return ""
	}
	return " -K " + deliverCurlConfig
}

// deliverPushContainer pushes the imported commit to the delivery branch
// (NEVER --force; refusing a push whose target ref equals baseBranch or a
// default branch — main/master, or the repo's default branch) and creates
// the pull request via the provider API (idempotent: an open PR for the
// branch is reused; any OTHER open PR on the delivery branch of an earlier
// Loop of this name, exactly <prefix><loop>-<8 hex>, is closed first —
// T-104's one-open-PR-per-Loop-name invariant, T-137's exact match). Asserts the scratch clone's HEAD == the pinned
// verifiedCommit and pushes the pinned SHA explicitly (never "HEAD" — a
// regression that leaves HEAD elsewhere is refused, not silently
// delivered). Writes
// {branch, commit, prNumber, prURL} plus the optional superseded line to
// /dev/termination-log (prURL is the provider's own html_url). Carries the
// credential; does NOT mount the agent PVC.
//
// The API auth: for a GitHub delivery the Secret's PASSWORD is the Bearer
// token (the Secret is basic auth with username "x-access-token" and
// password = the token); for a Gitea-compatible delivery the same basic
// pair is sent as a Basic header.
func (r *LoopReconciler) deliverPushContainer(loop *coxv1alpha1.Loop, verified, branch, base string) corev1.Container {
	repo := loop.Spec.Workspace.Repo
	creds := loop.Spec.Workspace.GitCredentialSecret != ""
	prov, _ := deliverProviderForRepo(repo)
	apiBase := deliverAPIBase(repo, prov)
	draft := deliverDraft(loop)
	draftTitlePrefix := draftTitlePrefixFor(draft, prov)

	mounts := []corev1.VolumeMount{
		{Name: deliverScratchVol, MountPath: deliverScratchPath},
		// A4: the operator-built facts body (the deliver description
		// ConfigMap, read-only; optional — the volume mount is optional, so a
		// missing ConfigMap leaves the key absent and the script falls back
		// to the minimal line). The push container is the ONLY container that
		// reads it (the description is assembled in the PR create payload
		// here; nothing else in the Job touches it).
		{Name: deliverDescriptionVol, MountPath: deliverDescriptionSrc, ReadOnly: true},
	}
	if creds {
		mounts = append(mounts, corev1.VolumeMount{Name: workspaceCredsVolume, MountPath: "/workspace-creds", ReadOnly: true})
	}
	if creds {
		// T-83: the curl config file's memory-backed volume, in this
		// container only (the root filesystem is read-only).
		mounts = append(mounts, corev1.VolumeMount{Name: deliverAuthVol, MountPath: deliverAuthPath})
	}
	apiAuthExpr := deliverPushAPIAuthExpr(creds, prov)
	curlAuth := deliverCurlAuthFlag(creds)
	env := r.deliverProxyEnv(loop)

	// T-21 (ADR-0014 part 2): when the Job routes through the egress proxy
	// (an external repo host), the four network steps — the default-branch
	// GET, the git push, the PR lookup, the PR create — run under the
	// bounded proxy retry (deliverProxyRetryShell), and the push is
	// additionally followed by the remote-ref check. An in-cluster repo has
	// no proxy hop: every step keeps its direct, un-retried form.
	needsProxy := r.deliverNeedsProxyHosts(loop) != ""
	retryShell := ""
	if needsProxy {
		retryShell = deliverProxyRetryShell()
	}
	defaultBranchUnit := `DEFAULT_BRANCH=$(curl -sfS` + curlAuth + ` "${API_BASE}/repos/${OWNER}/${REPO_NAME}" | python3 -c 'import json,sys; v=json.load(sys.stdin).get("default_branch"); print(v if isinstance(v,str) else "")') || { echo "deliver push: cannot determine the default branch (repo GET failed); refusing"; exit 1; }`
	if needsProxy {
		defaultBranchUnit = `repo_get() {
  curl -sfS` + curlAuth + ` "${API_BASE}/repos/${OWNER}/${REPO_NAME}"
}
REPO_JSON=$(dpr_run repo_get) || { echo "deliver push: cannot determine the default branch (repo GET failed); refusing"; exit 1; }
DEFAULT_BRANCH=$(printf '%s' "${REPO_JSON}" | python3 -c 'import json,sys; v=json.load(sys.stdin).get("default_branch"); print(v if isinstance(v,str) else "")') || { echo "deliver push: cannot determine the default branch (repo GET failed); refusing"; exit 1; }`
	}
	pushUnit := "git -C \"${SRC}\" " + deliverSafeDir() + " -c core.hooksPath=/dev/null push origin \"${PINNED}:refs/heads/${BRANCH}\""
	if needsProxy {
		pushUnit = `push_ref() {
  git -C "${SRC}" ` + deliverSafeDir() + ` -c core.hooksPath=/dev/null push origin "${PINNED}:refs/heads/${BRANCH}"
}
dpr_run push_ref || { echo "deliver push: git push failed (see the attempt log above); refusing to report delivery"; exit 1; }
# A push that neither applied nor retried into success must not be reported
# delivered — verify the remote ref carries the pinned commit BEFORE anything
# is recorded (fail-closed, D27).
remote_ref() {
  git -C "${SRC}" ` + deliverSafeDir() + ` -c core.hooksPath=/dev/null ls-remote origin "refs/heads/${BRANCH}"
}
REMOTE_REF=$(dpr_run remote_ref) || { echo "deliver push: could not verify the remote ref (ls-remote failed); refusing to report delivery"; exit 1; }
REMOTE_SHA=$(printf '%s\n' "${REMOTE_REF}" | head -n 1 | cut -f1)
if [ "${REMOTE_SHA}" != "${PINNED}" ]; then
  echo "deliver push: the remote ref does not carry the pinned commit (ls-remote: ${REMOTE_REF}); refusing to report delivery"
  exit 1
fi`
	}
	// T-104 (ruling 1): the open-PR lookup FAILS CLOSED — a lookup error
	// (curl failing: an HTTP error, a timeout, a connection failure) is a
	// deliver error, never a "no open PR": the old `|| EXISTING=""`
	// degenerated a lookup blip into a duplicate PR create (the T-72 class,
	// one task delivered as two PRs). OPEN_PRS is the ONE-page open-PR
	// list for the superseded check (ruling 2); it fails closed the same
	// way (a superseded PR left open would break the one-open-PR-per-Loop-
	// name invariant).
	existingUnit := `EXISTING=$(curl -sfS` + curlAuth + ` "${API_BASE}/repos/${OWNER}/${REPO_NAME}/pulls?state=open&head=${OWNER}:${BRANCH}") || { echo "deliver push: the open-PR lookup failed (curl error); refusing (fail-closed: a lookup blip must not open a duplicate PR — T-104)"; exit 1; }
OPEN_PRS=$(curl -sfS` + curlAuth + ` "${API_BASE}/repos/${OWNER}/${REPO_NAME}/pulls?state=open") || { echo "deliver push: the open-PR list (superseded check) failed (curl error); refusing (fail-closed: the one-open-PR-per-Loop-name invariant must hold — T-104)"; exit 1; }`
	if needsProxy {
		existingUnit = `pulls_lookup() {
  curl -sfS` + curlAuth + ` "${API_BASE}/repos/${OWNER}/${REPO_NAME}/pulls?state=open&head=${OWNER}:${BRANCH}"
}
pulls_list() {
  curl -sfS` + curlAuth + ` "${API_BASE}/repos/${OWNER}/${REPO_NAME}/pulls?state=open"
}
EXISTING=$(dpr_run pulls_lookup) || { echo "deliver push: the open-PR lookup failed (curl error); refusing (fail-closed: a lookup blip must not open a duplicate PR — T-104)"; exit 1; }
OPEN_PRS=$(dpr_run pulls_list) || { echo "deliver push: the open-PR list (superseded check) failed (curl error); refusing (fail-closed: the one-open-PR-per-Loop-name invariant must hold — T-104)"; exit 1; }`
	}
	// T-104 (ruling 2): close a superseded PR — an open PR for an EARLIER
	// instance of this Loop name (its head ref is exactly
	// <prefix><loop-name>-<8 hex>, T-137) — with a state=closed PATCH.
	// Fail-closed: a failed close aborts the push before create/reuse (a
	// superseded PR left open would break the invariant).
	closeUnit := `  if ! curl -sfS` + curlAuth + ` -X PATCH -H "Content-Type: application/json" -d '{"state":"closed"}' "${API_BASE}/repos/${OWNER}/${REPO_NAME}/pulls/${N}" >/dev/null; then
    echo "deliver push: closing superseded PR ${N} (an earlier instance of Loop ${LOOP_NAME}) failed (see the pod log); refusing (fail-closed: the one-open-PR-per-Loop-name invariant must hold — T-104)"
    exit 1
  fi`
	if needsProxy {
		closeUnit = `  pulls_close() {
    curl -sfS` + curlAuth + ` -X PATCH -H "Content-Type: application/json" -d '{"state":"closed"}' "${API_BASE}/repos/${OWNER}/${REPO_NAME}/pulls/${N}"
  }
  dpr_run pulls_close >/dev/null || { echo "deliver push: closing superseded PR ${N} (an earlier instance of Loop ${LOOP_NAME}) failed (see the attempt log above); refusing (fail-closed: the one-open-PR-per-Loop-name invariant must hold — T-104)"; exit 1; }`
	}
	createdUnit := `  CREATED=$(curl -sfS -X POST` + curlAuth + ` -H "Content-Type: application/json" -d "${PAYLOAD}" "${API_BASE}/repos/${OWNER}/${REPO_NAME}/pulls") || { echo "deliver push: PR create failed (see API response)"; exit 1; }`
	if needsProxy {
		createdUnit = `pulls_create() {
  curl -sfS -X POST` + curlAuth + ` -H "Content-Type: application/json" -d "${PAYLOAD}" "${API_BASE}/repos/${OWNER}/${REPO_NAME}/pulls"
}
CREATED=$(dpr_run pulls_create) || { echo "deliver push: PR create failed (see API response)"; exit 1; }`
	}

	script := `#!/bin/sh
set -eu
export GIT_TERMINAL_PROMPT=0
SRC=` + deliverScratchPath + `
REPO=` + shellQuote(repo) + `
BRANCH=` + shellQuote(branch) + `
# T-104: the Loop's own name + the delivery-branch prefix (the default
# "coxswain/", or spec.delivery.branchPrefix). The delivery branch is
# <prefix><loop-name>-<uid8> (I81), and uid8 is 8 lowercase hex characters.
# The superseded check closes the OTHER open PRs whose head ref has exactly
# that shape: they belong to an earlier instance of this Loop name. A longer
# name is another Loop (T-137: x must not close the PR of x-2).
LOOP_NAME=` + shellQuote(loop.Name) + `
BRANCH_PREFIX=` + shellQuote(deliverBranchPrefix(loop)) + `
BASE=` + shellQuote(base) + `
PINNED=` + shellQuote(verified) + `
API_BASE=` + shellQuote(apiBase) + `
DRAFT=` + strconv.FormatBool(draft) + `
TITLE_PREFIX=` + shellQuote(draftTitlePrefix) + `
PR_TITLE=` + shellQuote(kubeletLiteral(deliverytitle.Title(loop.Spec.Goal))) + `
DESC_DIR=` + deliverDescriptionSrc + `
PATH_PART=${REPO#*://}
REMAIN=${PATH_PART#*/}
OWNER=${REMAIN%%/*}
REPO_NAME=${REMAIN#*/}
case "${REPO_NAME}" in
  *.git) REPO_NAME=${REPO_NAME%.git} ;;
esac
# --- the credential (basic pair as base64 — the git push and the provider
# API both use it: the API auth is set up HERE, before any reference to it;
# the s6b/s6c kind runs proved a reference above the assignment dies under
# set -u with 'AUTH: parameter not set').
` + (func() string {
		if creds {
			return deliverCredLines(true)
		}
		return ""
	})() + apiAuthExpr + retryShell + `
# --- refusal: the delivery branch must NOT equal the base branch or a
# default branch (main/master, or the repo's ACTUAL default branch — read
# from GET /repos/{owner}/{repo}, the same API + auth as the PR calls).
# Pushing onto a default branch would deliver the agent's code straight to
# the operator's mainline — the PR gate is the point of delivery. The
# main/master check is belt-and-suspenders (works without the API).
if [ "${BRANCH}" = "${BASE}" ] || [ "${BRANCH}" = "main" ] || [ "${BRANCH}" = "master" ]; then
  echo "deliver push: refusing to push branch ${BRANCH} (equals the base branch or a default branch)"
  exit 1
fi
# The repo's ACTUAL default branch: read from GET /repos/{owner}/{repo}
# (same API + auth as the PR calls). This lookup FAILS CLOSED: if the API
# call errors or returns no default_branch, the push is refused — a
# missing or unreadable default branch must NOT be treated as "no default
# branch to refuse" (that would let a regression that breaks the lookup
# deliver straight onto the repo's mainline).
# JSON is parsed with python3 (the push image has it; no jq) reading ONLY the
# top-level key — a greedy sed picks the LAST match anywhere in the body, so
# a nested repository object (GitHub's parent/template_repository) with its
# own default_branch would win (I53).
` + defaultBranchUnit + `
if [ -z "${DEFAULT_BRANCH}" ]; then
  echo "deliver push: cannot determine the default branch (repo GET returned no default_branch); refusing"
  exit 1
fi
if [ "${BRANCH}" = "${DEFAULT_BRANCH}" ]; then
  echo "deliver push: refusing to push branch ${BRANCH} (equals the repo's default branch ${DEFAULT_BRANCH})"
  exit 1
fi
# --- the push pushes the PINNED verifiedCommit, not whatever HEAD happens
# to be (a regression that leaves HEAD elsewhere must not deliver another
# commit): assert the scratch clone's HEAD == the pinned commit, then push
# the pinned SHA explicitly (core.hooksPath=/dev/null — the operator's own
# import, never the agent's repo's hooks).
HEAD_SHA=$(git -C "${SRC}" ` + deliverSafeDir() + ` -c core.hooksPath=/dev/null rev-parse HEAD)
if [ "${HEAD_SHA}" != "${PINNED}" ]; then
  echo "deliver push: refusing to push (HEAD ${HEAD_SHA} != the pinned verifiedCommit ${PINNED})"
  exit 1
fi
` + pushUnit + `
# --- create the PR (idempotent: reuse an open PR for the branch) and close
# the superseded PRs for this Loop name (T-104, ruling 2). The invariant
# after a successful delivery is at most ONE open PR per Loop name: every
# open PR whose head ref is exactly <prefix><loop-name>-<8 hex> but is NOT
# this branch belongs to an earlier instance of the same Loop
# name (a Loop deleted and re-created with the same name) — it is closed
# (state=closed) and recorded: the termination line superseded=<n,...>
# (the operator records one Loop Event per closed PR) and, on the create
# path, the new PR body's "supersedes #N, closed" line. The lookup FAILS
# CLOSED (ruling 1): a failed or non-JSON lookup is a deliver error — a
# swallowed lookup error must not degenerate to "no open PR" and open a
# duplicate PR (the old "or empty EXISTING on error" degenerate, the T-72
# class). A
# failed close aborts before the create/reuse (a superseded PR left open
# would break the invariant). The lookup and the create both return the
# PR's html_url: the operator's trust boundary is the provider's OWN URL
# (never one the script assembles).
` + existingUnit + `
# Top-level JSON fields via python3 (no jq in the push image): number and
# html_url come from the PR OBJECT ITSELF — a nested object (head/parent
# repos, etc.) with its own number/html_url must not be picked (I53).
# F96: the list item must be an open PR whose head.ref IS this branch —
# the branch is passed in as sys.argv[1] (never spliced into the python
# source). T-104: a parse failure (non-JSON body, wrong shape, missing
# field) is a deliver error, NOT an empty result — the old try/except:pass
# degenerated a bad body to "no open PR" and created a
# duplicate PR. No match (a valid list without this branch) means empty
# output, so the script creates a PR.
PR_NUM=$(printf '%s' "${EXISTING}" | tr -d '\n' | python3 -c 'import json,sys
branch=sys.argv[1]
a=json.load(sys.stdin)
if isinstance(a,dict):
    a=[a]
if not isinstance(a,list):
    sys.exit(1)
pr=next((p for p in a if isinstance(p,dict) and p.get("head",{}).get("ref")==branch), None)
print(int(pr["number"]) if pr is not None else "")' "${BRANCH}") || { echo "deliver push: the open-PR lookup returned no valid PR list (non-JSON body); refusing (fail-closed: a lookup blip must not open a duplicate PR — T-104)"; exit 1; }
PR_URL=$(printf '%s' "${EXISTING}" | tr -d '\n' | python3 -c 'import json,sys
branch=sys.argv[1]
a=json.load(sys.stdin)
if isinstance(a,dict):
    a=[a]
if not isinstance(a,list):
    sys.exit(1)
pr=next((p for p in a if isinstance(p,dict) and p.get("head",{}).get("ref")==branch), None)
u=pr.get("html_url") if pr is not None else None
print(u if isinstance(u,str) and "/pull" in u else "")' "${BRANCH}") || { echo "deliver push: the open-PR lookup returned no valid PR list (non-JSON body); refusing (fail-closed: a lookup blip must not open a duplicate PR — T-104)"; exit 1; }
# --- T-104 (ruling 2): close the superseded PRs BEFORE the create/reuse.
# The candidates are the open PRs (ONE page — one API call, no pagination:
# the dogfood repo's open-PR count fits a page; see the T-104 spec's
# rate-limit note) whose head ref is exactly this Loop name's
# delivery-branch shape, SUPP_PREFIX + "-" + 8 lowercase hex, and is NOT this
# branch (this branch's PR, if any, is reused — never closed). T-137: when in
# doubt the PR stays open. The bare SUPP_PREFIX is not a match: it can be the
# branch of another Loop (Loop x with uid 5bcd63e7… has the branch
# x-5bcd63e7, the bare name of a Loop x-5bcd63e7).
SUPP_PREFIX=${BRANCH_PREFIX}${LOOP_NAME}
SUPP_CLOSED=
SUPP_CANDIDATES=$(printf '%s' "${OPEN_PRS}" | tr -d '\n' | python3 -c 'import json,re,sys
earlier=re.compile(re.escape(sys.argv[1]) + "-[0-9a-f]{8}")
current=sys.argv[2]
a=json.load(sys.stdin)
if isinstance(a,dict):
    a=[a]
if not isinstance(a,list):
    sys.exit(1)
out=[]
for p in a:
    if not isinstance(p,dict):
        continue
    ref=(p.get("head") or {}).get("ref") or ""
    if ref != current and earlier.fullmatch(ref):
        out.append(str(p["number"]))
print(" ".join(out))' "${SUPP_PREFIX}" "${BRANCH}") || { echo "deliver push: the open-PR list (superseded check) returned no valid PR list (non-JSON body); refusing (fail-closed: the one-open-PR-per-Loop-name invariant must hold — T-104)"; exit 1; }
for N in ${SUPP_CANDIDATES}; do
` + closeUnit + `
  echo "deliver push: closed superseded PR ${N} (an earlier instance of Loop ${LOOP_NAME})"
  if [ -n "${SUPP_CLOSED}" ]; then SUPP_CLOSED="${SUPP_CLOSED},"; fi
  SUPP_CLOSED="${SUPP_CLOSED}${N}"
done
if [ -n "${PR_NUM}" ]; then
  # An open PR for the branch: reuse it (idempotent) — an existing PR's body
  # is NOT updated by the operator (the operator's delivery evidence is the
  # pushed commit + the PR URL; the body is set at create time).
  echo "deliver push: reusing open PR ${PR_NUM} for ${BRANCH}"
  [ -n "${PR_URL}" ] || { echo "deliver push: existing PR ${PR_NUM} has no html_url"; exit 1; }
else
  # --- the PR body (A4): the FACTS half comes from the operator's ConfigMap
  # (the operator built it from the Loop's spec/status only — never a runner
  # claim), and the PLAN half is the agent-authored .coxswain/PLAN.md. The
  # plan is EXCLUDED from the agent commit (I80/D51 — the commit never
  # carries it) and the push container does not mount the agent PVC, so
  # import-agent carried it into the scratch volume OUTSIDE the git tree
  # (${SRC}/plan.md — a sibling of the checkout, never inside it) where the
  # push reads it from disk. The plan is UNTRUSTED DATA: it is fenced into a
  # clearly labelled section ("Plan (written by the agent, untrusted)"),
  # capped at PLAN_MAX bytes with a truncation note, and appended AFTER the
  # facts (the plan can never alter the facts text). The payload is built
  # with python3 json (the JSON library escapes every byte — quotes,
  # backslashes, newlines and '}' in either half are impossible to inject
  # into the payload; a printf of untrusted text into JSON is absent by
  # construction). Every value is passed to the python via the ENVIRONMENT
  # (os.environ), never inlined into the python source (a backtick or quote
  # in a value must not become python or shell code); the plan is read from
  # DISK by the python itself (never through a shell variable). A missing
  # plan file (import-agent carried nothing) renders the no-plan line.
  FACTS_FILE=${DESC_DIR}/description.md
  FACTS=
  if [ -f "${FACTS_FILE}" ]; then
    FACTS=$(cat "${FACTS_FILE}")
  fi
  if [ -z "${FACTS}" ]; then
    FACTS="Delivered by coxswain from verified commit ${PINNED}."
  fi
  PLAN_FILE=${SRC}/plan.md
  PLAN_MAX=` + strconv.Itoa(deliverPlanMaxBytes) + `
  # T-104 (ruling 2): the closures are recorded in the new PR body (one
  # "supersedes #N, closed" line per closed PR — the durable record beside
  # the Loop Events the operator emits per closure).
  SUPERSEDED=${SUPP_CLOSED}
  export BRANCH BASE DRAFT TITLE_PREFIX PR_TITLE FACTS PLAN_FILE PLAN_MAX SUPERSEDED
  PAYLOAD=$(python3 -c ` + shellQuote(deliverPushPayloadPython) + `)
  [ -n "${PAYLOAD}" ] || { echo "deliver push: the PR payload was not built (python3 json failed)"; exit 1; }
  # Gitea's PR create can reject a non-existent base branch; the push above
  # already pushed the delivery branch, and the base branch exists on the
  # remote (clone-base fetched it) — a failed create is a hard failure.
` + createdUnit + `
  # Same top-level-only parse as the lookup above (I53).
  PR_NUM=$(printf '%s' "${CREATED}" | tr -d '\n' | python3 -c 'import json,sys
try:
    p=json.load(sys.stdin)
    print(int(p["number"]))
except Exception:
    pass')
  PR_URL=$(printf '%s' "${CREATED}" | tr -d '\n' | python3 -c 'import json,sys
try:
    p=json.load(sys.stdin)
    u=p.get("html_url")
    print(u if isinstance(u,str) and "/pull" in u else "")
except Exception:
    pass')
  echo "deliver push: created PR ${PR_NUM} for ${BRANCH}"
fi
[ -n "${PR_NUM}" ] || { echo "deliver push: no PR number returned (API unreachable or refused)"; exit 1; }
[ -n "${PR_URL}" ] || { echo "deliver push: no PR html_url returned"; exit 1; }
# Write the result to the termination log (the operator reads it via the
# APIReader — kubelet-recorded, not a claim). prURL is the PR PAGE the
# provider returned (html_url, not the API base): the operator validates it
# strictly (allowed host + the exact per-provider PR path for THIS repo).
{
  echo "branch=${BRANCH}"
  echo "commit=${PINNED}"
  echo "prNumber=${PR_NUM}"
  echo "prURL=${PR_URL}"
  # T-104: the superseded PRs this push closed (empty = none): the operator
  # parses the optional line strictly and records one Loop Event per
  # closed PR (the closure record beside the delivered PR's durable
  # record).
  echo "superseded=${SUPP_CLOSED}"
} > /dev/termination-log
`
	return corev1.Container{
		Name:         deliverPush,
		Image:        r.deliverPushImage(),
		Resources:    verifyTrustedResources(),
		Env:          env,
		Command:      []string{verifySh, "-c", script},
		VolumeMounts: mounts,
		SecurityContext: &corev1.SecurityContext{
			RunAsUser:                &[]int64{deliverNonRootUID}[0],
			RunAsGroup:               &[]int64{deliverNonRootUID}[0],
			RunAsNonRoot:             &deliverTrue,
			AllowPrivilegeEscalation: &deliverFalse,
			ReadOnlyRootFilesystem:   &deliverTrue,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
}

// deliverAPIBase is the provider API base: for GitHub, the GitHub REST API
// (https://api.github.com — the PR create is POST
// /repos/<owner>/<repo>/pulls, the repo is GET /repos/<owner>/<repo>);
// for a Gitea-compatible provider, the repo host's Gitea API
// (<scheme>://<host>/api/v1 — the Gitea PR REST is the same shape,
// /repos/<owner>/<repo>/pulls; the repo is GET /repos/<owner>/<repo>).
func deliverAPIBase(repo string, prov deliverProvider) string {
	if prov == deliverProviderGitHub {
		return "https://api.github.com"
	}
	u, err := url.Parse(repo)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/api/v1"
}

// deliverPRPathSegment is the PR page path segment per provider: GitHub
// pages PRs at /<owner>/<repo>/pull/<n> (singular) and Gitea at
// /<owner>/<repo>/pulls/<n> (plural).
func deliverPRPathSegment(prov deliverProvider) string {
	if prov == deliverProviderGitHub {
		return "pull"
	}
	return "pulls"
}

// deliverNonRootUID / deliverTrue / deliverFalse are the hardened profile
// values (the verify Job's trustedContainerSecurityContext profile).
const deliverNonRootUID = 65532

var (
	deliverTrue  = true
	deliverFalse = false
)

// parseDeliverTermination validates the push container's termination
// message STRICTLY (the operator's trust boundary for the delivery
// evidence). The message is the push container's stdout written to
// /dev/termination-log (the four lines: branch=, commit=, prNumber=,
// prURL= — plus the OPTIONAL fifth line superseded=, the superseded PRs
// the push closed — the one-open-PR-per-Loop-name invariant, T-104;
// absent or empty means none). It is kubelet-recorded (not a claim), but
// the operator asserts:
//
//   - the message is sized (<= deliverTermMsgMaxBytes).
//   - branch == the delivery branch (<prefix><loop>).
//   - commit == the pinned verifiedCommit (a termination message that names
//     any other commit is rejected: the deliver Job pushes ONLY the
//     verified commit).
//   - prNumber is a positive integer.
//   - prURL is a well-formed URL whose host is allowed (the repo host, or
//     github.com for a GitHub delivery) and whose path is EXACTLY the
//     provider's PR page path for this repo: /<owner>/<repo>/pulls/<n>
//     (Gitea) or /<owner>/<repo>/pull/<n> (GitHub), with owner/repo derived
//     from spec.workspace.repo. The PR page comes from the provider's own
//     html_url (never assembled by the push script): a URL that names any
//     other repo, or the wrong path segment, is rejected.
//   - superseded (when non-empty) is a comma-separated list of positive PR
//     numbers (each a positive integer, like prNumber).
//
// A malformed or foreign message is rejected (ok=false, non-nil error with
// the specific validation failure). The operator treats a terminated push
// container with an invalid message as a terminal DeliveryFailed (the Job
// is not retried; backoffLimit 0).
func parseDeliverTermination(msg string, loop *coxv1alpha1.Loop) (deliverOutcome, bool, error) {
	if len(msg) > deliverTermMsgMaxBytes {
		return deliverOutcome{}, false, fmt.Errorf("termination message too large (%d bytes; max %d)", len(msg), deliverTermMsgMaxBytes)
	}
	verified := loop.Status.CurrentVerify.VerifiedCommit
	wantBranch := deliverBranchName(deliverBranchPrefix(loop), loop.Name, string(loop.UID))
	prov, repoHost := deliverProviderForRepo(loop.Spec.Workspace.Repo)

	fields := map[string]string{}
	for line := range strings.SplitSeq(msg, "\n") {
		line = strings.TrimSpace(line)
		if i := strings.IndexByte(line, '='); i > 0 {
			fields[strings.TrimSpace(line[:i])] = strings.TrimSpace(line[i+1:])
		}
	}
	branch := fields["branch"]
	commit := fields["commit"]
	prNumStr := fields["prNumber"]
	prURL := fields["prURL"]
	if branch == "" || commit == "" || prNumStr == "" || prURL == "" {
		return deliverOutcome{}, false, fmt.Errorf("missing required field(s) in termination message")
	}
	// commit MUST be the pinned verifiedCommit (D27 evidence integrity).
	if commit != verified {
		return deliverOutcome{}, false, fmt.Errorf("commit %q does not match verified commit %q", commit, verified)
	}
	// branch MUST be the delivery branch.
	if branch != wantBranch {
		return deliverOutcome{}, false, fmt.Errorf("branch %q does not match delivery branch %q", branch, wantBranch)
	}
	// prNumber MUST be a positive integer.
	prNum, err := strconv.ParseInt(prNumStr, 10, 64)
	if err != nil || prNum <= 0 {
		return deliverOutcome{}, false, fmt.Errorf("prNumber %q is not a positive integer", prNumStr)
	}
	// prURL MUST be well-formed, sized, on an allowed host, and its path
	// MUST be exactly the provider's PR page path for THIS repo.
	if len(prURL) > deliverPRURLMaxBytes {
		return deliverOutcome{}, false, fmt.Errorf("prURL too large (%d bytes; max %d)", len(prURL), deliverPRURLMaxBytes)
	}
	u, err := url.Parse(prURL)
	if err != nil || u.Host == "" {
		return deliverOutcome{}, false, fmt.Errorf("prURL %q is not a well-formed URL", prURL)
	}
	host := strings.ToLower(u.Hostname())
	if prov == deliverProviderGitHub {
		if host != githubHost {
			return deliverOutcome{}, false, fmt.Errorf("prURL host %q is not %s (GitHub delivery)", host, githubHost)
		}
	} else if host != repoHost {
		return deliverOutcome{}, false, fmt.Errorf("prURL host %q is not the repo host %q", host, repoHost)
	}
	// The path is EXACTLY /<owner>/<repo>/pull[s]/<prNumber> for this repo
	// (owner/repo from spec.workspace.repo; the segment per provider —
	// GitHub /pull/<n>, Gitea /pulls/<n>): a URL that names any other repo
	// or the wrong segment is rejected.
	owner, repoName := deliverRepoOwnerName(loop.Spec.Workspace.Repo)
	if owner == "" || repoName == "" {
		return deliverOutcome{}, false, fmt.Errorf("could not parse owner/repo from spec.workspace.repo")
	}
	wantPath := "/" + owner + "/" + repoName + "/" + deliverPRPathSegment(prov) + "/" + prNumStr
	if u.Path != wantPath {
		return deliverOutcome{}, false, fmt.Errorf("prURL path %q does not match the provider's PR page path %q", u.Path, wantPath)
	}
	// superseded (T-104) is optional: the superseded PRs the push closed
	// (the one-open-PR-per-Loop-name invariant). An empty value (the line
	// present but nothing closed — or the line absent) means none; a
	// malformed entry (not a positive PR number) is a malformed message.
	var superseded []int64
	if s := fields["superseded"]; s != "" {
		for part := range strings.SplitSeq(s, ",") {
			n, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
			if err != nil || n <= 0 {
				return deliverOutcome{}, false, fmt.Errorf("superseded %q is not a list of positive PR numbers", s)
			}
			superseded = append(superseded, n)
		}
	}
	return deliverOutcome{Branch: branch, Commit: commit, PRNumber: prNum, PRURL: prURL, Superseded: superseded}, true, nil
}

// deliverSupersededEvents records one Loop Event per superseded PR the push
// closed (T-104, ruling 2): each closure is recorded in the Loop's event
// stream beside the delivered PR's durable record (status.delivery + the
// Delivered event name the delivered PR; the Events name the closed ones —
// an earlier instance of the same Loop name). No closure: no event.
func deliverSupersededEvents(r *LoopReconciler, loop *coxv1alpha1.Loop, outcome deliverOutcome) {
	if r.Recorder == nil {
		return
	}
	for _, n := range outcome.Superseded {
		r.Recorder.Eventf(loop, corev1.EventTypeNormal, "SupersededPRClosed",
			"closed superseded PR %d (an earlier instance of Loop %s; one open PR per Loop name — T-104)", n, loop.Name)
	}
}

// deliverJobPodSelector is the label selector the deliver pod NetworkPolicy
// matches (the deliver Job's labels — the Job stamps them on the pod
// template).
func deliverJobPodSelector(loopName string) metav1.LabelSelector {
	return metav1.LabelSelector{MatchLabels: deliverJobLabels(loopName)}
}

// ensureDeliverNetPolicies creates the deliver Job pod's NetworkPolicy
// (DNS + the egress proxy for an external repo host, or a direct
// repo-peer rule for an in-cluster repo), or cleans it up when delivery is
// no longer expected. Mirrors ensureVerifyNetworkPolicy (I42c: the spec is
// set in the mutate func so input changes propagate).
func (r *LoopReconciler) ensureDeliverNetPolicies(ctx context.Context, loop *coxv1alpha1.Loop) error {
	if !deliveryExpected(loop) {
		return r.cleanupDeliverNetpol(ctx, loop)
	}
	name := deliverNetpolName(loop.Name)
	egress := []networkingv1.NetworkPolicyEgressRule{
		{To: []networkingv1.NetworkPolicyPeer{dnsPeer()}, Ports: dnsPorts()},
	}
	if peer := repoPeer(loop.Spec.Workspace.Repo, r.serviceNamespaceFromHost); peer != nil {
		// An in-cluster repo: the direct repo-peer rule (no proxy hop).
		port := intstrPtr32(int32(workspaceRepoPort(loop.Spec.Workspace.Repo)))
		egress = append(egress, networkingv1.NetworkPolicyEgressRule{
			To:    []networkingv1.NetworkPolicyPeer{*peer},
			Ports: []networkingv1.NetworkPolicyPort{{Port: port, Protocol: new(corev1.ProtocolTCP)}},
		})
	} else {
		// An external repo host: the egress proxy (I42) — the push + the
		// provider API traverse it (NetworkPolicy cannot name hostnames; the
		// proxy's SNI allowlist carries the repo host and, for GitHub,
		// api.github.com). The proxy pod carries egressProxyLabels.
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
			Labels:    map[string]string{deliverForLabel: loop.Name},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: deliverJobPodSelector(loop.Name),
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{},
			Egress:      egress,
		},
	}
	if _, err := r.createOrUpdateNP(ctx, loop, npol); err != nil {
		return fmt.Errorf("create deliver netpol %s: %w", name, err)
	}
	return nil
}

// cleanupDeliverNetpol deletes the deliver netpol when delivery is no longer
// expected (I42c: a foreign netpol of the same name is left alone).
func (r *LoopReconciler) cleanupDeliverNetpol(ctx context.Context, loop *coxv1alpha1.Loop) error {
	np := &networkingv1.NetworkPolicy{}
	err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: deliverNetpolName(loop.Name)}, np)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get deliver NetworkPolicy %s/%s: %w", loop.Namespace, loop.Name, err)
	}
	if !metav1.IsControlledBy(np, loop) {
		return nil // foreign: leave alone
	}
	if err := r.Delete(ctx, np); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete deliver NetworkPolicy %s/%s: %w", loop.Namespace, loop.Name, err)
	}
	return nil
}

// deliverAllowlistHosts returns the deliver path's egress-proxy SNI allowlist
// hosts (I42; ADR-0014 part 1, phase-invariant): the repo host:443 +
// api.github.com:443 for a GitHub delivery, whenever delivery is CONFIGURED
// (spec.delivery.mode == PullRequest) and the repo host is EXTERNAL (repoPeer
// nil — no expressible NetworkPolicy repo rule). It deliberately reads ONLY
// spec.delivery + spec.workspace.repo: the allowlist must not depend on
// status.phase or status.currentVerify. Phase-gating it (the pre-ADR-0014
// deliverEgressProxyHosts, via deliveryExpected) changed the proxy pod's
// EGRESS_POLICY_JSON when a Loop flipped Verifying -> Succeeded, churning the
// pod (spec drift -> delete + recreate) mid-deliver — the T-21 finding
// (homelab Loop cox-builder-1-t-18-2, 2026-12-05: the deliver Job started
// while the egress proxy it was routing through was being recreated).
// A nil (no delivery) or non-PullRequest delivery, and an in-cluster repo
// (repoPeer non-nil — the direct repo-peer rule covers the push, no proxy
// hop), return no hosts. The phase term stays in deliverNeedsProxyHosts /
// deliveryExpected, which still gate what they gate (the deliver Job itself
// only runs at Succeeded / the P5f hold).
// deliverProxyHost is the egress-proxy SNI allowlist entry (the I42
// host:port allow form, like the AgentPolicy network allows) for a single
// host:443 (the deliver Job's git push + the provider API both dial 443).
func deliverProxyHost(host string) string {
	return host + ":443"
}

func (r *LoopReconciler) deliverAllowlistHosts(loop *coxv1alpha1.Loop) []string {
	if loop.Spec.Delivery == nil || loop.Spec.Delivery.Mode != coxv1alpha1.DeliveryModePullRequest {
		return nil
	}
	repo := loop.Spec.Workspace.Repo
	if repo == "" || repoPeer(repo, r.serviceNamespaceFromHost) != nil {
		return nil
	}
	host := workspaceRepoHost(repo)
	if host == "" {
		return nil
	}
	prov, _ := deliverProviderForRepo(repo)
	hosts := []string{deliverProxyHost(host)}
	if prov == deliverProviderGitHub {
		hosts = append(hosts, deliverProxyHost("api.github.com"))
	}
	return hosts
}

// deliverNeedsProxyHosts is the repo host (no port) whose git push + provider
// API traverse the egress proxy when the deliver Job runs: "" when delivery
// is not expected, the repo is empty, or the in-cluster repoPeer rule covers
// the push (no proxy hop). The caller wraps it into the host:port allow form
// (deliverProxyHost, port 443 — the deliver Job dials 443).
func (r *LoopReconciler) deliverNeedsProxyHosts(loop *coxv1alpha1.Loop) string {
	if !deliveryExpected(loop) {
		return ""
	}
	if repo := loop.Spec.Workspace.Repo; repo != "" &&
		repoPeer(repo, r.serviceNamespaceFromHost) == nil {
		return workspaceRepoHost(repo)
	}
	return ""
}

// deliverProxyEnv returns the egress-proxy env vars the deliver Job's
// clone-base + push containers need to reach an EXTERNAL repo host: HTTPS_PROXY
// /https_proxy and HTTP_PROXY/http_proxy point at the Loop's egress-proxy
// Service (the same URL the workspace init clone uses), and NO_PROXY/no_proxy
// carry the in-cluster Service suffixes so the in-cluster repo-peer path (a
// Gitea <svc>.<ns>.svc clone/push) never traverses the proxy. An in-cluster
// repo (repoPeer non-nil) returns nil — no proxy env, the direct repo-peer
// rule covers it. This mirrors the workspace clone container's I42d proxy env
// so the deliver Job's git + the provider API route identically.
func (r *LoopReconciler) deliverProxyEnv(loop *coxv1alpha1.Loop) []corev1.EnvVar {
	if r.deliverNeedsProxyHosts(loop) == "" {
		return nil // in-cluster repo or no delivery: direct path, no proxy
	}
	proxyURL := r.egressProxyServiceURL(loop.Name, loop.Namespace)
	// NO_PROXY covers the in-cluster Service suffixes: the deliver Job must
	// not send in-cluster egress (e.g. a Gitea repo peer, the agent workspace
	// PVC, or the model proxy) through the egress proxy. The egress proxy
	// Service's own host is covered too (a client must not proxy to the proxy
	// itself). The model proxy Service (egressNOProxy) is appended for
	// symmetry with the agent's env.
	noProxy := strings.Join([]string{
		EgressProxyServiceFQDN(loop.Name, loop.Namespace),
		EgressProxyServiceFQDN(loop.Name, loop.Namespace) + "." + r.clusterDomain(),
		proxyServiceName(loop.Name) + "." + loop.Namespace + ".svc",
		"localhost",
		"127.0.0.1",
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

// deliverReadbackChanged is the shared "read the deliver pod's push state via
// the APIReader" step (pod-blind, like the S3/S4 read-backs). It returns
// (changed, error): changed is true when this call set a condition or wrote
// status.delivery (the caller's shared Status().Update persists it); error is
// non-nil only for an unexpected read state (multiple deliver pods).
//
// The read is a no-op when there is no pod yet, the push container has not
// terminated, or the outcome for this commit is already recorded. A non-zero
// push (or a failed init) is Delivered=False reason DeliveryFailed (terminal
// — the Job is not retried). A terminated push (exit 0) with a malformed or
// foreign termination message is ALSO terminal: Delivered=False
// reason DeliveryFailed with the validation failure in the message (the Job
// is not retried; backoffLimit 0). Never writes status.delivery for an
// invalid result.
func (r *LoopReconciler) deliverReadbackChanged(ctx context.Context, loop *coxv1alpha1.Loop) (bool, error) {
	if !deliveryExpected(loop) {
		return false, nil
	}
	// Idempotent: a recorded delivery FOR THIS COMMIT is terminal (the read
	// is done; a new commit re-delivers via the stale guard).
	if loop.Status.Delivery != nil && loop.Status.Delivery.Commit == loop.Status.CurrentVerify.VerifiedCommit {
		return false, nil
	}
	// T-79: read only while a Job for THIS pin exists. A deleted Job's pod
	// (stale-pin delete, TTL) can linger for a moment; its termination message
	// must not record DeliveryFailed for the current pin, which is final once
	// the Job is absent.
	job := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Name: deliverJobName(loop.Name), Namespace: loop.Namespace}, job); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get deliver Job for read-back of %s: %w", loop.Name, err)
	}
	if job.Annotations[verifyCommitAnnotation] != loop.Status.CurrentVerify.VerifiedCommit {
		return false, nil
	}
	// Find the deliver Job's pod (pod-blind: list by the deliver-for label).
	reader := r.apiReader
	if reader == nil {
		reader = r
	}
	list := &corev1.PodList{}
	if err := reader.List(ctx, list,
		client.InNamespace(loop.Namespace),
		client.MatchingLabels{deliverForLabel: loop.Name}); err != nil {
		return false, fmt.Errorf("list deliver pods for %s: %w", loop.Name, err)
	}
	if len(list.Items) == 0 {
		return false, nil // no pod yet (the Job was just created)
	}
	if len(list.Items) > 1 {
		return false, fmt.Errorf("multiple deliver pods for %s (got %d); refusing to read", loop.Name, len(list.Items))
	}
	pod := list.Items[0]
	// The push container is the MAIN container: its state rides in
	// containerStatuses (not initContainerStatuses).
	var push *corev1.ContainerStatus
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == deliverPush {
			push = &pod.Status.ContainerStatuses[i]
			break
		}
	}
	if push == nil || push.State.Terminated == nil {
		return false, nil // push has not terminated yet
	}
	terminated := push.State.Terminated
	if terminated.ExitCode != 0 {
		// A non-zero push (or a failed init, which the kubelet records on the
		// pod) is a terminal delivery failure: no retry (one Job per
		// verifiedCommit, backoffLimit 0).
		setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionFalse,
			coxv1alpha1.ReasonDeliveryFailed,
			fmt.Sprintf("deliver push container exited %d: %s (no retry; re-run delivery with the coxswain.io/redeliver annotation — I52)",
				terminated.ExitCode, strings.TrimSpace(terminated.Reason)))
		return true, nil
	}
	// Validate the termination message STRICTLY.
	outcome, _, err := parseDeliverTermination(terminated.Message, loop)
	if err != nil {
		// The push container has terminated (exit 0) with an unparseable or
		// foreign termination message. The Job is terminal (backoffLimit 0):
		// there is no retry, no mid-write scenario for a terminated container.
		// Make the delivery terminal: Delivered=False/DeliveryFailed with the
		// validation failure in the message. Never write status.delivery
		// (the result is invalid).
		setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionFalse,
			coxv1alpha1.ReasonDeliveryFailed,
			fmt.Sprintf("deliver termination message invalid: %s (no retry; re-run delivery with the coxswain.io/redeliver annotation — I52)", err.Error()))
		if r.Recorder != nil {
			r.Recorder.Eventf(loop, corev1.EventTypeWarning, "DeliveryFailed",
				"deliver termination message invalid: %s", err.Error())
		}
		return true, nil
	}
	// Write status.delivery + the Delivered=True condition.
	loop.Status.Delivery = &coxv1alpha1.DeliverStatus{
		Branch:   outcome.Branch,
		Commit:   outcome.Commit,
		PRNumber: outcome.PRNumber,
		PRURL:    outcome.PRURL,
	}
	setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionTrue,
		coxv1alpha1.ReasonDelivered,
		fmt.Sprintf("delivered %s to branch %s; PR %d open", outcome.Commit, outcome.Branch, outcome.PRNumber))
	if r.Recorder != nil {
		r.Recorder.Eventf(loop, corev1.EventTypeNormal, "Delivered",
			"delivered %s to branch %s (PR %d)", outcome.Commit, outcome.Branch, outcome.PRNumber)
	}
	// T-104: record each superseded PR the push closed (one event per
	// closed PR — the closure record beside the delivered PR's durable
	// record above).
	deliverSupersededEvents(r, loop, outcome)
	return true, nil
}

// ensureDeliverReadback reads the deliver pod's push termination message
// (deliverReadbackChanged) and persists the outcome via its OWN
// Status().Update (not the Reconcile's shared Update: a delivery outcome
// must never be skipped by an unrelated status write — a commit-scoped
// status.delivery + Delivered=True condition that is lost leaves the Loop
// InProgress with a pushed branch and an unrecorded PR).
func (r *LoopReconciler) ensureDeliverReadback(ctx context.Context, loop *coxv1alpha1.Loop) error {
	changed, err := r.deliverReadbackChanged(ctx, loop)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	// A terminal delivery outcome (success or failure) just landed in the
	// read-back. The I49 in-progress keep decision is carried explicitly
	// (I61) from ensureDeliverRedeliver to Reconcile — it is NOT an
	// in-memory annotation, so there is nothing to clear here; a terminal
	// outcome means the Job is no longer in progress, and Reconcile's
	// end-of-pass removeDeliverAnnotation removes the annotation.
	if err := r.Status().Update(ctx, loop); err != nil {
		return fmt.Errorf("persist delivery outcome for %s: %w", loop.Name, err)
	}
	return nil
}

// deliverPushPayloadPython is the push container's python3 -c program that
// builds the PR create payload (A4). It reads EVERYTHING from the environment
// (os.environ): the operator's facts body (FACTS), the untrusted agent plan
// (read from disk at PLAN_FILE by the python itself, never via a shell
// variable), the branch/base/title/draft (operator-set shell locals), and the
// plan cap (PLAN_MAX). The plan is capped at PLAN_MAX bytes (a whole-line
// truncation) with a truncation note, fenced into a labelled markdown section
// ("Plan (written by the agent, untrusted)") appended AFTER the facts (the
// plan can never alter the facts text), and the payload is json.dumps'd (the
// JSON library escapes every byte -- quotes/backslashes/newlines/} in either
// half cannot inject into the payload; there is no hand-built JSON and no
// printf of untrusted text into JSON). The plan is fenced with a backtick run
// LONGER than the longest backtick run in the plan itself (F3): a fixed
// ``` fence is closed by a plan line that carries three backticks, and every
// line after it renders as ordinary markdown in the delivered PR body
// (operator-looking headings, remote images, links, @mentions). Markdown
// honours a longer fence, and the plan stays verbatim inside it. T-104:
// when the push closed superseded PRs (SUPERSEDED env, comma-separated PR
// numbers — the one-open-PR-per-Loop-name invariant), the body gains one
// "supersedes #N, closed" line per closed PR (the durable record in the PR
// body beside the Loop Events the operator emits per closure; empty or
// absent SUPERSEDED leaves the body unchanged). The python
// source is a single Go double-quoted string literal (\n-escaped newlines,
// \"-escaped quotes, and the backticks are just characters in the literal --
// a Go raw string would terminate at the first backtick).
const deliverPushPayloadPython = "import json, os\nfacts = os.environ.get(\"FACTS\", \"\")\nif not facts:\n    facts = \"Delivered by coxswain (facts unavailable)\"\ntry:\n    with open(os.environ[\"PLAN_FILE\"], \"rb\") as f:\n        raw = f.read()\nexcept OSError:\n    raw = b\"\"\nplan = raw.decode(\"utf-8\", \"replace\")\nplan_max = int(os.environ.get(\"PLAN_MAX\", \"16384\"))\nif len(plan) > plan_max:\n    cut = plan.rfind(\"\\n\", 0, plan_max)\n    if cut < 0:\n        cut = plan_max\n    plan = plan[:cut] + \"\\n(truncated: the plan exceeded the %d-byte cap)\" % plan_max\nlongest = 0\nrun = 0\nfor ch in plan:\n    if ch == \"`\":\n        run += 1\n        if run > longest:\n            longest = run\n    else:\n        run = 0\nfence = \"`\" * max(3, longest + 1)\nif not plan.strip():\n    plan_section = \"\\n---\\n\\n## Plan (written by the agent, untrusted)\\n\\n_(no plan recorded)_\"\nelse:\n    plan_section = \"\\n---\\n\\n## Plan (written by the agent, untrusted)\\n\\n\" + fence + \"markdown\\n\" + plan + \"\\n\" + fence\nbody = facts + plan_section + \"\\n\"\nsupp = os.environ.get(\"SUPERSEDED\", \"\")\nif supp:\n    parts = [p for p in supp.split(\",\") if p.strip()]\n    body = body + \"\\n\" + \"\\n\".join(\"supersedes #%s, closed\" % p for p in parts) + \"\\n\"\npayload = {\n    \"title\": os.environ[\"TITLE_PREFIX\"] + os.environ[\"PR_TITLE\"],\n    \"head\": os.environ[\"BRANCH\"],\n    \"base\": os.environ[\"BASE\"],\n    \"body\": body,\n    \"draft\": os.environ.get(\"DRAFT\", \"true\") == \"true\",\n}\nprint(json.dumps(payload))"
