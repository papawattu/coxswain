package initcmds

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests run the REAL operator logic (the AGENTS.md execution-test norm
// for the D154 shell-free inits: run the real code with only the path
// constants substituted to tmp dirs — no paraphrased logic). The cmd tests
// (cmd/coxswain-init) additionally exec the real built binary end to end.

func plant(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("plant %s: %v", path, err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func TestApplyPhaseInitWritesCoreChannel(t *testing.T) {
	dest := t.TempDir()
	if err := ApplyPhaseInit(PhaseInitValues{
		Dest: dest, Phase: "Planning", Iteration: 3, PlanAttempt: 2,
	}); err != nil {
		t.Fatalf("ApplyPhaseInit: %v", err)
	}
	// Verbatim, no trailing newline (the script's printf '%s'; the runner
	// reads the file verbatim).
	if got := readFile(t, filepath.Join(dest, ".coxswain", "desired-phase")); got != "Planning" {
		t.Errorf("desired-phase = %q, want %q", got, "Planning")
	}
	if got := readFile(t, filepath.Join(dest, ".coxswain", "iteration")); got != "3" {
		t.Errorf("iteration = %q, want %q", got, "3")
	}
	if got := readFile(t, filepath.Join(dest, ".coxswain", "plan-attempt")); got != "2" {
		t.Errorf("plan-attempt = %q, want %q", got, "2")
	}
	// No trailing newline (printf '%s' semantics).
	b, _ := os.ReadFile(filepath.Join(dest, ".coxswain", "desired-phase"))
	if len(b) != len("Planning") {
		t.Errorf("desired-phase byte length = %d, want %d (no trailing newline)", len(b), len("Planning"))
	}
}

func TestApplyPhaseInitEmptyPhaseWritesNoPhaseFiles(t *testing.T) {
	dest := t.TempDir()
	// A planted file from a prior phase must survive (the empty branch of the
	// script only touches gotmp).
	if err := os.MkdirAll(filepath.Join(dest, ".coxswain"), 0o755); err != nil {
		t.Fatal(err)
	}
	plant(t, filepath.Join(dest, ".coxswain", "desired-phase"), "Implementing")
	if err := ApplyPhaseInit(PhaseInitValues{Dest: dest, Phase: ""}); err != nil {
		t.Fatalf("ApplyPhaseInit: %v", err)
	}
	if got := readFile(t, filepath.Join(dest, ".coxswain", "desired-phase")); got != "Implementing" {
		t.Errorf("planted desired-phase = %q, want untouched %q", got, "Implementing")
	}
	// But the gotmp dir was still created (F13).
	if _, err := os.Stat(filepath.Join(dest, ".coxswain", "gotmp")); err != nil {
		t.Errorf("gotmp dir not created on the empty-phase branch: %v", err)
	}
}

func TestApplyPhaseInitEmptiesGOTMPDir(t *testing.T) {
	// F13: a leftover go-build* dir (a killed / timed-out / `go test -work`
	// run) must be REMOVED at every phase start — the bounded workspace PVC
	// would otherwise grow to ENOSPC the agent in the repo itself.
	for _, phase := range []string{"", "Implementing"} {
		t.Run(phase, func(t *testing.T) {
			dest := t.TempDir()
			gotmp := filepath.Join(dest, ".coxswain", "gotmp")
			// Plant a leftover go-build dir with a file inside.
			if err := os.MkdirAll(filepath.Join(gotmp, "go-build12345"), 0o755); err != nil {
				t.Fatal(err)
			}
			plant(t, filepath.Join(gotmp, "go-build12345", "junk"), "junk")
			if err := ApplyPhaseInit(PhaseInitValues{Dest: dest, Phase: phase}); err != nil {
				t.Fatalf("ApplyPhaseInit: %v", err)
			}
			entries, err := os.ReadDir(gotmp)
			if err != nil {
				t.Fatalf("gotmp missing after phase-init: %v", err)
			}
			if len(entries) != 0 {
				t.Errorf("gotmp not emptied: %d entries remain", len(entries))
			}
		})
	}
}

func TestApplyPhaseInitPlanApprovalFiles(t *testing.T) {
	co := func(t *testing.T) string {
		t.Helper()
		dest := t.TempDir()
		return filepath.Join(dest, ".coxswain")
	}
	// Written when non-empty...
	{
		dir := co(t)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := ApplyPhaseInit(PhaseInitValues{
			Dest: filepath.Dir(dir), Phase: "Planning",
			PlanHash:     "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
			PlanFeedback: "the plan misses the edge case",
		}); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, filepath.Join(dir, "plan-hash")); got != "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08" {
			t.Errorf("plan-hash = %q", got)
		}
		if got := readFile(t, filepath.Join(dir, "plan-feedback")); got != "the plan misses the edge case" {
			t.Errorf("plan-feedback = %q", got)
		}
	}
	// ...and REMOVED when empty (a stale file from a prior run must not leak
	// into the next plan — rm -f semantics).
	{
		dir := co(t)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		plant(t, filepath.Join(dir, "plan-hash"), "stale-hash")
		plant(t, filepath.Join(dir, "plan-feedback"), "stale-feedback")
		if err := ApplyPhaseInit(PhaseInitValues{Dest: filepath.Dir(dir), Phase: "Planning"}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, "plan-hash")); !os.IsNotExist(err) {
			t.Errorf("stale plan-hash not removed (err=%v)", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "plan-feedback")); !os.IsNotExist(err) {
			t.Errorf("stale plan-feedback not removed (err=%v)", err)
		}
	}
}

func TestApplyPhaseInitValuesWithShellMetacharactersVerbatim(t *testing.T) {
	// F37 (now by construction): a rejection reason with quotes, spaces,
	// newlines and shell metacharacters is written VERBATIM — there is no
	// shell to inject into.
	dest := t.TempDir()
	const nasty = `a "quoted" 'reason' with $(rm -rf /) and ` + "`id`" + " a newline\nand a dash-leading tail"
	if err := ApplyPhaseInit(PhaseInitValues{
		Dest: dest, Phase: "Planning", PlanFeedback: nasty,
	}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dest, ".coxswain", "plan-feedback")); got != nasty {
		t.Errorf("plan-feedback not verbatim:\n got %q\nwant %q", got, nasty)
	}
}

func TestApplyPhaseInitRejectsEmptyDest(t *testing.T) {
	if err := ApplyPhaseInit(PhaseInitValues{Phase: "Planning"}); err == nil {
		t.Fatal("empty dest must error")
	}
}

func TestApplyMemoryCopyInEmptySrcLeavesNoDestDir(t *testing.T) {
	// A fresh repo: no lessons yet. Leave NO dest dir at all (the runner's
	// prompt is unchanged when the dir is absent).
	src := t.TempDir()
	dest := filepath.Join(t.TempDir(), ".coxswain", "memory")
	if _, err := ApplyMemoryCopyIn(src, dest); err != nil {
		t.Fatalf("ApplyMemoryCopyIn: %v", err)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Errorf("empty src must leave NO dest dir (stat err=%v)", err)
	}
}

// T-197 AC4: an unreadable memory directory is an error, never "no lessons".
// The false "empty" must not come from here: a read the process cannot
// verify fails loud (the same rule as the CLI's memory pods). Skipped as
// root — root bypasses DAC permissions, so the directory stays readable.
func TestApplyMemoryCopyInUnreadableSrcIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses DAC permissions; cannot make a directory unreadable")
	}
	src := t.TempDir()
	t.Cleanup(func() { _ = os.Chmod(src, 0o755) })
	plant(t, filepath.Join(src, strings.Repeat("ab", 32)+".txt"), "a lesson")
	if err := os.Chmod(src, 0o000); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "memory")
	_, err := ApplyMemoryCopyIn(src, dest)
	if err == nil {
		t.Fatal("an unreadable memory dir must be an error, not 'no lessons'")
	}
	if !strings.Contains(err.Error(), "read") {
		t.Errorf("the error must name the failed read: %v", err)
	}
}

// T-198: a temporary file of a writer is not a lesson. It does not reach the
// agent, and alone it does not make a memory.
func TestApplyMemoryCopyInSkipsTemporaryFiles(t *testing.T) {
	name := strings.Repeat("ab", 32) + ".txt"
	temps := []string{".tmp-" + name + "-1", name + ".tmp"}
	src, root := t.TempDir(), t.TempDir()
	dest := filepath.Join(root, "memory")
	for _, n := range temps {
		plant(t, filepath.Join(src, n), "half a les")
	}
	if _, err := ApplyMemoryCopyIn(src, dest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Errorf("only temporary files: want no dest dir (stat err=%v)", err)
	}
	plant(t, filepath.Join(src, name), "a lesson")
	if _, err := ApplyMemoryCopyIn(src, dest); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dest)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != name {
		t.Errorf("copied %v, want only %s", entries, name)
	}
}

func TestApplyMemoryCopyInAdditiveAndPreservesTree(t *testing.T) {
	src := t.TempDir()
	// Plant the memory PVC contents: a lesson dir + a loose file + a symlink.
	lesson := "lesson-1.md"
	plant(t, filepath.Join(src, lesson), "lesson body")
	plant(t, filepath.Join(src, "notes"), "loose notes")
	if err := os.MkdirAll(filepath.Join(src, "old"), 0o755); err != nil {
		t.Fatal(err)
	}
	plant(t, filepath.Join(src, "old", "a.md"), "old lesson")
	if err := os.Symlink(lesson, filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	// Deterministic mtimes to assert preservation (cp -a semantics).
	fixed := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	_ = os.Chtimes(filepath.Join(src, lesson), fixed, fixed)

	dest := filepath.Join(t.TempDir(), ".coxswain", "memory")
	// A file in dest that is NOT in the PVC: the copy-in is ADDITIVE — it is
	// left alone (memory files are written only by P5b's writer Job).
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	plant(t, filepath.Join(dest, "workspace-extra.md"), "not from the PVC")

	if _, err := ApplyMemoryCopyIn(src, dest); err != nil {
		t.Fatalf("ApplyMemoryCopyIn: %v", err)
	}
	// Copied.
	if got := readFile(t, filepath.Join(dest, lesson)); got != "lesson body" {
		t.Errorf("lesson = %q", got)
	}
	if got := readFile(t, filepath.Join(dest, "old", "a.md")); got != "old lesson" {
		t.Errorf("tree not copied: %q", got)
	}
	// Symlink copied as a symlink (not followed).
	fi, err := os.Lstat(filepath.Join(dest, "link"))
	if err != nil {
		t.Fatalf("symlink missing: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Error("symlink was followed, not copied as a symlink")
	}
	// Additive: the extra file survives.
	if got := readFile(t, filepath.Join(dest, "workspace-extra.md")); got != "not from the PVC" {
		t.Errorf("additive copy deleted a dest file: %q", got)
	}
	// mtime preserved (cp -a): no churn under the agent's watchers.
	got, err := os.Stat(filepath.Join(dest, lesson))
	if err != nil {
		t.Fatal(err)
	}
	if !got.ModTime().Equal(fixed) {
		t.Errorf("mtime not preserved: %v (want %v)", got.ModTime(), fixed)
	}
}

func TestApplyMemoryCopyInIdempotent(t *testing.T) {
	src := t.TempDir()
	plant(t, filepath.Join(src, "l.md"), "x")
	dest := filepath.Join(t.TempDir(), "memory")
	if _, err := ApplyMemoryCopyIn(src, dest); err != nil {
		t.Fatal(err)
	}
	first := readFile(t, filepath.Join(dest, "l.md"))
	if _, err := ApplyMemoryCopyIn(src, dest); err != nil {
		t.Fatal(err)
	}
	if second := readFile(t, filepath.Join(dest, "l.md")); second != first {
		t.Errorf("second copy-in changed the content: %q", second)
	}
}

func TestApplyMemoryCopyInMissingSrcErrors(t *testing.T) {
	if _, err := ApplyMemoryCopyIn(filepath.Join(t.TempDir(), "nope"), t.TempDir()); err == nil {
		t.Fatal("missing src must error")
	}
}

// TestApplyMemoryCopyInReplacesConflictingDest covers the cp -a
// replace-on-conflict behaviour (M4/M7): a pre-existing dest that is read-only
// (M4) or a symlink to a file (M7) must be replaced, not wedge the copy or be
// written through.
func TestApplyMemoryCopyInReplacesConflictingDest(t *testing.T) {
	src := t.TempDir()
	plant(t, filepath.Join(src, "l.md"), "new content")
	plant(t, filepath.Join(src, "sym.md"), "sym content")

	dest := filepath.Join(t.TempDir(), ".coxswain", "memory")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	// M4: a pre-existing read-only dest file.
	if err := os.WriteFile(filepath.Join(dest, "l.md"), []byte("old content"), 0o444); err != nil {
		t.Fatal(err)
	}
	// M7: a dest entry that is a symlink to a file (in the same dir).
	if err := os.WriteFile(filepath.Join(dest, "target.md"), []byte("through-target"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dest, "target.md"), filepath.Join(dest, "sym.md")); err != nil {
		t.Fatal(err)
	}

	if _, err := ApplyMemoryCopyIn(src, dest); err != nil {
		t.Fatalf("ApplyMemoryCopyIn: %v (a read-only or symlinked dest must not wedge the copy)", err)
	}
	// M4: the read-only file was replaced with the source content.
	if got := readFile(t, filepath.Join(dest, "l.md")); got != "new content" {
		t.Errorf("read-only dest not replaced: %q", got)
	}
	// M7: the symlinked dest is now a real file (not a symlink) with the source
	// content, and its target was NOT written through.
	fi, err := os.Lstat(filepath.Join(dest, "sym.md"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Error("symlinked dest was written through, not replaced with a real file")
	}
	if got := readFile(t, filepath.Join(dest, "sym.md")); got != "sym content" {
		t.Errorf("symlinked dest content = %q", got)
	}
	if got := readFile(t, filepath.Join(dest, "target.md")); got != "through-target" {
		t.Errorf("symlink target was written through: %q", got)
	}
}
