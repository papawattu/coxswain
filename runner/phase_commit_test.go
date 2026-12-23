// S5a (B3): unit tests for the Implementing commit step — commitWorkspace
// (the agent's commit, .coxswain excluded) and the headCommit ride-through
// into the ADR-0004 claim. The workspace is a REAL git repo (t.TempDir) so
// the git invocations are hermetic; the model is the one fake (the same
// boundary the other phase tests use).
package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/papawattu/coxswain/runner/testhelper"
)

// sha40Hex is the shape a git commit SHA must have (the operator's strict
// validation mirror — the runner must produce it for the pin to work).
var sha40Hex = regexp.MustCompile(`^[0-9a-f]{40}$`)

// gitIn runs git in dir and panics on failure (test helper: a broken git
// environment is a test error, not a code error).
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	base := []string{"-C", dir, "-c", "user.name=test", "-c", "user.email=t@t",
		"-c", "commit.gpgsign=false"}
	out, err := exec.Command("git", append(base, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// initTestRepo initialises a git repo in dir with one base commit (the
// .coxswain dir present but untracked, as in a live sandbox workspace).
func initTestRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, resultDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "base")
}

func TestCommitWorkspaceCommitsAndReturnsHeadSHA(t *testing.T) {
	ws := t.TempDir()
	initTestRepo(t, ws)
	base := gitIn(t, ws, "rev-parse", "HEAD")

	// The agent's work: a new file + a modified one. The .coxswain dir holds
	// the operator's result files (must NOT enter the commit).
	if err := os.WriteFile(filepath.Join(ws, "newfile.go"), []byte("package main\nfunc New() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, resultDirName, resultFileName), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	head, staged, refuse := commitWorkspace(ws)
	if refuse != "" {
		t.Fatalf("no refusal expected, got %q", refuse)
	}
	if head == "" {
		t.Fatal("commitWorkspace returned an empty SHA")
	}
	if !sha40Hex.MatchString(head) {
		t.Fatalf("commitWorkspace returned %q, want a 40-hex SHA", head)
	}
	if head == base {
		t.Fatal("the agent made changes; the head must have moved past the base commit")
	}
	// The committed identity is the fixed agent identity (never the test's).
	out := gitIn(t, ws, "log", "-1", "--format=%an <%ae>")
	if out != "coxswain-agent <agent@localhost>" {
		t.Fatalf("commit author = %q, want coxswain-agent <agent@localhost>", out)
	}
	// .coxswain must NOT be tracked (the operator's dir stays out of the
	// verified commit).
	ls := gitIn(t, ws, "ls-files")
	for line := range strings.SplitSeq(ls, "\n") {
		if filepath.FromSlash(line) == filepath.Join(resultDirName, resultFileName) ||
			filepath.FromSlash(line) == resultDirName ||
			len(line) > len(resultDirName) && line[:len(resultDirName)] == resultDirName {
			t.Fatalf(".coxswain content leaked into the commit: %s", line)
		}
	}
	// The working file is in the commit.
	if got := gitIn(t, ws, "show", "HEAD:main.go"); got == "" {
		t.Fatal("the committed tree is empty")
	}
	// I47: the staged paths list the files the commit carries (evidence).
	if len(staged) != 1 || staged[0] != "newfile.go" {
		t.Fatalf("staged = %v, want [newfile.go]", staged)
	}
}

func TestCommitWorkspaceNoChangesReturnsExistingHead(t *testing.T) {
	ws := t.TempDir()
	initTestRepo(t, ws)
	base := gitIn(t, ws, "rev-parse", "HEAD")

	head, _, refuse := commitWorkspace(ws)
	if refuse != "" {
		t.Fatalf("no refusal expected, got %q", refuse)
	}
	if head != base {
		t.Fatalf("no changes: head = %q, want the existing head %q", head, base)
	}
}

func TestCommitWorkspaceNotAGitRepoReturnsEmpty(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, _, _ := commitWorkspace(ws)
	if got != "" {
		t.Fatalf("non-repo workspace: commitWorkspace = %q, want empty (ADR-0005 fail-closed)", got)
	}
}

// TestCommitWorkspaceExcludesGOTMPDir (F13 P1, review #178): a leftover
// go-build* work dir under the GOTMPDIR path (Go only removes it on a clean
// exit; a killed, timed-out, or `go test -work` agent leaves it behind) must
// NOT be committed and delivered. GOTMPDIR lives INSIDE the operator-owned
// .coxswain dir (gotmpPath), so commitWorkspace keeps it out — the status
// pathspec excludes .coxswain, and the per-record defensive skip
// (strings.HasPrefix(path, resultDirName+"/")) drops any .coxswain path that
// reached the listing. This is the spec the review asked for: "a runner
// commit test with a file under the GOTMPDIR path, asserting the file is NOT
// in the commit."
//
// Mutation (recorded in the PR): drop the .coxswain exclusion — the status
// pathspec AND the per-record defensive skip in commitWorkspace's status
// loop (the line that skips a path equal to resultDirName or prefixed by
// resultDirName+"/"). Both guards keep a .coxswain path out of the staged
// set; dropping either one alone is masked by the other, so the mutation
// disables both. The spec FAILS (the gotmp file enters the staged set).
// The exact diff + command + output are in the PR body.
func TestCommitWorkspaceExcludesGOTMPDir(t *testing.T) {
	ws := t.TempDir()
	initTestRepo(t, ws)

	// The agent's real source work (so the commit path runs).
	if err := os.WriteFile(filepath.Join(ws, "src.go"), []byte("package main\nfunc Src() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A leftover go-build* work dir under the GOTMPDIR path (the exact path
	// the agent container sets: /workspace/.coxswain/gotmp). Go names its
	// work dirs go-build<random>; this is what a killed/timed-out agent
	// leaves behind.
	if err := os.MkdirAll(filepath.Join(ws, gotmpPath), 0o755); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(ws, gotmpPath, "go-build123", "a.log")
	if err := os.MkdirAll(filepath.Dir(leftover), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leftover, []byte("build output\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	head, staged, refuse := commitWorkspace(ws)
	if refuse != "" {
		t.Fatalf("no refusal expected, got %q", refuse)
	}
	if head == "" || !isHex40(head) {
		t.Fatalf("commitWorkspace returned %q, want a 40-hex SHA", head)
	}
	// The GOTMPDIR file must NOT be in the staged set.
	for _, p := range staged {
		if p == gotmpPath || strings.HasPrefix(p, gotmpPath+"/") {
			t.Fatalf("GOTMPDIR path %q leaked into the staged set: %v (F13 P1: "+
				"leftover go-build* dirs must not be committed and delivered)", p, staged)
		}
	}
	// The GOTMPDIR file must NOT be tracked in the commit's tree.
	tracked := gitIn(t, ws, "ls-tree", "-r", "--name-only", "HEAD")
	for line := range strings.SplitSeq(tracked, "\n") {
		line = filepath.FromSlash(line)
		if line == gotmpPath || strings.HasPrefix(line, gotmpPath+"/") {
			t.Fatalf("GOTMPDIR path %q leaked into the committed tree (F13 P1)", line)
		}
	}
	// The real source work IS in the commit (the exclusion must not swallow
	// the agent's own work).
	if got := gitIn(t, ws, "show", "HEAD:src.go"); !strings.Contains(got, "Src") {
		t.Fatal("the agent's source work was not committed")
	}
}

// TestCommitWorkspaceUsesSafeDirectory verifies that commitWorkspace passes
// -c safe.directory=<workspace> to all git calls. The PVC mount /workspace
// is root-owned (init container runs as root) while the runner runs as
// uid 65532; without safe.directory git fails with 'dubious ownership' and
// headCommit is empty (the Verifying advance is blocked). The test uses a
// git shim (a shell script in PATH) that records its arguments and
// delegates to the real git.
func TestCommitWorkspaceUsesSafeDirectory(t *testing.T) {
	ws := t.TempDir()
	initTestRepo(t, ws)
	// I47: leave uncommitted agent work so the commit path (add, commit)
	// runs (the no-change path would only rev-parse).
	if err := os.WriteFile(filepath.Join(ws, "work.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build a git shim: a shell script that appends its args to a log file
	// then execs the real git with the same args.
	binDir := t.TempDir()
	gitLog := filepath.Join(binDir, "git-args.log")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("real git not found: %v", err)
	}
	shim := filepath.Join(binDir, "git")
	shimSrc := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\nexec %q \"$@\"\n", gitLog, realGit)
	if err := os.WriteFile(shim, []byte(shimSrc), 0o755); err != nil {
		t.Fatal(err)
	}

	oldPath := os.Getenv("PATH")
	t.Setenv("PATH", binDir+string(filepath.ListSeparator)+oldPath)
	// t.Setenv registers a cleanup that restores PATH automatically.

	head, _, _ := commitWorkspace(ws)
	if head == "" {
		t.Fatal("commitWorkspace returned an empty SHA (shim may have broken git)")
	}
	if !sha40Hex.MatchString(head) {
		t.Fatalf("commitWorkspace returned %q, want a 40-hex SHA", head)
	}

	// Verify all git invocations carried -c safe.directory=<ws>.
	data, err := os.ReadFile(gitLog)
	if err != nil {
		t.Fatalf("git shim log not written: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 3 {
		t.Fatalf("expected at least 3 git invocations (add, commit, rev-parse), got %d", len(lines))
	}
	for i, line := range lines {
		want := fmt.Sprintf("-c safe.directory=%s", ws)
		if !strings.Contains(line, want) {
			t.Errorf("git invocation %d: missing %q\n  got: %s", i+1, want, line)
		}
	}
}

func TestPhaseRunImplementingWritesHeadCommitClaim(t *testing.T) {
	fake := s4FakeModel()
	defer fake.Close()
	claimPath, cleanup := s4ClaimPath(t)
	defer cleanup()

	ws := t.TempDir()
	initTestRepo(t, ws)
	writeDesiredPhase(t, ws, PhaseImplementing)
	stop := make(chan any)

	res := PhaseRun(PhaseConfig{Workspace: ws, Goal: "g", BaseURL: fake.URL, Model: "m",
		PollInterval: 5 * time.Millisecond}, stop)
	if res.Status != statusSuccess {
		t.Fatalf("Implementing phase: status = %q (notes: %s)", res.Status, res.VerificationNotes)
	}
	if res.HeadCommit == "" {
		t.Fatal("a successful Implementing must carry headCommit in the result")
	}
	if !sha40Hex.MatchString(res.HeadCommit) {
		t.Fatalf("headCommit = %q, want a 40-hex SHA", res.HeadCommit)
	}
	data, err := os.ReadFile(claimPath)
	if err != nil {
		t.Fatal(err)
	}
	var claim struct {
		HeadCommit string `json:"headCommit"`
	}
	if err := json.Unmarshal(data, &claim); err != nil {
		t.Fatalf("claim is not JSON: %v", err)
	}
	if claim.HeadCommit != res.HeadCommit {
		t.Fatalf("claim headCommit = %q, want %q (must ride through the claim)",
			claim.HeadCommit, res.HeadCommit)
	}
}

func TestPhaseRunImplementingBlockedCarriesNoHeadCommit(t *testing.T) {
	// A model failure -> blocked: no commit, no headCommit in the claim.
	fake := testhelper.New(testhelper.ModelResponse{StatusCode: 500, RawBody: `{"error":"boom"}`})
	defer fake.Close()
	claimPath, cleanup := s4ClaimPath(t)
	defer cleanup()

	ws := t.TempDir()
	initTestRepo(t, ws)
	writeDesiredPhase(t, ws, PhaseImplementing)
	stop := make(chan any)

	res := PhaseRun(PhaseConfig{Workspace: ws, Goal: "g", BaseURL: fake.URL, Model: "m",
		PollInterval: 5 * time.Millisecond}, stop)
	if res.Status != statusBlocked {
		t.Fatalf("status = %q, want blocked", res.Status)
	}
	if res.HeadCommit != "" {
		t.Fatalf("a blocked run must not commit: headCommit = %q", res.HeadCommit)
	}
	data, err := os.ReadFile(claimPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); strings.Contains(got, "headCommit") {
		t.Fatalf("blocked claim must not carry headCommit: %s", got)
	}
}

// TestRestartReEmitsImplementingSuccessTriggersRecommit (S5a, reviewer fix 1):
// a stored Implementing success WITHOUT a headCommit triggers a re-commit on
// restart (cheap, no model call). The re-commit writes the headCommit into
// the claim. This is the fix for the live kind run where the first run's
// commitWorkspace returned ” (its log was lost) and every restart re-emitted
// the same headCommit-less claim forever.
func TestRestartReEmitsImplementingSuccessTriggersRecommit(t *testing.T) {
	fake := testhelper.New(testhelper.ModelResponse{Content: "implement-done"})
	defer fake.Close()
	claimPath, cleanup := s4ClaimPath(t)
	defer cleanup()

	ws := t.TempDir()
	initTestRepo(t, ws)
	writeDesiredPhase(t, ws, PhaseImplementing)
	// Write the operator's iteration marker (the claim's iteration field
	// must match for the re-emit to fire).
	if err := os.WriteFile(filepath.Join(ws, resultDirName, iterationFileName), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	stop := make(chan any)
	cfg := PhaseConfig{Workspace: ws, Goal: "g", BaseURL: fake.URL, Model: "m",
		PollInterval: 5 * time.Millisecond}
	// First run: the model completes but commitWorkspace is made to fail
	// (simulated by making the repo read-only so git add fails). The claim
	// carries no headCommit.
	// To simulate the first run's commit failure, we pre-write the result
	// as if the first run succeeded but the commit failed: status=success,
	// observedPhase=Implementing, headCommit="", iteration=1.
	firstRes := Result{
		Status:        statusSuccess,
		ObservedPhase: PhaseImplementing,
		Iteration:     1,
	}
	if err := writeResult(filepath.Join(ws, resultDirName, resultFileName), firstRes); err != nil {
		t.Fatal(err)
	}
	// Restart: the re-emit path fires (status=success, observedPhase matches,
	// iteration matches). Because headCommit is empty, it re-commits.
	restart := PhaseRun(cfg, stop)
	// The re-commit must have succeeded (the repo is writable in the test):
	// the claim now carries a valid 40-hex headCommit.
	if restart.Status != statusSuccess {
		t.Fatalf("restart status = %q, want %q (re-commit must succeed)", restart.Status, statusSuccess)
	}
	if len(fake.Requests) != 0 {
		t.Fatalf("restart: got %d model requests, want 0 (no model call on a completed prior claim)", len(fake.Requests))
	}
	if !isHex40(restart.HeadCommit) {
		t.Fatalf("re-emitted claim headCommit = %q, want a 40-hex SHA (re-commit must fill it)", restart.HeadCommit)
	}
	claim := parseClaim(t, claimPath)
	if hc, ok := claim["headCommit"].(string); !ok || !isHex40(hc) {
		t.Fatalf("claim headCommit = %v, want a 40-hex SHA", claim["headCommit"])
	}
}

// TestRestartStaleIterationResultNotReused (S5a, reviewer fix 3): a stored
// Implementing success from a PREVIOUS iteration is NOT re-emitted on a new
// iteration — the phase must run again with fresh model work. This is the
// ADR-0005 D11 guard: after a failed verify sends the Loop back to
// Implementing (iteration+1), the runner must NOT re-emit the old success
// claim.
func TestRestartStaleIterationResultNotReused(t *testing.T) {
	fake := testhelper.New(testhelper.ModelResponse{Content: "implement-iter2"})
	defer fake.Close()
	claimPath, cleanup := s4ClaimPath(t)
	defer cleanup()

	ws := t.TempDir()
	initTestRepo(t, ws)
	writeDesiredPhase(t, ws, PhaseImplementing)
	// The operator sent the Loop back to Implementing for iteration 2: the
	// .coxswain/iteration is now "2".
	if err := os.WriteFile(filepath.Join(ws, resultDirName, iterationFileName), []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Plant a stored result from iteration 1 (a prior Implementing success
	// with a valid headCommit): it must NOT be re-emitted for iteration 2.
	oldRes := Result{
		Status:        statusSuccess,
		ObservedPhase: PhaseImplementing,
		Iteration:     1,
		HeadCommit:    strings.Repeat("a", 40),
	}
	if err := writeResult(filepath.Join(ws, resultDirName, resultFileName), oldRes); err != nil {
		t.Fatal(err)
	}
	stop := make(chan any)
	cfg := PhaseConfig{Workspace: ws, Goal: "g", BaseURL: fake.URL, Model: "m",
		PollInterval: 5 * time.Millisecond}
	res := PhaseRun(cfg, stop)
	// The stale-iteration result must NOT have been re-emitted: the phase
	// ran again (a model call was made).
	if len(fake.Requests) != 1 {
		t.Fatalf("stale-iteration result must NOT be re-emitted: "+
			"got %d model requests, want 1 (phase must run again)", len(fake.Requests))
	}
	// The new result is for iteration 2 (the current .coxswain/iteration).
	if res.Iteration != 2 {
		t.Fatalf("new result iteration = %d, want 2 (the current .coxswain/iteration)", res.Iteration)
	}
	_ = claimPath
}

// TestPhaseRunImplementingClaimCarriesCurrentIteration (S5a, the P2h
// kind-run stall): the claim written to the termination log MUST carry the
// .coxswain/iteration the runner read — the operator's stale-iteration
// guard compares claim.Iteration against loop.Status.Iteration and
// discards a mismatched claim, and a missing "iteration" key parses as 0,
// so an omitted field reads as a STALE claim from iteration 0. This is the
// P2h root cause: the Implementing-iteration-2 claim was written as
// {"observedPhase":"Implementing","status":"success","headCommit":"…"}
// (no iteration — writeClaim's claim struct omitted the field), the
// operator ignored it as stale (claimIteration=0, statusIteration=2), and
// the Loop could never advance past Verifying -> Stalled.
func TestPhaseRunImplementingClaimCarriesCurrentIteration(t *testing.T) {
	fake := s4FakeModel()
	defer fake.Close()
	claimPath, cleanup := s4ClaimPath(t)
	defer cleanup()

	ws := t.TempDir()
	initTestRepo(t, ws)
	writeDesiredPhase(t, ws, PhaseImplementing)
	// The operator's phase-init wrote the CURRENT iteration marker: 2.
	if err := os.WriteFile(filepath.Join(ws, resultDirName, iterationFileName), []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	stop := make(chan any)

	res := PhaseRun(PhaseConfig{Workspace: ws, Goal: "g", BaseURL: fake.URL, Model: "m",
		PollInterval: 5 * time.Millisecond}, stop)
	if res.Status != statusSuccess {
		t.Fatalf("Implementing phase: status = %q (notes: %s)", res.Status, res.VerificationNotes)
	}
	data, err := os.ReadFile(claimPath)
	if err != nil {
		t.Fatal(err)
	}
	var claim struct {
		Iteration int `json:"iteration"`
	}
	if err := json.Unmarshal(data, &claim); err != nil {
		t.Fatalf("claim is not JSON: %v", err)
	}
	if claim.Iteration != 2 {
		t.Fatalf("claim iteration = %d, want 2 (the current .coxswain/iteration — a "+
			"missing key parses as 0, which the operator's stale-iteration guard "+
			"discards when status.iteration is 2; the P2h kind-run stall): %s",
			claim.Iteration, data)
	}
}

// TestWriteClaimCarriesIteration (S5a, the P2h kind-run stall): writeClaim's
// JSON (the /dev/termination-log the operator parses) MUST carry
// iteration == res.Iteration. The operator's stale-iteration guard reads
// claim.Iteration and a missing "iteration" key parses as 0 — so an
// omitted field reads as a STALE claim from iteration 0, and every Loop
// would stall at its first iterate (the P2h root cause: writeClaim's claim
// struct omitted the field, so the Implementing-iteration-2 claim was
// written as {"observedPhase","status","headCommit"} with no iteration,
// and the operator ignored it as stale).
func TestWriteClaimCarriesIteration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claim.json")
	res := Result{Status: statusSuccess, ObservedPhase: PhaseImplementing,
		HeadCommit: "abc", Iteration: 2}
	if err := writeClaim(path, res); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var claim struct {
		ObservedPhase string `json:"observedPhase"`
		Status        string `json:"status"`
		HeadCommit    string `json:"headCommit"`
		Iteration     *int   `json:"iteration"`
	}
	if err := json.Unmarshal(data, &claim); err != nil {
		t.Fatalf("claim is not JSON: %v (%s)", err, data)
	}
	if claim.ObservedPhase != PhaseImplementing || claim.Status != statusSuccess {
		t.Fatalf("claim observedPhase/status = %q/%q, want Implementing/success: %s", claim.ObservedPhase, claim.Status, data)
	}
	if claim.Iteration == nil {
		t.Fatalf("the claim MUST carry the iteration key (a missing key parses as 0 "+
			"at the operator, which the stale-iteration guard discards when "+
			"status.iteration is 2): %s", data)
	}
	if *claim.Iteration != res.Iteration {
		t.Fatalf("claim iteration = %d, want %d (res.Iteration): %s", *claim.Iteration, res.Iteration, data)
	}
}

// TestWriteClaimCarriesLessonsAvailable (P5b): the lessonsFileAvailable
// helper (the input to writeClaim's lessonsAvailable field) MUST report true
// when the runner wrote a <workspace>/.coxswain/lessons.json file on this
// run, and false when it did not. The operator's lessonsAvailable gate (the
// memory-writer Job's eligibility) reads claim.LessonsAvailable from
// status.progress: a terminal Loop with lessonsAvailable false or absent gets
// NO writer Job (the retroactive-write protection — an old terminal Loop that
// never proposed lessons must not get a write job after an operator upgrade).
func TestWriteClaimCarriesLessonsAvailable(t *testing.T) {
	// The lessons-present case: the file exists on the workspace volume and
	// the helper MUST report it (the claim then carries lessonsAvailable
	// true, and the operator creates the writer Job once the Loop is
	// terminal).
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, resultDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, resultDirName, "lessons.json"),
		[]byte(`["internal/round/round.go: the round-half test fails"]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !lessonsFileAvailable(workspace) {
		t.Fatalf("lessonsFileAvailable = false, want true (the lessons file " +
			"exists on the workspace volume)")
	}

	// The lessons-absent case: no file on the workspace (a fresh run with
	// nothing to persist) — the helper reports false (the honest no-lessons
	// report; the claim then carries lessonsAvailable false, and the
	// operator skips the write).
	workspace2 := t.TempDir()
	if lessonsFileAvailable(workspace2) {
		t.Fatalf("lessonsFileAvailable = true, want false (no lessons file " +
			"on the workspace volume)")
	}

	// The lessons-absent case (a directory named lessons.json is NOT a
	// lessons file): the helper reports false (a directory is not a valid
	// lessons file; the operator's exec-read would fail to parse it anyway).
	if err := os.MkdirAll(filepath.Join(workspace2, resultDirName, "lessons.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	if lessonsFileAvailable(workspace2) {
		t.Fatalf("lessonsFileAvailable = true for a DIRECTORY named " +
			"lessons.json, want false (a directory is not a lessons file)")
	}

	// The claim struct carries the lessonsAvailable field (a unit test for
	// the field's presence, not its value — the helper above is the value
	// test; this guards the field from being dropped from the claim struct,
	// which would make the operator's strict-JSON parse of the field fall
	// through to the zero value (false) and skip every write).
	path := filepath.Join(t.TempDir(), "claim.json")
	if err := writeClaim(path, Result{Status: statusSuccess, ObservedPhase: PhaseImplementing,
		HeadCommit: "abc"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var claim struct {
		LessonsAvailable *bool `json:"lessonsAvailable"`
	}
	if err := json.Unmarshal(data, &claim); err != nil {
		t.Fatalf("claim is not JSON: %v (%s)", err, data)
	}
	if claim.LessonsAvailable == nil {
		t.Fatalf("the claim MUST carry the lessonsAvailable key (a missing key "+
			"parses as false at the operator, which skips the writer Job): %s", data)
	}
}

// TestPhaseRunClaimLessonsAvailable (F17): PhaseRun's CLAIM (not just the
// lessonsFileAvailable helper) MUST carry lessonsAvailable=true when the run
// wrote a non-empty lessons file, and false when it wrote none. The operator
// reads status.progress.LessonsAvailable from this claim; a missing or false
// field skips the memory-writer Job (the retroactive-write protection), so
// the claim itself is the gate input.
func TestPhaseRunClaimLessonsAvailable(t *testing.T) {
	run := func(t *testing.T, answer string) map[string]any {
		t.Helper()
		fake := s4FakeModelAnswer(t, answer)
		defer fake.Close()
		claimPath, cleanup := s4ClaimPath(t)
		defer cleanup()
		ws := t.TempDir()
		initTestRepo(t, ws)
		writeDesiredPhase(t, ws, PhaseImplementing)
		res := PhaseRun(PhaseConfig{Workspace: ws, Goal: "g", BaseURL: fake.URL, Model: "m",
			PollInterval: 5 * time.Millisecond}, make(chan any))
		if res.Status != statusSuccess {
			t.Fatalf("status = %q, want %q (notes: %s)", res.Status, statusSuccess, res.VerificationNotes)
		}
		return parseClaim(t, claimPath)
	}

	// With a LESSON: line the run writes .coxswain/lessons.json and the claim
	// MUST carry lessonsAvailable=true (the operator's gate then creates the
	// memory-writer Job once the Loop is terminal).
	claim := run(t, "the agent fixed the code\nLESSON: the build needs -tags integration")
	if v, ok := claim["lessonsAvailable"]; !ok || v != true {
		t.Fatalf("claim lessonsAvailable = %v (present: %v), want true (the run wrote a "+
			"non-empty lessons file): %v", v, ok, claim)
	}

	// Without a LESSON: line no lessons file is written and the claim MUST
	// carry lessonsAvailable=false (the operator then skips the write).
	claim = run(t, "the agent fixed the code and added the tests")
	if v, ok := claim["lessonsAvailable"]; !ok || v != false {
		t.Fatalf("claim lessonsAvailable = %v (present: %v), want false (the run wrote "+
			"no lessons file): %v", v, ok, claim)
	}
}

// TestWriteClaimCarriesPlanMismatch (I93, R29): writeClaim's JSON (the
// /dev/termination-log the operator parses) MUST carry planMismatch when
// res.PlanMismatch is true. The operator's advancePhaseFromClaim reads
// claim.PlanMismatch to clear the PlanApproved condition, set the
// PlanMismatch condition, and re-enter the AwaitingApproval hold. Without
// the field, the runner's blocked-claim is parsed as a generic block (no
// planMismatch key), the operator does not hold the Loop, and the agent
// crash-loops (redo3, i93-kind-redo3).
func TestWriteClaimCarriesPlanMismatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claim.json")
	res := Result{Status: statusBlocked, ObservedPhase: PhaseImplementing,
		PlanMismatch: true, VerificationNotes: "PlanMismatch: hash A does not match approved hash B"}
	if err := writeClaim(path, res); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var claim struct {
		ObservedPhase string `json:"observedPhase"`
		Status        string `json:"status"`
		BlockedReason string `json:"blockedReason"`
		PlanMismatch  *bool  `json:"planMismatch"`
	}
	if err := json.Unmarshal(data, &claim); err != nil {
		t.Fatalf("claim is not JSON: %v (%s)", err, data)
	}
	if claim.ObservedPhase != PhaseImplementing || claim.Status != statusBlocked {
		t.Fatalf("claim observedPhase/status = %q/%q, want Implementing/blocked: %s", claim.ObservedPhase, claim.Status, data)
	}
	if claim.PlanMismatch == nil {
		t.Fatalf("the claim MUST carry the planMismatch key when res.PlanMismatch is true: %s", data)
	}
	if !*claim.PlanMismatch {
		t.Fatalf("claim planMismatch = false, want true (res.PlanMismatch): %s", data)
	}
	// The operator's strict parser must accept the key. Simulate the
	// operator's PhaseClaim parse (strict: unknown fields are rejected).
	var opClaim struct {
		ObservedPhase    string `json:"observedPhase"`
		Status           string `json:"status"`
		BlockedReason    string `json:"blockedReason"`
		PlanMismatch     bool   `json:"planMismatch"`
		Iteration        int    `json:"iteration"`
		PlanAttempt      int    `json:"planAttempt"`
		LessonsAvailable bool   `json:"lessonsAvailable"`
		HandoffAvailable bool   `json:"handoffAvailable"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&opClaim); err != nil {
		t.Fatalf("the operator's strict parser rejects the claim: %v (%s)", err, data)
	}
	if !opClaim.PlanMismatch {
		t.Fatalf("the operator's parser did not read planMismatch=true: %s", data)
	}
}

// forgedImplementingResult writes a result.json an agent could write with its
// shell: a completed Implementing success for the current iteration carrying
// the given headCommit.
func forgedImplementingResult(t *testing.T, ws, head string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(ws, resultDirName, iterationFileName), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	forged := Result{Status: statusSuccess, ObservedPhase: PhaseImplementing, Iteration: 1, HeadCommit: head}
	if err := writeResult(filepath.Join(ws, resultDirName, resultFileName), forged); err != nil {
		t.Fatal(err)
	}
}

// TestForgedResultWithUnknownCommitIsNotReEmitted (F43): a stored Implementing
// success whose headCommit is not a commit in the workspace repo is NOT
// re-emitted as the claim; the phase runs (the model is called) and the claim
// never carries the forged pin.
func TestForgedResultWithUnknownCommitIsNotReEmitted(t *testing.T) {
	fake := s4FakeModelAnswer(t, "done")
	defer fake.Close()
	claimPath, cleanup := s4ClaimPath(t)
	defer cleanup()
	ws := t.TempDir()
	initTestRepo(t, ws)
	writeDesiredPhase(t, ws, PhaseImplementing)
	forged := strings.Repeat("ab", 20)
	forgedImplementingResult(t, ws, forged)

	res := PhaseRun(PhaseConfig{Workspace: ws, Goal: "g", BaseURL: fake.URL, Model: "m",
		PollInterval: 5 * time.Millisecond}, make(chan any))

	if len(fake.Requests) == 0 {
		t.Fatal("the stored forged result was re-emitted without running the phase (no model request)")
	}
	if res.HeadCommit == forged {
		t.Fatalf("the claim carries the forged headCommit %s", forged)
	}
	if got, _ := parseClaim(t, claimPath)["headCommit"].(string); got == forged {
		t.Fatalf("the written claim carries the forged headCommit %s", forged)
	}
}

// TestRealResultWithExistingCommitIsStillReEmitted (F43): the restart-safety
// path is intact: a stored success whose headCommit IS a workspace commit is
// re-emitted with no model call.
func TestRealResultWithExistingCommitIsStillReEmitted(t *testing.T) {
	fake := s4FakeModelAnswer(t, "done")
	defer fake.Close()
	_, cleanup := s4ClaimPath(t)
	defer cleanup()
	ws := t.TempDir()
	initTestRepo(t, ws)
	head := gitIn(t, ws, "rev-parse", "HEAD")
	writeDesiredPhase(t, ws, PhaseImplementing)
	forgedImplementingResult(t, ws, head)

	res := PhaseRun(PhaseConfig{Workspace: ws, Goal: "g", BaseURL: fake.URL, Model: "m",
		PollInterval: 5 * time.Millisecond}, make(chan any))

	if len(fake.Requests) != 0 {
		t.Fatalf("a restart with a real stored result called the model (%d requests)", len(fake.Requests))
	}
	if res.HeadCommit != head {
		t.Fatalf("restart claim headCommit = %q, want %q", res.HeadCommit, head)
	}
}

// TestForgedResultDoesNotSurviveARunnerPhase (F43): a result.json forged
// during Planning is overwritten by the runner's own end-of-phase write, so
// the Implementing run that follows does not re-emit it. (A background writer
// that outlives the runner's write is the residual case; see the PR.)
func TestForgedResultDoesNotSurviveARunnerPhase(t *testing.T) {
	fake := s4FakeModelAnswer(t, "a plan")
	defer fake.Close()
	_, cleanup := s4ClaimPath(t)
	defer cleanup()
	ws := t.TempDir()
	initTestRepo(t, ws)
	writeDesiredPhase(t, ws, PhasePlanning)
	forged := strings.Repeat("cd", 20)
	forgedImplementingResult(t, ws, forged)

	PhaseRun(PhaseConfig{Workspace: ws, Goal: "g", BaseURL: fake.URL, Model: "m",
		PollInterval: 5 * time.Millisecond}, make(chan any))

	data, err := os.ReadFile(filepath.Join(ws, resultDirName, resultFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), forged) || !strings.Contains(string(data), `"observedPhase": "Planning"`) {
		t.Fatalf("result.json after a Planning run still holds the forged result:\n%s", data)
	}
}

// TestPorcelainPathsRenameRecord (F43 P3-1): the REAL `git status
// --porcelain=v1 -z` record for an index rename is "R  to\0from\0"; both
// paths are returned and the from-record is not parsed as a status record.
func TestPorcelainPathsRenameRecord(t *testing.T) {
	ws := t.TempDir()
	initTestRepo(t, ws)
	gitIn(t, ws, "mv", "main.go", "moved.go")
	status := gitIn(t, ws, "-c", "core.quotepath=false", "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if !strings.HasPrefix(status, "R  moved.go\x00main.go") {
		t.Fatalf("setup: git's rename record is %q, expected the R  to\\0from form", status)
	}
	// gitIn trims trailing whitespace; restore the record terminator.
	got := porcelainPaths(ws, status+"\x00")
	want := []string{"moved.go", "main.go"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("porcelainPaths = %q, want %q", got, want)
	}
	// A following ordinary record is still parsed as its own record.
	got = porcelainPaths(ws, "R  moved.go\x00main.go\x00 M other.go\x00")
	if len(got) != 3 || got[2] != "other.go" {
		t.Fatalf("a record after the rename was mis-parsed: %q", got)
	}
}

// TestCommitWorkspaceAddFailureCarriesReason (F43 P3-1): a git add failure
// returns a non-empty reason (it was "", so the claim said only "empty
// headCommit"). A file literally named with unsupported pathspec magic makes
// `git add -- <path>` fail.
func TestCommitWorkspaceAddFailureCarriesReason(t *testing.T) {
	ws := t.TempDir()
	initTestRepo(t, ws)
	if err := os.WriteFile(filepath.Join(ws, ":(bogus)x"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, _, reason := commitWorkspace(ws)
	if sha != "" {
		t.Fatalf("setup: commitWorkspace succeeded (%s); the add was expected to fail", sha)
	}
	if !strings.HasPrefix(reason, "git add failed") {
		t.Fatalf("reason = %q, want it to start with %q", reason, "git add failed")
	}
}
