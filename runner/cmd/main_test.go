package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/papawattu/coxswain/runner"
)

func TestParseModelTimeout(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"":      0,
		"90s":   90 * time.Second,
		"45":    45 * time.Second,
		" 2m ":  2 * time.Minute,
		"0":     0,
		"-5s":   0,
		"bogus": 0,
	} {
		if got := parseModelTimeout(in); got != want {
			t.Errorf("parseModelTimeout(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestEntrypointHonoursModelTimeout (F46): the built runner binary, given
// COX_MODEL_TIMEOUT=1s and a model that never answers, abandons the first
// request at ~1s and retries (2s backoff), so a second request arrives well
// inside 10s. With the env ignored the default is 120s and no second request
// ever arrives in the window.
func TestEntrypointHonoursModelTimeout(t *testing.T) {
	var mu sync.Mutex
	var arrivals []time.Time
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		arrivals = append(arrivals, time.Now())
		mu.Unlock()
		select { // never answer; return when the client gives up
		case <-r.Context().Done():
		case <-done:
		case <-time.After(60 * time.Second):
		}
	}))
	defer srv.Close()
	defer close(done) // runs before srv.Close: release any parked handler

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
		"COX_WORKSPACE="+ws, "COX_MODEL_TIMEOUT=1s")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() }()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(arrivals)
		mu.Unlock()
		if n >= 2 {
			mu.Lock()
			gap := arrivals[1].Sub(arrivals[0])
			mu.Unlock()
			if gap > 8*time.Second {
				t.Fatalf("second attempt after %v; the 1s timeout was not applied", gap)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("no second model request within 10s: COX_MODEL_TIMEOUT=1s was not applied (default is 120s)")
}

func TestParseShellTimeout(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"":      0,
		"300s":  300 * time.Second,
		"45":    45 * time.Second,
		"0":     0,
		"-5s":   0,
		"bogus": 0,
	} {
		if got := parseShellTimeout(in); got != want {
			t.Errorf("parseShellTimeout(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestEntrypointHonoursShellTimeout (T-133): the built runner binary, given
// COX_SHELL_TIMEOUT=1s and a model that asks for a 30-second command, sends
// the time-limit line in its next request. With the env ignored the command
// runs its full 30 seconds and the line never appears.
func TestEntrypointHonoursShellTimeout(t *testing.T) {
	bodies := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		bodies <- string(body)
		w.Header().Set("Content-Type", "application/json")
		reply := `{"choices":[{"message":{"role":"assistant","content":"plan"}}]}`
		if !strings.Contains(string(body), `"role":"tool"`) {
			reply = `{"choices":[{"message":{"role":"assistant","content":"",
				"tool_calls":[{"id":"c1","type":"function",
				"function":{"name":"shell","arguments":"{\"command\":\"sleep 30\"}"}}]}}]}`
		}
		if _, err := fmt.Fprint(w, reply); err != nil {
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
	cmd := exec.Command(bin, "-termination-log", filepath.Join(ws, "claim"))
	cmd.Env = append(os.Environ(), "COX_GOAL=g", "COX_MODEL_BASE_URL="+srv.URL,
		"COX_WORKSPACE="+ws, "COX_SHELL_TIMEOUT=1s")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() }()

	const want = "The runner stopped this command at its time limit of 1 seconds."
	deadline := time.After(15 * time.Second)
	for {
		select {
		case body := <-bodies:
			if strings.Contains(body, `"role":"tool"`) {
				if !strings.Contains(body, want) {
					t.Fatalf("the request after the command has no %q:\n%s", want, body)
				}
				return
			}
		case <-deadline:
			t.Fatal("no request with a tool result within 15s: COX_SHELL_TIMEOUT=1s was not applied (default is 300s)")
		}
	}
}

// TestParseCOXMaxSteps (T-28): a positive number of model rounds; 0 (use
// the runner default) for absent, invalid or non-positive input.
func TestParseCOXMaxSteps(t *testing.T) {
	for in, want := range map[string]int{
		"":      0,
		"100":   100,
		" 25 ":  25,
		"0":     0,
		"-3":    0,
		"bogus": 0,
		"1e3":   0,
	} {
		if got := parseCOXMaxSteps(in); got != want {
			t.Errorf("parseCOXMaxSteps(%q) = %d, want %d", in, got, want)
		}
	}
}

// TestEntrypointHonoursMaxSteps (T-28): the built runner binary, given
// COX_MAX_STEPS=1 and a model that keeps tool-calling, makes exactly ONE
// model request and exits 1 (blocked, "maxSteps reached without a final
// answer"). With the env ignored the default is 25 and the runner would
// make 25 requests before blocking.
func TestEntrypointHonoursMaxSteps(t *testing.T) {
	var mu sync.Mutex
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		// Always a tool call: the model never gives a final answer, so the
		// run ends at the step cap, not at a plain answer.
		if _, err := fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"",
			"tool_calls":[{"id":"c1","type":"function",
			"function":{"name":"shell","arguments":"{\"command\":\"echo 1\"}"}}]}}}]}`); err != nil {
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
		"COX_WORKSPACE="+ws, "COX_MAX_STEPS=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	doneErr := make(chan error, 1)
	go func() { doneErr <- cmd.Wait() }()
	select {
	case err := <-doneErr:
		if err == nil || !cmd.ProcessState.Exited() || cmd.ProcessState.ExitCode() != 1 {
			t.Fatalf("runner exited %v; want exit 1 (blocked at the 1-step cap)", err)
		}
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("runner did not exit within 30s with a 1-step cap")
	}
	mu.Lock()
	got := requests
	mu.Unlock()
	if got != 1 {
		t.Fatalf("model requests = %d, want 1 (COX_MAX_STEPS=1)", got)
	}
}

// Agent adapters: an image without an engine spec is the reference runner
// (the built-in engine); a spec that exists but does not load is fatal, never
// a silent fallback to the built-in engine.
func TestLoadEngine(t *testing.T) {
	dir := t.TempDir()
	if e, name, err := loadEngine(filepath.Join(dir, "absent.json")); err != nil || e != nil || name != "builtin" {
		t.Fatalf("absent spec = (%v, %q, %v); want the built-in engine", e, name, err)
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"name":"pi"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadEngine(bad); err == nil {
		t.Fatal("a spec with no command must be an error, not the built-in engine")
	}
	good := filepath.Join(dir, "good.json")
	if err := os.WriteFile(good, []byte(`{"name":"pi","command":["sh","-c","true"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	e, name, err := loadEngine(good)
	if _, ok := e.(runner.CLIEngine); err != nil || !ok || name != "pi" {
		t.Fatalf("good spec = (%T, %q, %v); want the CLI engine named pi", e, name, err)
	}
}

func TestSelftestFailsWhenTheCLIIsMissing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	missing := runner.CLIEngine{Spec: runner.EngineSpec{Name: "x", Command: []string{"no-such-agent-cli"}}}
	if code := runSelftest(missing, "x"); code != 1 {
		t.Fatalf("selftest with a missing CLI = %d, want 1", code)
	}
	present := runner.CLIEngine{Spec: runner.EngineSpec{Name: "x", Command: []string{"sh"}}}
	if code := runSelftest(present, "x"); code != 0 {
		t.Fatalf("selftest with sh on PATH and a writable HOME = %d, want 0", code)
	}
}
