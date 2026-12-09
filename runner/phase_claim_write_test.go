// T-44 (spec: docs/specs/t24-runner-claim-write-invariant.md): the reference
// runner exits 0 ONLY with a durably written, read-back-verified claim.
//
// writeClaim is the ADR-0004 delivery to the operator's ONLY read channel
// (the agent container's termination message). Before this change every
// failure mode (marshal, over-cap re-marshal, WriteFile) was logged and
// swallowed, and the write was never verified — so a run could exit 0 with
// an empty termination message, the exact ambiguous shape T-24 closed on
// the operator side (exit 0 + no claim is indistinguishable from the F52
// idle/deletion path). The invariant: a failed claim write is a blocked
// run (exit 1); the PVC result.json is the self-heal source (the restart
// re-emits the stored completed claim with a verified write).
//
// The claim write is redirected to a temp path via the claimWritePath seam
// (the unit tests exercise the same writeClaim code the container uses
// against /dev/termination-log). The deterministic write failure is a
// DIRECTORY as the target path: os.WriteFile(dir, …) fails with EISDIR —
// no read-only fixtures, no user-specific permissions.
package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/papawattu/coxswain/runner/testhelper"
)

// claimPathDir points claimWritePath at a DIRECTORY so os.WriteFile fails
// deterministically (EISDIR) — the "unwritable termination log" fixture.
// claimPathDir points claimWritePath at the returned DIRECTORY. t.TempDir()
// cleans it up after the test.
func claimPathDir(t *testing.T) string {
	t.Helper()
	p := t.TempDir()
	old := claimWritePath
	claimWritePath = p
	t.Cleanup(func() { claimWritePath = old })
	return p
}

// TestWriteClaimHappyWriteReturnsNil (T-44 AC1): a writable target writes the
// strict claim object and returns a nil error (the read-back passes).
func TestWriteClaimHappyWriteReturnsNil(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claim.json")
	res := Result{Status: statusSuccess, ObservedPhase: PhasePlanning, Iteration: 1}
	if err := writeClaim(path, res); err != nil {
		t.Fatalf("writeClaim on a writable path = %v, want nil", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read claim: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("claim is not a strict JSON object (%s): %v", string(data), err)
	}
	if m["observedPhase"] != PhasePlanning || m["status"] != statusSuccess {
		t.Fatalf("claim observedPhase/status = %v/%v, want Planning/success", m["observedPhase"], m["status"])
	}
}

// TestWriteClaimWriteFailureReturnsError (T-44 AC1): a WriteFile failure
// (the target is a directory: EISDIR) is a NON-NIL error — the pre-T-44
// behaviour logged it and returned, which let the run exit 0 with an empty
// termination message (the T-24 shape).
func TestWriteClaimWriteFailureReturnsError(t *testing.T) {
	dir := t.TempDir() // a directory: os.WriteFile(dir, …) fails (EISDIR)
	res := Result{Status: statusSuccess, ObservedPhase: PhasePlanning}
	err := writeClaim(dir, res)
	if err == nil {
		t.Fatal("writeClaim to a directory (unwritable path) = nil error, want non-nil (a failed delivery is a failed write)")
	}
}

// TestWriteClaimOverCapTruncatesAndReadBackPasses (T-44 AC1): an over-cap
// blockedReason is truncated (the strict object must fit the kubelet's
// 4096-byte termination-message cap), the re-marshalled object still parses,
// and the READ-BACK passes — the truncated-but-valid write is a successful
// delivery (a truncated reason is not a corrupt file).
func TestWriteClaimOverCapTruncatesAndReadBackPasses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claim.json")
	long := strings.Repeat("x", 2*claimMaxBytes)
	res := Result{Status: statusBlocked, ObservedPhase: PhaseImplementing,
		VerificationNotes: long, Iteration: 3}
	if err := writeClaim(path, res); err != nil {
		t.Fatalf("writeClaim with an over-cap reason = %v, want nil (the reason truncates, the object is valid)", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read claim: %v", err)
	}
	if len(data) > claimMaxBytes {
		t.Fatalf("claim is %d bytes; the cap is %d", len(data), claimMaxBytes)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("the truncated claim must still parse (%s): %v", string(data), err)
	}
	if m["status"] != statusBlocked || m["observedPhase"] != PhaseImplementing {
		t.Fatalf("truncated claim status/observedPhase = %v/%v, want blocked/Implementing", m["status"], m["observedPhase"])
	}
	if reason, _ := m["blockedReason"].(string); reason == long || reason == "" {
		t.Fatalf("the reason must be a truncated non-empty prefix: got len=%d (original %d)", len(reason), len(long))
	}
}

// TestVerifyClaimReadback (T-44 AC1, the verification mechanism): the
// read-back reads the file back and requires (a) a non-empty file, (b) a
// strict claim object, and (c) a status/observedPhase round-trip — the two
// fields the operator's decision is gated on. Each corrupt shape is a
// failed write, not a log line.
func TestVerifyClaimReadback(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	const want = `{"observedPhase":"Planning","status":"success"}`

	cases := []struct {
		name    string
		content string
		wantErr bool
	}{
		{"valid strict claim round-trips", want, false},
		{"valid claim with extra claim fields",
			`{"observedPhase":"Planning","status":"success","iteration":1,"planAttempt":0,"lessonsAvailable":false}`, false},
		{"empty file is a failed write", "", true},
		{"truncated JSON is a failed write", `{"observedPhase":"Planning","status":"suc`, true},
		{"non-object JSON (a bare string) is a failed write", `"not an object"`, true},
		{"non-object JSON (an array) is a failed write", `["not","an","object"]`, true},
		{"status mismatch (round-trip broken) is a failed write",
			`{"observedPhase":"Planning","status":"blocked"}`, true},
		{"observedPhase mismatch (round-trip broken) is a failed write",
			`{"observedPhase":"Implementing","status":"success"}`, true},
	}
	for i, tc := range cases {
		p := write(fmt.Sprintf("case-%d.json", i), tc.content)
		err := verifyClaimReadback(p, "success", "Planning")
		if tc.wantErr && err == nil {
			t.Errorf("%s: verifyClaimReadback = nil error, want non-nil (content: %s)", tc.name, tc.content)
		}
		if !tc.wantErr && err != nil {
			t.Errorf("%s: verifyClaimReadback = %v, want nil", tc.name, err)
		}
	}
	// A missing file is a failed read-back (the write vanished or went
	// somewhere else).
	if err := verifyClaimReadback(filepath.Join(dir, "absent.json"), "success", "Planning"); err == nil {
		t.Error("verifyClaimReadback on a missing file = nil error, want non-nil")
	}
}

// runPhaseWithUnwritableClaim (T-44) runs PhaseRun with claimWritePath at a
// directory (the deterministic EISDIR failure) and returns the result plus
// the fake model (so the test can assert the model-call count). prior, when
// non-zero, is planted as the workspace result.json (the stored COMPLETED
// claim a restart re-emits).
func runPhaseWithUnwritableClaim(t *testing.T, ws string, prior *Result, phase string) (Result, *testhelper.FakeModel) {
	t.Helper()
	fake := s4FakeModel()
	defer fake.Close()
	claimPathDir(t)
	writeDesiredPhase(t, ws, phase)
	if prior != nil {
		if err := writeResult(filepath.Join(ws, resultDirName, resultFileName), *prior); err != nil {
			t.Fatal(err)
		}
	}
	stop := make(chan any)
	return PhaseRun(PhaseConfig{Workspace: ws, Goal: "g", BaseURL: fake.URL, Model: "m",
		PollInterval: 5 * time.Millisecond}, stop), fake
}

// TestPhaseRunFailedClaimWriteBlocksFreshRun (T-44 AC2): a fresh run whose
// phase completes but whose claim write fails (claimWritePath at an
// unwritable path) must return status=blocked naming the claim-write
// failure — cmd/main.go's existing contract maps blocked -> exit 1. The
// phase work is NOT lost: result.json on the workspace is still written
// (first) with the completed status — it is the self-heal source the
// restart-safety path re-emits.
func TestPhaseRunFailedClaimWriteBlocksFreshRun(t *testing.T) {
	ws := t.TempDir()
	res, _ := runPhaseWithUnwritableClaim(t, ws, nil, PhasePlanning)

	if res.Status != statusBlocked {
		t.Fatalf("fresh run with a failed claim write: status = %q, want %q (must not exit 0 with an empty "+
			"termination message)", res.Status, statusBlocked)
	}
	if !strings.Contains(res.VerificationNotes, "claim write failed") {
		t.Fatalf("VerificationNotes = %q, want it to name the claim-write failure", res.VerificationNotes)
	}
	// The phase work is preserved: result.json (written BEFORE the claim)
	// still holds the COMPLETED result — the restart-safety path's source.
	data, err := os.ReadFile(filepath.Join(ws, resultDirName, resultFileName))
	if err != nil {
		t.Fatalf("result.json not written (the phase work must not be lost): %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("result.json is not JSON: %v", err)
	}
	if m["status"] != statusSuccess {
		t.Fatalf("result.json status = %v, want %q (the self-heal source is the completed claim; the blocked status "+
			"rides only the return)", m["status"], statusSuccess)
	}
	if m["observedPhase"] != PhasePlanning {
		t.Fatalf("result.json observedPhase = %v, want %q", m["observedPhase"], PhasePlanning)
	}
	// The exit-code contract (cmd/main.go, unchanged): blocked -> 1.
	// Asserting the Status the contract derives, not the code line: the
	// contract is `code := 0; if res.Status == "blocked" { code = 1 }`.
	if res.Status != "blocked" {
		t.Fatalf("main.go's contract maps status %q to a non-1 exit; the status must be blocked", res.Status)
	}
}

// TestPhaseRunFailedClaimWriteBlocksReEmit (T-44 AC3, the normal re-emit
// path): a stored completed result.json with an unwritable termination log
// — the re-emit must return the blocked status naming the failure, never a
// silent exit 0, and still make NO model call (the re-emit is the delivery,
// not the work).
func TestPhaseRunFailedClaimWriteBlocksReEmit(t *testing.T) {
	ws := t.TempDir()
	// Plant a COMPLETED prior claim for the current phase (a first run that
	// completed and the container restarted).
	prior := Result{Status: statusSuccess, ObservedPhase: PhasePlanning, Summary: "prior"}
	res, fake := runPhaseWithUnwritableClaim(t, ws, &prior, PhasePlanning)

	if res.Status != statusBlocked {
		t.Fatalf("re-emit with a failed claim write: status = %q, want %q (no silent exit 0)", res.Status, statusBlocked)
	}
	if !strings.Contains(res.VerificationNotes, "claim write failed") {
		t.Fatalf("VerificationNotes = %q, want it to name the claim-write failure", res.VerificationNotes)
	}
	if len(fake.Requests) != 0 {
		t.Fatalf("re-emit made %d model calls, want 0 (the prior claim is complete; only the delivery failed)",
			len(fake.Requests))
	}
}

// TestPhaseRunFailedClaimWriteBlocksReEmitReCommit (T-44 AC3, the re-commit
// re-emit path): a stored Implementing success WITHOUT a headCommit triggers
// the re-commit on restart; in a non-git workspace the commit fails and the
// claim is already blocked (the commit failure). If the claim WRITE of that
// blocked claim also fails (unwritable path), the failure must still surface
// as a blocked status naming the claim-write failure — the second re-emit
// call site carries the same guarantee as the first.
func TestPhaseRunFailedClaimWriteBlocksReEmitReCommit(t *testing.T) {
	ws := t.TempDir() // NOT a git repo: commitWorkspace fails (no evidence)
	prior := Result{Status: statusSuccess, ObservedPhase: PhaseImplementing, Summary: "no headCommit"}
	res, fake := runPhaseWithUnwritableClaim(t, ws, &prior, PhaseImplementing)

	if res.Status != statusBlocked {
		t.Fatalf("re-commit re-emit with a failed claim write: status = %q, want %q", res.Status, statusBlocked)
	}
	if !strings.Contains(res.VerificationNotes, "claim write failed") {
		t.Fatalf("VerificationNotes = %q, want the claim-write failure (the commit failure's note is replaced by "+
			"the delivery failure, the operator-visible channel)", res.VerificationNotes)
	}
	if len(fake.Requests) != 0 {
		t.Fatalf("re-emit made %d model calls, want 0", len(fake.Requests))
	}
}
