package runner

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeNode is a node with a clock that moves only when the proof waits. Each
// answer function gets the number of the try, from 1.
type fakeNode struct {
	elapsed time.Duration
	waits   []time.Duration
	starts  int
	opens   int
	onStart func(try int) error
	onOpen  func(try int) error
	onWait  func()
	// noAccess is the answer of access(2) for a path.
	noAccess map[string]error
	asked    map[string]uint32
}

func (n *fakeNode) proof(limit time.Duration, lists ...string) enforcementProof {
	epoch := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	n.asked = map[string]uint32{}
	return enforcementProof{
		lists: lists, limit: limit,
		now: func() time.Time { return epoch.Add(n.elapsed) },
		wait: func(_ context.Context, d time.Duration) {
			if d <= 0 || len(n.waits) >= 10000 {
				panic("the proof waits " + d.String() + ", so it would try without an end")
			}
			n.elapsed += d
			n.waits = append(n.waits, d)
			if n.onWait != nil {
				n.onWait()
			}
		},
		start: func(path string) error {
			if path != "/coxswain-proof/exec" {
				return errors.New("started " + path)
			}
			n.starts++
			return n.onStart(n.starts)
		},
		open: func(path string) error {
			if path != "/coxswain-proof/file" {
				return errors.New("opened " + path)
			}
			n.opens++
			return n.onOpen(n.opens)
		},
		access: func(path string, mode uint32) error {
			n.asked[path] = mode
			return n.noAccess[path]
		},
	}
}

// refusedFrom gives the answer before until the given try, and a refusal from it.
func refusedFrom(try int, before error) func(int) error {
	return func(n int) error {
		if n < try {
			return before
		}
		return &fs.PathError{Op: "fork/exec", Path: "x", Err: syscall.EACCES}
	}
}

func always(err error) func(int) error { return func(int) error { return err } }

// TestProofAnswers: the meaning of each answer of the kernel (ADR-0017, section 2).
func TestProofAnswers(t *testing.T) {
	const execFile, dataFile = "/coxswain-proof/exec", "/coxswain-proof/file"
	for _, tc := range []struct {
		name, list string
		answer     error
		access     error
		want       bool
		why        string
	}{
		{"start refused", "exec", syscall.EACCES, nil, true, ""},
		{"start not permitted", "exec", syscall.EPERM, nil, true, ""},
		{"start allowed", "exec", syscall.ENOEXEC, nil, false, "was not refused"},
		{"something started", "exec", nil, nil, false, "was not refused"},
		{"start of an unusable file", "exec", syscall.EACCES, syscall.EACCES, false, "is not usable"},
		{"start of a missing file", "exec", syscall.ENOENT, nil, false, "another error"},
		{"no process left", "exec", syscall.EAGAIN, nil, false, "another error"},
		{"open refused", "files", syscall.EACCES, nil, true, ""},
		{"open not permitted", "files", syscall.EPERM, nil, true, ""},
		{"open allowed", "files", nil, nil, false, "was not refused"},
		{"open of an unusable file", "files", syscall.EACCES, syscall.EACCES, false, "is not usable"},
		{"open of a missing file", "files", syscall.ENOENT, nil, false, "another error"},
		{"open with the answer of a start", "files", syscall.ENOEXEC, nil, false, "another error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := &fakeNode{
				onStart: always(tc.answer), onOpen: always(tc.answer),
				noAccess: map[string]error{execFile: tc.access, dataFile: tc.access},
			}
			got, why := n.proof(time.Second, tc.list).refused(tc.list)
			if got != tc.want || !strings.Contains(why, tc.why) || (why == "") != tc.want {
				t.Errorf("refused = %t, %q; want %t, %q", got, why, tc.want, tc.why)
			}
			if tc.want {
				want := map[string]uint32{execFile: 1} // X_OK
				if tc.list == "files" {
					want = map[string]uint32{dataFile: 4} // R_OK
				}
				for path, mode := range want {
					if n.asked[path] != mode {
						t.Errorf("access(%s) asked with mode %d, want %d", path, n.asked[path], mode)
					}
				}
			}
		})
	}
}

// TestProofNeedsTwoRefusalsInARow: one refusal is not enough, because KubeArmor
// writes its rules in steps.
func TestProofNeedsTwoRefusalsInARow(t *testing.T) {
	answers := []error{syscall.EACCES, syscall.ENOEXEC, syscall.EACCES, syscall.EACCES}
	n := &fakeNode{onStart: func(try int) error { return answers[try-1] }}
	report, err := n.proof(time.Minute, "exec").run(context.Background())
	if err != nil || n.starts != 4 {
		t.Fatalf("%d tries, error %v; want a proof with try 4", n.starts, err)
	}
	if want := "exec list proven after 150ms (4 tries)"; report != want {
		t.Errorf("report %q, want %q", report, want)
	}
}

// TestProofNeedsEachList: with one of two lists proven there is no proof, and the
// reason names the other list only.
func TestProofNeedsEachList(t *testing.T) {
	for _, tc := range []struct {
		name            string
		onStart, onOpen func(int) error
		missing, proven string
	}{
		{"only exec", refusedFrom(1, nil), always(nil), "files list", "exec list"},
		{"only files", always(syscall.ENOEXEC), refusedFrom(1, nil), "exec list", "files list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := &fakeNode{onStart: tc.onStart, onOpen: tc.onOpen}
			_, err := n.proof(2*time.Minute, "exec", "files").run(context.Background())
			if err == nil {
				t.Fatal("a proof with one of two lists")
			}
			if msg := err.Error(); !strings.Contains(msg, tc.missing) || strings.Contains(msg, tc.proven) {
				t.Errorf("reason %q; want %q and not %q", msg, tc.missing, tc.proven)
			}
			if tried := min(n.starts, n.opens); tried != 2 {
				t.Errorf("%d tries for the proven list, want 2", tried)
			}
		})
	}
	n := &fakeNode{onStart: refusedFrom(3, syscall.ENOEXEC), onOpen: refusedFrom(5, nil)}
	report, err := n.proof(2*time.Minute, "exec", "files").run(context.Background())
	want := "exec list proven after 150ms (4 tries), files list proven after 250ms (6 tries)"
	if err != nil || report != want {
		t.Errorf("report %q, error %v; want %q", report, err, want)
	}
}

// TestProofLimit: the runner tries every 50 ms for 5 s, then every 500 ms, and
// stops at the limit.
func TestProofLimit(t *testing.T) {
	n := &fakeNode{onStart: always(syscall.ENOEXEC)}
	_, err := n.proof(2*time.Minute, "exec").run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no proof within 2m0s") {
		t.Fatalf("error %v; want no proof within 2m0s", err)
	}
	if n.elapsed != 2*time.Minute {
		t.Errorf("stopped after %s, want 2m0s", n.elapsed)
	}
	fast := slices.Repeat([]time.Duration{50 * time.Millisecond}, 100)
	slow := slices.Repeat([]time.Duration{500 * time.Millisecond}, 230)
	if !slices.Equal(n.waits, append(fast, slow...)) {
		t.Errorf("%d waits: %v", len(n.waits), n.waits)
	}

	// A refusal just before the limit is one refusal, so it is no proof.
	last := n.starts
	n = &fakeNode{onStart: refusedFrom(last, syscall.ENOEXEC)}
	if _, err := n.proof(2*time.Minute, "exec").run(context.Background()); err == nil {
		t.Error("one refusal at the limit was taken as a proof")
	}
	n = &fakeNode{onStart: refusedFrom(last-1, syscall.ENOEXEC)}
	if _, err := n.proof(2*time.Minute, "exec").run(context.Background()); err != nil {
		t.Errorf("two refusals up to the limit: %v", err)
	}
}

// TestProofTerminationMessage: without a proof the reason is in the termination
// message. With a proof, or when the pod is deleted, nothing is written.
func TestProofTerminationMessage(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	path := filepath.Join(t.TempDir(), "termination")
	n := &fakeNode{onStart: always(syscall.ENOEXEC)}
	err := n.proof(time.Second, "exec").prove(context.Background(), path)
	got, rerr := os.ReadFile(path)
	if err == nil || rerr != nil || string(got) != err.Error() {
		t.Errorf("error %v, termination message %q (%v)", err, got, rerr)
	}
	for _, want := range []string{"EnforcementNotProven", "exec list", "KubeArmor", "1s"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("the message lacks %q: %s", want, got)
		}
	}

	path = filepath.Join(t.TempDir(), "termination")
	n = &fakeNode{onStart: refusedFrom(1, nil)}
	if err := n.proof(time.Second, "exec").prove(context.Background(), path); err != nil {
		t.Errorf("a proven list: %v", err)
	}
	if want := "exec list proven after 50ms (2 tries)"; !strings.Contains(logged.String(), want) {
		t.Errorf("the log lacks %q:\n%s", want, logged.String())
	}

	ctx, cancel := context.WithCancel(context.Background())
	n = &fakeNode{onStart: always(syscall.ENOEXEC), onWait: cancel}
	if err := n.proof(time.Minute, "exec").prove(ctx, path); !errors.Is(err, context.Canceled) || n.starts != 1 {
		t.Errorf("a deleted pod: error %v after %d tries, want context canceled after 1", err, n.starts)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("a termination message without a missing proof (%v)", err)
	}
}

// TestProofStopDuringATry: the pod is deleted while the runner tries. The last
// proof then starts no harness, and the limit gives no "no proof".
func TestProofStopDuringATry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stop  int // the try in which the stop comes
		limit time.Duration
		start func(int) error
	}{
		{"with the last proof", 2, time.Minute, refusedFrom(1, nil)},
		{"at the limit", 3, 100 * time.Millisecond, always(syscall.ENOEXEC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			n := &fakeNode{onStart: func(try int) error {
				if try == tc.stop {
					cancel()
				}
				return tc.start(try)
			}}
			path := filepath.Join(t.TempDir(), "termination")
			err := n.proof(tc.limit, "exec").prove(ctx, path)
			if !errors.Is(err, context.Canceled) || n.starts != tc.stop {
				t.Errorf("error %v after %d tries, want context canceled after %d", err, n.starts, tc.stop)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("a termination message after a stop (%v)", err)
			}
		})
	}
}

// TestProofWithRealFiles: the answers of the real kernel for files as the operator
// mounts them, and for files with a wrong mode. KubeArmor is not here, so nothing
// may count as refused.
func TestProofWithRealFiles(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode
		try  func(string) error
		want error // nil: the try works
	}{
		{"start", 0o555, startFile, syscall.ENOEXEC},
		{"start with a wrong mode", 0o444, startFile, syscall.EACCES},
		{"open", 0o444, openFile, nil},
		{"open with a wrong mode", 0o000, openFile, syscall.EACCES},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mode == 0 && os.Getuid() == 0 {
				t.Skip("root can read a file without any mode bit")
			}
			path := filepath.Join(t.TempDir(), "proof")
			if err := os.WriteFile(path, []byte("loop-1-sandbox"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, tc.mode); err != nil {
				t.Fatal(err)
			}
			if err := tc.try(path); !errors.Is(err, tc.want) {
				t.Fatalf("answer %v, want %v", err, tc.want)
			}
			p := newEnforcementProof(nil, time.Second)
			p.start = func(string) error { return startFile(path) }
			p.open = func(string) error { return openFile(path) }
			p.access = func(_ string, mode uint32) error { return syscall.Access(path, mode) }
			list := "exec"
			if strings.HasPrefix(tc.name, "open") {
				list = "files"
			}
			if refused, why := p.refused(list); refused {
				t.Errorf("taken as a refusal by KubeArmor (%s)", why)
			}
		})
	}
	if err := startFile("/bin/sh"); err != nil {
		t.Errorf("start of a real program: %v", err)
	}
}

func TestParseProofLists(t *testing.T) {
	for in, want := range map[string][]string{
		"exec": {"exec"}, "files": {"files"}, "exec,files": {"exec", "files"}, "files,exec": {"files", "exec"},
		"": nil, "network": nil, "exec,": nil, "exec, files": nil, "Exec": nil, "exec,network": nil,
	} {
		got, err := ParseProofLists(in)
		if !slices.Equal(got, want) || (err == nil) != (want != nil) {
			t.Errorf("ParseProofLists(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}
