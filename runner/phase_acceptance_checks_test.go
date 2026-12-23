package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Both agent phases must be told what verify will run. The prompt is read from
// the argv the engine really received, so dropping the section from either
// phase's PhaseRun call fails here.
func TestPhasePromptsListAcceptanceChecks(t *testing.T) {
	const want = "1.\n    go test ./...\n2.\n    set -e\n    make lint\n"
	checks := []string{"go test ./...", "set -e\nmake lint"}
	for _, phase := range []string{PhasePlanning, PhaseImplementing} {
		for _, withChecks := range []bool{true, false} {
			rec, home, ws := t.TempDir(), t.TempDir(), t.TempDir()
			_, cleanup := s4ClaimPath(t)
			writeDesiredPhase(t, ws, phase)
			cfg := PhaseConfig{Workspace: ws, Goal: "fix round", Model: "m1", PollInterval: 5 * time.Millisecond,
				Engine: cliEngine(t, fakeCLI(t, "echo ok"), rec, home)}
			if withChecks {
				cfg.AcceptanceChecks = checks
			}
			PhaseRun(cfg, make(chan any))
			cleanup()
			argv, err := os.ReadFile(filepath.Join(rec, "argv"))
			if err != nil {
				t.Fatalf("%s: the engine was not run: %v", phase, err)
			}
			if !strings.Contains(string(argv), "fix round") {
				t.Fatalf("%s: the recorded prompt has no goal: %q", phase, argv)
			}
			if got := strings.Contains(string(argv), want); got != withChecks {
				t.Errorf("%s: checks listed = %v, want %v; prompt: %q", phase, got, withChecks, argv)
			}
			if got := strings.Contains(string(argv), "ACCEPTANCE CHECKS"); got != withChecks {
				t.Errorf("%s: section present = %v, want %v", phase, got, withChecks)
			}
		}
	}
}
