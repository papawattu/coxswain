package main

import (
	"bufio"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/papawattu/coxswain/runner"
)

// proofRun is one run of the built runner. The proof files of the operator do not
// exist here, so a proof is never reached.
type proofRun struct {
	bin, workspace, claim string
	requests              atomic.Int32
	env                   []string
}

func newProofRun(t *testing.T) *proofRun {
	t.Helper()
	if _, err := os.Stat("/coxswain-proof"); !os.IsNotExist(err) {
		t.Skipf("/coxswain-proof exists here (%v)", err)
	}
	r := &proofRun{bin: filepath.Join(t.TempDir(), "runner"), workspace: t.TempDir()}
	r.claim = filepath.Join(r.workspace, "claim")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		r.requests.Add(1)
		http.Error(w, "no", http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	if out, err := exec.Command("go", "build", "-o", r.bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(r.workspace, ".coxswain"), 0o755); err != nil {
		t.Fatal(err)
	}
	phase := filepath.Join(r.workspace, ".coxswain", "desired-phase")
	if err := os.WriteFile(phase, []byte(runner.PhasePlanning), 0o644); err != nil {
		t.Fatal(err)
	}
	r.env = append(os.Environ(), "COX_GOAL=g", "COX_MODEL_BASE_URL="+srv.URL, "COX_WORKSPACE="+r.workspace)
	return r
}

// run returns the exit code and the output.
func (r *proofRun) run(t *testing.T, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(r.bin, append([]string{"-termination-log", r.claim}, args...)...)
	cmd.Env = r.env
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), string(out)
}

// engineSpec writes an engine spec whose harness runs the shell command.
func engineSpec(t *testing.T, command string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "engine.json")
	spec := `{"name":"fake","command":["/bin/sh","-c","` + command + `"]}`
	if err := os.WriteFile(path, []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestNoProofNoStart (ADR-0017): without a proof the runner ends with its own exit
// code. It starts no harness, sends no model request and writes no claim.
func TestNoProofNoStart(t *testing.T) {
	r := newProofRun(t)
	started := filepath.Join(t.TempDir(), "started")
	for _, engine := range []string{engineSpec(t, "touch "+started), filepath.Join(t.TempDir(), "absent.json")} {
		code, out := r.run(t, "-engine-spec", engine, "-prove-enforcement=exec,files", "-prove-enforcement-timeout=200ms")
		if code != runner.ExitNoEnforcementProof {
			t.Errorf("exit code %d, want %d:\n%s", code, runner.ExitNoEnforcementProof, out)
		}
		msg, err := os.ReadFile(r.claim)
		if err != nil || !strings.Contains(string(msg), "no proof within 200ms") {
			t.Errorf("termination message %q (%v)", msg, err)
		}
	}
	if _, err := os.Stat(started); !os.IsNotExist(err) {
		t.Errorf("the harness started without a proof (%v)", err)
	}
	if n := r.requests.Load(); n != 0 {
		t.Errorf("%d model requests without a proof", n)
	}
	if _, err := os.Stat(filepath.Join(r.workspace, ".coxswain", "result.json")); !os.IsNotExist(err) {
		t.Errorf("a phase result without a proof (%v)", err)
	}
}

// TestProofIsTheFirstStep: the proof comes before the runner reads the engine spec
// and its environment. Both are wrong here, and each of them ends the runner with
// another exit code.
func TestProofIsTheFirstStep(t *testing.T) {
	r := newProofRun(t)
	bad := filepath.Join(t.TempDir(), "engine.json")
	if err := os.WriteFile(bad, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.env = []string{"PATH=" + os.Getenv("PATH")}
	if code, out := r.run(t, "-engine-spec", bad); code != 1 {
		t.Fatalf("exit code %d without the flag, want 1:\n%s", code, out)
	}
	for _, extra := range []string{"-max-steps=1", "-selftest"} {
		code, out := r.run(t, "-engine-spec", bad, extra, "-prove-enforcement=files", "-prove-enforcement-timeout=1ms")
		if code != runner.ExitNoEnforcementProof {
			t.Errorf("%s: exit code %d, want %d:\n%s", extra, code, runner.ExitNoEnforcementProof, out)
		}
	}
}

// TestProofFlagErrors: a value that the runner does not know ends it with the exit
// code of a flag error, and nothing starts.
func TestProofFlagErrors(t *testing.T) {
	r := newProofRun(t)
	for _, args := range [][]string{
		{"-prove-enforcement="}, {"-prove-enforcement=network"}, {"-prove-enforcement=exec,network"},
		{"-prove-enforcement=exec", "-prove-enforcement-timeout=0"},
		{"-prove-enforcement=exec", "-prove-enforcement-timeout=-1s"},
		{"-prove-enforcement=exec", "-prove-enforcement-timeout=soon"},
	} {
		if code, out := r.run(t, args...); code != 2 || !strings.Contains(out, "prove-enforcement") {
			t.Errorf("%q: exit code %d, want 2:\n%s", args, code, out)
		}
	}
	if n := r.requests.Load(); n != 0 {
		t.Errorf("%d model requests", n)
	}
}

// TestHarnessCannotEndWithTheProofCode: the exit code of a harness is not the exit
// code of the runner, so a harness cannot look like a missing proof.
func TestHarnessCannotEndWithTheProofCode(t *testing.T) {
	r := newProofRun(t)
	code, out := r.run(t, "-engine-spec", engineSpec(t, "exit 75"))
	if code != 1 || !strings.Contains(out, "exit 75") {
		t.Errorf("exit code %d, want 1 and the harness's code in the log:\n%s", code, out)
	}
}

// TestStopDuringTheProof: a deleted pod must not look like a missing proof or like
// a failure. The runner ends with 0 and writes nothing, as it does when it is
// stopped before a phase.
func TestStopDuringTheProof(t *testing.T) {
	r := newProofRun(t)
	cmd := exec.Command(r.bin, "-termination-log", r.claim, "-prove-enforcement=exec", "-prove-enforcement-timeout=60s")
	cmd.Env = r.env
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The runner handles the signal before it logs that it waits.
	lines := bufio.NewScanner(stderr)
	if !lines.Scan() || !strings.Contains(lines.Text(), "waiting up to 1m0s") {
		t.Errorf("first line %q (%v), want that the runner waits", lines.Text(), lines.Err())
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	var rest strings.Builder
	for lines.Scan() {
		rest.WriteString(lines.Text() + "\n")
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("the stopped runner ended with %v:\n%s", err, rest.String())
	}
	if _, err := os.Stat(r.claim); !os.IsNotExist(err) {
		t.Errorf("a termination message after a stop (%v)", err)
	}
	if n := r.requests.Load(); n != 0 {
		t.Errorf("%d model requests", n)
	}
}
