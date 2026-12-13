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
	"strings"
	"testing"
)

// T-50 AC4 (spec docs/specs/workspace-repo-failure-surfacing.md): with
// spec.workspace.repo == "" the clone, delivery and verify pre-check failure
// messages are byte-identical to the PRE-change wording. The pre-change
// strings are recorded verbatim from origin/main (1f2fe04):
//   - loop_clone_job.go:319
//   - loop_deliver_job.go:939
//   - loop_verify_job.go:2896
//
// A byte comparison (not a Contains) catches any accidental rewording — the
// rewording is only allowed when the host clause is present.
const (
	t50PreT50CloneMsg   = "the clone Job t50clone-clone failed (the git clone did not complete within its retries); the sandbox is held Suspended; delete the clone Job to re-run the clone now (a finished Job expires after 24h and the clone then runs again)"
	t50PreT50DeliverMsg = "deliver Job t50deliver-deliver failed (no retry: one Job per verifiedCommit; re-run delivery with the coxswain.io/redeliver annotation — I52)"
	t50PreT50VerifyMsg  = "the verify Job failed before the acceptance checks ran (no check init terminated; the Job condition is Failed) — the verify infrastructure failed, not the agent's work"
)

func TestT50CloneMessageNoRepoIsByteIdenticalToPreT50(t *testing.T) {
	for _, repo := range []string{"", "relative/path.git"} {
		// "" (no repo) and a URL with no host both omit the clause.
		if got := cloneTerminalFailureMessage("t50clone-clone", "t50clone", repo); got != t50PreT50CloneMsg {
			t.Errorf("clone message for repo %q is not byte-identical to the pre-T-50 text:\ngot:  %s\nwant: %s", repo, got, t50PreT50CloneMsg)
		}
	}
}

func TestT50DeliverMessageNoRepoIsByteIdenticalToPreT50(t *testing.T) {
	for _, repo := range []string{"", "relative/path.git"} {
		if got := deliverTerminalFailureMessage("t50deliver", repo); got != t50PreT50DeliverMsg {
			t.Errorf("deliver message for repo %q is not byte-identical to the pre-T-50 text:\ngot:  %s\nwant: %s", repo, got, t50PreT50DeliverMsg)
		}
	}
}

func TestT50VerifyPreCheckMessageNoRepoIsByteIdenticalToPreT50(t *testing.T) {
	for _, repo := range []string{"", "relative/path.git"} {
		if got := verifyInfraFailureMessage(nil, nil, "", 0, false, "t50verify", repo); got != t50PreT50VerifyMsg {
			t.Errorf("verify pre-check message for repo %q is not byte-identical to the pre-T-50 text:\ngot:  %s\nwant: %s", repo, got, t50PreT50VerifyMsg)
		}
	}
}

// TestT50MessagesWithRepoNameTheHostAndPointers: with a repo, each message
// names the host as the TARGET of the failed operation and points at the
// evidence (the Job's pod log + the per-Loop DNS forwarder's audit record),
// and makes no DNS cause claim (AC4's positive side + the AC5 wording rule).
func TestT50MessagesWithRepoNameTheHostAndPointers(t *testing.T) {
	repo := "http://gitea.samples.svc:3000/samples/gocli.git"

	clone := cloneTerminalFailureMessage("t50clone-clone", "t50clone", repo)
	assertT50HostedShape(t, "clone", clone, "t50clone", "t50clone", "the clone Job's pod log", true)

	deliver := deliverTerminalFailureMessage("t50deliver", repo)
	assertT50HostedShape(t, "deliver", deliver, "t50deliver", "t50deliver", "the deliver Job's pod log", true)
	// the I52 redeliver guidance is retained in the hosted shape too
	if !strings.Contains(deliver, "coxswain.io/redeliver annotation — I52") {
		t.Errorf("the hosted deliver message must keep the I52 redeliver guidance: %s", deliver)
	}

	// the verify pre-check message says "the verify Job" by design (no name)
	verify := verifyInfraFailureMessage(nil, nil, "", 0, false, "t50verify", repo)
	assertT50HostedShape(t, "verify", verify, "", "t50verify", "the verify Job's pod log", false)
}

func assertT50HostedShape(t *testing.T, what, msg, jobName, loopName, podLogPointer string, expectJobName bool) {
	t.Helper()
	if !strings.Contains(msg, "for workspace host gitea.samples.svc") {
		t.Errorf("%s: the hosted message must name the repo host as the target: %s", what, msg)
	}
	if expectJobName && !strings.Contains(msg, jobName) {
		t.Errorf("%s: the hosted message must name the %s Job: %s", what, what, msg)
	}
	if !strings.Contains(msg, podLogPointer) {
		t.Errorf("%s: the hosted message must point at %s: %s", what, podLogPointer, msg)
	}
	if !strings.Contains(msg, dnsForwarderPodName(loopName)+" pod log") {
		t.Errorf("%s: the hosted message must point at the forwarder audit record (the %s pod log): %s", what, dnsForwarderPodName(loopName), msg)
	}
	// no cause claim
	if strings.Contains(msg, "could not be resolved") || strings.Contains(msg, "unresolvable") {
		t.Errorf("%s: the hosted message must not make a DNS cause claim: %s", what, msg)
	}
}

// TestT50WorkspaceRepoHostClause pins the helper's edge cases (spec note 5:
// no repo, no host; the clause is omitted, never a broken message).
func TestT50WorkspaceRepoHostClause(t *testing.T) {
	if got := workspaceRepoHostClause(""); got != "" {
		t.Errorf("empty repo must yield no clause, got %q", got)
	}
	if got := workspaceRepoHostClause("://unparseable"); got != "" {
		t.Errorf("an unparseable URL must yield no clause, got %q", got)
	}
	if got := workspaceRepoHostClause("file:///x/y.git"); got != "" {
		t.Errorf("a URL with no host must yield no clause, got %q", got)
	}
	if got := workspaceRepoHostClause("http://Gitea.Examples.SVC:3000/samples/gocli.git"); got != " for workspace host gitea.examples.svc" {
		t.Errorf("the host must be the URL hostname lowercased, got %q", got)
	}
	if got := workspaceRepoHostClause("git@github.com:org/repo.git"); got != "" {
		// scp-form is not a parseable URL (url.Parse rejects it): no clause —
		// the message falls back to its pre-T-50 shape (spec note 5).
		t.Errorf("an unparseable scp-form URL must yield no clause, got %q", got)
	}
}
