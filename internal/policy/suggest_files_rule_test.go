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
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/cel-go/cel"
	"sigs.k8s.io/yaml"

	"github.com/papawattu/coxswain/internal/alerts"
)

// crdList is what the AgentPolicy CRD says about one list of the spec.
type crdList struct {
	Items struct {
		MaxLength int `json:"maxLength"`
	} `json:"items"`
	Validations []struct {
		Rule string `json:"rule"`
	} `json:"x-kubernetes-validations"`
}

// loadCRDList reads one list of the spec, for example "files", from the generated CRD.
func loadCRDList(t *testing.T, key string) crdList {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases", "coxswain.wattu.com_agentpolicies.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Spec struct {
								Properties map[string]json.RawMessage `json:"properties"`
							} `json:"spec"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(data, &crd); err != nil {
		t.Fatal(err)
	}
	if len(crd.Spec.Versions) != 1 {
		t.Fatalf("%d versions in the CRD, want 1", len(crd.Spec.Versions))
	}
	var list crdList
	if err := json.Unmarshal(crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties.Spec.Properties[key], &list); err != nil {
		t.Fatalf("spec.%s: %v", key, err)
	}
	if len(list.Validations) == 0 || list.Items.MaxLength == 0 {
		t.Fatalf("no rule or no length limit for spec.%s: %+v", key, list)
	}
	return list
}

// accepts returns the CRD's own answer for one entry of the list: its CEL rules and
// its length limit, which counts characters.
func (c crdList) accepts(t *testing.T) func(string) bool {
	t.Helper()
	env, err := cel.NewEnv(cel.Variable("self", cel.ListType(cel.StringType)))
	if err != nil {
		t.Fatal(err)
	}
	programs := make([]cel.Program, 0, len(c.Validations))
	for _, v := range c.Validations {
		ast, issues := env.Compile(v.Rule)
		if issues.Err() != nil {
			t.Fatalf("compile %q: %v", v.Rule, issues.Err())
		}
		program, err := env.Program(ast)
		if err != nil {
			t.Fatal(err)
		}
		programs = append(programs, program)
	}
	return func(p string) bool {
		if utf8.RuneCountInString(p) > c.Items.MaxLength {
			return false
		}
		for _, program := range programs {
			out, _, err := program.Eval(map[string]any{"self": []string{p}})
			if err != nil {
				t.Fatalf("evaluate the rule for %q: %v", p, err)
			}
			if out.Value() != true {
				return false
			}
		}
		return true
	}
}

// TestFileRefusalMatchesTheCRDRule (T-174) and TestExecRefusalMatchesTheCRDRule
// (T-186): the filter and the CRD give the same answer.
func TestFileRefusalMatchesTheCRDRule(t *testing.T) {
	refusalMatchesTheCRDRule(t, "files", 7, fileRefusal)
}

func TestExecRefusalMatchesTheCRDRule(t *testing.T) {
	refusalMatchesTheCRDRule(t, "exec", 11, execRefusal)
}

// refusalMatchesTheCRDRule compares refusal with the CRD's answer for the list
// key. The texts to try come from the CRD rule, so a new clause in the rule gets
// its cases without a change here. The rule must have at least minParts texts.
func refusalMatchesTheCRDRule(t *testing.T, key string, minParts int, refusal func(string) string) {
	t.Helper()
	list := loadCRDList(t, key)
	accepts := list.accepts(t)

	var parts []string
	for _, v := range list.Validations {
		for _, m := range regexp.MustCompile(`'([^']*)'`).FindAllStringSubmatch(v.Rule, -1) {
			parts = append(parts, m[1])
		}
	}
	if len(parts) < minParts {
		t.Fatalf("only %d texts in the rule: %q", len(parts), parts)
	}
	const randomCases = 20000
	fixed := []string{"", "/", "/etc/hosts", "/a/", "/..data/x", "/a/...", "/a.b/.c", "/a\tb", "/a\nb"}
	cases := make([]string, 0, len(fixed)+5*len(parts)+6+randomCases)
	cases = append(cases, fixed...)
	for _, part := range parts {
		cases = append(cases, part, "/a"+part, "/a"+part+"b", part+"b", "/a"+part+"/")
	}
	for _, char := range []string{"a", "é"} { // one byte, two bytes
		for _, n := range []int{list.Items.MaxLength - 1, list.Items.MaxLength, list.Items.MaxLength + 1} {
			cases = append(cases, "/"+strings.Repeat(char, n-1))
		}
	}
	rng := rand.New(rand.NewPCG(174, 1))
	pieces := append(slices.Clone(parts), "/", "a", ".", "..", "é", "\t")
	for range 5 { // enough paths that the CRD accepts
		pieces = append(pieces, "a", "/a")
	}
	for range randomCases {
		p := "/"
		for range 1 + rng.IntN(5) {
			p += pieces[rng.IntN(len(pieces))]
		}
		cases = append(cases, p)
	}

	accepted, refused := 0, 0
	for _, p := range cases {
		want := accepts(p)
		if reason := refusal(p); (reason == "") != want {
			t.Fatalf("%s: refusal(%.80q) = %q, but the CRD accepts it: %t", key, p, reason, want)
		}
		if want {
			accepted++
		} else {
			refused++
		}
	}
	if accepted < 1000 || refused < 1000 {
		t.Errorf("weak cases: %d accepted, %d refused", accepted, refused)
	}
}

// fileRecords are records of file paths that the agent of Loop ns/l1 used.
func fileRecords(targets ...string) []alerts.Record {
	recs := make([]alerts.Record, 0, len(targets))
	for _, target := range targets {
		recs = append(recs, alerts.Record{Loop: "l1", Namespace: "ns", Source: alerts.SourceKubeArmor, Target: target, Detail: "operation=File, pod=l1-sandbox"})
	}
	return recs
}

// TestSuggestLeavesOutRefusedFiles (T-174): one path that the CRD refuses made
// the cluster refuse the whole candidate. It is now a comment with the reason.
func TestSuggestLeavesOutRefusedFiles(t *testing.T) {
	long := "/" + strings.Repeat("l", 512)
	s := SuggestFromRecords(fileRecords("/etc/hosts", "/opt/my file", "/opt//x", "/opt/./x", "/opt/../x", "/opt/..", long, "/opt/my file"), "l1", "ns")
	if want := []string{"/etc/hosts"}; !slices.Equal(s.Files, want) {
		t.Errorf("files = %q, want %q", s.Files, want)
	}
	want := "  files:\n    - \"/etc/hosts\"\n" +
		"  # 6 file paths were observed but cannot be allowed (the AgentPolicy refuses them):\n" +
		"  #   \"/" + strings.Repeat("l", 199) + "\" (cut, 513 bytes): longer than 512 characters\n" +
		"  #   \"/opt/..\": has a . or .. segment\n" +
		"  #   \"/opt/../x\": has a . or .. segment\n" +
		"  #   \"/opt/./x\": has a . or .. segment\n" +
		"  #   \"/opt//x\": has //\n" +
		"  #   \"/opt/my file\": has a space\n"
	if got := RenderSuggestion(s, "p", "ns"); !strings.HasSuffix(got, want) {
		t.Errorf("candidate:\n%s\nwant the end:\n%s", got, want)
	}
}

// TestRefusedFilesDoNotTakeAPlace (T-174): only paths that can be allowed count
// for the 64 places of the list, and the overflow holds no refused path.
func TestRefusedFilesDoNotTakeAPlace(t *testing.T) {
	targets := make([]string, 0, suggestLimit+5)
	for i := range suggestLimit {
		targets = append(targets, fmt.Sprintf("/d%02d/x", i))
	}
	for range 5 { // the refused path is the most used one
		targets = append(targets, "/my file")
	}
	s := SuggestFromRecords(fileRecords(targets...), "l1", "ns")
	if len(s.Files) != suggestLimit || len(s.FilesOverflow) != 0 || !slices.Equal(s.FilesRejected, []string{"/my file"}) {
		t.Errorf("%d files, overflow %q, rejected %q", len(s.Files), s.FilesOverflow, s.FilesRejected)
	}
}

// TestRefusedFilesAndBusyDirs (T-174): a busy directory allows the paths under
// it, also one with a space. A path with ".." names another place, so it does not
// count as a child of the directory in front of the "..".
func TestRefusedFilesAndBusyDirs(t *testing.T) {
	s := SuggestFromRecords(fileRecords("/busy/1", "/busy/2", "/busy/3", "/busy/4", "/busy/5", "/busy/my file"), "l1", "ns")
	if !slices.Equal(s.Files, []string{"/busy/"}) || len(s.FilesRejected) != 0 {
		t.Errorf("files = %q, rejected = %q, want only /busy/", s.Files, s.FilesRejected)
	}
	in := []string{"/a/1", "/a/2", "/a/3", "/a/4", "/a/5"}
	s = SuggestFromRecords(fileRecords(append(slices.Clone(in), "/a/../etc/shadow")...), "l1", "ns")
	if !slices.Equal(s.Files, in) || !slices.Equal(s.FilesRejected, []string{"/a/../etc/shadow"}) {
		t.Errorf("files = %q, rejected = %q", s.Files, s.FilesRejected)
	}
}

// TestRefusedFilesCommentIsSafe (T-174): the comment has the limits of the
// relative paths, and a path cannot add a line to the policy.
func TestRefusedFilesCommentIsSafe(t *testing.T) {
	targets := make([]string, 0, 21)
	targets = append(targets, "/a \n    - \"/etc/shadow\"\nx", "/b \r\v", "/c "+strings.Repeat("c", 198))
	for i := range 18 {
		targets = append(targets, fmt.Sprintf("/d%02d/my file", i))
	}
	_, comment, _ := strings.Cut(RenderSuggestion(SuggestFromRecords(fileRecords(targets...), "l1", "ns"), "p", "ns"), "spec:\n")
	lines := strings.Split(strings.TrimSuffix(comment, "\n"), "\n")
	if want := 1 + 20 + 1; len(lines) != want {
		t.Errorf("%d comment lines, want %d:\n%s", len(lines), want, comment)
	}
	for _, line := range lines {
		if !strings.HasPrefix(line, "  # ") || len(line) > 300 || strings.ContainsAny(line, "\r\v") {
			t.Errorf("unsafe line %q", line)
		}
	}
	for _, want := range []string{"# 21 file paths", `#   "/a \n    - \"/etc/shadow\"\nx": has a space`, "(cut, 201 bytes): has a space", "#   and 1 more"} {
		if !strings.Contains(comment, want) {
			t.Errorf("the comment lacks %q:\n%s", want, comment)
		}
	}
}
