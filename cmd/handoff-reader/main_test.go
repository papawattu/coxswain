package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/papawattu/coxswain/pkg/handoff"
)

func TestRunWritesTheReport(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report.json")
	t.Setenv("COX_WORKSPACE", t.TempDir())
	t.Setenv("COX_HANDOFF_REPORT_PATH", report)
	if code := run(); code != 0 {
		t.Fatalf("a missing handoff is a report, not a failure: exit %d", code)
	}
	line, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := handoff.ParseReport(string(line)); err != nil || r.Status != handoff.StatusMissing {
		t.Errorf("report = %+v, %v", r, err)
	}
}

func TestRunFailsWithoutAReport(t *testing.T) {
	t.Setenv("COX_WORKSPACE", t.TempDir())
	t.Setenv("COX_HANDOFF_REPORT_PATH", filepath.Join(t.TempDir(), "gone", "report.json"))
	if code := run(); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	t.Setenv("COX_HANDOFF_REPORT_PATH", "")
	if code := run(); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
}
