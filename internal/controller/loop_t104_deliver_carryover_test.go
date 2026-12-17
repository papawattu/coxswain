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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// T-104: PR carryover — one open PR per Loop name.
//
// The deliver push script must (1) treat a failed open-PR lookup as a
// deliver error — FAIL CLOSED: a swallowed lookup (the old `|| EXISTING=""`
// degenerate) opened a duplicate PR for the branch, the T-72 class (one
// task delivered as two PRs) — and (2) close the SUPERSEDED PRs before
// creating (or reusing) its own: every open PR whose head ref carries this
// Loop name's delivery-branch prefix (<prefix><loop-name>, I81) belongs to
// an earlier instance of the same Loop name; after a successful delivery
// at most ONE open PR per Loop name remains. Each closure is recorded in
// the termination log (superseded=<n,...>), in a Loop Event per PR (the
// operator) and, on the create path, in the new PR body
// ("supersedes #N, closed").
//
// Like TestDeliverPushScriptExecutes, the exec specs run the REAL rendered
// push script (deliverPushContainer) with sh, against a local bare git
// remote and an httptest provider-API stand-in that records every call.

// t104LoopName / t104UID: the fixtures' Loop name and UID. The delivery
// branch is <prefix><loop-name>-<uid8> (I81): coxswain/pushtask1-aaaabbbb.
// The Loop name's delivery-branch prefix is coxswain/pushtask1: an earlier
// instance of the same name pushed coxswain/pushtask1-<OTHER-uid8> — those
// open PRs are the superseded ones the push must close.
const (
	t104LoopName = "pushtask1"
	t104UID      = "aaaabbbb11112222" // uid8: aaaabbbb
)

// t104APICall records one provider-API call the fake stand-in saw.
type t104APICall struct {
	method string
	path   string
	body   string
}

// newFakeCarryoverAPI stands up the provider API stand-in for the carryover
// specs. BOTH GET /pulls variants (the head=... idempotency lookup and the
// state=open one-page list) serve the SAME configured open-PR list — the
// script filters client-side (the provider's head= filter is a
// convenience, not the script's trust boundary). pullGETStatus non-zero
// makes GET /pulls return that status (the fail-closed lookup specs);
// pullGETBody non-empty overrides the list body with that raw body (the
// non-JSON lookup spec). pullPATCHStatus non-zero makes a PATCH
// /pulls/<n> return that status (the fail-closed close spec). POST /pulls
// (create) returns PR number 8 with the provider's own html_url.
func newFakeCarryoverAPI(t *testing.T, openPRList string, pullGETStatus int, pullGETBody string, pullPATCHStatus int) (apiBase string, calls *[]t104APICall) {
	t.Helper()
	var mu sync.Mutex
	var seen []t104APICall
	repoPath := "/repos/samples/gocli"
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, t104APICall{method: r.Method, path: r.URL.Path, body: string(b)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == repoPath:
			_, _ = fmt.Fprintf(w, `{"name":"gocli","default_branch":"main"}`)
		case r.Method == http.MethodGet && r.URL.Path == repoPath+"/pulls":
			if pullGETStatus != 0 {
				w.WriteHeader(pullGETStatus)
				return
			}
			if pullGETBody != "" {
				_, _ = w.Write([]byte(pullGETBody))
				return
			}
			_, _ = w.Write([]byte(openPRList))
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, repoPath+"/pulls/"):
			if pullPATCHStatus != 0 {
				w.WriteHeader(pullPATCHStatus)
				return
			}
			_, _ = w.Write([]byte(`{"number":0,"state":"closed","html_url":"http://gitea.example:3000/samples/gocli/pulls/0"}`))
		case r.Method == http.MethodPost && r.URL.Path == repoPath+"/pulls":
			_, _ = fmt.Fprint(w, `{"number":8,"state":"open","draft":true,"html_url":"http://gitea.example:3000/samples/gocli/pulls/8"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL, &seen
}

// t104GitFixtures builds the git fixtures for the carryover exec specs
// exactly as TestDeliverPushScriptExecutes does: a local bare remote (the
// origin the push pushes to) with the base branch, an agent repo (base
// commit + one agent commit = the pinned verifiedCommit), and a scratch
// clone at the pinned commit (clone-base + import-agent's end state, with
// origin pointed at the bare remote).
func t104GitFixtures(t *testing.T) (scratch, verifySHA string) {
	t.Helper()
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
	verifySHA = gitSHA(t, agentRepo)

	scratch = t.TempDir()
	mustGit(t, scratch, "clone", "-q", remoteGit, ".")
	mustGit(t, scratch, "-c", "protocol.file.allow=always", "-c", "core.hooksPath=/dev/null",
		"fetch", "file://"+agentRepo+"/.git", verifySHA)
	mustGit(t, scratch, "checkout", "-q", "--detach", verifySHA)
	if got := gitSHA(t, scratch); got != verifySHA {
		t.Fatalf("scratch HEAD is %s; want the pinned verified commit %s", got, verifySHA)
	}
	mustGit(t, scratch, "remote", "set-url", "origin", remoteGit)
	return scratch, verifySHA
}

// t104AssertNoCreate fails the test when the stub recorded a PR-create
// POST — the fail-closed refusals (a failed lookup, a failed close) must
// never reach the create.
func t104AssertNoCreate(t *testing.T, calls *[]t104APICall) {
	t.Helper()
	for _, c := range *calls {
		if c.method == http.MethodPost && c.path == "/repos/samples/gocli/pulls" {
			t.Fatalf("the refusal must not create a PR; the stub saw POST /pulls: %v", c)
		}
	}
}

// t104ReadTerm parses the termination-log file the push script wrote (the
// stand-in for /dev/termination-log) with the operator's strict parser.
func t104ReadTerm(t *testing.T, termFile string, loop *coxv1alpha1.Loop) deliverOutcome {
	t.Helper()
	termBytes, err := os.ReadFile(termFile)
	if err != nil {
		t.Fatalf("read the termination log: %v", err)
	}
	outcome, ok, parseErr := parseDeliverTermination(string(termBytes), loop)
	if !ok {
		t.Fatalf("the termination message did not parse: %v; message: %q", parseErr, string(termBytes))
	}
	return outcome
}

// t104Loop is the carryover fixtures' Loop: the Gitea-compatible example
// repo, delivery by PR, named t104LoopName with UID t104UID.
func t104Loop(verifySHA string) *coxv1alpha1.Loop {
	return &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: t104LoopName, UID: types.UID(t104UID)},
		Spec: coxv1alpha1.LoopSpec{
			Goal: "T-104 carryover fixture goal",
			Workspace: coxv1alpha1.Workspace{
				Repo:                testGiteaExampleRepoURL,
				Ref:                 baseBranch,
				GitCredentialSecret: testCredSecretName,
			},
			Delivery: &coxv1alpha1.DeliveryConfig{Mode: coxv1alpha1.DeliveryModePullRequest},
		},
		Status: coxv1alpha1.LoopStatus{
			CurrentVerify: &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: verifySHA},
		},
	}
}

// t104Run extracts the REAL rendered push script, rewrites the pod paths
// to the test stand-ins (scratch, /workspace-creds, the deliver-auth
// tmpfs, /dev/termination-log, and the API base), runs it with sh, and
// returns its combined output and exit error. termFile is the stand-in
// for /dev/termination-log (the operator would read the pod's termination
// message; the specs read the file the script wrote).
func t104Run(t *testing.T, r *LoopReconciler, loop *coxv1alpha1.Loop, verifySHA, branch, scratch, credsDir, apiBase, termFile string) (string, error) {
	t.Helper()
	pushScript := deliverContainerScript(t, r.deliverPushContainer(loop, verifySHA, branch, baseBranch))
	pushScript = strings.ReplaceAll(pushScript, deliverScratchPath, scratch)
	pushScript = strings.ReplaceAll(pushScript, "/workspace-creds", credsDir)
	pushScript = strings.ReplaceAll(pushScript, deliverAuthPath, t.TempDir()) // the curl -K config file's tmpfs stand-in
	pushScript = strings.ReplaceAll(pushScript, "/dev/termination-log", termFile)
	wantAPIBase := "'" + deliverAPIBase(testGiteaExampleRepoURL, deliverProviderGitea) + "'"
	if !strings.Contains(pushScript, wantAPIBase) {
		t.Fatalf("push script does not carry the expected API_BASE %q (did the shape change?)", wantAPIBase)
	}
	pushScript = strings.ReplaceAll(pushScript, wantAPIBase, "'"+apiBase+"'")
	pushPath := filepath.Join(t.TempDir(), "push.sh")
	mustWriteFile(t, pushPath, []byte(pushScript))
	out, err := exec.Command("sh", pushPath).CombinedOutput()
	return string(out), err
}

// TestDeliverPushScriptFailClosedLookup (T-104 AC1): a failed open-PR
// lookup is a deliver error. The lookup call exits non-zero (an HTTP
// error — curl -f on a 5xx; a timeout is the same class: curl exit 28,
// the same `|| exit 1` refusal) or returns a NON-JSON body (the provider
// error page): the push script must exit non-zero and NO PR is created
// (the stub records no POST /pulls, no PATCH). This must FAIL on the
// pre-T-104 script: its `|| EXISTING=""` degenerated a lookup error to
// "no open PR" and created a duplicate PR (the T-72 class).
func TestDeliverPushScriptFailClosedLookup(t *testing.T) {
	r := &LoopReconciler{CNIProber: testCNIProber()}
	scratch, verifySHA := t104GitFixtures(t)
	loop := t104Loop(verifySHA)
	branch := deliverBranchName(deliverBranchPrefix(loop), t104LoopName, t104UID)
	credsDir := t.TempDir()
	mustWriteFile(t, filepath.Join(credsDir, workspaceCredsUsernameKey), []byte("samples"))
	mustWriteFile(t, filepath.Join(credsDir, workspaceCredsPasswordKey), []byte("s3cret-pw"))

	// The open-PR list the fake serves when healthy: an open PR for a
	// DIFFERENT Loop name (the positive control's only open PR — nothing
	// to close, so the healthy run is a plain create).
	otherOpen := `[{"number":5,"state":"open","html_url":"http://gitea.example:3000/samples/gocli/pulls/5","head":{"ref":"coxswain/otherloop-ccccdddd"}}]`

	t.Run("HTTP error on the lookup: refuse, no PR created", func(t *testing.T) {
		apiBase, calls := newFakeCarryoverAPI(t, otherOpen, http.StatusInternalServerError, "", 0)
		out, err := t104Run(t, r, loop, verifySHA, branch, scratch, credsDir, apiBase, filepath.Join(t.TempDir(), "termination-log"))
		if err == nil {
			t.Fatalf("with an HTTP error on the open-PR lookup the push must fail (exit non-zero); it exited 0: %s", out)
		}
		t104AssertNoCreate(t, calls)
		for _, c := range *calls {
			if c.method == http.MethodPatch {
				t.Fatalf("a failed lookup must not close anything either; the stub saw PATCH %s", c.path)
			}
		}
		if !strings.Contains(out, "refusing") {
			t.Fatalf("the refusal must be logged (the deliver error); output: %s", out)
		}
	})

	t.Run("non-JSON body on the lookup: refuse, no PR created", func(t *testing.T) {
		apiBase, calls := newFakeCarryoverAPI(t, otherOpen, 0, "<html>Internal Server Error</html>", 0)
		out, err := t104Run(t, r, loop, verifySHA, branch, scratch, credsDir, apiBase, filepath.Join(t.TempDir(), "termination-log"))
		if err == nil {
			t.Fatalf("with a non-JSON body on the open-PR lookup the push must fail (exit non-zero); it exited 0: %s", out)
		}
		t104AssertNoCreate(t, calls)
		for _, c := range *calls {
			if c.method == http.MethodPatch {
				t.Fatalf("a non-JSON lookup body must not close anything either; the stub saw PATCH %s", c.path)
			}
		}
		if !strings.Contains(out, "refusing") {
			t.Fatalf("the refusal must be logged (the deliver error); output: %s", out)
		}
	})

	// Positive control: the SAME harness with a healthy lookup (a valid
	// JSON list) still exits 0 and creates the PR — proving the two
	// failures above are caused by the lookup response, not the harness.
	t.Run("positive control: a healthy lookup still creates the PR", func(t *testing.T) {
		apiBase, calls := newFakeCarryoverAPI(t, otherOpen, 0, "", 0)
		out, err := t104Run(t, r, loop, verifySHA, branch, scratch, credsDir, apiBase, filepath.Join(t.TempDir(), "termination-log"))
		if err != nil {
			t.Fatalf("with a healthy lookup the push must succeed; err: %v, output: %s", err, out)
		}
		posts := 0
		for _, c := range *calls {
			if c.method == http.MethodPost && c.path == "/repos/samples/gocli/pulls" {
				posts++
			}
		}
		if posts != 1 {
			t.Fatalf("the healthy run must create exactly one PR; POSTs: %d (calls: %+v)", posts, *calls)
		}
	})
}

// t104PostBodies returns the number of create-PR POSTs the stub saw and
// the last POST's body (the PR-create payload the closure record lands in).
func t104PostBodies(calls []t104APICall) (int, string) {
	var n int
	var body string
	for _, c := range calls {
		if c.method == http.MethodPost && c.path == "/repos/samples/gocli/pulls" {
			n++
			body = c.body
		}
	}
	return n, body
}

// TestDeliverPushScriptClosesSupersededPR (T-104 AC2): before creating
// (and when reusing) its PR, the script closes every open PR whose head
// ref carries this Loop name's delivery-branch prefix (coxswain/pushtask1
// — an earlier instance of the SAME Loop name), and records each closure
// (the termination line superseded= and, on the create path, the PR
// body's "supersedes #N, closed"). Open PRs for a DIFFERENT Loop name,
// and the PR for the current branch, are NOT closed (positive controls).
func TestDeliverPushScriptClosesSupersededPR(t *testing.T) {
	r := &LoopReconciler{CNIProber: testCNIProber()}
	scratch, verifySHA := t104GitFixtures(t)
	loop := t104Loop(verifySHA)
	branch := deliverBranchName(deliverBranchPrefix(loop), t104LoopName, t104UID)
	const (
		otherRef      = "coxswain/otherloop-ccccdddd" // a DIFFERENT Loop name
		supersededRef = "coxswain/pushtask1-eeeeffff" // an earlier instance of THIS name
	)
	credsDir := t.TempDir()
	mustWriteFile(t, filepath.Join(credsDir, workspaceCredsUsernameKey), []byte("samples"))
	mustWriteFile(t, filepath.Join(credsDir, workspaceCredsPasswordKey), []byte("s3cret-pw"))

	patchesTo := func(calls []t104APICall) []string {
		var out []string
		for _, c := range calls {
			if c.method == http.MethodPatch {
				out = append(out, c.path)
			}
		}
		return out
	}

	t.Run("create path: the superseded PR is closed and recorded", func(t *testing.T) {
		// No open PR for the current branch (create path); the list holds
		// the other Loop name's PR (#5) and an earlier instance's PR (#6).
		openList := `[{"number":5,"state":"open","html_url":"http://gitea.example:3000/samples/gocli/pulls/5","head":{"ref":"` + otherRef + `"}},` +
			`{"number":6,"state":"open","html_url":"http://gitea.example:3000/samples/gocli/pulls/6","head":{"ref":"` + supersededRef + `"}}]`
		apiBase, calls := newFakeCarryoverAPI(t, openList, 0, "", 0)
		termFile := filepath.Join(t.TempDir(), "termination-log")
		out, err := t104Run(t, r, loop, verifySHA, branch, scratch, credsDir, apiBase, termFile)
		if err != nil {
			t.Fatalf("push failed; want 0. err: %v, output: %s", err, out)
		}
		// The superseded PR (#6) is closed by PATCH with state=closed; the
		// other Loop name's PR (#5) is NOT touched.
		patched := patchesTo(*calls)
		if len(patched) != 1 || patched[0] != "/repos/samples/gocli/pulls/6" {
			t.Fatalf("exactly one PATCH to /pulls/6 (the superseded PR) is wanted; saw: %v", patched)
		}
		for _, c := range *calls {
			if c.method == http.MethodPatch && !strings.Contains(c.body, `"state":"closed"`) {
				t.Fatalf("the close must PATCH state=closed; body: %s", c.body)
			}
		}
		// The create POST happened once, and its body carries the closure
		// record: "supersedes #6, closed".
		posts, postBody := t104PostBodies(*calls)
		if posts != 1 {
			t.Fatalf("the create path must POST exactly once; POSTs: %d", posts)
		}
		if !strings.Contains(postBody, `supersedes #6, closed`) {
			t.Fatalf("the created PR body must record the closure (\"supersedes #6, closed\"); body: %s", postBody)
		}
		// The termination log records the closure (superseded=6) and
		// parses STRICTLY with the closed number in the outcome.
		outcome := t104ReadTerm(t, termFile, loop)
		if len(outcome.Superseded) != 1 || outcome.Superseded[0] != 6 {
			t.Fatalf("outcome.Superseded = %v; want [6] (the closed superseded PR)", outcome.Superseded)
		}
		if outcome.PRNumber != 8 {
			t.Fatalf("termination prNumber %d; want the CREATED PR's number 8", outcome.PRNumber)
		}
	})

	t.Run("reuse path: the superseded PR is closed, the branch's PR is reused", func(t *testing.T) {
		// An open PR for the CURRENT branch (#7) — the reuse path — plus
		// the other name's PR (#5) and the earlier instance's PR (#6).
		openList := `[{"number":5,"state":"open","html_url":"http://gitea.example:3000/samples/gocli/pulls/5","head":{"ref":"` + otherRef + `"}},` +
			`{"number":6,"state":"open","html_url":"http://gitea.example:3000/samples/gocli/pulls/6","head":{"ref":"` + supersededRef + `"}},` +
			`{"number":7,"state":"open","html_url":"http://gitea.example:3000/samples/gocli/pulls/7","head":{"ref":"` + branch + `"}}]`
		apiBase, calls := newFakeCarryoverAPI(t, openList, 0, "", 0)
		termFile := filepath.Join(t.TempDir(), "termination-log")
		out, err := t104Run(t, r, loop, verifySHA, branch, scratch, credsDir, apiBase, termFile)
		if err != nil {
			t.Fatalf("push failed; want 0. err: %v, output: %s", err, out)
		}
		// #6 is closed; #7 (the current branch's PR — REUSED, not closed)
		// and #5 (the other Loop name) are NOT touched.
		patched := patchesTo(*calls)
		if len(patched) != 1 || patched[0] != "/repos/samples/gocli/pulls/6" {
			t.Fatalf("exactly one PATCH to /pulls/6 is wanted (the current branch's PR #7 is reused, not closed; #5 is another Loop name); saw: %v", patched)
		}
		for _, c := range *calls {
			if c.method == http.MethodPost && c.path == "/repos/samples/gocli/pulls" {
				t.Fatalf("the reuse path must NOT create a PR; the stub saw POST /pulls: %v", c)
			}
		}
		outcome := t104ReadTerm(t, termFile, loop)
		if outcome.PRNumber != 7 {
			t.Fatalf("termination prNumber %d; want the REUSED PR's number 7", outcome.PRNumber)
		}
		if len(outcome.Superseded) != 1 || outcome.Superseded[0] != 6 {
			t.Fatalf("outcome.Superseded = %v; want [6]", outcome.Superseded)
		}
	})

	// Positive control: an open PR for a DIFFERENT Loop name is not
	// closed, and the run records no closure.
	t.Run("positive control: a different Loop name's PR is not closed", func(t *testing.T) {
		openList := `[{"number":5,"state":"open","html_url":"http://gitea.example:3000/samples/gocli/pulls/5","head":{"ref":"` + otherRef + `"}}]`
		apiBase, calls := newFakeCarryoverAPI(t, openList, 0, "", 0)
		termFile := filepath.Join(t.TempDir(), "termination-log")
		out, err := t104Run(t, r, loop, verifySHA, branch, scratch, credsDir, apiBase, termFile)
		if err != nil {
			t.Fatalf("push failed; want 0. err: %v, output: %s", err, out)
		}
		if patched := patchesTo(*calls); len(patched) != 0 {
			t.Fatalf("a different Loop name's open PR must NOT be closed; saw PATCHes: %v", patched)
		}
		outcome := t104ReadTerm(t, termFile, loop)
		if len(outcome.Superseded) != 0 {
			t.Fatalf("outcome.Superseded = %v; want none (nothing was closed)", outcome.Superseded)
		}
	})

	// Positive control (adjacent names): the startswith(prefix+"-") boundary
	// pins the Loop NAME, not the name's string prefix — an open PR for the
	// Loop name "pushtask10" (head coxswain/pushtask10-…) must NOT be closed
	// while delivering "pushtask1": "pushtask10" shares the name's string
	// prefix but is a different name (the dogfood naming shows adjacent
	// names happen: t-72-1 vs t-72-10).
	t.Run("positive control: an adjacent name's PR (pushtask10 vs pushtask1) is not closed", func(t *testing.T) {
		const adjacentRef = "coxswain/pushtask10-abcdef12" // a DIFFERENT Loop name sharing pushtask1's string prefix
		openList := `[{"number":9,"state":"open","html_url":"http://gitea.example:3000/samples/gocli/pulls/9","head":{"ref":"` + adjacentRef + `"}}]`
		apiBase, calls := newFakeCarryoverAPI(t, openList, 0, "", 0)
		termFile := filepath.Join(t.TempDir(), "termination-log")
		out, err := t104Run(t, r, loop, verifySHA, branch, scratch, credsDir, apiBase, termFile)
		if err != nil {
			t.Fatalf("push failed; want 0. err: %v, output: %s", err, out)
		}
		if patched := patchesTo(*calls); len(patched) != 0 {
			t.Fatalf("an adjacent name's open PR (pushtask10) must NOT be closed while delivering pushtask1; saw PATCHes: %v", patched)
		}
		outcome := t104ReadTerm(t, termFile, loop)
		if len(outcome.Superseded) != 0 {
			t.Fatalf("outcome.Superseded = %v; want none (the adjacent name's PR was not closed)", outcome.Superseded)
		}
	})
}

// TestDeliverPushScriptCloseFailureControl (T-104 AC2 close-failure
// control): a close PATCH that fails (the provider refuses) aborts the
// push — a superseded PR left open would break the invariant, and the
// create must not run over it (the stub records no POST to /pulls). A
// retry after the close succeeds (the bounded ADR-0014 deliver retries:
// the Job restarts the push container) completes the delivery with the
// supersession line.
func TestDeliverPushScriptCloseFailureControl(t *testing.T) {
	r := &LoopReconciler{CNIProber: testCNIProber()}
	scratch, verifySHA := t104GitFixtures(t)
	loop := t104Loop(verifySHA)
	branch := deliverBranchName(deliverBranchPrefix(loop), t104LoopName, t104UID)
	const supersededRef = "coxswain/pushtask1-eeeeffff" // an earlier instance of THIS name
	credsDir := t.TempDir()
	mustWriteFile(t, filepath.Join(credsDir, workspaceCredsUsernameKey), []byte("samples"))
	mustWriteFile(t, filepath.Join(credsDir, workspaceCredsPasswordKey), []byte("s3cret-pw"))

	openList := `[{"number":6,"state":"open","html_url":"http://gitea.example:3000/samples/gocli/pulls/6","head":{"ref":"` + supersededRef + `"}}]`
	// Attempt 1: the close PATCH fails (the provider refuses) -> the push
	// exits with the deliver error and creates NO PR (the stub records no
	// POST /pulls). The branch push itself succeeded, and PR #6 is still
	// open — the state the retry sees.
	apiBase, calls := newFakeCarryoverAPI(t, openList, 0, "", http.StatusInternalServerError)
	out, err := t104Run(t, r, loop, verifySHA, branch, scratch, credsDir, apiBase, filepath.Join(t.TempDir(), "termination-log"))
	if err == nil {
		t.Fatalf("with a failed close the push must fail (exit non-zero); it exited 0: %s", out)
	}
	t104AssertNoCreate(t, calls)
	if !strings.Contains(out, "refusing") {
		t.Fatalf("the refusal must be logged; output: %s", out)
	}
	// Retry after the close succeeds (the provider is healthy on the retry;
	// the list still reports #6 open — the failed close left it open): the
	// delivery COMPLETES with the supersession line.
	apiBase2, calls2 := newFakeCarryoverAPI(t, openList, 0, "", 0)
	termFile2 := filepath.Join(t.TempDir(), "termination-log")
	out2, err2 := t104Run(t, r, loop, verifySHA, branch, scratch, credsDir, apiBase2, termFile2)
	if err2 != nil {
		t.Fatalf("the retry after the close succeeds must complete the delivery; err: %v, output: %s", err2, out2)
	}
	var patched2 []string
	for _, c := range *calls2 {
		if c.method == http.MethodPatch {
			patched2 = append(patched2, c.path)
		}
	}
	if len(patched2) != 1 || patched2[0] != "/repos/samples/gocli/pulls/6" {
		t.Fatalf("the retry must close the superseded PR (PATCH /pulls/6); saw: %v", patched2)
	}
	posts, postBody := t104PostBodies(*calls2)
	if posts != 1 {
		t.Fatalf("the retry must create exactly one PR; POSTs: %d", posts)
	}
	if !strings.Contains(postBody, `supersedes #6, closed`) {
		t.Fatalf("the retry's created PR body must carry the supersession line (\"supersedes #6, closed\"); body: %s", postBody)
	}
	outcome := t104ReadTerm(t, termFile2, loop)
	if len(outcome.Superseded) != 1 || outcome.Superseded[0] != 6 {
		t.Fatalf("the retry's outcome.Superseded = %v; want [6]", outcome.Superseded)
	}
	if outcome.PRNumber != 8 {
		t.Fatalf("the retry's termination prNumber %d; want the created PR's number 8", outcome.PRNumber)
	}
}

// TestDeliverPushScriptCarriesFailClosedCarryover (T-104, static): the
// REAL rendered push script must carry the fail-closed lookup (the old
// `|| EXISTING=""` degenerate — a lookup error swallowed to "no open PR"
// — is gone) and the superseded close (the one-page open-PR list, the
// per-PR close, and the superseded= termination line). Mutation M2:
// restore `|| EXISTING=""` and this spec FAILS (the rendered script
// carries the unsafe degenerate again).
func TestDeliverPushScriptCarriesFailClosedCarryover(t *testing.T) {
	r := &LoopReconciler{CNIProber: testCNIProber()}
	loop := t104Loop("0000000000000000000000000000000000000000")
	branch := deliverBranchName(deliverBranchPrefix(loop), t104LoopName, t104UID)
	script := deliverContainerScript(t, r.deliverPushContainer(loop, "0000000000000000000000000000000000000000", branch, baseBranch))

	if strings.Contains(script, `|| EXISTING=""`) {
		t.Fatal("the push script still carries the unsafe lookup degenerate `|| EXISTING=\"\"` (a lookup error must be a deliver error — fail-closed; the old degenerate opened a duplicate PR, the T-72 class)")
	}
	for _, want := range []string{
		"fail-closed: a lookup blip must not open a duplicate PR",
		"superseded check",
		"one-open-PR-per-Loop-name invariant",
		`echo "superseded=${SUPP_CLOSED}"`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("the push script must carry %q (T-104: fail-closed lookup + close-superseded)", want)
		}
	}
}

// TestParseDeliverTerminationSuperseded (T-104): the termination message
// carries an OPTIONAL fifth line, superseded=<comma-separated PR numbers>
// (the superseded PRs the push closed). Absent or empty means none; a
// malformed entry is a malformed message (the operator's trust boundary
// is strict, like the other four lines).
func TestParseDeliverTerminationSuperseded(t *testing.T) {
	loop := &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: "urltask1"},
		Spec: coxv1alpha1.LoopSpec{
			Workspace: coxv1alpha1.Workspace{Repo: "http://gitea.samples.svc:3000/samples/gocli.git"},
			Delivery:  &coxv1alpha1.DeliveryConfig{Mode: coxv1alpha1.DeliveryModePullRequest},
		},
		Status: coxv1alpha1.LoopStatus{CurrentVerify: &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: "1111111111111111111111111111111111111111"}},
	}
	branch := deliverBranchName(deliverBranchPrefix(loop), loop.Name, string(loop.UID))
	base := "branch=" + branch + "\ncommit=1111111111111111111111111111111111111111\nprNumber=1\nprURL=http://gitea.samples.svc:3000/samples/gocli/pulls/1\n"

	cases := []struct {
		name    string
		msg     string
		wantOK  bool
		wantSup []int64
	}{
		{name: "absent line: no superseded (the pre-T-104 message shape)", msg: base, wantOK: true},
		{name: "empty line: no superseded", msg: base + "superseded=\n", wantOK: true},
		{name: "one closed PR", msg: base + "superseded=6\n", wantOK: true, wantSup: []int64{6}},
		{name: "two closed PRs", msg: base + "superseded=6,9\n", wantOK: true, wantSup: []int64{6, 9}},
		{name: "a non-numeric entry is a malformed message", msg: base + "superseded=6,x\n", wantOK: false},
		{name: "a zero is not a PR number", msg: base + "superseded=0\n", wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome, ok, err := parseDeliverTermination(tc.msg, loop)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v; want %v (err: %v)", ok, tc.wantOK, err)
			}
			if !ok {
				if err == nil {
					t.Fatal("a rejected message must carry the specific validation failure (non-nil error)")
				}
				return
			}
			if len(outcome.Superseded) != len(tc.wantSup) {
				t.Fatalf("outcome.Superseded = %v; want %v", outcome.Superseded, tc.wantSup)
			}
			for i := range tc.wantSup {
				if outcome.Superseded[i] != tc.wantSup[i] {
					t.Fatalf("outcome.Superseded = %v; want %v", outcome.Superseded, tc.wantSup)
				}
			}
		})
	}
}

// TestDeliverSupersededEvents (T-104): each closed superseded PR is
// recorded in a Loop Event (the closure record beside the provider's
// durable PR record — status.delivery names the delivered PR; the Events
// name the closed ones). No closure: no event.
func TestDeliverSupersededEvents(t *testing.T) {
	loop := t104Loop("0000000000000000000000000000000000000000")

	t.Run("one event per closed PR", func(t *testing.T) {
		recorder := record.NewFakeRecorder(16)
		r := &LoopReconciler{CNIProber: testCNIProber(), Recorder: recorder}
		deliverSupersededEvents(r, loop, deliverOutcome{Superseded: []int64{6, 9}})
		var got []string
		for i := range 2 {
			select {
			case e := <-recorder.Events:
				got = append(got, e)
			case <-time.After(200 * time.Millisecond):
				t.Fatalf("only %d of 2 SupersededPRClosed events recorded: %v", i, got)
			}
		}
		if !strings.Contains(got[0], "PR 6") || !strings.Contains(got[0], "SupersededPRClosed") {
			t.Fatalf("the first event must record the closure of PR 6 (reason SupersededPRClosed); got: %q", got[0])
		}
		if !strings.Contains(got[1], "PR 9") {
			t.Fatalf("the second event must record the closure of PR 9; got: %q", got[1])
		}
	})

	t.Run("no closure: no event", func(t *testing.T) {
		recorder := record.NewFakeRecorder(1)
		r := &LoopReconciler{CNIProber: testCNIProber(), Recorder: recorder}
		deliverSupersededEvents(r, loop, deliverOutcome{})
		select {
		case e := <-recorder.Events:
			t.Fatalf("no closure must record no event; got: %q", e)
		default:
		}
	})
}
