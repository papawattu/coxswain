// Package initcmds is the OPERATOR-CONTROLLED logic the sandbox pod's shell-free
// init containers run (D154, owner decision 12-03, mechanism (a): the inits
// exec the operator-image binary /usr/local/bin/coxswain-init instead of
// /bin/sh -c scripts, so a shell-free exec allowlist under Block enforcement
// does not wedge the sandbox). The same trust level as the operator (ADR-0002
// pattern, as coxswain-memory-write): the inits are operator code, not
// model-authored code, and they carry no credentials.
//
// Two commands:
//
//   - phase-init: materialises the runner's core channel files into
//     <dest>/.coxswain/ (the desired-phase / iteration / plan-attempt markers)
//     and the B3 plan-approval files (plan-hash / plan-feedback: written when
//     non-empty, REMOVED when empty — a stale file from a prior plan run must
//     not leak into the next plan), the T-119 verify-feedback file (same
//     contract, for an Implementing run), and empties + recreates the F13 GOTMPDIR
//     (<dest>/.coxswain/gotmp) at every phase start. It replaces the
//     phaseInitScript sh script one-for-one.
//   - memory-copy-in: additively copies the memory PVC's files into
//     <dest>/.coxswain/memory (P5a), leaving no directory at all when the PVC
//     is empty (a fresh repo: the runner's prompt is unchanged when the dir
//     is absent). It replaces the memoryCopyInScript sh script one-for-one.
package initcmds

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/papawattu/coxswain/pkg/memkey"
)

// PhaseInitValues is what the operator passes to the phase-init container:
// the Loop's desired phase + the iteration/plan-attempt markers (the runner's
// core channel) and the B3 plan-approval signals (the operator is the sole
// writer, the runner the sole reader). An empty PlanHash / PlanFeedback
// REMOVES the file (the empty case is explicit, as in the script's rm -f).
type PhaseInitValues struct {
	// Dest is the workspace mount (the /workspace volume, a MOUNT POINT —
	// never removed, only its contents managed).
	Dest string
	// Phase is status.desiredPhase. Empty = the operator has not advanced the
	// Loop past Pending: the gotmp dir is still emptied (F13) but no phase
	// files are written (the one-shot runner waits for a desired phase).
	Phase string
	// Iteration is status.iteration (the authoritative iteration count).
	Iteration int
	// PlanAttempt is status.planAttempt (I42b: the runner's stale-claim
	// guard).
	PlanAttempt int
	// PlanHash is the plan's SHA-256 (PlanApproved.message). "" removes the
	// plan-hash file.
	PlanHash string
	// PlanFeedback is the rejection reason (PlanRejected.message). "" removes
	// the plan-feedback file.
	PlanFeedback string
	// VerifyFeedback is the failed check the next Implementing run is told
	// about (T-119). "" removes the verify-feedback file.
	VerifyFeedback string
}

const (
	coxswainDirName    = ".coxswain"
	gotmpDirName       = "gotmp"
	desiredPhaseFile   = "desired-phase"
	iterationFile      = "iteration"
	planAttemptFile    = "plan-attempt"
	planHashFile       = "plan-hash"
	planFeedbackFile   = "plan-feedback"
	verifyFeedbackFile = "verify-feedback"
	approvalFileMode   = 0o644
)

// coxswainDir returns <dest>/.coxswain (the operator-owned result dir,
// ADR-0004).
func coxswainDir(dest string) string {
	return filepath.Join(dest, coxswainDirName)
}

// ApplyPhaseInit runs the phase-init work (the replacement of the phase-init
// sh script). Order matters and mirrors the script: the .coxswain dir first,
// then the gotmp wipe (rm-then-mkdir, F13), then the phase files. A failed
// write fails the container (the operator's read-back sees the init fail);
// the empty-phase branch writes NO files (the runner waits).
func ApplyPhaseInit(v PhaseInitValues) error {
	if v.Dest == "" {
		return fmt.Errorf("phase-init: dest is empty")
	}
	co := coxswainDir(v.Dest)
	// F13: the Go build temp dir on the workspace PVC (the agent sets
	// GOTMPDIR there; Go's MkdirTemp requires the parent to exist). The
	// workspace PVC is bounded (1Gi by default), so leftover go-build* dirs from a killed
	// / timed-out / `go test -work` run would eventually fill the PVC and
	// ENOSPC the agent in the repo itself. Go's temp dirs from an earlier
	// phase are always garbage, so empty the dir at every phase start (remove
	// then create — a partial remove must not wedge the phase).
	if err := os.RemoveAll(filepath.Join(co, gotmpDirName)); err != nil {
		return fmt.Errorf("phase-init: remove %s: %w", gotmpDirName, err)
	}
	if err := os.MkdirAll(filepath.Join(co, gotmpDirName), 0o755); err != nil {
		return fmt.Errorf("phase-init: create %s: %w", gotmpDirName, err)
	}
	if v.Phase == "" {
		// No desired phase set yet: the operator has not advanced this Loop
		// past Pending. Write nothing so the one-shot runner waits (it exits
		// 0 with no claim until a desired phase appears) instead of erroring.
		return nil
	}
	if err := os.MkdirAll(co, 0o755); err != nil {
		return fmt.Errorf("phase-init: create %s: %w", coxswainDirName, err)
	}
	// The desired-phase + iteration + plan-attempt writes are unconditional
	// (the runner's core channel). Written WITHOUT a trailing newline (the
	// script's printf '%s'; the runner reads the file verbatim).
	if err := writeFile(co, desiredPhaseFile, v.Phase); err != nil {
		return err
	}
	if err := writeFile(co, iterationFile, fmt.Sprintf("%d", v.Iteration)); err != nil {
		return err
	}
	if err := writeFile(co, planAttemptFile, fmt.Sprintf("%d", v.PlanAttempt)); err != nil {
		return err
	}
	// The B3 approval files: each is written when non-empty, removed when
	// empty (a stale file from a prior run must not leak into the next plan).
	if err := writeOrRemove(co, planHashFile, v.PlanHash); err != nil {
		return err
	}
	if err := writeOrRemove(co, planFeedbackFile, v.PlanFeedback); err != nil {
		return err
	}
	if err := writeOrRemove(co, verifyFeedbackFile, v.VerifyFeedback); err != nil {
		return err
	}
	return nil
}

// writeFile writes the file verbatim (no trailing newline, mode 0644 — the
// files are operator-owned markers read by the same-uid runner).
func writeFile(dir, name, value string) error {
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(value), approvalFileMode); err != nil {
		return fmt.Errorf("phase-init: write %s: %w", name, err)
	}
	return nil
}

// writeOrRemove writes value when non-empty and REMOVES the file when empty
// (the B3 approval-file contract: absence is the signal).
func writeOrRemove(dir, name, value string) error {
	if value == "" {
		// rm -f semantics: a missing file is not an error.
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("phase-init: remove %s: %w", name, err)
		}
		return nil
	}
	return writeFile(dir, name, value)
}

// ApplyMemoryCopyIn runs the memory copy-in work (the replacement of the
// memory copy-in sh script): additively copy the memory PVC's top-level
// entries into <dest> (the workspace's .coxswain/memory dir). Semantics
// mirror the script (cp -a, additive):
//   - an EMPTY src (a fresh repo: the memory PVC has no lessons yet) leaves
//     NO dest dir at all (the runner's prompt is unchanged when the dir is
//     absent — the P5a spec "unchanged when absent (a fresh repo)");
//   - the copy is ADDITIVE: a file in dest that is not in src is left alone
//     (memory is written only by P5b's writer Job);
//   - on conflict an existing dest file is unlinked and replaced (cp -a's
//     replace-on-conflict), so a read-only dest file or a symlink to a file is
//     replaced rather than wedging the copy (M4/M7);
//   - a re-copy preserves the source's mtime (Chtimes) so the agent's file
//     watchers and the P5b dedup-by-content are not churned; symlinks are
//     copied as symlinks.
func ApplyMemoryCopyIn(src, dest string) (int, error) {
	entries, err := os.ReadDir(src)
	if err != nil {
		return 0, fmt.Errorf("memory-copy-in: read %s: %w", src, err)
	}
	// T-198: a temporary file of a writer is not a lesson, and it can go away
	// during the copy.
	entries = slices.DeleteFunc(entries, func(e os.DirEntry) bool { return memkey.IsTempFile(e.Name()) })
	if len(entries) == 0 {
		// A fresh repo: no lessons yet. Leave NO dest dir at all.
		// T-197: the count is the verified lesson count the caller reports on
		// the termination log ("memory-files: 0" is a pod-verified zero, the
		// only thing that may read as "empty").
		return 0, nil
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return 0, fmt.Errorf("memory-copy-in: create %s: %w", dest, err)
	}
	for _, e := range entries {
		from := filepath.Join(src, e.Name())
		to := filepath.Join(dest, e.Name())
		if err := copyEntry(from, to); err != nil {
			return 0, fmt.Errorf("memory-copy-in: copy %s: %w", e.Name(), err)
		}
	}
	return len(entries), nil
}

// copyEntry copies one top-level entry (file, directory tree, or symlink)
// from -> to with cp -a semantics (symlinks not followed; on conflict a
// pre-existing dest file is unlinked and replaced, so a read-only or symlinked
// dest is handled, M4/M7).
func copyEntry(from, to string) error {
	info, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(from)
		if err != nil {
			return err
		}
		_ = os.Remove(to)
		if err := os.Symlink(target, to); err != nil {
			return err
		}
		return nil
	}
	if info.IsDir() {
		return copyTree(from, to, info)
	}
	// Regular file (the memory PVC holds only regular files, but be exact):
	// copy content, then preserve mode + mtime. Replace-on-conflict (cp -a):
	// unlink a pre-existing dest file first, because os.WriteFile cannot
	// O_TRUNC a read-only existing file (an agent that chmod 0444'd a memory
	// file would otherwise wedge the copy, M4); the same unlink turns a dest
	// symlink-to-file into a real file (M7).
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	_ = os.Remove(to) // best-effort: a fresh create ignores the ENOENT
	if err := os.WriteFile(to, data, info.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(to, info.ModTime(), info.ModTime())
}

// copyTree copies a directory tree (cp -a -R): mkdir with the source mode,
// recurse, then set the directory's own mtime (cp -a preserves it; a re-copy
// of unchanged content must not bump the dir mtime under the agent's
// watchers).
func copyTree(from, to string, info os.FileInfo) error {
	if err := os.MkdirAll(to, info.Mode().Perm()); err != nil {
		return err
	}
	entries, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := copyEntry(filepath.Join(from, e.Name()), filepath.Join(to, e.Name())); err != nil {
			return err
		}
	}
	return os.Chtimes(to, info.ModTime(), info.ModTime())
}
