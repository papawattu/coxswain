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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"k8s.io/apimachinery/pkg/types"
)

// scriptedSource answers Follow from a script: the Nth attach returns the Nth
// attachment (the last one repeats). It records the since argument of every
// attach, which is what the gap spec asserts on.
type scriptedSource struct {
	mu       sync.Mutex
	attaches []attachment
	follows  int
	since    []*time.Time
}

type attachment struct {
	lines []string
	err   error
	// gate, when non-nil, is waited on (with ctx) before the attach returns
	// its reader or error, so the test can hold a reattach open.
	gate chan struct{}
}

func (s *scriptedSource) Follow(ctx context.Context, _, _, _ string, since *time.Time) (io.ReadCloser, error) {
	s.mu.Lock()
	idx := s.follows
	s.follows++
	s.since = append(s.since, since)
	s.mu.Unlock()
	if idx >= len(s.attaches) {
		idx = len(s.attaches) - 1
	}
	a := s.attaches[idx]
	if a.gate != nil {
		select {
		case <-a.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if a.err != nil {
		return nil, a.err
	}
	var b strings.Builder
	for _, line := range a.lines {
		b.WriteString(line)
		b.WriteString("\n")
	}
	return io.NopCloser(strings.NewReader(b.String())), nil
}

func (s *scriptedSource) followCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.follows
}

func (s *scriptedSource) sinceAt(i int) *time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.since) {
		return nil
	}
	return s.since[i]
}

// fixedDiscoverer returns a fixed peer list.
type fixedDiscoverer struct {
	mu    sync.Mutex
	peers []Peer
	err   error
}

func (d *fixedDiscoverer) Discover(context.Context) ([]Peer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.peers, d.err
}

func (d *fixedDiscoverer) setPeers(peers ...Peer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.peers = peers
}

// setResult sets the list and the error of the next passes in one step. A partial
// list with an error is the shape PodDiscoverer returns when one source's List
// fails (R1). With two calls a pass between them would see a state that no
// PodDiscoverer returns: a partial list without an error (T-196).
func (d *fixedDiscoverer) setResult(err error, peers ...Peer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.peers, d.err = peers, err
}

// blockingSource feeds one batch per attach and then holds the stream open until
// the ctx is done. Each attach is therefore visible as exactly one Follow call:
// a follower that was pruned and restarted shows up as a second attach (and, with
// since = nil, re-reads its batch), while an untouched follower does not.
type blockingSource struct {
	mu      sync.Mutex
	follows int
	batch   []string
}

func (s *blockingSource) Follow(ctx context.Context, _, _, _ string, _ *time.Time) (io.ReadCloser, error) {
	s.mu.Lock()
	s.follows++
	batch := append([]string{}, s.batch...)
	s.mu.Unlock()
	pr, pw := io.Pipe()
	go func() {
		for _, line := range batch {
			if _, err := pw.Write([]byte(line + "\n")); err != nil {
				return
			}
		}
		<-ctx.Done()
		_ = pw.CloseWithError(ctx.Err())
	}()
	return pr, nil
}

func (s *blockingSource) followCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.follows
}

// perPodSource is a test-only source keyed by pod: each pod's stream feeds its
// own lines ("" = none) and then blocks until the ctx is done, like
// blockingSource. It lets a spec where one peer has no line at all coexist
// with a peer that has one. A pod with a gate channel holds the FOLLOW ITSELF
// back until the test closes the gate: Follow does not return (does not create
// the pipe) while the gate is open, so the gate holds the relay's ATTACH for
// that peer, not just its lines — the relay cannot even reach attachedNow —
// and a spec can order when one peer's attach happens relative to the others.
// Once the gate opens, the lines are written as normal.
type perPodSource struct {
	mu    sync.Mutex
	lines map[string][]string
	gate  map[string]chan struct{}
}

func (s *perPodSource) Follow(ctx context.Context, namespace, pod, _ string, _ *time.Time) (io.ReadCloser, error) {
	s.mu.Lock()
	batch := append([]string{}, s.lines[namespace+"/"+pod]...)
	var g chan struct{}
	if s.gate != nil {
		g = s.gate[namespace+"/"+pod]
	}
	s.mu.Unlock()
	if g != nil {
		// Block the attach itself (before the pipe is created), not just the
		// lines: until the gate opens the relay's Follow never returns, so its
		// attachedNow for this peer cannot run.
		select {
		case <-g:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	pr, pw := io.Pipe()
	go func() {
		for _, line := range batch {
			if _, err := pw.Write([]byte(line + "\n")); err != nil {
				return
			}
		}
		<-ctx.Done()
		_ = pw.CloseWithError(ctx.Err())
	}()
	return pr, nil
}

// fakeAttributor maps pods to Loops and Loops to UIDs.
type fakeAttributor struct {
	pods   map[string][2]string // "ns/pod" -> {loopNS, loopName}
	uids   map[string]types.UID // "ns/name" -> uid
	noPods bool
}

func (a *fakeAttributor) PodLoop(_ context.Context, namespace, pod string) (string, string, bool) {
	if a.noPods {
		return "", "", false
	}
	v, ok := a.pods[namespace+"/"+pod]
	if !ok {
		return "", "", false
	}
	return v[0], v[1], true
}

func (a *fakeAttributor) LoopUID(_ context.Context, namespace, name string) (types.UID, bool) {
	uid, ok := a.uids[namespace+"/"+name]
	return uid, ok
}

// kubeArmorBlock builds an engine alert line for the sandbox pod ns/pod.
func kubeArmorBlock(at time.Time, verdict, namespace, pod, resource string) string {
	return `{"UpdatedTime":"` + at.UTC().Format(time.RFC3339Nano) + `","Operation":"Network",` +
		`"NamespaceName":"` + namespace + `","PodName":"` + pod + `","ContainerName":"agent",` +
		`"Action":"` + verdict + `","Resource":"` + resource + `","PolicyName":"p"}`
}

func startTestRelay(t *testing.T, relay *Relay) *Holder {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := relay.Start(ctx); err != nil {
			t.Errorf("relay.Start: %v", err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return relay.Holder
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

const (
	f62LoopNS   = "ns1"
	f62LoopName = "l1"
	f62Sandbox  = "sb"
	f62SandboxP = "agent-pod"
)

func f62NewRelay(src Source) *Relay {
	return &Relay{
		Source: src,
		Discoverer: &fixedDiscoverer{peers: []Peer{
			{Namespace: "kubearmor", Pod: "agent-node-1", Kind: PeerEngine, Source: SourceKubeArmor},
			{Namespace: f62Sandbox, Pod: f62SandboxP, Kind: PeerWorkload},
		}},
		Attributor: &fakeAttributor{
			pods: map[string][2]string{
				f62Sandbox + "/" + f62SandboxP: {f62LoopNS, f62LoopName},
			},
			uids: map[string]types.UID{f62LoopNS + "/" + f62LoopName: f62UID},
		},
		Holder:   NewHolder(),
		Interval: time.Hour, // discovery runs once; the streams do the work
		Retry:    5 * time.Millisecond,
	}
}

// f62UID is the count key every fixture uses.
const f62UID = types.UID("uid-l1")

func f62Fixture(t *testing.T, src Source) *Holder {
	t.Helper()
	return startTestRelay(t, f62NewRelay(src))
}

// TestRelayCountsBlockedAlerts is F62 spec 1: two blocked alerts (plus an
// allowed one, which must not count) give count 2 and a healthy stream with the
// latest BLOCKED target (I241: an allowed event never names the latest
// target).
//
// Mutation: drop the status write / the observe call → no count.
func TestRelayCountsBlockedAlerts(t *testing.T) {
	base := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	src := &scriptedSource{attaches: []attachment{{lines: []string{
		kubeArmorBlock(base.Add(1*time.Second), "Block", f62Sandbox, f62SandboxP, "/etc/passwd"),
		kubeArmorBlock(base.Add(2*time.Second), "Allow", f62Sandbox, f62SandboxP, "api.example.com:443"),
		kubeArmorBlock(base.Add(3*time.Second), "Block", f62Sandbox, f62SandboxP, "/root/.ssh/id_ed25519"),
	}}}}
	holder := f62Fixture(t, src)

	var snap Snapshot
	waitFor(t, "a healthy count of 2", func() bool {
		s, ok := holder.Snapshot(f62UID)
		if !ok || s.Health != HealthHealthy || s.Count != 2 {
			return false
		}
		snap = s
		return true
	})
	if snap.LatestTarget != "/root/.ssh/id_ed25519" {
		t.Errorf("latest target = %q, want the last blocked alert's target", snap.LatestTarget)
	}
	if snap.LatestAt.IsZero() {
		t.Errorf("latest alert time must be recorded")
	}
}

// TestHolderLatestTargetIsTheLatestBlock is I241: the "latest target" in the
// PolicyBlocked condition is the latest BLOCKED alert, not the latest alert of
// any kind. Run 12 named an allowed file event ("/tmp/termination.log") as the
// latest target of two blocked proxy connects, because observe updated
// LatestTarget for allowed lines too.
//
// Mutation: move the LatestTarget/LatestAt assignments back outside the
// Blocked branch → the allowed target wins.
func TestHolderLatestTargetIsTheLatestBlock(t *testing.T) {
	h := NewHolder()
	base := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	h.observe(f62UID, Alert{
		Time:    base,
		Action:  "connect",
		Blocked: true,
		Target:  "proxy.golang.org:443",
		Source:  SourceEgress,
	})
	h.observe(f62UID, Alert{
		Time:   base.Add(1 * time.Second),
		Action: "Allow",
		Target: "/tmp/termination.log",
		Source: SourceKubeArmor,
	})
	h.observe(f62UID, Alert{
		Time:   base.Add(2 * time.Second),
		Action: "Allow",
		Target: "/tmp/termination.log",
		Source: SourceKubeArmor,
	})

	snap, ok := h.Snapshot(f62UID)
	if !ok {
		t.Fatalf("no snapshot for the Loop")
	}
	if snap.Count != 1 {
		t.Errorf("count = %d, want 1 (only the blocked alert counts)", snap.Count)
	}
	if snap.LatestTarget != "proxy.golang.org:443" {
		t.Errorf("latest target = %q, want the blocked alert's target (an allowed event never updates it)", snap.LatestTarget)
	}
	if !snap.LatestAt.Equal(base) {
		t.Errorf("latest at = %s, want the blocked alert's time %s",
			snap.LatestAt, base)
	}
}

// TestRelayUnavailableWhenTheStreamNeverAttaches is F62 spec 2: a source that
// errors before any attach is UNKNOWN, never 0 (the I32 defect this replaces).
//
// Mutation: treat an outage as 0 → Unknown becomes a zero count.
func TestRelayUnavailableWhenTheStreamNeverAttaches(t *testing.T) {
	src := &scriptedSource{attaches: []attachment{{err: errors.New("forbidden: pods/log is not granted")}}}
	holder := f62Fixture(t, src)

	var snap Snapshot
	waitFor(t, "an unavailable stream", func() bool {
		s, ok := holder.Snapshot(f62UID)
		if !ok || s.Health != HealthUnavailable {
			return false
		}
		snap = s
		return true
	})
	if snap.Reason != ReasonStreamUnavailable {
		t.Errorf("reason = %q, want %q", snap.Reason, ReasonStreamUnavailable)
	}
	if snap.Count != 0 {
		t.Errorf("count = %d; an unavailable stream may not publish a number at all (the controller writes nil)", snap.Count)
	}
}

// TestRelayGapAfterReattach is F62 spec 3: the stream ends, the re-attach feeds
// sinceTime = the last accepted alert, and a first line LATER than that is a
// gap — Unknown, not a smaller number.
//
// Mutation: keep the last count on a gap → Health stays Healthy.
func TestRelayGapAfterReattach(t *testing.T) {
	base := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	first := kubeArmorBlock(base.Add(time.Second), "Block", f62Sandbox, f62SandboxP, "/a")
	second := kubeArmorBlock(base.Add(30*time.Second), "Block", f62Sandbox, f62SandboxP, "/b")
	src := &scriptedSource{attaches: []attachment{
		{lines: []string{first}},
		{lines: []string{second}},
	}}
	holder := f62Fixture(t, src)

	waitFor(t, "a gap after the re-attach", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Health == HealthGap && s.Reason == ReasonStreamGap
	})
	waitFor(t, "a second attach", func() bool { return src.followCount() >= 2 })
	if since := src.sinceAt(1); since == nil || !since.Equal(base.Add(time.Second)) {
		t.Errorf("the re-attach must pass sinceTime = the last accepted alert (%s), got %v",
			base.Add(time.Second), since)
	}
}

// lockedLogBuffer serializes the zap core's writes with the test's reads.
type lockedLogBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLogBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLogBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *lockedLogBuffer) Sync() error { return nil }

// v1LogBuffer returns a logr.Logger whose V(1) lines land in its buffer
// (ADR-0016 AC3: the re-attach outcome line is V(1)).
func v1LogBuffer() (logr.Logger, *lockedLogBuffer) {
	buf := &lockedLogBuffer{}
	core := zapcore.NewCore(
		zapcore.NewConsoleEncoder(zap.NewDevelopmentEncoderConfig()),
		buf,
		zap.NewAtomicLevelAt(zapcore.DebugLevel),
	)
	return zapr.NewLogger(zap.New(core)), buf
}

// TestRelayResyncOnReattachWithAnchor is ADR-0016 AC1 / spec (a): attach 1
// accepts lines up to the anchor L; the stream ends; attach 2's re-read
// contains L followed by new Block lines. The re-read containing the last
// accepted line proves the disconnect window was covered: the anchor is
// skipped (not counted twice), the gap is NOT latched, and the new lines are
// counted — the count is provable (Healthy) with NO restart.
//
// Pre-fix (the T-65 finding): the first non-replayed line of ANY re-attach
// trips degraded(HealthGap) regardless of whether the re-read covered the
// boundary, so today this spec sees HealthGap.
//
// Mutation (T-67 AC4): disable the anchor check (always treat the re-attach
// as a gap) -> this spec FAILS (the node stays Unknown).
func TestRelayResyncOnReattachWithAnchor(t *testing.T) {
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	t1, t2, t3 := base.Add(time.Second), base.Add(2*time.Second), base.Add(3*time.Second)
	a := kubeArmorBlock(t1, "Block", f62Sandbox, f62SandboxP, "/a")
	anchor := kubeArmorBlock(t2, "Block", f62Sandbox, f62SandboxP, "/b")
	c := kubeArmorBlock(t3, "Block", f62Sandbox, f62SandboxP, "/c")
	src := &scriptedSource{attaches: []attachment{
		{lines: []string{a, anchor}},
		{lines: []string{anchor, c}},
	}}
	holder := f62Fixture(t, src)

	waitFor(t, "a resynced, provable count of 3", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Count == 3 && s.Health == HealthHealthy
	})
	if since := src.sinceAt(1); since == nil || !since.Equal(t2) {
		t.Errorf("re-attach since = %v, want the anchor's time %v", since, t2)
	}
}

// TestRelayReattachResyncLogsOutcomeLine is ADR-0016 AC3: a re-attach whose
// re-read contains the anchor logs ONE V(1) line naming the outcome —
// "resynced at the last accepted line" — and never the gap line.
func TestRelayReattachResyncLogsOutcomeLine(t *testing.T) {
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	t1, t2, t3 := base.Add(time.Second), base.Add(2*time.Second), base.Add(3*time.Second)
	a := kubeArmorBlock(t1, "Block", f62Sandbox, f62SandboxP, "/a")
	anchor := kubeArmorBlock(t2, "Block", f62Sandbox, f62SandboxP, "/b")
	c := kubeArmorBlock(t3, "Block", f62Sandbox, f62SandboxP, "/c")
	src := &scriptedSource{attaches: []attachment{
		{lines: []string{a, anchor}},
		{lines: []string{anchor, c}},
	}}
	relay := f62NewRelay(src)
	lg, buf := v1LogBuffer()
	relay.Log = lg
	holder := startTestRelay(t, relay)

	waitFor(t, "the resync outcome line at V(1)", func() bool {
		return strings.Contains(buf.String(), "resynced at the last accepted line")
	})
	if got := buf.String(); strings.Contains(got, "gap: last accepted line not present in the re-read") {
		t.Errorf("a resynced re-attach must not log the gap outcome:\n%s", got)
	}
	waitFor(t, "a healthy count of 3", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Count == 3 && s.Health == HealthHealthy
	})
}

// TestRelayReattachGapLogsOutcomeLine is ADR-0016 AC3 (no-anchor half): a
// re-attach whose re-read does NOT contain the anchor (truncated) logs the
// gap outcome line when its first non-replayed line arrives, and never the
// resync line. The health stays Unknown (ReasonStreamGap) — the existing
// TestRelayGapAfterReattach pins the health, this spec pins the LOG.
//
// T-85: the third attach is held open until the test ends. scriptedSource
// repeats its last attachment, so without the hold a third attach re-reads
// c — by then the last accepted line — and correctly logs a resync, which
// raced the assertion below (16/300 FAIL under CPU load, every failure at
// followCount 3). The spec waits for that held third attach, so the second
// (gap) attach has fully ended before the log is checked.
func TestRelayReattachGapLogsOutcomeLine(t *testing.T) {
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	t1, t2, t3 := base.Add(time.Second), base.Add(2*time.Second), base.Add(3*time.Second)
	a := kubeArmorBlock(t1, "Block", f62Sandbox, f62SandboxP, "/a")
	anchor := kubeArmorBlock(t2, "Block", f62Sandbox, f62SandboxP, "/b")
	c := kubeArmorBlock(t3, "Block", f62Sandbox, f62SandboxP, "/c")
	src := &scriptedSource{attaches: []attachment{
		{lines: []string{a, anchor}},
		{lines: []string{c}},
		{gate: make(chan struct{})}, // never closed: held until ctx ends
	}}
	relay := f62NewRelay(src)
	lg, buf := v1LogBuffer()
	relay.Log = lg
	_ = startTestRelay(t, relay)

	waitFor(t, "the gap outcome line at V(1)", func() bool {
		return strings.Contains(buf.String(), "gap: last accepted line not present in the re-read")
	})
	waitFor(t, "the held third attach (the gap attach has ended)", func() bool {
		return src.followCount() >= 3
	})
	if got := buf.String(); strings.Contains(got, "resynced at the last accepted line") {
		t.Errorf("a gap re-attach must not log the resync outcome:\n%s", got)
	}
}

// TestRelayReattachCleanEOFLogsGapOutcome is ADR-0016 AC3 (the T-65 case): a
// re-attach whose re-read holds only already-replayed lines and then ends
// with a CLEAN EOF (no new line, no error — the 14.5h diagnosis had to rely
// on the ABSENCE of log lines) still logs the one V(1) outcome line, at
// stream end: the anchor was not present in the re-read. No new line arrived,
// so no degraded call fires and the health is unchanged (behaviour
// unchanged — only the log line is new).
func TestRelayReattachCleanEOFLogsGapOutcome(t *testing.T) {
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	t1, t2 := base.Add(time.Second), base.Add(2*time.Second)
	a := kubeArmorBlock(t1, "Block", f62Sandbox, f62SandboxP, "/a")
	anchor := kubeArmorBlock(t2, "Block", f62Sandbox, f62SandboxP, "/b")
	src := &scriptedSource{attaches: []attachment{
		{lines: []string{a, anchor}},
		{lines: []string{a}}, // replay only, then a clean EOF
	}}
	relay := f62NewRelay(src)
	lg, buf := v1LogBuffer()
	relay.Log = lg
	holder := startTestRelay(t, relay)

	waitFor(t, "the gap outcome line logged at the clean EOF", func() bool {
		return strings.Contains(buf.String(), "gap: last accepted line not present in the re-read")
	})
	if got := buf.String(); strings.Contains(got, "resynced at the last accepted line") {
		t.Errorf("the anchor was not in the re-read; the resync outcome must not be logged:\n%s", got)
	}
	// Behaviour unchanged: with no new line there is nothing to degrade on.
	waitFor(t, "the unchanged healthy count of 2", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Count == 2 && s.Health == HealthHealthy
	})
}

// TestRelayReplayedLineIsNotCountedTwice is F62 spec 6's second half: sinceTime
// is inclusive, so the line at the boundary comes back on a RE-attach — a
// replayed Block must not count twice.
//
// D118: mid-attach the relay keeps every line (KubeArmor timestamps are not
// monotonic), so the replay the spec means is the re-read after the stream
// ends, modelled as two scripted attaches: the first delivers the Allow (t1)
// and then the Block (t2, the max), the second re-reads the Block at the
// boundary and ends. The replayed Block is skipped, so the count is 1.
//
// (I243: the spec the review flagged re-read the Allow line, which never
// changes the count, so it passed with the replay filter disabled. Re-reading
// the BLOCK line is what the mutation below can see.)
//
// Mutation: disable the replay filter (make the three replay continues no-ops)
// → the count is 2.
func TestRelayReplayedLineIsNotCountedTwice(t *testing.T) {
	base := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	allow := kubeArmorBlock(base.Add(time.Second), "Allow", f62Sandbox, f62SandboxP, "api")
	block := kubeArmorBlock(base.Add(2*time.Second), "Block", f62Sandbox, f62SandboxP, "/a")
	src := &scriptedSource{attaches: []attachment{{lines: []string{allow, block}}, {lines: []string{block}}}}
	holder := f62Fixture(t, src)

	waitFor(t, "a count of 1", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Count == 1 && s.Health == HealthHealthy
	})
	// Give the (single) stream time to finish before asserting it stayed at 1.
	time.Sleep(20 * time.Millisecond)
	if s, _ := holder.Snapshot(f62UID); s.Count != 1 {
		t.Errorf("count = %d after a replayed Block line, want 1", s.Count)
	}
}

// TestRelayBoundaryDedupIgnoresEarlierLines is I242: only a line at the max
// instant can become the anchor. A line strictly
// earlier than the max (out of order, D118) is not a replay candidate, and a
// NEW line at the boundary instant is a new alert, not a replay.
//
// Attach 1 delivers Block X at t2 and then an earlier Allow at t1 (out of
// order); attach 2 delivers a DIFFERENT Block Y at t2 (same instant, new
// text). X is counted once, Y is a new alert at the boundary instant:
// Count == 2. Per the D118 gap rule, the re-attach's first non-replayed line
// also trips a gap (Unknown) — this spec pins the count, not the health.
func TestRelayBoundaryDedupIgnoresEarlierLines(t *testing.T) {
	base := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	t1, t2 := base.Add(time.Second), base.Add(2*time.Second)
	blockX := kubeArmorBlock(t2, "Block", f62Sandbox, f62SandboxP, "/a")
	allow1 := kubeArmorBlock(t1, "Allow", f62Sandbox, f62SandboxP, "api")
	blockY := kubeArmorBlock(t2, "Block", f62Sandbox, f62SandboxP, "/b")
	src := &scriptedSource{attaches: []attachment{{lines: []string{blockX, allow1}}, {lines: []string{blockY}}}}
	holder := f62Fixture(t, src)

	waitFor(t, "a count of 2 (X once, Y a new alert at the boundary instant)", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Count == 2
	})
	snap, ok := holder.Snapshot(f62UID)
	if !ok {
		t.Fatalf("no snapshot for the Loop")
	}
	// I242: the earlier Allow line does not move the re-attach point back.
	if since := src.sinceAt(1); since == nil || !since.Equal(t2) {
		t.Errorf("re-attach since = %v, want the max instant %v", since, t2)
	}
	// D118 keeps the gap rule: the re-attach's first line is not a replay, so
	// the first NON-REPLAYED line trips the gap (Unknown, never a smaller
	// number). The count still stands at 2 (X once, Y once).
	if snap.Health != HealthGap || snap.Reason != ReasonStreamGap {
		t.Errorf("health = %s (%s), want the gap (the first non-replayed line of a re-attach is a gap)", snap.Health, snap.Reason)
	}
}

// TestRelayUnattributedAlertIsCountedNotGuessed is F62 spec 5: an alert for a
// pod without the operator's Loop label is never attributed by namespace, and
// it is visible as unattributed.
//
// Mutation: attribute by namespace → some Loop gets a count it did not earn.
//
// D117 (R50 I232): the alert's timestamp must be at the relay's own start or
// later, otherwise it is a REPLAYED line and is not counted — the new spec
// TestRelayReplayedUnattributedLineIsNotCounted covers that boundary.
func TestRelayUnattributedAlertIsCountedNotGuessed(t *testing.T) {
	// D117 (R50 I232): a line OLDER than the relay's own start is not counted
	// (the new spec TestRelayReplayedUnattributedLineIsNotCounted covers that
	// boundary), so the alert's timestamp is safely after the start.
	src := &scriptedSource{attaches: []attachment{{lines: []string{
		kubeArmorBlock(time.Now().Add(time.Second), "Block", "some-other-ns", "unlabelled-pod", "/etc/shadow"),
	}}}}
	relay := f62NewRelay(src)
	relay.Attributor = &fakeAttributor{noPods: true}
	holder := startTestRelay(t, relay)

	waitFor(t, "an unattributed alert", func() bool { return holder.Unattributed() == 1 })
	if _, ok := holder.Snapshot(f62UID); ok {
		t.Errorf("an unattributed alert must not create a count for a Loop")
	}
}

// TestRelayReplayedUnattributedLineIsNotCounted is D117 (R50 I232): the
// first attach re-reads recent engine lines, and a replayed unattributable
// line OLDER than the relay's own start is still emitted to the audit trail
// but not counted as unattributed; one line newer than the start is counted.
//
// Mutation: count every unattributed line → the count is 2, not 1.
func TestRelayReplayedUnattributedLineIsNotCounted(t *testing.T) {
	// Both lines are captured BEFORE the relay starts (its startedAt is the
	// time.Now() in Start, after this), so the replayed line is unambiguously
	// OLDER than the relay and the fresh line at or after it. A RE-attach
	// replays the first line from the fresh one's timestamp (a replayed line,
	// dropped, not counted) and re-delivers the fresh line (newer: counted).
	lines := []string{
		kubeArmorBlock(time.Now().Add(-time.Hour), "Block", "some-other-ns", "unlabelled-pod", "/etc/shadow"),
		kubeArmorBlock(time.Now().Add(time.Hour), "Block", "some-other-ns", "unlabelled-pod", "/etc/shadow"),
	}
	src := &scriptedSource{attaches: []attachment{{lines: lines}}}
	relay := f62NewRelay(src)
	relay.Attributor = &fakeAttributor{noPods: true}
	var buf bytes.Buffer
	var mu sync.Mutex
	relay.Emit = &lockedWriter{w: &buf, mu: &mu}
	holder := startTestRelay(t, relay)

	waitFor(t, "both audit lines", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(buf.String(), "\n") >= 2
	})
	if n := holder.Unattributed(); n != 1 {
		t.Fatalf("unattributed = %d, want exactly 1 (the replayed pre-start line is not counted)", n)
	}
}

// TestRelayEmitsOneEnvelopeLinePerAlert is F63 spec 8: exactly one Q4 line per
// alert, every key present, iteration joined and non-empty, and the allowed
// alert says so.
//
// Mutation: omit iteration (or leave it empty) → the assertion fails.
func TestRelayEmitsOneEnvelopeLinePerAlert(t *testing.T) {
	base := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	src := &scriptedSource{attaches: []attachment{{lines: []string{
		kubeArmorBlock(base.Add(time.Second), "Block", f62Sandbox, f62SandboxP, "/a"),
		kubeArmorBlock(base.Add(2*time.Second), "Allow", f62Sandbox, f62SandboxP, "api"),
	}}}}
	relay := f62NewRelay(src)
	var buf bytes.Buffer
	var mu sync.Mutex
	relay.Emit = &lockedWriter{w: &buf, mu: &mu}
	relay.Iteration = func(namespace, name string) string {
		if namespace != f62LoopNS || name != f62LoopName {
			t.Errorf("iteration joined for %s/%s, want %s/%s", namespace, name, f62LoopNS, f62LoopName)
		}
		return "7"
	}
	startTestRelay(t, relay)

	waitFor(t, "two audit lines", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(buf.String(), "\n") >= 2
	})
	mu.Lock()
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	mu.Unlock()
	if len(lines) != 2 {
		t.Fatalf("got %d lines for 2 alerts, want exactly one line each: %v", len(lines), lines)
	}
	verdicts := make([]string, 0, len(lines))
	for _, line := range lines {
		var rec map[string]string
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line is not a JSON object: %v (%s)", err, line)
		}
		for _, key := range []string{"time", "loop", "namespace", "iteration", "source", "action", "target", "verdict", "detail"} {
			if _, ok := rec[key]; !ok {
				t.Errorf("the Q4 envelope is missing %q: %s", key, line)
			}
		}
		if rec["iteration"] != "7" {
			t.Errorf("iteration = %q, want the joined status value 7: %s", rec["iteration"], line)
		}
		if rec["loop"] != f62LoopName || rec["namespace"] != f62LoopNS {
			t.Errorf("loop/namespace = %s/%s, want %s/%s", rec["namespace"], rec["loop"], f62LoopNS, f62LoopName)
		}
		if rec["source"] != SourceKubeArmor {
			t.Errorf("source = %q, want %q", rec["source"], SourceKubeArmor)
		}
		verdicts = append(verdicts, rec["verdict"])
	}
	if verdicts[0] != "blocked" || verdicts[1] != "allowed" {
		t.Errorf("verdicts = %v, want [blocked allowed]", verdicts)
	}
}

// lockedWriter serialises the relay's concurrent writes for the buffer.
type lockedWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// TestRelayRunOfUndecodableLinesIsUnknown is F62's "one bad line is tolerable"
// rule: a single non-JSON line is skipped, a run makes the stream untrusted.
//
// Mutation: treat an undecodable line as an alert / ignore the run → Unknown
// never appears.
func TestRelayRunOfUndecodableLinesIsUnknown(t *testing.T) {
	// pi3 E1: the engine's log starts with ordinary startup output. Three noise
	// lines must NOT be read as "the audit format changed" — only AUDIT-SHAPED
	// lines that fail to decode count toward the budget.
	noise := []string{
		`time=2026-10-26T10:00:00Z level=info msg="starting kubearmor"`,
		`{"level":"info","msg":"watching for events","component":"runtime"}`,
		`{"level":"debug","msg":"loaded policy","policy":"p"}`,
	}
	base := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	good := kubeArmorBlock(base.Add(time.Second), "Block", f62Sandbox, f62SandboxP, "/a")

	// Half 1: noise only (+ one good alert) — healthy.
	quiet := &scriptedSource{attaches: []attachment{{lines: append(append([]string{}, noise...), good)}}}
	holder := f62Fixture(t, quiet)
	waitFor(t, "a healthy stream behind startup noise", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Health == HealthHealthy && s.Count == 1
	})
	time.Sleep(20 * time.Millisecond)
	if s, _ := holder.Snapshot(f62UID); s.Health != HealthHealthy {
		t.Fatalf("startup noise degraded the stream to %q/%q; ordinary output is not a decode failure (E1)",
			s.Health, s.Reason)
	}

	// Half 2: the same noise, then a run of AUDIT-SHAPED lines that do not
	// decode — that is a real failure.
	src := &scriptedSource{attaches: []attachment{{lines: append(append([]string{}, noise...),
		good,
		`{"Operation":"Process",`,
		`{"Operation":"File","PodName":`,
		`{"Operation":"Network","NamespaceName":`,
	)}}}
	holder = f62Fixture(t, src)
	waitFor(t, "a stream with an undecodable audit-shaped run", func() bool {
		s, ok := holder.Snapshot(f62UID)
		if !ok {
			return false
		}
		return s.Health == HealthGap && s.Reason == ReasonUndecodable
	})
}

// TestRelayStopsFollowingADeletedPod is pi3 E2: the follower table is pruned on
// re-discovery, so a deleted pod does not leave a goroutine retrying a log read
// that can only return NotFound — forever, for every proxy pod a Loop ever had.
//
// Mutation: drop pruneFollowers (or never cancel) → the follow count keeps
// growing after the pod is gone.
func TestRelayStopsFollowingADeletedPod(t *testing.T) {
	src := &scriptedSource{attaches: []attachment{{err: errors.New("NotFound")}}}
	disc := &fixedDiscoverer{peers: []Peer{
		{Namespace: "kubearmor", Pod: "agent-node-1", Kind: PeerEngine, Source: SourceKubeArmor},
		{Namespace: f62Sandbox, Pod: f62SandboxP, Kind: PeerWorkload},
	}}
	relay := f62NewRelay(src)
	relay.Discoverer = disc
	relay.Interval = 10 * time.Millisecond
	relay.Retry = 2 * time.Millisecond
	startTestRelay(t, relay)

	waitFor(t, "the engine stream to be attempted", func() bool { return src.followCount() >= 1 })

	// The engine pod is gone (a rescheduled agent, an uninstalled engine).
	disc.setPeers(Peer{Namespace: f62Sandbox, Pod: f62SandboxP, Kind: PeerWorkload})
	// Let a discovery pass (Interval 10ms) prune the follower. One attempt may
	// still be in flight when it is cancelled, hence the small allowance; the
	// bug this pins grew the count by ~50 in the same window.
	time.Sleep(50 * time.Millisecond)
	settled := src.followCount()
	time.Sleep(100 * time.Millisecond)
	if got := src.followCount(); got > settled+2 {
		t.Fatalf("the follow count grew from %d to %d after the pod was pruned: the follower is still retrying (E2)",
			settled, got)
	}
}

// followerCount reports how many streams the relay is following (the relay's own
// table, not an inference from the source: a cancel is invisible to Follow).
func followerCount(relay *Relay) int {
	relay.mu.Lock()
	defer relay.mu.Unlock()
	return len(relay.followers)
}

// TestRelayIncompleteDiscoveryDoesNotPruneLiveFollowers is pi3 R1 (round 2):
// PodDiscoverer returns the peers it DID list together with an error, so an
// incomplete pass is missing every pod of the source that failed. Pruning
// against that list cancels live followers, and the next complete pass restarts
// them with since = nil — which re-reads TailLines and counts every Block a
// second time, then publishes Healthy.
//
// Mutation: prune on an incomplete pass too (drop the `if err != nil { return }`
// before pruneFollowers) → the follower table empties on the incomplete pass and
// the engine stream is re-attached (attach count 1 → 2, published count 2 → 4).
func TestRelayIncompleteDiscoveryDoesNotPruneLiveFollowers(t *testing.T) {
	base := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	src := &blockingSource{batch: []string{
		kubeArmorBlock(base.Add(time.Second), "Block", f62Sandbox, f62SandboxP, "/a"),
		kubeArmorBlock(base.Add(2*time.Second), "Block", f62Sandbox, f62SandboxP, "/b"),
	}}
	disc := &fixedDiscoverer{peers: []Peer{
		{Namespace: "kubearmor", Pod: "agent-node-1", Kind: PeerEngine, Source: SourceKubeArmor},
		{Namespace: f62Sandbox, Pod: f62SandboxP, Kind: PeerWorkload},
	}}
	relay := f62NewRelay(src)
	relay.Discoverer = disc
	relay.Interval = 10 * time.Millisecond
	holder := startTestRelay(t, relay)

	waitFor(t, "a healthy count of 2 from the engine stream", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Health == HealthHealthy && s.Count == 2
	})
	if got := src.followCount(); got != 1 {
		t.Fatalf("follow count = %d, want 1 (only the engine peer is followed)", got)
	}
	if got := followerCount(relay); got != 1 {
		t.Fatalf("follower table = %d, want 1", got)
	}

	// An incomplete pass: the engine source's List fails, so Discover returns the
	// workload peer and an error. The engine pod is NOT gone.
	disc.setResult(errors.New("apiserver hiccup on the kubearmor list"),
		Peer{Namespace: f62Sandbox, Pod: f62SandboxP, Kind: PeerWorkload})
	time.Sleep(100 * time.Millisecond) // several 10ms passes
	if got := followerCount(relay); got != 1 {
		t.Fatalf("follower table = %d after an incomplete discovery pass, want 1: the live follower was pruned (R1)", got)
	}
	if got := src.followCount(); got != 1 {
		t.Fatalf("attach count = %d after an incomplete discovery pass, want 1", got)
	}
	if s, ok := holder.Snapshot(f62UID); !ok || s.Health != HealthHealthy || s.Count != 2 {
		t.Fatalf("count = %d health = %q (ok=%v) after an incomplete pass, want 2/healthy: the count no longer holds",
			s.Count, s.Health, ok)
	}

	// The next COMPLETE pass (the engine peer is back) must not re-attach: with
	// since = nil it would re-read the batch and count it again.
	disc.setResult(nil,
		Peer{Namespace: "kubearmor", Pod: "agent-node-1", Kind: PeerEngine, Source: SourceKubeArmor},
		Peer{Namespace: f62Sandbox, Pod: f62SandboxP, Kind: PeerWorkload},
	)
	time.Sleep(100 * time.Millisecond)
	if got := src.followCount(); got != 1 {
		t.Fatalf("attach count = %d after the next complete pass, want 1: the follower was restarted and re-counted its tail (R1)", got)
	}
	if s, ok := holder.Snapshot(f62UID); !ok || s.Count != 2 || s.Health != HealthHealthy {
		t.Fatalf("count = %d health = %q after the next complete pass, want 2/healthy", s.Count, s.Health)
	}

	// A later COMPLETE pass may prune: the engine peer is really gone now.
	disc.setPeers(Peer{Namespace: f62Sandbox, Pod: f62SandboxP, Kind: PeerWorkload})
	waitFor(t, "the engine follower to be pruned", func() bool { return followerCount(relay) == 0 })
}

// TestRelayProxyStreamAloneIsNotHealthy is pi3 E3: a readable egress-proxy log
// says nothing about whether the engine's blocks reached us, so it must not on
// its own publish a count (which would read "0 action(s) blocked").
//
// Mutation: noteHealthy on a proxy attach regardless of the engine → Healthy.
func TestRelayProxyStreamAloneIsNotHealthy(t *testing.T) {
	disc := &fixedDiscoverer{peers: []Peer{
		{Namespace: f62LoopNS, Pod: "l1-egress-proxy", Kind: PeerProxy, Source: SourceEgress},
	}}
	src := &scriptedSource{attaches: []attachment{{lines: []string{
		`{"time":"2026-10-26T10:00:00Z","loop":"l1","namespace":"ns1","source":"egress-proxy",` +
			`"action":"connect","target":"api:443","verdict":"blocked"}`,
	}}}}
	relay := f62NewRelay(src)
	relay.Discoverer = disc
	relay.Attributor = &fakeAttributor{
		pods: map[string][2]string{
			f62LoopNS + "/l1-egress-proxy": {f62LoopNS, f62LoopName},
		},
		uids: map[string]types.UID{f62LoopNS + "/" + f62LoopName: f62UID},
	}
	holder := startTestRelay(t, relay)

	waitFor(t, "the proxy line to be counted", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Count == 1
	})
	time.Sleep(30 * time.Millisecond)
	if s, _ := holder.Snapshot(f62UID); s.Health == HealthHealthy {
		t.Fatalf("a proxy stream alone made the Loop Healthy; its count would read as a complete engine count (E3)")
	}
}

// TestRelayRecoversFromUnavailableOnAFullReattach is pi3 E6(b): a transient
// engine failure may recover. A full re-read (since == nil after a failure)
// re-reads the whole current log, which IS complete evidence for a sandbox that
// started after the relay; a GAP stays sticky (the count is genuinely
// incomplete).
//
// Mutation: make noteHealthy refuse Unavailable too → the Loop stays Unknown.
func TestRelayRecoversFromUnavailableOnAFullReattach(t *testing.T) {
	base := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	// The reattach gate holds the second Follow open so the transient
	// Unavailable state is observable before the full re-read clears it (I229).
	reattach := make(chan struct{})
	src := &scriptedSource{attaches: []attachment{
		{err: errors.New("temporary apiserver error")},
		{gate: reattach, lines: []string{kubeArmorBlock(base.Add(time.Second), "Block", f62Sandbox, f62SandboxP, "/a")}},
	}}
	holder := f62Fixture(t, src)

	waitFor(t, "the unavailable state", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Health == HealthUnavailable
	})
	close(reattach)
	waitFor(t, "recovery to Healthy after the full re-read", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Health == HealthHealthy
	})
}

// TestRelayEngineAbsentIsUnavailable is pi3 E10's EngineUnavailable decision: a
// sandbox pod with no engine pod at all is a fact about the count (there is no
// engine), not an absence of information.
func TestRelayEngineAbsentIsUnavailable(t *testing.T) {
	disc := &fixedDiscoverer{peers: []Peer{
		{Namespace: f62Sandbox, Pod: f62SandboxP, Kind: PeerWorkload},
	}}
	relay := f62NewRelay(&scriptedSource{attaches: []attachment{{err: errors.New("unused")}}})
	relay.Discoverer = disc
	holder := startTestRelay(t, relay)

	waitFor(t, "EngineUnavailable", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Health == HealthUnavailable && s.Reason == ReasonEngineUnavailable
	})
}

// TestRelayEngineWithNoLineIsNoAlerts is owner D111: an engine stream that
// attaches but never produces a decoded alert line (KubeArmor's default
// logPath=none) must NOT publish a count of 0 — the Loop is Unavailable with
// ReasonNoAlerts until a real line arrives.
//
// Mutation: treat attach as healthy → the Loop becomes Healthy.
func TestRelayEngineWithNoLineIsNoAlerts(t *testing.T) {
	src := &blockingSource{batch: []string{}}
	holder := f62Fixture(t, src)

	waitFor(t, "the engine stream to attach", func() bool { return src.followCount() >= 1 })
	waitFor(t, "an unavailable stream with ReasonNoAlerts", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Health == HealthUnavailable && s.Reason == ReasonNoAlerts
	})
	time.Sleep(30 * time.Millisecond)
	if s, ok := holder.Snapshot(f62UID); ok && s.Health == HealthHealthy {
		t.Fatalf("the Loop became Healthy with no decoded engine line; its zero count would be a false zero (D111)")
	}
	if s, _ := holder.Snapshot(f62UID); s.Health != HealthUnavailable || s.Reason != ReasonNoAlerts {
		t.Errorf("health = %q reason = %q, want Unavailable/%q", s.Health, s.Reason, ReasonNoAlerts)
	}
}

// TestRelayWorkloadAfterAttachWithNoLineIsNoAlerts is the same rule as
// TestRelayEngineWithNoLineIsNoAlerts, from the other side: a sandbox pod that
// the relay discovers AFTER its engine stream has already attached, while that
// stream has produced no line, must be Unknown (ReasonNoAlerts) — never a
// published 0 from the later discovery pass.
//
// Mutation: register a discovered workload before the engine's no-line state is
// reflected (or start the engine follower after registering workloads so the
// first discovery pass can publish Healthy from a pre-existing line-less
// engine) → the Loop is Healthy or absent instead of Unavailable.
func TestRelayWorkloadAfterAttachWithNoLineIsNoAlerts(t *testing.T) {
	src := &blockingSource{batch: []string{}}
	relay := f62NewRelay(src)
	disc := &fixedDiscoverer{peers: []Peer{
		{Namespace: "kubearmor", Pod: "agent-node-1", Kind: PeerEngine, Source: SourceKubeArmor},
	}}
	relay.Discoverer = disc
	relay.Interval = 20 * time.Millisecond
	holder := startTestRelay(t, relay)

	waitFor(t, "the engine stream to attach", func() bool { return src.followCount() >= 1 })
	disc.setPeers(
		Peer{Namespace: "kubearmor", Pod: "agent-node-1", Kind: PeerEngine, Source: SourceKubeArmor},
		Peer{Namespace: f62Sandbox, Pod: f62SandboxP, Kind: PeerWorkload},
	)
	waitFor(t, "an unavailable sandbox with ReasonNoAlerts", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Health == HealthUnavailable && s.Reason == ReasonNoAlerts
	})
	time.Sleep(30 * time.Millisecond)
	if s, ok := holder.Snapshot(f62UID); ok && s.Health == HealthHealthy {
		t.Fatalf("the Loop became Healthy with a workload discovered after attach and no decoded engine line (D111)")
	}
}

// TestRelayProxyLineBeforeEngineLineIsNotHealthy is E3's timing half: the
// egress-proxy line can be counted BEFORE the engine stream has produced a
// line (the engine's logPath may be empty), so the proxy's count must not
// publish a Healthy 1 — the Loop stays not-Healthy until the engine has a real
// line of its own. Discovery runs exactly once (relay.Interval = time.Hour),
// so the re-degrade on a later discovery pass cannot mask the Healthy state
// the mutated engineOK would set when the proxy attaches. The gate holds the
// proxy's ATTACH (its Follow does not return until the gate opens), so the
// proxy's line is only counted after the Loop has settled on
// Unavailable/NoAlerts. That settle IS the mutation's tripwire: the only path
// that publishes ReasonNoAlerts is the engine-side no-line decision, so a
// relay that never settles on NoAlerts (a mutation that deletes it, or one
// that makes the engine attach publish Healthy immediately) times out in the
// wait below, before the gate opens, and the spec FAILs.
//
// Mutation (engineOK, as named in the review): replace the engine-side
// no-line decision (the `if !sawLine` branch of attachedNow that publishes
// NoAlerts) with a noteHealthy: with it the Loop goes Healthy on the engine
// attach and never settles on NoAlerts, so the spec FAILs on the wait. The
// literal one-line engineOK mutation is masked by a first-write race the spec
// cannot remove: Holder.degrade refuses to overwrite a state that is already
// Unavailable, so the engine's NoAlerts settles before the proxy's gated
// attach completes, and the noteHealthy the mutated proxy attach would write
// loses the race. (The reviewer's 20ms-periodic design has the same race in
// addition to the periodic-pass re-degrade the gate closes.)
func TestRelayProxyLineBeforeEngineLineIsNotHealthy(t *testing.T) {
	proxyGate := make(chan struct{})
	src := &perPodSource{
		lines: map[string][]string{
			// The engine (kubearmor/agent-node-1) has no lines at all.
			f62LoopNS + "/l1-egress-proxy": {
				`{"time":"2026-10-26T10:00:00Z","loop":"l1","namespace":"ns1","source":"egress-proxy",` +
					`"action":"connect","target":"api:443","verdict":"blocked"}`,
			},
		},
		gate: map[string]chan struct{}{
			f62LoopNS + "/l1-egress-proxy": proxyGate,
		},
	}
	relay := f62NewRelay(src)
	// All three peers are discovered in a single pass.
	disc := &fixedDiscoverer{peers: []Peer{
		{Namespace: "kubearmor", Pod: "agent-node-1", Kind: PeerEngine, Node: "node-a", Source: SourceKubeArmor},
		{Namespace: f62Sandbox, Pod: f62SandboxP, Kind: PeerWorkload, Node: "node-a"},
		{Namespace: f62LoopNS, Pod: "l1-egress-proxy", Kind: PeerProxy, Node: "node-a", Source: SourceEgress},
	}}
	relay.Discoverer = disc
	relay.Interval = time.Hour // discovery runs exactly once
	relay.Attributor = &fakeAttributor{
		pods: map[string][2]string{
			f62Sandbox + "/" + f62SandboxP: {f62LoopNS, f62LoopName},
			f62LoopNS + "/l1-egress-proxy": {f62LoopNS, f62LoopName},
		},
		uids: map[string]types.UID{f62LoopNS + "/" + f62LoopName: f62UID},
	}
	holder := startTestRelay(t, relay)

	// The engine attaches with no line and the Loop settles on
	// Unavailable/NoAlerts — the tripwire: the only thing that publishes
	// ReasonNoAlerts is the engine-side no-line decision, so its absence
	// (mutation) is a timeout here.
	waitFor(t, "the Loop to be Unavailable/NoAlerts once the engine has attached with no line", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Health == HealthUnavailable && s.Reason == ReasonNoAlerts
	})
	// Open the gate: the proxy's attach was held by it, so its line is
	// counted now, while the engine still has no line, and engineOK must keep
	// the Loop not-Healthy.
	close(proxyGate)
	waitFor(t, "the proxy's line to be counted", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Count == 1
	})
	time.Sleep(30 * time.Millisecond)
	if s, _ := holder.Snapshot(f62UID); s.Health == HealthHealthy {
		t.Fatalf("the Loop is Healthy on a proxy line that arrived before any engine line (E3/D111); a Healthy 1 would read as a complete count")
	}
}

// TestRelayFirstEngineLineMakesItHealthy is owner D111's other half: the first
// decoded engine line (an Allow is enough — it is still real engine output) is
// what makes the Loop's count publishable, here with count 0.
//
// Mutation: never mark the node as having seen a line → the Loop stays
// Unavailable.
func TestRelayFirstEngineLineMakesItHealthy(t *testing.T) {
	base := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	src := &blockingSource{batch: []string{
		kubeArmorBlock(base.Add(time.Second), "Allow", f62Sandbox, f62SandboxP, "api.example.com:443"),
	}}
	holder := f62Fixture(t, src)

	waitFor(t, "a healthy count of 0 after the first engine line", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Health == HealthHealthy && s.Count == 0
	})
	time.Sleep(20 * time.Millisecond)
	if s, _ := holder.Snapshot(f62UID); s.Health != HealthHealthy {
		t.Errorf("health = %q reason = %q, want Healthy after the first engine line", s.Health, s.Reason)
	}
}

// TestRelayKeepsOutOfOrderLines is D118 (R51 P1): KubeArmor timestamps are not
// monotonic — in a real agent log 30% of the lines carry an updatedTime earlier
// than an earlier line (kind-ref run 10: the old per-line "strictly after"
// filter kept 6904 of 9092 sandbox lines). One attach that delivers the real
// testdata lines (lines 5 and 6 are EARLIER than line 4) must emit all six.
//
// Mutation: put the old per-line filter back (skip any line whose time is not
// after since) → lines 5 and 6 are dropped and this fails.
//
// T-116 (R50): the scripted source re-serves its LAST attachment on every
// later attach. Before T-128 a single attachment made the relay's designed
// re-attach (ADR-0016) resync at the anchor and re-emit the two out-of-order
// tail lines every Retry (5ms here) cycle, so the exact-count snapshot raced
// the re-emit (flake: 8 lines for 6, reproduced under GOMAXPROCS=1 + CPU
// load; see .samples/t116/). TestRelayStaticResyncEmitsEachLineOnce now pins
// that case; this spec stays about the first attach. The
// empty second attach models "the stream ended and no line arrived since
// the anchor" (the ADR's clean-EOF case: no anchor in the re-read, one V(1)
// gap line, nothing re-emitted), so the buffer holds exactly the first
// attach's six lines. The resync / re-read-continuation semantics stay
// covered by TestRelayReattachSkipsOnlyReplayedLines.
func TestRelayKeepsOutOfOrderLines(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "kubearmor-out-of-order.jsonl"))
	if err != nil {
		t.Fatalf("reading the real out-of-order agent lines: %v", err)
	}
	data := strings.TrimRight(string(raw), "\n")
	lines := strings.Split(data, "\n")
	if len(lines) != 6 {
		t.Fatalf("testdata has %d lines, want 6 real agent lines", len(lines))
	}
	var wantTimes = make([]time.Time, 0, len(lines))
	for _, line := range lines {
		al, ok := ParseLine([]byte(line))
		if !ok {
			t.Fatalf("testdata line does not decode as an alert: %s", line)
		}
		wantTimes = append(wantTimes, al.Time)
	}
	// The fixture really is out of order: line 5 (index 4) is earlier than
	// line 4 (index 3), and line 6 (index 5) is earlier than line 4.
	if !wantTimes[4].Before(wantTimes[3]) || !wantTimes[5].Before(wantTimes[3]) {
		t.Fatalf("the fixture must be out of order (line 4 = %s, line 5 = %s, line 6 = %s)",
			wantTimes[3], wantTimes[4], wantTimes[5])
	}
	// Two attachments: the fixture, then an empty re-read (see T-116 note).
	// []string{} (non-nil) so scriptedSource returns an empty reader, not a
	// nil one.
	src := &scriptedSource{attaches: []attachment{{lines: lines}, {lines: []string{}}}}
	relay := f62NewRelay(src)
	var buf bytes.Buffer
	var mu sync.Mutex
	relay.Emit = &lockedWriter{w: &buf, mu: &mu}
	startTestRelay(t, relay)

	// The testdata lines name a pod the fake attributor does not know: every
	// line is still EMITTED (every alert is), attributed as unattributed.
	waitFor(t, "six audit lines", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(buf.String(), "\n") >= 6
	})
	mu.Lock()
	emitted := strings.Split(strings.TrimSpace(buf.String()), "\n")
	mu.Unlock()
	if len(emitted) != 6 {
		t.Fatalf("got %d emitted lines for 6 in-order-of-delivery alerts, want exactly one line each: %v", len(emitted), emitted)
	}
	gotTimes := make([]string, 0, len(emitted))
	for _, line := range emitted {
		var rec map[string]string
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line is not a JSON object: %v (%s)", err, line)
		}
		if rec["source"] != SourceKubeArmor {
			t.Errorf("source = %q, want %q: %s", rec["source"], SourceKubeArmor, line)
		}
		// Attributable to the pod: the unattributed detail names the workload
		// the engine line named (the line's own pod, not the fixture's).
		if !strings.Contains(rec["detail"], "p6b-learn-verify-1-xns5c") {
			t.Errorf("detail does not attribute to the pod the line names: %q", rec["detail"])
		}
		gotTimes = append(gotTimes, rec["time"])
	}
	wantRendered := make([]string, 0, len(wantTimes))
	for _, ts := range wantTimes {
		wantRendered = append(wantRendered, ts.UTC().Format(time.RFC3339Nano))
	}
	if strings.Join(gotTimes, "|") != strings.Join(wantRendered, "|") {
		t.Fatalf("emitted times = %v, want all six lines in delivery order %v", gotTimes, wantRendered)
	}
}

// TestRelayReattachSkipsOnlyReplayedLines is D118's boundary semantics, with
// the ADR-0016 refinement. Attach 1 sees A (t1) and B (t2); B is the anchor
// (last accepted line at the max accepted time). Attach 2 re-reads B (the
// anchor: resync — skipped, the filter ends), a DIFFERENT line C at the same
// boundary time t2 (kept), an out-of-order line A' at t0 < t2, and D (t3).
// ADR-0016: because the re-read CONTAINS the anchor, the file kept the tail
// from it on, so every line after the anchor in EMISSION order is a live
// continuation — A' is a real new alert (KubeArmor's updatedTime is
// non-monotonic; the log-line emission order is the evidence), and it is
// accepted, not skipped as the pre-ADR boundary filter would have. Exactly
// A, B, C, A', D are emitted, each once. The anchor-ABSENT case — where the
// pre-boundary out-of-order line IS still skipped as a possible replay — is
// pinned by TestRelayReattachGapSkipsPreBoundaryOutOfOrder.
//
// Mutation: accept a boundary-time line that is in the index (drop the "seen"
// case in replayState.admit, and the index check after it) → the replay of C is emitted twice; or filter every
// line strictly after since (the pre-D118 defect) → A' is dropped again and
// this fails; or drop the anchor check → the resync never happens and the
// gap latches (the ADR-0016 specs catch that).
func TestRelayReattachSkipsOnlyReplayedLines(t *testing.T) {
	t0 := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(1 * time.Second)
	t2 := t0.Add(2 * time.Second)
	t3 := t0.Add(3 * time.Second)
	A := kubeArmorBlock(t1, "Block", f62Sandbox, f62SandboxP, "/a")
	B := kubeArmorBlock(t2, "Block", f62Sandbox, f62SandboxP, "/b")
	C := kubeArmorBlock(t2, "Block", f62Sandbox, f62SandboxP, "/c")
	A2 := kubeArmorBlock(t0, "Block", f62Sandbox, f62SandboxP, "/a2")
	D := kubeArmorBlock(t3, "Block", f62Sandbox, f62SandboxP, "/d")
	src := &scriptedSource{attaches: []attachment{
		{lines: []string{A, B}},
		{lines: []string{B, C, A2, D}},
	}}
	relay := f62NewRelay(src)
	var buf bytes.Buffer
	var mu sync.Mutex
	relay.Emit = &lockedWriter{w: &buf, mu: &mu}
	startTestRelay(t, relay)

	waitFor(t, "five audit lines", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(buf.String(), "\n") >= 5
	})
	mu.Lock()
	emitted := strings.Split(strings.TrimSpace(buf.String()), "\n")
	mu.Unlock()
	if len(emitted) != 5 {
		t.Fatalf("got %d emitted lines for A, B, C, A', D, want exactly 5 (B not twice): %v", len(emitted), emitted)
	}
	wantTargets := []string{"/a", "/b", "/c", "/a2", "/d"}
	for i, line := range emitted {
		var rec map[string]string
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line is not a JSON object: %v (%s)", err, line)
		}
		if rec["loop"] != f62LoopName {
			t.Errorf("emitted line %d: loop = %q, want %q: %s", i, rec["loop"], f62LoopName, line)
		}
		if i < len(wantTargets) && rec["target"] != wantTargets[i] {
			t.Errorf("emitted line %d: target = %q, want %q: %s", i, rec["target"], wantTargets[i], line)
		}
	}
}

// TestRelayReattachGapSkipsPreBoundaryOutOfOrder pins the anchor-ABSENT half
// of the D118 boundary semantics that ADR-0016 leaves UNCHANGED: when the
// re-read does NOT contain the anchor, a line with an updatedTime before the
// boundary is still skipped as a possible replay (it does not trip the gap),
// and the first genuinely NEW line (after the boundary) trips the gap. Attach
// 1 sees A (t1) and B (t2); the anchor is B. Attach 2 re-reads only A' (t0 <
// t2, skipped: before the boundary, no anchor) and D (t3, the first non-
// replayed line → gap → Unknown, never a smaller number). Exactly A, B, D
// are emitted, and the count is not provable.
func TestRelayReattachGapSkipsPreBoundaryOutOfOrder(t *testing.T) {
	t0 := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(1 * time.Second)
	t2 := t0.Add(2 * time.Second)
	t3 := t0.Add(3 * time.Second)
	A := kubeArmorBlock(t1, "Block", f62Sandbox, f62SandboxP, "/a")
	B := kubeArmorBlock(t2, "Block", f62Sandbox, f62SandboxP, "/b")
	A2 := kubeArmorBlock(t0, "Block", f62Sandbox, f62SandboxP, "/a2")
	D := kubeArmorBlock(t3, "Block", f62Sandbox, f62SandboxP, "/d")
	src := &scriptedSource{attaches: []attachment{
		{lines: []string{A, B}},
		{lines: []string{A2, D}},
	}}
	relay := f62NewRelay(src)
	holder := relay.Holder
	var buf bytes.Buffer
	var mu sync.Mutex
	relay.Emit = &lockedWriter{w: &buf, mu: &mu}
	startTestRelay(t, relay)

	waitFor(t, "the gap verdict on the count", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Health == HealthGap && s.Reason == ReasonStreamGap
	})
	waitFor(t, "three audit lines", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(buf.String(), "\n") >= 3
	})
	mu.Lock()
	emitted := strings.Split(strings.TrimSpace(buf.String()), "\n")
	mu.Unlock()
	if len(emitted) != 3 {
		t.Fatalf("got %d emitted lines for A, B, D, want exactly 3 (A' skipped as a possible replay): %v", len(emitted), emitted)
	}
	wantTargets := []string{"/a", "/b", "/d"}
	for i, line := range emitted {
		var rec map[string]string
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line is not a JSON object: %v (%s)", err, line)
		}
		if rec["target"] != wantTargets[i] {
			t.Errorf("emitted line %d: target = %q, want %q: %s", i, rec["target"], wantTargets[i], line)
		}
	}
	snap, ok := holder.Snapshot(f62UID)
	if !ok || snap.Health != HealthGap || snap.Reason != ReasonStreamGap {
		t.Errorf("holder = %v, want Gap/StreamGap (no anchor: the gap is latched, not resynced)", snap)
	}
}

// TestRelayReattachGapThenResyncAtNextAttach is ADR-0016 AC2's no-anchor half
// plus the recovery path: attach 1 accepts a(t1) and L(t2); attach 2's re-read
// [c(t3)] does NOT contain L (truncated) → gap: Unknown/ReasonStreamGap with
// the V(1) gap line, and c becomes the new anchor; attach 3's re-read
// [c, d(t4)] CONTAINS c → resync: the V(1) resync line, no second gap line,
// and d is accepted — the count is NOT frozen during the Unknown period
// (2 → 3 → 4), it is only not yet PROVABLE.
//
// Holder-level recovery is RULED: the architect rejected clearGap
// (ruling 4bfd5ad780) — a latched HealthGap is honest because the count is
// genuinely incomplete (I32), and recovery happens at the CONDITION level as
// a lower bound (ADR-0016 layer 2, loop_audit.recordBlockedActions). This
// spec therefore asserts the relay-level recovery (the two outcome lines) and
// the latch's final state (still Gap, by design).
//
// Mutation (T-67 AC4(b)): suppress the degraded call unconditionally (the gap
// never latches) → the holder is Healthy after the gap line and this FAILS.
func TestRelayReattachGapThenResyncAtNextAttach(t *testing.T) {
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	t1, t2, t3, t4 := base.Add(time.Second), base.Add(2*time.Second), base.Add(3*time.Second), base.Add(4*time.Second)
	a := kubeArmorBlock(t1, "Block", f62Sandbox, f62SandboxP, "/a")
	l := kubeArmorBlock(t2, "Block", f62Sandbox, f62SandboxP, "/b")
	c := kubeArmorBlock(t3, "Block", f62Sandbox, f62SandboxP, "/c")
	d := kubeArmorBlock(t4, "Block", f62Sandbox, f62SandboxP, "/d")
	src := &scriptedSource{attaches: []attachment{
		{lines: []string{a, l}},
		{lines: []string{c}},
		{lines: []string{c, d}},
		// Never closed: held until ctx ends. Without it the source repeats
		// [c, d], a correct second resync that a late log read counts (T-139).
		{gate: make(chan struct{})},
	}}
	relay := f62NewRelay(src)
	lg, logBuf := v1LogBuffer()
	relay.Log = lg
	holder := startTestRelay(t, relay)

	waitFor(t, "the gap outcome line at V(1)", func() bool {
		return strings.Contains(logBuf.String(), "gap: last accepted line not present in the re-read")
	})
	if s, ok := holder.Snapshot(f62UID); !ok || s.Health != HealthGap || s.Reason != ReasonStreamGap {
		t.Fatalf("after the no-anchor re-attach: holder = %v, want Gap/StreamGap (the latch is honest — the count is genuinely incomplete, I32)", s)
	}

	waitFor(t, "the resync outcome line at V(1)", func() bool {
		return strings.Contains(logBuf.String(), "resynced at the last accepted line")
	})
	waitFor(t, "the count to reach 4 (d accepted; the count is not frozen during the Unknown period)", func() bool {
		s, ok := holder.Snapshot(f62UID)
		return ok && s.Count == 4
	})
	got := logBuf.String()
	if n := strings.Count(got, "gap: last accepted line not present in the re-read"); n != 1 {
		t.Errorf("gap outcome lines = %d, want exactly 1 (attach 2 only):\n%s", n, got)
	}
	if n := strings.Count(got, "resynced at the last accepted line"); n != 1 {
		t.Errorf("resync outcome lines = %d, want exactly 1 (attach 3):\n%s", n, got)
	}
	// The architect's ruling (4bfd5ad780): no clearGap — the latch stays,
	// and the condition recovers as a lower bound (ADR-0016 layer 2).
	if s, _ := holder.Snapshot(f62UID); s.Health != HealthGap {
		t.Errorf("holder health = %q, want HealthGap still latched (clearGap was rejected — the count is a lower bound, not a fact)", s.Health)
	}
}

// startEmitRelay starts the fixture relay with a captured audit trail and
// returns the holder and a reader of the emitted lines.
func startEmitRelay(t *testing.T, relay *Relay) (*Holder, func() []string) {
	t.Helper()
	var buf bytes.Buffer
	var mu sync.Mutex
	relay.Emit = &lockedWriter{w: &buf, mu: &mu}
	holder := startTestRelay(t, relay)
	return holder, func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := strings.TrimSpace(buf.String())
		if out == "" {
			return nil
		}
		return strings.Split(out, "\n")
	}
}

// reattachCycles is how many full re-reads the T-128 specs wait for.
const reattachCycles = 3

// waitReattachCycles returns once reattachCycles RE-attaches have been read to
// their end: the source counts a follow when it is opened, and the relay opens
// the next one only after it finished the previous stream.
func waitReattachCycles(t *testing.T, src *scriptedSource) {
	t.Helper()
	waitFor(t, "the re-attach cycles", func() bool { return src.followCount() >= reattachCycles+2 })
}

// TestRelayStaticResyncEmitsEachLineOnce is T-128 AC1: the six real agent lines
// (lines 5 and 6 are out of order) are served again on every re-attach. Each
// re-read contains the anchor (line 4), so each one is a resync, and lines 5
// and 6 come after the anchor. They were emitted before, so they must not be
// emitted again.
//
// Mutation: remove the index check at the end of replayState.admit → lines 5 and 6 are
// emitted again on every cycle and this fails.
func TestRelayStaticResyncEmitsEachLineOnce(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "kubearmor-out-of-order.jsonl"))
	if err != nil {
		t.Fatalf("reading the real out-of-order agent lines: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	want := make([]string, 0, len(lines))
	for _, line := range lines {
		al, ok := ParseLine([]byte(line))
		if !ok {
			t.Fatalf("testdata line does not decode as an alert: %s", line)
		}
		want = append(want, al.Time.UTC().Format(time.RFC3339Nano))
	}
	src := &scriptedSource{attaches: []attachment{{lines: lines}}}
	relay := f62NewRelay(src)
	lg, logBuf := v1LogBuffer()
	relay.Log = lg
	_, emitted := startEmitRelay(t, relay)

	waitReattachCycles(t, src)
	got := emitted()
	// The positive control: the cycles really were resyncs, not gaps.
	if n := strings.Count(logBuf.String(), "resynced at the last accepted line"); n < reattachCycles {
		t.Fatalf("resync outcome lines = %d, want at least %d", n, reattachCycles)
	}
	times := make([]string, 0, len(got))
	for _, line := range got {
		var rec map[string]string
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line is not a JSON object: %v (%s)", err, line)
		}
		times = append(times, rec["time"])
	}
	if strings.Join(times, "|") != strings.Join(want, "|") {
		t.Fatalf("after %d resyncs the audit trail has %d lines (times %v), want each of the %d lines exactly once: %v",
			reattachCycles, len(times), times, len(want), want)
	}
}

// TestRelayResyncCountsNewOutOfOrderLineOnce is T-128 AC2 and AC4 (D118 kept):
// the re-read holds the anchor, an out-of-order line emitted before, and a NEW
// line that is earlier than the anchor's time. The new line is accepted, and
// across repeated resyncs every line is counted and emitted exactly once.
//
// Mutation: remove the index check at the end of replayState.admit → the old lines are counted again;
// or skip every line earlier than the boundary after the resync → the new line
// is lost. Both fail this spec.
func TestRelayResyncCountsNewOutOfOrderLineOnce(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	block := func(sec int, target string) string {
		return kubeArmorBlock(base.Add(time.Duration(sec)*time.Second), "Block", f62Sandbox, f62SandboxP, target)
	}
	first, anchor, late := block(1, "/first"), block(5, "/anchor"), block(3, "/late")
	newLate := block(2, "/new-late")
	src := &scriptedSource{attaches: []attachment{
		{lines: []string{first, anchor, late}},
		{lines: []string{anchor, late, newLate}},
	}}
	holder, emitted := startEmitRelay(t, f62NewRelay(src))

	waitReattachCycles(t, src)
	targets := make([]string, 0, 4)
	for _, line := range emitted() {
		var rec map[string]string
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line is not a JSON object: %v (%s)", err, line)
		}
		targets = append(targets, rec["target"])
	}
	if got, want := strings.Join(targets, " "), "/first /anchor /late /new-late"; got != want {
		t.Errorf("audit targets = %q, want each line once: %q", got, want)
	}
	s, ok := holder.Snapshot(f62UID)
	if !ok || s.Count != 4 || s.Health != HealthHealthy {
		t.Errorf("holder = %+v, want an exact count of 4 on a healthy stream", s)
	}
}

// TestRelayCountsIdenticalLinesOfOneAttach limits the T-128 index to RE-READ
// lines. The proxies stamp their records to the second, so two blocked connects
// in one second give two byte-identical lines (the real lines below). Within
// one attach the stream delivers each line once: they are two actions, and a
// healthy count must have both. On a re-read they are the tie the T-128 ruling
// suppresses, so the count stays at 2.
//
// Mutation: skip every line in the index, whichever attach accepted it → the
// second connect is lost and this fails.
func TestRelayCountsIdenticalLinesOfOneAttach(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "egress-identical-lines.jsonl"))
	if err != nil {
		t.Fatalf("reading the real egress-proxy lines: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) != 2 || lines[0] != lines[1] {
		t.Fatalf("the fixture must hold two identical lines, got %d", len(lines))
	}
	// A later line keeps the pair off the boundary instant, so the index check
	// after the filter is what decides on the re-read.
	later := strings.Replace(lines[0], "2026-12-06T22:41:39Z", "2026-12-06T22:41:40Z", 1)
	// The anchor comes first in the file and the pair after it.
	src := &scriptedSource{attaches: []attachment{{lines: []string{later, lines[0], lines[1]}}}}
	relay := f62NewRelay(src)
	relay.Discoverer = &fixedDiscoverer{peers: []Peer{
		{Namespace: "t19b", Pod: "t19b-neg-egress", Kind: PeerProxy, Source: SourceEgress},
	}}
	relay.Attributor = &fakeAttributor{uids: map[string]types.UID{"t19b/t19b-neg": f62UID}}
	holder, emitted := startEmitRelay(t, relay)

	waitReattachCycles(t, src)
	if got := emitted(); len(got) != 3 {
		t.Errorf("got %d audit lines, want 3 (the two connects of one second, and the later one): %v", len(got), got)
	}
	if s, ok := holder.Snapshot(f62UID); !ok || s.Count != 3 {
		t.Errorf("holder = %+v, want a count of 3", s)
	}
}
