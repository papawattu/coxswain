package runner

// SA2 (docs/PLAN-STANDARD-AGENT-RUNTIME.md, D152 (a)): the standard-agent
// image's engine spec, agents/standard-agent/engine.json, run by the CLIEngine.
// The runtime (agents/standard-agent/runtime/src/cli.ts) is replaced by a fake
// that exits with each of its exit codes, so these specs pin how the runner
// maps them: 0 is the answer, every other code blocks the phase with
// EngineFailed and the runtime's last stderr line.

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func standardAgentSpec(t *testing.T) EngineSpec {
	t.Helper()
	s, err := LoadEngineSpec(filepath.Join("..", "agents", "standard-agent", "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// The runtime gets the baked bundle and a thread dir under $HOME (/scratch in
// the sandbox), never under the workspace: the thread is the runtime's state,
// not the agent's work product, so the Implementing commit cannot pick it up.
func TestStandardAgentEngineSpecRunsTheRuntimeWithTheThreadOutsideTheWorkspace(t *testing.T) {
	s := standardAgentSpec(t)
	want := []string{"node", "/opt/coxswain/runtime.mjs", "/opt/coxswain/agent.mjs", "${HOME}/thread", "${COX_PROMPT}"}
	if strings.Join(s.Command, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("command = %q; want %q", s.Command, want)
	}
	if s.Answer != "" && s.Answer != "stdout" {
		t.Fatalf("answer = %q; the runtime prints only the answer on stdout", s.Answer)
	}
	home, ws := t.TempDir(), t.TempDir()
	e := CLIEngine{Spec: s, Getenv: func(k string) string { return map[string]string{"HOME": home}[k] }}
	argv, _, _, err := e.prepare(EngineRequest{Workspace: ws, Phase: PhasePlanning, Prompt: "the prompt"})
	if err != nil {
		t.Fatal(err)
	}
	thread := argv[3]
	if thread != filepath.Join(home, "thread") || strings.HasPrefix(thread, ws+string(filepath.Separator)) {
		t.Fatalf("thread dir = %q; want %s/thread, outside the workspace %s", thread, home, ws)
	}
	if argv[4] != "the prompt" {
		t.Fatalf("prompt arg = %q", argv[4])
	}
}

// The runtime's exit codes (cli.ts EXIT) and what the phase becomes.
func TestStandardAgentExitCodesMapToThePhaseOutcome(t *testing.T) {
	for _, tc := range []struct {
		code int
		what string
	}{
		{0, "settled idle with an answer"},
		{1, "settled failed (step_error, session_fail, fatal_error)"},
		{2, "usage error, invalid package, or nothing to run"},
		{3, "thread already executing (Runtime §11)"},
		{4, "safety limit (max_side_steps, max_session_turns, max_total_steps)"},
		{143, "SIGTERM: aborted and settled"},
	} {
		t.Run(strconv.Itoa(tc.code), func(t *testing.T) {
			rec, home, ws := t.TempDir(), t.TempDir(), t.TempDir()
			spec := standardAgentSpec(t)
			cli := fakeCLI(t, `echo "the answer is 391"; echo '{"ev":"settled"}' >&2; `+
				`echo "runtime says `+tc.what+`" >&2; exit `+strconv.Itoa(tc.code))
			spec.Command = append([]string{cli}, spec.Command[1:]...)
			spec.Env = map[string]string{"FAKE_REC": rec}
			eng := CLIEngine{Spec: spec, Getenv: func(k string) string { return map[string]string{"HOME": home}[k] }}
			res, claim := phaseRunWith(t, ws, PhasePlanning, eng, nil)

			argv, _ := os.ReadFile(filepath.Join(rec, "argv"))
			if args := strings.Split(string(argv), "\n--\n"); len(args) < 3 || args[2] != filepath.Join(home, "thread") {
				t.Fatalf("argv = %q; want the thread dir %s/thread as the third argument", args, home)
			}
			if tc.code == 0 {
				plan, err := os.ReadFile(filepath.Join(ws, resultDirName, planFileName))
				if res.Status != statusSuccess || claim["status"] != statusSuccess || err != nil ||
					string(plan) != "the answer is 391" {
					t.Fatalf("exit 0: status %q claim %v PLAN.md %q (%v); want success with the stdout answer",
						res.Status, claim, plan, err)
				}
				return
			}
			want := "EngineFailed: standard-agent exit " + strconv.Itoa(tc.code) + ": runtime says " + tc.what
			if res.Status != statusBlocked || claim["status"] != statusBlocked || res.VerificationNotes != want {
				t.Fatalf("exit %d: status %q claim %v reason %q; want blocked %q",
					tc.code, res.Status, claim, res.VerificationNotes, want)
			}
			if _, err := os.Stat(filepath.Join(ws, resultDirName, planFileName)); err == nil {
				t.Fatalf("exit %d: a failed run must not write PLAN.md", tc.code)
			}
		})
	}
}
