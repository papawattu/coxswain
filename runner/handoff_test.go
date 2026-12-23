package runner

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func readHandoffFile(t *testing.T, ws string) handoffFile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(ws, resultDirName, handoffFileName))
	if err != nil {
		t.Fatalf("read handoff.json: %v", err)
	}
	var h handoffFile
	if err := json.Unmarshal(data, &h); err != nil {
		t.Fatalf("handoff.json: %v (%s)", err, data)
	}
	return h
}

// fakeModelCommands asks for each command in turn, then gives the answer. An
// empty answer makes every later call fail, so the run is blocked.
func fakeModelCommands(t *testing.T, commands []string, answer string) *httptest.Server {
	t.Helper()
	step := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		msg := map[string]any{"role": "assistant", "content": answer}
		if step < len(commands) {
			args, _ := json.Marshal(map[string]string{"command": commands[step]})
			msg = map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"id": fmt.Sprint(step), "type": "function",
				"function": map[string]any{"name": "shell", "arguments": string(args)},
			}}}
		} else if answer == "" {
			http.Error(w, "no more", http.StatusBadRequest)
			return
		}
		step++
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg}}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func runImplementing(t *testing.T, ws string, srv *httptest.Server) (Result, map[string]any) {
	t.Helper()
	claimPath, cleanup := s4ClaimPath(t)
	defer cleanup()
	writeDesiredPhase(t, ws, PhaseImplementing)
	res := PhaseRun(PhaseConfig{Workspace: ws, Goal: "g", BaseURL: srv.URL, Model: "m",
		PollInterval: 5 * time.Millisecond, ShellTimeout: 300 * time.Millisecond}, make(chan any))
	return res, parseClaim(t, claimPath)
}

func TestImplementingWritesHandoff(t *testing.T) {
	ws := t.TempDir()
	initTestRepo(t, ws)
	srv := fakeModelCommands(t, []string{"true", "exit 3", "sleep 5"},
		"Changed a.go.\nLESSON: a.go needs a tag\nNOT DONE: the docs\nare still old\n"+
			"ISSUE: b_test.go is flaky\n\nVerified with go test.")
	res, claim := runImplementing(t, ws, srv)
	if res.Status != statusSuccess {
		t.Fatalf("status = %q (%s)", res.Status, res.VerificationNotes)
	}
	want := handoffFile{
		NotDone:     []string{"the docs are still old"},
		Issues:      []string{"b_test.go is flaky"},
		Commands:    []commandRun{{"true", 0}, {"exit 3", 3}, {"sleep 5", -1}},
		CommandsRun: 3,
	}
	if got := readHandoffFile(t, ws); !reflect.DeepEqual(got, want) {
		t.Errorf("handoff = %+v, want %+v", got, want)
	}
	if claim["handoffAvailable"] != true {
		t.Errorf("claim handoffAvailable = %v, want true", claim["handoffAvailable"])
	}
	// The new markers end a lesson.
	lessons, err := os.ReadFile(filepath.Join(ws, resultDirName, lessonsFileName))
	if err != nil || string(lessons) != `["a.go needs a tag"]` {
		t.Errorf("lessons = %s (%v)", lessons, err)
	}
}

// A blocked run has no answer, but what it ran is still worth handing over, and
// an earlier iteration's handoff must not stand in for it.
func TestBlockedImplementingReplacesHandoff(t *testing.T) {
	ws := t.TempDir()
	initTestRepo(t, ws)
	writeHandoffFile(ws, "NOT DONE: from an earlier iteration", nil)
	res, claim := runImplementing(t, ws, fakeModelCommands(t, []string{"exit 7"}, ""))
	if res.Status != statusBlocked {
		t.Fatalf("status = %q, want blocked", res.Status)
	}
	want := handoffFile{Commands: []commandRun{{"exit 7", 7}}, CommandsRun: 1}
	if got := readHandoffFile(t, ws); !reflect.DeepEqual(got, want) {
		t.Errorf("handoff = %+v, want %+v", got, want)
	}
	if claim["handoffAvailable"] != true {
		t.Errorf("claim handoffAvailable = %v, want true", claim["handoffAvailable"])
	}
}

// A run refused before the agent started (a plan mismatch) leaves no handoff.
func TestPlanMismatchRemovesHandoff(t *testing.T) {
	ws := t.TempDir()
	initTestRepo(t, ws)
	writeHandoffFile(ws, "NOT DONE: from an earlier iteration", nil)
	planHash := filepath.Join(ws, resultDirName, "plan-hash")
	if err := os.WriteFile(planHash, []byte(strings.Repeat("a", 64)), 0o644); err != nil {
		t.Fatal(err)
	}
	res, claim := runImplementing(t, ws, fakeModelCommands(t, nil, "never asked"))
	if !res.PlanMismatch {
		t.Fatalf("precondition: want a plan mismatch, got %+v", res)
	}
	if handoffFileAvailable(ws) || claim["handoffAvailable"] != false {
		t.Errorf("a stale handoff survived (claim %v)", claim["handoffAvailable"])
	}
}

func TestHandoffFileIsBounded(t *testing.T) {
	ws := t.TempDir()
	var answer strings.Builder
	for i := range 8 {
		fmt.Fprintf(&answer, "NOT DONE: part %d %s\n", i, strings.Repeat("word ", 100))
	}
	cmds := make([]commandRun, 0, 25)
	for i := range 25 {
		cmds = append(cmds, commandRun{Command: fmt.Sprintf("echo %d\n%s", i, strings.Repeat("x ", 300)), ExitCode: i})
	}
	writeHandoffFile(ws, answer.String(), cmds)
	h := readHandoffFile(t, ws)
	if len(h.NotDone) != maxHandoffItems || len(h.Commands) != maxHandoffCommands || h.CommandsRun != 25 || !h.Truncated {
		t.Fatalf("not bounded: %d items, %d commands, run %d, truncated %v",
			len(h.NotDone), len(h.Commands), h.CommandsRun, h.Truncated)
	}
	if h.Commands[9].ExitCode != 24 {
		t.Errorf("the last command must be kept, got exit %d", h.Commands[9].ExitCode)
	}
	for _, s := range h.NotDone {
		if n := len([]rune(s)); n > maxHandoffItemChars {
			t.Errorf("item of %d characters", n)
		}
	}
	for _, c := range h.Commands {
		if n := len([]rune(c.Command)); n > maxHandoffCommandChars || strings.Contains(c.Command, "\n") {
			t.Errorf("command of %d characters: %q", n, c.Command)
		}
	}
}

// The operator screens for secrets after this cut, so a word is never split: a
// piece of a token would be too short for its pattern.
func TestCutAtSpaceNeverSplitsAWord(t *testing.T) {
	secret := "SECRETSECRETSECRETSECRET"
	for pad := 170; pad <= 200; pad++ {
		got, cut := cutAtSpace(strings.Repeat("a", pad)+" "+secret, maxHandoffCommandChars)
		if len([]rune(got)) > maxHandoffCommandChars {
			t.Fatalf("pad %d: %d characters", pad, len([]rune(got)))
		}
		if cut && strings.Contains(got, "S") {
			t.Fatalf("pad %d: a piece of the word is left: %q", pad, got)
		}
	}
	if got, cut := cutAtSpace(strings.Repeat("b", 500), 200); got != "…" || !cut {
		t.Errorf("one long word = %q, %v", got, cut)
	}
}
