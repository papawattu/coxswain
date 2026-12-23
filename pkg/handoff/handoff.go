// Package handoff is the operator's side of the agent's handoff claims (slice
// M2 of docs/PLAN-VOYAGES.md): what the agent says it left undone, the issues
// it says it found, and the commands the runner ran with their exit codes.
//
// The runner writes .coxswain/handoff.json on the workspace volume. That file
// is untrusted: the agent runs as the same user and can write anything there.
// The handoff-read Job (cmd/handoff-reader, operator code) reads it with
// ReadWorkspace, which bounds, cleans and screens it, and reports the result as
// one JSON line in its termination message. The operator reads that line with
// ParseReport and records it on status.handoff.
//
// The claims are shown to a person and never decide anything (ADR-0004,
// ADR-0005).
package handoff

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/papawattu/coxswain/pkg/memorywrite"
)

const (
	// FilePath is the handoff file, relative to the workspace.
	FilePath = ".coxswain/handoff.json"

	// MaxFileBytes bounds the file. The runner's own file is far smaller, so a
	// larger one was not written by the runner; it is refused, not cut, because
	// a cut JSON document does not parse.
	MaxFileBytes = 64 * 1024

	// MaxItems bounds notDone and issues, each.
	MaxItems = 5
	// MaxItemChars bounds one notDone or issues entry.
	MaxItemChars = 300
	// MaxCommands bounds the commands; the last ones are kept.
	MaxCommands = 10
	// MaxCommandChars bounds one command.
	MaxCommandChars = 200

	// MaxReportBytes bounds the report line. The kubelet keeps 4096 bytes of a
	// termination message; a longer one would be cut and not parse.
	MaxReportBytes = 3500
)

// Report statuses.
const (
	// StatusOK: the file was read and Claims is set.
	StatusOK = "ok"
	// StatusMissing: there is no handoff file.
	StatusMissing = "missing"
	// StatusUnreadable: there is a file, and it was refused (Reason says why).
	StatusUnreadable = "unreadable"
)

// maxReasonChars bounds Report.Reason.
const maxReasonChars = 200

// Command is one shell command the runner ran for the agent.
type Command struct {
	Command string `json:"command"`
	// ExitCode is the command's exit code; -1 when it did not exit by itself
	// (a timeout or a signal).
	ExitCode int32 `json:"exitCode"`
}

// Claims is the handoff's content. The same shape is the runner's file and the
// screened report; Withheld is only meaningful in the report.
type Claims struct {
	NotDone  []string  `json:"notDone,omitempty"`
	Issues   []string  `json:"issues,omitempty"`
	Commands []Command `json:"commands,omitempty"`
	// CommandsRun is how many commands ran; Commands holds the last ones.
	CommandsRun int32 `json:"commandsRun,omitempty"`
	// Withheld is how many entries the secret screen dropped.
	Withheld int32 `json:"withheld,omitempty"`
	// Truncated is true when an entry was cut or dropped to fit the limits.
	Truncated bool `json:"truncated,omitempty"`
}

// Report is the handoff-read Job's result.
type Report struct {
	Status string  `json:"status"`
	Reason string  `json:"reason,omitempty"`
	Claims *Claims `json:"claims,omitempty"`
}

// unreadable refuses the file. The reason never quotes the file's content.
func unreadable(reason string) Report { return Report{Status: StatusUnreadable, Reason: reason} }

// ReadWorkspace reads and screens the workspace's handoff file. The path is
// resolved inside the workspace (os.Root), so a symlink the agent planted
// cannot name a file outside it, and only a regular file is read.
func ReadWorkspace(workspace string) Report {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return unreadable("the workspace could not be opened")
	}
	defer func() { _ = root.Close() }()
	// O_NONBLOCK: opening a planted FIFO must not hang the Job.
	f, err := root.OpenFile(FilePath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return Report{Status: StatusMissing}
	}
	if err != nil {
		return unreadable("handoff.json could not be opened")
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return unreadable("handoff.json is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil {
		return unreadable("handoff.json could not be read")
	}
	if len(data) > MaxFileBytes {
		return unreadable(fmt.Sprintf("handoff.json is larger than %d bytes", MaxFileBytes))
	}
	var raw Claims
	if err := json.Unmarshal(data, &raw); err != nil {
		return unreadable("handoff.json is not valid handoff JSON")
	}
	c := screen(raw)
	return Report{Status: StatusOK, Claims: &c}
}

// screen cleans, screens and bounds the claims.
func screen(raw Claims) Claims {
	out := Claims{Truncated: raw.Truncated, CommandsRun: max(raw.CommandsRun, int32(min(len(raw.Commands), MaxFileBytes)))}
	// item returns the entry to keep. Order matters: clean first, so an
	// invisible character cannot split a secret past the patterns, and screen
	// before cutting, so a cut cannot shorten a secret below them.
	item := func(s string, limit int) (string, bool) {
		s = clean(s)
		if s == "" {
			return "", false
		}
		if _, secret := memorywrite.MatchSecret(s); secret {
			out.Withheld++
			return "", false
		}
		s, cut := cutChars(s, limit)
		out.Truncated = out.Truncated || cut
		return s, true
	}
	list := func(in []string) []string {
		var kept []string
		for _, s := range in {
			s, ok := item(s, MaxItemChars)
			if !ok {
				continue
			}
			if len(kept) == MaxItems {
				out.Truncated = true
				break
			}
			kept = append(kept, s)
		}
		return kept
	}
	out.NotDone = list(raw.NotDone)
	out.Issues = list(raw.Issues)
	// The last commands say how the run ended.
	cmds := raw.Commands
	if len(cmds) > MaxCommands {
		cmds = cmds[len(cmds)-MaxCommands:]
	}
	for _, c := range cmds {
		if s, ok := item(c.Command, MaxCommandChars); ok {
			out.Commands = append(out.Commands, Command{Command: s, ExitCode: c.ExitCode})
		}
	}
	return out
}

// clean makes one printable line of s: format characters (zero-width,
// bidirectional) are removed, and control characters and runs of white space
// become one space. The text ends up in a terminal (cox describe).
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r) || unicode.IsControl(r):
			return ' '
		case !unicode.IsPrint(r):
			return -1
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

// cutChars bounds s to limit characters, marking a cut with "…".
func cutChars(s string, limit int) (string, bool) {
	if utf8.RuneCountInString(s) <= limit {
		return s, false
	}
	return strings.TrimSpace(string([]rune(s)[:limit-1])) + "…", true
}

// Line renders the report as one JSON line of at most MaxReportBytes, dropping
// the oldest commands first, then issues, then notDone from the end.
func (r Report) Line() string {
	if r.Claims != nil {
		c := *r.Claims
		r.Claims = &c
	}
	for {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false) // "&&" is common in commands
		if err := enc.Encode(r); err != nil {
			return `{"status":"unreadable","reason":"the report could not be rendered"}` + "\n"
		}
		c := r.Claims
		if b.Len() <= MaxReportBytes || c == nil {
			return b.String()
		}
		switch {
		case len(c.Commands) > 0:
			c.Commands = c.Commands[1:]
		case len(c.Issues) > 0:
			c.Issues = c.Issues[:len(c.Issues)-1]
		case len(c.NotDone) > 0:
			c.NotDone = c.NotDone[:len(c.NotDone)-1]
		default:
			return b.String()
		}
		c.Truncated = true
	}
}

// ParseReport strictly parses the Job's report line. Anything outside the
// shape or the limits is an error: the CRD has the same limits, and a status
// write that breaks them would be rejected as a whole. The error never quotes
// the line.
func ParseReport(line string) (Report, error) {
	var r Report
	dec := json.NewDecoder(strings.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return Report{}, errors.New("the report is not valid JSON")
	}
	if dec.More() {
		return Report{}, errors.New("the report has trailing data")
	}
	if utf8.RuneCountInString(r.Reason) > maxReasonChars {
		return Report{}, errors.New("the report's reason is too long")
	}
	switch r.Status {
	case StatusMissing, StatusUnreadable:
		if r.Claims != nil {
			return Report{}, errors.New("the report carries claims without status ok")
		}
		return r, nil
	case StatusOK:
	default:
		return Report{}, errors.New("the report has an unknown status")
	}
	c := r.Claims
	if c == nil {
		return Report{}, errors.New("the report has no claims")
	}
	if len(c.NotDone) > MaxItems || len(c.Issues) > MaxItems || len(c.Commands) > MaxCommands ||
		c.CommandsRun < 0 || c.Withheld < 0 {
		return Report{}, errors.New("the report's claims are outside the limits")
	}
	for _, s := range append(append([]string{}, c.NotDone...), c.Issues...) {
		if utf8.RuneCountInString(s) > MaxItemChars {
			return Report{}, errors.New("the report's claims are outside the limits")
		}
	}
	for _, cmd := range c.Commands {
		if utf8.RuneCountInString(cmd.Command) > MaxCommandChars {
			return Report{}, errors.New("the report's claims are outside the limits")
		}
	}
	return r, nil
}
