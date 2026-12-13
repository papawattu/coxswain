package controller

import (
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// TestJobTTLOnEveryJobBuilder (T-79 AC1): the five Job builders carry
// ttlSecondsAfterFinished, so a finished Job and its pods do not pile up.
func TestJobTTLOnEveryJobBuilder(t *testing.T) {
	r := &LoopReconciler{MemoryWriterImage: "operator:t79", WorkspaceGitImage: "git:t79"}
	loop := &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: "loop-a", Namespace: "ns"},
		Spec: coxv1alpha1.LoopSpec{
			Goal:      loopGoal,
			Workspace: testWorkspace(),
			Agent:     coxv1alpha1.AgentConfig{Image: runnerImage, Model: testModel, ModelEndpoint: "vllm.svc:8000"},
			Verify: coxv1alpha1.VerifyConfig{
				AcceptanceChecks: []string{loopCheckCmd},
				Judge:            &coxv1alpha1.JudgeConfig{Enabled: true, MaxTokens: 512},
			},
			Delivery: &coxv1alpha1.DeliveryConfig{Mode: coxv1alpha1.DeliveryModePullRequest},
		},
		Status: coxv1alpha1.LoopStatus{
			BaseCommit:    "base0001",
			CurrentVerify: &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: "verified0002"},
		},
	}

	builders := map[string]func(t *testing.T) batchv1.JobSpec{
		"verify":  func(*testing.T) batchv1.JobSpec { return r.buildVerifyJobSpec(loop, "10.0.0.10") },
		"clone":   func(*testing.T) batchv1.JobSpec { return r.buildCloneJob(loop).Spec },
		"deliver": func(*testing.T) batchv1.JobSpec { return r.buildDeliverJob(loop).Spec },
		"judge": func(t *testing.T) batchv1.JobSpec {
			job, err := r.buildJudgeJob(loop)
			if err != nil {
				t.Fatalf("buildJudgeJob: %v", err)
			}
			return job.Spec
		},
		"memory-writer": func(*testing.T) batchv1.JobSpec {
			return r.buildMemoryWriterJob(loop, "memory-pvc", "succeeded").Spec
		},
	}
	for name, build := range builders {
		t.Run(name, func(t *testing.T) {
			ttl := build(t).TTLSecondsAfterFinished
			if ttl == nil || *ttl != 86400 {
				t.Fatalf("%s Job: ttlSecondsAfterFinished = %v, want 86400 (24h)", name, ttl)
			}
		})
	}
}

// TestRollbackClearsJobOutcomes (T-79): the recorded outcomes that stop a Job
// from being created again belong to the discarded work.
func TestRollbackClearsJobOutcomes(t *testing.T) {
	loop := &coxv1alpha1.Loop{}
	setCondition(loop, memoryWriterConditionType, metav1.ConditionTrue, memoryWrittenReason, "x")
	setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionFalse, coxv1alpha1.ReasonDeliveryFailed, "x")

	resetAfterRollback(loop, 0, s6HeadCommit)

	if memoryOutcomeRecorded(loop) {
		t.Error("the recorded memory write must be cleared, so the re-run can write")
	}
	if deliveryFailed(loop) {
		t.Error("the recorded DeliveryFailed must be cleared, so the re-run can deliver")
	}
}

// A recorded DeliveryFailed goes on a rollback even when the delivery record
// names the restored commit (T-79 with T-80's commit rule).
func TestRollbackClearsDeliveryFailedForTheRestoredCommit(t *testing.T) {
	loop := &coxv1alpha1.Loop{}
	loop.Status.Delivery = &coxv1alpha1.DeliverStatus{Commit: s6HeadCommit}
	setCondition(loop, coxv1alpha1.DeliveredCondition, metav1.ConditionFalse, coxv1alpha1.ReasonDeliveryFailed, "x")

	resetAfterRollback(loop, 0, s6HeadCommit)

	if deliveryFailed(loop) {
		t.Error("the recorded DeliveryFailed must be cleared, so the re-run can deliver")
	}
}
