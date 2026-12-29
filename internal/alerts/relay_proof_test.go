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

package alerts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// proofPod is the name of the sandbox pod of the fixture's Loop.
const proofPod = f62LoopName + "-sandbox"

// The lines of testdata/kubearmor-enforcement-proof.jsonl. They are copied byte
// for byte from the KubeArmor logs of the T-172 kind runs: the last one is from
// .samples/t172/kind/run1/kubearmor.jsonl, the others from
// .samples/t172/kind/kubearmor.jsonl.
const (
	proofStart         = iota // refused start, from the enforcer
	proofStartMonitor         // the same, from the monitor
	proofStartIDInName        // the container ID is in the field for its name
	proofStartAsFile          // refused start that the files list refused
	proofStartAsFile2         // the same, under the name of the proof file
	proofOpen                 // refused open, from the enforcer
	proofOpenMonitor          // the same, from the monitor
	proofFalseName            // nproc, started with the name of the proof file
	proofFalseName2           // the same in another pod
	proofLearnMode            // open that learn mode allowed
	proofLines
)

// realProofLines returns the real lines. The pods of that run were no Loops, so
// each line gets the name of the fixture's sandbox pod; nothing else changes.
func realProofLines(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "kubearmor-enforcement-proof.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != proofLines {
		t.Fatalf("testdata has %d lines, want %d", len(lines), proofLines)
	}
	for i, line := range lines {
		var rec struct{ PodName, NamespaceName string }
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		line = proofReplace(t, line, `"podName":"`+rec.PodName+`"`, `"podName":"`+proofPod+`"`)
		lines[i] = proofReplace(t, line, `"namespaceName":"`+rec.NamespaceName+`"`, `"namespaceName":"`+f62Sandbox+`"`)
	}
	return lines
}

// proofReplace changes one field of a line.
func proofReplace(t *testing.T, line, old, next string) string {
	t.Helper()
	if n := strings.Count(line, old); n != 1 {
		t.Fatalf("%q is %d times in the line, want once: %s", old, n, line)
	}
	return strings.Replace(line, old, next, 1)
}

// proofRelay follows src for a Loop with a sandbox pod and a verify pod.
func proofRelay(src Source) *Relay {
	relay := f62NewRelay(src)
	loop := [2]string{f62LoopNS, f62LoopName}
	relay.Attributor = &fakeAttributor{
		pods: map[string][2]string{
			f62Sandbox + "/" + proofPod:      loop,
			f62Sandbox + "/l1-verify-1-x":    loop,
			f62Sandbox + "/" + f62SandboxP:   loop,
			f62Sandbox + "/other-l1-sandbox": loop,
		},
		uids: map[string]types.UID{f62LoopNS + "/" + f62LoopName: f62UID},
	}
	return relay
}

// proofTargets returns the targets of the audit lines.
func proofTargets(t *testing.T, emitted []string) []string {
	t.Helper()
	targets := make([]string, 0, len(emitted))
	for _, line := range emitted {
		var rec Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		targets = append(targets, rec.Target)
	}
	return targets
}

// proofEnd is a refusal of the agent, after the lines of a spec. When it is
// counted, the relay has read them all.
func proofEnd() string {
	return kubeArmorBlock(time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC), "Block", f62Sandbox, proofPod, "/end")
}

// TestRelayDropsTheEnforcementProof (ADR-0017): the refusals of the runner's own
// check reach neither the count, nor the learn summary, nor the audit log that
// cox policy suggest reads.
func TestRelayDropsTheEnforcementProof(t *testing.T) {
	lines := realProofLines(t)
	src := &scriptedSource{attaches: []attachment{{lines: append(lines[:proofFalseName:proofFalseName],
		kubeArmorFileLine(time.Date(2026, 12, 28, 23, 0, 0, 0, time.UTC), "/data/model.bin"), proofEnd())}}}
	holder, emitted := startEmitRelay(t, proofRelay(src))
	waitFor(t, "the last line", func() bool { return slices.Contains(proofTargets(t, emitted()), "/end") })

	if got := proofTargets(t, emitted()); !slices.Equal(got, []string{"/data/model.bin", "/end"}) {
		t.Errorf("audit log has %q, want only the agent's own lines", got)
	}
	if s, _ := holder.Snapshot(f62UID); s.Count != 1 || s.LatestTarget != "/end" || s.Health != HealthHealthy {
		t.Errorf("holder = %+v, want a healthy count of 1, for /end", s)
	}
	recs, _, _ := holder.LearnSummary(f62UID)
	if len(recs) != 1 || recs[0].Target != "/data/model.bin" {
		t.Errorf("learn summary = %+v, want only /data/model.bin", recs)
	}
}

// TestRelayKeepsWhatIsNotTheProof: a line that misses one condition of ADR-0017 is
// logged, and counted if it is a block. Each case is a real line with one change at
// most, apart from its pod name.
func TestRelayKeepsWhatIsNotTheProof(t *testing.T) {
	const resource, process = `"resource":"/coxswain-proof/exec"`, `"processName":"/coxswain-proof/exec"`
	for _, tc := range []struct {
		name      string
		line      int
		old, next string
		blocks    int64 // how many blocks the line adds to the count
	}{
		{"a program with a false name", proofFalseName, "", "", 1},
		{"a program with a false name, other pod", proofFalseName2, "", "", 1},
		{"learn mode allowed it", proofLearnMode, "", "", 0},
		{"start, other action", proofStart, `"action":"Block"`, `"action":"Audit"`, 0},
		{"open, other action", proofOpen, `"action":"Block"`, `"action":"Allow"`, 0},
		{"other process", proofStart, process, `"processName":"/usr/bin/nproc"`, 1},
		{"no process", proofStart, process, `"processName":""`, 1},
		{"verify pod of the Loop", proofStart, `"podName":"l1-sandbox"`, `"podName":"l1-verify-1-x"`, 1},
		{"pod name that ends like the sandbox", proofOpen, `"podName":"l1-sandbox"`, `"podName":"other-l1-sandbox"`, 1},
		{"pod of no Loop", proofStart, `"podName":"l1-sandbox"`, `"podName":"l2-sandbox"`, 0},
		{"start with an argument", proofStart, resource, `"resource":"/coxswain-proof/exec x"`, 1},
		{"start, longer path", proofStart, resource, `"resource":"/coxswain-proof/exec2"`, 1},
		{"start of the other file", proofStart, resource, `"resource":"/coxswain-proof/file"`, 1},
		{"start as a file, longer path", proofStartAsFile, resource, `"resource":"/coxswain-proof/exec/x"`, 1},
		{"start as a file, path in another directory", proofStartAsFile, resource, `"resource":"/tmp/coxswain-proof/exec"`, 1},
		{"open of the directory", proofOpen, `"resource":"/coxswain-proof/file"`, `"resource":"/coxswain-proof"`, 1},
		{"open, longer path", proofOpen, `"resource":"/coxswain-proof/file"`, `"resource":"/coxswain-proof/file2"`, 1},
		{"other operation", proofStart, `"operation":"Process"`, `"operation":"Network"`, 1},
		{"no resource, the path is only the source", proofOpen,
			`"source":"/usr/bin/python3.13 /t172/proof.py files 60","operation":"File","resource":"/coxswain-proof/file"`,
			`"source":"/coxswain-proof/file","operation":"File","resource":""`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := realProofLines(t)[tc.line]
			if tc.old != "" {
				line = proofReplace(t, line, tc.old, tc.next)
			}
			src := &scriptedSource{attaches: []attachment{{lines: []string{line, proofEnd()}}}}
			holder, emitted := startEmitRelay(t, proofRelay(src))
			waitFor(t, "the last line", func() bool { return slices.Contains(proofTargets(t, emitted()), "/end") })

			if got := proofTargets(t, emitted()); len(got) != 2 {
				t.Errorf("audit log has %q, want the line and /end", got)
			}
			if s, _ := holder.Snapshot(f62UID); s.Count != tc.blocks+1 {
				t.Errorf("count = %d, want %d", s.Count, tc.blocks+1)
			}
		})
	}
}

// TestRelayDroppedProofIsTheAnchor (ADR-0016): the last line before a break is a
// dropped one. The re-read starts with it, so there is no gap.
func TestRelayDroppedProofIsTheAnchor(t *testing.T) {
	proof := realProofLines(t)[proofStart]
	al, ok := ParseLine([]byte(proof))
	if !ok {
		t.Fatal("the real line did not parse")
	}
	before := kubeArmorBlock(al.Time.Add(-time.Second), "Block", f62Sandbox, proofPod, "/before")
	after := kubeArmorBlock(al.Time.Add(time.Second), "Block", f62Sandbox, proofPod, "/after")
	src := &scriptedSource{attaches: []attachment{
		{lines: []string{before, proof}},
		{lines: []string{proof, after}},
	}}
	relay := proofRelay(src)
	lg, logs := v1LogBuffer()
	relay.Log = lg
	holder, emitted := startEmitRelay(t, relay)
	waitReattachCycles(t, src)

	if got := proofTargets(t, emitted()); !slices.Equal(got, []string{"/before", "/after"}) {
		t.Errorf("audit log has %q, want /before and /after once each", got)
	}
	if s, _ := holder.Snapshot(f62UID); s.Count != 2 || s.Health != HealthHealthy {
		t.Errorf("holder = %+v, want a healthy count of 2", s)
	}
	if got := logs.String(); !strings.Contains(got, "resynced at the last accepted line") || strings.Contains(got, "re-attach gap") {
		t.Errorf("want a resync and no gap:\n%s", got)
	}
}

// TestRelayDroppedProofShowsThatTheStreamWorks: a Loop whose only refusals are the
// check has a known count of 0, because the engine did send lines.
func TestRelayDroppedProofShowsThatTheStreamWorks(t *testing.T) {
	src := &scriptedSource{attaches: []attachment{{lines: realProofLines(t)[:proofFalseName]}}}
	holder := startTestRelay(t, proofRelay(src))
	waitFor(t, "a healthy Loop", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Health == HealthHealthy
	})
	waitReattachCycles(t, src)
	if s, _ := holder.Snapshot(f62UID); s.Count != 0 || s.Health != HealthHealthy {
		t.Errorf("holder = %+v, want a healthy count of 0", s)
	}
}
