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
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// t135Lines is how many distinct lines the bound specs deliver (criteria 1, 2).
const t135Lines = 1_000_000

// t135Base is later than the cut-off of any attach in a spec, so a forward move
// empties the index as it does for live lines.
func t135Base() time.Time { return time.Now().Add(time.Hour).UTC().Truncate(time.Second) }

func t135Block(at time.Time, target string) string {
	return kubeArmorBlock(at, "Block", f62Sandbox, f62SandboxP, target)
}

// t135Full returns ten more distinct lines of one instant than the limit.
func t135Full(at time.Time) []string {
	const n = replayIndexMax + 10
	lines := make([]string, 0, n)
	for i := range n {
		lines = append(lines, t135Block(at, fmt.Sprintf("/full-%d", i)))
	}
	return lines
}

// waitFollows waits until the source was opened n times. The specs past the limit
// read thousands of lines per attach, which can take longer than waitFor allows
// on a busy machine or with -race.
func waitFollows(t *testing.T, src *scriptedSource, n int) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Minute); src.followCount() < n; time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: the source was opened %d times, want %d", src.followCount(), n)
		}
	}
}

// generatedSource streams n generated lines on the first attach and then keeps
// the stream open.
type generatedSource struct {
	n    int
	line func(i int) string
}

func (s *generatedSource) Follow(ctx context.Context, _, _, _ string, _ *time.Time) (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	go func() {
		for i := range s.n {
			if _, err := io.WriteString(pw, s.line(i)+"\n"); err != nil {
				return
			}
		}
		<-ctx.Done()
		_ = pw.CloseWithError(ctx.Err())
	}()
	return pr, nil
}

// TestReplayIndexIsBounded is T-135 criteria 1, 2 and 3 on the replay state,
// the only place where a follower remembers lines.
//
// Mutation (a): remove the replayIndexMax check in record -> "time stands
// still" fails with a peak of 1000000.
func TestReplayIndexIsBounded(t *testing.T) {
	const perInstant = 4
	clock := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	cutoff := clock.Add(cutoffMargin)
	for _, tc := range []struct {
		name string
		at   func(i int) time.Time
		// live is the largest size after the first clearing line.
		live int
		full bool
	}{
		// 1 ms per instant: 20000 lines come before the cut-off.
		{"time moves", func(i int) time.Time { return clock.Add(time.Duration(i/perInstant) * time.Millisecond) }, perInstant, false},
		{"time stands still", func(int) time.Time { return cutoff.Add(time.Second) }, replayIndexMax, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s replayState
			s.startAttach()
			s.lineRead(func() time.Time { return clock })
			live := 0
			for i := range t135Lines {
				if isNew, outcome := s.admit(fmt.Appendf(nil, "line %d", i), tc.at(i)); !isNew || outcome != outcomeNone {
					t.Fatalf("line %d: new = %v, outcome = %v, want a new line and no outcome", i, isNew, outcome)
				}
				if tc.at(i).After(cutoff) {
					live = max(live, len(s.accepted))
				}
			}
			if s.peak != replayIndexMax || live != tc.live || s.full != tc.full {
				t.Errorf("peak = %d, after the cut-off = %d, full = %v, want %d, %d and %v",
					s.peak, live, s.full, replayIndexMax, tc.live, tc.full)
			}
		})
	}
}

// TestReplayStateHeapAtTheLimit is T-135 criteria 3 and 4: at the limit, with
// lines of the largest size, one follower's state stays under 2 MiB. Keeping
// raw lines would take more than 1 GiB here.
func TestReplayStateHeapAtTheLimit(t *testing.T) {
	const limit = 2 << 20
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	at := t135Base()
	line := []byte(strings.Repeat("x", maxLineBytes-1))
	before := heap()
	s := &replayState{}
	s.startAttach()
	for i := range replayIndexMax + 1 {
		copy(line, fmt.Sprintf("%08d", i))
		s.admit(line, at)
	}
	used := int64(heap()) - int64(before)
	t.Logf("heap of one follower at %d remembered lines: %d bytes", len(s.accepted), used)
	if !s.full || used > limit {
		t.Errorf("full = %v, heap = %d bytes, want a full index of at most %d bytes", s.full, used, limit)
	}
	runtime.KeepAlive(line)
	runtime.KeepAlive(s)
}

// TestRelayCountIsExactWhileAttached is T-135 criterion 5: reaching the limit
// loses nothing while the stream stays attached. It delivers 20000 lines, four
// times the limit. COXSWAIN_T135_LINES=1000000 runs the size the criterion
// names, which takes minutes.
func TestRelayCountIsExactWhileAttached(t *testing.T) {
	lines := 20_000
	if v := os.Getenv("COXSWAIN_T135_LINES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			t.Fatalf("COXSWAIN_T135_LINES: %v", err)
		}
		lines = n
	}
	// "time moves" crosses the cut-off after about 5000 of its lines.
	base := time.Now().UTC()
	for _, tc := range []struct {
		name string
		step time.Duration
	}{{"time moves", time.Millisecond}, {"time stands still", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			holder := f62Fixture(t, &generatedSource{n: lines, line: func(i int) string {
				return t135Block(base.Add(time.Duration(i)*tc.step), fmt.Sprintf("/f%d", i))
			}})
			var s Snapshot
			for deadline := time.Now().Add(5 * time.Minute); s.Count < int64(lines) && time.Now().Before(deadline); {
				time.Sleep(10 * time.Millisecond)
				s, _ = holder.Snapshot(f62UID)
			}
			if s.Count != int64(lines) || s.Health != HealthHealthy {
				t.Errorf("holder = %+v, want an exact count of %d on a healthy stream", s, lines)
			}
		})
	}
}

// TestRelayAfterTheLimitNeverCountsTwice is T-135 criteria 6, 7 and 8. The
// first attach goes past the limit. Every re-attach returns the same lines and
// then one later line with an out-of-order line behind it.
//
// Mutation (c): let a re-attach accept lines that are not in the index after
// the limit was reached -> the lines past the limit are counted again.
func TestRelayAfterTheLimitNeverCountsTwice(t *testing.T) {
	base := t135Base()
	full := t135Full(base)
	later, late := t135Block(base.Add(2*time.Second), "/later"), t135Block(base.Add(-time.Second), "/late")
	src := &scriptedSource{attaches: []attachment{
		{lines: full},
		{lines: full}, {lines: full}, {lines: full},
		{lines: append(append([]string{}, full...), later, late)},
	}}
	relay := f62NewRelay(src)
	lg, logBuf := v1LogBuffer()
	relay.Log = lg
	holder, emitted := startEmitRelay(t, relay)

	waitFollows(t, src, 8)
	seen := map[string]int{}
	for _, line := range emitted() {
		seen[line]++
	}
	for line, n := range seen {
		if n != 1 {
			t.Fatalf("emitted %d times: %s", n, line)
		}
	}
	want := len(full) + 2
	s, _ := holder.Snapshot(f62UID)
	if len(seen) != want || s.Count != int64(want) {
		t.Errorf("emitted %d lines, count %d, want %d of each", len(seen), s.Count, want)
	}
	if s.Health != HealthGap || s.Reason != ReasonStreamGap {
		t.Errorf("health = %s %s, want Gap %s", s.Health, s.Reason, ReasonStreamGap)
	}
	// Criterion 8: one line per follower, at the default level, naming the pod.
	var limitLines []string
	for line := range strings.SplitSeq(logBuf.String(), "\n") {
		if strings.Contains(line, "reached its limit of remembered lines") {
			limitLines = append(limitLines, line)
		}
	}
	if len(limitLines) != 1 || !strings.Contains(limitLines[0], "kubearmor/agent-node-1") ||
		!strings.Contains(strings.ToLower(limitLines[0]), "info") {
		t.Errorf("limit log lines = %q, want one at info level that names the pod", limitLines)
	}
}

// TestRelayLimitStateEndsWhenTimeMoves is T-135 criterion 13: once a later line
// is accepted the index is complete again, so a re-attach is an ordinary resync.
//
// Mutation (d): do not reset full in record -> the re-attach reports a gap.
func TestRelayLimitStateEndsWhenTimeMoves(t *testing.T) {
	base := t135Base()
	full := t135Full(base)
	later, late := t135Block(base.Add(time.Second), "/later"), t135Block(base.Add(-time.Second), "/late")
	src := &scriptedSource{attaches: []attachment{
		{lines: append(append([]string{}, full...), later, late)},
		{lines: []string{later, late}},
	}}
	holder, emitted := startEmitRelay(t, f62NewRelay(src))
	waitFollows(t, src, reattachCycles+2)
	want := len(full) + 2
	s, _ := holder.Snapshot(f62UID)
	if n := len(emitted()); n != want || s.Count != int64(want) || s.Health != HealthHealthy {
		t.Errorf("emitted %d, holder = %+v, want an exact count of %d on a healthy stream", n, s, want)
	}
}

// TestRelayLimitGapDoesNotWait is T-135 criterion 14: after the limit, a
// re-read that ends before any later line has already reported the gap.
//
// Mutation (e): return outcomeNone for the skipped lines -> the stream stays
// Healthy although a skipped line may have been new.
func TestRelayLimitGapDoesNotWait(t *testing.T) {
	full := t135Full(t135Base())
	src := &scriptedSource{attaches: []attachment{{lines: full}}}
	holder := f62Fixture(t, src)
	waitFollows(t, src, reattachCycles+2)
	s, _ := holder.Snapshot(f62UID)
	if s.Count != int64(len(full)) || s.Health != HealthGap || s.Reason != ReasonStreamGap {
		t.Errorf("holder = %+v, want count %d and Gap %s", s, len(full), ReasonStreamGap)
	}
}

// TestRelayResyncKeepsLinesBetweenEqualTimes is T-135 criterion 9: the anchor,
// an older line, then a line identical to the anchor. The re-read ends its
// filter at the first of the two, so the older line must still be in the index.
//
// Mutation (b): empty the index on an equal time too -> the older line is
// counted again.
func TestRelayResyncKeepsLinesBetweenEqualTimes(t *testing.T) {
	base := t135Base()
	anchor, older := t135Block(base, "/anchor"), t135Block(base.Add(-time.Second), "/older")
	src := &scriptedSource{attaches: []attachment{{lines: []string{anchor, older, anchor}}}}
	holder, emitted := startEmitRelay(t, f62NewRelay(src))
	waitFollows(t, src, reattachCycles+2)
	s, _ := holder.Snapshot(f62UID)
	if n := len(emitted()); n != 3 || s.Count != 3 || s.Health != HealthHealthy {
		t.Errorf("emitted %d, holder = %+v, want the 3 lines of the first attach once each", n, s)
	}
}

// t135PreTail are the lines a first attach accepts (older, anchor) and the forms
// of a line from before its tail, all relative to base.
func t135PreTail(base time.Time) (older, anchor string, forms []struct {
	name, pre string
	want      int64
}) {
	older, anchor = t135Block(base, "/older"), t135Block(base.Add(time.Second), "/anchor")
	forms = []struct {
		name, pre string
		want      int64
	}{
		{"identical to the anchor", anchor, 2},
		{"same time as the anchor", t135Block(base.Add(time.Second), "/pre"), 3},
		{"later than the anchor", t135Block(base.Add(2*time.Second), "/pre"), 3},
	}
	return older, anchor, forms
}

// t135EachOnce fails unless every emitted line is emitted once and both the
// audit trail and the count hold want lines.
func t135EachOnce(t *testing.T, holder *Holder, emitted []string, want int64) {
	t.Helper()
	seen := map[string]bool{}
	for _, line := range emitted {
		if seen[line] {
			t.Errorf("emitted twice: %s", line)
		}
		seen[line] = true
	}
	if s, _ := holder.Snapshot(f62UID); int64(len(emitted)) != want || s.Count != want {
		t.Errorf("emitted %d lines, count %d, want %d of each", len(emitted), s.Count, want)
	}
}

// TestRelayLineFromBeforeTheTail is T-135 criterion 15: the re-reads return a
// line that the first attach did not read, because it reads a tail only. That
// line ends the filter in front of lines that were accepted.
//
// Mutation (f): empty the index without the cut-off -> /older is counted again.
func TestRelayLineFromBeforeTheTail(t *testing.T) {
	clock := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	older, anchor, forms := t135PreTail(clock.Add(-3 * time.Second))
	for _, tc := range forms {
		t.Run(tc.name, func(t *testing.T) {
			src := &scriptedSource{attaches: []attachment{
				{lines: []string{older, anchor}},
				{lines: []string{tc.pre, older, anchor}},
			}}
			relay := f62NewRelay(src)
			relay.now = func() time.Time { return clock }
			holder, emitted := startEmitRelay(t, relay)
			waitFollows(t, src, reattachCycles+2)
			t135EachOnce(t, holder, emitted(), tc.want)
		})
	}
}

// TestRelayLatestTailAttachSetsTheCutoff is T-135 criterion 16: the first attach
// reads only noise, so the second one reads a new tail, a minute later.
//
// Mutation (h): let only the first tail attach set the cut-off -> /older is
// counted again.
func TestRelayLatestTailAttachSetsTheCutoff(t *testing.T) {
	first := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	second := first.Add(time.Minute)
	older, anchor, forms := t135PreTail(second.Add(-3 * time.Second))
	for _, tc := range forms {
		t.Run(tc.name, func(t *testing.T) {
			src := &scriptedSource{attaches: []attachment{
				{lines: []string{"starting up"}},
				{lines: []string{older, anchor}},
				{lines: []string{tc.pre, older, anchor}},
			}}
			relay := f62NewRelay(src)
			relay.now = func() time.Time {
				if src.followCount() < 2 {
					return first
				}
				return second
			}
			holder, emitted := startEmitRelay(t, relay)
			waitFollows(t, src, reattachCycles+3)
			t135EachOnce(t, holder, emitted(), tc.want)
		})
	}
}

// TestRelayCarefulReattachUsesTheCutoff is T-135 criterion 17: the limit is
// reached before the cut-off, and the re-read starts with a line from before the
// tail that is later than the latest accepted time.
//
// Mutation (g): end the careful re-attach at any later line -> the lines past
// the limit are counted again.
func TestRelayCarefulReattachUsesTheCutoff(t *testing.T) {
	clock := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	full := t135Full(clock)
	pre := t135Block(clock.Add(time.Second), "/pre")
	src := &scriptedSource{attaches: []attachment{
		{lines: full},
		{lines: append([]string{pre}, full...)},
	}}
	relay := f62NewRelay(src)
	relay.now = func() time.Time { return clock }
	holder, emitted := startEmitRelay(t, relay)
	waitFollows(t, src, reattachCycles+2)
	t135EachOnce(t, holder, emitted(), int64(len(full)))
	if s, _ := holder.Snapshot(f62UID); s.Health != HealthGap || s.Reason != ReasonStreamGap {
		t.Errorf("health = %s %s, want Gap %s", s.Health, s.Reason, ReasonStreamGap)
	}
}
