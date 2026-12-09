package main

// T-29: the PLAN.md cap (runner default 16 KiB) is a per-Loop knob via
// COX_PLAN_MAX_BYTES (spec.loop.planMaxBytes, the F46/T-28 COX_* pattern),
// and a cut plan is visible: the entrypoint writes the marker into PLAN.md.
// The parse is fail-fast (architect ruling on T-29): an out-of-range or
// non-numeric value aborts the runner at startup — no silent clamp, no
// silent fallback to the default.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseCOXPlanMaxBytes(t *testing.T) {
	cases := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{"", 0, false},          // absent: the runner default stands
		{"1024", 1024, false},   // at the minimum
		{"16384", 16384, false}, // the default
		{"65536", 65536, false}, // at the maximum
		{"abc", 0, true},        // non-numeric: configuration error
		{"512x", 0, true},       // trailing garbage: configuration error
		{"1023", 0, true},       // under the 1024 floor: configuration error
		{"65537", 0, true},      // over the 65536 ceiling: configuration error
		{"0", 0, true},          // an explicit 0 is out of range (only the ABSENT env keeps the default)
		{"-8", 0, true},         // negative: configuration error
	}
	for _, tc := range cases {
		got, err := parseCOXPlanMaxBytes(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("parseCOXPlanMaxBytes(%q) error = %v, wantErr %v", tc.in, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && got != tc.want {
			t.Errorf("parseCOXPlanMaxBytes(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// The end-to-end seam: COX_PLAN_MAX_BYTES bounds the PLAN.md write, and a
// cut plan ends with the visible marker. 2048 is in the accepted range and
// any real plan overruns it (deterministic, per the architect's kind-proof
// spec).
func TestEntrypointHonoursPlanMaxBytes(t *testing.T) {
	var mu sync.Mutex
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		body, err := json.Marshal(struct {
			Choices []struct {
				Message struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}{Choices: []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		}{{Message: struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}{Role: "assistant", Content: longPlanAnswer}}}})
		if err != nil {
			t.Errorf("marshal model response: %v", err)
		}
		if _, err := fmt.Fprint(w, string(body)); err != nil {
			t.Errorf("write model response: %v", err)
		}
	}))
	defer srv.Close()

	bin := filepath.Join(t.TempDir(), "runner")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".coxswain"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".coxswain", "desired-phase"), []byte("Planning"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-termination-log", filepath.Join(t.TempDir(), "claim.json"))
	cmd.Env = append(os.Environ(), "COX_GOAL=g", "COX_MODEL_BASE_URL="+srv.URL,
		"COX_WORKSPACE="+ws, "COX_PLAN_MAX_BYTES=2048")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	doneErr := make(chan error, 1)
	go func() { doneErr <- cmd.Wait() }()
	select {
	case err := <-doneErr:
		if err != nil || !cmd.ProcessState.Exited() || cmd.ProcessState.ExitCode() != 0 {
			t.Fatalf("runner exited %v; want exit 0 (the plan completed, truncated)", err)
		}
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("runner did not exit within 60s")
	}
	mu.Lock()
	got := requests
	mu.Unlock()
	if got != 1 {
		t.Fatalf("model requests = %d, want 1 (one final answer)", got)
	}
	plan, err := os.ReadFile(filepath.Join(ws, ".coxswain", "PLAN.md"))
	if err != nil {
		t.Fatalf("PLAN.md not written: %v", err)
	}
	// longPlanAnswer is ASCII: the 2048-byte cut is a plain 2048-rune prefix.
	want := longPlanAnswer[:2048] + "\n(truncated: the plan exceeded the 2048-byte cap)"
	if string(plan) != want {
		t.Fatalf("PLAN.md = %d bytes (tail %q); want the 2048-byte cut plus the marker (total %d)",
			len(plan), planTail(plan), len(want))
	}
}

// Fail-fast: a value under the 1024 floor aborts the runner at startup with
// a clear message (no silent clamp, no silent fallback to the default).
func TestEntrypointFailsOnOutOfRangePlanMaxBytes(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "runner")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".coxswain"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".coxswain", "desired-phase"), []byte("Planning"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin)
	// A dummy COX_MODEL_BASE_URL: the required-env check runs before the
	// plan-cap parse; the parse aborts at startup, long before any model
	// call is attempted.
	cmd.Env = append(os.Environ(), "COX_GOAL=g", "COX_MODEL_BASE_URL=http://127.0.0.1:1",
		"COX_WORKSPACE="+ws, "COX_PLAN_MAX_BYTES=1023")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("runner exited 0 with COX_PLAN_MAX_BYTES=1023; it must fail at startup (out of range)")
	}
	if !strings.Contains(string(out), "out of range") {
		t.Fatalf("startup failure output does not name the range: %s", out)
	}
	if _, err := os.Stat(filepath.Join(ws, ".coxswain", "PLAN.md")); !os.IsNotExist(err) {
		t.Fatalf("the failing run must not write a PLAN.md (the runner aborted before the phase ran): %v", err)
	}
}

// longPlanAnswer is a > 2048-byte ASCII final answer (the 2048-byte cut
// lands mid-word, exactly like the observed production truncation).
var longPlanAnswer = "step 1: " + strings.Repeat("a", 800) + " detail " + strings.Repeat("b", 800) +
	"\nstep 2: " + strings.Repeat("c", 800) + " detail " + strings.Repeat("d", 800) +
	"\nstep 3: " + strings.Repeat("e", 800) + " detail " + strings.Repeat("f", 800)

func planTail(b []byte) string {
	if len(b) <= 60 {
		return string(b)
	}
	return string(b[len(b)-60:])
}
