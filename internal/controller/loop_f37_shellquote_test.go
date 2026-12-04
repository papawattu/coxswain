package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// f37Values are the values shellQuote must round-trip through sh byte for
// byte: 0..3 apostrophes, backslashes, command substitution, backticks,
// newlines, and the injection payload '; id; ' (F37: the three-quote escape
// left the string open after one apostrophe and ran `id` after two).
var f37Values = []string{
	"",
	"plain",
	"no apostrophe at all",
	"one'apostrophe",
	"two'apos'trophes",
	"three'a'p'ostrophes",
	"'",
	"''",
	"'''",
	`back\slash and \' and \\`,
	"$(touch PWNED)",
	"`touch PWNED`",
	"$HOME ${HOME} $?",
	"line one\nline two\n",
	"'; touch PWNED; '",
	"x' ; touch PWNED ; echo '",
	"Fix the user's login",
}

// TestShellQuoteRoundTripsThroughSh executes sh with the quoted value and
// asserts the output equals the value byte for byte and nothing else ran
// (the working dir stays free of PWNED). Mutation: restore the three-quote
// replacement (three apostrophes) and the apostrophe cases FAIL.
func TestShellQuoteRoundTripsThroughSh(t *testing.T) {
	for _, v := range f37Values {
		dir := t.TempDir()
		cmd := exec.Command("sh", "-c", "printf '%s' "+shellQuote(v))
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("value %q: sh failed: %v: %s", v, err, out)
			continue
		}
		if string(out) != v {
			t.Errorf("value %q: sh printed %q", v, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "PWNED")); err == nil {
			t.Errorf("value %q: injected command ran (PWNED exists)", v)
		}
	}
}

// TestPhaseInitApostropheFeedback runs the REAL generated phase-init binary
// (D154 (a): the container execs coxswain-init, no sh) with plan feedback
// carrying apostrophes and an injection payload, and asserts the feedback
// file holds the value byte for byte and nothing else ran (the value travels
// as ONE argv entry — the F37 injection-safety property now holds by
// construction: there is no shell to quote for).
func TestPhaseInitApostropheFeedback(t *testing.T) {
	for _, fb := range []string{"the plan doesn't cover the user's case", "x'; touch PWNED; echo '"} {
		ws := d154PhaseInitExec(t, coxv1alpha1.LoopPhasePlanning, 1, 2, strings.Repeat("a", 64), fb)
		got, err := os.ReadFile(filepath.Join(ws, ".coxswain", coxPlanFeedbackFile))
		if err != nil {
			t.Fatalf("feedback %q: %v", fb, err)
		}
		if string(got) != fb {
			t.Errorf("feedback file = %q, want %q", got, fb)
		}
		if _, err := os.Stat(filepath.Join(ws, "PWNED")); err == nil {
			t.Errorf("feedback %q: injected command ran", fb)
		}
	}
}
