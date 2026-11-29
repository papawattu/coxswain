package policy

import (
	"maps"
	"testing"
)

// TestCompactFileTargetsRootIsNotRecursive (R63 I287): a learn File record
// whose target is exactly "/" (an agent listing the root directory; pi and
// opencode on kind-ref, 11-25) panicked the operator on every reconcile
// (`slice bounds out of range [2:1]` in collapseFileDirs). A bare "/" is the
// root directory itself: it stays one entry, it covers nothing below it (a
// "dir/" entry is recursive, D113, so "/" absorbing the rest would read as
// "allow the whole filesystem"), and the other targets compact as if it were
// not there.
func TestCompactFileTargetsRootIsNotRecursive(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   map[string]int
		want map[string]int
	}{
		{"root and one file", map[string]int{"/": 1, "/etc/passwd": 1},
			map[string]int{"/": 1, "/etc/passwd": 1}},
		{"root alone", map[string]int{"/": 3}, map[string]int{"/": 3}},
		{"root next to a busy dir that collapses",
			map[string]int{"/": 2, "/a/1": 1, "/a/2": 1, "/a/3": 1, "/a/4": 1, "/a/5": 1, "/a/6": 1, "/b": 4},
			map[string]int{"/": 2, "/a/": 6, "/b": 4}},
		{"root next to a recorded dir entry", map[string]int{"/": 1, "/tmp/": 2, "/tmp/x": 1},
			map[string]int{"/": 1, "/tmp/": 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CompactFileTargets(tc.in)
			if !maps.Equal(got, tc.want) {
				t.Fatalf("CompactFileTargets(%v) = %v, want %v", tc.in, got, tc.want)
			}
			// Positive control: the same targets without "/" compact to the
			// same entries minus "/", so "/" changed nothing else.
			without := map[string]int{}
			for k, v := range tc.in {
				if k != "/" {
					without[k] = v
				}
			}
			wantWithout := map[string]int{}
			for k, v := range tc.want {
				if k != "/" {
					wantWithout[k] = v
				}
			}
			if got := CompactFileTargets(without); !maps.Equal(got, wantWithout) {
				t.Fatalf("control: CompactFileTargets(%v) = %v, want %v", without, got, wantWithout)
			}
		})
	}
}
