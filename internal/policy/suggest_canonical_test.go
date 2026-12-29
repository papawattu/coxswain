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
	"math/rand"
	"path"
	"strings"
	"testing"
)

// TestCompactFileEntriesPathNotCanonical (T-182): a path with "..", "." or "//"
// stays one entry with its count, and it does not make a directory busy.
func TestCompactFileEntriesPathNotCanonical(t *testing.T) {
	for _, odd := range []string{
		"/opt/../etc/shadow", "/opt/./a", "/opt//a", "/opt/..", "/opt/.", "/opt/../", "//opt/a",
		"/opt/../..2026_11_07/token", "/memory/..",
	} {
		files := map[string]int{odd: 3}
		for i := range suggestDirCollapse {
			files[fmt.Sprintf("/opt/f%d", i)] = 1
		}
		entries, entryOf := CompactFileEntries(files)
		if entries["/opt/"] != 0 || entries["/memory/"] != 0 {
			t.Errorf("%q made a directory entry: %v", odd, entries)
		}
		if entries[odd] != 3 || entryOf[odd] != odd {
			t.Errorf("%q: count %d, entry %q; want its own entry with the count 3", odd, entries[odd], entryOf[odd])
		}
		// One more file makes /opt busy. The odd path stays outside of the entry.
		files["/opt/last"] = 1
		entries, _ = CompactFileEntries(files)
		if entries["/opt/"] != suggestDirCollapse+1 || entries[odd] != 3 {
			t.Errorf("%q beside a busy /opt: %v", odd, entries)
		}
	}
}

// TestCompactFileEntriesDirectoryHasItsChildren (T-182): in random input, each
// directory entry has more than suggestDirCollapse children that were really
// used, where the real place of a path is the cleaned path.
func TestCompactFileEntriesDirectoryHasItsChildren(t *testing.T) {
	rnd := rand.New(rand.NewSource(182))
	segments := []string{"a", "b", "c", "d", "e", "f", "g", "..", ".", ""}
	dirs, odd := 0, 0
	for range 20000 {
		files := map[string]int{}
		for range 1 + rnd.Intn(30) {
			var p strings.Builder
			p.WriteString("/r")
			for range 1 + rnd.Intn(3) {
				p.WriteString("/" + segments[rnd.Intn(len(segments))])
			}
			if strings.HasSuffix(p.String(), "/") {
				continue // a "dir/" of the input is a directory entry already
			}
			files[p.String()] = 1
			if path.Clean(p.String()) != p.String() {
				odd++
			}
		}
		entries, _ := CompactFileEntries(files)
		for entry := range entries {
			if !strings.HasSuffix(entry, "/") {
				continue
			}
			dirs++
			children := map[string]bool{}
			for p := range files {
				if rest, ok := strings.CutPrefix(path.Clean(p), entry); ok {
					child, _, _ := strings.Cut(rest, "/")
					children[child] = true
				}
			}
			if len(children) <= suggestDirCollapse {
				t.Fatalf("the entry %q covers more than the %d used children %v; input %v", entry, len(children), children, files)
			}
		}
	}
	if dirs < 1000 || odd < 1000 {
		t.Fatalf("the random input is too weak: %d directory entries, %d paths that are not canonical", dirs, odd)
	}
}
