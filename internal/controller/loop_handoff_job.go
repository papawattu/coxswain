package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/pkg/handoff"
)

// The handoff-read Job (docs/PLAN-VOYAGES.md M2). Once a Loop has finished, or
// has passed verify and waits for its delivery, this Job reads the
// .coxswain/handoff.json the runner left on the workspace, screens it
// (pkg/handoff) and reports it in its termination message; the operator records
// it on status.handoff and the HandoffRecorded condition.
//
// The content is the agent's claim (ADR-0004): it is shown, also in the PR
// description, and never decides anything. The Job is separate from the memory
// writer because that one runs only for some outcomes and needs the shared
// memory volume.

const (
	// handoffForLabel selects the Job's pod: for its NetworkPolicy and for the
	// read-back.
	handoffForLabel = "coxswain.io/handoff-for"

	// componentLabel names what an operator Job is for.
	componentLabel = "coxswain.io/component"

	handoffContainer  = "handoff-read"
	handoffReportPath = "/tmp/handoff-report.json"

	// handoffJobDeadlineSeconds fails a Job whose pod never finishes, so the
	// outcome is always recorded.
	handoffJobDeadlineSeconds = int64(300)

	// handoffDeliveryWait is the longest a delivery waits for the handoff: the
	// Job's deadline plus a minute to record the outcome.
	handoffDeliveryWait = time.Duration(handoffJobDeadlineSeconds)*time.Second + time.Minute

	deliverHandoffHoldMessage = "deliver Job held: reading the agent's handoff for the PR description (at most 6 minutes)"
)

// HandoffRecorded reasons.
const (
	handoffRecordedReason    = "Recorded"
	handoffMissingReason     = "Missing"
	handoffUnavailableReason = "Unavailable"
	handoffReadingReason     = "Reading"
)

// Event reasons (an Event has no condition type beside it, so they say more).
const (
	eventHandoffMissing     = "HandoffMissing"
	eventHandoffUnavailable = "HandoffUnavailable"
)

func handoffJobName(loop *coxv1alpha1.Loop) string {
	return derivedName(loop.Name, fmt.Sprintf("-handoff-%d", max(1, loop.Status.Iteration)))
}

// verifyLoopLabel is what a restore finds and deletes the Job by.
func handoffJobLabels(loopName string) map[string]string {
	return map[string]string{
		labelPartOf:     partOfCoxswain,
		verifyLoopLabel: loopName,
		handoffForLabel: loopName,
		componentLabel:  "handoff",
		managedByLabel:  managedByCoxswain,
	}
}

func handoffCondition(loop *coxv1alpha1.Loop) *metav1.Condition {
	return meta.FindStatusCondition(loop.Status.Conditions, coxv1alpha1.HandoffRecordedCondition)
}

// handoffReading reports whether the handoff is still being read.
func handoffReading(loop *coxv1alpha1.Loop) bool {
	c := handoffCondition(loop)
	return c != nil && c.Reason == handoffReadingReason
}

// handoffHoldsDelivery reports whether the deliver Job waits for the handoff.
// The wait is bounded, so a handoff that is never read cannot stop a delivery.
func handoffHoldsDelivery(loop *coxv1alpha1.Loop, now time.Time) bool {
	return handoffReading(loop) && now.Sub(handoffCondition(loop).LastTransitionTime.Time) < handoffDeliveryWait
}

// reconcileHandoff records the handoff of a Loop that has finished or is held
// for its delivery, once. A transient error is logged and retried; it is never
// returned, so it cannot stop the rest of the reconcile.
func (r *LoopReconciler) reconcileHandoff(ctx context.Context, loop *coxv1alpha1.Loop, requeue *bool) {
	if (!isTerminalPhase(loop.Status.Phase) && !loopHoldingForDelivery(loop)) || r.b2RestoreHoldSuspended(loop) {
		return
	}
	if handoffCondition(loop) == nil {
		// A Loop that finished under an older operator has its memory outcome
		// and no handoff condition: leave it as it is.
		if memoryOutcomeRecorded(loop) {
			return
		}
		if loop.Status.Progress == nil || !loop.Status.Progress.HandoffAvailable {
			r.recordNoHandoff(loop, handoffMissingReason, "the runner reported no handoff file")
			return
		}
		setCondition(loop, coxv1alpha1.HandoffRecordedCondition, metav1.ConditionUnknown,
			handoffReadingReason, "the handoff-read Job is reading the agent's handoff")
	}
	if !handoffReading(loop) {
		return
	}
	done, err := r.readHandoff(ctx, loop)
	if err != nil {
		if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
			// The API server refuses the object itself: a retry cannot succeed.
			r.recordNoHandoff(loop, handoffUnavailableReason, "the handoff-read Job was refused: "+err.Error())
			return
		}
		logf.FromContext(ctx).Error(err, "Could not read the Loop's handoff; retrying", "loop", loop.Name)
	}
	*requeue = *requeue || !done
}

// readHandoff ensures the Job and records its result. It reports false, with
// nothing decided, until the Job has finished.
func (r *LoopReconciler) readHandoff(ctx context.Context, loop *coxv1alpha1.Loop) (bool, error) {
	job := &batchv1.Job{}
	name := handoffJobName(loop)
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: loop.Namespace}, job)
	if apierrors.IsNotFound(err) {
		return r.createHandoffJob(ctx, loop)
	}
	if err != nil {
		return false, fmt.Errorf("get handoff-read job %s: %w", name, err)
	}
	if c := jobTerminalCondition(job, batchv1.JobFailed); c != nil {
		r.recordNoHandoff(loop, handoffUnavailableReason, fmt.Sprintf("the handoff-read Job failed (%s)", c.Reason))
		return true, nil
	}
	if jobTerminalCondition(job, batchv1.JobComplete) == nil {
		return false, nil
	}
	line, found, err := r.handoffReport(ctx, loop, job)
	if err != nil {
		return false, err
	}
	if !found {
		r.recordNoHandoff(loop, handoffUnavailableReason, "the handoff-read Job completed but its pod is gone")
		return true, nil
	}
	report, err := handoff.ParseReport(line)
	switch {
	case err != nil:
		r.recordNoHandoff(loop, handoffUnavailableReason, err.Error())
	case report.Status == handoff.StatusMissing:
		r.recordNoHandoff(loop, handoffMissingReason, "the runner reported a handoff file, but it is not on the workspace")
	case report.Status == handoff.StatusUnreadable:
		r.recordNoHandoff(loop, handoffUnavailableReason, report.Reason)
	default:
		recordHandoff(loop, report.Claims)
	}
	return true, nil
}

// recordHandoff stores the claims.
func recordHandoff(loop *coxv1alpha1.Loop, c *handoff.Claims) {
	st := &coxv1alpha1.HandoffStatus{
		NotDone: c.NotDone, Issues: c.Issues,
		CommandsRun: c.CommandsRun, Withheld: c.Withheld, Truncated: c.Truncated,
	}
	for _, cmd := range c.Commands {
		st.Commands = append(st.Commands, coxv1alpha1.HandoffCommand{Command: cmd.Command, ExitCode: cmd.ExitCode})
	}
	loop.Status.Handoff = st
	msg := fmt.Sprintf("the agent claims %d part(s) not done and %d issue(s); not verified", len(c.NotDone), len(c.Issues))
	if c.Withheld > 0 {
		msg += fmt.Sprintf("; %d entry(s) withheld by the secret screen", c.Withheld)
	}
	setCondition(loop, coxv1alpha1.HandoffRecordedCondition, metav1.ConditionTrue, handoffRecordedReason, msg)
}

// recordNoHandoff records why there are no claims. A missing handoff is normal
// for an older or a third-party runner, so only a failed read is a Warning.
func (r *LoopReconciler) recordNoHandoff(loop *coxv1alpha1.Loop, reason, why string) {
	loop.Status.Handoff = nil
	msg := "no handoff claims: " + why
	setCondition(loop, coxv1alpha1.HandoffRecordedCondition, metav1.ConditionFalse, reason, msg)
	if r.Recorder == nil {
		return
	}
	if reason == handoffMissingReason {
		r.Recorder.Event(loop, corev1.EventTypeNormal, eventHandoffMissing, msg)
		return
	}
	r.Recorder.Event(loop, corev1.EventTypeWarning, eventHandoffUnavailable, msg)
}

// createHandoffJob creates the NetworkPolicy and then the Job, so the pod never
// runs without its fence. It reports true only when it recorded an outcome.
func (r *LoopReconciler) createHandoffJob(ctx context.Context, loop *coxv1alpha1.Loop) (bool, error) {
	// Without the volume the pod would wait for the whole deadline.
	pvc := &corev1.PersistentVolumeClaim{}
	err := r.Get(ctx, types.NamespacedName{Name: workspacePVCName(loop.Name), Namespace: loop.Namespace}, pvc)
	if apierrors.IsNotFound(err) {
		r.recordNoHandoff(loop, handoffUnavailableReason, "the workspace volume does not exist")
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("get the workspace PVC for the handoff: %w", err)
	}
	if err := r.ensureHandoffNetworkPolicy(ctx, loop); err != nil {
		return false, err
	}
	job := r.buildHandoffJob(loop)
	if err := ctrl.SetControllerReference(loop, job, r.Scheme); err != nil {
		return false, fmt.Errorf("set owner on handoff-read job %s: %w", job.Name, err)
	}
	if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return false, fmt.Errorf("create handoff-read job %s: %w", job.Name, err)
	}
	return false, nil
}

// handoffNetworkPolicy denies the pod all traffic: it only reads a file.
func handoffNetworkPolicy(loop *coxv1alpha1.Loop) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      loop.Name + "-handoff-netpol",
			Namespace: loop.Namespace,
			Labels:    handoffJobLabels(loop.Name),
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{handoffForLabel: loop.Name}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		},
	}
}

func (r *LoopReconciler) ensureHandoffNetworkPolicy(ctx context.Context, loop *coxv1alpha1.Loop) error {
	desired := handoffNetworkPolicy(loop)
	if err := ctrl.SetControllerReference(loop, desired, r.Scheme); err != nil {
		return fmt.Errorf("set owner on handoff netpol %s: %w", desired.Name, err)
	}
	existing := &networkingv1.NetworkPolicy{}
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if apierrors.IsNotFound(err) {
		if err := r.Create(ctx, desired); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create handoff netpol %s: %w", desired.Name, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("get handoff netpol %s: %w", desired.Name, err)
	}
	if equality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
		return nil
	}
	existing.Spec = desired.Spec
	if err := r.Update(ctx, existing); err != nil {
		return fmt.Errorf("update drifted handoff netpol %s: %w", desired.Name, err)
	}
	return nil
}

// buildHandoffJob returns the Job: one hardened container of the operator's own
// image, with the workspace mounted read-only, no service-account token and no
// network.
func (r *LoopReconciler) buildHandoffJob(loop *coxv1alpha1.Loop) *batchv1.Job {
	deadline, backoff := handoffJobDeadlineSeconds, int32(0)
	labels := handoffJobLabels(loop.Name)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: handoffJobName(loop), Namespace: loop.Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			TTLSecondsAfterFinished: jobTTL(),
			BackoffLimit:            &backoff,
			ActiveDeadlineSeconds:   &deadline,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   &memoryWriterTrue,
						RunAsUser:      &memoryWriterNonRootUID,
						RunAsGroup:     &memoryWriterNonRootGID,
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: &memoryWriterFalse,
					Containers: []corev1.Container{{
						Name:            handoffContainer,
						Image:           r.memoryWriterImage(),
						Command:         []string{"/usr/local/bin/coxswain-handoff-read"},
						ImagePullPolicy: corev1.PullIfNotPresent,
						WorkingDir:      "/",
						SecurityContext: &corev1.SecurityContext{
							RunAsNonRoot:             &memoryWriterTrue,
							RunAsUser:                &memoryWriterNonRootUID,
							RunAsGroup:               &memoryWriterNonRootGID,
							ReadOnlyRootFilesystem:   &memoryWriterTrue,
							AllowPrivilegeEscalation: &memoryWriterFalse,
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
							SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
						},
						TerminationMessagePath:   handoffReportPath,
						TerminationMessagePolicy: corev1.TerminationMessageReadFile,
						Env: []corev1.EnvVar{
							{Name: "COX_WORKSPACE", Value: agentWorkspaceMount},
							{Name: "COX_HANDOFF_REPORT_PATH", Value: handoffReportPath},
						},
						Resources: verifyTrustedResources(),
						VolumeMounts: []corev1.VolumeMount{
							{Name: workspaceVolumeName, MountPath: agentWorkspaceMount, ReadOnly: true},
							{Name: termmsgVol, MountPath: agentTmpMount},
						},
					}},
					Volumes: []corev1.Volume{
						{Name: workspaceVolumeName, VolumeSource: corev1.VolumeSource{
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
								ClaimName: workspacePVCName(loop.Name), ReadOnly: true,
							},
						}},
						{Name: termmsgVol, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					},
				},
			},
		},
	}
	r.prependFenceWait(&job.Spec.Template.Spec, memoryWriterNonRootUID, memoryWriterNonRootGID)
	r.applyLoopPlacement(&job.Spec.Template.Spec)
	return job
}

// handoffReport returns the termination message of this Job's pod, and false
// when the pod is gone. Pods are not in the manager's cache, so it reads
// through the APIReader, and it matches by the Job's UID: a Job made again
// under the same name has other pods.
func (r *LoopReconciler) handoffReport(ctx context.Context, loop *coxv1alpha1.Loop, job *batchv1.Job) (string, bool, error) {
	var reader client.Reader = r.Client
	if r.apiReader != nil {
		reader = r.apiReader
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(loop.Namespace),
		client.MatchingLabels{handoffForLabel: loop.Name}); err != nil {
		return "", false, fmt.Errorf("list handoff-read pods: %w", err)
	}
	for i := range pods.Items {
		if !podOwnedByJobUID(&pods.Items[i], job.UID) {
			continue
		}
		for _, cs := range pods.Items[i].Status.ContainerStatuses {
			if cs.Name == handoffContainer && cs.State.Terminated != nil {
				return strings.TrimSpace(cs.State.Terminated.Message), true, nil
			}
		}
	}
	return "", false, nil
}
