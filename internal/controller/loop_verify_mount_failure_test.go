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

// A verify Job killed at its deadline because its pod could not mount its
// volumes says so, instead of "the check hung".
//
// Found on the homelab (2026-11-27, coxswain v0.3.6): the verify pod sat in
// Init:0/11 behind "Multi-Attach error for volume ... Volume is already used
// by pod(s) <loop>-sandbox" (fixed in #539) until the 900s deadline. The Loop
// ended "VerifyInfraFailed: ... the check hung", which sent the reader to the
// acceptance checks; no check had started.
//
// The kubelet reports a volume it cannot mount only as an Event on the pod,
// and the Job controller deletes the pod at the deadline, so the evidence is
// the Event: Kind Pod, a name of this Job's pods (<job>-<suffix>), newer than
// the Job (the retry recreates the Job with the same name, so an older
// attempt's Events must not count), and not superseded by a later Normal
// Event for the same pod (the F48b rule: the mount later succeeded).
//
// Mutations (recorded in the PR): drop the mount arm in applyVerifyInfraFailure
// and the envtest spec fails; drop the creation-time filter, weaken the name
// filter to the Job name without its trailing '-', or drop the superseded
// check in verifyMountFailureEvent and the matching envtest case fails.

import (
	"context"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

func TestVerifyDeadlineMountFailureMessage(t *testing.T) {
	job := &batchv1.Job{Spec: batchv1.JobSpec{ActiveDeadlineSeconds: new(int64(900))}}
	ev := &corev1.Event{
		Reason:  "FailedAttachVolume",
		Message: `Multi-Attach error for volume "pvc-1" Volume is already used by pod(s) l-sandbox`,
	}
	msg := verifyDeadlineMountFailureMessage(job, ev)
	for _, want := range []string{"(900s)", "FailedAttachVolume", "Multi-Attach error", "could not mount", "not the agent's work"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("the message must contain %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "the check hung") {
		t.Fatalf("no check ran, so the message must not say a check hung:\n%s", msg)
	}
	// The kubelet's message is bounded, like the sandbox's F48b message.
	long := &corev1.Event{Reason: "FailedMount", Message: strings.Repeat("x", 4*s4ClaimMaxBytes)}
	if got := verifyDeadlineMountFailureMessage(nil, long); len(got) > 2*s4ClaimMaxBytes {
		t.Fatalf("the kubelet message must be truncated (len %d)", len(got))
	}
}

var _ = Describe("A verify Job killed at its deadline by a mount failure names the mount failure", func() {
	ctx := context.Background()

	newNS := func(prefix string) string {
		ns := prefix + "-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		return ns
	}
	// podEvent creates a kubelet-style Event on a (possibly already deleted)
	// pod. at is the Event's lastTimestamp.
	podEvent := func(ns, podName string, uid types.UID, evType, reason, message string, at time.Time) {
		Expect(k8sClient.Create(ctx, &corev1.Event{
			ObjectMeta: metav1.ObjectMeta{GenerateName: podName + ".", Namespace: ns},
			InvolvedObject: corev1.ObjectReference{
				Kind: "Pod", Namespace: ns, Name: podName, UID: uid, APIVersion: "v1",
			},
			Type: evType, Reason: reason, Message: message,
			FirstTimestamp: metav1.NewTime(at), LastTimestamp: metav1.NewTime(at),
			Source: corev1.EventSource{Component: "attachdetach-controller"},
		})).To(Succeed())
	}
	newJob := func(ns, name string) *batchv1.Job {
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers:    []corev1.Container{{Name: "c", Image: verifyBusybox}},
			}}},
		}
		Expect(k8sClient.Create(ctx, job)).To(Succeed())
		return job
	}
	multiAttach := `Multi-Attach error for volume "pvc-1" Volume is already used by pod(s) l-sandbox`

	It("finds the mount-failure Event of this Job's pod, and ignores others", func() {
		ns := newNS("vmount-find")
		defer deleteNS(ctx, ns)
		r := &LoopReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient}
		job := newJob(ns, "l-verify-1")
		after := job.CreationTimestamp.Add(time.Minute)

		By("no Event: nothing to report")
		ev, err := r.verifyMountFailureEvent(ctx, job)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev).To(BeNil())

		By("Events that are not this Job's: another Job's pod, an older attempt, a non-Pod object")
		podEvent(ns, "l-verify-10-abcde", "uid-other-job", corev1.EventTypeWarning, "FailedAttachVolume", multiAttach, after)
		podEvent(ns, "l-verify-1-old01", "uid-old-attempt", corev1.EventTypeWarning, "FailedAttachVolume", multiAttach,
			job.CreationTimestamp.Add(-time.Minute))
		Expect(k8sClient.Create(ctx, &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{GenerateName: "l-verify-1.", Namespace: ns},
			InvolvedObject: corev1.ObjectReference{Kind: "Job", Namespace: ns, Name: "l-verify-1-x", UID: job.UID},
			Type:           corev1.EventTypeWarning, Reason: "FailedMount", Message: "not a pod",
			LastTimestamp: metav1.NewTime(after),
		})).To(Succeed())
		ev, err = r.verifyMountFailureEvent(ctx, job)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev).To(BeNil(), "only a mount failure on THIS Job's pod, newer than the Job, counts")

		By("a superseded mount failure (the mount later succeeded) does not count")
		podEvent(ns, "l-verify-1-ok123", "uid-ok", corev1.EventTypeWarning, "FailedMount", "timed out", after)
		podEvent(ns, "l-verify-1-ok123", "uid-ok", corev1.EventTypeNormal, "Started", "Started container", after.Add(time.Minute))
		ev, err = r.verifyMountFailureEvent(ctx, job)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev).To(BeNil(), "a later Normal Event for the same pod proves the mount is history")

		By("this Job's pod could not attach its volume: found")
		podEvent(ns, "l-verify-1-m4jds", "uid-stuck", corev1.EventTypeWarning, "FailedAttachVolume", multiAttach, after)
		ev, err = r.verifyMountFailureEvent(ctx, job)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev).NotTo(BeNil())
		Expect(ev.Reason).To(Equal("FailedAttachVolume"))
		Expect(ev.InvolvedObject.Name).To(Equal("l-verify-1-m4jds"))
	})

	It("names the mount failure in the VerifyInfraRetry Event and the final VerifyInfraFailed condition", func() {
		ns := newNS("vmount-loop")
		defer deleteNS(ctx, ns)
		name := "vmount"
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       s5aLoopSpec(),
		})).To(Succeed())
		recorder := record.NewFakeRecorder(64)
		r := &LoopReconciler{CNIProber: testCNIProber(), Client: k8sClient, Scheme: k8sClient.Scheme(), apiReader: k8sClient, Recorder: recorder}
		s5aDriveToVerifyingWithReconciler(r, ns, name)
		jobName := verifyJobName(&coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: name}})

		// stuckAndKilled: the Job's pod never attached its volume and the Job
		// hit its deadline (the pod is gone: the Job controller deleted it).
		var lastUID types.UID
		stuckAndKilled := func(attempt int) {
			// The retry deletes the failed Job; later passes recreate it
			// (same name, new UID).
			job := &batchv1.Job{}
			for range 5 {
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: ns}, job); err == nil && job.UID != lastUID && job.DeletionTimestamp == nil {
					break
				}
				s5aReconcile(r, ns, name)
			}
			Expect(job.UID).NotTo(Equal(lastUID), "a fresh verify Job for attempt %d", attempt+1)
			lastUID = job.UID
			podEvent(ns, jobName+"-stk0"+string(rune('a'+attempt)), types.UID("uid-stuck-"+string(rune('a'+attempt))),
				corev1.EventTypeWarning, "FailedAttachVolume", multiAttach, job.CreationTimestamp.Add(time.Second))
			if job.Status.StartTime == nil {
				now := metav1.Now()
				job.Status.StartTime = &now
			}
			job.Status.Conditions = []batchv1.JobCondition{{
				Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue,
				Reason: batchv1.JobReasonDeadlineExceeded, LastProbeTime: metav1.Now(),
			}, {
				Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
				Reason: batchv1.JobReasonDeadlineExceeded, Message: "job failed", LastProbeTime: metav1.Now(),
			}}
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		}
		drain := func() []string {
			out := []string{}
			for {
				select {
				case e := <-recorder.Events:
					out = append(out, e)
				default:
					return out
				}
			}
		}

		stuckAndKilled(0)
		fresh := s5aReconcile(r, ns, name)
		Expect(fresh.Status.Verify).NotTo(BeNil())
		Expect(fresh.Status.Verify.InfraAttempts).To(Equal(int32(1)))
		events := drain()
		Expect(events).To(ContainElement(And(
			ContainSubstring(verifyInfraRetryEventReason),
			ContainSubstring("could not mount"),
			ContainSubstring("Multi-Attach error"),
		)), "the retry Event must name the mount failure")
		Expect(events).NotTo(ContainElement(ContainSubstring("the check hung")))

		By("the retries run out: the final condition names the mount failure too")
		for attempt := 1; fresh.Status.Phase != coxv1alpha1.LoopPhaseFailed && attempt <= verifyInfraRetries+1; attempt++ {
			stuckAndKilled(attempt)
			fresh = s5aReconcile(r, ns, name)
		}
		Expect(fresh.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseFailed))
		var failed *metav1.Condition
		for i := range fresh.Status.Conditions {
			if fresh.Status.Conditions[i].Type == string(coxv1alpha1.LoopPhaseFailed) {
				failed = &fresh.Status.Conditions[i]
			}
		}
		Expect(failed).NotTo(BeNil())
		Expect(failed.Reason).To(Equal(verifyInfraFailedReason))
		Expect(failed.Message).To(ContainSubstring("could not mount"))
		Expect(failed.Message).NotTo(ContainSubstring("the check hung"))
	})
})
