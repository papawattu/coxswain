// T-90 (Verify Job: surface dying check's stderr tail; size
// activeDeadlineSeconds for cold build+test): unit specs for the
// dying-check surfacing helpers and the deadline default.
//
// Background (T-89): five verify cases in the hermes eval died on the
// 900s activeDeadlineSeconds mid-check, and no surviving evidence said
// which check was running or what it had last printed — the operator pod
// restarted and the verify pod was gone. AC1: when a verify Job dies, the
// Loop records the dying check's name and its stderr tail, so the cause
// survives pod deletion. AC2: the deadline is sized for a cold
// download+build+test (the `go build` alone took 142s on an idle host,
// which made 900s tight under contention) and configurable.
package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func t90Term(exit int32) corev1.ContainerState {
	return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exit}}
}

func t90Status(name string, st corev1.ContainerState) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, State: st}
}

// t90VerifyPodInits is the verify pod's init statuses in the verify pod's
// order (s5aLoopSpec's single-check shape), with the given state on
// check-0.
func t90VerifyPodInits(checkState corev1.ContainerState) *corev1.Pod {
	return &corev1.Pod{
		Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
			t90Status(verifyCloneBaseInit, t90Term(0)),
			t90Status(verifyImportAgentInit, t90Term(0)),
			t90Status(verifyTamperInit, t90Term(0)),
			t90Status(verifyArtifactInit, t90Term(0)),
			t90Status("check-0", checkState),
		}},
	}
}

// T-90 AC1: a check still Running when the deadline kills the Job is the
// dying check — even though the Job-level failure is what the decision
// reads.
func TestT90DyingCheckContainerRunning(t *testing.T) {
	pod := t90VerifyPodInits(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
	if got := dyingCheckContainer(pod); got != "check-0" {
		t.Errorf("dyingCheckContainer = %q; want %q (the check the deadline is killing)", got, "check-0")
	}
}

// T-90 AC1: a Waiting check (not yet started) is the container the
// deadline is about to kill.
func TestT90DyingCheckContainerWaiting(t *testing.T) {
	pod := t90VerifyPodInits(corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}})
	if got := dyingCheckContainer(pod); got != "check-0" {
		t.Errorf("dyingCheckContainer = %q; want %q", got, "check-0")
	}
}

// T-90 AC1: a check that terminated non-zero and the pod's status lists
// nothing after it (the Job died before the next container started) is the
// dying check — the last non-zero terminated init.
func TestT90DyingCheckContainerFailedEarlier(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
		t90Status(verifyCloneBaseInit, t90Term(0)),
		t90Status("check-0", t90Term(2)),
	}}}
	if got := dyingCheckContainer(pod); got != "check-0" {
		t.Errorf("dyingCheckContainer = %q; want %q (the last non-zero-terminated check)", got, "check-0")
	}
}

// T-90 P2: the trusted-init-failure shape (the T-89 shape-3 case this
// feature exists for) — a check that terminated non-zero with the NEXT
// init reported Waiting:PodInitializing (the kubelet's real behavior,
// verified on kind v1.34.0: failed init -> terminated; next init ->
// waiting/PodInitializing). The dying check is the FAILED init, not the
// never-run Waiting one, so the clause names the failed init and its tail
// (the git stderr) is what gets read. Fails on the pre-P2 code, which named
// the first Waiting init (import-agent, never ran) and lost the failed
// init's live tail.
func TestT90DyingCheckContainerFailedThenWaiting(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
		t90Status(verifyCloneBaseInit, t90Term(128)),
		t90Status(verifyImportAgentInit, corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}),
	}}}
	if got := dyingCheckContainer(pod); got != verifyCloneBaseInit {
		t.Errorf("dyingCheckContainer = %q; want %q (the failed init, not the never-run Waiting one)", got, verifyCloneBaseInit)
	}
}

// T-90 AC1: every init succeeded (the death is the main container or
// nothing) — no dying check, no clause.
func TestT90DyingCheckContainerAllSucceeded(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
		t90Status(verifyCloneBaseInit, t90Term(0)),
		t90Status("check-0", t90Term(0)),
	}}}
	if got := dyingCheckContainer(pod); got != "" {
		t.Errorf("dyingCheckContainer = %q; want \"\" (all inits succeeded)", got)
	}
}

func TestT90DyingCheckContainerNilAndEmpty(t *testing.T) {
	if got := dyingCheckContainer(nil); got != "" {
		t.Errorf("dyingCheckContainer(nil) = %q; want \"\"", got)
	}
	if got := dyingCheckContainer(&corev1.Pod{}); got != "" {
		t.Errorf("dyingCheckContainer(empty pod) = %q; want \"\"", got)
	}
}

// T-90 AC1: the clause names the dying check and carries its last output
// verbatim, so the cause survives pod deletion.
func TestT90VerifyDyingCheckClause(t *testing.T) {
	tail := "go test ./pkg/loop\n--- FAIL: TestVerify (0.00s)\nt90-tail-marker"
	got := verifyDyingCheckClause("check-0", tail)
	if !strings.Contains(got, "check-0") {
		t.Errorf("clause %q must name the dying check", got)
	}
	if !strings.Contains(got, tail) {
		t.Errorf("clause %q must carry the check's last output", got)
	}
	if strings.Contains(got, "not available") {
		t.Errorf("clause %q must not say the tail is unavailable when it was read", got)
	}

	unknown := verifyDyingCheckClause("check-0", "")
	if !strings.Contains(unknown, "check-0") || !strings.Contains(unknown, "not available") {
		t.Errorf("unknown-tail clause %q must name the check and say the tail is not available", unknown)
	}

	if got := verifyDyingCheckClause("", tail); got != "" {
		t.Errorf("clause for an empty container = %q; want \"\" (no dying check = no clause)", got)
	}
}

// T-90 AC1: the tail is bounded (the condition message and the Event have
// a size budget): the LAST 4KiB survive (the newest lines), the oldest are
// dropped.
func TestT90ClipDyingCheckTail(t *testing.T) {
	var b strings.Builder
	for i := range 60 {
		fmt.Fprintf(&b, "L%03d%s\n", i, strings.Repeat("x", 95))
	}
	// 60 * 101B lines = ~6KiB.
	long := b.String()
	got := clipDyingCheckTail(long)
	if len(got) > verifyDyingCheckTailLimit {
		t.Fatalf("clip length %d exceeds the %d bound (the condition message has a size budget)", len(got), verifyDyingCheckTailLimit)
	}
	if !strings.Contains(got, "L059") {
		t.Errorf("clip %q must keep the newest line", got)
	}
	if strings.Contains(got, "L000") {
		t.Errorf("clip %q must drop the oldest lines", got)
	}
}

// A single 5000-byte line is clipped to the per-line bound (no giant line
// can blow the condition message).
func TestT90ClipDyingCheckTailLongLine(t *testing.T) {
	got := clipDyingCheckTail(strings.Repeat("y", 5000))
	if len(got) > verifyDyingCheckTailLimit {
		t.Fatalf("clip length %d exceeds the %d bound", len(got), verifyDyingCheckTailLimit)
	}
	if len(got) > verifyDyingCheckLineLimit+len("…") {
		t.Errorf("a single 5000-byte line must be clipped to the %d bound; got %d", verifyDyingCheckLineLimit, len(got))
	}
}

// NUL bytes are stripped (the pod log is raw bytes; a status message is
// text).
func TestT90ClipDyingCheckTailNUL(t *testing.T) {
	if got := clipDyingCheckTail("a\x00b\x00c"); strings.Contains(got, "\x00") {
		t.Errorf("clip %q must strip NUL bytes", got)
	}
}

// T-90 AC2: the shipped default is 1800s. Basis: T-89 — five hermes verify
// cases died on the old 900s mid-check; the `go build` alone took 142s on
// an idle host, which left no margin for contention + go test.
func TestT90VerifyJobActiveDeadlineDefault(t *testing.T) {
	if VerifyJobActiveDeadlineDefault != 1800 {
		t.Errorf("VerifyJobActiveDeadlineDefault = %d; want 1800", VerifyJobActiveDeadlineDefault)
	}
}

// T-90 AC1: the log read is best effort — a nil seam (a bare test
// reconciler) and a read error (the pod is gone; the read races the Job
// deletion) both return "" (the clause then says the tail is not
// available), and the seam is called with the dying container.
func TestT90ReadVerifyPodLog(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"}}
	seen := ""
	r := &LoopReconciler{VerifyPodLogTail: func(_ context.Context, p *corev1.Pod, c string) (string, error) {
		seen = c
		return "t90-unit-tail\n", nil
	}}
	if got := r.readVerifyPodLog(context.Background(), pod, "check-0"); got != "t90-unit-tail\n" {
		t.Errorf("readVerifyPodLog = %q; want the seam's tail", got)
	}
	if seen != "check-0" {
		t.Errorf("the seam must be called with the dying container (got %q)", seen)
	}

	r = &LoopReconciler{VerifyPodLogTail: func(context.Context, *corev1.Pod, string) (string, error) {
		return "", errors.New("pod is gone")
	}}
	if got := r.readVerifyPodLog(context.Background(), pod, "check-0"); got != "" {
		t.Errorf("readVerifyPodLog on error = %q; want \"\" (the read never blocks the decision)", got)
	}

	if got := (&LoopReconciler{}).readVerifyPodLog(context.Background(), pod, "check-0"); got != "" {
		t.Errorf("readVerifyPodLog with no seam = %q; want \"\"", got)
	}
}
