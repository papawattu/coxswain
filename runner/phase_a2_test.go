package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/papawattu/coxswain/runner/testhelper"
)

// I47 A2 (T-39; spec docs/specs/i47-commit-block-agent-remedy.md): when the
// persisted claim (the workspace's .coxswain/result.json) is a BLOCKED
// commit claim for the Implementing phase, the implementing prompt carries
// the previous attempt's commit refusal VERBATIM under a fixed section
// header that names it as the previous attempt's commit refusal and states
// the two remedies (remove the file or add a .gitignore entry). The refusal
// text is the runner's own refusal path's message (the claim's
// VerificationNotes), never model output. With no blocked commit claim the
// prompt is byte-identical to today's (the section is a pure suffix append).
// The section is a state function of the persisted claim: a success claim
// clears it, a later re-block re-introduces it.

// a2Refusal is the I47 size-cap refusal exactly as the runner's commit path
// writes it into a blocked claim's VerificationNotes (commitWorkspace's
// refusal, prefixed by the "commit failed: " the commit paths add).
const a2Refusal = "commit failed: new file round.test is 4365592 bytes (cap 1048576); " +
	"build artifacts must be gitignored (add a .gitignore entry) or removed before re-running"

// a2Header and a2RemedyLine are the fixed section texts the specs assert.
// The specs assert the literals (not implementation constants) so a
// mutation of the header or the remedy statement fails the gate.
const a2Header = "PREVIOUS ATTEMPT: THE WORKSPACE COMMIT WAS REFUSED"

const a2RemedyLine = "Remedy before the next commit: remove the named file, or add a .gitignore entry for it."

// a2WriteBlockedClaim writes a blocked Implementing claim carrying notes
// into the workspace's result.json (the persistence shape the runner's
// blocked paths leave).
func a2WriteBlockedClaim(t *testing.T, ws, notes string) {
	t.Helper()
	if err := writeResult(filepath.Join(ws, resultDirName, resultFileName),
		Result{Status: statusBlocked, ObservedPhase: PhaseImplementing, VerificationNotes: notes}); err != nil {
		t.Fatal(err)
	}
}

// AC1: a blocked Implementing commit claim (the I47 size-cap refusal)
// reaches the implementing prompt VERBATIM under the fixed header; the
// section is a pure suffix (the no-block prompt is byte-identical as the
// with-block prompt's prefix) and it names the two remedies.
func TestA2ImplementingPromptCarriesBlockedCommitRefusal(t *testing.T) {
	p0 := implementingPrompt(t.TempDir(), "make the change", planMaxBytes)
	if strings.Contains(p0, a2Header) {
		t.Fatalf("fresh workspace (no result.json): the prompt must not carry the commit-block section: %s", p0)
	}

	ws := t.TempDir()
	a2WriteBlockedClaim(t, ws, a2Refusal)
	p1 := implementingPrompt(ws, "make the change", planMaxBytes)

	if !strings.Contains(p1, a2Header) {
		t.Fatalf("blocked commit claim: the prompt must carry the fixed section header: %s", p1)
	}
	if !strings.Contains(p1, a2Refusal) {
		t.Fatalf("blocked commit claim: the refusal must reach the prompt VERBATIM (the runner's own text): %s", p1)
	}
	if !strings.Contains(p1, a2RemedyLine) {
		t.Fatalf("the section must state the two remedies (remove the file or add a .gitignore entry): %s", p1)
	}
	if !strings.HasPrefix(p1, p0) {
		t.Fatalf("the section must be a pure suffix: the no-block prompt must be byte-identical "+
			"as the with-block prompt's prefix:\n"+
			"--- no block ---\n%s\n"+
			"--- with block ---\n%s", p0, p1)
	}
	if iGoal := strings.Index(p1, "GOAL:"); iGoal < 0 || strings.Index(p1, a2Header) < iGoal {
		t.Fatalf("the section must come after the goal, not inside the base prompt: %s", p1)
	}
}

// AC1 negative: nothing but a BLOCKED Implementing COMMIT claim carries the
// section. A success claim, a Planning-phase block, a model-error block
// (no commit was attempted), and a corrupt result.json all leave the prompt
// clean.
func TestA2PromptSectionOnlyForBlockedImplementingCommitClaim(t *testing.T) {
	cases := []struct {
		name string
		res  Result
	}{
		{"success claim", Result{Status: statusSuccess, ObservedPhase: PhaseImplementing,
			HeadCommit: "c435cb17b0eb4ebbe044542d7a2a0e29e0ed8848", Iteration: 1}},
		{"planning-phase block", Result{Status: statusBlocked, ObservedPhase: PhasePlanning,
			VerificationNotes: a2Refusal}},
		{"model-error block (no commit attempted)", Result{Status: statusBlocked, ObservedPhase: PhaseImplementing,
			VerificationNotes: "model request failed: status 500"}},
	}
	for _, tc := range cases {
		ws := t.TempDir()
		if err := writeResult(filepath.Join(ws, resultDirName, resultFileName), tc.res); err != nil {
			t.Fatal(err)
		}
		if p := implementingPrompt(ws, "make the change", planMaxBytes); strings.Contains(p, a2Header) {
			t.Errorf("%s: must not carry the commit-block section: %s", tc.name, p)
		}
	}

	// A corrupt result.json: no section, no panic.
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, resultDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, resultDirName, resultFileName), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if p := implementingPrompt(ws, "make the change", planMaxBytes); strings.Contains(p, a2Header) {
		t.Fatalf("corrupt result.json: must not carry the commit-block section: %s", p)
	}
}

// AC2: the section is a state function of the persisted claim (I160-style,
// not a one-shot): blocked -> the section is present; success (headCommit)
// -> the section is GONE; a later re-block (a different refusal) -> the
// section reappears with the new refusal.
func TestA2PromptSectionClearsOnSuccessAndReappearsOnReblock(t *testing.T) {
	const goal = "make the change"
	ws := t.TempDir()

	a2WriteBlockedClaim(t, ws, a2Refusal)
	if p := implementingPrompt(ws, goal, planMaxBytes); !strings.Contains(p, a2Header) {
		t.Fatalf("precondition: the blocked claim's section must be present: %s", p)
	}

	// The A2 re-run remedies the block: the claim becomes a success WITH a
	// headCommit. The blocker must not leak into later runs.
	if err := writeResult(filepath.Join(ws, resultDirName, resultFileName),
		Result{Status: statusSuccess, ObservedPhase: PhaseImplementing,
			HeadCommit: "c435cb17b0eb4ebbe044542d7a2a0e29e0ed8848", Iteration: 1}); err != nil {
		t.Fatal(err)
	}
	if p := implementingPrompt(ws, goal, planMaxBytes); strings.Contains(p, a2Header) {
		t.Fatalf("a success claim must clear the section (the blocker must not leak into later runs): %s", p)
	}

	// A LATER run blocks again (a new refusal): the section re-introduces
	// itself with the new refusal text.
	reblock := "commit failed: new file big.bin is 2097152 bytes (cap 1048576); " +
		"build artifacts must be gitignored (add a .gitignore entry) or removed before re-running"
	a2WriteBlockedClaim(t, ws, reblock)
	p := implementingPrompt(ws, goal, planMaxBytes)
	if !strings.Contains(p, a2Header) || !strings.Contains(p, reblock) {
		t.Fatalf("a later re-block must re-introduce the section with the new refusal verbatim: %s", p)
	}
}

// AC4 (prompt side): a re-commit-blocked claim ("commit failed: re-commit
// on restart: ...") carries the refusal into the next model run's prompt,
// verbatim under the fixed header.
func TestA2PromptCarriesRecommitRefusal(t *testing.T) {
	const recommit = "commit failed: re-commit on restart: new file round.test is 4365592 bytes (cap 1048576); " +
		"build artifacts must be gitignored (add a .gitignore entry) or removed before re-running"
	ws := t.TempDir()
	a2WriteBlockedClaim(t, ws, recommit)
	p := implementingPrompt(ws, "make the change", planMaxBytes)
	if !strings.Contains(p, a2Header) {
		t.Fatalf("re-commit-blocked claim: the prompt must carry the fixed section header: %s", p)
	}
	if !strings.Contains(p, recommit) {
		t.Fatalf("re-commit-blocked claim: the refusal must reach the prompt verbatim: %s", p)
	}
}

// AC4 (behavior side): the failed re-commit path (the stored Implementing
// success WITHOUT a headCommit) is unchanged in behavior — it emits the
// blocked claim "commit failed: re-commit on restart: ...", no model call,
// no headCommit — and the model run that FOLLOWS that blocked claim (the
// A2 re-run) carries the section with the refusal verbatim.
func TestRestartRecommitRefusalEmitsBlockedClaimAndFeedsPrompt(t *testing.T) {
	fake := testhelper.New(testhelper.ModelResponse{Content: "implement-done"})
	defer fake.Close()
	claimPath, cleanup := s4ClaimPath(t)
	defer cleanup()

	ws := t.TempDir()
	initTestRepo(t, ws)
	writeDesiredPhase(t, ws, PhaseImplementing)
	// The operator's iteration marker (the claim's iteration field must
	// match for the re-emit path to fire).
	if err := os.WriteFile(filepath.Join(ws, resultDirName, iterationFileName), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The oversized byproduct the first run left on the PVC (the run-4
	// shape: 2 MiB > the 1 MiB cap).
	if err := os.WriteFile(filepath.Join(ws, "round.test"), make([]byte, 2*1024*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	// The first run's stored claim: a success WITHOUT a headCommit.
	if err := writeResult(filepath.Join(ws, resultDirName, resultFileName),
		Result{Status: statusSuccess, ObservedPhase: PhaseImplementing, Iteration: 1}); err != nil {
		t.Fatal(err)
	}

	stop := make(chan any)
	cfg := PhaseConfig{Workspace: ws, Goal: "g", BaseURL: fake.URL, Model: "m",
		PollInterval: 5 * time.Millisecond}
	res := PhaseRun(cfg, stop)

	if res.Status != statusBlocked {
		t.Fatalf("restart status = %q, want blocked (the re-commit is refused by the I47 guard)", res.Status)
	}
	if res.HeadCommit != "" {
		t.Fatalf("a refused re-commit must not carry a headCommit: %q", res.HeadCommit)
	}
	if len(fake.Requests) != 0 {
		t.Fatalf("the re-commit path is model-less: got %d model requests, want 0", len(fake.Requests))
	}
	wantNotes := "commit failed: re-commit on restart: new file round.test is 2097152 bytes (cap 1048576); " +
		"build artifacts must be gitignored (add a .gitignore entry) or removed before re-running"
	if res.VerificationNotes != wantNotes {
		t.Fatalf("re-commit blocked claim VerificationNotes =\n  %q\nwant\n  %q "+
			"(the I47 refusal, unchanged in behavior)", res.VerificationNotes, wantNotes)
	}
	if data, err := os.ReadFile(claimPath); err != nil {
		t.Fatalf("the blocked re-commit claim must be written to the termination log: %v", err)
	} else if !strings.Contains(string(data), "blocked") {
		t.Fatalf("termination claim = %s, want the blocked status", string(data))
	}

	// The model run that FOLLOWS this blocked claim (the A2 re-run) carries
	// the section with the re-commit refusal verbatim.
	p := implementingPrompt(ws, "g", planMaxBytes)
	if !strings.Contains(p, a2Header) || !strings.Contains(p, wantNotes) {
		t.Fatalf("the A2 re-run's prompt must carry the re-commit refusal verbatim under the fixed header: %s", p)
	}
}
