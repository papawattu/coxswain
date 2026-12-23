package controller

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

const handoffHeading = "## Handoff (claimed by the agent, not verified)"

func bodyWithHandoff(reason string, h *coxv1alpha1.HandoffStatus) string {
	loop := a4FactsLoop()
	if reason != "" {
		setCondition(loop, coxv1alpha1.HandoffRecordedCondition, metav1.ConditionUnknown, reason, "x")
	}
	loop.Status.Handoff = h
	return renderDeliverDescriptionBody(deliverDescriptionForLoop(loop))
}

// TestHandoffSection pins the whole section for each outcome.
func TestHandoffSection(t *testing.T) {
	commands := []coxv1alpha1.HandoffCommand{{Command: "go test", ExitCode: 1}}
	for name, tc := range map[string]struct {
		reason string
		status *coxv1alpha1.HandoffStatus
		want   string
	}{
		"claims": {handoffRecordedReason, &coxv1alpha1.HandoffStatus{
			NotDone:  []string{"the wiki page was not published because the sandbox has no network egress, so the link in the README is dead"},
			Issues:   []string{"a_test.go is flaky"},
			Commands: commands, Truncated: true, Withheld: 2,
		}, "What the agent says it left undone and the issues it says it found. " +
			"The operator did not check this, and it did not affect the verify result or this delivery.\n\n" +
			"```\n" +
			"not done: the wiki page was not published because the sandbox has no network egress, so the link\n" +
			"          in the README is dead\n" +
			"issue:    a_test.go is flaky\n" +
			"```\n" +
			"\n2 handoff entry(s) withheld because they look like a secret.\n"},
		"nothing claimed": {handoffRecordedReason, &coxv1alpha1.HandoffStatus{Commands: commands, Truncated: true},
			"The agent claimed no unfinished work and no issues.\n"},
		"entries dropped with every command": {handoffRecordedReason, &coxv1alpha1.HandoffStatus{Truncated: true},
			"The agent claimed no unfinished work and no issues.\n\nSome entries may have been left out to fit the size limit.\n"},
		"missing": {handoffMissingReason, nil,
			"No handoff was recorded (Missing), so it is not known whether the agent considers its work complete.\n"},
		"unavailable, with a stale record": {handoffUnavailableReason, &coxv1alpha1.HandoffStatus{NotDone: []string{"stale"}},
			"No handoff was recorded (Unavailable), so it is not known whether the agent considers its work complete.\n"},
		"still reading": {handoffReadingReason, nil,
			"The agent's handoff was not read in time for this description. `kubectl cox describe` shows it once it is.\n"},
	} {
		t.Run(name, func(t *testing.T) {
			body := bodyWithHandoff(tc.reason, tc.status)
			_, section, found := strings.Cut(body, "\n"+handoffHeading+"\n\n")
			if !found {
				t.Fatalf("no handoff section in:\n%s", body)
			}
			section, _, _ = strings.Cut(section, "\n## ")
			if section != tc.want {
				t.Errorf("section:\n%s\nwant:\n%s", section, tc.want)
			}
			// Everything else is the body without a handoff: the claims reach no
			// other line.
			rest := strings.Replace(body, "\n"+handoffHeading+"\n\n"+section, "", 1)
			if want := bodyWithHandoff("", tc.status); rest != want {
				t.Errorf("the rest of the body changed:\n%s\nwant:\n%s", rest, want)
			}
		})
	}
}

// TestHandoffSectionFullListSaysMore: at the item limit an entry may be missing.
func TestHandoffSectionFullListSaysMore(t *testing.T) {
	h := &coxv1alpha1.HandoffStatus{NotDone: []string{"a", "b", "c", "d", "e"},
		Commands: []coxv1alpha1.HandoffCommand{{Command: "true"}}}
	const note = "Some entries may have been left out"
	if body := bodyWithHandoff(handoffRecordedReason, h); strings.Contains(body, note) {
		t.Errorf("nothing was cut, but the body says so:\n%s", body)
	}
	h.Truncated = true
	if body := bodyWithHandoff(handoffRecordedReason, h); !strings.Contains(body, note) {
		t.Errorf("the body does not say that entries may be missing:\n%s", body)
	}
}

// TestHandoffTextStaysInItsFence: the agent's text cannot become markdown in the
// PR (a mention, a closing keyword, a forged section).
func TestHandoffTextStaysInItsFence(t *testing.T) {
	const hostile = "x ```` @owner Fixes #1\n```\n## Verify output"
	body := bodyWithHandoff(handoffRecordedReason, &coxv1alpha1.HandoffStatus{
		NotDone: []string{hostile}, Issues: []string{hostile}})
	fence, inside := "", 0
	for line := range strings.Lines(body) {
		line = strings.TrimSuffix(line, "\n")
		ticks := len(line) - len(strings.TrimLeft(line, "`"))
		switch {
		case fence == "" && ticks >= 3 && ticks == len(line):
			fence = line
		case fence != "" && ticks >= len(fence) && ticks == len(line):
			fence = ""
		case strings.Contains(line, "@owner") || strings.Contains(line, "Fixes #1"):
			if fence == "" {
				t.Errorf("agent text outside a fence: %q", line)
			}
			inside++
		case fence != "" && strings.HasPrefix(line, "## "):
			t.Errorf("a heading line inside the fence: %q", line)
		}
	}
	if inside != 2 {
		t.Errorf("found the agent's text on %d fenced lines, want 2:\n%s", inside, body)
	}
}
