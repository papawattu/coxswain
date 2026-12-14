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

// T-21 (ADR-0014 part 2): the deliver Job's clone-base fetch and the push's
// network steps retry bounded proxy-connection failures (the egress proxy's
// delete/recreate window). These specs run the REAL rendered retry scripts
// (the exact text the operator puts in the containers) with sh, against a
// git shim that fails the proxy-dialed step N times with the
// connection-refused signature — the in-pod symptom of the churn — and prove:
//
//   - a transient failure is retried and the step completes (the clone lands
//     on the base commit; the push lands the pinned commit on the branch and
//     the operator's strict termination parser accepts the log);
//   - a persistent failure is bounded: exactly deliverProxyRetryAttempts
//     attempts (never more), the ADR termination line is printed, and the
//     step FAILS (no import, no push, no termination log — the operator
//     records Delivered=False/DeliveryFailed and the owner can redeliver);
//   - an in-cluster repo (no proxy hop) renders the DIRECT, un-retried
//     scripts: no dpr_* helper at all.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// deliverProxyRetryExhaustedLine is the ADR-0014 termination line the retry
// helper prints when the budget is exhausted (asserted verbatim — it is the
// owner-facing signal that the proxy, not the deliver script, is down).
const deliverProxyRetryExhaustedLine = "egress proxy unavailable for 120s (proxy may be restarting; check the operator log)"

// writeGitStub writes a `git` wrapper into dir that fails the first
// failTimes invocations whose arguments contain subcommand with the proxy
// connection-refused signature (exit 128, git's network-failure code), then
// execs the real git. The invocation counter lives in a file (the shim is
// re-invoked by the script for every git call); T21_GIT_STUB_STATE names it.
// Non-matching invocations pass through untouched.
func writeGitStub(t *testing.T, dir, subcommand string, failTimes int) string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not on PATH: %v", err)
	}
	state := filepath.Join(t.TempDir(), "git-stub-count")
	mustWriteFile(t, state, []byte("0"))
	shim := fmt.Sprintf(`#!/bin/sh
# T-21 test shim: fail the first %d "%s" invocations with the proxy-down
# signature, then exec the real git.
n=0
if [ -n "${T21_GIT_STUB_STATE}" ] && [ -f "${T21_GIT_STUB_STATE}" ]; then
  n=$(cat "${T21_GIT_STUB_STATE}")
fi
case "$*" in
  *"%s"*)
    n=$((n + 1))
    if [ -n "${T21_GIT_STUB_STATE}" ]; then
      echo "$n" > "${T21_GIT_STUB_STATE}"
    fi
    if [ "$n" -le %d ]; then
      echo "fatal: unable to access 'https://gitea.example/samples/gocli.git/': Failed to connect to egress-proxy-aw-coxswain.aw-coxswain.svc port 3128: Connection refused" >&2
      exit 128
    fi
    ;;
esac
exec %s "$@"
`, failTimes, subcommand, subcommand, failTimes, realGit)
	shimPath := filepath.Join(dir, "git")
	mustWriteFile(t, shimPath, []byte(shim))
	if err := os.Chmod(shimPath, 0o755); err != nil {
		t.Fatalf("chmod the git shim: %v", err)
	}
	return state
}

// stubEnv builds the script's environment: PATH with the shim dir first and
// T21_GIT_STUB_STATE naming the shim's counter file. (A bare append would
// lose: in the exec environment the FIRST PATH entry wins.)
func stubEnv(t *testing.T, shimDir, state string) []string {
	t.Helper()
	env := []string{}
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "PATH=") {
			continue
		}
		env = append(env, e)
	}
	env = append(env, "T21_GIT_STUB_STATE="+state, "PATH="+shimDir+string(filepath.ListSeparator)+os.Getenv("PATH"))
	return env
}

// fastRetryScript rewrites the retry delay to 0s (asserting the single
// occurrence — a second one would mean the helper text changed shape) so the
// bounded runs finish in milliseconds.
func fastRetryScript(t *testing.T, script string) string {
	t.Helper()
	old := "dpr_delay=" + fmt.Sprint(deliverProxyRetryDelaySeconds)
	if n := strings.Count(script, old); n != 1 {
		t.Fatalf("retry script has %d occurrences of the delay assignment; want exactly 1 (helper shape changed?)", n)
	}
	return strings.ReplaceAll(script, old, "dpr_delay=0")
}

// proxyRetryLoopFixture is the Loop the retry scripts are rendered for:
// delivery expected (Succeeded + PullRequest + a pinned commit) with an
// EXTERNAL repo host, so deliverNeedsProxyHosts is non-empty and the retry
// block is rendered.
func proxyRetryLoopFixture(name, verifySHA string) *coxv1alpha1.Loop {
	return &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: coxv1alpha1.LoopSpec{
			Workspace: coxv1alpha1.Workspace{
				Repo: testGiteaExampleRepoURL,
				Ref:  baseBranch,
			},
			Delivery: &coxv1alpha1.DeliveryConfig{Mode: coxv1alpha1.DeliveryModePullRequest},
		},
		Status: coxv1alpha1.LoopStatus{
			Phase:         coxv1alpha1.LoopPhaseSucceeded,
			CurrentVerify: &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: verifySHA},
		},
	}
}

// TestDeliverCloneBaseProxyRetryExecutes runs the REAL rendered clone-base
// script (external repo: the retry block is present) with sh, the fetch
// failing N times with the proxy-down signature.
func TestDeliverCloneBaseProxyRetryExecutes(t *testing.T) {
	r := &LoopReconciler{CNIProber: testCNIProber()}

	// The remote (the base repo): a local bare repo with the base branch.
	remoteDir := t.TempDir()
	remoteGit := filepath.Join(remoteDir, "remote.git")
	mustGit(t, remoteDir, "init", "-q", "-b", baseBranch, "--bare", remoteGit)
	agentRepo := t.TempDir()
	mustGit(t, agentRepo, "init", "-q", "-b", baseBranch)
	mustGit(t, agentRepo, "config", "user.email", "agent@coxswain.test")
	mustGit(t, agentRepo, "config", "user.name", "Agent")
	writeFile(t, agentRepo, "base.go", "package main\n")
	mustGit(t, agentRepo, "add", "-A")
	mustGit(t, agentRepo, "commit", "-q", "-m", "base")
	baseSHA := gitSHA(t, agentRepo)
	mustGit(t, agentRepo, "remote", "add", "origin", remoteGit)
	mustGit(t, agentRepo, "push", "-q", "origin", baseBranch)

	loop := proxyRetryLoopFixture("clonetask1", baseSHA)
	cloneScript := deliverContainerScript(t, r.deliverCloneBaseContainer(loop))
	if !strings.Contains(cloneScript, "dpr_run clone_step") {
		t.Fatalf("external-repo clone-base script has no retry block (dpr_run clone_step missing) — the deliverNeedsProxyHosts gate regressed?")
	}
	// Point the script's REPO at the local bare repo (the fetch is the
	// proxy-dialed step in the pod; locally the shim stands in for the proxy).
	cloneScript = strings.ReplaceAll(cloneScript, shellQuote(testGiteaExampleRepoURL), shellQuote(remoteGit))
	cloneScript = fastRetryScript(t, cloneScript)

	run := func(t *testing.T, failTimes int) (out, count, scratch string) {
		t.Helper()
		scratch = t.TempDir()
		script := strings.ReplaceAll(cloneScript, deliverScratchPath, scratch)
		path := filepath.Join(t.TempDir(), "clone.sh")
		mustWriteFile(t, path, []byte(script))
		shimDir := t.TempDir()
		state := writeGitStub(t, shimDir, "fetch", failTimes)
		cmd := exec.Command("sh", path)
		cmd.Env = stubEnv(t, shimDir, state)
		outB, _ := cmd.CombinedOutput()
		out = string(outB)
		if b, e := os.ReadFile(state); e == nil {
			count = strings.TrimSpace(string(b))
		}
		return out, count, scratch
	}

	// Run 1: the fetch fails twice (the churn window), the retry succeeds,
	// and the clone lands on the base commit.
	out, count, scratch := run(t, 2)
	if got, err := exec.Command("git", "-C", scratch, "rev-parse", "HEAD").CombinedOutput(); err != nil || strings.TrimSpace(string(got)) != baseSHA {
		t.Fatalf("after a transient proxy failure the clone must land on the base commit %s; rev-parse HEAD = %q (err %v); output: %s", baseSHA, strings.TrimSpace(string(got)), err, out)
	}
	if count != "3" {
		t.Fatalf("the fetch was attempted %s times; want 3 (two failures + the success); output: %s", count, out)
	}
	for _, want := range []string{"attempt 1/24 failed", "Connection refused", "deliver clone-base: base " + baseBranch} {
		if !strings.Contains(out, want) {
			t.Fatalf("clone output missing %q; output: %s", want, out)
		}
	}

	// Run 2: the fetch ALWAYS fails — the budget is bounded at exactly
	// deliverProxyRetryAttempts attempts, the ADR line is printed, the step
	// fails, and the scratch has no base commit (nothing to import/push).
	out, count, scratch = run(t, 999)
	if count != fmt.Sprint(deliverProxyRetryAttempts) {
		t.Fatalf("the retry budget ran %s attempts; want exactly %d (bounded, never a churn loop); output: %s", count, deliverProxyRetryAttempts, out)
	}
	if !strings.Contains(out, deliverProxyRetryExhaustedLine) {
		t.Fatalf("exhausted run missing the ADR termination line %q; output: %s", deliverProxyRetryExhaustedLine, out)
	}
	if got, err := exec.Command("git", "-C", scratch, "rev-parse", "HEAD").CombinedOutput(); err == nil {
		t.Fatalf("after the budget is exhausted the scratch must have no base commit (HEAD unresolved); got %q; output: %s", strings.TrimSpace(string(got)), out)
	}
	if !strings.Contains(out, "refusing to import or push") {
		t.Fatalf("exhausted run must print the refusal line; output: %s", out)
	}
}

// TestDeliverPushProxyRetryExecutes runs the REAL rendered push script
// (external repo: the retry block + the remote-ref check are present) with
// sh, the git push failing N times with the proxy-down signature.
func TestDeliverPushProxyRetryExecutes(t *testing.T) {
	r := &LoopReconciler{CNIProber: testCNIProber()}

	newFixture := func(t *testing.T) (remoteGit, scratch, verifySHA string) {
		t.Helper()
		remoteDir := t.TempDir()
		remoteGit = filepath.Join(remoteDir, "remote.git")
		mustGit(t, remoteDir, "init", "-q", "-b", baseBranch, "--bare", remoteGit)
		agentRepo := t.TempDir()
		mustGit(t, agentRepo, "init", "-q", "-b", baseBranch)
		mustGit(t, agentRepo, "config", "user.email", "agent@coxswain.test")
		mustGit(t, agentRepo, "config", "user.name", "Agent")
		writeFile(t, agentRepo, "round.go", "package main\n\nfunc Round(x float64) int { return int(x) }\n")
		mustGit(t, agentRepo, "add", "-A")
		mustGit(t, agentRepo, "commit", "-q", "-m", "base")
		mustGit(t, agentRepo, "remote", "add", "origin", remoteGit)
		mustGit(t, agentRepo, "push", "-q", "origin", baseBranch)
		writeFile(t, agentRepo, "round.go", "package main\n\nfunc Round(x float64) int { return int(x + 0.5) }\n")
		mustGit(t, agentRepo, "add", "-A")
		mustGit(t, agentRepo, "commit", "-q", "-m", "agent: fix rounding")
		verifySHA = gitSHA(t, agentRepo)
		// The scratch clone exactly as clone-base + import-agent would leave
		// it: the remote's base, the pinned commit checked out (HEAD ==
		// pinned), origin pointed at the local bare remote.
		scratch = t.TempDir()
		mustGit(t, scratch, "clone", "-q", remoteGit, ".")
		mustGit(t, scratch, "-c", "protocol.file.allow=always", "-c", "core.hooksPath=/dev/null",
			"fetch", "file://"+agentRepo+"/.git", verifySHA)
		mustGit(t, scratch, "checkout", "-q", "--detach", verifySHA)
		mustGit(t, scratch, "remote", "set-url", "origin", remoteGit)
		return remoteGit, scratch, verifySHA
	}

	runPush := func(t *testing.T, scratch, verifySHA string, failTimes int) (out, count, termFile string, loop *coxv1alpha1.Loop, branch string) {
		t.Helper()
		loop = proxyRetryLoopFixture("retrytask1", verifySHA)
		branch = deliverBranchName(deliverBranchPrefix(loop), loop.Name, string(loop.UID))
		apiBase, _ := newFakeGiteaAPI(t, "samples", "gocli", "http", "gitea.example:3000", baseBranch)
		credsDir := t.TempDir()
		mustWriteFile(t, filepath.Join(credsDir, workspaceCredsUsernameKey), []byte("samples"))
		mustWriteFile(t, filepath.Join(credsDir, workspaceCredsPasswordKey), []byte("s3cret-pw"))
		script := deliverContainerScript(t, r.deliverPushContainer(loop, verifySHA, branch, baseBranch))
		if !strings.Contains(script, "dpr_run push_ref") || !strings.Contains(script, "ls-remote origin") {
			t.Fatalf("external-repo push script has no retry block / remote-ref check (the deliverNeedsProxyHosts gate regressed?)")
		}
		script = fastRetryScript(t, script)
		script = strings.ReplaceAll(script, deliverScratchPath, scratch)
		script = strings.ReplaceAll(script, "/workspace-creds", credsDir)
		script = strings.ReplaceAll(script, deliverAuthPath, t.TempDir()) // T-83: the curl -K config file's tmpfs stand-in
		termFile = filepath.Join(t.TempDir(), "termination-log")
		script = strings.ReplaceAll(script, "/dev/termination-log", termFile)
		wantAPIBase := "'" + deliverAPIBase(loop.Spec.Workspace.Repo, deliverProviderGitea) + "'"
		if !strings.Contains(script, wantAPIBase) {
			t.Fatalf("push script does not carry the expected API_BASE %q (did the shape change?)", wantAPIBase)
		}
		script = strings.ReplaceAll(script, wantAPIBase, "'"+apiBase+"'")
		path := filepath.Join(t.TempDir(), "push.sh")
		mustWriteFile(t, path, []byte(script))
		shimDir := t.TempDir()
		state := writeGitStub(t, shimDir, "push", failTimes)
		cmd := exec.Command("sh", path)
		cmd.Env = stubEnv(t, shimDir, state)
		outB, _ := cmd.CombinedOutput()
		out = string(outB)
		if b, e := os.ReadFile(state); e == nil {
			count = strings.TrimSpace(string(b))
		}
		return out, count, termFile, loop, branch
	}

	// Run 1: the push fails once (the churn window), the retry succeeds, and
	// the remote's delivery branch carries the pinned commit with a
	// termination log the operator's strict parser accepts.
	remoteGit, scratch, verifySHA := newFixture(t)
	out, count, termFile, loop, branch := runPush(t, scratch, verifySHA, 1)
	if count != "2" {
		t.Fatalf("the push was attempted %s times; want 2 (one failure + the success); output: %s", count, out)
	}
	if ref := gitRemoteRef(t, remoteGit, "refs/heads/"+branch); ref != verifySHA {
		t.Fatalf("after a transient proxy failure the remote delivery branch must carry the pinned commit %s; got %s; output: %s", verifySHA, ref, out)
	}
	if !strings.Contains(out, "attempt 1/24 failed") || !strings.Contains(out, "Failed to connect") {
		t.Fatalf("push output missing the retry evidence (the attempt line + the connection signature); output: %s", out)
	}
	logBytes, err := os.ReadFile(termFile)
	if err != nil {
		t.Fatalf("the successful push must write the termination log: %v; output: %s", err, out)
	}
	outcome, ok, err := parseDeliverTermination(string(logBytes), loop)
	if err != nil || !ok {
		t.Fatalf("the operator's strict termination parser must accept the log (ok=%v err=%v); log: %s; output: %s", ok, err, string(logBytes), out)
	}
	if outcome.Commit != verifySHA || outcome.Branch != branch || outcome.PRNumber != 42 {
		t.Fatalf("termination log outcome = %+v; want commit=%s branch=%s prNumber=42; output: %s", outcome, verifySHA, branch, out)
	}

	// Run 2: the push ALWAYS fails — the budget is bounded at exactly
	// deliverProxyRetryAttempts attempts, the ADR line is printed, the step
	// FAILS: no termination log (nothing is reported delivered) and the
	// remote branch does not exist.
	remoteGit, scratch, verifySHA = newFixture(t)
	out, count, termFile, _, branch = runPush(t, scratch, verifySHA, 999)
	if count != fmt.Sprint(deliverProxyRetryAttempts) {
		t.Fatalf("the retry budget ran %s attempts; want exactly %d (bounded, never a churn loop); output: %s", count, deliverProxyRetryAttempts, out)
	}
	if !strings.Contains(out, deliverProxyRetryExhaustedLine) {
		t.Fatalf("exhausted run missing the ADR termination line %q; output: %s", deliverProxyRetryExhaustedLine, out)
	}
	if !strings.Contains(out, "refusing to report delivery") {
		t.Fatalf("exhausted run must print the refusal line; output: %s", out)
	}
	if _, err := os.Stat(termFile); !os.IsNotExist(err) {
		t.Fatalf("the exhausted push must NOT write the termination log (delivery must not be reported); stat err=%v; output: %s", err, out)
	}
	if ref, err := exec.Command("git", "-C", remoteGit, "rev-parse", "refs/heads/"+branch).CombinedOutput(); err == nil {
		t.Fatalf("the exhausted push must NOT have created the delivery branch on the remote; ref at %s; output: %s", strings.TrimSpace(string(ref)), out)
	}
}

// pushNoUpdateShim is the reviewer-P1 git stub (PR #594): `git push`
// FAKE-SUCCEEDS — it prints a To line and exits 0 WITHOUT touching the
// remote (no exec), while every other git command (notably the post-push
// ls-remote) execs the real git, so the remote-ref verification sees the
// true remote state.
func pushNoUpdateShim(t *testing.T) string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not on PATH: %v", err)
	}
	return fmt.Sprintf(`#!/bin/sh
case "$*" in
  *push*)
    echo "To origin"
    echo " * [new branch]      coxswain/fake -> coxswain/fake"
    exit 0
    ;;
esac
exec %s "$@"
`, realGit)
}

// TestDeliverPushRemoteRefMismatchRefuses covers the rejection path of the
// post-push remote-ref gate (reviewer P1 on #594; mutation that deletes the
// `if [ "${REMOTE_SHA}" != "${PINNED}" ]` block must make this spec fail —
// the gate-must-FAIL-when-disabled norm): git push fake-succeeds (a To
// line, exit 0, the remote is NOT updated) and the ls-remote verification
// must refuse the delivery: exit 1, the 'does not carry the pinned commit'
// message, and NO termination log.
func TestDeliverPushRemoteRefMismatchRefuses(t *testing.T) {
	r := &LoopReconciler{CNIProber: testCNIProber()}

	remoteDir := t.TempDir()
	remoteGit := filepath.Join(remoteDir, "remote.git")
	mustGit(t, remoteDir, "init", "-q", "-b", baseBranch, "--bare", remoteGit)
	agentRepo := t.TempDir()
	mustGit(t, agentRepo, "init", "-q", "-b", baseBranch)
	mustGit(t, agentRepo, "config", "user.email", "agent@coxswain.test")
	mustGit(t, agentRepo, "config", "user.name", "Agent")
	writeFile(t, agentRepo, "round.go", "package main\n\nfunc Round(x float64) int { return int(x) }\n")
	mustGit(t, agentRepo, "add", "-A")
	mustGit(t, agentRepo, "commit", "-q", "-m", "base")
	mustGit(t, agentRepo, "remote", "add", "origin", remoteGit)
	mustGit(t, agentRepo, "push", "-q", "origin", baseBranch)
	writeFile(t, agentRepo, "round.go", "package main\n\nfunc Round(x float64) int { return int(x + 0.5) }\n")
	mustGit(t, agentRepo, "add", "-A")
	mustGit(t, agentRepo, "commit", "-q", "-m", "agent: fix rounding")
	verifySHA := gitSHA(t, agentRepo)
	// The scratch clone exactly as clone-base + import-agent would leave it.
	scratch := t.TempDir()
	mustGit(t, scratch, "clone", "-q", remoteGit, ".")
	mustGit(t, scratch, "-c", "protocol.file.allow=always", "-c", "core.hooksPath=/dev/null",
		"fetch", "file://"+agentRepo+"/.git", verifySHA)
	mustGit(t, scratch, "checkout", "-q", "--detach", verifySHA)
	mustGit(t, scratch, "remote", "set-url", "origin", remoteGit)

	loop := proxyRetryLoopFixture("mismtask1", verifySHA)
	branch := deliverBranchName(deliverBranchPrefix(loop), loop.Name, string(loop.UID))
	apiBase, _ := newFakeGiteaAPI(t, "samples", "gocli", "http", "gitea.example:3000", baseBranch)
	credsDir := t.TempDir()
	mustWriteFile(t, filepath.Join(credsDir, workspaceCredsUsernameKey), []byte("samples"))
	mustWriteFile(t, filepath.Join(credsDir, workspaceCredsPasswordKey), []byte("s3cret-pw"))
	script := deliverContainerScript(t, r.deliverPushContainer(loop, verifySHA, branch, baseBranch))
	if !strings.Contains(script, "ls-remote origin") {
		t.Fatalf("external-repo push script has no remote-ref check (the deliverNeedsProxyHosts gate regressed?)")
	}
	script = fastRetryScript(t, script)
	script = strings.ReplaceAll(script, deliverScratchPath, scratch)
	script = strings.ReplaceAll(script, "/workspace-creds", credsDir)
	script = strings.ReplaceAll(script, deliverAuthPath, t.TempDir()) // T-83: the curl -K config file's tmpfs stand-in
	termFile := filepath.Join(t.TempDir(), "termination-log")
	script = strings.ReplaceAll(script, "/dev/termination-log", termFile)
	wantAPIBase := "'" + deliverAPIBase(loop.Spec.Workspace.Repo, deliverProviderGitea) + "'"
	if !strings.Contains(script, wantAPIBase) {
		t.Fatalf("push script does not carry the expected API_BASE %q (did the shape change?)", wantAPIBase)
	}
	script = strings.ReplaceAll(script, wantAPIBase, "'"+apiBase+"'")
	path := filepath.Join(t.TempDir(), "push.sh")
	mustWriteFile(t, path, []byte(script))
	shimDir := t.TempDir()
	shimPath := filepath.Join(shimDir, "git")
	mustWriteFile(t, shimPath, []byte(pushNoUpdateShim(t)))
	if err := os.Chmod(shimPath, 0o755); err != nil {
		t.Fatalf("chmod the git shim: %v", err)
	}
	cmd := exec.Command("sh", path)
	cmd.Env = stubEnv(t, shimDir, "")
	outB, cmdErr := cmd.CombinedOutput()
	out := string(outB)
	rc := 0
	if cmdErr != nil {
		if ee, ok := cmdErr.(*exec.ExitError); ok {
			rc = ee.ExitCode()
		} else {
			t.Fatalf("running the push script: %v", cmdErr)
		}
	}
	// The stub must have fake-succeeded: the delivery branch is absent from
	// the remote.
	if ref, err := exec.Command("git", "-C", remoteGit, "rev-parse", "refs/heads/"+branch).CombinedOutput(); err == nil {
		t.Fatalf("the stub must NOT have updated the remote (stub bug); ref at %s", strings.TrimSpace(string(ref)))
	}
	if rc != 1 {
		t.Fatalf("the mismatch gate must exit 1; got %d; output: %s", rc, out)
	}
	if !strings.Contains(out, "the remote ref does not carry the pinned commit") {
		t.Fatalf("the mismatch gate must print the refusal message; output: %s", out)
	}
	if !strings.Contains(out, "refusing to report delivery") {
		t.Fatalf("the mismatch gate must refuse delivery; output: %s", out)
	}
	if _, err := os.Stat(termFile); !os.IsNotExist(err) {
		t.Fatalf("the mismatched push must NOT write the termination log (delivery must not be reported); stat err=%v; output: %s", err, out)
	}
}

// TestDeliverProxyRetryRendering checks the rendering gate: an external repo
// renders the retry helper (clone-base + push), an in-cluster repo renders
// the DIRECT scripts with no retry helper at all (byte-unchanged behaviour),
// and every rendered script is valid POSIX sh (sh -n). The retry budget must
// also fit the Job's active deadline (ADR-0014: 24 × 5s = 120s of 600s).
func TestDeliverProxyRetryRendering(t *testing.T) {
	r := &LoopReconciler{CNIProber: testCNIProber()}

	if want := deliverProxyRetryAttempts * deliverProxyRetryDelaySeconds; want != 120 {
		t.Fatalf("retry budget is %ds; want 120s (the ADR-0014 budget)", want)
	}
	if int64(deliverProxyRetryAttempts*deliverProxyRetryDelaySeconds) > deliverJobActiveDeadlineSeconds/5 {
		t.Fatalf("retry budget %ds exceeds the ADR ceiling (1/5 of the %ds Job active deadline)", deliverProxyRetryAttempts*deliverProxyRetryDelaySeconds, deliverJobActiveDeadlineSeconds)
	}

	external := proxyRetryLoopFixture("render1", "0123456789abcdef0123456789abcdef01234567")
	inCluster := proxyRetryLoopFixture("render2", "0123456789abcdef0123456789abcdef01234567")
	inCluster.Spec.Workspace.Repo = inClusterRepoURL

	cases := []struct {
		name     string
		clone    string
		push     string
		wantHelp bool
	}{
		{
			name:     "external",
			clone:    deliverContainerScript(t, r.deliverCloneBaseContainer(external)),
			push:     deliverContainerScript(t, r.deliverPushContainer(external, external.Status.CurrentVerify.VerifiedCommit, deliverBranchName(deliverBranchPrefix(external), external.Name, string(external.UID)), baseBranch)),
			wantHelp: true,
		},
		{
			name:     "in-cluster",
			clone:    deliverContainerScript(t, r.deliverCloneBaseContainer(inCluster)),
			push:     deliverContainerScript(t, r.deliverPushContainer(inCluster, inCluster.Status.CurrentVerify.VerifiedCommit, deliverBranchName(deliverBranchPrefix(inCluster), inCluster.Name, string(inCluster.UID)), baseBranch)),
			wantHelp: false,
		},
	}
	for _, tc := range cases {
		for _, which := range []struct {
			kind   string
			script string
		}{
			{"clone-base", tc.clone}, {"push", tc.push},
		} {
			if got := strings.Contains(which.script, "dpr_"); got != tc.wantHelp {
				t.Fatalf("%s repo %s script: retry helper present = %v; want %v", tc.name, which.kind, got, tc.wantHelp)
			}
			// Every rendered script must be valid POSIX sh (the pod runs it
			// with sh -c; a typo here is a Job that dies before doing work).
			path := filepath.Join(t.TempDir(), tc.name+"-"+which.kind+".sh")
			mustWriteFile(t, path, []byte(which.script))
			if out, err := exec.Command("sh", "-n", path).CombinedOutput(); err != nil {
				t.Fatalf("%s %s script is not valid sh: %v; output: %s", tc.name, which.kind, err, string(out))
			}
		}
	}

	// The ADR termination line must be present in the rendered helper text
	// (positive control for the execution specs' assertion on the same line).
	externalClone := deliverContainerScript(t, r.deliverCloneBaseContainer(external))
	if !strings.Contains(externalClone, deliverProxyRetryExhaustedLine) {
		t.Fatalf("rendered helper missing the ADR termination line %q", deliverProxyRetryExhaustedLine)
	}
}
