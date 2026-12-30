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
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/policy"
)

// The enforcement proof (ADR-0017): the runner starts no harness before KubeArmor
// has refused something that the exec and files lists of the policy forbid. This
// file gives the pod what the runner needs for that, holds a Loop whose policy makes
// the proof impossible, and reads the result from the sandbox pod.

const (
	// noEnforcementProofExit is runner.ExitNoEnforcementProof: the runner had no
	// proof inside its limit. A spec compares the two.
	noEnforcementProofExit = 75

	// The flags of the runner, as the pod has them: name=value.
	proveEnforcementFlag        = "-prove-enforcement"
	proveEnforcementTimeoutFlag = "-prove-enforcement-timeout"

	// DefaultEnforcementProofTimeout is the default of --enforcement-proof-timeout, and
	// the limit of a runner without the second flag.
	DefaultEnforcementProofTimeout = 120 * time.Second
	// enforcementProofMargin is added to the limit, because the runner starts its
	// clock a little later than the kubelet records the start.
	enforcementProofMargin = 30 * time.Second

	enforcementNoRefusalReason        = "NoRefusal"
	enforcementProofPathAllowedReason = "ProofPathAllowed"
	enforcementProvenReason           = "Proven"
	enforcementPodGoneReason          = "PodGone"
	enforcementPolicyChangedReason    = "PolicyChanged"

	enforcementNotProvenEventReason = "EnforcementNotProven"
	heldSandboxReplacedEventReason  = "HeldSandboxReplaced"

	// The runner starts proofDir+"exec" and opens proofDir+"file" (runner/enforcement_proof.go).
	// The operator reserves the directory: no list may allow anything in it.
	proofDir        = "/coxswain-proof/"
	proofVolumeName = "enforcement-proof"

	// heldPodMinAge is how old an evicted pod must be before the operator replaces
	// it. So there is at most one replacement in that time.
	heldPodMinAge = time.Minute

	proofListExec  = "exec"
	proofListFiles = "files"

	// containerStatusUnknownReason is the kubelet's reason for the end of a container
	// that it cannot find when it ends the pod.
	containerStatusUnknownReason = "ContainerStatusUnknown"
)

// enforcementProofLists names the lists that KubeArmor enforces for the policy, as
// the flag of the runner has them. It is empty when KubeArmor refuses nothing.
func (r *LoopReconciler) enforcementProofLists(p policy.EffectivePolicy) []string {
	var lists []string
	if p.AuditOnly || r.AllowUnenforced {
		return lists
	}
	if len(p.Exec) > 0 {
		lists = append(lists, proofListExec)
	}
	if len(p.Files) > 0 {
		lists = append(lists, proofListFiles)
	}
	return lists
}

// podProofLists names the lists that the runner of the next pod must prove.
func (r *LoopReconciler) podProofLists(ctx context.Context, loop *coxv1alpha1.Loop) []string {
	effective, err := r.effectivePolicy(ctx, loop)
	if err != nil {
		// Without the policy, a pod must not start without a proof. If the lists are
		// others, the operator replaces the pod (surfaceEnforcementNotProven).
		logf.FromContext(ctx).Error(err, "Could not read the policy, so the pod must prove both lists", "loop", loop.Name)
		effective = policy.EffectivePolicy{Exec: []string{proofDir}, Files: []string{proofDir}}
	}
	return r.enforcementProofLists(effective)
}

// addEnforcementProof gives the agent container the flags of the proof and the two
// files that the runner tries, and returns the volumes of the pod. The caller has
// checked that the container runs the runner. When KubeArmor refuses nothing, the
// pod stays as it is.
//
// The files hold the pod name and are not a program: a start that KubeArmor allows
// does nothing. A subPath mount is an exact path without a symbolic link.
func (r *LoopReconciler) addEnforcementProof(ctx context.Context, loop *coxv1alpha1.Loop, agent *corev1.Container, volumes []corev1.Volume) []corev1.Volume {
	lists := r.podProofLists(ctx, loop)
	if len(lists) == 0 {
		return volumes
	}
	limit := r.EnforcementProofTimeout
	if limit <= 0 {
		limit = DefaultEnforcementProofTimeout
	}
	agent.Command = append(agent.Command,
		proveEnforcementFlag+"="+strings.Join(lists, ","),
		proveEnforcementTimeoutFlag+"="+limit.String())
	source := &corev1.DownwardAPIVolumeSource{}
	for _, f := range []struct {
		name string
		mode int32
	}{{"exec", 0o555}, {"file", 0o444}} {
		source.Items = append(source.Items, corev1.DownwardAPIVolumeFile{Path: f.name, Mode: &f.mode,
			// The API server sets this version. Without it, each pass would update the Sandbox.
			FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.name"}})
		agent.VolumeMounts = append(agent.VolumeMounts, corev1.VolumeMount{
			Name: proofVolumeName, MountPath: proofDir + f.name, SubPath: f.name, ReadOnly: true})
	}
	return append(volumes, corev1.Volume{Name: proofVolumeName, VolumeSource: corev1.VolumeSource{DownwardAPI: source}})
}

// allowedProofPath returns the entry of a list that allows the proof path, and the
// policy that has it, or "" when there is none or no proof is needed. KubeArmor never
// refuses such a path, so there can be no proof.
func (r *LoopReconciler) allowedProofPath(ctx context.Context, loop *coxv1alpha1.Loop) (policyName, entry string, err error) {
	if !runnerRuns(r, loop) {
		return "", "", nil
	}
	effective, err := r.effectivePolicy(ctx, loop)
	if err != nil || len(r.enforcementProofLists(effective)) == 0 {
		return "", "", err
	}
	refs, err := r.resolvePolicyRefs(ctx, loop)
	if err != nil {
		return "", "", err
	}
	for i := range refs.specs {
		for _, e := range slices.Concat(refs.specs[i].Exec, refs.specs[i].Files) {
			if strings.HasPrefix(e, proofDir) {
				return refs.kinds[i] + " " + loop.Spec.PolicyRefs[i], e, nil
			}
		}
	}
	return "", "", nil
}

// proofPathHold reports whether the sandbox must stay Suspended because a list allows
// the proof path. It keeps the condition SandboxEnforcementNotProven for reason
// ProofPathAllowed, with one Warning Event each time that becomes the reason. A failed
// read holds too. A stopped Loop has no agent to hold, so its condition stays.
func (r *LoopReconciler) proofPathHold(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	if r.loopSandboxStopped(loop) {
		return false
	}
	policyName, entry, err := r.allowedProofPath(ctx, loop)
	if err != nil {
		logf.FromContext(ctx).Error(err, "Could not read the policy, so the Sandbox stays suspended", "loop", loop.Name)
		return true
	}
	held := heldForProofPath(loop)
	if entry == "" {
		if held {
			setCondition(loop, coxv1alpha1.SandboxEnforcementNotProvenCondition, metav1.ConditionFalse, enforcementPolicyChangedReason,
				"no list of the policy allows a path in "+proofDir+" any more")
		}
		return false
	}
	msg := fmt.Sprintf("the agent is held: the %s allows %s. The runner needs a refusal in %s to prove that KubeArmor enforces the policy, "+
		"and KubeArmor never refuses an allowed path. Remove the entry; no policy needs it", policyName, entry, proofDir)
	if !held && r.Recorder != nil {
		r.Recorder.Event(loop, corev1.EventTypeWarning, enforcementNotProvenEventReason, msg)
	}
	setCondition(loop, coxv1alpha1.SandboxEnforcementNotProvenCondition, metav1.ConditionTrue, enforcementProofPathAllowedReason, msg)
	return true
}

func heldForProofPath(loop *coxv1alpha1.Loop) bool {
	cond := loopCondition(loop, coxv1alpha1.SandboxEnforcementNotProvenCondition)
	return cond != nil && cond.Status == metav1.ConditionTrue && cond.Reason == enforcementProofPathAllowedReason
}

// podProofFlags reads from the pod which lists its runner must prove, and the limit.
// The flags of the operator can have changed since the pod was created.
func podProofFlags(pod *corev1.Pod) (lists []string, limit time.Duration) {
	limit = DefaultEnforcementProofTimeout
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		if c.Name != agentContainerNameS4 {
			continue
		}
		for _, arg := range slices.Concat(c.Command, c.Args) {
			name, value, _ := strings.Cut(arg, "=")
			switch name {
			case proveEnforcementFlag:
				lists = strings.Split(value, ",")
			case proveEnforcementTimeoutFlag:
				if d, err := time.ParseDuration(value); err == nil {
					limit = d
				}
			}
		}
	}
	return lists, limit
}

// endedWithoutProof reports whether the runner ended because it had no proof. A
// valid claim wins over the exit code (ADR-0004), so callers look for a claim first.
func endedWithoutProof(term *corev1.ContainerStateTerminated) bool {
	return term != nil && term.ExitCode == noEnforcementProofExit
}

func hasPhaseClaim(term *corev1.ContainerStateTerminated) bool {
	if term == nil {
		return false
	}
	_, err := parsePhaseClaim(term.Message)
	return err == nil
}

// lastEnd is the last end of the container. While the kubelet waits to start it
// again, that end stands in LastTerminationState.
//
// If the pod is evicted in that time, the kubelet finds no container and writes a new
// end into State: exit code 137 with the reason ContainerStatusUnknown. The container
// did not report that end, so it does not hide that the runner had no proof.
func lastEnd(cs *corev1.ContainerStatus) *corev1.ContainerStateTerminated {
	end, before := cs.State.Terminated, cs.LastTerminationState.Terminated
	if end == nil || end.Reason == containerStatusUnknownReason && endedWithoutProof(before) {
		return before
	}
	return end
}

// applyEnforcementNotProven keeps the condition SandboxEnforcementNotProven for
// reason NoRefusal, with one Warning Event each time it becomes True, and replaces a
// held pod that the kubelet evicted. It returns whether the status changed.
//
// The hold itself is not here: agentTerminatedForClaim and sandboxFailure do not
// take the end of such a runner for a failure. A pod that is being deleted, or that
// belongs to an earlier Sandbox, says nothing about the next one.
func (r *LoopReconciler) applyEnforcementNotProven(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	reader := r.apiReader
	if reader == nil {
		if r.Client == nil {
			return false
		}
		reader = r
	}
	key := client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}
	sb, pod := &sandboxv1beta1.Sandbox{}, &corev1.Pod{}
	err := reader.Get(ctx, key, sb)
	if err == nil {
		err = reader.Get(ctx, key, pod)
	}
	if err != nil {
		// A failed read is no decision (I49).
		return client.IgnoreNotFound(err) == nil &&
			clearEnforcementNotProven(loop, enforcementPodGoneReason, "the sandbox pod that had no proof is gone")
	}
	if !metav1.IsControlledBy(pod, sb) || pod.DeletionTimestamp != nil {
		return false
	}
	changed := false
	if cond := loopCondition(loop, coxv1alpha1.SandboxEnforcementNotProvenCondition); cond != nil && pod.CreationTimestamp.After(cond.LastTransitionTime.Time) {
		changed = clearEnforcementNotProven(loop, enforcementPodGoneReason, "another pod took the place of the sandbox pod that had no proof")
	}
	cs := agentContainerStatus(pod)
	if cs == nil {
		return changed
	}
	lists, limit := podProofFlags(pod)
	end := lastEnd(cs)
	switch {
	case hasPhaseClaim(end):
		return clearEnforcementNotProven(loop, enforcementProvenReason, "the agent wrote a phase claim, so its runner had the proof") || changed
	case cs.State.Running != nil:
		if r.operatorNow().Sub(cs.State.Running.StartedAt.Time) <= limit+enforcementProofMargin {
			return changed
		}
		return clearEnforcementNotProven(loop, enforcementProvenReason,
			fmt.Sprintf("the agent container has run for longer than the limit of the proof (%s)", limit)) || changed
	case !endedWithoutProof(end), heldForProofPath(loop): // that hold stops the pod
		return changed
	}
	changed = r.surfaceEnforcementNotProven(ctx, loop, pod, end, lists, limit) || changed
	r.replaceEvictedHeldPod(ctx, loop, pod, sb)
	return changed
}

// surfaceEnforcementNotProven sets the condition for a runner that ended without a
// proof. If the policy no longer has the lists that the pod must prove, a later try in
// this pod can wait for a refusal that never comes. The agent-sandbox controller does
// not change a running pod, so the operator deletes the Sandbox, and the next pod has
// the correct flag. No harness ran, so no work is lost and no attempt is counted.
func (r *LoopReconciler) surfaceEnforcementNotProven(ctx context.Context, loop *coxv1alpha1.Loop, pod *corev1.Pod,
	end *corev1.ContainerStateTerminated, lists []string, limit time.Duration) bool {
	effective, err := r.effectivePolicy(ctx, loop)
	if err != nil {
		logf.FromContext(ctx).Error(err, "Could not read the policy to compare it with the enforcement proof of the pod", "pod", pod.Name)
	} else if !slices.Equal(lists, r.enforcementProofLists(effective)) {
		if r.DeleteSandboxForRetry(ctx, loop) {
			logf.FromContext(ctx).Info("Could not delete the Sandbox with an outdated enforcement proof; the next pass tries again", "pod", pod.Name)
		}
		return clearEnforcementNotProven(loop, enforcementPolicyChangedReason,
			fmt.Sprintf("the lists of the policy changed after the pod %s was created, so its proof no longer fits the policy; the operator replaces the pod", pod.Name))
	}
	missing := slices.DeleteFunc(slices.Clone(lists), func(list string) bool {
		return !strings.Contains(end.Message, list+" list (")
	})
	if len(missing) == 0 {
		missing = lists
	}
	msg := fmt.Sprintf("the agent was not started: for %s nothing showed that KubeArmor enforces the KubeArmorPolicy coxswain-%s (lists without a proof: %s). "+
		"The kubelet starts the runner again, and it tries again. Check that the KubeArmor pod on the node %s is Ready",
		limit, loop.Name, strings.Join(missing, ", "), pod.Spec.NodeName)
	was := loopCondition(loop, coxv1alpha1.SandboxEnforcementNotProvenCondition)
	if was != nil && was.Status == metav1.ConditionTrue && was.Reason == enforcementNoRefusalReason {
		if was.Message == msg {
			return false
		}
	} else if r.Recorder != nil {
		r.Recorder.Event(loop, corev1.EventTypeWarning, enforcementNotProvenEventReason, msg)
	}
	setCondition(loop, coxv1alpha1.SandboxEnforcementNotProvenCondition, metav1.ConditionTrue, enforcementNoRefusalReason, msg)
	return true
}

// clearEnforcementNotProven ends a hold for NoRefusal. A Loop that is held because a
// list allows the proof path has no pod, so what the pod shows does not end that hold.
func clearEnforcementNotProven(loop *coxv1alpha1.Loop, reason, msg string) bool {
	cond := loopCondition(loop, coxv1alpha1.SandboxEnforcementNotProvenCondition)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != enforcementNoRefusalReason {
		return false
	}
	setCondition(loop, coxv1alpha1.SandboxEnforcementNotProvenCondition, metav1.ConditionFalse, reason, msg)
	return true
}

// replaceEvictedHeldPod deletes the Sandbox of a held pod that has failed: the
// kubelet never starts a container of such a pod again. It counts no attempt,
// because no harness ran. The caller has checked that the runner ended without a
// proof.
func (r *LoopReconciler) replaceEvictedHeldPod(ctx context.Context, loop *coxv1alpha1.Loop, pod *corev1.Pod, sb *sandboxv1beta1.Sandbox) {
	if pod.Status.Phase != corev1.PodFailed || sb.DeletionTimestamp != nil ||
		r.operatorNow().Sub(pod.CreationTimestamp.Time) < heldPodMinAge {
		return
	}
	if r.DeleteSandboxForRetry(ctx, loop) {
		logf.FromContext(ctx).Info("Could not delete the Sandbox of an evicted pod; the next pass tries again", "pod", pod.Name)
		return
	}
	if r.Recorder != nil {
		reason, msg := podStatusMessage(pod)
		r.Recorder.Eventf(loop, corev1.EventTypeWarning, heldSandboxReplacedEventReason,
			"the sandbox pod %s failed (%s: %s) while the agent was held without an enforcement proof; the operator replaces the pod, and no attempt was used",
			pod.Name, reason, truncate(200, msg))
	}
}

// missingProofNote is added to the message of a budget that ran out while the agent
// was held, and is empty otherwise.
func missingProofNote(loop *coxv1alpha1.Loop) string {
	if !conditionTruePresent(loop, coxv1alpha1.SandboxEnforcementNotProvenCondition) {
		return ""
	}
	return "; the agent was held, because nothing showed that KubeArmor enforces the policy (see the condition " +
		coxv1alpha1.SandboxEnforcementNotProvenCondition + ")"
}

// oldRunnerAdvice explains exit code 2 of a runner that must prove the enforcement.
// A runner that does not know the flag ends with that code. A program that panics
// does too, so the message cannot be sure.
func oldRunnerAdvice(pod *corev1.Pod, exitCode int32) string {
	lists, _ := podProofFlags(pod)
	if exitCode != 2 || len(lists) == 0 {
		return ""
	}
	for i := range pod.Spec.Containers {
		if c := &pod.Spec.Containers[i]; c.Name == agentContainerNameS4 {
			return fmt.Sprintf("the image %s can be older than the operator: its runner may not know the flag %s. Use an image of the same release as the operator",
				c.Image, proveEnforcementFlag)
		}
	}
	return ""
}
