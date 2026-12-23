package handoff

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"
)

// Built by concatenation so that secret scanners do not flag this file.
var plantedToken = "gh" + "p_" + strings.Repeat("a1B2", 9)

const (
	zeroWidthSpace = "\xe2\x80\x8b" // U+200B
	rightToLeft    = "\xe2\x80\xae" // U+202E
)

func workspaceWith(t *testing.T, content string) string {
	t.Helper()
	ws := t.TempDir()
	if err := os.Mkdir(filepath.Join(ws, ".coxswain"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, FilePath), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return ws
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// roundTrip is the whole path: file, reader, termination message, operator.
func roundTrip(t *testing.T, ws string) (Report, string) {
	t.Helper()
	line := ReadWorkspace(ws).Line()
	if len(line) > MaxReportBytes {
		t.Fatalf("report of %d bytes", len(line))
	}
	r, err := ParseReport(line)
	if err != nil {
		t.Fatalf("ParseReport: %v (%s)", err, line)
	}
	return r, line
}

func TestPlantedSecretIsWithheld(t *testing.T) {
	ws := workspaceWith(t, mustJSON(t, Claims{
		NotDone: []string{"rotate " + plantedToken, "the docs"},
		// Neither a zero-width character nor a place past the cut hides it.
		Issues:   []string{plantedToken[:10] + zeroWidthSpace + plantedToken[10:], strings.Repeat("a ", 145) + plantedToken},
		Commands: []Command{{Command: "curl -H 'Authorization: Bearer x'"}, {Command: "go test ./...", ExitCode: 1}},
	}))
	r, line := roundTrip(t, ws)
	if strings.Contains(line, plantedToken[:8]) || strings.Contains(line, "Bearer") {
		t.Fatalf("a secret is in the report: %s", line)
	}
	c := r.Claims
	if c.Withheld != 4 || len(c.NotDone) != 1 || c.NotDone[0] != "the docs" || len(c.Issues) != 0 ||
		len(c.Commands) != 1 || c.Commands[0] != (Command{"go test ./...", 1}) {
		t.Errorf("claims = %+v", c)
	}
}

func TestOversizedContentIsCapped(t *testing.T) {
	in := Claims{}
	for range 20 {
		in.NotDone = append(in.NotDone, strings.Repeat("é ", 200))
		in.Issues = append(in.Issues, strings.Repeat("ü ", 200))
		in.Commands = append(in.Commands, Command{Command: strings.Repeat("ö ", 150)})
	}
	r, _ := roundTrip(t, workspaceWith(t, mustJSON(t, in)))
	c := r.Claims
	if !c.Truncated || c.CommandsRun != 20 || len(c.NotDone) == 0 || len(c.NotDone) > MaxItems {
		t.Errorf("claims = %+v", c)
	}
	for _, s := range c.NotDone {
		if utf8.RuneCountInString(s) > MaxItemChars {
			t.Errorf("item of %d characters", utf8.RuneCountInString(s))
		}
	}
}

func TestReportDropsOldestCommandsFirst(t *testing.T) {
	in := Claims{NotDone: []string{"the docs"}}
	for i := range 10 {
		in.Commands = append(in.Commands, Command{Command: strings.Repeat("é ", 99), ExitCode: int32(i)})
	}
	for range 3 {
		in.Issues = append(in.Issues, strings.Repeat("ü ", 149))
	}
	r, _ := roundTrip(t, workspaceWith(t, mustJSON(t, in)))
	c := r.Claims
	if len(c.Commands) == 0 || len(c.Commands) == 10 || c.Commands[len(c.Commands)-1].ExitCode != 9 ||
		len(c.NotDone) != 1 || len(c.Issues) != 3 || !c.Truncated {
		t.Errorf("kept %d commands, %d issues, truncated %v", len(c.Commands), len(c.Issues), c.Truncated)
	}
}

func TestRefusedFiles(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{"notDone":["from outside"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// with replaces the handoff file by what create makes at its path.
	with := func(create func(path string) error) func(t *testing.T) string {
		return func(t *testing.T) string {
			ws := workspaceWith(t, "x")
			path := filepath.Join(ws, FilePath)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := create(path); err != nil {
				t.Fatal(err)
			}
			return ws
		}
	}
	content := func(s string) func(t *testing.T) string {
		return func(t *testing.T) string { return workspaceWith(t, s) }
	}
	for name, tc := range map[string]struct {
		ws     func(t *testing.T) string
		status string
	}{
		"no file":         {with(func(string) error { return nil }), StatusMissing},
		"no .coxswain":    {func(t *testing.T) string { return t.TempDir() }, StatusMissing},
		"no workspace":    {func(t *testing.T) string { return filepath.Join(t.TempDir(), "gone") }, StatusUnreadable},
		// Valid JSON also after a cut at the limit, so only the size refuses it.
		"too large":       {content("{}" + strings.Repeat(" ", MaxFileBytes)), StatusUnreadable},
		"not JSON":        {content("secret words"), StatusUnreadable},
		"wrong shape":     {content(`{"notDone":"secret words"}`), StatusUnreadable},
		"huge exitCode":   {content(`{"commands":[{"exitCode":1e30}]}`), StatusUnreadable},
		"symlink outside": {with(func(p string) error { return os.Symlink(outside, p) }), StatusUnreadable},
		"FIFO":            {with(func(p string) error { return syscall.Mkfifo(p, 0o644) }), StatusUnreadable},
		"directory":       {with(func(p string) error { return os.Mkdir(p, 0o755) }), StatusUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			r, line := roundTrip(t, tc.ws(t))
			if r.Status != tc.status || r.Claims != nil || (tc.status == StatusUnreadable) != (r.Reason != "") {
				t.Errorf("report = %+v, want status %s", r, tc.status)
			}
			if strings.Contains(line, "secret words") || strings.Contains(line, "from outside") {
				t.Errorf("the report quotes the file: %s", line)
			}
		})
	}
}

// The claims are printed in a terminal.
func TestClaimsArePrintableSingleLines(t *testing.T) {
	r, _ := roundTrip(t, workspaceWith(t, mustJSON(t, Claims{
		NotDone:     []string{"a\x1b[2Jb\nc" + rightToLeft + "d", " \t "},
		CommandsRun: -5,
	})))
	if len(r.Claims.NotDone) != 1 || r.Claims.NotDone[0] != "a [2Jb cd" || r.Claims.CommandsRun != 0 {
		t.Errorf("claims = %+q, run %d", r.Claims.NotDone, r.Claims.CommandsRun)
	}
}

// testdata/runner-handoff.json is the file the real runner wrote (the run in
// runner/handoff_test.go, TestImplementingWritesHandoff), byte for byte.
func TestReadsTheRunnersFile(t *testing.T) {
	data, err := os.ReadFile("testdata/runner-handoff.json")
	if err != nil {
		t.Fatal(err)
	}
	r, _ := roundTrip(t, workspaceWith(t, string(data)))
	want := Claims{
		NotDone:     []string{"the docs are still old"},
		Issues:      []string{"b_test.go is flaky"},
		Commands:    []Command{{"true", 0}, {"exit 3", 3}, {"sleep 5", -1}},
		CommandsRun: 3,
	}
	if r.Claims == nil || !reflect.DeepEqual(*r.Claims, want) {
		t.Errorf("claims = %+v, want %+v", r.Claims, want)
	}
}

func TestParseReportRejects(t *testing.T) {
	long := strings.Repeat("x", MaxItemChars+1)
	for name, line := range map[string]string{
		"empty":            "",
		"text":             "panic: boom",
		"cut short":        `{"status":"ok","claims":{"notDone":["a"`,
		"unknown status":   `{"status":"fine"}`,
		"unknown field":    `{"status":"missing","verdict":true}`,
		"ok, no claims":    `{"status":"ok"}`,
		"missing + claims": `{"status":"missing","claims":{}}`,
		"trailing data":    `{"status":"missing"}{"status":"ok"}`,
		"long item":        `{"status":"ok","claims":{"issues":["` + long + `"]}}`,
		"long command":     `{"status":"ok","claims":{"commands":[{"command":"` + long + `","exitCode":0}]}}`,
		"many items":       `{"status":"ok","claims":{"notDone":["1","2","3","4","5","6"]}}`,
		"negative count":   `{"status":"ok","claims":{"withheld":-1}}`,
	} {
		if r, err := ParseReport(line); err == nil {
			t.Errorf("%s: accepted as %+v", name, r)
		}
	}
}
