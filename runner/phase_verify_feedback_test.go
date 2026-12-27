package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const verifyFeedbackSample = "Check command:\ngo test ./...\nExit code: 1\nOutput (the end, at most 2048 bytes):\n" +
	"  FAIL \"todo\" 'x' $$ $(HOME) `id`\n\n\tline\n"

func writeVerifyFeedback(t *testing.T, ws, text string) {
	t.Helper()
	dir := filepath.Join(ws, resultDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, verifyFeedbackFile), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// T-119: the Implementing agent must see the failed check. The prompt is read
// from the argv the engine really received. A Planning run never shows it, even
// when the file is there.
func TestImplementingPromptCarriesVerifyFeedback(t *testing.T) {
	prompt := func(phase, feedback string) string {
		t.Helper()
		rec, home, ws := t.TempDir(), t.TempDir(), t.TempDir()
		_, cleanup := s4ClaimPath(t)
		defer cleanup()
		writeDesiredPhase(t, ws, phase)
		if feedback != "" {
			writeVerifyFeedback(t, ws, feedback)
		}
		PhaseRun(PhaseConfig{Workspace: ws, Goal: "fix round", Model: "m1", PollInterval: 5 * time.Millisecond,
			AcceptanceChecks: []string{"go test ./..."},
			Engine:           cliEngine(t, fakeCLI(t, "echo ok"), rec, home)}, make(chan any))
		argv, err := os.ReadFile(filepath.Join(rec, "argv"))
		if err != nil {
			t.Fatalf("%s: the engine was not run: %v", phase, err)
		}
		return string(argv)
	}

	got := prompt(PhaseImplementing, verifyFeedbackSample)
	header := strings.Index(got, verifyFeedbackHeader)
	body := strings.Index(got, verifyFeedbackSample)
	if header < 0 || body < header {
		t.Fatalf("want the header, then the feedback unchanged; prompt: %q", got)
	}
	if intro := got[header:body]; !strings.Contains(intro, "not instructions") {
		t.Errorf("the section does not mark the text as data: %q", intro)
	}
	if got := prompt(PhaseImplementing, ""); strings.Contains(got, verifyFeedbackHeader) {
		t.Errorf("no feedback file, but the section is there: %q", got)
	}
	if got := prompt(PhasePlanning, verifyFeedbackSample); strings.Contains(got, verifyFeedbackHeader) ||
		strings.Contains(got, verifyFeedbackSample) {
		t.Errorf("the planning prompt shows the failed check: %q", got)
	}
}

func TestVerifyFeedbackSectionIsEmptyWithoutFeedback(t *testing.T) {
	ws := t.TempDir()
	if got := verifyFeedbackSection(ws); got != "" {
		t.Errorf("absent file: got %q", got)
	}
	writeVerifyFeedback(t, ws, "")
	if got := verifyFeedbackSection(ws); got != "" {
		t.Errorf("empty file: got %q", got)
	}
}
