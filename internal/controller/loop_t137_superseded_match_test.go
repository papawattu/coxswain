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

package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"
)

// t137UID8 is the uid8 of the delivering Loop in every T-137 case.
const t137UID8 = "aaaabbbb"

// TestDeliverPushScriptSupersededMatch (T-137): a delivery closes only the
// open PRs of earlier Loops with its own name. Their branch is exactly
// <prefix><loop-name>-<8 lowercase hex>. Every other open PR stays open, and
// no log line, termination line or PR text calls it superseded.
//
// Mutations: put back the old startswith match, and "another Loop's name
// extends this one" and "another Loop's name ends in 8 hex" fail. Put back
// only the bare-name match, and "this Loop's name ends in 8 hex" fails.
func TestDeliverPushScriptSupersededMatch(t *testing.T) {
	const githubRepo = "https://github.com/samples/gocli.git"
	r := &LoopReconciler{CNIProber: testCNIProber()}
	credsDir := t.TempDir()
	mustWriteFile(t, filepath.Join(credsDir, workspaceCredsUsernameKey), []byte("samples"))
	mustWriteFile(t, filepath.Join(credsDir, workspaceCredsPasswordKey), []byte("s3cret-pw"))

	cases := []struct {
		name     string
		loopName string
		closed   []string // the branches of the open PRs the push must close
		open     []string // the branches of the open PRs that must stay open
	}{
		{
			name:     "another Loop's name extends this one",
			loopName: "x",
			open:     []string{"x-2-5bcd63e7", "x-y-5bcd63e7", "x2-5bcd63e7"},
		},
		{
			name:     "an earlier Loop of the same name",
			loopName: "x",
			closed:   []string{"x-5bcd63e7", "x-01234567"},
			open:     []string{"x"},
		},
		{
			name:     "another Loop's name ends in 8 hex",
			loopName: "x",
			open:     []string{"x-5bcd63e7-cccc0000"},
		},
		{
			name:     "this Loop's name ends in 8 hex",
			loopName: "x-5bcd63e7",
			closed:   []string{"x-5bcd63e7-cccc0000"},
			open:     []string{"x-5bcd63e7"},
		},
		{
			name:     "almost the shape",
			loopName: "x",
			open:     []string{"x-5bcd63e", "x-5bcd63e70", "x-5BCD63E7", "x-5bcd63eg", "x-5bcd63e7/fix", "x_5bcd63e7", "x-"},
		},
		{
			name:     "a special character in the name matches only itself",
			loopName: "x.y",
			closed:   []string{"x.y-5bcd63e7"},
			open:     []string{"xzy-5bcd63e7", "x.y-2-5bcd63e7"},
		},
	}
	deliveries := []struct {
		name        string
		repo        string
		prefix      string // spec.delivery.branchPrefix; empty is the default
		otherPrefix string // a prefix that a pattern would confuse with it
	}{
		{name: "gitea, default prefix", repo: testGiteaExampleRepoURL, otherPrefix: "bot/"},
		{name: "gitea, custom prefix", repo: testGiteaExampleRepoURL, prefix: "team.a/bot-", otherPrefix: "team-a/bot-"},
		{name: "github, default prefix", repo: githubRepo, otherPrefix: "bot/"},
	}
	for _, d := range deliveries {
		for _, tc := range cases {
			t.Run(d.name+"/"+tc.name, func(t *testing.T) {
				scratch, verifySHA := t104GitFixtures(t)
				loop := t104Loop(verifySHA)
				loop.Name = tc.loopName
				loop.UID = types.UID(t137UID8 + "-1111-4222-8333-444455556666")
				loop.Spec.Workspace.Repo = d.repo
				loop.Spec.Delivery.BranchPrefix = d.prefix
				prefix := deliverBranchPrefix(loop)
				branch := deliverBranchName(prefix, loop.Name, string(loop.UID))

				var refs, wantPatched []string
				for _, b := range tc.closed {
					refs = append(refs, prefix+b)
					wantPatched = append(wantPatched, fmt.Sprintf("/repos/samples/gocli/pulls/%d", 100+len(refs)))
				}
				for _, b := range tc.open {
					refs = append(refs, prefix+b)
				}
				refs = append(refs, d.otherPrefix+tc.loopName+"-5bcd63e7")
				var prs []map[string]any
				for i, ref := range refs {
					n := 101 + i
					prs = append(prs, map[string]any{
						"number": n, "state": "open",
						"html_url": fmt.Sprintf("http://gitea.example:3000/samples/gocli/pulls/%d", n),
						"head":     map[string]any{"ref": ref},
					})
				}
				list, err := json.Marshal(prs)
				if err != nil {
					t.Fatal(err)
				}

				apiBase, calls := newFakeCarryoverAPI(t, string(list), 0, "", 0)
				termFile := filepath.Join(t.TempDir(), "termination-log")
				out, err := t104Run(t, r, loop, verifySHA, branch, scratch, credsDir, apiBase, termFile)
				if err != nil {
					t.Fatalf("push failed; want 0. err: %v, output: %s", err, out)
				}

				var patched []string
				for _, c := range *calls {
					if c.method == http.MethodPatch {
						patched = append(patched, c.path)
					}
				}
				if !slices.Equal(patched, wantPatched) {
					t.Errorf("closed PRs = %v; want %v. The open PRs, from 101: %v", patched, wantPatched, refs)
				}
				termBytes, err := os.ReadFile(termFile)
				if err != nil {
					t.Fatalf("read the termination log: %v", err)
				}
				term := string(termBytes)
				posts, postBody := t104PostBodies(*calls)
				if posts != 1 {
					t.Fatalf("the push must create exactly one PR; POSTs: %d", posts)
				}
				for i, ref := range refs {
					n := 101 + i
					want := i < len(tc.closed)
					if got := strings.Contains(out, fmt.Sprintf("superseded PR %d ", n)); got != want {
						t.Errorf("the log calls PR %d (%s) superseded: %v; want %v. output: %s", n, ref, got, want, out)
					}
					if got := strings.Contains(postBody, fmt.Sprintf("supersedes #%d,", n)); got != want {
						t.Errorf("the PR text calls PR %d (%s) superseded: %v; want %v", n, ref, got, want)
					}
				}
				// The operator records one Event per number on this line.
				var nums []string
				for i := range tc.closed {
					nums = append(nums, fmt.Sprint(101+i))
				}
				if want := "superseded=" + strings.Join(nums, ",") + "\n"; !strings.Contains(term, want) {
					t.Errorf("termination log = %q; want the line %q", term, want)
				}
			})
		}
	}
}
