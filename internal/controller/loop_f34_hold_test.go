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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

func f34Loop(status metav1.ConditionStatus, reason string) *coxv1alpha1.Loop {
	l := &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: "l", Namespace: "ns"}}
	if reason != "" {
		l.Status.Conditions = []metav1.Condition{{
			Type: coxv1alpha1.RestoreCondition, Status: status, Reason: reason,
		}}
	}
	return l
}

// TestB2RestoreHoldSuspendedReasons (F34 P3-4): the hold covers all three
// in-progress reasons loop_memory_writer_job.go documents, and none of the
// non-hold states (rejected, deferred, restored, no condition).
func TestB2RestoreHoldSuspendedReasons(t *testing.T) {
	r := &LoopReconciler{CNIProber: testCNIProber()}
	for _, tc := range []struct {
		name   string
		status metav1.ConditionStatus
		reason string
		want   bool
	}{
		{"StoppingWorkloads", metav1.ConditionFalse, coxv1alpha1.RestoreReasonStoppingWorkloads, true},
		{"StoppingSandbox", metav1.ConditionFalse, coxv1alpha1.RestoreReasonStoppingSandbox, true},
		{"DeletingPVC", metav1.ConditionFalse, coxv1alpha1.RestoreReasonDeletingPVC, true},
		{"RestoreSourceMissing", metav1.ConditionFalse, coxv1alpha1.RestoreReasonSourceMissing, false},
		{"RestoreSourceUntrusted", metav1.ConditionFalse, coxv1alpha1.RestoreReasonSourceUntrusted, false},
		{"RestoreSourceNotReady", metav1.ConditionFalse, coxv1alpha1.RestoreReasonSourceNotReady, false},
		{"Restored", metav1.ConditionTrue, coxv1alpha1.RestoreReasonRestored, false},
		{"no condition", "", "", false},
	} {
		if got := r.b2RestoreHoldSuspended(f34Loop(tc.status, tc.reason)); got != tc.want {
			t.Errorf("%s: hold=%v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestSandboxGateHeldByRestoreAlone (T-168): with every other gate open, a
// restore in progress keeps the sandbox Suspended. In a reconcile the restore
// step also skips ensureSandbox (b2GatedBootstrap), so the envtest restore specs
// pass also when this gate is open.
func TestSandboxGateHeldByRestoreAlone(t *testing.T) {
	ctx := context.Background()
	scheme := f55Scheme(t)
	loop := f42Loop("f34-restore-gate")
	loop.Status.BaseCommit = s3BaseCommitSHA
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(loop).Build()
	r := &LoopReconciler{CNIProber: testCNIProber(), Client: c, Scheme: scheme, AllowUnenforced: true, Recorder: record.NewFakeRecorder(10)}
	if err := r.ensureNetPoliciesIfConfigured(ctx, loop); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if r.sandboxSuspendedByGate(ctx, loop) {
		t.Fatal("precondition: without a restore, no gate may hold the sandbox")
	}
	loop.Status.Conditions = []metav1.Condition{{
		Type: coxv1alpha1.RestoreCondition, Status: metav1.ConditionFalse, Reason: coxv1alpha1.RestoreReasonStoppingSandbox,
	}}
	if !r.sandboxSuspendedByGate(ctx, loop) {
		t.Fatal("a restore in progress must hold the sandbox Suspended")
	}
}

// TestMemoryWriterHeldWhileStoppingWorkloads (F34 P3-4): with the restore in
// StoppingWorkloads the writer Job is not created. The Loop is otherwise
// eligible (Succeeded, lessons available, a repo), so WITHOUT the hold the
// function goes on to read the Job through the nil client and panics; the
// spec reports that as a failure.
func TestMemoryWriterHeldWhileStoppingWorkloads(t *testing.T) {
	l := f34Loop(metav1.ConditionFalse, coxv1alpha1.RestoreReasonStoppingWorkloads)
	l.Status.Phase = coxv1alpha1.LoopPhaseSucceeded
	l.Status.Progress = &coxv1alpha1.ProgressStatus{LessonsAvailable: true}
	l.Spec.Workspace.Repo = "http://gitea.example/samples/gocli.git"

	defer func() {
		if rec := recover(); rec != nil {
			t.Fatalf("the hold did not stop the writer: it went on to the Job read (panic: %v)", rec)
		}
	}()
	r := &LoopReconciler{CNIProber: testCNIProber()}
	requeue, err := r.ensureMemoryWriterJobAndNetPolicy(context.Background(), l)
	if requeue || err != nil {
		t.Fatalf("held: requeue=%v err=%v, want false,nil", requeue, err)
	}
}
