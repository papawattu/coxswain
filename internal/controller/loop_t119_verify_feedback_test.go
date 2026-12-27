package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

func t119Pod(check, output string) *corev1.Pod {
	return &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{
		Name:  check,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 2, Message: output}},
	}}}}
}

func t119Loop(checks ...string) *coxv1alpha1.Loop {
	loop := &coxv1alpha1.Loop{}
	loop.Spec.Verify.AcceptanceChecks = checks
	return loop
}

func TestCheckFailureNamesTheCommandNotTheIndex(t *testing.T) {
	r := &LoopReconciler{}
	got := r.checkFailureText(t119Loop("make lint", "set -e\ngo test ./..."), t119Pod("check-1", "FAIL x\n"), "check-1", 2)
	want := "Check command:\nset -e\ngo test ./...\nExit code: 2\nOutput (the end, at most 2048 bytes):\nFAIL x\n"
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestCheckFailureWithoutOutput(t *testing.T) {
	r := &LoopReconciler{}
	for name, pod := range map[string]*corev1.Pod{"empty": t119Pod("check-0", ""), "no pod": nil} {
		got := r.checkFailureText(t119Loop("test -f x"), pod, "check-0", 2)
		if want := "Check command:\ntest -f x\nExit code: 2\nOutput: none\n"; got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

// The artifact step is the operator's own, so there is no command to quote.
func TestCheckFailureForTheArtifactStep(t *testing.T) {
	got := (&LoopReconciler{}).checkFailureText(t119Loop("make"), t119Pod(verifyArtifactInit, "big.bin"), verifyArtifactInit, 2)
	if !strings.Contains(got, verifyArtifactInit) || !strings.Contains(got, "big.bin") || strings.Contains(got, "make") {
		t.Errorf("got %q", got)
	}
}

func TestCheckFailureOutputIsBounded(t *testing.T) {
	const marker = "bytes):\n"
	// The euro sign is 3 bytes, so the cut falls inside one.
	for _, out := range []string{strings.Repeat("x", 5000) + "END", strings.Repeat("€", 1500) + "END"} {
		got := (&LoopReconciler{}).checkFailureText(t119Loop("c"), t119Pod("check-0", out), "check-0", 2)
		_, tail, ok := strings.Cut(got, marker)
		if !ok {
			t.Fatalf("no output part in %q", got)
		}
		if len(tail) > verifyFailureSummaryTailCap || len(tail) < verifyFailureSummaryTailCap-utf8.UTFMax {
			t.Errorf("the output part is %d bytes, want at most %d and close to it", len(tail), verifyFailureSummaryTailCap)
		}
		if !strings.HasSuffix(out, tail) || !utf8.ValidString(tail) {
			t.Errorf("want valid UTF-8 from the end of the output, got %q", tail)
		}
	}
}

// The real phase-init binary writes what the operator recorded, and removes the
// file when there is nothing to say. An empty value adds no argument, so an
// iteration 1 pod is the same as before T-119.
func TestVerifyFeedbackReachesTheWorkspaceAsRecorded(t *testing.T) {
	const text = "-it's \"quoted\"\n\n$$ $(HOME) $HOME `id`\n"
	dest := t.TempDir()
	path := filepath.Join(dest, ".coxswain", coxVerifyFeedbackFile)
	run := func(feedback string) {
		t.Helper()
		args := phaseInitCommand(coxv1alpha1.LoopPhaseImplementing, 2, 1, "", "", feedback)
		if feedback == "" {
			for _, a := range args {
				if strings.HasPrefix(a, "--verify-feedback") {
					t.Errorf("no feedback, but the argv has %q", a)
				}
			}
		}
		t119RunPhaseInit(t, args, dest)
	}
	run(text)
	if got, err := os.ReadFile(path); err != nil || string(got) != text {
		t.Fatalf("got %q (%v), want %q", got, err, text)
	}
	run("")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the file survived an empty value (stat: %v)", err)
	}
}

func TestVerifyFeedbackIsForImplementingOnly(t *testing.T) {
	loop := t119Loop("c")
	loop.Status.Verify = &coxv1alpha1.VerifyStatus{LastCheckFailure: "failed"}
	loop.Status.Approval = &coxv1alpha1.ApprovalStatus{LastRejectionReason: "Rejected: no tests"}
	r := &LoopReconciler{}
	for phase, want := range map[coxv1alpha1.LoopPhase]string{
		coxv1alpha1.LoopPhaseImplementing: "failed",
		coxv1alpha1.LoopPhasePlanning:     "",
		coxv1alpha1.LoopPhaseVerifying:    "",
	} {
		loop.Status.DesiredPhase = phase
		if got := verifyFeedback(loop); got != want {
			t.Errorf("%s: got %q, want %q", phase, got, want)
		}
	}
	loop.Status.DesiredPhase = coxv1alpha1.LoopPhasePlanning
	if _, got := r.planApprovalFiles(loop); got != "Rejected: no tests" {
		t.Errorf("the planner got %q, want the user's rejection reason", got)
	}
}

func TestRollbackDropsTheCheckFailure(t *testing.T) {
	loop := t119Loop("c")
	loop.Status.Verify = &coxv1alpha1.VerifyStatus{LastCheckFailure: "failed"}
	resetAfterRollback(loop, 1, strings.Repeat("a", 40))
	if got := loop.Status.Verify.LastCheckFailure; got != "" {
		t.Errorf("a rollback discards the failed work, but %q is left", got)
	}
}
