package cli

// T-197: "empty" is printed ONLY when the memory pod itself reported that it
// read the directory and found no file. A read error, a missing or different
// count line, or an API-server error must never map to "no memory yet" /
// "is empty" (AC2, AC3, AC5). These specs are the test-first half of the
// fix: run against the pre-fix reader they fail; after the fix they pass.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// t197Reader builds a peekMemoryReader with every kubectl seam stubbed:
// the PVC existence check, the pod create (its stdout is
// "pod/<name> created" — the only place the pod's real name exists), the
// pod-json outcome read, the log read, and the delete (recorded). A label
// lookup (args contain "-l") is counted: the fixed reader must never do one
// (T-197 AC5: a stale pod with the same label must never be read or deleted).
func t197Reader(pvcOut string, pvcErr error, createOut, podJSON, logsOut string,
	deleted *[]string, labelLookups *int) *peekMemoryReader {
	return &peekMemoryReader{
		ns: "ns",
		kubectlGetFn: func(_ context.Context, args ...string) (string, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "pvc"):
				return pvcOut, pvcErr
			case slices.Contains(args, "-l"):
				if labelLookups != nil {
					*labelLookups++
				}
				return "peek-abc", nil
			case strings.Contains(joined, "pod"):
				return podJSON, nil
			}
			return "", fmt.Errorf("unexpected get: %s", joined)
		},
		kubectlLogsFn: func(_ context.Context, _ ...string) (string, error) {
			return logsOut, nil
		},
		kubectlCreate: func(_ context.Context, _ string, _ ...string) (string, error) {
			return createOut, nil
		},
		kubectlDelete: func(_ context.Context, args ...string) error {
			if deleted != nil {
				*deleted = args
			}
			return nil
		},
	}
}

const t197CreateOut = "pod/cox-memory-peek-abc123 created\n"

// AC2: a log WITHOUT the final count line is an error, never "empty". The
// pod must report how many files it read; a log that does not carry that
// report cannot be trusted to mean anything.
func TestT197ReadRequiresCountLine(t *testing.T) {
	p := t197Reader(`{"kind":"PersistentVolumeClaim"}`, nil, t197CreateOut,
		peekPodSucceededJSON, "-- abc123def456abcdef:\nlesson one\n", nil, nil)
	content, found, err := p.Read(context.Background(), "memory-pvc")
	if err == nil {
		t.Fatalf("a log without the file-count line must be an error, got found=%v content=%q", found, content)
	}
	if found {
		t.Errorf("found must not be true on an unverified log")
	}
}

// AC2: "empty" is printed ONLY when the pod reported reading the directory
// and finding no file: a log whose last line is "memory-files: 0" is the one
// verified empty read.
func TestT197ReadEmptyOnlyWhenPodReportsZero(t *testing.T) {
	p := t197Reader(`{"kind":"PersistentVolumeClaim"}`, nil, t197CreateOut,
		peekPodSucceededJSON, "memory-files: 0\n", nil, nil)
	content, found, err := p.Read(context.Background(), "memory-pvc")
	if err != nil {
		t.Fatalf("a verified-empty read must not be an error: %v", err)
	}
	if found {
		t.Errorf("found = true for a pod-reported zero count; want false")
	}
	if content != "" {
		t.Errorf("content = %q, want empty", content)
	}
}

// AC2: the count line is the pod's report, not memory content: it must be
// stripped from what the CLI returns (the user must not see it as a lesson).
func TestT197ReadCountLineNotReturnedAsContent(t *testing.T) {
	p := t197Reader(`{"kind":"PersistentVolumeClaim"}`, nil, t197CreateOut,
		peekPodSucceededJSON, "-- abc123def456abcdef:\nlesson one\n\nmemory-files: 1\n", nil, nil)
	content, found, err := p.Read(context.Background(), "memory-pvc")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !found {
		t.Fatal("found = false for a pod-reported count of 1; want true")
	}
	if strings.Contains(content, "memory-files:") {
		t.Errorf("the count line leaked into the content: %q", content)
	}
	if !strings.Contains(content, "lesson one") {
		t.Errorf("the lesson content was lost: %q", content)
	}
}

// AC3: an API-server error on the PVC (forbidden, unreachable, rejected) is
// NOT "no memory yet". Only NotFound means the memory does not exist.
func TestT197PvcApiErrorIsNotNoMemory(t *testing.T) {
	p := t197Reader("", errors.New(`Error from server (Forbidden): persistentvolumeclaims "memory-pvc" is forbidden: user cannot get`),
		t197CreateOut, peekPodSucceededJSON, "memory-files: 0\n", nil, nil)
	_, _, err := p.Read(context.Background(), "memory-pvc")
	if err == nil {
		t.Fatal("a forbidden PVC read must be an error, not a silent 'no memory'")
	}
	if isNoMemoryErr(err) {
		t.Fatalf("a forbidden PVC read was classified as 'no memory yet' (%v); only NotFound may be", err)
	}
	if !strings.Contains(err.Error(), "Forbidden") && !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("the error must carry the API server's detail, got: %v", err)
	}
}

// AC3 guard: NotFound from the API server IS "no memory yet" (the fresh-repo
// note, not an error). This passes before and after the fix.
func TestT197PvcMissingIsNoMemory(t *testing.T) {
	p := t197Reader("", errors.New(`Error from server (NotFound): persistentvolumeclaims "memory-pvc" not found`),
		t197CreateOut, peekPodSucceededJSON, "memory-files: 0\n", nil, nil)
	_, _, err := p.Read(context.Background(), "memory-pvc")
	if !isNoMemoryErr(err) {
		t.Fatalf("a NotFound PVC must be memoryNotFoundErr, got %v", err)
	}
}

// AC5: the reader deletes the pod IT created — by the name from
// `kubectl create`'s output — never by label. A stale pod carrying the same
// label (another command's peek pod) must not be deleted, and a label lookup
// must not be used to find the pod at all.
func TestT197DeletesOnlyThePodItCreated(t *testing.T) {
	var deleted []string
	labelLookups := 0
	p := t197Reader(`{"kind":"PersistentVolumeClaim"}`, nil, t197CreateOut,
		peekPodSucceededJSON, "memory-files: 0\n", &deleted, &labelLookups)
	if _, _, err := p.Read(context.Background(), "memory-pvc"); err != nil {
		t.Fatalf("Read: %v", err)
	}
	if labelLookups != 0 {
		t.Errorf("the reader did %d label lookups; the pod name must come from the create output", labelLookups)
	}
	if len(deleted) == 0 {
		t.Fatal("the reader never deleted its peek pod")
	}
	joined := strings.Join(deleted, " ")
	if !strings.Contains(joined, "cox-memory-peek-abc123") {
		t.Errorf("delete did not name the created pod: %q", joined)
	}
	if slices.Contains(deleted, "-l") {
		t.Errorf("delete used a label selector (could kill another command's peek pod): %q", joined)
	}
}

// AC2 (export path): parseMemoryList requires the count line and checks the
// count against the lesson lines it parsed. A list without the line, or with
// a count that does not match, is an error — never a silent partial read.
func TestT197ParseMemoryListRequiresCountLine(t *testing.T) {
	name1, b1 := lessonFile("fix internal/a.go build")
	one := fmt.Sprintf("%s %s\n", name1, base64.StdEncoding.EncodeToString(b1))

	if got, err := parseMemoryList(one); err == nil {
		t.Fatalf("a list without the count line must be an error, got %d file(s)", len(got))
	}
	got, err := parseMemoryList(one + "memory-files: 1\n")
	if err != nil {
		t.Fatalf("a list with a matching count: %v", err)
	}
	if len(got) != 1 || string(got[name1]) != string(b1) {
		t.Fatalf("round trip = %v", got)
	}
	if _, err := parseMemoryList(one + "memory-files: 2\n"); err == nil {
		t.Fatal("a count that does not match the lines read must be an error")
	}
	if _, err := parseMemoryList("memory-files: 0\n"); err != nil {
		t.Fatalf("a verified-empty list (count 0, no lines) must parse clean: %v", err)
	}
}

// AC2/AC3 (the real scripts): the read and list scripts print the file count
// as their LAST line, and fail loudly (non-zero exit) when the memory
// directory is not a readable directory — never exit 0 with empty output,
// which the CLI would read as "empty".
func TestT197ScriptsReportCountAndFailOnUnreadable(t *testing.T) {
	dir := t.TempDir()
	sub := func(s string) string { return strings.ReplaceAll(s, "/memory", dir) }
	n1, b1 := lessonFile("fix internal/a.go build")
	n2, b2 := lessonFile("error: foo failed in pkg/b")
	for n, b := range map[string][]byte{n1: b1, n2: b2} {
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, script := range map[string]string{"read": memoryReadScript, "list": memoryListScript} {
		out, err := exec.Command("/bin/sh", "-c", sub(script)).CombinedOutput()
		if err != nil {
			t.Fatalf("%s script: %v\n%s", name, err, out)
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if last := lines[len(lines)-1]; last != "memory-files: 2" {
			t.Errorf("%s script's last line = %q, want %q", name, last, "memory-files: 2")
		}
	}

	// An unreadable memory directory must fail loudly. (chmod 000 on a
	// directory the test process owns: the mode bits apply to the owner too.
	// Skipped as root, where DAC is bypassed.)
	if os.Geteuid() == 0 {
		t.Skip("unreadable-dir case needs a non-root process (root bypasses DAC)")
	}
	bad := t.TempDir()
	if err := os.Chmod(bad, 0o000); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(bad, 0o755) }()
	for name, script := range map[string]string{"read": memoryReadScript, "list": memoryListScript} {
		out, err := exec.Command("/bin/sh", "-c", strings.ReplaceAll(script, "/memory", bad)).CombinedOutput()
		if err == nil {
			t.Errorf("%s script exited 0 on an unreadable memory dir (the CLI would read that as 'empty'):\n%s", name, out)
		}
	}
}
