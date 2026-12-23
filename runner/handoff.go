package runner

// The handoff file (slice M2 of docs/PLAN-VOYAGES.md): what this Implementing
// run leaves behind for the next reader. The runner writes
// <workspace>/.coxswain/handoff.json; an operator-owned Job screens it and the
// operator shows it as the agent's claim. It never affects a gate, so every
// failure here is logged and ignored.

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

const (
	handoffFileName = "handoff.json"

	// The limits match pkg/handoff in the operator module, which applies them
	// again (this module cannot import it).
	maxHandoffItems        = 5
	maxHandoffItemChars    = 300
	maxHandoffCommands     = 10
	maxHandoffCommandChars = 200

	notDonePrefix = "NOT DONE:"
	issuePrefix   = "ISSUE:"
)

// commandRun is one shell command the built-in engine ran for the agent.
type commandRun struct {
	Command string `json:"command"`
	// ExitCode is -1 when the command did not exit by itself (a timeout or a
	// signal).
	ExitCode int `json:"exitCode"`
}

type handoffFile struct {
	NotDone     []string     `json:"notDone,omitempty"`
	Issues      []string     `json:"issues,omitempty"`
	Commands    []commandRun `json:"commands,omitempty"`
	CommandsRun int          `json:"commandsRun,omitempty"`
	Truncated   bool         `json:"truncated,omitempty"`
}

// writeHandoffFile records one Implementing run's handoff, replacing any an
// earlier iteration left. It writes the file even when there is nothing to
// claim: "the agent claimed nothing" and "there is no handoff" are different
// answers. A blocked run has no answer, but its commands are still recorded.
func writeHandoffFile(workspace, answer string, commands []commandRun) {
	path := filepath.Join(workspace, resultDirName, handoffFileName)
	h := handoffFile{CommandsRun: len(commands)}
	h.NotDone = h.capItems(parseMarked(answer, notDonePrefix))
	h.Issues = h.capItems(parseMarked(answer, issuePrefix))
	// The last commands say how the run ended.
	if len(commands) > maxHandoffCommands {
		commands = commands[len(commands)-maxHandoffCommands:]
	}
	for _, c := range commands {
		cmd, cut := cutAtSpace(strings.Join(strings.Fields(c.Command), " "), maxHandoffCommandChars)
		h.Truncated = h.Truncated || cut
		h.Commands = append(h.Commands, commandRun{Command: cmd, ExitCode: c.ExitCode})
	}
	data, err := json.Marshal(h)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o755)
	}
	if err == nil {
		err = os.WriteFile(path, data, 0o644)
	}
	if err != nil {
		log.Printf("runner: could not write handoff.json: %v", err)
		removeStaleHandoff(workspace)
	}
}

// removeStaleHandoff deletes a handoff an earlier iteration left, so it is not
// reported as this run's.
func removeStaleHandoff(workspace string) {
	path := filepath.Join(workspace, resultDirName, handoffFileName)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		log.Printf("runner: could not remove the stale handoff.json: %v", err)
	}
}

// handoffFileAvailable reports whether a non-empty handoff file is on the
// workspace (the claim's handoffAvailable).
func handoffFileAvailable(workspace string) bool {
	fi, err := os.Stat(filepath.Join(workspace, resultDirName, handoffFileName))
	return err == nil && fi.Mode().IsRegular() && fi.Size() > 0
}

func (h *handoffFile) capItems(items []string) []string {
	if len(items) > maxHandoffItems {
		items = items[:maxHandoffItems]
		h.Truncated = true
	}
	for i := range items {
		var cut bool
		items[i], cut = cutAtSpace(items[i], maxHandoffItemChars)
		h.Truncated = h.Truncated || cut
	}
	return items
}

// cutAtSpace bounds s to limit characters, cutting only at white space and
// marking the cut with "…". The operator's secret screen runs after this cut:
// a secret cut in the middle could be too short for its pattern, so a word is
// kept whole or not at all.
func cutAtSpace(s string, limit int) (string, bool) {
	r := []rune(s)
	if len(r) <= limit {
		return s, false
	}
	end := limit - 2 // room for " …"
	for end > 0 && !unicode.IsSpace(r[end]) {
		end--
	}
	return strings.TrimSpace(strings.TrimSpace(string(r[:end])) + " …"), true
}

// handoffPromptSection asks the agent for the handoff lines.
func handoffPromptSection() string {
	return "\n\nHANDOFF: if any part of the goal is not done, end your reply with a line " +
		"`NOT DONE: <one line>` for each part. If you found a problem outside the goal, add a line " +
		"`ISSUE: <one line>` for each one. At most 5 of each, and no credentials. " +
		"If there are none, write no such lines."
}
