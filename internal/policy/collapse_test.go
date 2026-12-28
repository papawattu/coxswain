// Copyright 2026 papawattu.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package policy

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"path"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/papawattu/coxswain/internal/alerts"
)

// TestCollapseFileDirsMatchesTheOldRule (T-164): for random absolute paths, the
// result is the same as the result of the old code, and each target maps to the
// entry that the old walk to the root found.
func TestCollapseFileDirsMatchesTheOldRule(t *testing.T) {
	rng := rand.New(rand.NewPCG(164, 1))
	names := []string{"a", "b", "ab", "a-b", "a.b", "a b", "c", "d", "e", "f", "é"}
	var collapsed, nested, dirEntries int
	for n := range 5000 {
		in := map[string]int{}
		// Few names give many shared directories, many names give busy ones.
		use := names[:2+rng.IntN(len(names)-1)]
		for range 1 + rng.IntN(60) {
			p := ""
			for range 1 + rng.IntN(5) {
				p += "/" + use[rng.IntN(len(use))]
			}
			if rng.IntN(8) == 0 {
				p += "/"
			}
			in[p] = 1 + rng.IntN(3)
		}
		if rng.IntN(10) == 0 {
			in["/"] = 1
		}
		want := oldCollapseFileDirs(in)
		got, entryOf := collapseFileEntries(in)
		if !maps.Equal(got, want) {
			t.Fatalf("input %d: %v\n got: %v\nwant: %v", n, in, got, want)
		}
		for target := range in {
			if e := oldFileEntry(target, want); entryOf[target] != e {
				t.Fatalf("input %d: %v\ntarget %q maps to %q, want %q", n, in, target, entryOf[target], e)
			}
			if strings.HasSuffix(target, "/") && target != "/" {
				dirEntries++
			}
			if e := entryOf[target]; e != target {
				collapsed++
				if strings.Count(strings.TrimPrefix(target, e), "/") > 1 {
					nested++
				}
			}
		}
	}
	// The random inputs must reach the interesting cases.
	if collapsed < 1000 || nested < 1000 || dirEntries < 1000 {
		t.Errorf("weak inputs: %d collapsed targets, %d of them deep, %d directory targets", collapsed, nested, dirEntries)
	}
}

// TestStableFilePathMatchesTheOldRule (T-164): the faster search gives the same
// result as the old code for random absolute paths. The paths are clean (no "//",
// "." or ".."): all absolute paths in our KubeArmor captures are.
func TestStableFilePathMatchesTheOldRule(t *testing.T) {
	rng := rand.New(rand.NewPCG(164, 2))
	names := []string{"memory", "a", "...", "..2026_12", "..data", "..9", "x..1", "..é"}
	changed := 0
	for range 50000 {
		p := ""
		for range 1 + rng.IntN(5) {
			p += "/" + names[rng.IntN(len(names))]
		}
		if rng.IntN(4) == 0 {
			p += "/"
		}
		want := oldStableFilePath(p)
		if got := stableFilePath(p); got != want {
			t.Fatalf("stableFilePath(%q) = %q, want %q", p, got, want)
		}
		if want != p {
			changed++
		}
	}
	if changed < 1000 {
		t.Errorf("weak inputs: only %d paths changed", changed)
	}
}

// TestCollapseFileDirsKeepsRelativeTargets (T-164): KubeArmor reports relative
// paths too, for example for SYS_FCHOWNAT. The old code did not return for one.
func TestCollapseFileDirsKeepsRelativeTargets(t *testing.T) {
	in := map[string]int{"x": 1, "pipe:[12345]": 2, "repo.git/objects/1d": 3, "./.coxswain/memory": 4, "..": 5, "..2026": 9, "a/b/..1/c": 1, "": 6, "/": 7, "/a": 8}
	for i := range 6 {
		in[fmt.Sprintf("info/%d", i)] = 1
		in[fmt.Sprintf("/busy/%d", i)] = 1
	}
	want := maps.Clone(in)
	maps.DeleteFunc(want, func(p string, _ int) bool { return strings.HasPrefix(p, "/busy/") })
	want["/busy/"] = 6
	done := make(chan map[string]int, 1)
	go func() { done <- CompactFileTargets(in) }()
	select {
	case got := <-done:
		if !maps.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("no result: a relative target must not stop the save")
	}
}

// TestSuggestListsRelativeFilesAsComment (T-164): the AgentPolicy accepts only
// absolute paths, so a relative path is shown but not allowed.
func TestSuggestListsRelativeFilesAsComment(t *testing.T) {
	recs := make([]alerts.Record, 0, 4)
	for _, target := range []string{"repo.git/hooks", "/etc/hosts", "info", "info"} {
		recs = append(recs, alerts.Record{Loop: "l1", Namespace: "ns", Source: alerts.SourceKubeArmor, Target: target, Detail: "operation=File, pod=l1-sandbox"})
	}
	s := SuggestFromRecords(recs, "l1", "ns")
	if want := []string{"/etc/hosts"}; !slices.Equal(s.Files, want) {
		t.Errorf("files = %v, want %v", s.Files, want)
	}
	if want := []string{"info", "repo.git/hooks"}; !slices.Equal(s.FilesRelative, want) {
		t.Errorf("relative files = %v, want %v", s.FilesRelative, want)
	}
	want := "  files:\n    - \"/etc/hosts\"\n  # 2 relative file paths were observed but cannot be allowed (their directory is not known):\n  #   \"info\"\n  #   \"repo.git/hooks\"\n"
	if got := RenderSuggestion(s, "p", "ns"); !strings.HasSuffix(got, want) {
		t.Errorf("candidate:\n%s\nwant the end:\n%s", got, want)
	}
	s.Files = nil
	if got := RenderSuggestion(s, "p", "ns"); !strings.Contains(got, "# 2 relative file paths") || strings.Contains(got, "  files:") {
		t.Errorf("candidate with only relative files:\n%s", got)
	}
}

// TestRelativeFilesCommentIsSafe (T-164): the agent chooses the text of a path,
// so the comment is limited and a path cannot add a line to the policy.
func TestRelativeFilesCommentIsSafe(t *testing.T) {
	paths := make([]string, 0, 21)
	paths = append(paths, "a\n    - \"/etc/shadow\"\nx", "b\r\v\xff", strings.Repeat("c", 201))
	for i := range 18 {
		paths = append(paths, fmt.Sprintf("d%02d", i))
	}
	got := RenderSuggestion(Suggestion{FilesRelative: paths}, "p", "ns")
	_, comment, found := strings.Cut(got, "spec:\n")
	if !found {
		t.Fatalf("no spec in the candidate:\n%s", got)
	}
	lines := strings.Split(strings.TrimSuffix(comment, "\n"), "\n")
	if want := 1 + 20 + 1; len(lines) != want {
		t.Errorf("%d comment lines, want %d", len(lines), want)
	}
	for _, line := range lines {
		if !strings.HasPrefix(line, "  # ") || len(line) > 260 || strings.ContainsAny(line, "\r\v") || !utf8.ValidString(line) {
			t.Errorf("unsafe line %q", line)
		}
	}
	for _, want := range []string{
		"# 21 relative file paths", "their directory is not known",
		`#   "a\n    - \"/etc/shadow\"\nx"`, `#   "` + strings.Repeat("c", 200) + `" (cut, 201 bytes)`, "#   and 1 more",
	} {
		if !strings.Contains(comment, want) {
			t.Errorf("the comment lacks %q:\n%s", want, comment)
		}
	}
}

// anyTargets is text that a file record can hold (T-164). The agent chooses it.
var anyTargets = []string{
	"x", "pipe:[12345]", "socket:[1]", "a/b/c", ".", "..", "../a", "./a", "", "/", "//", "///", "/.", "/..", "/../..",
	"/a/../b", "/a//b/", "//a/b", "/a/./b/", "a\nb", "/a\nb/c", "/a b/c", "\xff/\xfe", "/\xff/\xfe", "/memory", "/memory/", "/memory//x",
	"/..1", "..1", "a/..1/b", "/a/..1", "/a//..1/b", "/a/..1/..2/c",
}

// FuzzCollapseFileDirs (T-164): the collapse ends without a panic for any text.
// The operator runs it for all Loops, so one record must not stop it.
func FuzzCollapseFileDirs(f *testing.F) {
	for _, target := range anyTargets {
		f.Add(target)
	}
	f.Add(strings.Join(anyTargets, "|"))
	f.Fuzz(func(t *testing.T, text string) {
		in := map[string]int{text: 1}
		for i, part := range strings.Split(text, "|") {
			in[part] = i + 1
		}
		checkCollapseEnds(t, in)
	})
}

// TestCollapseFileDirsEndsForRandomText (T-164) mixes random text and paths.
func TestCollapseFileDirsEndsForRandomText(t *testing.T) {
	rng := rand.New(rand.NewPCG(164, 3))
	const letters = "//////....ab01 \n:[]\xff"
	for range 3000 {
		in := map[string]int{}
		for range 1 + rng.IntN(30) {
			b := make([]byte, rng.IntN(12))
			for i := range b {
				b[i] = letters[rng.IntN(len(letters))]
			}
			in[string(b)] = 1
			in[anyTargets[rng.IntN(len(anyTargets))]] = 1
		}
		checkCollapseEnds(t, in)
	}
}

// checkCollapseEnds fails after a short time of its own when the collapse does
// not return. Every target must have an entry.
func checkCollapseEnds(t *testing.T, in map[string]int) {
	t.Helper()
	type result struct {
		entries map[string]int
		entryOf map[string]string
		panic   any
	}
	done := make(chan result, 1)
	go func() {
		var r result
		defer func() {
			r.panic = recover()
			done <- r
		}()
		r.entries, r.entryOf = CompactFileEntries(in)
	}()
	select {
	case r := <-done:
		if r.panic != nil {
			t.Fatalf("panic for %#v: %v", in, r.panic)
		}
		for target := range in {
			entry, ok := r.entryOf[target]
			if _, exists := r.entries[entry]; !ok || !exists {
				t.Fatalf("target %q of %#v has no entry", target, in)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("no result for %#v", in)
	}
}

// TestCollapseFileDirsIsNotQuadratic (T-164): one Loop's save must not hold up
// the reconciles of the other Loops. The test compares the time with the time of
// simple work on the same paths: read each path once and sort them. In 60 runs on
// a busy machine the new code took at most 5 times as long; the old code took 88
// to 539 times as long. Both times are from the same machine, so a slow machine
// does not fail the test.
func TestCollapseFileDirsIsNotQuadratic(t *testing.T) {
	const limit = 20
	for _, shape := range []struct {
		name  string
		paths map[string]int
	}{
		{"separate files", manyPaths(10000, func(i int) string { // at most 5 entries in a directory
			return fmt.Sprintf("/w/%d/%d/%d/%d/%d/%d", i%5, i/5%5, i/25%5, i/125%5, i/625%5, i/3125)
		})},
		{"busy directories", manyPaths(20000, func(i int) string { return fmt.Sprintf("/busy%d/%d", i/6, i%6) })},
		{"deep paths", manyPaths(10, func(i int) string { return fmt.Sprintf("/%d", i) + strings.Repeat("/a/b", 1000) })},
	} {
		t.Run(shape.name, func(t *testing.T) {
			fastest := func(work func()) time.Duration {
				best := time.Duration(1 << 62)
				for range 3 {
					start := time.Now()
					work()
					best = min(best, time.Since(start))
				}
				return best
			}
			simple := fastest(func() {
				segments := 0
				for _, p := range slices.Sorted(maps.Keys(shape.paths)) {
					segments += len(strings.Split(p, "/"))
				}
				if segments == 0 {
					t.Error("no paths")
				}
			})
			got := fastest(func() { collapseFileDirs(shape.paths) })
			t.Logf("%v, simple work %v: %.1f times", got, simple, float64(got)/float64(simple))
			if got > limit*simple {
				t.Errorf("the collapse takes %.0f times as long as simple work on the same paths, want at most %d", float64(got)/float64(simple), limit)
			}
		})
	}
}

func manyPaths(n int, name func(i int) string) map[string]int {
	out := make(map[string]int, n)
	for i := range n {
		out[name(i)] = 1
	}
	return out
}

// oldFileEntry is the walk that compactLearnFileRecords did before T-164.
func oldFileEntry(raw string, entries map[string]int) string {
	if _, ok := entries[raw]; ok {
		return raw
	}
	for d := path.Dir(strings.TrimSuffix(raw, "/")); d != "/"; d = path.Dir(d) {
		if _, ok := entries[d+"/"]; ok {
			return d + "/"
		}
	}
	return raw
}

// oldCollapseFileDirs is collapseFileDirs before T-164, the reference for the
// result. Its time grows with the square of the number of paths. One line is
// different: "out[entry] += count" was "out[entry] = count". When the input held
// both "/d/" and files in the busy directory /d, the old line lost the counts of
// the files that the map gave first, so the sum changed from run to run.
func oldCollapseFileDirs(files map[string]int) map[string]int {
	entries := map[string]int{}
	maps.Copy(entries, files)
	for {
		// children[d] is the set of d's distinct immediate children: an
		// entry directly in d names its base name, a deeper entry names
		// its first segment below d, and a "d/" collapsed entry under d
		// names its first segment below d too.
		// cover[d] is the sum of every entry under d.
		children := map[string]map[string]bool{}
		cover := map[string]int{}
		for entry, count := range entries {
			// Walk up from entry's parent to the root (exclusive).
			// For each ancestor dir, record the first segment of entry
			// below dir as a child, and add entry's count to cover[dir].
			// A bare "/" (I287) has no ancestor below the root: it is
			// nobody's child and never a busy directory.
			if entry == "/" {
				continue
			}
			trimmed := strings.TrimSuffix(entry, "/")
			for dir := path.Dir(trimmed); dir != "/"; dir = path.Dir(dir) {
				if children[dir] == nil {
					children[dir] = map[string]bool{}
				}
				// entry is under dir: entry starts with dir + "/".
				// The child is the first path segment after dir + "/".
				after := entry[len(dir)+1:]
				child := after
				for i := 0; i < len(after); i++ {
					if after[i] == '/' {
						child = after[:i]
						break
					}
				}
				children[dir][child] = true
				cover[dir] += count
			}
		}
		out := map[string]int{}
		changed := false
		for entry, count := range entries {
			// An entry directly in a busy directory (more than
			// suggestDirCollapse distinct immediate children) is replaced by
			// the directory's collapsed "dir/" entry: a file entry's count
			// rolls into out[dir+"/"] (which equals cover[dir], the sum of
			// every entry under dir, once built), and a collapsed entry under
			// a busy parent is dropped — its count already reached that parent
			// via cover, so rolling it again would double-count it. A pass
			// changes the tree only when a busy directory is not already
			// covered by a collapsed entry (entries[dir+"/"] exists).
			dir := path.Dir(strings.TrimSuffix(entry, "/"))
			if dir != "/" && len(children[dir]) > suggestDirCollapse {
				if !strings.HasSuffix(entry, "/") {
					out[dir+"/"] += count
				}
				if _, ok := entries[dir+"/"]; !ok {
					changed = true
				}
				continue
			}
			out[entry] += count
		}
		for dir, n := range children {
			if dir == "/" || len(n) <= suggestDirCollapse {
				continue
			}
			// A busy directory's parent that is also busy absorbs the
			// parent's collapsed entry (its count is already in the parent's
			// cover), so only emit a collapsed entry when the parent is not
			// itself busy. The count is recomputed from out — not from
			// cover[dir] — because cover[dir] includes entries that were
			// dropped into a deeper collapsed directory this pass (the
			// original /a/ = 9 = 8 + the 1 count of /a/d/ that was folded
			// into /a/ but is no longer a distinct entry under /a/).
			parent := path.Dir(dir)
			if parent != "/" && len(children[parent]) > suggestDirCollapse {
				continue
			}
			oldDeleteCovered(out, dir)
		}
		entries = out
		if !changed {
			break
		}
	}
	// A collapsed "dir/" entry is recursive (D113): every entry under it is
	// covered by it — including another collapsed "dir/" entry. Drop each
	// entry (file or directory) in favor of its OUTERMOST strict ancestor
	// "dir/" entry, rolling the count into that ancestor (R49 I228, review on
	// #420: run 8 listed /scratch/.cache/go-build/ next to 1122 entries under
	// it, and /usr/local/go/src/ next to /usr/local/go/src/crypto/cipher/).
	// The drops are computed from a snapshot of the keys first, so the map is
	// never mutated while it is read.
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	for _, e := range keys {
		ancestor := ""
		for _, a := range keys {
			// "/" is the root directory itself, not a recursive entry
			// (I287): it covers nothing, so it never absorbs another entry.
			if a == e || a == "/" || !strings.HasSuffix(a, "/") || !strings.HasPrefix(e, a) {
				continue
			}
			if ancestor == "" || len(a) < len(ancestor) {
				ancestor = a
			}
		}
		if ancestor != "" {
			entries[ancestor] += entries[e] // read BEFORE delete
			delete(entries, e)
		}
	}
	return entries
}

// oldDeleteCovered emits the busy directory's collapsed "dir/" entry and deletes
// every entry under dir/ from out in the same step (R51 I237 fix-up): they
// are covered by dir/, and leaving them lets the later outermost-ancestor
// drop roll their counts into dir/ a second time.
func oldDeleteCovered(out map[string]int, dir string) {
	prefix := dir + "/"
	collapsedCount := 0
	for e, c := range out {
		if strings.HasPrefix(e, prefix) {
			collapsedCount += c
		}
	}
	out[prefix] = collapsedCount
	for e := range out {
		if e != prefix && strings.HasPrefix(e, prefix) {
			delete(out, e)
		}
	}
}

// oldStableFilePath is stableFilePath before T-164.
func oldStableFilePath(p string) string {
	for i, seg := range strings.Split(p, "/") {
		if strings.HasPrefix(seg, "..") && len(seg) > 2 && seg[2] >= '0' && seg[2] <= '9' {
			if i == 1 { // first segment under "/": no stable dir (I248) — return p unchanged
				return p
			}
			// Everything up to this segment, with a trailing "/".
			return strings.TrimRight(strings.Join(strings.Split(p, "/")[:i], "/"), "/") + "/"
		}
	}
	if path.Dir(p) == "/memory" {
		return "/memory/"
	}
	return p
}
