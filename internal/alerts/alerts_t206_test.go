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

// T-206 criterion 4: KubeArmor writes an AlertThreshold SystemEvent when it
// reaches its alert threshold and DROPS further alerts for a while. The record
// is not a block, but it says the stream below it is incomplete: any count for
// that workload is a lower bound, and a 0 cannot be published as a
// trustworthy zero.
//
// The parse test consumes the engine's REAL output: testdata is copied byte
// for byte from the KubeArmor v1.7.5 agent log of the T-173 run 5-dns1
// (.samples/t173/5-dns1/ka-pfj5j.log.gz, the line with
// "operation":"AlertThreshold","MaxAlertsPerSec":10,"DroppingAlertsInterval":30).

import (
	"os"
	"testing"

	"k8s.io/apimachinery/pkg/types"
)

func TestParseAlertThresholdRecord(t *testing.T) {
	raw, err := os.ReadFile("testdata/kubearmor-alert-threshold.json")
	if err != nil {
		t.Fatalf("read testdata: %v", err)
	}
	al, ok := ParseLine(raw)
	if !ok {
		t.Fatalf("the real AlertThreshold record did not parse: %s", raw)
	}
	if !al.AlertThreshold {
		t.Errorf("AlertThreshold = false, want true for operation=AlertThreshold")
	}
	if al.Blocked {
		t.Errorf("an AlertThreshold record is not a block, got Blocked=true")
	}
	if al.Operation != "AlertThreshold" {
		t.Errorf("Operation = %q, want AlertThreshold", al.Operation)
	}
	if al.MaxAlertsPerSec != 10 {
		t.Errorf("MaxAlertsPerSec = %d, want 10 (the record's own value)", al.MaxAlertsPerSec)
	}
	if al.DroppingAlertsInterval != 30 {
		t.Errorf("DroppingAlertsInterval = %d, want 30 (the record's own value)", al.DroppingAlertsInterval)
	}
	// The record names the sandbox workload, so the relay can attribute it
	// like any other engine line.
	if al.Namespace != "t173blk" || al.Pod != "blk-sandbox" {
		t.Errorf("workload = %s/%s, want t173blk/blk-sandbox", al.Namespace, al.Pod)
	}
	if al.Source != SourceKubeArmor {
		t.Errorf("Source = %q, want %q", al.Source, SourceKubeArmor)
	}
	if al.Time.IsZero() {
		t.Errorf("Time is zero: the record's own timestamp must be kept")
	}
}

func TestParseNormalBlockDoesNotSetAlertThreshold(t *testing.T) {
	// A real Block record from the engine (the ADR-0017 proof refusal) must
	// NOT carry the threshold flag: the flag means "KubeArmor dropped alerts",
	// never "a block happened".
	raw, err := os.ReadFile("testdata/kubearmor-enforcement-proof.jsonl")
	if err != nil {
		t.Fatalf("read testdata: %v", err)
	}
	line := firstLine(t, raw)
	al, ok := ParseLine(line)
	if !ok {
		t.Fatalf("the real Block record did not parse: %s", line)
	}
	if !al.Blocked {
		t.Fatalf("control failed: the proof record should be Blocked")
	}
	if al.AlertThreshold {
		t.Errorf("AlertThreshold = true on a plain Block record; the flag must only come from an AlertThreshold record")
	}
}

func TestHolderAlertThresholdMarksSnapshot(t *testing.T) {
	raw, err := os.ReadFile("testdata/kubearmor-alert-threshold.json")
	if err != nil {
		t.Fatalf("read testdata: %v", err)
	}
	al, ok := ParseLine(raw)
	if !ok {
		t.Fatalf("the real AlertThreshold record did not parse")
	}
	h := NewHolder()
	uid := types.UID("t206-uid")
	h.observe(uid, al)
	snap, found := h.Snapshot(uid)
	if !found {
		t.Fatalf("observing an attributed AlertThreshold record left no snapshot")
	}
	if !snap.AlertThreshold {
		t.Errorf("Snapshot.AlertThreshold = false after observing an AlertThreshold record")
	}
	if snap.MaxAlertsPerSec != 10 || snap.DroppingAlertsInterval != 30 {
		t.Errorf("threshold values = %d/%d, want 10/30", snap.MaxAlertsPerSec, snap.DroppingAlertsInterval)
	}
	if snap.Count != 0 {
		t.Errorf("Count = %d: an AlertThreshold record is not a block and must not add to the count", snap.Count)
	}
}

func firstLine(t *testing.T, raw []byte) []byte {
	t.Helper()
	for i := range len(raw) {
		if raw[i] == '\n' {
			return raw[:i]
		}
	}
	return raw
}
