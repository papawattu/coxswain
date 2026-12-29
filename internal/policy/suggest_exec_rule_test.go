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
	"slices"
	"strings"
	"testing"

	"github.com/papawattu/coxswain/internal/alerts"
)

// execRecords are records of commands that the agent of Loop ns/l1 ran.
func execRecords(targets ...string) []alerts.Record {
	recs := make([]alerts.Record, 0, len(targets))
	for _, target := range targets {
		recs = append(recs, alerts.Record{Loop: "l1", Namespace: "ns", Source: alerts.SourceKubeArmor, Target: target, Detail: "operation=Process, pod=l1-sandbox"})
	}
	return recs
}

// TestSuggestLeavesOutRefusedExec (T-186): one exec path over the length limit
// made the cluster refuse the whole candidate. It is now a comment with the
// reason, like the other refused paths.
func TestSuggestLeavesOutRefusedExec(t *testing.T) {
	limit := loadCRDList(t, "exec").Items.MaxLength
	longest := "/" + strings.Repeat("a", limit-1)
	tooLong := "/" + strings.Repeat("l", limit)
	s := SuggestFromRecords(execRecords("/bin/sh -c x", longest, tooLong+" -v", "/opt/../x", "/opt//x", "/opt/a=b", "/tmp/x", "/workspace/a.test"), "l1", "ns")
	if want := []string{longest, "/bin/sh"}; !slices.Equal(s.Exec, want) {
		t.Errorf("exec = %.60q, want %.60q", s.Exec, want)
	}
	want := "  # 6 exec paths were observed but cannot be allowed (the AgentPolicy refuses them):\n" +
		"  #   \"/" + strings.Repeat("l", 199) + fmt.Sprintf("\" (cut, %d bytes): longer than %d characters\n", limit+1, limit) +
		"  #   \"/opt/../x\": has a . or .. segment\n" +
		"  #   \"/opt//x\": has //\n" +
		"  #   \"/opt/a=b\": has a character that an exec path must not have\n" +
		"  #   \"/tmp/x\": is under /tmp, where the agent can write\n" +
		"  #   \"/workspace/a.test\": is under /workspace, where the agent can write\n"
	if got := RenderSuggestion(s, "p", "ns"); !strings.HasSuffix(got, want) {
		t.Errorf("candidate:\n%s\nwant the end:\n%s", got, want)
	}
}
