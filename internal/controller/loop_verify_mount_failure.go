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
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// eventKindPod is an Event's involvedObject.kind for a pod.
const eventKindPod = "Pod"

// verifyMountFailureEvent returns the kubelet's mount-failure Event
// (FailedMount / FailedAttachVolume / FailedMapVolume, the F48b set) for a pod
// of THIS verify Job, or nil when there is none.
//
// It is read when the Job hit its deadline, so the message can say why no
// check ran (homelab 2026-11-27: a Multi-Attach on the RWO workspace PVC held
// the pod in Init until the deadline, and the message said "the check hung").
// The Job controller deletes the pod at the deadline, so the pod usually
// cannot be read; the Events outlive it (up to --event-ttl). They are matched
// by what they carry:
//   - Kind Pod, named like this Job's pods: <job>-<suffix> (the trailing '-'
//     keeps <loop>-verify-1 from matching <loop>-verify-10's pods);
//   - not older than the Job: the infra retry recreates the Job with the SAME
//     name, and an earlier attempt's Events must not explain this one;
//   - not superseded: a later Normal mount/lifecycle Event for the same pod
//     UID (the F48b sandboxMountProgressReasons) means the mount succeeded.
//
// The read is the uncached apiReader, as for the sandbox (F48b, F48f); on that
// path the kind is sent as a fieldSelector to bound the list. The in-memory
// filter is the correctness rule either way.
func (r *LoopReconciler) verifyMountFailureEvent(ctx context.Context, job *batchv1.Job) (*corev1.Event, error) {
	if job == nil {
		return nil, nil
	}
	reader := r.apiReader
	filtered := reader != nil
	if reader == nil {
		if r.Client == nil {
			return nil, nil
		}
		reader = r
	}
	opts := []client.ListOption{client.InNamespace(job.Namespace)}
	if filtered {
		opts = append(opts, client.MatchingFields{"involvedObject.kind": eventKindPod})
	}
	var events corev1.EventList
	if err := reader.List(ctx, &events, opts...); err != nil {
		return nil, err
	}
	prefix := job.Name + "-"
	notBefore := job.CreationTimestamp.Time
	mounts := map[types.UID]*corev1.Event{}
	progress := map[types.UID]*corev1.Event{}
	for i := range events.Items {
		ev := &events.Items[i]
		if ev.InvolvedObject.Kind != eventKindPod || !strings.HasPrefix(ev.InvolvedObject.Name, prefix) {
			continue
		}
		if eventTimestamp(ev).Before(notBefore) {
			continue
		}
		uid := ev.InvolvedObject.UID
		switch {
		case ev.Type == corev1.EventTypeWarning && sandboxMountFailureReasons[ev.Reason]:
			if m := mounts[uid]; m == nil || eventTimestamp(ev).After(eventTimestamp(m)) {
				mounts[uid] = ev
			}
		case ev.Type == corev1.EventTypeNormal && sandboxMountProgressReasons[ev.Reason]:
			if p := progress[uid]; p == nil || eventTimestamp(ev).After(eventTimestamp(p)) {
				progress[uid] = ev
			}
		}
	}
	var latest *corev1.Event
	for uid, m := range mounts {
		if p := progress[uid]; p != nil && eventTimestamp(p).After(eventTimestamp(m)) {
			continue
		}
		if latest == nil || eventTimestamp(m).After(eventTimestamp(latest)) {
			latest = m
		}
	}
	return latest, nil
}

// verifyDeadlineMountFailureMessage is the verify infra failure message for a
// Job killed at its deadline while its pod could not mount its volumes: it
// names the kubelet's reason and message (bounded, like the sandbox's F48b
// message) and the Job's own deadline (the verifyInfraFailureMessage rule).
func verifyDeadlineMountFailureMessage(job *batchv1.Job, ev *corev1.Event) string {
	deadlineSeconds := verifyJobActiveDeadlineSeconds
	if job != nil && job.Spec.ActiveDeadlineSeconds != nil {
		deadlineSeconds = *job.Spec.ActiveDeadlineSeconds
	}
	s := fmt.Sprintf("the verify pod never started: the kubelet could not mount its volumes (%s", ev.Reason)
	if ev.Message != "" {
		s += ": " + truncate(s4ClaimMaxBytes, ev.Message)
	}
	return s + fmt.Sprintf(") until the Job's activeDeadlineSeconds deadline (%ds) stopped it, so no acceptance check ran — the verify infrastructure failed, not the agent's work", deadlineSeconds)
}
