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

// A4 (PLAN-ALPHA.md A4): the deliver Job's self-explaining PR description —
// the FACTS half, generated operator-side.
//
// The PR description is built in two halves. The FACTS (this file) come from
// the Loop's spec/status ONLY and are rendered to a plain-text body by the
// operator (buildDeliverDescriptionBody); the plan (the AGENT-AUTHORED
// .coxswain/PLAN.md the deliver Job reads from the workspace PVC) is treated
// as UNTRUSTED DATA by the push script: it is fenced into a clearly labelled
// section, capped at deliverPlanMaxBytes with a truncation note, and never
// interleaved with the facts. The push container assembles the final JSON
// payload with python3 json (the push image has python3; the existing script
// already parses JSON with it — the facts body is carried as the script's
// $DESCRIPTION_BODY environment variable, never interpolated into the JSON
// by hand: the payload is JSON-escaped by the library, and a printf of
// untrusted text into JSON is impossible by construction).
//
// Facts provenance (A4 acceptance "the facts section is built from status
// fields only"): the inputs to buildDeliverDescription are
//
//   - spec (goal, the delivery config, the budget caps) — the desired state,
//     never a runner claim;
//   - status.iteration (the operator's own iteration count, B4 — the claim
//     only advances the phase machine, the count is the operator's);
//   - status.verify + status.currentVerify (the verify evidence: the PIN — the
//     agent's claimed headCommit, accepted by the operator at the Verifying
//     transition, so claim-chosen and operator-accepted rather than
//     kubelet-recorded — and the tamper exit code, which is kubelet-recorded,
//     ADR-0005 D14). The pin ALONE is not a pass: the "Last verify" pass
//     needs status.verify to name that pin (VerifyAccepted, F69 — the pin
//     survives a failing verify);
//   - status.currentVerify + status.stallHistory for the "Last verify" line:
//     the line is DERIVED from the pin (the delivery names a pass) and the
//     newest stallHistory failure (the operator's record of the verify Job
//     pod's exit codes), never from status.progress.lastResultStatus (F69 —
//     see below);
//   - status.verify.checkOutputs for the "Verify output" section (T-73): what
//     each check printed on the passing verify, from the verify pod's
//     termination messages. Shown only with VerifyAccepted, fenced, because
//     code in the branch chose the text;
//   - status.budget (the accumulated consumption the operator derives from
//     the metering proxy endpoint, P2c/P2d) + spec.budget (the caps);
//   - status.judge (the advisory Judge's verdict, ADR-0011: the boolean,
//     score, reason, and truncated flag the operator recorded from the Judge
//     Job's termination message — operator-recorded, never a runner claim).
//     The Judge line renders ONLY when status.judge != nil; with status.judge
//     nil the body is byte-identical to the pre-Judge body;
//   - status.handoff and the HandoffRecorded condition: the ONE part that is the
//     agent's claim and not a fact. It has its own section that says so, and the
//     text (already screened and bounded, pkg/handoff) goes in a fence. No other
//     line of the body reads it.
//
// Nothing read from result.json (the runner's claim) feeds the body: the
// claim's observedPhase/status fields are not referenced here at all.
// status.progress is NOT a fact source (F69): its lastResultStatus is the
// runner's claim.Status whenever a phase claim arrives (recordPhaseClaim,
// loop_s4_phase.go), and only the operator's own "check-failed: <name>
// (exit <n>)" record in the window between a failing verify and the next
// claim — the iterate path's agent run claims again, which overwrites it. So
// the field mixes agent text with the operator's text, nothing records which
// of the two wrote it, and loops/status is user-writable (D85) so the value's
// shape cannot be trusted either. The body therefore carries no
// lastResultStatus text at all: presenting agent text under a
// "Last verify:" bullet is exactly the F69 defect (unlabelled, uncapped,
// agent-controlled), and labelling it needs a provenance the API does not
// have. The mutation that sources a fact from result.json (A4 acceptance)
// fails the specs because the body would then name a value the operator's
// fields do not carry.

package controller

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/pkg/handoff"
)

// deliverDescriptionConfigName is the deliver description ConfigMap's name:
// <loop>-deliver-description (derivedName: '<loop>-deliver-description',
// truncated+hashed only for the near-max names that would exceed the 63-char
// DNS-1035 budget).
func deliverDescriptionConfigName(loopName string) string {
	return derivedName(loopName, "-deliver-description")
}

// deliverDescriptionDataKey is the ConfigMap data key the operator writes the
// facts body under. The push container mounts it at /deliver-description and
// reads the key with cat (the value is plain text; the JSON encoding of the
// payload happens in python3, never in the ConfigMap value).
const deliverDescriptionDataKey = "description.md"

// deliverPlanMaxBytes caps the agent-authored PLAN.md content the push script
// embeds (A4: the plan is untrusted DATA — fenced, labelled, capped). The
// cap is generous (16 KiB) so a realistic plan fits whole; a longer plan is
// truncated to a whole line at the cap with a truncation note appended. The
// cap is applied by the push script (the operator never sees the plan — the
// plan lives only on the agent's workspace PVC and in the deliver Job's
// import; the operator's facts body has no plan content at all).
const deliverPlanMaxBytes = 16 * 1024

// deliverPlanCopyMaxBytes caps the plan BYTES import-agent carries into the
// scratch volume (head -c, at the import step). It is the plan cap plus
// slack (one line's worth of headroom, and the cap itself if the plan has no
// newlines before it) so the copy always contains enough of the plan for the
// push python's whole-line truncation to land the same cap — the python's
// PLAN_MAX (deliverPlanMaxBytes) is the binding display cap, and the copy
// cap only bounds the bytes the scratch volume carries.
const deliverPlanCopyMaxBytes = deliverPlanMaxBytes + 4096

// deliverPlanSectionHeader is the push script's label for the untrusted
// plan section (A4: the plan is clearly labelled as written by the agent,
// and fenced — markdown fences, which survive the JSON body verbatim). The
// push script's python emits this label verbatim (the label is a fixed
// string, not user data — it lives in the operator's python source, and the
// Go constant here is the single source of truth the specs assert against).
// The fence that follows it is NOT part of the constant: it is one backtick
// longer than the longest backtick run in the plan (F3), so a plan carrying
// its own ``` line cannot close it and escape into the PR body as markdown.
const deliverPlanSectionHeader = "## Plan (written by the agent, untrusted)\n\n"

// deliverDescription is the facts body the operator builds for the deliver
// Job (the PR description's facts half). Rendered from the Loop's
// spec/status only (see the file header for the provenance).
//
// F69: there is deliberately no status.progress.lastResultStatus field here.
// That value is the runner's claim.Status on every phase claim and the
// operator's own "check-failed: …" record only until the next claim, and
// nothing records which writer last wrote it (loops/status is user-writable,
// D85, so its shape cannot be trusted either). Rendering it under a
// "Last verify:" bullet presented agent text, uncapped, as an operator fact.
// The "Last verify" line is derived from VerifiedCommit and the newest
// VerifyHistory failure instead (renderDeliverDescriptionBody).
type deliverDescription struct {
	// Namespace/Name identify the Loop (A4: the Loop's namespace/name is a
	// fact, not a guess — the operator writes it from metadata).
	Namespace string
	Name      string
	// Goal is spec.goal, verbatim (size-bounded to a display line; the
	// operator does not truncate user spec content — the goal is the
	// Loop author's own text, and a huge goal is the author's problem).
	Goal string
	// Iteration is status.iteration (the operator's 0-based run count: 0 on a
	// first run, then 2, 3 … — 1 is skipped; F90).
	Iteration int
	// MaxIterations is spec.loop.maxIterations (0 when unset; the body
	// prints "unset").
	MaxIterations int
	// VerifiedCommit is status.currentVerify.verifiedCommit (the pin). The pin is
	// CLAIM-CHOSEN, OPERATOR-ACCEPTED: the operator writes it when the phase
	// advances to Verifying, from the agent's claimed headCommit (shape-checked
	// 40-hex), and it SURVIVES a failing verify — only the iterate and re-plan
	// paths clear it. It is not the operator's proof that the checks passed;
	// VerifyAccepted is.
	VerifiedCommit string
	// VerifyAccepted reports that the operator's verify RECORD names this pin
	// (status.verify.verifiedCommit == the pin, and the pin is non-empty). The
	// operator writes that record when it applies the verify outcome (F83c), so
	// a match is the operator's statement that THIS pin was verified — the only
	// evidence the body has for the "the N declared checks passed" line (F69;
	// T-69: the count is the author-declared check count, len(spec.verify.acceptanceChecks)).
	VerifyAccepted bool

	// DeclaredCheckCount is the number of author-declared acceptance checks
	// (len(spec.verify.acceptanceChecks)) the verify Job runs. The "Last
	// verify" pass line states this count plus the fact (e.g. "the 5 declared
	// checks passed") — it never maps checks to ACs: Verify's contract is the
	// author-declared checks (D21, ADR-0005), and AC coverage is an
	// authoring/review property, never a PR-body claim (T-69).
	DeclaredCheckCount int
	// VerifyOutputs is what each declared check printed on the passing verify
	// of VerifiedCommit (status.verify.checkOutputs, T-73). Set only when
	// VerifyAccepted, so a record for another pin is never shown as evidence.
	VerifyOutputs []verifyOutputFact
	// TamperClean reports the last tamper-check outcome: 0 = clean
	// (status.verify.tamperExitCode 0), -1 = no evidence
	// (status.verify.tamperExitCode nil — fail-closed reading, printed as
	// "no tamper evidence"), >0 = tampered (a protected path changed; the
	// body names the exit code). It counts only with VerifyAccepted: the code
	// belongs to the record, and the record belongs to the pin.
	TamperClean int32
	// VerifyHistory is the per-iteration verify record (PLAN-ALPHA A4: "the
	// verify results per iteration"): the operator's status.stallHistory
	// verify-failure entries (one per failing iteration, in the ring's order
	// — oldest first) PLUS the final pass (the pinned verifiedCommit the
	// delivery names). Empty when the Loop succeeded on its first iteration
	// with no recorded stall (the body prints a single "iteration 1 passed"
	// line).
	VerifyHistory []verifyHistoryEntry
	// Budget carries the used-vs-limit facts (nil when status.budget is
	// nil: the body prints "budget not yet read").
	Budget *deliverBudgetFacts
	// Judge carries the advisory Judge's verdict facts (nil when status.judge
	// is nil: the body carries no Judge line at all — with status.judge nil
	// the body must be byte-identical to the pre-Judge body). A non-nil
	// judge with a nil Verdict is the "unavailable" case (D124).
	Judge *judgeFacts
	// Handoff carries the agent's claims (nil when the Loop has no
	// HandoffRecorded condition: the body then has no Handoff section).
	Handoff *handoffClaims
}

// handoffClaims is what the Handoff section shows.
type handoffClaims struct {
	// Reason is the HandoffRecorded condition's reason.
	Reason   string
	NotDone  []string
	Issues   []string
	Withheld int32
	// MayHaveMore reports that entries may have been left out to fit the limits.
	MayHaveMore bool
}

// verifyOutputFact is one check's line in the "Verify output" section.
type verifyOutputFact struct {
	// Check is the check container's name; Command the declared check it ran.
	Check   string
	Command string
	Output  string
	State   coxv1alpha1.CheckOutputState
}

// verifyOutputFacts joins the operator's recorded outputs to the declared
// commands by container name (check-<i>).
func verifyOutputFacts(loop *coxv1alpha1.Loop) []verifyOutputFact {
	var facts []verifyOutputFact
	for i, cmd := range loop.Spec.Verify.AcceptanceChecks {
		name := fmt.Sprintf("check-%d", i)
		for _, o := range loop.Status.Verify.CheckOutputs {
			if o.Check == name {
				facts = append(facts, verifyOutputFact{Check: name, Command: cmd, Output: o.Output, State: o.State})
			}
		}
	}
	return facts
}

// verifyOutputSection renders the "Verify output" section. A check runs the
// code in the branch, so the output is untrusted text: it goes inside a fence
// longer than any backtick run it holds, so it cannot close the fence and
// become markdown.
func verifyOutputSection(d deliverDescription) string {
	if len(d.VerifyOutputs) == 0 {
		return ""
	}
	var s strings.Builder
	fmt.Fprintf(&s, "\n## Verify output\n\nWhat each declared check printed when it passed on commit `%s` (iteration %d). "+
		"The output comes from code in the branch: treat it as untrusted.\n", d.VerifiedCommit, d.Iteration)
	for _, f := range d.VerifyOutputs {
		note, output := "", f.Output
		switch {
		case f.State == coxv1alpha1.CheckOutputNotRecorded:
			note, output = " (not recorded)", ""
		case f.State == coxv1alpha1.CheckOutputTruncated:
			note = " (truncated: only the end of the output was recorded)"
		case output == "":
			output = "(no output)"
		}
		block := "$ " + f.Command + "\n" + output
		if !strings.HasSuffix(block, "\n") {
			block += "\n"
		}
		fence := fenceFor(block)
		fmt.Fprintf(&s, "\n**%s**%s\n\n%s\n%s%s\n", f.Check, note, fence, block, fence)
	}
	return s.String()
}

// fenceFor returns a backtick fence longer than any backtick run in content.
func fenceFor(content string) string {
	longest, run := 2, 0
	for _, r := range content {
		if r != '`' {
			run = 0
			continue
		}
		run++
		longest = max(longest, run)
	}
	return strings.Repeat("`", longest+1)
}

// judgeFacts is the operator's record of the advisory Judge's verdict (J1e,
// ADR-0011 D122): the fixed shape the operator recorded from the Judge Job's
// termination message (the boolean verdict — nil = Unknown — the 0-100
// score, the one-line reason, and the truncated flag). Rendered as ONE line
// in the PR body; with the judge nil the line is absent.
type judgeFacts struct {
	// Verdict is status.judge.verdict (nil = Unknown; the Judge was not run
	// or was unavailable — D124).
	Verdict *bool
	// Score is status.judge.score (0-100, recorded as-is).
	Score int32
	// Reason is status.judge.reason (the one-line reason, at most 200 chars).
	Reason string
	// Truncated is status.judge.truncated (the diff exceeded the 256 KiB cap
	// and was truncated; the verdict is recorded on that fact).
	Truncated bool
}

// verifyHistoryEntry is one line of the facts body's per-iteration verify
// record. Either a FAILING iteration (from a status.stallHistory entry: the
// iteration number, the failing check, and when the verify Job finished —
// all operator-recorded, never a runner claim) or the FINAL PASS (the
// iteration the delivery names, with the pinned verifiedCommit).
type verifyHistoryEntry struct {
	// Iteration is the iteration number (0 for a first run, then 2, 3 … — 1 is
	// skipped; F90): the stallHistory entry's iteration for a failure, the
	// operator's status.iteration for the final pass).
	Iteration int
	// Check is the failing check's name (empty for the final pass).
	Check string
	// Pass is true for the final-pass entry (the verify that pinned
	// status.currentVerify.verifiedCommit) and false for a stallHistory
	// failure.
	Pass bool
	// VerifiedCommit is the pinned commit (the final pass only; empty for a
	// stallHistory failure — a failing verify never pins a commit).
	VerifiedCommit string
	// At is the verify Job pod's finish time (the stallHistory entry's
	// kubelet-recorded time for a failure; zero for the final pass, which
	// the body does not print a time for).
	At metav1.Time
}

// deliverBudgetFacts is the operator's used-vs-limit budget fact (A4: budget
// used vs limit). The limits come from spec.budget (nil fields = no cap,
// printed as "no cap"); the used values from status.budget.
type deliverBudgetFacts struct {
	// Tokens is the accumulated prompt+completion token total.
	Tokens int64
	// Requests is the accumulated forwarded-request count (metered plus
	// unmetered).
	Requests int64
	// CostUsd is the derived cost in USD ("" when unknown).
	CostUsd string
	// ActiveSeconds is the accumulated active time.
	ActiveSeconds int64
	// MaxTokens / MaxCostUsd / MaxWallClockSeconds are the caps (nil = no
	// cap; "" wall clock = no cap).
	MaxTokens           *int64
	MaxCostUsd          string
	MaxWallClockSeconds int64
	// Exceeded / ExceededReason are status.budget.exceeded* (sticky).
	Exceeded       bool
	ExceededReason coxv1alpha1.BudgetExceededReason
}

// deliverDescriptionForLoop builds the facts from the Loop's spec/status only.
// It reads NOTHING else: the body is a pure function of spec + status (the
// A4 spec asserts exactly this — the body changes when and only when the
// facts change, and never carries a runner claim).
func deliverDescriptionForLoop(loop *coxv1alpha1.Loop) deliverDescription {
	// I95: the PR body is rendered only when the deliver Job is (re)created
	// (the deliver description ConfigMap is ensured from ensureDeliver, before
	// the Job exists), while status.budget is accumulated on EVERY reconcile
	// (applyBudgetStep runs the wall-clock accumulation before the deliver
	// step). A Loop that takes minutes from Planning to Delivered therefore
	// rendered its body from a status.budget that stopped at the last
	// reconciliation BEFORE delivery was first expected (the S5 -> S6 phase
	// flip) — #166 printed "Budget (active time): 0s" because status.budget
	// was nil until that first Succeeded reconcile, whose wall-clock
	// accumulation adds 0 (no lastActiveStamp yet).
	//
	// A4 flake (fix/a4-flake): the wall-clock refresh (now - lastActiveStamp)
	// is the OPERATOR's job (ensureDeliverDescriptionConfig calls
	// refreshDeliverDescriptionBudget on the loop before rendering, and the
	// caller's status write persists the refreshed value). This function is
	// a PURE READER of the persisted status — it does NOT refresh. The
	// earlier implementation called refreshDeliverDescriptionBudget(loop)
	// here, which MUTATED the caller's loop IN PLACE; the caller's status
	// write then persisted the mutation, and a spec that read the loop back
	// and called this function again (to compute wantBody) measured
	// time.Since(mutatedStamp) — a SECOND mutation — and wantBody's budget
	// section diverged from the ConfigMap body (the A4 flake). Making the
	// reader pure + having the operator refresh before rendering (so the
	// refresh is persisted) makes the body deterministic: the spec reads the
	// persisted (already-refreshed) value and computes the same body as the
	// operator.
	// F83e: the pin is resolved ONCE, with the nil check the verify-history
	// append below needs anyway. A Loop with no pin has no verified commit to
	// name (the body prints "(none pinned)") and no verify record that can
	// speak for one: status.currentVerify is nil on every Loop that has not
	// reached Verifying, which is most of them.
	pin := ""
	if loop.Status.CurrentVerify != nil {
		pin = loop.Status.CurrentVerify.VerifiedCommit
	}
	// F83e: the tamper code counts only when the record belongs to THIS pin.
	// status.verify.verifiedCommit is the pin the operator copied when it
	// recorded the code (F83c), so a record whose commit differs — a forged or
	// legacy status: loops/status is user-writable, D85 — is not evidence about
	// this delivery and reads as "no evidence" (-1, the fail-closed reading).
	// `pin != ""` matters too: otherwise an empty record would match a Loop
	// with no pin.
	//
	// F69: the same match is the PASS evidence for the "Last verify" line
	// (VerifyAccepted), computed once here. The pin alone is not evidence: the
	// operator writes it at the Verifying transition from the agent's claimed
	// headCommit (loop_s4_phase.go), and it survives a failing verify (only the
	// iterate / re-plan paths clear it), so "a pin exists" does not mean "the
	// checks passed".
	v := loop.Status.Verify
	verifyAccepted := v != nil && pin != "" && v.VerifiedCommit == pin
	tamper := int32(-1)
	if verifyAccepted && v.TamperExitCode != nil {
		tamper = *v.TamperExitCode
	}
	var outputs []verifyOutputFact
	if verifyAccepted {
		outputs = verifyOutputFacts(loop)
	}
	budget := &deliverBudgetFacts{}
	if loop.Status.Budget != nil {
		b := loop.Status.Budget
		budget.Tokens = b.PromptTokens + b.CompletionTokens
		budget.Requests = b.Requests
		budget.CostUsd = b.CostUsd
		budget.ActiveSeconds = b.ActiveSeconds
		budget.Exceeded = b.Exceeded
		budget.ExceededReason = b.ExceededReason
	}
	if loop.Spec.Budget != nil {
		budget.MaxTokens = loop.Spec.Budget.MaxTokens
		budget.MaxCostUsd = string(loop.Spec.Budget.MaxCostUsd)
		if loop.Spec.Budget.MaxWallClock != "" {
			if d, err := durationToSeconds(loop.Spec.Budget.MaxWallClock); err == nil {
				budget.MaxWallClockSeconds = d
			}
		}
	}
	// The per-iteration verify record (A4 "the verify results per
	// iteration"): the operator's status.stallHistory verify-failure
	// entries (in the ring's order, oldest first) plus the final pass (the
	// iteration the delivery names, with the pinned verifiedCommit). A
	// stallHistory failure and the final pass are distinct: a failing
	// verify never pins a commit, and the final pass is the verify that did
	// pin one (status.currentVerify). Both are operator-side (the ring is
	// the operator's record of the verify Job pods' exit codes, and
	// status.currentVerify is the operator's pin) — never a runner claim.
	var verifyHistory []verifyHistoryEntry
	for i := range loop.Status.StallHistory {
		verifyHistory = append(verifyHistory, verifyHistoryEntry{
			Iteration: loop.Status.StallHistory[i].Iteration,
			Check:     loop.Status.StallHistory[i].Check,
			Pass:      false,
			At:        loop.Status.StallHistory[i].At,
		})
	}
	if loop.Status.CurrentVerify != nil && loop.Status.CurrentVerify.VerifiedCommit != "" {
		verifyHistory = append(verifyHistory, verifyHistoryEntry{
			Iteration:      loop.Status.Iteration,
			Pass:           true,
			VerifiedCommit: loop.Status.CurrentVerify.VerifiedCommit,
		})
	}
	return deliverDescription{
		Namespace:          loop.Namespace,
		Name:               loop.Name,
		Goal:               loop.Spec.Goal,
		Iteration:          loop.Status.Iteration,
		MaxIterations:      loop.Spec.Loop.MaxIterations,
		VerifiedCommit:     pin,
		VerifyAccepted:     verifyAccepted,
		VerifyOutputs:      outputs,
		DeclaredCheckCount: len(loop.Spec.Verify.AcceptanceChecks),
		TamperClean:        tamper,
		VerifyHistory:      verifyHistory,
		Budget:             budget,
		Judge:              judgeFactsFromLoop(loop),
		Handoff:            handoffClaimsFromLoop(loop),
	}
}

// handoffClaimsFromLoop copies the agent's recorded claims, or returns nil when
// the Loop has no HandoffRecorded condition.
func handoffClaimsFromLoop(loop *coxv1alpha1.Loop) *handoffClaims {
	c := handoffCondition(loop)
	if c == nil {
		return nil
	}
	claims := &handoffClaims{Reason: c.Reason}
	if h := loop.Status.Handoff; h != nil {
		claims.NotDone, claims.Issues, claims.Withheld = h.NotDone, h.Issues, h.Withheld
		// status.handoff.truncated is also set when only a command was cut. The
		// reader drops every command before it drops an entry, so entries can be
		// missing only at the item limit or when no command is left.
		claims.MayHaveMore = h.Truncated && (len(h.NotDone) >= handoff.MaxItems ||
			len(h.Issues) >= handoff.MaxItems || len(h.Commands) == 0)
	}
	return claims
}

// handoffWrapColumns is where the Handoff section wraps: a code block does not
// wrap by itself, and an entry is up to 300 characters.
const handoffWrapColumns = 88

// handoffSection renders the agent's claims. The text is the agent's, so it goes
// in a fence it cannot close: there it is not markdown, a mention notifies
// nobody, and "Fixes #1" closes nothing.
func handoffSection(h *handoffClaims) string {
	if h == nil {
		return ""
	}
	var s strings.Builder
	s.WriteString("\n## Handoff (claimed by the agent, not verified)\n\n")
	switch h.Reason {
	case handoffRecordedReason:
	case handoffReadingReason:
		s.WriteString("The agent's handoff was not read in time for this description. `kubectl cox describe` shows it once it is.\n")
		return s.String()
	default:
		fmt.Fprintf(&s, "No handoff was recorded (%s), so it is not known whether the agent considers its work complete.\n", oneLine(h.Reason))
		return s.String()
	}
	if len(h.NotDone)+len(h.Issues) == 0 {
		s.WriteString("The agent claimed no unfinished work and no issues.\n")
	} else {
		s.WriteString("What the agent says it left undone and the issues it says it found. " +
			"The operator did not check this, and it did not affect the verify result or this delivery.\n\n")
		var block strings.Builder
		for _, item := range h.NotDone {
			block.WriteString(wrapEntry("not done: ", item))
		}
		for _, item := range h.Issues {
			block.WriteString(wrapEntry("issue:    ", item))
		}
		fence := fenceFor(block.String())
		fmt.Fprintf(&s, "%s\n%s%s\n", fence, block.String(), fence)
	}
	if h.MayHaveMore {
		s.WriteString("\nSome entries may have been left out to fit the size limit.\n")
	}
	if h.Withheld > 0 {
		fmt.Fprintf(&s, "\n%d handoff entry(s) withheld because they look like a secret.\n", h.Withheld)
	}
	return s.String()
}

// wrapEntry renders label and text on lines of about handoffWrapColumns,
// broken at spaces, with the following lines indented under the text.
func wrapEntry(label, text string) string {
	var s strings.Builder
	s.WriteString(label)
	column := 0
	for word := range strings.FieldsSeq(text) {
		width := utf8.RuneCountInString(word)
		switch {
		case column == 0:
		case column+1+width > handoffWrapColumns:
			s.WriteString("\n" + strings.Repeat(" ", len(label)))
			column = 0
		default:
			s.WriteString(" ")
			column++
		}
		s.WriteString(word)
		column += width
	}
	s.WriteString("\n")
	return s.String()
}

// judgeFactsFromLoop copies status.judge into the facts struct (nil when
// status.judge is nil — the body then carries no Judge line). It reads only
// the operator's own record: the fixed shape the operator recorded from the
// Judge Job's termination message (ADR-0011). Never a runner claim.
func judgeFactsFromLoop(loop *coxv1alpha1.Loop) *judgeFacts {
	if loop.Status.Judge == nil {
		return nil
	}
	return &judgeFacts{
		Verdict:   loop.Status.Judge.Verdict,
		Score:     loop.Status.Judge.Score,
		Reason:    loop.Status.Judge.Reason,
		Truncated: loop.Status.Judge.Truncated,
	}
}

// durationToSeconds converts a Go-duration string to whole seconds for the
// description (a display fact, not a gate input; a parse failure yields an
// error the caller treats as "no cap"). Distinct from the reconciler's
// parseMaxWallClockSeconds (the budget DECISION's parser, which returns 0 on
// error): the display path wants the error (a malformed cap prints "no cap",
// never a wrong number).
func durationToSeconds(s string) (int64, error) {
	var total int64
	i := 0
	for i < len(s) {
		digits := 0
		for i+digits < len(s) && s[i+digits] >= '0' && s[i+digits] <= '9' {
			digits++
		}
		if digits == 0 {
			return 0, fmt.Errorf("malformed duration part at %q", s[i:])
		}
		n, err := strconv.ParseInt(s[i:i+digits], 10, 64)
		if err != nil {
			return 0, err
		}
		i += digits
		unitStart := i
		for i < len(s) && (s[i] >= 'a' && s[i] <= 'z' || s[i] == 'µ') {
			i++
		}
		unit := s[unitStart:i]
		if unit == "" {
			return 0, fmt.Errorf("duration number without a unit: %q", s)
		}
		switch unit {
		case "ns":
			// Sub-second: display as 0s (a description fact, not a gate).
		case "us", "µs":
			// Sub-second.
		case "ms":
			if n >= 1000 {
				total += n / 1000
			}
		case "s":
			total += n
		case "m":
			total += n * 60
		case "h":
			total += n * 3600
		default:
			return 0, fmt.Errorf("unknown duration unit %q", unit)
		}
	}
	return total, nil
}

// renderDeliverDescriptionBody renders the facts body as the PR description
// (markdown). It is a PURE function of the struct (no clock, no I/O) so a
// spec can call it with a fixed fixture and assert the exact body — the
// facts section is the operator's text, and the body is deterministic.
func renderDeliverDescriptionBody(d deliverDescription) string {
	var b strings.Builder
	b.WriteString("# coxswain delivery\n\n")
	b.WriteString("Delivered by the coxswain operator from the verified commit\n\n")
	fmt.Fprintf(&b, "- **Loop:** %s/%s\n", d.Namespace, d.Name)
	fmt.Fprintf(&b, "- **Goal:** %s\n", oneLine(d.Goal))
	if d.MaxIterations > 0 {
		fmt.Fprintf(&b, "- **Iterations:** %d of %d max\n", d.Iteration, d.MaxIterations)
	} else {
		fmt.Fprintf(&b, "- **Iterations:** %d (maxIterations unset)\n", d.Iteration)
	}
	if d.VerifiedCommit == "" {
		b.WriteString("- **Verified commit:** (none pinned)\n")
	} else {
		fmt.Fprintf(&b, "- **Verified commit:** `%s`\n", d.VerifiedCommit)
	}
	switch {
	case d.TamperClean < 0:
		b.WriteString("- **Tamper check:** no tamper evidence (fail-closed reading)\n")
	case d.TamperClean == 0:
		b.WriteString("- **Tamper check:** clean (no protected path changed)\n")
	default:
		fmt.Fprintf(&b, "- **Tamper check:** exit %d (a protected path changed)\n", d.TamperClean)
	}
	// F69: the "Last verify" line is the operator's own record, never the
	// Loop's last-status text (status.progress.lastResultStatus, which is the
	// runner's claim on every phase claim).
	//
	// "Passed" is keyed on VerifyAccepted — the verify RECORD naming this pin —
	// not on the pin's presence: the pin is claim-chosen and survives a failing
	// verify (see the VerifiedCommit field doc). Without an accepted record the
	// newest recorded verify failure (the stall ring) speaks; with neither
	// there is no operator record to print. That last branch is unreachable at
	// delivery today (deliveryEnabled requires the pin and a passed verify), but
	// it keeps the line honest on the function's own inputs rather than on its
	// callers' gate.
	switch {
	case d.VerifyAccepted:
		// T-69: the pass line states the COUNT of the author-declared checks
		// (spec.verify.acceptanceChecks) plus the fact — never maps checks to
		// ACs (Verify's contract is the declared checks, D21, ADR-0005).
		s := "s"
		if d.DeclaredCheckCount == 1 {
			s = ""
		}
		fmt.Fprintf(&b, "- **Last verify:** the %d declared check%s passed\n", d.DeclaredCheckCount, s)
	default:
		if e, ok := lastFailedVerify(d.VerifyHistory); ok {
			// The ring's Check is the verify Job's check CONTAINER name
			// (check-<i>, loop_verify_job.go), not the acceptance check's text:
			// name it as the container it is rather than calling it a check.
			check := oneLine(e.Check)
			if check == "" {
				check = "(unnamed)"
			}
			fmt.Fprintf(&b, "- **Last verify:** the check container %q failed (iteration %d; see the per-iteration record)\n", check, e.Iteration)
		} else {
			b.WriteString("- **Last verify:** no verify outcome recorded\n")
		}
	}
	b.WriteString(handoffSection(d.Handoff))
	b.WriteString(verifyOutputSection(d))
	b.WriteString(verifyHistoryLines(d.VerifyHistory))
	b.WriteString(budgetLines(d.Budget))
	if d.Budget != nil && d.Budget.Exceeded {
		fmt.Fprintf(&b, "- **Budget gate:** the operator gated delivery (budget %s)\n", d.Budget.ExceededReason)
	}
	b.WriteString(judgeLine(d.Judge))
	return b.String()
}

// judgeLine renders the ONE Judge line of the PR body (J1e, ADR-0011 D122).
// It renders only when j is non-nil (status.judge != nil); with j nil the
// line is absent (the body is byte-identical to the pre-Judge body). The
// line is operator-recorded: the fixed shape the operator recorded from the
// Judge Job's termination message (the boolean, the score, the one-line
// reason, the truncated flag). A false verdict, a nil verdict (Unknown) or
// a truncated diff notes the PR is held as a draft (the advisory's only
// effect on delivery, D122, D133).
func judgeLine(j *judgeFacts) string {
	if j == nil {
		return ""
	}
	trunc := ""
	if j.Truncated {
		trunc = " (diff truncated)"
	}
	held := ""
	if j.Verdict == nil || !*j.Verdict || j.Truncated {
		held = " (the PR is held as a draft)"
	}
	switch {
	case j.Verdict != nil && *j.Verdict:
		return fmt.Sprintf("- **Judge (advisory):** pass, score %d — %s%s%s\n", j.Score, oneLine(j.Reason), trunc, held)
	case j.Verdict != nil && !*j.Verdict:
		return fmt.Sprintf("- **Judge (advisory):** FAIL, score %d — %s%s%s\n", j.Score, oneLine(j.Reason), trunc, held)
	default:
		return "- **Judge (advisory):** unavailable" + trunc + held + "\n"
	}
}

// budgetLines renders the budget used-vs-limit facts under their own
// "## Budget" heading (the budget lines were previously printed directly
// after the per-iteration verify record and rendered under that section —
// R26 P3). nil budget -> one line. The body itself no longer carries a
// trailing "---": the push script's plan section supplies the single
// separator before the (labelled, fenced) plan, so there is exactly one
// "---" in the final description (R26 P3: the doubled "---").
func budgetLines(bf *deliverBudgetFacts) string {
	if bf == nil {
		return "\n## Budget\n- **Budget:** not yet read\n"
	}
	var s strings.Builder
	s.WriteString("\n## Budget\n")
	fmt.Fprintf(&s, "- **Budget (tokens):** %d", bf.Tokens)
	if bf.MaxTokens != nil {
		fmt.Fprintf(&s, " of %d cap", *bf.MaxTokens)
	} else {
		s.WriteString(" (no cap)")
	}
	s.WriteString("\n")
	fmt.Fprintf(&s, "- **Budget (requests):** %d\n", bf.Requests)
	if bf.CostUsd != "" {
		fmt.Fprintf(&s, "- **Budget (cost):** $%s", bf.CostUsd)
		if bf.MaxCostUsd != "" {
			fmt.Fprintf(&s, " of $%s cap", bf.MaxCostUsd)
		} else {
			s.WriteString(" (no cap)")
		}
		s.WriteString("\n")
	}
	fmt.Fprintf(&s, "- **Budget (active time):** %s", humanDurationSeconds(bf.ActiveSeconds))
	if bf.MaxWallClockSeconds > 0 {
		fmt.Fprintf(&s, " of %s cap", humanDurationSeconds(bf.MaxWallClockSeconds))
	} else {
		s.WriteString(" (no cap)")
	}
	s.WriteString("\n")
	if bf.Exceeded {
		fmt.Fprintf(&s, "- **Budget exceeded:** yes (%s)\n", bf.ExceededReason)
	}
	return s.String()
}

// lastFailedVerify returns the newest verify FAILURE the operator recorded (the
// last non-pass entry of the verify history, which is status.stallHistory in
// the ring's order), and false when the ring has no failure. It feeds the
// "Last verify" line of a body with no pin (F69); the entries are the
// operator's own record (stallHistory), never a runner claim.
func lastFailedVerify(vh []verifyHistoryEntry) (verifyHistoryEntry, bool) {
	for _, e := range slices.Backward(vh) {
		if !e.Pass {
			return e, true
		}
	}
	return verifyHistoryEntry{}, false
}

// verifyHistoryLines renders the per-iteration verify record (A4 "the verify
// results per iteration"): one line per failing iteration (from the
// operator's status.stallHistory ring, oldest first) plus the final pass
// (the iteration the delivery names, with the pinned verifiedCommit). It is a
// pure function of the entries (no clock, no I/O), so a spec can call it with
// a fixed fixture and assert the exact section.
//
// A failing line names the iteration, the failing check, and when the verify
// Job finished (the stallHistory entry's kubelet-recorded time — operator-
// side, never a runner claim). The final pass names the iteration and the
// pinned verifiedCommit. An empty history (a first-iteration success with no
// recorded stall) prints a single "iteration N passed" line (the pass is the
// delivery's own pinned commit, so it is always present for a delivered
// Loop).
func verifyHistoryLines(vh []verifyHistoryEntry) string {
	if len(vh) == 0 {
		// No stallHistory and no pinned commit (a fixture that never verified)
		// — the section is empty (the body has no per-iteration record to show).
		return ""
	}
	var s strings.Builder
	s.WriteString("\n## Verify results per iteration\n")
	for _, e := range vh {
		if e.Pass {
			if e.VerifiedCommit == "" {
				fmt.Fprintf(&s, "- iteration %d: passed\n", e.Iteration)
			} else {
				fmt.Fprintf(&s, "- iteration %d: passed (verified commit `%s`)\n", e.Iteration, e.VerifiedCommit)
			}
		} else {
			check := oneLine(e.Check)
			if check == "" {
				check = "(check unnamed)"
			}
			if e.At.IsZero() {
				fmt.Fprintf(&s, "- iteration %d: FAILED (%s)\n", e.Iteration, check)
			} else {
				fmt.Fprintf(&s, "- iteration %d: FAILED (%s) at %s\n", e.Iteration, check, e.At.UTC().Format("2006-01-02 15:04:05Z"))
			}
		}
	}
	return s.String()
}

// humanDurationSeconds renders whole seconds as a compact Go-style duration.
func humanDurationSeconds(total int64) string {
	h := total / 3600
	m := (total % 3600) / 60
	sec := total % 60
	if h > 0 {
		return fmt.Sprintf("%dh%dm%ds", h, m, sec)
	}
	if m > 0 {
		return fmt.Sprintf("%dm%ds", m, sec)
	}
	return fmt.Sprintf("%ds", sec)
}

// oneLine collapses a (possibly multi-line) user string to a single line for
// the body (newlines -> " / "; surrounding whitespace trimmed). The goal and
// a verify history entry's check name are user/verify text and must not break
// the bullet layout; the raw values stay in the Loop's spec/status — this is
// display shaping only. (The runner's claim text is not shaped here because
// it is not rendered at all — F69.)
func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\n", " / ")
	return strings.TrimSpace(s)
}

// refreshDeliverDescriptionBudget accumulates the wall clock into
// status.budget the way applyBudgetStep does (loop_p2d_budget.go: add
// now - lastActiveStamp, floor at 0, set the stamp to now), but ONLY the
// wall-clock half (no proxy read, no cap re-application). I95: the facts
// body is rendered before the deliver Job is created, when the last
// budget accumulation may be minutes old (the applyBudgetStep call in the
// same reconcile runs on the loop object and is not yet visible here when
// the body is rendered — the body is a snapshot; see the comment on
// deliverDescriptionForLoop). It mutates the caller's loop IN PLACE so the
// caller's subsequent status write (finalizeLoopStatus persists the loop
// after the deliver step) carries the refresh — the body and the persisted
// status agree on the value, and a later reconcile does not re-measure the
// same interval (the stamp is already current).
//
// It is a no-op when the Loop is Paused or finished, as in applyBudgetStep. A
// finished Loop with a delivery comes here on every pass, and again after a
// redeliver, so without the guard it would gain active time for ever (T-189).
// The first body is rendered while the Loop is held at Verifying (P5f). It is NOT gated on
// spec.budget.maxWallClock: the wall clock is always accumulated (I95, the
// cap only decides enforcement, not recording).
func refreshDeliverDescriptionBudget(loop *coxv1alpha1.Loop) {
	if loopPaused(loop) || isTerminalPhase(loop.Status.Phase) {
		return
	}
	if loop.Status.Budget == nil || loop.Status.Budget.LastActiveStamp == nil {
		// Nothing to accumulate: no existing budget or no stamp yet. The
		// deliver description body prints 0s (the zero value) — that is
		// correct for a Loop that has never been reconciled with a stamp.
		return
	}
	now := time.Now()
	loop.Status.Budget.ActiveSeconds += max(0, int64(now.Sub(loop.Status.Budget.LastActiveStamp.Time)/time.Second))
	st := metav1.NewTime(now)
	loop.Status.Budget.LastActiveStamp = &st
}
