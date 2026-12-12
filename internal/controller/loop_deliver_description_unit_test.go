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

// A4 (PLAN-ALPHA.md A4): unit tests for the operator's facts-body builder
// (deliverDescriptionForLoop / renderDeliverDescriptionBody). The body is a
// PURE function of the Loop's spec/status (never a runner claim), and the
// test asserts the body carries the exact facts the operator built:
//
//  1. the body is built from spec/status fields only — the test mutates the
//     Loop's fields and re-renders, asserting the body changes when (and
//     only when) the facts change (the facts section is built from status
//     fields only: a mutation that sources a fact from result.json fails
//     because the body would then name a value the operator's fields do not
//     carry);
//  2. the verify OUTCOME appears as the operator's verify evidence (the
//     pinned verifiedCommit + the tamper exit code + the last-verify line
//     DERIVED from the pin and the stall ring), not from the claim —
//     status.progress.lastResultStatus is where the runner's claim.Status
//     lands, so the body does not read it at all (F69).
//  3. budget used vs limit (the accumulated consumption + the caps, and the
//     operator's gate fact when the budget decision exceeded a cap);
//  4. the Loop's namespace/name, the goal, and the iteration count (the
//     facts the operator has from the Loop's spec/status).
//
// The test is a plain unit test (no envtest, no cluster): the body is a
// pure function of the struct, and the test builds a fixture Loop and
// renders the body.
package controller

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// a4TamperDirty is the tamper exit code for the tampered case (non-zero = a
// protected path changed).
var a4TamperDirty = int32(1)

// a4StallTime is the kubelet-recorded finish time for the fixture's
// stallHistory entry (a fixed value so the body is deterministic — the
// operator records the verify Job pod's finish time, never the runner's
// clock).
var a4StallTime = metav1.NewTime(time.Date(2026, 10, 11, 8, 30, 0, 0, time.UTC))

// TestDeliverDescriptionFactsFromSpecStatusOnly (A4) asserts the facts body is
// built from the Loop's spec/status fields only (never a runner claim). The
// test renders the body for a fixture Loop, then mutates each spec/status
// field and re-renders, asserting the body changes when (and only when) the
// facts change. The facts section is the operator's text; it is a pure
// function of spec/status, and a mutation that sources a fact from
// result.json (a runner claim) fails because the body would then name a
// value the operator's fields do not carry.
func TestDeliverDescriptionFactsFromSpecStatusOnly(t *testing.T) {
	base := a4FactsLoop()
	baseBody := renderDeliverDescriptionBody(deliverDescriptionForLoop(base))

	// 4. The body carries the operator's facts: the namespace/name, the goal,
	// the iteration count, the pinned commit, the tamper-clean verify, the
	// passed last verify, and the budget used vs limit.
	for _, want := range []string{
		"# coxswain delivery",
		"Delivered by the coxswain operator from the verified commit",
		"- **Loop:** a4ns/a4task1",
		"- **Goal:** Add a rounding function",
		"- **Iterations:** 2 of 5 max",
		"- **Verified commit:** `c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4`",
		"- **Tamper check:** clean (no protected path changed)",
		"- **Last verify:** the 3 declared checks passed",
		// The per-iteration verify record (A4 "the verify results per
		// iteration"): the stallHistory failure (iteration 1, the failing
		// check, the kubelet-recorded finish time) and the final pass
		// (iteration 2, the pinned verifiedCommit).
		"## Verify results per iteration",
		"- iteration 1: FAILED (TestRound) at 2026-10-11 08:30:00Z",
		"- iteration 2: passed (verified commit `c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4`)",
		"- **Budget (tokens):** 1500 of 1000000 cap",
		// R26 P3: the budget lines carry their own "## Budget" heading (they
		// used to render under "## Verify results per iteration"), and the
		// facts body no longer carries a trailing "---" (the push script's
		// plan section supplies the single separator — the doubled "---").
		"\n## Budget\n",
		"- **Budget (requests):** 7",
		"- **Budget (cost):** $0.05",
		"- **Budget (active time):** 5m0s",
	} {
		if !strings.Contains(baseBody, want) {
			t.Errorf("the facts body does not carry %q.\n\nbody:\n%s", want, baseBody)
		}
	}

	// 1. The body changes when (and only when) the facts change (a pure
	// function of spec/status). Mutate each field and assert the body
	// reflects the change.
	mut := func(mutate func(*loopT)) string {
		l := loopTFrom(base)
		mutate(l)
		return renderDeliverDescriptionBody(deliverDescriptionForLoop(toLoop(l)))
	}

	// The goal (spec.goal) — a different goal changes the body.
	if got := mut(func(l *loopT) { l.Spec.Goal = "A different goal" }); !strings.Contains(got, "- **Goal:** A different goal") {
		t.Errorf("the body did not reflect a different goal:\n%s", got)
	}
	// The iteration count (status.iteration) — a different count changes the body.
	if got := mut(func(l *loopT) { l.Status.Iteration = 3 }); !strings.Contains(got, "- **Iterations:** 3 of 5 max") {
		t.Errorf("the body did not reflect a different iteration count:\n%s", got)
	}
	// The verified commit (status.currentVerify.verifiedCommit) — a different
	// pin changes the body.
	if got := mut(func(l *loopT) { l.Status.CurrentVerify.VerifiedCommit = "abcdef1234567890abcdef1234567890abcdef12" }); !strings.Contains(got, "- **Verified commit:** `abcdef1234567890abcdef1234567890abcdef12`") {
		t.Errorf("the body did not reflect a different verified commit:\n%s", got)
	}
	// The tamper exit code (status.verify.tamperExitCode) — a tampered verify
	// changes the body (and the operator's decision is named).
	if got := mut(func(l *loopT) { l.Status.Verify.TamperExitCode = &a4TamperDirty }); !strings.Contains(got, "- **Tamper check:** exit 1 (a protected path changed)") {
		t.Errorf("the body did not reflect a tampered tamper-check:\n%s", got)
	}
	// The last verify outcome is NOT sourced from status.progress.
	// lastResultStatus (F69): that field is the runner's claim.Status on every
	// phase claim, and nothing records who last wrote it. Changing it must
	// leave the body BYTE-IDENTICAL (the "Last verify" line is derived from
	// the pin + the stall ring — TestDeliverDescriptionLastVerifyIsOperator-
	// Derived pins each branch).
	if got := mut(func(l *loopT) {
		l.Status.Progress.LastResultStatus = "check-failed: unit (exit 1)\n## injected heading\nrm -rf /"
	}); got != baseBody {
		t.Errorf("the body must not read status.progress.lastResultStatus (agent-controlled claim text, F69):\n\nbase:\n%s\n\nwith a hostile lastResultStatus:\n%s", baseBody, got)
	}
	// The budget consumption (status.budget) — a different accumulation
	// changes the body.
	if got := mut(func(l *loopT) { l.Status.Budget.PromptTokens = 9999 }); !strings.Contains(got, "- **Budget (tokens):** 10499 of 1000000 cap") {
		t.Errorf("the body did not reflect a different budget accumulation:\n%s", got)
	}

	// The body is UNCHANGED when only the runner's claim fields change (a
	// claim is not a fact source). The claim's observedPhase / status /
	// headCommit / iteration are NOT in the body (the body is a pure function
	// of spec/status; the claim is a runner claim, not a fact).
	//
	// The test asserts the base body does NOT carry any claim-derived text
	// (a regression that sources a fact from the claim would make the body
	// carry the claim's text, and this assertion fails).
	if strings.Contains(baseBody, "observedPhase") || strings.Contains(baseBody, "headCommit") {
		t.Errorf("the facts body must not carry the runner's claim text (observedPhase/headCommit are not facts):\n%s", baseBody)
	}
}

// f69HostileClaim is the claim text the F69 specs feed
// status.progress.lastResultStatus: a plausible runner "ok", a shell payload, its
// own copy of one of the body's headings, and a per-iteration line. It is the
// shape a runner claim can take, so every spec renders it and asserts none of it
// reaches the body.
const f69HostileClaim = "**ok** (all green)\nrm -rf /\n## Verify results per iteration\n- iteration 9: passed"

// TestDeliverDescriptionLastVerifyIsOperatorDerived (F69) asserts the "Last
// verify" bullet is built ONLY from operator-held fields, so no agent text
// reaches it: the reported defect was that the bullet rendered
// status.progress.lastResultStatus — the field the runner's claim.Status lands
// in — uncapped and unlabelled, so a claim reading "**ok**\nrm -rf /" appeared
// as an operator fact. The test:
//   - a hostile claim.Status (with a newline, a markdown heading and a shell
//     payload) changes nothing: the operator's accepted verify record keeps the
//     line at the declared-checks pass fact ("the 3 declared checks passed"), and
//     no claim byte appears in the body;
//   - WITHOUT an accepted verify record the line never says "passed", even
//     when a pin exists (the pin is claim-chosen and survives a failing
//     verify): the newest recorded verify FAILURE (status.stallHistory, the
//     operator's own record) supplies the line, so the operator's failure fact
//     is still shown (and the claim text is still absent);
//   - with neither a pin nor a ring entry the body says so rather than
//     borrowing the claim's promising-looking "success").
func TestDeliverDescriptionLastVerifyIsOperatorDerived(t *testing.T) {
	// 1. The delivered Loop (a pin, and the operator's verify record naming it):
	// the line is the operator's pass fact, and the hostile claim text is
	// nowhere in the body.
	l := a4FactsLoop()
	l.Status.Progress.LastResultStatus = f69HostileClaim
	body := renderDeliverDescriptionBody(deliverDescriptionForLoop(l))
	if !strings.Contains(body, "- **Last verify:** the 3 declared checks passed") {
		t.Errorf("a Loop whose verify record names the pin must print the operator's pass fact:\n%s", body)
	}
	assertNoClaimText(t, body)

	// 2. A PIN WITH NO MATCHING VERIFY RECORD (F2): the pin alone is not a pass
	// — it is written at the Verifying transition from the agent's claimed
	// headCommit and survives a failing verify. The line must not say "passed".
	l2 := a4FactsLoop()
	l2.Status.Verify.VerifiedCommit = "ffffffffffffffffffffffffffffffffffffffff"
	l2.Status.Progress.LastResultStatus = f69HostileClaim
	body2 := renderDeliverDescriptionBody(deliverDescriptionForLoop(l2))
	if strings.Contains(body2, "- **Last verify:** the 3 declared checks passed") {
		t.Errorf("a pin whose verify record names a DIFFERENT commit must not print a pass:\n%s", body2)
	}
	if want := "- **Last verify:** the check container \"TestRound\" failed (iteration 1;"; !strings.Contains(body2, want) {
		t.Errorf("an unaccepted pin must fall through to the recorded failure (want %q):\n%s", want, body2)
	}
	assertNoClaimText(t, body2)

	// 3. No pin at all, one recorded failure: the operator's ring speaks (and
	// the claim's "ok" is still not the line).
	l3 := a4FactsLoop()
	l3.Status.CurrentVerify = nil
	l3.Status.Progress.LastResultStatus = f69HostileClaim
	body3 := renderDeliverDescriptionBody(deliverDescriptionForLoop(l3))
	if want := "- **Last verify:** the check container \"TestRound\" failed (iteration 1; see the per-iteration record)"; !strings.Contains(body3, want) {
		t.Errorf("without a pin the newest recorded verify failure must supply the line (want %q):\n%s", want, body3)
	}
	assertNoClaimText(t, body3)

	// 4. A pin and NO verify record at all: still not a pass.
	l4 := a4FactsLoop()
	l4.Status.Verify = nil
	l4.Status.Progress.LastResultStatus = f69HostileClaim
	body4 := renderDeliverDescriptionBody(deliverDescriptionForLoop(l4))
	if strings.Contains(body4, "the 3 declared checks passed") {
		t.Errorf("a pin with no verify record at all must not print a pass:\n%s", body4)
	}
	assertNoClaimText(t, body4)

	// 5. No pin and no failure recorded: the body says there is no operator
	// record instead of borrowing the claim.
	l5 := a4FactsLoop()
	l5.Status.CurrentVerify = nil
	l5.Status.StallHistory = nil
	l5.Status.Progress.LastResultStatus = f69HostileClaim
	body5 := renderDeliverDescriptionBody(deliverDescriptionForLoop(l5))
	if !strings.Contains(body5, "- **Last verify:** no verify outcome recorded") {
		t.Errorf("with no pin and no recorded failure the body must say there is no verify outcome record:\n%s", body5)
	}
	assertNoClaimText(t, body5)
}

// TestDeliverDescriptionLastVerifyDeclaresCheckCount (T-69) asserts the
// "Last verify" pass line states the COUNT of the author-declared checks
// (spec.verify.acceptanceChecks) plus the fact — e.g. "the 5 declared checks
// passed" — and never maps checks to ACs. Verify's contract is the
// author-declared checks (D21, ADR-0005); AC coverage is an authoring/review
// property, never a PR-body claim. The spec asserts the rendered line for at
// least two check counts (plus the singular edge, count 1). A mutation that
// reverts the line to the old count-free wording ("the acceptance checks
// passed") fails this test.
func TestDeliverDescriptionLastVerifyDeclaresCheckCount(t *testing.T) {
	for _, tc := range []struct {
		count  int
		want   string
		checks []string
	}{
		{1, "- **Last verify:** the 1 declared check passed", []string{"test -f handoff/marker.txt"}},
		{3, "- **Last verify:** the 3 declared checks passed", []string{"test -f handoff/marker.txt", "go test ./...", "grep -q PASS handoff/evidence.txt"}},
		{5, "- **Last verify:** the 5 declared checks passed", []string{"test -f handoff/marker.txt", "go test ./...", "grep -q PASS handoff/evidence.txt", "make -n docs", "test -s handoff/evidence.txt"}},
	} {
		l := a4FactsLoop()
		l.Spec.Verify.AcceptanceChecks = tc.checks
		body := renderDeliverDescriptionBody(deliverDescriptionForLoop(l))
		if !strings.Contains(body, tc.want) {
			t.Errorf("a Loop with %d declared checks must state the count + the fact (want %q):\n%s", tc.count, tc.want, body)
		}
		// The line never maps checks to ACs: no AC identifier or criterion
		// text in the body, and the old count-free wording is gone too.
		for _, acText := range []string{"AC1", "AC2", "acceptance criterion", "the acceptance checks passed"} {
			if strings.Contains(body, acText) {
				t.Errorf("the body must not map checks to ACs or carry the old wording (found %q):\n%s", acText, body)
			}
		}
	}
}

// assertNoClaimText fails when the body carries any fragment of the hostile
// claim (f69HostileClaim itself, its markdown heading, or its payload). The
// body's bullet count is not asserted — the point is that no claim byte is
// rendered and no claim newline split a line.
func assertNoClaimText(t *testing.T, body string) {
	t.Helper()
	for _, raw := range []string{
		f69HostileClaim,
		"**ok** (all green)",
		"rm -rf /",
		"iteration 9: passed",
	} {
		if strings.Contains(body, raw) {
			t.Errorf("the facts body carries agent claim text %q (F69: the last-verify line is operator-derived only):\n%s", raw, body)
		}
	}
	// The claim's multi-line text must not have produced a line break: every
	// line in the body starts with a markdown list marker, a heading, a blank,
	// or prose the operator wrote — never a bare claim fragment. The claim's
	// own heading ("## Verify results per iteration") exists in the body as an
	// OPERATOR heading only once, so a second occurrence is an injection.
	if got := strings.Count(body, "## Verify results per iteration"); got > 1 {
		t.Errorf("the claim injected a second %q heading (%d occurrences):\n%s", "## Verify results per iteration", got, body)
	}
}

// TestDeliverDescriptionTamperNoEvidence (A4) asserts the body's fail-closed
// tamper reading: a nil status.verify.tamperExitCode (no tamper evidence) is
// printed as "no tamper evidence (fail-closed reading)", not as "clean". A
// regression that treats a nil tamper code as clean fails this test.
func TestDeliverDescriptionTamperNoEvidence(t *testing.T) {
	l := a4FactsLoop()
	l.Status.Verify = nil // no tamper evidence (never ran)
	body := renderDeliverDescriptionBody(deliverDescriptionForLoop(l))
	if !strings.Contains(body, "- **Tamper check:** no tamper evidence (fail-closed reading)") {
		t.Errorf("a nil tamper exit code must print the fail-closed reading (no tamper evidence), not 'clean':\n%s", body)
	}
}

// TestDeliverDescriptionBudgetGate (A4) asserts the body carries the
// operator's gate fact when the budget decision exceeded a cap
// (status.budget.exceeded + the reason): the body names the gate and the
// reason (the operator's decision, not a runner claim). A Loop that is
// BudgetExhausted has its delivery gated; the body must say so.
func TestDeliverDescriptionBudgetGate(t *testing.T) {
	l := a4FactsLoop()
	l.Status.Budget.Exceeded = true
	l.Status.Budget.ExceededReason = coxv1alpha1.BudgetExceededTokens
	body := renderDeliverDescriptionBody(deliverDescriptionForLoop(l))
	if !strings.Contains(body, "- **Budget gate:** the operator gated delivery (budget Tokens)") {
		t.Errorf("an exceeded budget must print the operator's gate fact (the reason):\n%s", body)
	}
}

// loopT is the fixture-Loop shape the mutation tests use (a full Loop with
// the spec/status fields the body reads, so a mutation can set any of them).
type loopT = coxv1alpha1.Loop

// loopTFrom copies a Loop (the mutation tests mutate the copy, not the base).
func loopTFrom(l *coxv1alpha1.Loop) *loopT {
	c := l.DeepCopy()
	return c
}

// toLoop is a type-identity alias (loopT is coxv1alpha1.Loop).
func toLoop(l *loopT) *coxv1alpha1.Loop { return l }

// TestDeliverDescriptionVerifyHistoryPerIteration (A4, P2) asserts the facts
// body carries the per-iteration verify record (PLAN-ALPHA A4: "the verify
// results per iteration"): the stallHistory verify-failure entries (one per
// failing iteration, oldest first, with the failing check and the kubelet-
// recorded finish time) PLUS the final pass (the iteration the delivery names,
// with the pinned verifiedCommit). The record is operator-side (status.
// stallHistory is the operator's record of the verify Job pods' exit codes,
// and status.currentVerify is the operator's pin) — never a runner claim. The
// test:
//   - asserts the base body carries the fixture's per-iteration record
//     (the two stallHistory failures + the final pass);
//   - mutates the stallHistory (add a third failing iteration, change a
//     failure's check, change the finish time) and re-renders, asserting the
//     body reflects each change (the record is a pure function of
//     status.stallHistory + status.currentVerify);
//   - asserts a first-iteration success (no stallHistory) prints a single
//     "iteration 1 passed" line (no failure lines).
func TestDeliverDescriptionVerifyHistoryPerIteration(t *testing.T) {
	base := a4FactsLoop()
	baseBody := renderDeliverDescriptionBody(deliverDescriptionForLoop(base))
	for _, want := range []string{
		"## Verify results per iteration",
		"- iteration 1: FAILED (TestRound) at 2026-10-11 08:30:00Z",
		"- iteration 2: passed (verified commit `c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4`)",
	} {
		if !strings.Contains(baseBody, want) {
			t.Errorf("the facts body does not carry the per-iteration record %q.\n\nbody:\n%s", want, baseBody)
		}
	}

	render := func(l *coxv1alpha1.Loop) string {
		return renderDeliverDescriptionBody(deliverDescriptionForLoop(l))
	}

	// Add a third failing iteration (a new stallHistory entry): the body must
	// reflect it (the record grows with the ring).
	mut := base.DeepCopy()
	mut.Status.StallHistory = append(mut.Status.StallHistory, coxv1alpha1.StallEntry{
		Iteration:            2,
		JobName:              "a4task1-verify-2",
		Hash:                 "11112222333344445555666677778888",
		NormalisationVersion: "v1",
		Check:                "TestMain",
		At:                   a4StallTime,
	})
	if got := render(mut); !strings.Contains(got, "- iteration 2: FAILED (TestMain) at 2026-10-11 08:30:00Z") {
		t.Errorf("the body did not reflect a new stallHistory failure:\n%s", got)
	}

	// Change a failure's check: the body must reflect it.
	mut2 := base.DeepCopy()
	mut2.Status.StallHistory[0].Check = "TestOther"
	if got := render(mut2); !strings.Contains(got, "- iteration 1: FAILED (TestOther) at 2026-10-11 08:30:00Z") {
		t.Errorf("the body did not reflect a changed failure check:\n%s", got)
	}

	// Change the finish time: the body must reflect it (the time is the
	// operator's kubelet-recorded fact, not a runner claim).
	mut3 := base.DeepCopy()
	mut3.Status.StallHistory[0].At = metav1.NewTime(time.Date(2026, 10, 11, 9, 45, 30, 0, time.UTC))
	if got := render(mut3); !strings.Contains(got, "- iteration 1: FAILED (TestRound) at 2026-10-11 09:45:30Z") {
		t.Errorf("the body did not reflect a changed stall finish time:\n%s", got)
	}

	// A first-iteration success (no stallHistory): the body carries a single
	// "iteration 1 passed" line (no failure lines, the pass is the delivery's
	// own pinned commit).
	mut4 := base.DeepCopy()
	mut4.Status.StallHistory = nil
	mut4.Status.Iteration = 1
	got := render(mut4)
	if !strings.Contains(got, "- iteration 1: passed (verified commit `c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4`)") {
		t.Errorf("a first-iteration success must print the single pass line:\n%s", got)
	}
	if strings.Contains(got, "FAILED") {
		t.Errorf("a first-iteration success must not carry a failure line:\n%s", got)
	}

	// The record is operator-side: the body does NOT carry the runner's claim
	// (the per-iteration record is built from stallHistory + currentVerify,
	// and the "Last verify" line from the pin + that ring — F69 — never from
	// status.progress.lastResultStatus, the field the runner's claim.Status
	// lands in). A mutation that sourced a per-iteration fact from the claim
	// would make the body carry the claim's text.
	if strings.Contains(got, "observedPhase") || strings.Contains(got, "headCommit") {
		t.Errorf("the per-iteration record must not carry the runner's claim text:\n%s", got)
	}
}

// j1eGoldenBody is the byte-exact facts body main renders for a4FactsLoop()
// (captured from main's renderer before the J1e change: run
// `go test ./internal/controller/ -run TestZZJ1eGoldenCapture -v` on a
// checkout of main). It is the golden for the "no judge -> byte-identical
// body" assertion below. T-69: re-captured for the fixture's declared
// checks (the "Last verify" line now states the count) — the body is
// otherwise byte-identical.
const j1eGoldenBody = `# coxswain delivery

Delivered by the coxswain operator from the verified commit

- **Loop:** a4ns/a4task1
- **Goal:** Add a rounding function
- **Iterations:** 2 of 5 max
- **Verified commit:** ` + "`c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4`" + `
- **Tamper check:** clean (no protected path changed)
- **Last verify:** the 3 declared checks passed

## Verify results per iteration
- iteration 1: FAILED (TestRound) at 2026-10-11 08:30:00Z
- iteration 2: passed (verified commit ` + "`c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4`" + `)

## Budget
- **Budget (tokens):** 1500 of 1000000 cap
- **Budget (requests):** 7
- **Budget (cost):** $0.05 (no cap)
- **Budget (active time):** 5m0s (no cap)
`

// TestDeliverDescriptionJudgeLine (J1e, ADR-0011 D122) asserts the Judge
// facts render as ONE line in the PR body, built from status only
// (status.judge: the boolean, the score, the one-line reason, the truncated
// flag — the fixed shape the operator recorded from the Judge Job's
// termination message). The test covers all three lines (pass, FAIL, and the
// nil-verdict "unavailable" case D124) plus the truncated suffix, and
// asserts that with status.judge == nil the body is BYTE-IDENTICAL to the
// body main renders for the same Loop (the golden above).
func TestDeliverDescriptionJudgeLine(t *testing.T) {
	render := func(l *coxv1alpha1.Loop) string {
		return renderDeliverDescriptionBody(deliverDescriptionForLoop(l))
	}

	// 1. No judge: the body is byte-identical to main's body for the same Loop
	// (the golden captured before the J1e change).
	if got := render(a4FactsLoop()); got != j1eGoldenBody {
		t.Errorf("with status.judge nil the body must be byte-identical to main's body:\n\ngot:\n%s\n\ngolden:\n%s", got, j1eGoldenBody)
	}

	// 2. Verdict true: the pass line (score, reason), no draft note.
	l1 := a4FactsLoop()
	tv := true
	l1.Status.Judge = &coxv1alpha1.JudgeStatus{Verdict: &tv, Score: 87, Reason: "meets the goal without gaming"}
	got1 := render(l1)
	if want := "- **Judge (advisory):** pass, score 87 — meets the goal without gaming"; !strings.Contains(got1, want) {
		t.Errorf("a true verdict must render the pass line (want %q):\n%s", want, got1)
	}
	if strings.Contains(got1, "the PR is held as a draft") {
		t.Errorf("a true verdict must not carry the draft note:\n%s", got1)
	}
	if strings.Contains(got1, "(diff truncated)") {
		t.Errorf("an untruncated verdict must not carry the truncated suffix:\n%s", got1)
	}

	// 3. Verdict false: the FAIL line with the draft note (D122's advisory
	// effect on the body text; the draft effect itself is deliverDraft).
	l2 := a4FactsLoop()
	fv := false
	l2.Status.Judge = &coxv1alpha1.JudgeStatus{Verdict: &fv, Score: 12, Reason: "the test was weakened to pass"}
	got2 := render(l2)
	if want := "- **Judge (advisory):** FAIL, score 12 — the test was weakened to pass (the PR is held as a draft)"; !strings.Contains(got2, want) {
		t.Errorf("a false verdict must render the FAIL line with the draft note (want %q):\n%s", want, got2)
	}

	// 4. Verdict nil (the Judge was unavailable, D124; D133 R57: an Unknown
	// verdict forces a draft, so the line carries the draft note too).
	l3 := a4FactsLoop()
	l3.Status.Judge = &coxv1alpha1.JudgeStatus{Score: 0}
	got3 := render(l3)
	if want := "- **Judge (advisory):** unavailable"; !strings.Contains(got3, want) {
		t.Errorf("a nil verdict must render the unavailable line (want %q):\n%s", want, got3)
	}
	if want := "- **Judge (advisory):** unavailable (the PR is held as a draft)"; !strings.Contains(got3, want) {
		t.Errorf("a nil verdict must carry the draft note (D133) (want %q):\n%s", want, got3)
	}

	// 5. Truncated: the suffix is appended to each of the three lines.
	for name, tc := range map[string]*coxv1alpha1.JudgeStatus{
		"pass":        {Verdict: &tv, Score: 87, Reason: "ok", Truncated: true},
		"fail":        {Verdict: &fv, Score: 12, Reason: "no", Truncated: true},
		"unavailable": {Truncated: true},
	} {
		l := a4FactsLoop()
		l.Status.Judge = tc
		if got := render(l); !strings.Contains(got, "(diff truncated)") {
			t.Errorf("the %s line must carry the truncated suffix:\n%s", name, got)
		}
	}

	// 5b. A truncated pass (D133 R57): the pass line carries both the
	// truncated suffix and the draft note.
	l5 := a4FactsLoop()
	l5.Status.Judge = &coxv1alpha1.JudgeStatus{Verdict: &tv, Score: 87, Reason: "ok", Truncated: true}
	if got := render(l5); !strings.Contains(got, "- **Judge (advisory):** pass, score 87 — ok (diff truncated) (the PR is held as a draft)") {
		t.Errorf("a truncated pass must carry the truncated suffix and the draft note (D133):\n%s", got)
	}

	// 6. The line is a pure function of status.judge: a second occurrence of
	// the same facts (a re-delivery with the same judge record) renders the
	// same single line — the body carries exactly one Judge line.
	l4 := a4FactsLoop()
	l4.Status.Judge = &coxv1alpha1.JudgeStatus{Verdict: &tv, Score: 87, Reason: "meets the goal without gaming"}
	if got := render(l4); strings.Count(got, "- **Judge (advisory):**") != 1 {
		t.Errorf("the body must carry exactly one Judge line (got %d):\n%s", strings.Count(got, "- **Judge (advisory):**"), got)
	}
}

// TestDeliverDescriptionDoesNotReadTheClaim (A4) is the mutation test that
// "the facts section is built from status fields only (a mutation that
// sources a fact from result.json fails) + the test fails if the body used
// the claim". The body is a pure function of the Loop's spec/status; the
// runner's claim (result.json: the claim's observedPhase / resultStatus /
// headCommit / iteration) is NOT a fact source. The test sets the claim's
// fields, INCLUDING status.progress.lastResultStatus (the status field
// claim.Status lands in — F69), to DISTINCT sentinel values and asserts the
// body does NOT carry them: a regression that sources a fact from the claim
// would make the body carry a sentinel, and the test fails.
func TestDeliverDescriptionDoesNotReadTheClaim(t *testing.T) {
	l := a4FactsLoop()
	// The runner's claim (result.json), set to DISTINCT sentinel values that
	// do not appear anywhere in the operator's spec/status. If the body
	// sourced a fact from the claim (the mutation), the body would carry one
	// of these sentinels and the test fails.
	l.Status.ObservedPhase = coxv1alpha1.LoopPhase("CLAIM-OBSERVED-SENTINEL")
	if l.Status.Progress == nil {
		l.Status.Progress = &coxv1alpha1.ProgressStatus{}
	}
	// status.progress.lastResultStatus is where the runner's claim.Status
	// lands (recordPhaseClaim, loop_s4_phase.go). F69: the operator writes its
	// own check-failed record there too, and nothing records which writer was
	// last, so the field is NOT a fact source and the body must not carry it.
	l.Status.Progress.LastResultStatus = "CLAIM-STATUS-SENTINEL"

	body := renderDeliverDescriptionBody(deliverDescriptionForLoop(l))
	for _, sentinel := range []string{
		"CLAIM-OBSERVED-SENTINEL",
		"CLAIM-STATUS-SENTINEL",
	} {
		if strings.Contains(body, sentinel) {
			t.Fatalf("the facts body carries the runner's claim sentinel %q (a mutation sourced a fact from result.json / the claim):\n%s", sentinel, body)
		}
	}
	// The body's last-verify line is the operator's own record: the pin (the
	// verify outcome the operator accepted) says the checks passed. The claim
	// text (status.progress.lastResultStatus) is a different thing and the
	// body never reads it (F69); TestDeliverDescriptionLastVerifyIsOperator-
	// Derived pins every branch of that line.
	if !strings.Contains(body, "- **Last verify:** the 3 declared checks passed") {
		t.Fatalf("the last-verify line must come from the operator's pin:\n%s", body)
	}
}
