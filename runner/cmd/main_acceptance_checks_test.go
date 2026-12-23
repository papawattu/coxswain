package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The real entrypoint must carry COX_ACCEPTANCE_CHECK_<i> into the model
// request, and stop at the first missing number.
func TestEntrypointSendsAcceptanceChecksToTheModel(t *testing.T) {
	var mu sync.Mutex
	var bodies strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies.Write(body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"the plan"}}]}`)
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
	cmd.Env = append(os.Environ(), "COX_GOAL=g", "COX_MODEL_BASE_URL="+srv.URL, "COX_WORKSPACE="+ws,
		"COX_ACCEPTANCE_CHECK_0=check-zero", "COX_ACCEPTANCE_CHECK_1=check-one", "COX_ACCEPTANCE_CHECK_3=check-three")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("runner: %v\n%s", err, out)
	}
	mu.Lock()
	defer mu.Unlock()
	got := bodies.String()
	if !strings.Contains(got, "check-zero") || !strings.Contains(got, "check-one") ||
		strings.Contains(got, "check-three") {
		t.Fatalf("model request must list checks 0 and 1 and stop at the gap; got %s", got)
	}
}
