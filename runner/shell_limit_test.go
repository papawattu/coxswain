package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/papawattu/coxswain/runner/testhelper"
)

// T-133 (T-131-D1): the shell time limit defaults to 300 seconds, the agent is
// told the limit before it runs a command, and it is told when the limit, and
// only the limit, ended one.

// limitLineFor is the line the agent reads. It is spelled out here, not taken
// from the runner, so a change to the wording is a deliberate one.
func limitLineFor(seconds string) string {
	return "[runner] The runner stopped this command at its time limit of " + seconds + " seconds."
}

// anyLimitLine is the part of the line that does not depend on the limit.
const anyLimitLine = "The runner stopped this command"

func shellArgs(t *testing.T, command string) string {
	t.Helper()
	b, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// toolOutputFor runs one shell command through run() and returns the tool
// message the next model request carries.
func toolOutputFor(t *testing.T, command string, limit time.Duration) string {
	t.Helper()
	fake := testhelper.New(testhelper.ModelResponse{
		ToolCall: &testhelper.ToolCall{ID: "c1", Name: toolNameShell, Arguments: shellArgs(t, command)},
	})
	defer fake.Close()
	run(runConfig{
		Prompt: doSomethingPrompt, Workspace: t.TempDir(), BaseURL: fake.URL,
		Model: fakeModelName, ShellTimeout: limit,
	})
	if len(fake.Requests) < 2 {
		t.Fatalf("model requests = %d, want at least 2", len(fake.Requests))
	}
	msgs := fake.Requests[1].ToolResultMessages()
	if len(msgs) != 1 {
		t.Fatalf("tool messages in request 2 = %d, want 1", len(msgs))
	}
	return msgs[0].Content
}

func TestShellTimeLimitDefaultsTo300Seconds(t *testing.T) {
	if got := newModelEngine(PhaseConfig{}).shellTimeout; got != 300*time.Second {
		t.Errorf("default shell time limit = %s, want 300s", got)
	}
}

func TestShellTimeLimitIsNamedInTheToolOutput(t *testing.T) {
	got := toolOutputFor(t, "echo before-the-limit; sleep 30", time.Second)
	if !strings.Contains(got, "before-the-limit") {
		t.Errorf("tool output = %q; want what the command printed", got)
	}
	if !strings.HasSuffix(got, "\n"+limitLineFor("1")) {
		t.Errorf("tool output = %q; want it to end with the line %q", got, limitLineFor("1"))
	}
}

func TestShellTimeLimitLineSurvivesTheOutputCut(t *testing.T) {
	got := toolOutputFor(t, "printf HEAD-MARKER; yes FILLER | head -n 200000; sleep 30", 2*time.Second)
	if !strings.Contains(got, "bytes elided") || !strings.Contains(got, "HEAD-MARKER") {
		t.Fatalf("the output was not cut as expected (%d bytes); the test proves nothing", len(got))
	}
	if !strings.HasSuffix(got, "\n"+limitLineFor("2")) {
		t.Errorf("cut tool output ends with %q; want the line %q", got[max(0, len(got)-200):], limitLineFor("2"))
	}
}

// The line must not appear when something else ended the command.
func TestShellTimeLimitLineIsAbsentWhenTheCommandFailsByItself(t *testing.T) {
	got := toolOutputFor(t, "echo broken; exit 3", 30*time.Second)
	if !strings.Contains(got, "exit status 3") {
		t.Fatalf("tool output = %q; want the command's own exit status", got)
	}
	if strings.Contains(got, anyLimitLine) {
		t.Errorf("tool output = %q; it blames the time limit for the command's own failure", got)
	}
}

func TestShellTimeLimitLineIsAbsentWhenAnotherSignalKillsTheCommand(t *testing.T) {
	got := toolOutputFor(t, "echo doomed; kill -9 $$", 30*time.Second)
	if !strings.Contains(got, "signal: killed") {
		t.Fatalf("tool output = %q; want the kill to be reported", got)
	}
	if strings.Contains(got, anyLimitLine) {
		t.Errorf("tool output = %q; it blames the time limit for a kill from elsewhere", got)
	}
}

func TestShellTimeLimitLineIsAbsentWhenThePhaseStops(t *testing.T) {
	ws := t.TempDir()
	started := filepath.Join(ws, "started")
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { // stop the phase once the command is running, as SIGTERM does
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				stop()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	got, _, err := execShell(ctx, ws, shellArgs(t, "echo running; touch started; sleep 30"), 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "signal: killed") {
		t.Fatalf("tool output = %q; want the command killed by the stop", got)
	}
	if strings.Contains(got, anyLimitLine) {
		t.Errorf("tool output = %q; it blames the time limit for a stopping phase", got)
	}
}

// At the limit the whole process group dies, not only the shell.
func TestShellTimeLimitKillsTheProcessGroup(t *testing.T) {
	ws := t.TempDir()
	got, _, err := execShell(context.Background(), ws,
		shellArgs(t, "sleep 300 & echo $! > child.pid; wait"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(got, limitLineFor("1")) {
		t.Fatalf("tool output = %q; want the command ended by the limit", got)
	}
	raw, err := os.ReadFile(filepath.Join(ws, "child.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		// Gone, or a zombie nobody has reaped yet: either way it was killed.
		if os.IsNotExist(err) || strings.Contains(string(stat), ") Z ") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("background child %d still runs after the time limit: %s", pid, stat)
		}
	}
}

// The limit is in the tool description of every model request.
func TestShellToolDescriptionGivesTheTimeLimit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit time.Duration
		want  string
	}{
		{"default", 0, "300 seconds"},
		{"set", 45 * time.Second, "45 seconds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := testhelper.New(testhelper.ModelResponse{
				ToolCall: &testhelper.ToolCall{ID: "c1", Name: toolNameShell, Arguments: shellArgs(t, "true")},
			})
			defer fake.Close()
			run(runConfig{
				Prompt: doSomethingPrompt, Workspace: t.TempDir(), BaseURL: fake.URL,
				Model: fakeModelName, ShellTimeout: tc.limit,
			})
			if len(fake.Requests) != 2 {
				t.Fatalf("model requests = %d, want 2", len(fake.Requests))
			}
			for i, req := range fake.Requests {
				if len(req.Tools) != 1 {
					t.Fatalf("request %d advertises %d tools, want 1", i, len(req.Tools))
				}
				var tool toolDef
				if err := json.Unmarshal(req.Tools[0], &tool); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(tool.Function.Description, tc.want) {
					t.Errorf("request %d: description = %q; want it to give the limit, %q",
						i, tool.Function.Description, tc.want)
				}
			}
		})
	}
}
