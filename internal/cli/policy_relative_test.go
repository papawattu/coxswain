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

package cli

import (
	"bytes"
	"strings"
	"testing"
)

// TestSuggestWithOnlyRelativeFiles (T-164): the agent did use files, so suggest
// must not say that there are no records.
func TestSuggestWithOnlyRelativeFiles(t *testing.T) {
	in := `{"loop":"l1","namespace":"ns","source":"kubearmor","action":"Audit","target":"repo.git/hooks","detail":"operation=File, pod=l1-sandbox"}
{"loop":"l1","namespace":"ns","source":"kubearmor","action":"Audit","target":"pipe:[12345]","detail":"operation=File, pod=l1-sandbox"}
`
	var out, errOut bytes.Buffer
	if err := suggestPolicy(strings.NewReader(in), &out, &errOut, "l1", "ns", "p"); err != nil {
		t.Fatalf("suggest: %v", err)
	}
	for _, want := range []string{"# 2 relative file paths", `#   "pipe:[12345]"`, `#   "repo.git/hooks"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the candidate lacks %q:\n%s", want, out.String())
		}
	}
}

// TestSuggestWithOnlyRefusedFiles (T-174): the agent did use files, so suggest
// must not say that there are no records.
func TestSuggestWithOnlyRefusedFiles(t *testing.T) {
	in := `{"loop":"l1","namespace":"ns","source":"kubearmor","action":"Audit","target":"/opt/my file","detail":"operation=File, pod=l1-sandbox"}` + "\n"
	var out, errOut bytes.Buffer
	if err := suggestPolicy(strings.NewReader(in), &out, &errOut, "l1", "ns", "p"); err != nil {
		t.Fatalf("suggest: %v", err)
	}
	if want := `#   "/opt/my file": has a space`; !strings.Contains(out.String(), want) {
		t.Errorf("the candidate lacks %q:\n%s", want, out.String())
	}
}
