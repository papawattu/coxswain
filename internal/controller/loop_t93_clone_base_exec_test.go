// Copyright 2026 papawattu.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// T-93 (AC1): the trusted verify clone-base base fetch is retried on a transient
// connection failure (the egress proxy is deleted/recreated when its spec drifts,
// or a network fence drops the fetch) and the git stderr is written to the
// container termination message (the verify pod's /tmp/termination.log, injected
// as TERMINATION_MESSAGE_PATH) so a clone-base exit 128 is diagnosable after the
// pod is deleted (the T-89 cox-t28-step-limit case). A non-connection failure
// (a terminal git error) fails fast — its stderr is surfaced the same way, but
// it is not looped on as if transient.
//
// These are the AGENTS execution tests: each runs the REAL generated clone-base
// script with sh, with a logging stub for `git` on PATH. The stub intercepts
// the `fetch` (logging each call and, when T93_FETCH_ERR is set, injecting a
// controlled failure instead of dialing a remote) and delegates every other
// command to the real git. The script's pod paths (/verify -> a temp clone dir)
// are substituted, and TERMINATION_MESSAGE_PATH is pointed at a temp file (the
// test does not run as root, so the pod's /tmp/termination.log is not used).

// t93GitShim is a PATH dir with a stub `git` and its fetch-call log.
type t93GitShim struct {
	dir, fetchLog, realGit string
}

func newT93GitShim(t *testing.T) t93GitShim {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("sh execution test")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not on PATH (the execution test needs the real git): %v", err)
	}
	dir := t.TempDir()
	stub := `#!/bin/sh
is_fetch=0
for a in "$@"; do
  if [ "$a" = "fetch" ]; then is_fetch=1; fi
done
if [ "$is_fetch" = "1" ]; then
  if [ -n "$T93_FETCH_LOG" ]; then echo "fetch $*" >> "$T93_FETCH_LOG"; fi
  if [ -n "$T93_FETCH_ERR" ]; then
    printf '%s\n' "$T93_FETCH_ERR" >&2
    exit "${T93_FETCH_RC:-128}"
  fi
fi
exec "$T93_REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(stub), 0o755); err != nil { //nolint:gosec // a test shim
		t.Fatal(err)
	}
	return t93GitShim{dir: dir, fetchLog: filepath.Join(dir, "fetch.log"), realGit: realGit}
}

// env returns the process env with the stub dir first on PATH, the real git path
// (T93_REAL_GIT), the fetch log (T93_FETCH_LOG), and the given T93_* controls
// (T93_FETCH_ERR, T93_RETRY_MAX, T93_RETRY_DELAY, ...).
func (s t93GitShim) env(extra ...string) []string {
	base := make([]string, 0, 3+len(extra))
	base = append(base,
		"PATH="+s.dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"T93_REAL_GIT="+s.realGit,
		"T93_FETCH_LOG="+s.fetchLog)
	return append(base, extra...)
}

func (s t93GitShim) read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// t93RunClone runs the REAL clone-base script with the stub git, substituting the
// pod path /verify with a temp clone dir and pointing TERMINATION_MESSAGE_PATH at
// a temp file (the real wiring: the operator injects the termination path as env).
// It returns the exit code, the termination message (the termination-file
// content), the clone dir, and the captured stdout.
func t93RunClone(t *testing.T, s t93GitShim, script string, extra ...string) (rc int, term, cloneDir, out string) {
	t.Helper()
	cloneDir = t.TempDir()
	termFile := filepath.Join(cloneDir, "termination-log")
	script = strings.ReplaceAll(script, "/verify", cloneDir)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(s.env(extra...), "TERMINATION_MESSAGE_PATH="+termFile)
	var so, se bytes.Buffer
	cmd.Stdout = &so
	cmd.Stderr = &se
	err := cmd.Run()
	rc = 0
	if err != nil {
		var ee *exec.ExitError
		if !okExitError(err, &ee) {
			t.Fatalf("run clone script: %v\nstderr:\n%s", err, se.String())
		}
		rc = ee.ExitCode()
	}
	if b, e := os.ReadFile(termFile); e == nil {
		term = string(b)
	}
	return rc, term, cloneDir, so.String()
}

// TestT93CloneBaseRetriesTransient runs the real script with a transient
// (connection) fetch failure and asserts it retries the full budget, exits 128,
// and writes the git stderr to the termination message.
func TestT93CloneBaseRetriesTransient(t *testing.T) {
	s := newT93GitShim(t)
	script := cloneScript("http://127.0.0.1:1/r.git", "abc123")
	const err = "fatal: unable to access 'http://127.0.0.1:1/r.git': Failed to connect to 127.0.0.1 port 1 after 1 ms: Could not connect to server"
	rc, term, _, _ := t93RunClone(t, s, script,
		"T93_FETCH_ERR="+err, "T93_RETRY_MAX=3", "T93_RETRY_DELAY=0")
	if rc != 128 {
		t.Fatalf("a failed base fetch exits 128 (git's fetch failure code); got %d", rc)
	}
	log := s.read(t, s.fetchLog)
	// One log line per fetch invocation (the stub appends one line per call).
	fetchCalls := 0
	if strings.TrimSpace(log) != "" {
		fetchCalls = len(strings.Split(strings.TrimSpace(log), "\n"))
	}
	if fetchCalls != 3 {
		t.Fatalf("a transient connection failure is retried the full budget (3 attempts); got %d fetch calls:\n%s", fetchCalls, log)
	}
	if !strings.Contains(term, "Failed to connect") {
		t.Fatalf("the termination message carries the git stderr (so the exit 128 is diagnosable after pod deletion);\ngot:\n%s", term)
	}
}

// TestT93CloneBaseFailsFastTerminal runs the real script with a terminal
// (non-connection) fetch failure and asserts it fails fast (1 fetch, no retry),
// exits 128, and writes the git stderr to the termination message.
func TestT93CloneBaseFailsFastTerminal(t *testing.T) {
	s := newT93GitShim(t)
	script := cloneScript("http://127.0.0.1:1/r.git", "abc123")
	const err = "fatal: repository 'http://127.0.0.1:1/r.git' not found"
	rc, term, _, _ := t93RunClone(t, s, script,
		"T93_FETCH_ERR="+err, "T93_RETRY_MAX=3", "T93_RETRY_DELAY=0")
	if rc != 128 {
		t.Fatalf("a failed base fetch exits 128; got %d", rc)
	}
	log := s.read(t, s.fetchLog)
	fetchCalls := 0
	if strings.TrimSpace(log) != "" {
		fetchCalls = len(strings.Split(strings.TrimSpace(log), "\n"))
	}
	if fetchCalls != 1 {
		t.Fatalf("a terminal (non-connection) failure fails fast (1 fetch, no retry); got %d fetch calls:\n%s", fetchCalls, log)
	}
	if !strings.Contains(term, "not found") {
		t.Fatalf("the termination message carries the terminal git error;\ngot:\n%s", term)
	}
}

// TestT93CloneBaseSucceeds runs the real script against a real local bare repo
// (a successful fetch) and asserts it exits 0, echoes the ok marker, and clones
// to the base commit.
func TestT93CloneBaseSucceeds(t *testing.T) {
	bare, head := t83BareRepo(t)
	s := newT93GitShim(t)
	script := cloneScript(bare, head)
	rc, _, cloneDir, out := t93RunClone(t, s, script, "T93_RETRY_MAX=3", "T93_RETRY_DELAY=0")
	if rc != 0 {
		t.Fatalf("a successful base fetch exits 0; got %d\nstdout:\n%s", rc, out)
	}
	if !strings.Contains(out, "clone-base ok") {
		t.Fatalf("the ok marker is echoed on success;\nstdout:\n%s", out)
	}
	if got := gitSHA(t, cloneDir); got != head {
		t.Fatalf("the clone HEAD matches the base commit; got %s, want %s", got, head)
	}
}
