package runner

// T-29: PLAN.md is cut at the cap by the runner with no marker, so a long
// plan can reach approval with its end missing. The fix: (1) a cut PLAN.md
// ends with a visible truncation marker (the deliver-Job PR-body precedent),
// (2) the cap is configurable (Config.PlanMaxBytes, COX_PLAN_MAX_BYTES) and
// the implementing prompt's embedded plan follows the CONFIGURED cap, not
// the hardcoded 4 KiB, and (3) a planning claim carries planTruncated so the
// operator can surface a PlanTruncated condition.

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

// planTruncatedMarker must match the deliver-Job precedent
// (internal/controller/loop_deliver_job.go: "(truncated: the plan exceeded
// the %d-byte cap)") so the two truncation surfaces read identically.
const planTruncatedMarker = "(truncated: the plan exceeded the %d-byte cap)"

func TestWritePlanAppendsTruncationMarker(t *testing.T) {
	ws := t.TempDir()
	long := strings.Repeat("x", 10000)
	if !writePlan(ws, long, 4096) {
		t.Fatal("writePlan: want wasTruncated=true (the answer exceeds the cap)")
	}
	plan, err := os.ReadFile(filepath.Join(ws, resultDirName, planFileName))
	if err != nil {
		t.Fatalf("PLAN.md not written: %v", err)
	}
	want := cutBytePrefix(long, 4096) + "\n" + fmt.Sprintf(planTruncatedMarker, 4096)
	if string(plan) != want {
		t.Fatalf("PLAN.md = %d bytes ending %q; want the %d-byte cut plus the marker %q",
			len(plan), tail(plan), len(want), fmt.Sprintf(planTruncatedMarker, 4096))
	}
}

func TestWritePlanNoMarkerUnderCap(t *testing.T) {
	ws := t.TempDir()
	if writePlan(ws, "a short plan", 4096) {
		t.Fatal("writePlan: want wasTruncated=false (the answer fits the cap)")
	}
	plan, err := os.ReadFile(filepath.Join(ws, resultDirName, planFileName))
	if err != nil {
		t.Fatalf("PLAN.md not written: %v", err)
	}
	if string(plan) != "a short plan" {
		t.Fatalf("PLAN.md = %q; want the answer verbatim (no cut, no marker)", string(plan))
	}
}

// The implementing prompt embeds the PLAN.md cut at the CONFIGURED cap
// (previously a hardcoded planMaxBytes): a raised cap must let the full plan
// through, and the default cap must still bound it.
func TestImplementingPromptFollowsConfiguredCap(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, resultDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("p", 8192)
	if err := os.WriteFile(filepath.Join(ws, resultDirName, planFileName), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}

	atDefault := implementingPrompt(ws, "g", planMaxBytes)
	if strings.Contains(atDefault, big) {
		t.Fatalf("implementingPrompt at the default cap embeds the full 8 KiB plan; it must be cut to %d bytes", planMaxBytes)
	}
	if !strings.Contains(atDefault, strings.Repeat("p", planMaxBytes)) {
		t.Fatalf("implementingPrompt at the default cap is missing the %d-byte plan prefix", planMaxBytes)
	}

	atRaised := implementingPrompt(ws, "g", 16384)
	if !strings.Contains(atRaised, big) {
		t.Fatal("implementingPrompt at the raised cap must embed the full plan (the cap is configurable)")
	}
}

// A planning run whose answer exceeds the cap writes the marker AND carries
// planTruncated on the claim (the operator's channel for the condition).
func TestPlanningClaimCarriesPlanTruncated(t *testing.T) {
	long := strings.Repeat("x", 10000)
	fake := testhelper.New(testhelper.ModelResponse{Content: long})
	defer fake.Close()
	claimPath, cleanup := s4ClaimPath(t)
	defer cleanup()

	ws := t.TempDir()
	writeDesiredPhase(t, ws, PhasePlanning)
	res := PhaseRun(PhaseConfig{Workspace: ws, Goal: "g", BaseURL: fake.URL, Model: "m",
		PollInterval: 5 * time.Millisecond}, make(chan any))
	if res.Status != statusSuccess {
		t.Fatalf("status = %q, want %q (notes: %s)", res.Status, statusSuccess, res.VerificationNotes)
	}
	if !res.PlanTruncated {
		t.Fatal("res.PlanTruncated = false; the 10 KiB answer exceeds the 4 KiB default cap")
	}
	plan, err := os.ReadFile(filepath.Join(ws, resultDirName, planFileName))
	if err != nil {
		t.Fatalf("PLAN.md not written: %v", err)
	}
	if !strings.HasSuffix(string(plan), fmt.Sprintf(planTruncatedMarker, planMaxBytes)) {
		t.Fatalf("PLAN.md does not end with the truncation marker; tail: %q", tail(plan))
	}
	var claim map[string]any
	data, err := os.ReadFile(claimPath)
	if err != nil {
		t.Fatalf("claim not written: %v", err)
	}
	if err := json.Unmarshal(data, &claim); err != nil {
		t.Fatalf("claim is not JSON: %v", err)
	}
	if claim["planTruncated"] != true {
		t.Fatalf("claim planTruncated = %v; want true (the operator's channel)", claim["planTruncated"])
	}
}

// A planning run whose answer fits the cap writes no marker and omits the
// key entirely (omitempty: absent reads as false, like planChanged).
func TestPlanningClaimOmitsPlanTruncatedWhenUncut(t *testing.T) {
	fake := testhelper.New(testhelper.ModelResponse{Content: "a short plan"})
	defer fake.Close()
	claimPath, cleanup := s4ClaimPath(t)
	defer cleanup()

	ws := t.TempDir()
	writeDesiredPhase(t, ws, PhasePlanning)
	res := PhaseRun(PhaseConfig{Workspace: ws, Goal: "g", BaseURL: fake.URL, Model: "m",
		PollInterval: 5 * time.Millisecond}, make(chan any))
	if res.Status != statusSuccess {
		t.Fatalf("status = %q, want %q (notes: %s)", res.Status, statusSuccess, res.VerificationNotes)
	}
	if res.PlanTruncated {
		t.Fatal("res.PlanTruncated = true; a 12-byte plan fits the cap")
	}
	plan, err := os.ReadFile(filepath.Join(ws, resultDirName, planFileName))
	if err != nil {
		t.Fatalf("PLAN.md not written: %v", err)
	}
	if strings.Contains(string(plan), "truncated") {
		t.Fatalf("PLAN.md carries a marker for an uncut plan: %q", string(plan))
	}
	var claim map[string]any
	data, err := os.ReadFile(claimPath)
	if err != nil {
		t.Fatalf("claim not written: %v", err)
	}
	if err := json.Unmarshal(data, &claim); err != nil {
		t.Fatalf("claim is not JSON: %v", err)
	}
	if _, ok := claim["planTruncated"]; ok {
		t.Fatalf("claim carries planTruncated for an uncut plan: %s", data)
	}
}

// tail returns the last up-to-60 bytes of b for diagnostics.
func tail(b []byte) string {
	if len(b) <= 60 {
		return string(b)
	}
	return string(b[len(b)-60:])
}
