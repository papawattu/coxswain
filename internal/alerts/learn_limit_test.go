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
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"k8s.io/apimachinery/pkg/types"
)

// The limits of docs/specs/learn-summary-size.md (T-136). The agent chooses the
// text in a record, so a limit on the number of records does not limit memory.

const (
	testMiB       = 1 << 20
	testLoopLimit = 8 * testMiB
	testAllLimit  = 24 * testMiB
)

// learnConnect is an egress connect record with a distinct target of size bytes.
func learnConnect(loop string, i, size int) Record {
	id := fmt.Sprintf("h%07d", i)
	const port = ":443"
	return Record{
		Time: "2026-12-27T10:00:00.123456789Z", Loop: loop, Namespace: "ns", Iteration: "1",
		Source: SourceEgress, Action: "connect", Verdict: "blocked",
		Target: id + strings.Repeat("a", size-len(id)-len(port)) + port,
		Detail: "reason=host-not-allowed, policy=0123456789abcdef",
	}
}

// learnText is the text that the summary's records hold: a lower bound of its
// memory that does not use the holder's own count.
func learnText(recs []Record) int {
	n := 0
	for _, r := range recs {
		n += len(r.Time) + len(r.Target)
	}
	return n
}

// TestLearnSummaryOneLoopIsLimitedInBytes is criterion 3.
//
// Mutation (b): no limit per Loop -> the summary keeps up to the total limit and this fails.
func TestLearnSummaryOneLoopIsLimitedInBytes(t *testing.T) {
	const sent = 20000
	h := NewHolder()
	uid := types.UID("one")
	for i := range sent {
		h.addLearn(uid, learnConnect("l1", i, 4096))
	}
	recs, dropped, ok := h.LearnSummary(uid)
	if !ok || len(recs) == 0 {
		t.Fatalf("summary = %d records (ok=%v), want the records that fit", len(recs), ok)
	}
	if got := learnText(recs); got > testLoopLimit {
		t.Errorf("the records hold %d bytes of text, want at most %d", got, testLoopLimit)
	}
	if int64(len(recs))+dropped != sent {
		t.Errorf("kept %d + dropped %d, want the %d records sent", len(recs), dropped, sent)
	}

	// A record that is already in the full summary still counts.
	again := learnConnect("l1", 0, 4096)
	again.Time = "2026-12-27T11:00:00Z"
	h.addLearn(uid, again)
	after, droppedAfter, _ := h.LearnSummary(uid)
	if droppedAfter != dropped || len(after) != len(recs) {
		t.Errorf("a known record changed the summary: %d records, %d dropped", len(after), droppedAfter)
	}
	for _, r := range after {
		if r.Target == again.Target && (r.Count != 2 || r.Time != again.Time) {
			t.Errorf("known record: Count %d Time %s, want 2 and %s", r.Count, r.Time, again.Time)
		}
	}
}

// TestLearnSummaryAllLoopsAreLimitedInBytes is criterion 4.
//
// Mutation (c): no total limit -> ten Loops keep 80 MiB and this fails.
// Mutation (d): Forget does not give the share back -> the late Loop gets
// nothing and this fails.
func TestLearnSummaryAllLoopsAreLimitedInBytes(t *testing.T) {
	const loops, each = 10, 2500
	h := NewHolder()
	uid := func(l int) types.UID { return types.UID(fmt.Sprintf("uid-%d", l)) }
	total := func() int {
		n := 0
		for l := range loops + 1 {
			recs, _, _ := h.LearnSummary(uid(l))
			n += learnText(recs)
		}
		return n
	}
	for l := range loops {
		for i := range each {
			h.addLearn(uid(l), learnConnect("l", i, 4096))
		}
	}
	if got := total(); got > testAllLimit || got < testAllLimit/2 {
		t.Fatalf("all Loops hold %d bytes of text, want at most %d and most of it used", got, testAllLimit)
	}

	first, _, _ := h.LearnSummary(uid(0))
	h.Forget(uid(0))
	for i := range each {
		h.addLearn(uid(loops), learnConnect("late", i, 4096))
	}
	late, _, _ := h.LearnSummary(uid(loops))
	if len(late) < len(first)-1 {
		t.Errorf("the late Loop holds %d records, want the share of %d that the deleted Loop gave back", len(late), len(first))
	}
	if got := total(); got > testAllLimit {
		t.Errorf("all Loops hold %d bytes of text after the delete, want at most %d", got, testAllLimit)
	}
}

// TestLearnSummaryKeepsOrdinaryRecords is criterion 7: 20,000 records with
// ordinary targets are all kept.
func TestLearnSummaryKeepsOrdinaryRecords(t *testing.T) {
	h := NewHolder()
	for i := range learnSummaryMax {
		h.addLearn("u", learnConnect("l1", i, 40))
	}
	recs, dropped, _ := h.LearnSummary("u")
	if len(recs) != learnSummaryMax || dropped != 0 {
		t.Errorf("kept %d, dropped %d, want all %d kept", len(recs), dropped, learnSummaryMax)
	}
}

// longHostLine is the audit line of an egress proxy that refused a target for
// its length. The proxy cut the target to 300 bytes.
func longHostLine(at time.Time, target string) string {
	return fmt.Sprintf(`{"time":%q,"loop":%q,"namespace":%q,"source":"egress-proxy","action":"connect","target":%q,"verdict":"blocked","detail":"reason=host-too-long, policy=abc"}`,
		at.UTC().Format(time.RFC3339Nano), f62LoopName, f62LoopNS, target)
}

// TestRelayKeepsRefusedLongHostsOutOfTheSummary is criterion 16.
//
// Mutation (i): host-too-long records enter the summary -> this fails.
func TestRelayKeepsRefusedLongHostsOutOfTheSummary(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const cut = "...[cut]"
	other := strings.Replace(longHostLine(base.Add(3*time.Second), "other.example:443"), "host-too-long", "host-not-allowed", 1)
	src := &scriptedSource{attaches: []attachment{{lines: []string{
		longHostLine(base.Add(time.Second), strings.Repeat("a", 300-len(cut))+cut),
		longHostLine(base.Add(2*time.Second), "short.example:"+strings.Repeat("4", 300-len(cut)-14)+cut),
		other,
	}}}}
	holder := startTestRelay(t, f62NewRelay(src))

	waitFor(t, "three blocked records", func() bool {
		snap, _ := holder.Snapshot(f62UID)
		return snap.Count == 3
	})
	waitFor(t, "the record of the ordinary host", func() bool {
		recs, _, _ := holder.LearnSummary(f62UID)
		return len(recs) > 0 && slicesHasTarget(recs, "other.example:443")
	})
	recs, dropped, _ := holder.LearnSummary(f62UID)
	if len(recs) != 1 || dropped != 0 {
		t.Errorf("summary = %d records, %d dropped, want only the ordinary host", len(recs), dropped)
	}
}

func slicesHasTarget(recs []Record, target string) bool {
	for _, r := range recs {
		if r.Target == target {
			return true
		}
	}
	return false
}

// TestLearnSummaryBytesMatchTheHeap is criterion 6: the holder's count is not
// below the memory that a summary really takes, and not far above it.
func TestLearnSummaryBytesMatchTheHeap(t *testing.T) {
	heap := func() uint64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	for _, size := range []int{40, 253, 4096} {
		h := NewHolder()
		before := heap()
		for i := range learnSummaryMax {
			h.addLearn("u", learnConnect("l1", i, size))
		}
		used := int(heap() - before)
		s := h.learn["u"]
		t.Logf("%d-byte targets: %d records kept, %d dropped, counted %d bytes, heap %d bytes (count/heap %.2f)",
			size, len(s.recs), s.dropped, s.bytes, used, float64(s.bytes)/float64(used))
		if s.bytes < used {
			t.Errorf("%d-byte targets: counted %d bytes, want at least the %d bytes of heap", size, s.bytes, used)
		}
		if s.bytes > used*3/2 {
			t.Errorf("%d-byte targets: counted %d bytes, more than 1.5 times the %d bytes of heap", size, s.bytes, used)
		}
		if h.learnBytes != s.bytes {
			t.Errorf("the total is %d bytes, want the one summary's %d", h.learnBytes, s.bytes)
		}
		runtime.KeepAlive(h)
	}
}

// TestLearnSummaryDistinctDetailsCount: the detail is shared between records,
// so a new detail must count. A known record keeps its first detail.
func TestLearnSummaryDistinctDetailsCount(t *testing.T) {
	h := NewHolder()
	for i := range 4000 {
		rec := learnConnect("l1", i, 40)
		rec.Detail = fmt.Sprintf("reason=x, %d%s", i, strings.Repeat("d", 4096))
		h.addLearn("u", rec)
	}
	recs, dropped, _ := h.LearnSummary("u")
	if dropped == 0 || len(recs)*4096 > testLoopLimit {
		t.Errorf("kept %d records with 4 KiB details, dropped %d, want at most %d bytes", len(recs), dropped, testLoopLimit)
	}
	before := h.learnBytes
	again := learnConnect("l1", 0, 40)
	again.Detail = "reason=x, " + strings.Repeat("e", testMiB)
	h.addLearn("u", again)
	recs, _, _ = h.LearnSummary("u")
	for _, r := range recs {
		if len(r.Detail) > 5000 {
			t.Errorf("a known record took a detail of %d bytes", len(r.Detail))
		}
	}
	if h.learnBytes != before {
		t.Errorf("a known record changed the count from %d to %d bytes", before, h.learnBytes)
	}
}

// TestLearnModeDecidesWhatIsKept covers decisions 5 and 7 in the holder.
//
// Mutation (f): a stopped Loop still collects -> this fails.
func TestLearnModeDecidesWhatIsKept(t *testing.T) {
	const uid = types.UID("u")
	h := NewHolder()
	kept := func() int {
		recs, _, _ := h.LearnSummary(uid)
		return len(recs)
	}
	add := func(i int) { h.addLearn(uid, learnConnect("l1", i, 40)) }

	add(1)
	if kept() != 1 {
		t.Fatal("a record that arrives before the mode is known must be kept")
	}
	h.SetLearnMode(uid, LearnCollect)
	add(2)
	if kept() != 2 {
		t.Fatalf("learn mode keeps %d records, want the 2 that arrived", kept())
	}
	for _, mode := range []LearnMode{LearnStopped, LearnDeleted} {
		h.SetLearnMode(uid, mode)
		add(3)
		if kept() != 0 || h.learnBytes != 0 {
			t.Errorf("mode %d keeps %d records and %d bytes, want none", mode, kept(), h.learnBytes)
		}
		h.SetLearnMode(uid, LearnCollect)
		add(4)
		if kept() != 1 {
			t.Errorf("collecting again after mode %d keeps %d records, want 1", mode, kept())
		}
	}
}

// TestLearnHolderForgetsDeletedLoops: a deleted Loop leaves nothing behind.
func TestLearnHolderForgetsDeletedLoops(t *testing.T) {
	h := NewHolder()
	h.SetLearnMode("gone", LearnDeleted)
	h.SetLearnMode("stopped", LearnStopped)
	h.SetLearnMode("other", LearnCollect)
	if _, ok := h.learn["gone"]; !ok {
		t.Fatal("a deleted Loop must be remembered while late records can arrive")
	}
	old := time.Now().Add(-learnDeletedFor - time.Second)
	h.learn["gone"].deletedAt = old
	h.learn["stopped"].deletedAt = old
	h.SetLearnMode("other", LearnCollect)
	if _, ok := h.learn["gone"]; ok {
		t.Error("the deleted Loop is still in the holder")
	}
	if _, ok := h.learn["stopped"]; !ok {
		t.Error("the stopped Loop still exists, so the holder must keep its mode")
	}
}

// TestLearnSummaryWithoutRoomSaysSo: when the other Loops fill the total limit,
// a Loop without any record still reports its dropped records.
func TestLearnSummaryWithoutRoomSaysSo(t *testing.T) {
	h := NewHolder()
	h.learnBytes = learnTotalMaxBytes
	h.addLearn("u", learnConnect("l1", 1, 40))
	recs, dropped, ok := h.LearnSummary("u")
	if !ok || len(recs) != 0 || dropped != 1 {
		t.Errorf("records %d, dropped %d, ok %v, want 0, 1, true", len(recs), dropped, ok)
	}
}

// TestRelayLogsALearnLimitOnce is criterion 10. The logger has verbosity 0, the
// operator's default.
func TestRelayLogsALearnLimitOnce(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	lines := make([]string, 0, 3)
	for i := range 3 {
		line := longHostLine(base.Add(time.Duration(i+1)*time.Second), fmt.Sprintf("h%d.example:443", i))
		lines = append(lines, strings.Replace(line, "host-too-long", "host-not-allowed", 1))
	}
	relay := f62NewRelay(&scriptedSource{attaches: []attachment{{lines: lines}}})
	var mu sync.Mutex
	var logged []string
	relay.Log = funcr.New(func(_, args string) {
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(args, "Learn summary reached a limit") {
			logged = append(logged, args)
		}
	}, funcr.Options{Verbosity: 0})
	relay.Holder.learnBytes = learnTotalMaxBytes
	holder := startTestRelay(t, relay)

	waitFor(t, "three dropped records", func() bool {
		_, dropped, _ := holder.LearnSummary(f62UID)
		return dropped == 3
	})
	mu.Lock()
	defer mu.Unlock()
	if len(logged) != 1 {
		t.Fatalf("the limit was logged %d times, want once: %v", len(logged), logged)
	}
	for _, want := range []string{f62LoopName, f62LoopNS, "24 MiB for all Loops together"} {
		if !strings.Contains(logged[0], want) {
			t.Errorf("the log line does not name %q: %s", want, logged[0])
		}
	}
}

// TestCompareLearnFollowsLearnKey: the order without key strings is the order
// of the keys, so a saved summary keeps its order.
func TestCompareLearnFollowsLearnKey(t *testing.T) {
	recs := make([]Record, 0, 2*3*4*4)
	for _, source := range []string{SourceEgress, SourceKubeArmor} {
		for _, action := range []string{"", "connect", "connect2"} {
			for _, detail := range []string{"", "operation=File", "operation=File, pod=p", "operation=Process, pod=p"} {
				for _, target := range []string{"/a", "/a/b", "/a b", "/é"} {
					recs = append(recs, Record{Source: source, Action: action, Detail: detail, Target: target})
				}
			}
		}
	}
	for _, a := range recs {
		for _, b := range recs {
			if got, want := CompareLearn(&a, &b), strings.Compare(LearnKey(a), LearnKey(b)); got != want {
				t.Fatalf("CompareLearn(%+v, %+v) = %d, the keys compare %d", a, b, got, want)
			}
		}
	}
}
