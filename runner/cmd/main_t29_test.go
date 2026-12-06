package main

// T-29: the PLAN.md cap (runner default 4 KiB) is a per-Loop knob via
// COX_PLAN_MAX_BYTES (spec.loop.planMaxBytes, the F46/T-28 COX_* pattern),
// and a cut plan is visible: the entrypoint writes the marker into PLAN.md
// and the planTruncated claim field (the claim is covered by the PhaseRun
// test in the runner package; here the seam is PLAN.md + exit code).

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
		in   string
		want int
	}{
		{"", 0},        // absent: the runner default stands
		{"4096", 4096}, // a valid cap
		{"16384", 16384},
		{"abc", 0},       // invalid: ignore, keep the default
		{"-8", 0},        // negative: ignore, keep the default
		{"0", 0},         // zero: ignore, keep the default
		{"16385", 16385}, // the runner accepts any positive value; the CRD bounds the operator's spec value
		{"65536", 65536}, // a hand-run pod with a bespoke cap
	}
	for _, tc := range cases {
		if got := parseCOXPlanMaxBytes(tc.in); got != tc.want {
			t.Errorf("parseCOXPlanMaxBytes(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// The end-to-end seam: COX_PLAN_MAX_BYTES bounds the PLAN.md write, and a
// cut plan ends with the visible marker.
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
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "COX_GOAL=g", "COX_MODEL_BASE_URL="+srv.URL,
		"COX_WORKSPACE="+ws, "COX_PLAN_MAX_BYTES=512")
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
	// longPlanAnswer is ASCII: the 512-byte cut is a plain 512-rune prefix.
	want := longPlanAnswer[:512] + "\n(truncated: the plan exceeded the 512-byte cap)"
	if string(plan) != want {
		t.Fatalf("PLAN.md = %d bytes (tail %q); want the 512-byte cut plus the marker (total %d)",
			len(plan), planTail(plan), len(want))
	}
}

// longPlanAnswer is a > 512-byte ASCII final answer (the 512-byte cut lands
// mid-word, exactly like the observed production truncation).
var longPlanAnswer = "step 1: " + strings.Repeat("a", 100) + " detail " + strings.Repeat("b", 100) +
	"\nstep 2: " + strings.Repeat("c", 100) + " detail " + strings.Repeat("d", 100) +
	"\nstep 3: " + strings.Repeat("e", 100) + " detail " + strings.Repeat("f", 100)

func planTail(b []byte) string {
	if len(b) <= 60 {
		return string(b)
	}
	return string(b[len(b)-60:])
}
