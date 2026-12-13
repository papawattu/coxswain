package controller

// I284 / D146 (a), part 1 — the first clone in its own Job.
//
// Design: docs/I284A-CLONE-JOB.md.
//
// The first clone of spec.workspace.repo used to run as the sandbox pod's
// init-workspace init container. NetworkPolicy has no per-container scoping,
// so the clone's repo egress rule was pod-wide (the agent container could
// reach the git server for the whole Loop's life — the I284 finding). The
// clone now runs in a dedicated operator-owned Job (<loop>-clone) with its
// own NetworkPolicy (<loop>-clone-netpol), the same machinery as the verify
// and deliver Jobs:
//
//   - created only while a first clone is needed (repo set, baseCommit
//     empty);
//   - clones into the same per-Loop PVC the sandbox pod mounts at /workspace
//     (RWO: the sandbox is held Suspended by the clone gate until the clone
//     pod is gone);
//   - the git credential Secret is mounted into the Job pod only (ADR-0006);
//   - fence-wait runs first, so the CNI has enforced the pod's own netpol
//     before the clone dials out (D38);
//   - status.baseCommit is read back from the clone pod's termination
//     message and pinned immutable (ADR-0005 D10); once pinned, the clone
//     pod is deleted (the PVC is released) and the clone netpol removed —
//     but only once the clone Job has recorded a terminal outcome
//     (T-53: a Succeeded or JobFailed Job, or the Job gone), because while
//     the Job can still spawn a retry pod, deleting the live clone pod
//     makes the Job controller count the attempt failed and spawn a retry
//     that re-arms this gate. The Job object itself is not deleted here: it
//     stays as evidence until its TTL (24h, T-79), like the deliver Job.
//
// The sandbox pod's netpol carries NO repo rule anymore: the agent container
// cannot reach the repo host at any point in the Loop's life.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	csxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// cloneForLabel labels the clone Job and its pod: the egress proxy's ingress
// peer (like verifyPeer/deliverPeer — F8) and the operator's pod list for
// the PVC release + the gate.
const cloneForLabel = "coxswain.io/clone-for"

// cloneJobStampAnnotation carries the cloneJobSpecStamp (see below).
const cloneJobStampAnnotation = "coxswain.io/clone-spec-stamp"

// cloneJobActiveDeadlineSeconds bounds the clone Job (the deliver Job's P5f
// shape, I98): a hung clone would otherwise hold the Loop at Pending forever
// (the gate keeps the sandbox Suspended while the Job is not Succeeded).
const cloneJobActiveDeadlineSeconds = int64(600)

// cloneJobBackoffLimit is the clone Job's retry bound: a transient failure
// (a network blip on the first fetch) retries; a persistent one (bad
// credential, missing repo) exhausts it and the failure is surfaced
// (WorkspaceCloneFailed + the Warning Event that names the remedy) — the
// USER deletes the clone Job to re-run the clone; the operator keeps the
// failed Job in place (evidence) and never deletes it.
const cloneJobBackoffLimit = int32(3)

// cloneJobName / cloneNetpolName are the per-Loop names (derivedName keeps
// the 63-char DNS bound).
func cloneJobName(loopName string) string { return derivedName(loopName, "-clone") }
func cloneNetpolName(loopName string) string {
	return derivedName(loopName, "-clone-netpol")
}

// clonePodSelector selects the clone Job's pod (the clone-for label).
func clonePodSelector(loopName string) metav1.LabelSelector {
	return metav1.LabelSelector{MatchLabels: map[string]string{cloneForLabel: loopName}}
}

// cloneJobSpecStamp stamps what the Job was built from (repo, ref, credential
// Secret name). A spec change while baseCommit is still empty (a repo-URL
// edit) changes the stamp: the Job is deleted and recreated, and the I73 wipe
// re-clones from the new URL. (Jobs are immutable in the fields that matter,
// so recreate, not patch.)
func cloneJobSpecStamp(repo, ref, cred string) string {
	h := sha256.Sum256([]byte(repo + "\x00" + ref + "\x00" + cred))
	return hex.EncodeToString(h[:])
}

// cloneJobNeeded reports whether a first clone must (still) happen: the repo
// is set and status.baseCommit is not yet pinned (ADR-0005 D10: once pinned,
// the PVC already holds the repo and the clone never runs again — resume does
// not re-clone).
func cloneJobNeeded(loop *csxv1alpha1.Loop) bool {
	return loop.Spec.Workspace.Repo != "" && loop.Status.BaseCommit == ""
}

// baseCommitPinnedInAPI re-reads the Loop's status.baseCommit through the
// non-cached apiReader (the same seam readBaseCommitFromTerminationMessage
// uses) and reports whether it is already pinned in the API server. This is
// the after-pin re-create guard: the cached `loop` handed to ensureCloneJob
// can hold a STALE (empty) baseCommit — a lost-update / cache-lag race where
// the baseCommit was written by a concurrent pass but this pass's view predates
// it — and re-creating the clone Job + NetworkPolicy on that stale view would
// re-fence the workspace AFTER the clone already completed (observed live: the
// operator re-created <loop>-clone-netpol ~10 min after the baseCommit had
// been pinned, because the reconcile's baseCommit view was empty). Re-reading
// baseCommit from the API server (not the cache) before the creation side-effect
// closes that window: if baseCommit is pinned in etcd, creation is skipped and
// the cleanup path runs instead. When no apiReader is wired (a bare test
// reconciler), it falls back to the cached value (no guard).
func (r *LoopReconciler) baseCommitPinnedInAPI(ctx context.Context, loop *csxv1alpha1.Loop) (string, bool, error) {
	if r.apiReader == nil {
		return loop.Status.BaseCommit, loop.Status.BaseCommit != "", nil
	}
	fresh := &csxv1alpha1.Loop{}
	if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(loop), fresh); err != nil {
		return "", false, err
	}
	return fresh.Status.BaseCommit, fresh.Status.BaseCommit != "", nil
}

// buildCloneJob builds the per-Loop clone Job. The clone container is the
// same trusted container the sandbox pod used to run (workspaceInitContainer:
// the pinned --workspace-git-image, the I73 wipe / I77 marker guards, the
// single Basic-auth -c header, the SHA to the termination log), renamed to
// 'clone' so the read-back and the specs name it stably. The credential
// Secret is mounted into this pod only (ADR-0006: the agent container never
// mounts it, as before).
func (r *LoopReconciler) buildCloneJob(loop *csxv1alpha1.Loop) *batchv1.Job {
	c := r.workspaceInitContainer(loop)
	c.Name = "clone"

	volumes := []corev1.Volume{
		// The per-Loop workspace PVC (RWO): the clone writes into it, and the
		// sandbox pod mounts it once the clone pod is gone.
		{Name: workspaceVolumeName, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: workspacePVCName(loop.Name),
			},
		}},
	}
	if loop.Spec.Workspace.GitCredentialSecret != "" {
		// The items mapping mounts ONLY the two credential keys (the sandbox
		// pod's mount keeps the same shape — a SubPath naming a missing key
		// would mount an empty directory).
		volumes = append(volumes, corev1.Volume{
			Name: workspaceCredsVolume,
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: loop.Spec.Workspace.GitCredentialSecret,
				Items: []corev1.KeyToPath{
					{Key: workspaceCredsUsernameKey, Path: workspaceCredsUsernameKey},
					{Key: workspaceCredsPasswordKey, Path: workspaceCredsPasswordKey},
				},
			}},
		})
	}

	never := corev1.RestartPolicyNever
	noToken := false
	backoffLimit := cloneJobBackoffLimit
	activeDeadline := cloneJobActiveDeadlineSeconds
	nonRootFSGroup := int64(65532)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cloneJobName(loop.Name),
			Namespace: loop.Namespace,
			Labels:    map[string]string{cloneForLabel: loop.Name},
			Annotations: map[string]string{
				cloneJobStampAnnotation: cloneJobSpecStamp(loop.Spec.Workspace.Repo, loop.Spec.Workspace.Ref, loop.Spec.Workspace.GitCredentialSecret),
			},
		},
		Spec: batchv1.JobSpec{
			TTLSecondsAfterFinished: jobTTL(),
			BackoffLimit:            &backoffLimit,
			ActiveDeadlineSeconds:   &activeDeadline,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{cloneForLabel: loop.Name}},
				Spec: corev1.PodSpec{
					RestartPolicy: never,
					// D12 (REVIEW-PHASE0-R4.md:130) extended to the Jobs: no
					// API token in a pod that carries the git credential.
					ServiceAccountName:           "",
					AutomountServiceAccountToken: &noToken,
					Volumes:                      volumes,
					Containers:                   []corev1.Container{c},
					// P2-a (R65 review): the clone container runs as 65532 (the
					// container-level hardening — RunAsNonRoot, RunAsUser/Group
					// 65532, seccomp RuntimeDefault — is the container's own, from
					// buildWorkspaceInitContainer), but the FRESH per-Loop workspace
					// PVC is root-owned. Without a pod-level fsGroup the container
					// would have no group ownership of the fresh PVC, so the clone's
					// writes (git init, writing .git) could fail with a permission
					// error and exhaust the backoffLimit. The pod-level FSGroup gives
					// 65532 group ownership + group-write on the fresh PVC. The
					// sandbox pod sets the same pod-level FSGroup.
					SecurityContext: &corev1.PodSecurityContext{FSGroup: &nonRootFSGroup},
				},
			},
		},
	}
	// fence-wait (D38): nothing in the clone pod starts before its own
	// NetworkPolicy is up (the pod is fenced by <loop>-clone-netpol, ensured
	// alongside this Job).
	r.prependFenceWait(&job.Spec.Template.Spec, 65532, 65532)
	r.applyLoopPlacement(&job.Spec.Template.Spec)
	return job
}

// ensureCloneJob manages the clone Job + its NetworkPolicy. The baseCommit
// read-back itself runs in Reconcile (recordBaseCommitFromClone), which
// requeues while the clone is pending — so this function only manages the
// objects and surfaces a terminal clone failure (no requeue of its own).
func (r *LoopReconciler) ensureCloneJob(ctx context.Context, loop *csxv1alpha1.Loop) error {
	if !cloneJobNeeded(loop) {
		// No first clone needed (never, or pinned): release the PVC (delete
		// the clone pod) and remove the clone's fence. Leave the Job to its
		// TTL (evidence for 24h, like the deliver Job); clear any stale
		// failure.
		return r.cleanupCloneJob(ctx, loop)
	}

	jobName := cloneJobName(loop.Name)
	existing := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Name: jobName, Namespace: loop.Namespace}, existing)
	switch {
	case apierrors.IsNotFound(err):
		// Hold creation while a clone pod still exists. A lingering pod of a
		// previous (drifted) clone Job holds the RWO workspace PVC: creating
		// the new Job now would run the I73 wipe + clone from two pods on the
		// same PVC at once. The hold releases once no clone pod remains (the
		// pod's GC after the old Job's deletion), and an unreadable list
		// fails closed (requeue) — same shape as cloneGateSuspended.
		pods, perr := r.listClonePods(ctx, loop)
		if perr != nil {
			return fmt.Errorf("list clone pods before creating clone Job %s: %w", jobName, perr)
		}
		for i := range pods {
			if pods[i].DeletionTimestamp == nil {
				logf.FromContext(ctx).Info("Holding clone Job creation: a clone pod still exists (it holds the RWO workspace PVC)", "job", jobName, "loop", loop.Name, "pod", pods[i].Name)
				return nil
			}
		}
		// An external repo's clone dials the repo THROUGH the egress proxy and
		// the clone script does not retry a refused connect: a slow proxy
		// start (image pull) would otherwise exhaust the backoffLimit and
		// surface a spurious WorkspaceCloneFailed. Hold creation until the
		// proxy pod is owned+Ready. A fork whose restore is completed for the
		// source's target takes the marker path (no dial) and does not wait
		// (F70). An in-cluster repo goes through no proxy (the direct repo
		// peer rule) and does not wait.
		if r.workspaceInitNeedsProxy(loop) && !restoreCompletedForSpec(loop) {
			egPod := &corev1.Pod{}
			if gerr := r.Get(ctx, types.NamespacedName{Name: egressProxyPodName(loop.Name), Namespace: loop.Namespace}, egPod); gerr != nil || !metav1.IsControlledBy(egPod, loop) || !isPodReady(egPod) {
				logf.FromContext(ctx).Info("Holding clone Job creation: the egress proxy is not Ready", "job", jobName, "loop", loop.Name)
				return nil
			}
		}
		// After-pin re-create guard (I284 follow-up): the cached `loop` may hold
		// a stale empty baseCommit while the API server already has it pinned
		// (a lost-update / cache-lag race). Re-reading from the API server (not
		// the cache) before the creation side-effect: if baseCommit is already
		// pinned, do NOT create the clone Job + netpol (that would re-fence the
		// workspace after the clone completed) — sync the in-memory value and run
		// the cleanup path instead. A re-read failure is returned (requeue), not
		// treated as "unpinned", so a transient API error cannot trigger a
		// spurious fence.
		if sha, pinned, gerr := r.baseCommitPinnedInAPI(ctx, loop); gerr != nil {
			return fmt.Errorf("re-read Loop %s baseCommit before creating clone Job %s: %w", loop.Name, jobName, gerr)
		} else if pinned {
			logf.FromContext(ctx).Info("Skipping clone Job creation: baseCommit is already pinned (stale cached view)", "job", jobName, "loop", loop.Name, "baseCommit", sha)
			loop.Status.BaseCommit = sha
			return r.cleanupCloneJob(ctx, loop)
		}
		job := r.buildCloneJob(loop)
		if err := controllerutil.SetControllerReference(loop, job, r.Scheme); err != nil {
			return fmt.Errorf("set owner ref on clone Job %s: %w", jobName, err)
		}
		if err := r.Create(ctx, job); err != nil {
			return fmt.Errorf("create clone Job %s: %w", jobName, err)
		}
		if err := r.ensureCloneNetworkPolicy(ctx, loop); err != nil {
			return err
		}
		logf.FromContext(ctx).Info("Created clone Job", "job", jobName, "loop", loop.Name)
		return nil
	case err != nil:
		return fmt.Errorf("get clone Job %s: %w", jobName, err)
	default:
		// Spec drift (repo/ref/cred changed while baseCommit is still empty):
		// delete + recreate (the I73 wipe re-clones from the new URL).
		if existing.Annotations[cloneJobStampAnnotation] !=
			cloneJobSpecStamp(loop.Spec.Workspace.Repo, loop.Spec.Workspace.Ref, loop.Spec.Workspace.GitCredentialSecret) {
			prop := metav1.DeletePropagationBackground
			if derr := r.Delete(ctx, existing, &client.DeleteOptions{PropagationPolicy: &prop}); derr != nil && !apierrors.IsNotFound(derr) {
				return fmt.Errorf("delete drifted clone Job %s: %w", jobName, derr)
			}
			logf.FromContext(ctx).Info("Deleted drifted clone Job (repo/ref/cred changed)", "job", jobName, "loop", loop.Name)
			return nil
		}
		// Keep the clone netpol in sync with the Job (it is created with the
		// Job; this re-asserts it on the existing path, the R16 same-Loop
		// update the brief requires).
		if err := r.ensureCloneNetworkPolicy(ctx, loop); err != nil {
			return err
		}
		return r.cloneJobOutcome(ctx, loop, existing)
	}
}

// cloneJobOutcome handles an existing, in-stamp clone Job: a terminal failure
// is surfaced (WorkspaceCloneFailed + one Warning Event); a Succeeded Job
// whose pod is already gone (before the baseCommit was recorded) is surfaced
// the same way (the evidence is gone — delete the Job to re-run the clone).
// In progress: nothing to do (the read-back in Reconcile picks up the SHA).
func (r *LoopReconciler) cloneJobOutcome(ctx context.Context, loop *csxv1alpha1.Loop, job *batchv1.Job) error {
	if r.cloneJobFailed(job) {
		// T-50: the message names the spec.workspace.repo host (the target of
		// the failed operation) and points at the evidence (the clone Job's
		// pod log holds the git error; the per-Loop DNS forwarder's audit
		// record holds the resolution outcome). No cause claim. With no repo
		// the message is byte-identical to the pre-T-50 text (spec AC4).
		r.surfaceCloneFailed(loop, cloneTerminalFailureMessage(job.Name, loop.Name, loop.Spec.Workspace.Repo))
		return nil
	}
	if job.Status.Succeeded > 0 {
		pods, listErr := r.listClonePods(ctx, loop)
		if listErr != nil {
			return listErr
		}
		if len(pods) == 0 {
			// The Job succeeded but the clone pod is gone and status.baseCommit
			// is still empty (the pod was deleted externally). The SHA can no
			// longer be read back; surface it (a terminal state until the Job
			// is deleted — recreate + re-clone).
			r.surfaceCloneFailed(loop, "the clone Job "+job.Name+" succeeded but its pod is gone and status.baseCommit was never recorded; "+cloneRerunHint)
			return nil
		}
	}
	return nil
}

// cloneJobFailed reports a TERMINAL Job failure: the JobFailed condition
// (the deliverJobFailedCondition shape). The Job controller sets it only when
// retries are EXHAUSTED (status.failed > backoffLimit) or the active deadline
// passed (DeadlineExceeded, which can be set while status.failed is 0). Keying
// on status.failed >= backoffLimit would declare terminal failure one attempt
// too early: with backoffLimit 3 the Job is still entitled to a fourth pod
// while failed = 3 (R65 review P3-a).
func (r *LoopReconciler) cloneJobFailed(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// surfaceCloneFailed (I284) records the terminal clone failure on the Loop
// (WorkspaceCloneFailed=True + one Warning Event on the transition — the F84
// pattern: the hold must be visible on the object, not silent). The message
// is stable for a given shape (no counters, no age) so a held Loop does not
// rewrite its status every reconcile.
func (r *LoopReconciler) surfaceCloneFailed(loop *csxv1alpha1.Loop, msg string) {
	was := conditionTruePresent(loop, csxv1alpha1.WorkspaceCloneFailedCondition)
	setCondition(loop, csxv1alpha1.WorkspaceCloneFailedCondition, metav1.ConditionTrue, "CloneFailed", msg)
	if !was && r.Recorder != nil {
		r.Recorder.Eventf(loop, corev1.EventTypeWarning, "CloneFailed", "%s", msg)
	}
}

// cloneTerminalFailureMessage builds the WorkspaceCloneFailed message for a
// terminally failed first clone (the git-clone-did-not-complete branch):
// the Job name, the retry exhaustion, the Suspended sandbox, and the
// delete-the-Job re-run guidance. T-50: with a repo the message names the
// workspace host (the target of the failed operation) and points at the
// evidence — the clone Job's pod log (the git error) and the per-Loop DNS
// forwarder's audit record (the resolution outcome for the host). No cause
// claim: the host is named as the target, never as something "unresolvable".
// With no repo (spec note 5) it is byte-identical to the pre-T-50 text
// (spec AC4).
func cloneTerminalFailureMessage(jobName, loopName, repo string) string {
	h := workspaceRepoHostClause(repo)
	if h == "" {
		return "the clone Job " + jobName + " failed (the git clone did not complete within its retries); the sandbox is held Suspended; " + cloneRerunHint
	}
	return "the clone Job " + jobName + h + " failed (the git clone did not complete within its retries); the git error is in the clone Job's pod log" + workspaceRepoAuditPointer(loopName) + "; the sandbox is held Suspended; " + cloneRerunHint
}

// cloneRerunHint ends every WorkspaceCloneFailed message. A finished clone Job
// expires (T-79), and the operator then creates it again, so a held Loop is
// retried without anyone acting.
const cloneRerunHint = "delete the clone Job to re-run the clone now (a finished Job expires after 24h and the clone then runs again)"

// cleanupCloneJob runs when a first clone is no longer needed: delete the
// clone pod (releases the RWO workspace PVC for the sandbox) and the clone
// netpol. The netpol is owner-filtered (a foreign netpol of the same name is
// left alone, I42c); the pod is NOT — any live clone-for-labelled pod is
// deleted, foreign or not. The clone gate (clonePodStillPresent) holds the
// sandbox while ANY live labelled pod exists, so deleting a foreign labelled
// pod is what makes that hold resolve (leaving it would hold the Loop
// forever); an unreadable pod list fails closed (no delete, requeue). The Job
// object is not deleted here: it stays as evidence until its TTL deletes it
// (24h after it finishes, T-79) or the Loop is deleted (owner ref). A stale
// WorkspaceCloneFailed is cleared (the failure no longer applies: baseCommit
// pinned or repo removed).
//
// T-53 (the clone Job race; devops' T-52 kind run, .samples/t52-lab-061b94f/
// run1-failed/06-root-cause.md): while a live clone pod exists, the pod
// delete runs ONLY once the clone Job has recorded a terminal outcome —
// status.succeeded > 0, a JobFailed condition, or the Job gone. The Job
// controller spawns a retry pod while the Job has neither recorded: deleting
// the live clone pod in that window makes it count the attempt FAILED and
// spawn retry pods on its backoff (10s/20s/40s), and each live retry re-arms
// cloneGateSuspended (the RWO workspace PVC hold) — in T-52 that suspended
// the sandbox and SIGTERMed the in-flight agent, leaving an empty claim.
// Holding the whole cleanup (pod, netpol, stale condition) until the outcome
// is recorded is safe: the Owns(Job) watch re-triggers the pass that
// proceeds, and a cached Job read can lag behind (hold one more pass) but
// never run ahead (a recorded outcome in the cache is real). A read error is
// fail-closed (returned; the caller requeues) — never delete on an unknown
// outcome.
func (r *LoopReconciler) cleanupCloneJob(ctx context.Context, loop *csxv1alpha1.Loop) error {
	pods, listErr := r.listClonePods(ctx, loop)
	if listErr != nil {
		// A LIST error is fail-closed: do not remove the clone netpol (or
		// delete pods) on an unreadable pod list; the caller requeues on the
		// error.
		return listErr
	}
	// T-53: the pod delete is safe only once the clone Job cannot spawn a
	// retry pod anymore (see the function comment). No live pod -> nothing to
	// hold for (the netpol / stale-condition cleanup below proceeds).
	for i := range pods {
		if pods[i].DeletionTimestamp == nil {
			jobName := cloneJobName(loop.Name)
			job := &batchv1.Job{}
			jerr := r.Get(ctx, types.NamespacedName{Namespace: loop.Namespace, Name: jobName}, job)
			switch {
			case jerr != nil && apierrors.IsNotFound(jerr):
				// The Job is gone (GC'd with the Loop or deleted out-of-band):
				// nothing can spawn; clean up the orphan pods below.
			case jerr != nil:
				return fmt.Errorf("get clone Job %s for the T-53 cleanup check: %w", jobName, jerr)
			case job.Status.Succeeded > 0 || r.cloneJobFailed(job):
				// A terminal outcome is recorded: the Job cannot spawn a retry
				// pod, so the pod delete is safe.
			default:
				logf.FromContext(ctx).Info("Holding the clone cleanup: the clone Job has not recorded an outcome yet (it could still spawn a retry pod)", "job", jobName, "loop", loop.Name)
				return nil
			}
			break
		}
	}
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil {
			continue
		}
		if err := r.Delete(ctx, p); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete clone pod %s: %w", p.Name, err)
		}
	}
	// The clone netpol (a foreign one of the same name is left alone).
	np := &networkingv1.NetworkPolicy{}
	err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: cloneNetpolName(loop.Name)}, np)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("get clone NetworkPolicy %s: %w", cloneNetpolName(loop.Name), err)
	}
	if err == nil && metav1.IsControlledBy(np, loop) {
		if err := r.Delete(ctx, np); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete clone NetworkPolicy %s: %w", cloneNetpolName(loop.Name), err)
		}
	}
	if conditionTruePresent(loop, csxv1alpha1.WorkspaceCloneFailedCondition) {
		setCondition(loop, csxv1alpha1.WorkspaceCloneFailedCondition, metav1.ConditionFalse, "Resolved", "the clone is complete (or the repo was removed)")
	}
	return nil
}

// listClonePods lists the Loop's clone pods by the clone-for label. The error
// is returned separately (the caller must distinguish absent from unreadable:
// deleting a possibly-running clone pod's netpol on an unreadable list would
// wedge the PVC under a live clone pod).
//
// The list goes through the APIReader (the S3/S4 pod-blind pattern, exactly
// like readBaseCommitFromTerminationMessage and readVerifyJobPod): the
// manager's Pod cache is scoped to the proxy components (cache.ByObject in
// cmd/main.go), so a cached List never sees the clone pod — the gate would
// open on a blind pod list (the sandbox scheduled onto a PVC the clone pod
// still holds) and the cleanup would never delete the pod.
func (r *LoopReconciler) listClonePods(ctx context.Context, loop *csxv1alpha1.Loop) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	reader := r.apiReader
	if reader == nil {
		reader = r
	}
	if err := reader.List(ctx, pods,
		client.InNamespace(loop.Namespace),
		client.MatchingLabels{cloneForLabel: loop.Name}); err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// ensureCloneNetworkPolicy creates (or updates) the clone pod's
// <loop>-clone-netpol: ingress deny-all; egress = DNS + (in-cluster repo:
// the repo-peer rule on the repo port; external repo: the egress proxy, the
// clone's git fetch traverses it through the proxy's SNI allowlist —
// workspaceInitProxyHost). The deliver netpol (ensureDeliverNetPolicies) is
// the shape. It is a no-op when no first clone is needed (cleanupCloneJob
// removes the netpol there).
func (r *LoopReconciler) ensureCloneNetworkPolicy(ctx context.Context, loop *csxv1alpha1.Loop) error {
	if !cloneJobNeeded(loop) {
		return nil
	}
	name := cloneNetpolName(loop.Name)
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
	} else if r.workspaceInitNeedsProxy(loop) {
		// An external repo host: the egress proxy (the clone container's git
		// fetch is routed through it via the proxy env — workspaceInitContainer
		// sets it, and ensureEgressProxy puts the repo host in the SNI
		// allowlist).
		peer := networkingv1.NetworkPolicyPeer{
			PodSelector: &metav1.LabelSelector{MatchLabels: egressProxyLabels(loop.Name)},
		}
		protocol := corev1.ProtocolTCP
		egress = append(egress, networkingv1.NetworkPolicyEgressRule{
			To:    []networkingv1.NetworkPolicyPeer{peer},
			Ports: []networkingv1.NetworkPolicyPort{{Port: intstrPtr32(egressProxyPort), Protocol: &protocol}},
		})
	}
	npol := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: loop.Namespace,
			Labels:    map[string]string{cloneForLabel: loop.Name},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: clonePodSelector(loop.Name),
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{},
			Egress:      egress,
		},
	}
	if _, err := r.createOrUpdateNP(ctx, loop, npol); err != nil {
		return fmt.Errorf("create clone netpol %s: %w", name, err)
	}
	return nil
}

// cloneGateSuspended is the sandbox gate for the clone: the sandbox is held
// Suspended fail-closed while the FIRST clone is not done —
//
//   - status.baseCommit is empty (any state: the Job not created yet — the
//     clone Job is ensured AFTER ensureSandbox in the same reconcile, so the
//     gate must not assume the Job exists and the read must be order-
//     independent, the I42c-review-P2 pattern; the clone in progress; a
//     terminal failure — WorkspaceCloneFailed is surfaced by
//     cloneJobOutcome, so the hold is visible on the object, not silent —
//     or the evidence-gone case: a Succeeded Job whose pod was deleted before
//     the SHA was read back; the agent must not run with no pinned base);
//
//   - or, once status.baseCommit is recorded, a live clone pod still exists
//     (it holds the RWO workspace PVC; the sandbox must not be scheduled onto
//     it even once baseCommit is recorded — e.g. the operator restarted
//     between the record and the pod delete: ensureSandbox runs BEFORE
//     cleanupCloneJob in the same reconcile, so the reconcile right after the
//     pin must hold).
//
// It fails closed on a read error (a hold is the safe direction: the PVC is
// RWO).
func (r *LoopReconciler) cloneGateSuspended(ctx context.Context, loop *csxv1alpha1.Loop) bool {
	if loop.Spec.Workspace.Repo == "" {
		return false
	}
	if loop.Status.BaseCommit != "" {
		// Pinned: the clone is done — hold only while a live clone pod still
		// exists (the RWO PVC holder).
		return r.clonePodStillPresent(ctx, loop)
	}
	// baseCommit empty: hold fail-closed (see the function comment).
	return true
}

// clonePodStillPresent reports whether a live clone pod (the RWO workspace
// PVC holder) still exists for the Loop, by the clone-for label through the
// APIReader (the pod-blind pattern, as listClonePods). An unreadable list
// fails closed (hold). A foreign pod with the same label also holds:
// cleanupCloneJob deletes it on the same pass, so the hold always resolves.
func (r *LoopReconciler) clonePodStillPresent(ctx context.Context, loop *csxv1alpha1.Loop) bool {
	pods, err := r.listClonePods(ctx, loop)
	if err != nil {
		return true
	}
	for i := range pods {
		if pods[i].DeletionTimestamp == nil {
			return true
		}
	}
	return false
}
