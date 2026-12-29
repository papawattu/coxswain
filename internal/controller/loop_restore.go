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

// B2 (PLAN-BETA, PLAN.md Phase 3 part 2): restore, rollback and fork.
//
// Three behaviours share one mechanism: the operator recreates the Loop's
// workspace PVC with spec.dataSource = a VolumeSnapshot (a PVC dataSource
// is immutable — the PVC is deleted and recreated), then the A2 PVC-resume
// path picks the Loop up on the restored content.
//
//   - RESTORE (reactive): the workspace PVC is LOST (NotFound — e.g. a
//     local-path PV loss, or an operator bug that deleted it) and the Loop
//     has a usable checkpoint. The operator restores from the latest
//     ReadyToUse checkpoint and surfaces it (Restore Event + the Restore
//     condition). No usable checkpoint: it falls back to the A2 PVC-resume
//     (recreate the PVC EMPTY) and surfaces THAT (I90: the fallback is
//     visible — a Restore Event + the Restore condition, not a silent
//     ignore).
//   - ROLLBACK (explicit): spec.restoreFrom: iter-N names the checkpoint
//     the operator restores from. The checkpoint must EXIST (a recorded
//     status.checkpoints entry whose VolumeSnapshot is present) and be
//     ReadyToUse. An unknown iter is rejected VISIBLY (Restore condition
//     False reason RestoreSourceMissing + an Event, terminal — the object
//     is gone); a not-yet-ready snapshot is DEFERRED (Restore condition
//     False reason RestoreSourceNotReady + an Event, retried each
//     reconcile — the in-progress state, no restore decision, I49).
//   - FORK (explicit, at creation): spec.forkOf {loop, iteration} seeds the
//     Loop from another Loop's checkpoint. At start the operator restores
//     this Loop's OWN workspace PVC from the source snapshot
//     checkpoint-<loop>-iter-<N>; the fork then runs a normal one-shot
//     Loop (own branch, own deliver, own PR — ADR-0003: forks, not
//     re-tasks). Deleting the source Loop does NOT break a fork that has
//     already restored: the fork's PVC owns its content (the content was
//     materialised from the snapshot at restore), and the source's
//     checkpoint GC (the source's finalizer, CleaningUp) deletes the
//     SOURCE's snapshots, which the fork no longer reads. The fork's
//     restore is a ONE-SHOT decision recorded in the Restore condition
//     (True/Restored): once the restore is complete the fork does not
//     re-restore and does not treat a gone source snapshot as a lost-PVC
//     fallback case — the PVC is present.
//
// The PVC replacement is LEVEL-BASED (no blocking poll in Reconcile): the
// decision, the sandbox stop, the PVC delete and the PVC create are each a
// separate reconcile step, and progress is recorded in the Restore
// condition (the decision survives a restart — the reviewer's P1, the R-B2
// review at 20ef538):
//
//  1. a rollback target with a READY source and a PRESENT PVC: the sandbox
//     is STOPPED (Suspended — a mounted PVC is held by
//     kubernetes.io/pvc-protection until the pod is gone; the A2 kill path
//     stops it the same way) and the Restore condition is False reason
//     StoppingSandbox (the in-progress state — no PVC change yet, no
//     restore decision, I49). The PVC is NOT deleted yet (the delete of a
//     still-mounted PVC would not complete on a real cluster).
//  2. a rollback target with a ready source and the sandbox STOPPED: the
//     PVC is DELETED (the dataSource is immutable — delete + recreate is
//     the only way) and the condition is False reason DeletingPVC. The
//     delete is async (the apiserver removes the object after the
//     finalizer work is done); a still-present PVC (a pending delete) does
//     NOT re-trigger the delete (idempotent) and the reconcile returns.
//  3. a rollback target with a ready source and the PVC GONE: the PVC is
//     CREATED with spec.dataSource = the snapshot (AlreadyExists is a
//     success — a concurrent pass created it; the content is from the
//     snapshot either way) and the condition is True reason Restored (the
//     one-shot marker). The restore then completes: no further PVC action
//     until the next explicit restoreFrom (the next rollback re-arms via
//     the spec's generation — see the marker discussion in
//     b2RestoreTarget).
//
// A FORK runs the same steps at creation, but the PVC is ABSENT (a fresh
// Loop) and the sandbox does not exist yet, so it skips the stop + delete
// and goes straight to the create (step 3). A LOST-PVC restore is the
// reactive case: the PVC is already gone, so it also goes straight to the
// create (step 3), with the terminal WorkspaceLost fail (D84(c), F74) when
// the latest checkpoint is missing — the A2 empty fallback that recreated
// the PVC empty and carried on is gone.
//
// The Restore condition is set on every restore decision (the I83 pattern:
// the condition is the durable record; the Event is the transient signal).
// It is NOT re-set on every reconcile once the restore is complete (True/
// Restored stays until the next explicit restoreFrom or the Loop ends) —
// a re-set on every reconcile would churn the status and race the A2 path.

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// B2 checkpoint-source resolution.
//
// resolveCheckpointSource reads the VolumeSnapshot named after the Loop's
// checkpoint for (loopName, iteration) and returns (snapshot, decision):
//   - decision "ready": the snapshot exists AND is ReadyToUse
//     (status.readyToUse == true) — the operator may recreate the PVC
//     from it.
//   - decision "notready": the snapshot exists but is not ReadyToUse yet —
//     DEFER (requeue; the in-progress state, no decision, I49).
//   - decision "missing": the snapshot does not exist — the checkpoint is
//     gone (GC'd or never taken) — the operator must not restore from it
//     (the Restore condition names the reason; the Event is emitted).
//   - decision "crdmissing": the VolumeSnapshot CRD is not installed, so
//     no snapshot can be resolved at all. The operator reports this as its
//     own decision (F52 A1) so the Restore condition does not name a cause
//     it never checked ("never taken, or GC'd") on a cluster that cannot
//     hold checkpoints in the first place.
//
// A read error (other than NotFound) is reported as "error" (the caller
// requeues; the operator does not make a restore decision on a transient
// read failure — the conservative reading, as in B1's support check).
const (
	b2SourceReady      = "ready"
	b2SourceNotReady   = "notready"
	b2SourceMissing    = "missing"
	b2SourceCRDMissing = "crdmissing"
	b2SourceError      = "error"
)

// resolveCheckpointSource reads the checkpoint's VolumeSnapshot and
// classifies it (ready / notready / missing / crdmissing / error). It is a
// method on the reconciler so the specs can drive it (the snapshot CRD seam:
// a cluster without the CRD gets "crdmissing" — the operator must not read a
// type the RESTMapper does not resolve; B1's I88 gate). When the CRD is
// absent (snapshotCRDPresent=false), every source is reported as
// "crdmissing" (the operator cannot read a type the RESTMapper does not
// resolve; reading it would wedge the manager's cache — the I88 gate, B1).
// The returned error is the failed read behind "error", for the caller's log.
func (r *LoopReconciler) resolveCheckpointSource(ctx context.Context, ns, loopName string, iteration int) (*unstructured.Unstructured, string, error) {
	if !r.snapshotCRDPresentCall(ctx) {
		return nil, b2SourceCRDMissing, nil
	}
	name := checkpointName(&coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: loopName}}, iteration)
	snap := &unstructured.Unstructured{Object: map[string]any{unstructuredAPI: snapshotGV, unstructuredKind: volumeSnapshotKind}}
	snap.SetGroupVersionKind(volumeSnapshotGVK)
	key := types.NamespacedName{Namespace: ns, Name: name}
	if err := r.Get(ctx, key, snap); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, b2SourceMissing, nil
		}
		return nil, b2SourceError, err
	}
	ready, found, _ := unstructured.NestedBool(snap.Object, "status", "readyToUse")
	if !found || !ready {
		return snap, b2SourceNotReady, nil
	}
	return snap, b2SourceReady, nil
}

// b2RestoreTarget names the checkpoint a Loop should restore from, and
// WHY (the Restore condition's message carries it). For a rollback
// (spec.restoreFrom) the target is the named iter; for a fork (spec.forkOf)
// it is the source checkpoint; for a lost-PVC restore it is the latest
// recorded checkpoint.
type b2RestoreTarget struct {
	loopName  string // the Loop whose checkpoints are the source
	iteration int    // the checkpoint's iteration
	snapshot  string // the checkpoint's VolumeSnapshot name (checkpointName)
	kind      b2Kind // the restore's kind (the condition's message)
	// untrusted (F47) marks a lost-PVC target built when status.checkpoints
	// has entries but none is a checkpoint of this Loop: there is no source, so
	// the terminal WorkspaceLost fail applies (D84(c), F74; iteration is -1).
	untrusted bool
}

// b2Kind names the restore's kind (the Restore condition's message).
type b2Kind string

const (
	b2KindLostPVC  b2Kind = "lostPVC"    // the workspace PVC was lost (reactive restore)
	b2KindRollback b2Kind = "rollback"   // spec.restoreFrom (explicit)
	b2KindFork     b2Kind = "fork"       // spec.forkOf (explicit, at creation)
	b2KindFallback b2Kind = "noSnapshot" // the PVC was lost with no usable checkpoint (D84(c): the terminal fail)
)

// b2RestoreTarget computes the Loop's restore target (nil when no restore
// applies this reconcile):
//
//   - a FORK (spec.forkOf) whose restore is not yet complete: the source
//     checkpoint (one-shot at creation).
//   - a ROLLBACK (spec.restoreFrom): the named iter, when the restore for
//     that target has not yet completed. The one-shot marker is the Restore
//     condition itself (True/Restored) keyed on the spec's restore TARGET
//     (restoreCompletedForSpec), NOT on metadata.generation: a generation key
//     re-armed a completed rollback on any spec edit (F35: `cox pause`
//     patches spec.suspend), wiping the work done since the restore. The CRD
//     makes restoreFrom immutable, so the target only changes through a
//     bypassing client or by setting restoreFrom on a Loop that had none.
//   - a LOST workspace PVC (NotFound) with no completed restore for the
//     current generation: the reactive case — the latest recorded
//     checkpoint (nil when none — the terminal WorkspaceLost fail applies,
//     D84(c), F74). The reactive case re-evaluates every reconcile until the
//     PVC is back (or the Loop is Failed).
//
// The in-progress markers (StoppingSandbox / DeletingPVC) do NOT stop the
// target from applying: they ARE the restore's progress, and the step
// (b2ApplyRestoreStep) is idempotent on them (a still-present PVC while
// DeletingPVC is not re-deleted; a running sandbox while StoppingSandbox is
// not re-updated).
func (r *LoopReconciler) b2RestoreTarget(ctx context.Context, loop *coxv1alpha1.Loop) *b2RestoreTarget {
	// A completed restore is one-shot: the condition is the marker, keyed on
	// the spec's restore target (restoreCompletedForSpec; F35).
	if restoreCompletedForSpec(loop) {
		// The restore is complete for this spec's restore target. Do NOT
		// re-restore if the PVC is present (re-restore would wipe the Loop's
		// work since the restore). A LOST PVC on a RESTORED Loop is the
		// reactive case again (the PVC was restored once and then lost):
		// the target is the rollback target if set (the explicit one wins),
		// otherwise the latest recorded checkpoint.
		if r.workspacePVCPresent(ctx, loop) {
			return nil // the PVC is present: the restore is complete, do not re-restore
		}
		if loop.Spec.RestoreFrom != "" {
			if it, err := parseRestoreFrom(loop.Spec.RestoreFrom); err == nil {
				return &b2RestoreTarget{loopName: loop.Name, iteration: it, snapshot: checkpointName(loop, it), kind: b2KindRollback}
			}
		}
		return r.b2LostPVCTarget(ctx, loop)
	}
	// A fork: seed from the source checkpoint (one-shot at creation; a fork
	// never re-arms — its spec.forkOf is immutable and its Restore marker is
	// written with the fork's generation).
	if loop.Spec.ForkOf != nil {
		return &b2RestoreTarget{loopName: loop.Spec.ForkOf.Loop, iteration: loop.Spec.ForkOf.Iteration,
			snapshot: checkpointName(&coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: loop.Spec.ForkOf.Loop}}, loop.Spec.ForkOf.Iteration), kind: b2KindFork}
	}
	// A rollback: the named iter (one-shot per spec generation).
	if loop.Spec.RestoreFrom != "" {
		if it, err := parseRestoreFrom(loop.Spec.RestoreFrom); err == nil {
			return &b2RestoreTarget{loopName: loop.Name, iteration: it, snapshot: checkpointName(loop, it), kind: b2KindRollback}
		}
		// A malformed restoreFrom is rejected visibly (the condition + the
		// Event, below in b2ApplyRestoreStep); no target. The CRD pattern
		// validates the shape at admission, so this is a defensive branch
		// (a Loop created with a bypassing client or a future CRD relaxation).
		return nil
	}
	// A lost PVC (no explicit restore): the reactive case.
	return r.b2LostPVCTarget(ctx, loop)
}

// b2LostPVCTarget returns the reactive restore target when the workspace
// PVC is LOST (NotFound) and no explicit restore applies: the latest
// recorded checkpoint (status.checkpoints' last entry), or nil (no usable
// checkpoint — the caller applies the terminal WorkspaceLost fail, D84(c)).
// It returns nil when the PVC is present (the reactive case does not apply —
// the PVC is there).
func (r *LoopReconciler) b2LostPVCTarget(ctx context.Context, loop *coxv1alpha1.Loop) *b2RestoreTarget {
	if r.workspacePVCPresent(ctx, loop) {
		return nil // the PVC is present: no reactive restore
	}
	// A transient read failure (a non-NotFound error): no decision (the
	// operator does not act on a failed read; the next reconcile retries).
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: loop.Namespace, Name: workspacePVCName(loop.Name)}, pvc); err != nil && !apierrors.IsNotFound(err) {
		return nil
	}
	// The PVC is LOST. The latest recorded checkpoint is the restore source
	// (nil when none — the terminal WorkspaceLost fail applies, D84(c)).
	cps := loop.Status.Checkpoints
	if len(cps) == 0 {
		return nil
	}
	// F47: status is user-writable, so take the last entry that is a checkpoint
	// of THIS Loop (name shape + the Loop label on the snapshot), never a
	// forged name that points at another Loop's snapshot.
	var last coxv1alpha1.CheckpointStatus
	found := false
	for _, cp := range slices.Backward(cps) {
		trust, _ := r.checkpointEntryTrusted(ctx, loop, cp)
		switch trust {
		case checkpointTrusted, checkpointGone:
			// Gone (a well-formed name whose snapshot is absent) stays the
			// target: resolveCheckpointSource reports it Missing and the
			// terminal WorkspaceLost fail applies (D84(c), F74; the I90 cause
			// record is on the Restore condition).
			last, found = cp, true
		case checkpointUnknown:
			return nil // a failed read is no decision
		}
		if found {
			break
		}
	}
	if !found {
		// Entries recorded but none trusted: take the VISIBLE terminal fail
		// (D84(c), F74; the I90 cause record is on the Restore condition),
		// not a silent empty workspace.
		return &b2RestoreTarget{loopName: loop.Name, iteration: -1, kind: b2KindLostPVC, untrusted: true}
	}
	return &b2RestoreTarget{loopName: loop.Name, iteration: last.Iteration, snapshot: last.Name, kind: b2KindLostPVC}
}

// workspacePVCPresent reports whether the Loop's workspace PVC currently
// exists and is NOT being deleted (a transient read failure is reported as
// "not present" — the caller's decision is retried next reconcile, and a
// failed read is not grounds for a restore decision — the conservative
// reading, as in B1's support check). A PVC with a non-nil DeletionTimestamp
// is treated as NOT present (it is being deleted; the kubernetes.io/
// pvc-protection finalizer holds it until no pod uses it, and it is not
// usable while Terminating). This is the B2 fix: the reactive restore
// trigger (b2LostPVCTarget) and the completed-restore check both consult
// this function, and a Terminating PVC must be treated as LOST so the
// restore can start (the old code returned true for a Terminating PVC, so
// the reactive restore never started and the PVC was stuck in Terminating
// behind the pvc-protection finalizer held by the pods that mount it).
func (r *LoopReconciler) workspacePVCPresent(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	pvc := &corev1.PersistentVolumeClaim{}
	err := r.Get(ctx, types.NamespacedName{Namespace: loop.Namespace, Name: workspacePVCName(loop.Name)}, pvc)
	if err != nil {
		return false // NotFound or a transient read failure: not present
	}
	// A PVC with a non-nil DeletionTimestamp is being deleted (the apiserver
	// has accepted the delete; the finalizer work is in progress). It is not
	// usable (the kubernetes.io/pvc-protection finalizer holds it until no
	// pod uses it), so treat it as NOT present.
	if pvc.DeletionTimestamp != nil {
		return false
	}
	return true
}

// parseRestoreFrom parses "iter-N" (the CRD pattern validates the shape;
// this is the int extraction, error = malformed). Iteration 0 is a valid
// checkpoint (the first verify; the same lesson as B1's iter-0).
func parseRestoreFrom(s string) (int, error) {
	rest, ok := strings.CutPrefix(s, "iter-")
	if !ok || rest == "" {
		return 0, fmt.Errorf("malformed restoreFrom %q", s)
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("malformed restoreFrom %q", s)
	}
	return n, nil
}

// b2RestoreHoldSuspended reports whether the B2 workspace restore is in
// progress in a way that must hold the sandbox Suspended (the reviewer's
// design point (b), R-B2): the Restore condition is False, reason
// StoppingWorkloads, StoppingSandbox or DeletingPVC. ensureSandbox consults it BEFORE the
// gate cascade: while the restore is in progress, the sandbox must not be
// flipped back to Running mid-restore (a flip would remount the PVC the
// restore is about to delete — kubernetes.io/pvc-protection would hold the
// delete until the pod was gone again, stalling the sequence). The hold
// clears with the one-shot marker (True/Restored): from the next reconcile
// the sandbox is built as usual on the restored content (the A2 PVC-resume
// path). A REJECTED (False/RestoreSourceMissing or RestoreSourceUntrusted) or
// DEFERRED (False/RestoreSourceNotReady) restore does NOT apply to the sandbox: those
// states leave the PVC and the sandbox untouched (the deferred restore may
// not touch the sandbox at all — its snapshot is not ready; the rejected
// target is gone).
func (r *LoopReconciler) b2RestoreHoldSuspended(loop *coxv1alpha1.Loop) bool {
	return restoreStepInProgress(loop)
}

// restoreStepInProgress reports whether the Restore condition is one of the
// in-progress step reasons the restore passes set while they run
// (StoppingWorkloads, StoppingSandbox, DeletingPVC). It is the phase-independent
// "a restore has started and has not completed or been rejected" test: the
// sandbox hold (b2RestoreHoldSuspended) and the deliver gate (deliveryRequested,
// F77's F3.3 half) both read it. A REJECTED (False/RestoreSourceMissing or
// False/RestoreSourceUntrusted) or DEFERRED (False/RestoreSourceNotReady)
// restore is NOT in progress.
func restoreStepInProgress(loop *coxv1alpha1.Loop) bool {
	c := meta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.RestoreCondition)
	if c == nil || c.Status != metav1.ConditionFalse {
		return false
	}
	return c.Reason == coxv1alpha1.RestoreReasonStoppingWorkloads ||
		c.Reason == coxv1alpha1.RestoreReasonStoppingSandbox ||
		c.Reason == coxv1alpha1.RestoreReasonDeletingPVC
}

// sandboxPodGone reports whether the Loop's sandbox POD is gone — the
// REST of the restore's level-based sequence (the PVC delete) may advance
// only once the pod is gone.
//
// "Stopped" here means the POD is gone, NOT just the sandbox's
// spec.operatingMode == Suspended (the reviewer's design point (a), R-B2):
// spec-level suspension is a REQUEST — the pod still exists (and still
// mounts the workspace PVC) while the agent-sandbox controller acts on it,
// and kubernetes.io/pvc-protection holds the PVC until no pod uses it.
// Deleting the PVC on a Suspended-but-pod-still-present sandbox would not
// complete on a real cluster (the delete would stay in Terminating behind
// pvc-protection). The operator therefore advances the delete step only
// once the pod is actually gone (NotFound). A read error is reported as the
// error (the caller requeues; no decision on a transient read failure).
func (r *LoopReconciler) sandboxPodGone(ctx context.Context, loop *coxv1alpha1.Loop) (bool, error) {
	pod := &corev1.Pod{}
	key := client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}
	if err := r.Get(ctx, key, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil // no pod: the sandbox is gone
		}
		return false, err
	}
	return false, nil // the pod is still present
}

// stopSandboxForRestore sets the sandbox's operatingMode to Suspended (the
// A2 kill path's stop: a PVC delete is held by kubernetes.io/pvc-protection
// while the sandbox's pod still mounts the PVC — the operator must stop the
// sandbox first and let the pod go before the PVC can be deleted). A missing
// sandbox is a no-op (nothing to stop — the fork case and a Loop whose
// sandbox was never built).
func (r *LoopReconciler) stopSandboxForRestore(ctx context.Context, loop *coxv1alpha1.Loop) error {
	sb := &sandboxv1beta1.Sandbox{}
	key := client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}
	if err := r.Get(ctx, key, sb); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get sandbox %s for the restore stop: %w", key, err)
	}
	if sb.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeSuspended {
		return nil // already suspended
	}
	sb.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	if err := r.Update(ctx, sb); err != nil {
		return fmt.Errorf("suspend sandbox %s for the restore: %w", key, err)
	}
	log.FromContext(ctx).Info("sandbox suspended for the workspace restore (pvc-protection holds a mounted PVC)", "sandbox", sandboxName(loop.Name), "loop", loop.Name)
	return nil
}

// deleteWorkspacePVC deletes the Loop's workspace PVC (the level-based
// restore's delete step). The delete is ASYNC (the apiserver removes the
// object only after the finalizer work is done — on a real cluster the csi
// driver releases the volume and the pvc-protection finalizer is removed
// when no pod uses the PVC); the caller does NOT wait (the Reconcile must
// never block on the PVC's delete — the reviewer's P1, the R-B2 review at
// 20ef538). A NotFound is a success (the PVC was already gone).
func (r *LoopReconciler) deleteWorkspacePVC(ctx context.Context, loop *coxv1alpha1.Loop) error {
	pvc := &corev1.PersistentVolumeClaim{}
	key := types.NamespacedName{Namespace: loop.Namespace, Name: workspacePVCName(loop.Name)}
	if err := r.Get(ctx, key, pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil // already gone
		}
		return fmt.Errorf("read workspace PVC %s for the restore delete: %w", key, err)
	}
	if err := r.Delete(ctx, pvc); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete workspace PVC %s for the restore: %w", key, err)
	}
	log.FromContext(ctx).Info("workspace PVC deleted for the restore (the delete is async; the PVC is recreated from the snapshot once it is gone)",
		"pvc", workspacePVCName(loop.Name), "loop", loop.Name)
	return nil
}

// errWorkspacePVCTerminating is returned by createWorkspacePVCFromSnapshot when
// the name is still held by a Terminating PVC: the restore is not complete and
// must wait for the PVC to be fully gone (F36).
var errWorkspacePVCTerminating = errors.New("the old workspace PVC is still Terminating")

// errWorkspacePVCUnconfirmed is returned by createWorkspacePVCFromSnapshot when
// an AlreadyExists create could not be CONFIRMED by a read (F57a). The PVC is
// then not known to exist, so the restore is not complete: the caller requeues
// without a decision and the next pass decides from a fresh read. Both a
// transient read failure and a NotFound (a concurrent pass created the PVC and
// it went away again) land here — neither is evidence that the PVC carries the
// snapshot's content. Before F57 a failed read fell through to `return nil`
// (fail-open) and the callers recorded Restore=True/Restored for a PVC they had
// never seen.
var errWorkspacePVCUnconfirmed = errors.New("the restored workspace PVC could not be confirmed")

// createWorkspacePVCFromSnapshot creates the Loop's workspace PVC with
// spec.dataSource = the named VolumeSnapshot (the level-based restore's
// create step — it runs only when the PVC is GONE, so the name is free).
// AlreadyExists is a success only once a read CONFIRMS the PVC exists and is
// not Terminating (F57a: a failed read is errWorkspacePVCUnconfirmed, not a
// success). The restored PVC is controller-owned by the Loop (the same GC
// contract as the original PVC — a deleted Loop's restored PVC is
// garbage-collected with it).
func (r *LoopReconciler) createWorkspacePVCFromSnapshot(ctx context.Context, loop *coxv1alpha1.Loop, snapshotName string) error {
	newPVC := &corev1.PersistentVolumeClaim{}
	newPVC.Spec = workspacePVCSpec(loop).Spec
	newPVC.Name = workspacePVCName(loop.Name)
	newPVC.Namespace = loop.Namespace
	snapshotGroup := snapshotGroupRef
	newPVC.Spec.DataSource = &corev1.TypedLocalObjectReference{
		APIGroup: &snapshotGroup,
		Kind:     volumeSnapshotKind,
		Name:     snapshotName,
	}
	if err := controllerutil.SetControllerReference(loop, newPVC, r.Scheme); err != nil {
		return fmt.Errorf("set owner on restored workspace PVC %s: %w", newPVC.Name, err)
	}
	if err := r.Create(ctx, newPVC); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// A concurrent pass created it: success — but ONLY once the read
			// confirms it. A Terminating PVC still owns the name
			// (workspacePVCPresent reports it as absent): that is NOT a restored
			// PVC (F36 P2-1: it was reported Restored, and once it finished
			// deleting nothing re-triggered the restore). A read that fails at
			// all is not confirmation either (F57a: it used to fall through to
			// `return nil`, so a restore nobody had seen could be recorded as
			// Restored).
			existing := &corev1.PersistentVolumeClaim{}
			if gerr := r.Get(ctx, client.ObjectKeyFromObject(newPVC), existing); gerr != nil {
				// Unfiltered, like the restore step's other transient-read
				// logs: a read that cannot confirm the PVC is why this pass
				// made no decision, and the next pass retries silently — the
				// log is the only trace of the interruption.
				log.FromContext(ctx).Info("the restored workspace PVC could not be confirmed after AlreadyExists; the restore is not complete",
					"pvc", newPVC.Name, "loop", loop.Name, "readError", gerr.Error())
				return fmt.Errorf("%w: %v", errWorkspacePVCUnconfirmed, gerr)
			} else if existing.DeletionTimestamp != nil {
				return errWorkspacePVCTerminating
			}
			return nil
		}
		// F10: a Forbidden create (a terminating namespace rejects it) is NOT a
		// real failure for the B2 restore: the namespace is going away and the
		// PVC is torn down with it (it is a controller-owned child). The restore
		// decision is already recorded as a condition + Event; returning a
		// Forbidden error here would loop the deleting-Loop reconcile on the
		// restore step and block the checkpoint finalizer forever (the
		// dogfood4-df4 repro). Treat it as a no-op (the PVC will not be usable
		// anyway in a terminating namespace).
		if apierrors.IsForbidden(err) {
			return nil
		}
		return fmt.Errorf("create restored workspace PVC %s from snapshot %s: %w", newPVC.Name, snapshotName, err)
	}
	log.FromContext(ctx).Info("workspace PVC recreated from the checkpoint snapshot",
		"pvc", newPVC.Name, "loop", loop.Name, "snapshot", snapshotName)
	return nil
}

// stopWorkloadsForRestore is the restore's step 0: it deletes the Loop's Jobs
// and waits for their pods, because the restore logic otherwise waits only for
// the SANDBOX pod and a Job pod mounting the PVC keeps it protected
// (kubernetes.io/pvc-protection).
//
// The Jobs are found by label, not by name: those labelled verifyLoopLabel
// ("coxswain.io/loop": the verify, judge and memory-writer Jobs) plus those
// labelled deliverForLabel ("coxswain.io/deliver-for": the deliver Jobs). They
// are deleted with propagationPolicy=Background, so the Job controller deletes
// the Pods once the Jobs are gone. The judge Job's deletion is load-bearing: a
// re-verify after a rollback reuses its <loop>-judge-<iteration> name, so a
// surviving one would give a verdict on another commit (T-80).
//
// The method then lists ALL Pods in the namespace and reports whether any
// Loop-owned pod mounts the PVC (the pod must carry one of the Loop's labels
// AND mount the PVC). "Stopped" = no such pod.
//
// (The envtest has no Job controller, so the spec must manually delete the
// Pods; the kind cluster has the Job controller, so the Pods are deleted
// automatically once the Jobs are deleted.)
//
// (b2ApplyRestoreStep calls this before StoppingSandbox — the restore's
// sequence is: StoppingWorkloads → StoppingSandbox → DeletingPVC →
// Restored.)
func (r *LoopReconciler) stopWorkloadsForRestore(ctx context.Context, loop *coxv1alpha1.Loop) (bool, error) {
	// List the verify Jobs (the B1 label key: verifyLoopLabel).
	verifyJobs := &batchv1.JobList{}
	if err := r.List(ctx, verifyJobs,
		client.InNamespace(loop.Namespace),
		client.MatchingLabels{verifyLoopLabel: loop.Name},
	); err != nil {
		return false, fmt.Errorf("list the verify Jobs for the restore: %w", err)
	}
	// List the deliver Jobs (the B1 label key: deliverForLabel).
	deliverJobs := &batchv1.JobList{}
	if err := r.List(ctx, deliverJobs,
		client.InNamespace(loop.Namespace),
		client.MatchingLabels{deliverForLabel: loop.Name},
	); err != nil {
		return false, fmt.Errorf("list the deliver Jobs for the restore: %w", err)
	}
	// Delete the Jobs (propagationPolicy=Background, so the Job controller
	// deletes the Pods once the Jobs are gone). The delete is idempotent
	// (IsNotFound is tolerated).
	for i := range verifyJobs.Items {
		job := &verifyJobs.Items[i]
		if job.DeletionTimestamp == nil {
			propagation := metav1.DeletePropagationBackground
			if err := r.Delete(ctx, job, &client.DeleteOptions{PropagationPolicy: &propagation}); err != nil && !apierrors.IsNotFound(err) {
				return false, fmt.Errorf("delete the verify Job %s for the restore: %w", job.Name, err)
			}
		}
	}
	for i := range deliverJobs.Items {
		job := &deliverJobs.Items[i]
		if job.DeletionTimestamp == nil {
			propagation := metav1.DeletePropagationBackground
			if err := r.Delete(ctx, job, &client.DeleteOptions{PropagationPolicy: &propagation}); err != nil && !apierrors.IsNotFound(err) {
				return false, fmt.Errorf("delete the deliver Job %s for the restore: %w", job.Name, err)
			}
		}
	}
	// List ALL Pods in the namespace and report whether any Loop-owned pod
	// mounts the workspace PVC. "Loop-owned" = the pod carries one of the
	// Loop's labels (loopLabelKey, verifyLoopLabel, or deliverForLabel).
	// "Mounts the PVC" = the pod's spec.volumes includes a
	// PersistentVolumeClaimVolumeSource with ClaimName = workspacePVCName(loop).
	//
	// The Pod list uses the APIReader (the non-cached client) because the
	// manager's Pod cache is scoped to ProxyComponentSelector (cmd/main.go:
	// the cache ByObject for corev1.Pod uses the proxy label selector), so a
	// cached List would never see the verify/deliver pods (the reviewer's P2,
	// the R-B2 review at e338d06: the Pod cache is limited to proxy pods, so
	// in production the cached List never sees verify pods). The APIReader
	// hits the API server directly, so the verify/deliver pods are always
	// visible. A nil apiReader (a bare test reconciler without
	// SetupWithManager) falls back to the cached client (the envtest has no
	// cache scoping, so the cached List works in envtest).
	//
	// Pods with a deletionTimestamp are NOT skipped (the reviewer's P2, the
	// R-B2 review at e338d06: a pod with a deletionTimestamp still mounts
	// the PVC until it is gone — the kubernetes.io/pvc-protection finalizer
	// holds the PVC until no pod uses it, so a pod being deleted still
	// protects the PVC). The restore must wait until the pod is fully gone
	// (not just terminating).
	podReader := client.Reader(r.Client)
	if r.apiReader != nil {
		podReader = r.apiReader
	}
	podList := &corev1.PodList{}
	if err := podReader.List(ctx, podList, client.InNamespace(loop.Namespace)); err != nil {
		return false, fmt.Errorf("list the pods for the restore: %w", err)
	}
	for i := range podList.Items {
		pod := &podList.Items[i]
		// DO NOT skip pods with a deletionTimestamp (the reviewer's P2, the
		// R-B2 review at e338d06: a pod with a deletionTimestamp still mounts
		// the PVC until it is gone — the kubernetes.io/pvc-protection
		// finalizer holds the PVC until no pod uses it, so a pod being
		// deleted still protects the PVC). The restore must wait until the
		// pod is fully gone (not just terminating).
		// Check if the pod is Loop-owned (it carries one of the Loop's labels).
		loopOwned := false
		if _, ok := pod.Labels[loopLabelKey]; ok && pod.Labels[loopLabelKey] == loop.Name {
			loopOwned = true
		}
		if _, ok := pod.Labels[verifyLoopLabel]; ok && pod.Labels[verifyLoopLabel] == loop.Name {
			loopOwned = true
		}
		if _, ok := pod.Labels[deliverForLabel]; ok && pod.Labels[deliverForLabel] == loop.Name {
			loopOwned = true
		}
		if !loopOwned {
			continue // the pod is not Loop-owned (it does not block the restore).
		}
		// Check if the pod mounts the workspace PVC.
		for _, volume := range pod.Spec.Volumes {
			if volume.PersistentVolumeClaim != nil && volume.PersistentVolumeClaim.ClaimName == workspacePVCName(loop.Name) {
				// The pod is Loop-owned AND mounts the PVC. The restore is
				// in progress (the PVC is protected while this pod is
				// present, even if the pod is being deleted).
				log.FromContext(ctx).Info("Loop-owned pod still mounts the workspace PVC; the restore is in progress",
					"pod", pod.Name, "pvc", workspacePVCName(loop.Name), "loop", loop.Name)
				return false, nil
			}
		}
	}
	// No Loop-owned pod mounts the workspace PVC (the Job controller has
	// deleted the Pods once the Jobs are deleted, or the spec manually
	// deleted them). The restore can proceed.
	log.FromContext(ctx).Info("No Loop-owned pod mounts the workspace PVC; the restore can proceed",
		"pvc", workspacePVCName(loop.Name), "loop", loop.Name)
	return true, nil
}

// restoreSpecKeyMarker brackets the spec restore target recorded in the
// Restored condition's message (F35). A message WITHOUT the marker was written
// before F35, so it carries no key — but it does carry the target it restored
// in its own text ("… (rollback, iter-3)"), which is what
// legacyMarkerCoversSpec compares with the spec (F75, and the P1 fix in pi3's
// first review of PR #337: treating every keyless marker as incomplete re-ran
// a COMPLETED rollback — deleting the workspace PVC and restoring the old
// snapshot — for every Loop that restored on v0.1.1/v0.1.2).
const restoreSpecKeyMarker = " [spec-target="

// specRestoreKey identifies the restore target the Loop's SPEC names: the
// rollback iter, the fork source, or "" (neither: only the reactive lost-PVC
// restore applies). It depends only on the spec, so it is the same whichever
// kind of restore (rollback, fork, lost PVC) wrote the marker.
func specRestoreKey(loop *coxv1alpha1.Loop) string {
	switch {
	case loop.Spec.ForkOf != nil:
		return "fork:" + loop.Spec.ForkOf.Loop + "/" + strconv.Itoa(loop.Spec.ForkOf.Iteration)
	case loop.Spec.RestoreFrom != "":
		return "rollback:" + loop.Spec.RestoreFrom
	default:
		return ""
	}
}

// restoredMessage is the Restored condition's message: the human text plus the
// spec target the restore completed for (the one-shot marker's key).
func restoredMessage(loop *coxv1alpha1.Loop, target *b2RestoreTarget) string {
	return "workspace PVC restored from " + target.snapshot + " (" + string(target.kind) +
		", iter-" + strconv.Itoa(target.iteration) + ")" + restoreSpecKeyMarker + specRestoreKey(loop) + "]"
}

// restoreCompletedForSpec reports whether the one-shot Restored marker covers
// the Loop's current spec restore target (F35). The marker was keyed on
// metadata.generation, so ANY spec edit (e.g. `cox pause` patching
// spec.suspend) re-armed a completed rollback, which deleted the workspace PVC
// and restored the old snapshot over the work done since. It is now keyed on
// the TARGET: an unrelated edit keeps it; a different restore target (only
// reachable by a client that bypasses the CRD immutability rule, or by setting
// restoreFrom/forkOf on a Loop that had none) re-arms it. A marker written
// before this key existed is compared against the target it names in its own
// text (legacyMarkerCoversSpec) — never treated as complete or incomplete
// wholesale, because both choices lose data or skip work for a real
// population.
func restoreCompletedForSpec(loop *coxv1alpha1.Loop) bool {
	c := meta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.RestoreCondition)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != coxv1alpha1.RestoreReasonRestored {
		return false
	}
	_, rest, found := strings.Cut(c.Message, restoreSpecKeyMarker)
	if !found {
		return legacyMarkerCoversSpec(loop, c.Message)
	}
	key, _, _ := strings.Cut(rest, "]")
	return key == specRestoreKey(loop)
}

// legacyMarkerCoversSpec reports whether a keyless (pre-F35) Restored marker
// covers the restore target the Loop's spec names now (F75, R32 I113(b)).
//
// The marker is not information-free: every completion since the restore
// machinery landed writes the kind and the iteration it restored into the
// message ("workspace PVC restored from <snap> (rollback, iter-3)"), and F35
// only APPENDED its [spec-target=…] key to that same text. Comparing the
// target the marker names with the spec's target distinguishes the cases a
// blanket "keyless ⇒ incomplete when the spec names a target" rule cannot:
//
//   - a completed ROLLBACK whose spec.restoreFrom is still the target its
//     marker names is COMPLETE. restoreFrom/forkOf are immutable and nothing
//     clears restoreFrom after a rollback, so every Loop that completed a
//     rollback or a fork on v0.1.1/v0.1.2 (which have B2 but not F35) is in
//     exactly this shape: re-arming it deletes the workspace PVC and restores
//     the old snapshot over everything done since, and announces it with an
//     ordinary Restored Event — silent data loss on upgrade (pi3's P1);
//   - a completed LOST-PVC restore plus a spec.restoreFrom set afterwards is
//     INCOMPLETE: a lost-PVC restore does not vouch for a rollback, and the
//     kinds differ in the text, which is what makes F75's actual defect
//     detectable (a lost-PVC marker cannot cover a rollback target);
//   - a marker whose target cannot be read is COMPLETE. A skipped rollback is
//     recoverable (set the target again); a wiped workspace is not.
func legacyMarkerCoversSpec(loop *coxv1alpha1.Loop, message string) bool {
	// No spec target: the marker was written for a reactive (lost-PVC) restore
	// and there is nothing in the spec for it to cover — complete, which is the
	// behaviour the pre-F35 marker was written for.
	if specRestoreKey(loop) == "" {
		return true
	}
	kind, iteration, ok := legacyRestoreTarget(message)
	if !ok {
		return true // an unreadable target: prefer complete (see above)
	}
	if loop.Spec.ForkOf != nil {
		return kind == b2KindFork && iteration == loop.Spec.ForkOf.Iteration
	}
	it, err := parseRestoreFrom(loop.Spec.RestoreFrom)
	if err != nil {
		return true // a malformed spec target names no restore that could run
	}
	return kind == b2KindRollback && iteration == it
}

// legacyRestoreTarget parses the target a pre-F35 marker recorded in its own
// message: "… (<kind>, iter-<N>)". ok is false when the text does not carry
// that parenthetical, so an unknown shape is never guessed at.
func legacyRestoreTarget(message string) (kind b2Kind, iteration int, ok bool) {
	i := strings.LastIndex(message, "(")
	if i < 0 {
		return "", 0, false
	}
	body, closed := strings.CutSuffix(message[i+1:], ")")
	if !closed {
		return "", 0, false
	}
	kindText, iterText, found := strings.Cut(body, ", iter-")
	if !found || kindText == "" {
		return "", 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(iterText))
	if err != nil || n < 0 {
		return "", 0, false
	}
	return b2Kind(kindText), n, true
}

// setRestoreCondition sets the Restore condition (the B2 durable record)
// with the condition's observedGeneration = the Loop's current generation
// (the one-shot marker's re-arm check: a new spec.restoreFrom bumps the
// generation and invalidates the stale marker).
func setRestoreCondition(loop *coxv1alpha1.Loop, status bool, reason, message string) {
	st := metav1.ConditionFalse
	if status {
		st = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&loop.Status.Conditions, metav1.Condition{
		Type:               coxv1alpha1.RestoreCondition,
		Status:             st,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: loop.Generation,
	})
}

// setRestoreConditionWithEvent sets the Restore condition AND emits the event
// only when the reason or status changed (the reviewer's P2, PR #154 follow-up:
// the event fired on every reconcile in an in-progress state, 2233 in about
// 8 min on kind). The condition carries the steady state; the event marks the
// transition. This is the preferred helper for the in-progress restore steps
// (StoppingWorkloads, StoppingSandbox, DeletingPVC) where the same reason is
// set on every reconcile until the step completes.
func (r *LoopReconciler) setRestoreConditionWithEvent(loop *coxv1alpha1.Loop, reason, message string) {
	// Every in-progress step reports status False.
	c := meta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.RestoreCondition)
	reasonChanged := c == nil || c.Reason != reason || c.Status != metav1.ConditionFalse
	setRestoreCondition(loop, false, reason, message)
	if reasonChanged {
		r.emitRestoreEvent(loop, false, reason, message)
	}
}

// emitRestoreEvent emits the restore Event (the transient signal; the
// condition is the durable record). Best-effort: a nil Recorder (most
// envtests) skips it.
func (r *LoopReconciler) emitRestoreEvent(loop *coxv1alpha1.Loop, status bool, reason, message string) {
	if r.Recorder == nil {
		return
	}
	typ := corev1.EventTypeNormal
	if !status {
		typ = corev1.EventTypeWarning
	}
	r.Recorder.Eventf(loop, typ, "Restore", "Restore=%t reason=%s: %s", status, reason, message)
}

// b2ApplyRestoreStep is the B2 restore step (the reviewer's P1, the R-B2
// review at 20ef538): the level-based workspace restore (restore /
// rollback / fork). It runs BEFORE phaseBootstrap in Reconcile. It:
//
//  1. computes the restore target (b2RestoreTarget — nil means no restore
//     applies this reconcile),
//  2. resolves the source snapshot (ready / notready / missing / error); a
//     fork's snapshot without the source Loop's label is refused here
//     (Restore=False reason RestoreSourceUntrusted + one Event, and a hold
//     without a requeue, like a missing source — I123),
//  3. on notready: DEFERS (Restore=False reason RestoreSourceNotReady +
//     the Event; the requeue is the caller's 5s RequeueAfter — the
//     in-progress state, no restore decision, I49),
//  4. on error: requeues (no decision on a transient read failure),
//  5. on missing: the kind decides — a rollback/fork is TERMINAL
//     (Restore=False reason RestoreSourceMissing + the Event; no requeue —
//     the object is gone); a lost-PVC restore falls back to the terminal
//     WorkspaceLost fail (D84(c), F74) when the checkpoint is missing
//     (Restore=False reason NoUsableCheckpoint as the cause record + the
//     Restore Event — I90: the decision is VISIBLE),
//  6. on ready: the PVC replacement, level-based:
//     - the sandbox running -> STOP it (Suspended) + Restore=False reason
//     StoppingSandbox (the PVC is held by pvc-protection while mounted —
//     delete it only once the sandbox is stopped, like the A2 kill
//     path);
//     - the sandbox stopped and the PVC present -> DELETE the PVC +
//     Restore=False reason DeletingPVC (a still-present PVC (a pending
//     delete) does NOT re-trigger the delete);
//     - the PVC gone -> CREATE it from the snapshot (AlreadyExists is a
//     success) + Restore=True reason Restored (the one-shot marker).
//
// It returns (changed, requeue, err). changed is true when the condition
// was (re)set this pass; requeue is true when a requeue is needed
// (notready, error, or an in-progress stop/delete — the 5s RequeueAfter in
// the caller's FINAL return); err is a real failure (the caller returns
// it). The step persists the condition at the point of decision (the I90
// write: a later step in the same reconcile failing must not lose the
// decision — the Status().Update here is what survives it), and the
// caller's finalizeLoopStatus skips the re-write when the step already
// persisted.
// b2ApplyLostPVCRestore handles the fork and lost-PVC restore cases (a fresh
// Loop — the PVC is absent — and a lost-PVC restore — the PVC is gone or
// being deleted). If the PVC is still present (the Get succeeds, even with a
// DeletionTimestamp — the B2 fix: a PVC with a non-nil DeletionTimestamp is
// treated as NOT present by workspacePVCPresent, but the apiserver still has
// the object), the verify/deliver Jobs must be STOPPED first (they mount the
// PVC and hold it in Terminating via kubernetes.io/pvc-protection), then wait
// for the PVC to be fully gone. If the PVC is gone (NotFound), create it from
// the snapshot. The fork-retention label is claimed for forks (the source's
// GC skips the snapshot while the label is present); a lost-PVC restore does
// NOT touch the label (it restores from the Loop's OWN snapshot).
func (r *LoopReconciler) b2ApplyLostPVCRestore(ctx context.Context, loop *coxv1alpha1.Loop, target *b2RestoreTarget, persist func()) (bool, bool, bool, error) {
	pvc := &corev1.PersistentVolumeClaim{}
	pvcErr := r.Get(ctx, types.NamespacedName{Namespace: loop.Namespace, Name: workspacePVCName(loop.Name)}, pvc)
	if pvcErr == nil {
		// The PVC is still present (even if Terminating). Stop the sandbox
		// first (the sandbox pod carries the loop label and mounts the
		// workspace PVC; it must be suspended so the pod is deleted and the
		// PVC is released — the reviewer's P1, the R-154 kind run: the lost-PVC
		// path deadlocked because the sandbox was never stopped), then stop
		// the verify/deliver Jobs (they mount the PVC and hold it in
		// Terminating via kubernetes.io/pvc-protection), then wait for the PVC
		// to be fully gone.
		if err := r.stopSandboxForRestore(ctx, loop); err != nil {
			log.FromContext(ctx).Error(err, "the restore could not stop the sandbox; no decision on a transient read failure",
				"loop", loop.Name)
			return false, true, true, nil
		}
		workloadsStopped, err := r.stopWorkloadsForRestore(ctx, loop)
		if err != nil {
			log.FromContext(ctx).Error(err, "the restore could not stop the Loop-owned workloads; no decision on a transient read failure",
				"loop", loop.Name)
			return false, true, true, nil
		}
		if !workloadsStopped {
			r.setRestoreConditionWithEvent(loop, coxv1alpha1.RestoreReasonStoppingWorkloads,
				"restoring the workspace PVC from "+target.snapshot+" ("+string(target.kind)+"): the Loop-owned workloads are being stopped (the PVC is held by pvc-protection while they mount it)")
			persist()
			return true, true, true, nil
		}
		// F36 (P2-2): actually DELETE it. This branch only announced the
		// delete, so a fork or lost-PVC restore whose own PVC was present
		// could never complete. The delete is idempotent (a Terminating PVC is
		// a no-op) and async: the PVC is recreated from the snapshot once it
		// is gone.
		if err := r.deleteWorkspacePVC(ctx, loop); err != nil {
			log.FromContext(ctx).Error(err, "the restore could not delete the workspace PVC; no decision on a transient failure",
				"loop", loop.Name)
			return false, true, true, nil
		}
		r.setRestoreConditionWithEvent(loop, coxv1alpha1.RestoreReasonDeletingPVC,
			"restoring the workspace PVC from "+target.snapshot+" ("+string(target.kind)+"): the old PVC is being deleted; waiting for it to be fully gone before creating the new one")
		persist()
		return true, true, true, nil
	}
	if !apierrors.IsNotFound(pvcErr) {
		// A transient read failure: no decision, requeue.
		return false, true, true, nil
	}
	// The PVC is fully gone (NotFound). Create it from the snapshot.
	//
	// F57b: the fork-retention label is written ONCE and stays while the create
	// keeps failing — the fork still needs the source snapshot alive, and
	// re-marking and un-marking it on every pass wrote the source snapshot
	// twice per reconcile for the life of the failure (and re-emitted the
	// Warning). The label is removed when the restore completes
	// (b2ApplyRestoreStep's completed-fork branch) and when the fork gives up
	// (a deleted Loop, b2ApplyRestoreStep's deletion guard) — not here.
	r.markForkRetentionBeforeCreate(ctx, loop, target)
	if err := r.createWorkspacePVCFromSnapshot(ctx, loop, target.snapshot); err != nil {
		if errors.Is(err, errWorkspacePVCTerminating) {
			r.setRestoreConditionWithEvent(loop, coxv1alpha1.RestoreReasonDeletingPVC,
				"restoring the workspace PVC from "+target.snapshot+" ("+string(target.kind)+"): the old PVC is still Terminating; waiting for it to be fully gone before creating the new one")
			persist()
			return true, true, true, nil
		}
		if errors.Is(err, errWorkspacePVCUnconfirmed) {
			// F57a: the AlreadyExists create could not be confirmed, so this pass
			// has no restore decision at all (I49): requeue and read again.
			return false, true, true, nil
		}
		// F57b: the Warning marks the TRANSITION into Rejected, not every pass
		// of a create that keeps failing (the condition is the steady state).
		r.setRestoreConditionWithEvent(loop, coxv1alpha1.RestoreReasonRejected,
			"restoring the workspace PVC from "+target.snapshot+" ("+string(target.kind)+" iter-"+strconv.Itoa(target.iteration)+") failed: "+err.Error())
		persist()
		return true, true, true, nil
	}
	setRestoreCondition(loop, true, coxv1alpha1.RestoreReasonRestored,
		restoredMessage(loop, target))
	// F77 (pin half): the restore replaced the workspace, so the verify pin and
	// its tamper record describe work this PVC no longer holds.
	pinCleared := clearVerifyPinAtRestore(loop)
	// F48g: a completed restore is an episode boundary — the workspace the
	// pre-restore run failed against no longer exists, so its sandbox-failure
	// count must not consume the new run's budget and fail the new pod on its
	// first transient mount failure. This is the A2 LOST-PVC / fork completion;
	// b2ApplyRestoreStep's rollback branch (spec.restoreFrom) has its own clear,
	// because the run key cannot see either of them.
	clearSandboxInfraEpisode(loop)
	persist()
	r.emitRestoreEvent(loop, true, coxv1alpha1.RestoreReasonRestored,
		restoredEventMessage(target.snapshot, "", pinCleared))
	return true, false, false, nil
}

// clearVerifyPinAtRestore drops the verify pin (status.currentVerify and
// status.verify.verifiedCommit) and the tamper record written for it
// (status.verify.tamperExitCode / tamperJobUID — R34 I119(c)) when a restore
// completes (F77's pin half). The pin names a commit that the restored
// workspace no longer contains: the rollback replaced the PVC from a snapshot,
// so the evidence attached to the old pin describes work the restore threw
// away. Two consequences, both intended:
//
//   - no deliver Job is created for the old pin. The deliver step
//     (ensureDeliverJob) gates on deliveryRequested, which needs the pin, and
//     the restore step runs BEFORE it in the same pass — so a delivery QUEUED
//     before the rollback (the Loop was Succeeded with a pin and
//     spec.delivery.mode PullRequest) is dropped rather than pushed. Delivering
//     it would open a PR for the work the rollback just discarded. The
//     completion's Normal Event names the clear, so the drop is visible.
//   - the tamper record goes with the pin it was measured for: its exit code and
//     Job UID cannot describe the restored workspace, and a stale record would
//     be rendered into the next delivery body.
//
// A fork or lost-PVC restore stops there. A rollback then pins the commit the
// checkpoint recorded (resetAfterRollback, T-80), so the restored tree is
// verified again and a PR may be delivered for that commit.
//
// Returns whether anything was cleared (for the completion Event's text).
func clearVerifyPinAtRestore(loop *coxv1alpha1.Loop) bool {
	cleared := loop.Status.CurrentVerify != nil
	loop.Status.CurrentVerify = nil
	if loop.Status.Verify != nil {
		if loop.Status.Verify.VerifiedCommit != "" || loop.Status.Verify.TamperExitCode != nil ||
			loop.Status.Verify.TamperJobUID != "" || loop.Status.Verify.CheckOutputs != nil {
			cleared = true
		}
		// The tamper record is per-pin (F83d's clearTamperRecord also clears
		// verifiedCommit); a nil *VerifyStatus is a no-op.
		clearTamperRecord(loop.Status.Verify)
	}
	return cleared
}

// restoredEventMessage is the Restored completion Event's text: the snapshot,
// then what happened to the verify pin. A rollback re-sets it to the restored
// commit (repinned); a fork or lost-PVC restore only drops it, and the dropped
// delivery is announced, not silent (F77).
func restoredEventMessage(snapshot, repinned string, pinCleared bool) string {
	if repinned != "" {
		return "workspace PVC restored from " + snapshot +
			" (the verify pin was re-set to the restored iteration's commit " + repinned + ", which is verified again)"
	}
	if !pinCleared {
		return "workspace PVC restored from " + snapshot
	}
	return "workspace PVC restored from " + snapshot +
		" (the verify pin and its tamper record were cleared: the restored workspace does not hold that verified commit, so no delivery is made for it)"
}

// sourceMissingDecision renders the Restore condition's (reason, message)
// for a source the operator could not resolve. A missing snapshot and an
// absent VolumeSnapshot CRD have the same consequence (no restore), but a
// different cause, and the message must name the cause that was actually
// checked (F52 A1): on a cluster without the CRD the operator never looked
// for a snapshot, so "it was never taken, or it was GC'd" would be a claim
// it cannot make.
func sourceMissingDecision(kind b2Kind, snapshot string, crdMissing bool) (string, string) {
	if crdMissing {
		return coxv1alpha1.RestoreReasonCRDMissing,
			"checkpoint " + snapshot + " (" + string(kind) + ") cannot be read: the VolumeSnapshot CRD (snapshot.storage.k8s.io) is not installed, so this cluster holds no checkpoints; the restore is rejected"
	}
	return coxv1alpha1.RestoreReasonSourceMissing,
		"checkpoint " + snapshot + " (" + string(kind) + ") does not exist (it was never taken, or it was GC'd); the restore is rejected"
}

// refuseUntrustedForkSource (I123) refuses a fork whose source snapshot does not
// carry the source Loop's label (the F47 rule). spec.forkOf gives only a name,
// and anyone may have made a snapshot with that name. The caller asks before the
// snapshot's readiness counts and before anything is written to it. It sets the
// Restore condition, with one Event, and reports whether the fork is refused.
func (r *LoopReconciler) refuseUntrustedForkSource(loop *coxv1alpha1.Loop, target *b2RestoreTarget, snap *unstructured.Unstructured) bool {
	if target.kind != b2KindFork || snap == nil || snap.GetLabels()[loopLabelKey] == target.loopName {
		return false
	}
	r.setRestoreConditionWithEvent(loop, coxv1alpha1.RestoreReasonSourceUntrusted,
		"snapshot "+target.snapshot+" exists, but it does not carry the label "+loopLabelKey+"="+target.loopName+
			", so it is not a checkpoint that Coxswain took of Loop "+target.loopName+"; the fork is refused and the snapshot is not changed")
	return true
}

func (r *LoopReconciler) b2ApplyRestoreStep(ctx context.Context, loop *coxv1alpha1.Loop) (bool, bool, bool, error) {
	// A deleted Loop needs no workspace (the reviewer's P1, PR #154 follow-up):
	// the restore step runs for a Loop with a deletionTimestamp, and the
	// CleaningUp/finalizer path never completes (the restore step keeps
	// re-setting the Restore condition and re-emitting the event, and the
	// checkpoints finalizer is never cleared because the phase machine is
	// skipped while the restore hold is active). Skip the B2 restore decision
	// entirely when the Loop is being deleted.
	if loop.DeletionTimestamp != nil {
		// F57b: a fork that gave up — the Loop is going away with its restore
		// still pending — releases the fork-retention label on the source
		// snapshot here. The label now stays in place while a failing create is
		// retried, so the delete is the give-up path that removes it (a
		// completed fork's label is already gone, so this is a no-op for it).
		if loop.Spec.ForkOf != nil {
			r.removeForkRetentionLabel(ctx, loop)
		}
		return false, false, false, nil
	}
	// A fork whose restore is complete (the one-shot marker) has nothing
	// left to do here EXCEPT remove its fork-retention label from the source
	// snapshot (the source's GC is then free to delete it — the fork's PVC
	// is self-sufficient). The step's target is nil for a completed fork
	// (b2RestoreTarget returns nil once the marker is set and the PVC is
	// present), so the removal is driven from here, before the target
	// check (the label's absence is the source-side release; a failed
	// removal is a no-op — the snapshot's persistence is a known B2
	// limitation, documented in gcLoopCheckpoints).
	if loop.Spec.ForkOf != nil {
		if restoreCompletedForSpec(loop) && r.workspacePVCPresent(ctx, loop) {
			r.removeForkRetentionLabel(ctx, loop)
		}
	}
	target := r.b2RestoreTarget(ctx, loop)
	if target == nil {
		return false, false, false, nil // no restore applies this reconcile
	}
	// persist is the I90 write (the reviewer's guidance, R-B2): the
	// condition is already set on `loop` by the time it is called, so
	// persisting it HERE (at the point of decision) makes the decision
	// durable even when a later step in the same reconcile fails (e.g.
	// ensureSandbox). The Event is emitted immediately (the transient
	// signal fires at the point of decision, before any later failure can
	// hide it).
	persist := func() {
		if err := r.Status().Update(ctx, loop); err != nil {
			log.FromContext(ctx).Error(err, "the restore decision could not be persisted; it is retried on the next reconcile",
				"loop", loop.Name)
		}
	}
	snap, decision, readErr := r.resolveCheckpointSource(ctx, loop.Namespace, target.loopName, target.iteration)
	if r.refuseUntrustedForkSource(loop, target, snap) {
		persist()
		return true, false, true, nil // hold, like a missing source: no empty workspace
	}
	switch decision {
	case b2SourceReady:
		if loop.Spec.ForkOf != nil || target.kind == b2KindLostPVC {
			return r.b2ApplyLostPVCRestore(ctx, loop, target, persist)
		}
		// T-80: a rollback is verified again, so the commit to verify must be
		// known BEFORE anything is stopped or deleted. Fail closed without it.
		pin, refusal, unknown := r.rollbackPin(ctx, loop, target)
		if unknown {
			return false, true, true, nil // a failed read is no decision (I49)
		}
		if refusal != "" {
			setRestoreCondition(loop, false, coxv1alpha1.RestoreReasonNoVerifiedCommit, refusal)
			persist()
			r.emitRestoreEvent(loop, false, coxv1alpha1.RestoreReasonNoVerifiedCommit, refusal)
			return true, false, true, nil
		}
		// The ROLLBACK (an explicit restoreFrom on a running Loop): the PVC
		// is present and the sandbox may hold it mounted (pvc-protection).
		if !r.workspacePVCPresent(ctx, loop) {
			// A rollback whose PVC is already gone (a previous pass deleted it,
			// the delete has completed): skip to the create (the delete is done,
			// the PVC is recreated from the snapshot).
			if err := r.createWorkspacePVCFromSnapshot(ctx, loop, target.snapshot); err != nil {
				if errors.Is(err, errWorkspacePVCTerminating) {
					r.setRestoreConditionWithEvent(loop, coxv1alpha1.RestoreReasonDeletingPVC,
						"restoring the workspace PVC from "+target.snapshot+" ("+string(target.kind)+"): the old PVC is still Terminating; waiting for it to be fully gone before creating the new one")
					persist()
					return true, true, true, nil
				}
				if errors.Is(err, errWorkspacePVCUnconfirmed) {
					// F57a: no restore decision on an unconfirmed create; requeue.
					return false, true, true, nil
				}
				// F57b: the Warning marks the TRANSITION into Rejected, not
				// every pass of a create that keeps failing (the condition is
				// the steady state). Same as the fork/lost-PVC branch.
				r.setRestoreConditionWithEvent(loop, coxv1alpha1.RestoreReasonRejected,
					"restoring the workspace PVC from "+target.snapshot+" ("+string(target.kind)+") failed: "+err.Error())
				persist()
				return true, true, true, nil
			}
			setRestoreCondition(loop, true, coxv1alpha1.RestoreReasonRestored,
				restoredMessage(loop, target))
			// F77 (pin half): the rollback replaced the workspace, so the pin
			// (and the tamper record written for it) belongs to discarded work.
			// Dropping it here also stops a delivery queued before the rollback:
			// the restore step runs before ensureDeliverAndSettle in this pass.
			pinCleared := clearVerifyPinAtRestore(loop)
			restartWallClock(loop, r.operatorNow())
			resetAfterRollback(loop, target.iteration, pin)
			// F48g: a completed restore ends the sandbox-failure episode (the
			// rollback's PVC is gone and is recreated from the snapshot), so the
			// count the pre-rollback run accumulated does not carry into the
			// restored run. Same boundary as b2ApplyLostPVCRestore's completion.
			clearSandboxInfraEpisode(loop)
			persist()
			r.emitRestoreEvent(loop, true, coxv1alpha1.RestoreReasonRestored,
				restoredEventMessage(target.snapshot, pin, pinCleared))
			return true, false, false, nil
		}
		// Step 0: the Loop-owned Jobs (stopWorkloadsForRestore) must be STOPPED
		// (the reviewer's P1, the R-B2 review at 6833e2e: the restore logic
		// only waits for the SANDBOX pod (not the verify/deliver Job pods).
		// The verify pods mount the PVC and keep it protected
		// (kubernetes.io/pvc-protection). The restore must also delete or
		// await every Loop-owned pod mounting the PVC (verify and deliver Job
		// pods), as a level-based step with a visible reason).
		// "Stopped" = no Loop-owned pod mounts the workspace PVC (the Job
		// controller deletes the Pods once the Jobs are gone; the PVC is held
		// by kubernetes.io/pvc-protection until no pod uses it, so the
		// sandbox stop (below) may advance only once no Loop-owned pod
		// mounts the PVC). A still-present pod reports StoppingWorkloads (the
		// in-progress state — no PVC change yet, I49).
		workloadsStopped, err := r.stopWorkloadsForRestore(ctx, loop)
		if err != nil {
			log.FromContext(ctx).Error(err, "the restore could not stop the Loop-owned workloads; no decision on a transient read failure",
				"loop", loop.Name)
			return false, true, true, nil
		}
		if !workloadsStopped {
			setRestoreCondition(loop, false, coxv1alpha1.RestoreReasonStoppingWorkloads,
				"restoring the workspace PVC from "+target.snapshot+" ("+string(target.kind)+"): the Loop-owned workloads are being stopped (step 0 of 4; the sandbox is stopped once no Loop-owned pod mounts the PVC)")
			persist()
			r.emitRestoreEvent(loop, false, coxv1alpha1.RestoreReasonStoppingWorkloads,
				"restoring the workspace PVC from "+target.snapshot+": the Loop-owned workloads are being stopped (step 0 of 4)")
			return true, true, true, nil
		}
		// Step 1: the sandbox must be STOPPED (the A2 kill path's stop).
		// "Stopped" = the sandbox POD is gone (the reviewer's design point
		// (a), R-B2): spec.operatingMode == Suspended is a REQUEST and the
		// pod may still exist while it drains; kubernetes.io/pvc-protection
		// holds the PVC until no pod uses it, so the delete step (below) may
		// advance only once the pod is gone. A still-present pod reissues the
		// suspend (idempotent) and reports StoppingSandbox (the in-progress
		// state — no PVC change yet, I49).
		podGone, err := r.sandboxPodGone(ctx, loop)
		if err != nil {
			log.FromContext(ctx).Error(err, "the restore could not read the sandbox pod; no decision on a transient read failure",
				"loop", loop.Name)
			return false, true, true, nil
		}
		if !podGone {
			if err := r.stopSandboxForRestore(ctx, loop); err != nil {
				setRestoreCondition(loop, false, coxv1alpha1.RestoreReasonRejected,
					"stopping the sandbox before the rollback restore of "+target.snapshot+" failed: "+err.Error())
				persist()
				r.emitRestoreEvent(loop, false, coxv1alpha1.RestoreReasonRejected,
					"sandbox stop for the rollback restore failed; retrying")
				return true, true, true, nil
			}
			setRestoreCondition(loop, false, coxv1alpha1.RestoreReasonStoppingSandbox,
				"restoring the workspace PVC from "+target.snapshot+" ("+string(target.kind)+"): the sandbox is being stopped (step 1 of 4; the PVC is deleted once the sandbox pod is gone)")
			persist()
			r.emitRestoreEvent(loop, false, coxv1alpha1.RestoreReasonStoppingSandbox,
				"restoring the workspace PVC from "+target.snapshot+": the sandbox is being stopped (step 1 of 4)")
			return true, true, true, nil
		}
		// The sandbox is stopped. The PVC is present (checked above):
		// DELETE it (the A2 kill path's delete). The delete is async
		// (pvc-protection releases it once the pod is gone; the apiserver
		// sets the deletionTimestamp immediately).
		if err := r.deleteWorkspacePVC(ctx, loop); err != nil {
			setRestoreCondition(loop, false, coxv1alpha1.RestoreReasonRejected,
				"deleting the workspace PVC for the rollback restore from "+target.snapshot+" failed: "+err.Error())
			persist()
			r.emitRestoreEvent(loop, false, coxv1alpha1.RestoreReasonRejected,
				"workspace PVC delete for the rollback restore failed; retrying")
			return true, true, true, nil
		}
		setRestoreCondition(loop, false, coxv1alpha1.RestoreReasonDeletingPVC,
			"restoring the workspace PVC from "+target.snapshot+" ("+string(target.kind)+"): the PVC is deleted (step 2 of 4; the PVC is recreated from the snapshot once the delete completes)")
		persist()
		r.emitRestoreEvent(loop, false, coxv1alpha1.RestoreReasonDeletingPVC,
			"restoring the workspace PVC from "+target.snapshot+": the PVC is deleted (step 2 of 3)")
		return true, true, true, nil
	case b2SourceNotReady:
		// DEFER: the snapshot exists but is not ReadyToUse (the in-progress
		// state — no restore decision, I49). The condition names it; the
		// requeue retries (the 5s RequeueAfter in the caller's final return).
		_ = snap
		setRestoreCondition(loop, false, coxv1alpha1.RestoreReasonSourceNotReady,
			"checkpoint "+target.snapshot+" ("+string(target.kind)+") exists but is not ReadyToUse yet; the restore is deferred")
		persist()
		r.emitRestoreEvent(loop, false, coxv1alpha1.RestoreReasonSourceNotReady,
			"checkpoint "+target.snapshot+" not ReadyToUse yet; restore deferred")
		return true, true, true, nil
	case b2SourceMissing, b2SourceCRDMissing:
		// The CRD-absent decision has the same consequences as a missing
		// snapshot, but it must not carry the missing-snapshot REASON: on a
		// cluster without the CRD the operator never looked for a snapshot,
		// so "it was never taken, or it was GC'd" names a cause it did not
		// check (F52 A1).
		crdMissing := decision == b2SourceCRDMissing
		switch target.kind {
		case b2KindRollback, b2KindFork:
			// TERMINAL: the explicit target cannot be resolved. The
			// condition names it; NO requeue (the object will not come back —
			// the source Loop's GC deleted it, it was never taken, or the
			// cluster cannot hold checkpoints at all).
			reason, missingMsg := sourceMissingDecision(target.kind, target.snapshot, crdMissing)
			setRestoreCondition(loop, false, reason, missingMsg)
			persist()
			r.emitRestoreEvent(loop, false, reason, missingMsg)
			// The hold covers the REJECTED state (the reviewer's diagnosis 2,
			// R-B2): a rejected fork is not seeded with an empty PVC by the
			// bootstrap (phaseBootstrap -> ensureLoopArtifacts would create it
			// in the same pass, masking the reject as "a fresh empty
			// workspace"). The hold stays while the target applies: on the
			// next pass b2RestoreTarget is nil only when the Restore marker
			// says True/Restored (it says False/RestoreSourceMissing here), so
			// the hold is permanent and the user's choice is visible (the
			// condition + the Event) — seed it by deleting + recreating the
			// fork's Loop, or wait for the source's snapshot to reappear.
			return true, false, true, nil
		default: // b2KindLostPVC
			// D84a (F74, decision (c)): the PVC is lost and no usable checkpoint
			// exists. The A2 fallback used to recreate the PVC EMPTY and let the
			// Loop carry on (the content is lost, status.baseCommit stays set, so
			// init-workspace never re-clones and the agent runs in an empty
			// workspace); the owner's decision is to FAIL the Loop terminally
			// instead. The Restore condition keeps NoUsableCheckpoint as the
			// CAUSE record; the terminal fail is modelled on
			// failLoopUnschedulable (the F93a pattern): a Failed condition with
			// a reason and a message naming the fix, the phase flipped to
			// Failed, and one Warning Event.
			//
			// NO empty PVC is created (the F36 fork-reject precedent): the
			// fallback arm returns with a HOLD (the 4th return value), which
			// skips the bootstrap — ensureWorkspacePVC in ensureLoopArtifacts
			// would otherwise seed the failed Loop with an empty workspace in
			// the same pass (the hold is permanent: the PVC stays gone and
			// resolveCheckpointSource stays Missing, so the arm re-enters
			// every pass, the isTerminalPhase guard is a no-op, and no
			// condition is re-set because it is already correct).
			lostMsg := "the workspace PVC was lost and checkpoint " + target.snapshot + " does not exist; no usable checkpoint — the checkpoint's content is lost, I90"
			if target.untrusted {
				lostMsg = "the workspace PVC was lost and none of the status.checkpoints entries is a checkpoint of this Loop (wrong name, iteration or owner); no usable checkpoint, I90"
			} else if crdMissing {
				lostMsg = "the workspace PVC was lost and checkpoint " + target.snapshot + " cannot be read: the VolumeSnapshot CRD (snapshot.storage.k8s.io) is not installed, so the cluster holds no checkpoints; no usable checkpoint — the checkpoint's content is lost, I90"
			}
			setRestoreCondition(loop, false, coxv1alpha1.RestoreReasonNoUsableCheckpoint, lostMsg)
			// failLoopLostWorkspace is idempotent (the isTerminalPhase guard:
			// a Failed condition with the same reason and message is not
			// re-set, no second Event) — safe to call on every pass of the
			// re-entering arm.
			r.failLoopLostWorkspace(loop, lostMsg)
			// clearSandboxInfraEpisode is DROPPED: the Loop is terminal, so no
			// episode can follow — the workspace is never rebuilt and no new
			// sandbox run starts (the F48h boundary had to exist because the
			// fallback carried ON into a rebuilt workspace; a failed Loop has
			// no next run to protect).
			persist()
			r.emitRestoreEvent(loop, false, coxv1alpha1.RestoreReasonNoUsableCheckpoint,
				"workspace PVC lost, no usable checkpoint; the Loop is failed (no empty-workspace run)")
			return true, false, true, nil
		}
	case b2SourceError:
		// A transient read failure: no decision, requeue.
		log.FromContext(ctx).Error(readErr, "restore: reading the checkpoint snapshot failed; requeueing (no decision on a transient read failure)",
			"snapshot", target.snapshot, "loop", loop.Name, "kind", string(target.kind))
		return false, true, true, nil
	}
	return false, false, false, nil
}

// forkRetainedSnapshotLabelKey is the label key the fork's operator writes
// onto the source Loop's checkpoint snapshot (the value is the fork's Loop
// name). See the interaction documentation at the top of this file (the
// step's comment block above b2ApplyRestoreStep covers the decided
// interaction with the source's retention and finalizer).
const forkRetainedSnapshotLabelKey = "coxswain.wattu.com/fork-of"

// forkSnapshotLabelKey is the label key on the source snapshot (the same as
// forkRetainedSnapshotLabelKey; a separate name for the reader's clarity —
// the label KEY is shared, the VALUE is the fork's name).
const forkSnapshotLabelKey = forkRetainedSnapshotLabelKey

// markForkRetentionLabel sets the fork-retention label on the source's
// checkpoint snapshot, just before the fork's PVC is created from it. While the
// label is present, both cleanups of the source Loop skip the snapshot:
//
//   - the retention cleanup (applyCheckpointRetention) keeps the snapshot and its
//     status entry. It also keeps them when the label is set after its check,
//     because its delete names the resourceVersion that it read (T-148);
//   - the finalizer cleanup (gcLoopCheckpoints) skips a snapshot that has the
//     label when it lists the snapshots. A label that is set after that list does
//     not stop the delete.
//
// Best-effort: a failed label write does NOT stop the fork, and the create is
// still attempted. A label that is never removed is a known B2 limitation (both
// cleanups skip the snapshot for good), documented in gcLoopCheckpoints.
//
// Accepted limit (I123): a snapshot has one fork-of label, so two forks that
// start from it at the same time overwrite each other's label. The window is
// usually short, but it lasts as long as a fork's PVC create keeps failing. That
// is acceptable, because each retry of the create sets the label again.
func (r *LoopReconciler) markForkRetentionLabel(ctx context.Context, fork *coxv1alpha1.Loop, snapshotName string) {
	if !r.snapshotCRDPresentCall(ctx) {
		return // no CRD: the snapshot is not present
	}
	snap := &unstructured.Unstructured{Object: map[string]any{unstructuredAPI: snapshotGV, unstructuredKind: volumeSnapshotKind}}
	snap.SetGroupVersionKind(volumeSnapshotGVK)
	key := types.NamespacedName{Namespace: fork.Namespace, Name: snapshotName}
	if err := r.Get(ctx, key, snap); err != nil {
		log.FromContext(ctx).V(1).Info("fork: the source snapshot is absent; the fork-retention label could not be set (best-effort)",
			"snapshot", snapshotName, "fork", fork.Name)
		return
	}
	labels := snap.GetLabels()
	if labels != nil && labels[forkSnapshotLabelKey] == fork.Name {
		// F57b: the label is already where it needs to be (a previous pass
		// wrote it and its create failed). No write: a create that keeps
		// failing must not patch the SOURCE snapshot on every pass.
		return
	}
	orig := snap.DeepCopy()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[forkSnapshotLabelKey] = fork.Name
	snap.SetLabels(labels)
	// F36 (P1-2): PATCH, not Update: the operator's role grants only `patch`
	// on volumesnapshots, so Update was Forbidden on every real cluster. A
	// failure is surfaced as a Warning Event (it was swallowed at V(1)).
	if err := r.Patch(ctx, snap, client.MergeFrom(orig)); err != nil {
		r.warnForkRetention(fork, "ForkRetentionLabelFailed",
			"setting the fork-retention label on snapshot "+snapshotName+" failed ("+err.Error()+"); the source's GC may delete it while the fork restores")
	}
}

// warnForkRetention emits a Warning Event for a failed fork-retention label
// write (F36: never a silent V(1) log).
func (r *LoopReconciler) warnForkRetention(fork *coxv1alpha1.Loop, reason, msg string) {
	if r.Recorder != nil {
		r.Recorder.Event(fork, corev1.EventTypeWarning, reason, msg)
	}
}

// markForkRetentionBeforeCreate writes the fork-retention label BEFORE the
// fork's PVC is created (F36 P3-3: labelling after the create closed nothing:
// a source GC between the snapshot read and the create left the fork's PVC
// Pending on a deleted dataSource). Forks only; a no-op for a rollback or a
// lost-PVC restore. F57b: the label STAYS while the create keeps failing (it
// is written once, not once per pass) and is removed by the completion path or
// by the deleted-Loop guard — not by the caller on every failure.
func (r *LoopReconciler) markForkRetentionBeforeCreate(ctx context.Context, loop *coxv1alpha1.Loop, target *b2RestoreTarget) {
	if target.kind != b2KindFork {
		return
	}
	r.markForkRetentionLabel(ctx, loop, target.snapshot)
}

// removeForkRetentionLabel removes the fork-retention label from the source
// Loop's checkpoint snapshot (the fork's restore is complete — the fork's
// PVC owns its content — so the source's GC is free to delete the snapshot).
// It is also the give-up path (F57b): a fork Loop that is being deleted with a
// restore still pending (the label written before a failing create is left in
// place while the create retries) releases the label here.
// The source snapshot's name is derived from the fork's spec.forkOf (the
// checkpoint naming is deterministic: checkpoint-<source>-iter-<N>).
// Best-effort: a failure is logged and the label persists (a known B2
// limitation — the source's GC skips a labelled snapshot, so a failed
// removal orphans the snapshot; the data is in the fork's PVC, which the
// fork's own GC deletes).
func (r *LoopReconciler) removeForkRetentionLabel(ctx context.Context, fork *coxv1alpha1.Loop) {
	if !r.snapshotCRDPresentCall(ctx) {
		return
	}
	src := fork.Spec.ForkOf
	snapName := checkpointName(&coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: src.Loop}}, src.Iteration)
	snap := &unstructured.Unstructured{Object: map[string]any{unstructuredAPI: snapshotGV, unstructuredKind: volumeSnapshotKind}}
	snap.SetGroupVersionKind(volumeSnapshotGVK)
	key := types.NamespacedName{Namespace: fork.Namespace, Name: snapName}
	if err := r.Get(ctx, key, snap); err != nil {
		return // the snapshot is absent (already GC'd — a no-op)
	}
	labels := snap.GetLabels()
	if labels == nil {
		return // no labels: the label was never set (a no-op)
	}
	if labels[forkSnapshotLabelKey] != fork.Name {
		return // the label is absent (never set, or already removed), or it
		// belongs to another fork that still needs the snapshot (I123)
	}
	orig := snap.DeepCopy()
	delete(labels, forkSnapshotLabelKey)
	snap.SetLabels(labels)
	if err := r.Patch(ctx, snap, client.MergeFrom(orig)); err != nil {
		r.warnForkRetention(fork, "ForkRetentionLabelRemoveFailed",
			"removing the fork-retention label from snapshot "+snapName+" failed ("+err.Error()+"); the label persists and the source's GC skips the snapshot (a known B2 limitation)")
	}
}

// rollbackPin reads the commit a rollback must verify again from the
// checkpoint's status entry (T-80). The entry is trusted only as far as
// checkpointEntryTrusted goes, and the commit must be a bare 40-hex SHA because
// it is interpolated into the verify Job's scripts. refusal is the reason to
// reject the rollback; unknown means a read failed and nothing is decided.
func (r *LoopReconciler) rollbackPin(ctx context.Context, loop *coxv1alpha1.Loop, target *b2RestoreTarget) (commit, refusal string, unknown bool) {
	refuse := func(why string) (string, string, bool) {
		return "", "rollback to " + target.snapshot + " rejected: " + why +
			", so the restored tree could not be verified again; nothing was stopped or deleted", false
	}
	for _, cp := range slices.Backward(loop.Status.Checkpoints) {
		if cp.Name != target.snapshot || cp.Iteration != target.iteration {
			continue
		}
		trust, _ := r.checkpointEntryTrusted(ctx, loop, cp)
		switch trust {
		case checkpointTrusted:
		case checkpointForeign:
			return refuse("the status.checkpoints entry is not a checkpoint of this Loop")
		default:
			return "", "", true
		}
		if cp.VerifiedCommit == "" {
			return refuse("the checkpoint records no verified commit (it was taken before the operator recorded one)")
		}
		if !isCommitSHA(cp.VerifiedCommit) || strings.TrimSpace(cp.VerifiedCommit) != cp.VerifiedCommit {
			return refuse("the checkpoint's recorded verifiedCommit is not a 40-hex commit SHA")
		}
		return cp.VerifiedCommit, "", false
	}
	return refuse("status.checkpoints has no entry for it")
}

// resetAfterRollback is D84(a)/D106 (F77, owner 2026-11-05): a completed
// rollback to checkpoint iter-N re-verifies the restored tree at iteration N.
// The phase and iteration used to survive the rollback, so a terminal Loop
// restored its tree and nothing ran, and a Loop at maxIterations failed at
// once. The terminal Failed/Succeeded conditions describe discarded work.
//
// T-80: it also pins the restored commit, without which no verify Job is
// created, and resets the per-pin infra counters (I65 P1-B). The delivery
// records of the discarded work go too: a surviving Verifying=True/Delivering
// would open delivery before the re-verify, and a Delivered condition for
// another commit would end the next delivery hold at once.
func resetAfterRollback(loop *coxv1alpha1.Loop, iteration int, verifiedCommit string) {
	loop.Status.CurrentVerify = &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: verifiedCommit}
	if loop.Status.Verify != nil {
		loop.Status.Verify.InfraAttempts = 0
		loop.Status.Verify.InfraJobUID = ""
		// T-119: the failed check describes the discarded work.
		loop.Status.Verify.LastCheckFailure = ""
	}
	loop.Status.Iteration = iteration
	loop.Status.Phase = coxv1alpha1.LoopPhaseVerifying
	loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseVerifying
	clearCondition(loop, string(coxv1alpha1.LoopPhaseFailed))
	clearCondition(loop, string(coxv1alpha1.LoopPhaseSucceeded))
	clearCondition(loop, string(coxv1alpha1.LoopPhaseVerifying))
	// T-79: these outcomes also describe discarded work, and each stops its
	// Job from being created again. A recorded DeliveryFailed goes even when
	// the delivery record names the restored commit.
	clearCondition(loop, memoryWriterConditionType)
	clearCondition(loop, coxv1alpha1.HandoffRecordedCondition)
	loop.Status.Handoff = nil
	if deliveryFailed(loop) || loop.Status.Delivery == nil || loop.Status.Delivery.Commit != verifiedCommit {
		clearCondition(loop, coxv1alpha1.DeliveredCondition)
	}
}
