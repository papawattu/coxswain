package controller

// T-157: two operator messages told the user something wrong. The advice after a
// memory kill named a flag that has no effect on a pinned image, and the
// memory-write failure cited a document that does not contain the rule.

import (
	"context"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

func TestT157MemoryKillAdviceFitsTheImage(t *testing.T) {
	const runnerImage = "example.test/runner:v1"
	const runnerAdvice = "the container ran out of memory: raise the agent's memory limit (operator flag --runner-limits memory=<quantity>), or make the command use less memory"
	const pinnedAdvice = "the container ran out of memory: make the command use less memory. No operator flag raises the memory limit of a Loop that pins spec.agent.image; " +
		"a new Loop with spec.agent.harness gets the limit from --agent-harness <name>=<image>,memory=<quantity>"
	for name, tc := range map[string]struct {
		runnerImage, image, harness, want string
	}{
		"no image":                          {runnerImage: runnerImage, want: runnerAdvice},
		"the runner image, named":           {runnerImage: runnerImage, image: runnerImage, want: runnerAdvice},
		"no image and no runner image":      {want: runnerAdvice},
		"a harness":                         {runnerImage: runnerImage, harness: "opencode", want: "--agent-harness opencode=<image>,memory=<quantity>"},
		"another image":                     {runnerImage: runnerImage, image: "example.test/other:v1", want: pinnedAdvice},
		"another image and no runner image": {image: "example.test/other:v1", want: pinnedAdvice},
	} {
		t.Run(name, func(t *testing.T) {
			rec := record.NewFakeRecorder(16)
			r := &LoopReconciler{CNIProber: testCNIProber(), Recorder: rec, RunnerImage: tc.runnerImage,
				apiReader: t134PodReader{status: t134Ended(t134Terminated("OOMKilled", 137, ""))}}
			loop := &coxv1alpha1.Loop{
				ObjectMeta: metav1.ObjectMeta{Name: "t157", Namespace: "t157ns", Generation: 1},
				Status:     coxv1alpha1.LoopStatus{Phase: coxv1alpha1.LoopPhasePlanning, DesiredPhase: coxv1alpha1.LoopPhasePlanning},
			}
			loop.Spec.Agent.Image, loop.Spec.Agent.Harness = tc.image, tc.harness
			_, _, _ = r.advancePhaseFromClaim(context.Background(), loop)

			cond := sandboxFailedCond(loop)
			if cond == nil {
				t.Fatal("the memory kill did not fail the Loop")
			}
			events := t134Events(rec)
			if len(events) != 1 {
				t.Fatalf("events = %q; want one", events)
			}
			for _, text := range []string{cond.Message, events[0]} {
				if !strings.Contains(text, tc.want) {
					t.Errorf("message = %q\nwant it to contain %q", text, tc.want)
				}
				if tc.want != runnerAdvice && strings.Contains(text, "--runner-limits") {
					t.Errorf("message = %q\nnames --runner-limits, which has no effect on this Loop", text)
				}
			}
		})
	}
}

func TestT157MemoryWriteFailureStatesTheRule(t *testing.T) {
	const rule = "; a failed memory write does not fail the Loop"
	for name, tc := range map[string]struct {
		cond *batchv1.JobCondition
		want string
	}{
		"only the pod failed": {nil, "memory write failed (the Job's pod failed)" + rule},
		"deadline": {&batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: batchv1.JobReasonDeadlineExceeded},
			"memory write failed (the Job hit its activeDeadlineSeconds deadline — the pod never became terminal)" + rule},
		"another reason": {&batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded", Message: "too many"},
			"memory write failed (the Job failed with reason BackoffLimitExceeded: too many)" + rule},
	} {
		t.Run(name, func(t *testing.T) {
			job := &batchv1.Job{}
			if tc.cond != nil {
				job.Status.Conditions = []batchv1.JobCondition{*tc.cond}
			}
			loop := &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: "t157", Namespace: "t157ns"}}
			(&LoopReconciler{}).recordMemoryWriterFailure(loop, job)
			for _, c := range loop.Status.Conditions {
				if c.Type != memoryWriterConditionType {
					continue
				}
				if c.Message != tc.want || c.Reason != memoryWriteFailedReason || c.Status != metav1.ConditionTrue {
					t.Errorf("condition = %s/%s %q\nwant %s/True %q", c.Reason, c.Status, c.Message, memoryWriteFailedReason, tc.want)
				}
				return
			}
			t.Fatal("no MemoryWriteDone condition")
		})
	}
}
