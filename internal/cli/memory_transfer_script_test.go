package cli

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runMemoryScriptsTest runs the REAL generated list and write scripts (only
// /memory is substituted with a temp dir) and checks the round trip,
// including no-clobber of an existing file.
func runMemoryScriptsTest(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	sub := func(s string) string { return strings.ReplaceAll(s, "/memory", dir) }

	n1, b1 := lessonFile("fix internal/a.go build")
	n2, b2 := lessonFile("error: foo failed in pkg/b")
	if err := os.WriteFile(filepath.Join(dir, n1), []byte("PRE-EXISTING\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"-c", sub(memoryWriteScript), "sh",
		n1, base64.StdEncoding.EncodeToString(b1),
		n2, base64.StdEncoding.EncodeToString(b2)}
	if out, err := exec.Command("/bin/sh", args...).CombinedOutput(); err != nil {
		t.Fatalf("write script: %v\n%s", err, out)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, n1)); string(got) != "PRE-EXISTING\n" {
		t.Fatalf("write script clobbered an existing file: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, n2)); string(got) != string(b2) {
		t.Fatalf("new file content = %q", got)
	}
	if ents, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(ents) != 0 {
		t.Fatalf("temp files left: %v", ents)
	}
	// An unrelated file is not listed.
	_ = os.WriteFile(filepath.Join(dir, "notes.md"), []byte("x"), 0o644)
	out, err := exec.Command("/bin/sh", "-c", sub(memoryListScript)).Output()
	if err != nil {
		t.Fatalf("list script: %v", err)
	}
	got, perr := parseMemoryList(string(out))
	if perr != nil || len(got) != 2 || string(got[n2]) != string(b2) || string(got[n1]) != "PRE-EXISTING\n" {
		t.Fatalf("list round trip: %v %v", got, perr)
	}
}

// T-198: no CLI script takes a temporary file of a writer for a lesson, and the
// import leaves none, also when it is stopped by an error.
func TestT198MemoryScriptsIgnoreTemporaryFiles(t *testing.T) {
	dir := t.TempDir()
	run := func(script string, args ...string) (string, error) {
		argv := append([]string{"-c", strings.ReplaceAll(script, "/memory", dir), "sh"}, args...)
		out, err := exec.Command("/bin/sh", argv...).CombinedOutput()
		return string(out), err
	}
	name, body := lessonFile("fix internal/a.go build")
	for _, n := range []string{".tmp-" + name + "-1", name + ".tmp"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("half a les"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// T-197 AC2: with only temporary files the scripts report a verified zero
	// ("memory-files: 0"), never a silent empty that a failed read could mimic.
	if out, err := run(memoryReadScript); err != nil || out != "memory-files: 0\n" {
		t.Errorf("read with only temporary files: %q, %v; want the verified zero report", out, err)
	}
	if out, err := run(memoryListScript); err != nil || out != "memory-files: 0\n" {
		t.Errorf("list with only temporary files: %q, %v; want the verified zero report", out, err)
	}
	if out, err := run(memoryWriteScript, name, base64.StdEncoding.EncodeToString(body)); err != nil {
		t.Fatalf("write: %v\n%s", err, out)
	}
	out, err := run(memoryReadScript)
	if err != nil || strings.Contains(out, "half a les") || !strings.Contains(out, string(body)) {
		t.Errorf("read = %q, %v; want only the lesson", out, err)
	}

	before, _ := os.ReadDir(dir)
	other, _ := lessonFile("error: foo failed in pkg/b")
	if out, err := run(memoryWriteScript, other, "%%% not base64 %%%"); err == nil {
		t.Fatalf("control: the write must fail\n%s", out)
	}
	after, _ := os.ReadDir(dir)
	if len(after) != len(before) {
		t.Errorf("a failed import left a file: %v", after)
	}
}
