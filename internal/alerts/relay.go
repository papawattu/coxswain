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
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"
)

// Defaults for the relay's timing and tolerance.
const (
	// DefaultDiscoverInterval is how often the relay re-lists the pods whose
	// logs carry alerts (a new sandbox/proxy pod, or a rescheduled agent pod).
	DefaultDiscoverInterval = 30 * time.Second
	// defaultFollowRetry is the re-attach delay for a stream that ended or
	// could not be opened.
	defaultFollowRetry = 5 * time.Second
	// maxDecodeFailures is how many CONSECUTIVE AUDIT-SHAPED lines that fail to
	// decode make the stream untrusted. Ordinary container output (a zap text
	// line, an unrelated JSON object) is not a failure at all — the engine's
	// log starts with startup noise, and counting that as "the format changed"
	// degraded every Loop to Unknown permanently (pi3 E1). One bad audit line
	// (a partially written line at a rotation boundary) is also tolerated.
	maxDecodeFailures = 3
	// maxLineBytes bounds one log line (a KubeArmor alert is ~1 KiB; this is a
	// guard against a rogue line, not a limit anyone should reach).
	maxLineBytes = 256 * 1024
)

// Source opens a FOLLOWING read on a pod container's log. The real
// implementation is LogSource (pods/log); the specs use fakes.
//
// since is the last accepted alert's timestamp when the relay is RE-attaching
// after a rotation or a broken stream, and nil on the first attach. The
// implementation must translate it to the API's sinceTime — a re-attach that
// started from "now" would silently lose the gap window.
type Source interface {
	Follow(ctx context.Context, namespace, pod, container string, since *time.Time) (io.ReadCloser, error)
}

// PeerKind says what a discovered pod is, and therefore what its stream is
// evidence about.
type PeerKind string

const (
	// PeerEngine is the engine's own agent pod: ONE stream per node that
	// carries alerts for every sandbox on it, so its health is evidence about
	// every Loop whose sandbox runs on that node (not about one Loop).
	PeerEngine PeerKind = "engine"
	// PeerProxy is a per-Loop proxy pod of the operator's own: its stream is
	// evidence about exactly that Loop.
	PeerProxy PeerKind = "proxy"
	// PeerWorkload is a sandbox pod. Its log is NOT followed (the engine
	// writes the alerts); it exists so the relay can say "this Loop has a
	// sandbox, and the engine stream on its node is attached", which is what
	// makes a count of 0 publishable instead of "unseen".
	PeerWorkload PeerKind = "workload"
)

// Peer is one pod the relay cares about.
type Peer struct {
	Namespace string
	Pod       string
	Container string
	// Kind decides the health semantics (see PeerKind).
	Kind PeerKind
	// Source is the audit source value the envelope carries for lines read
	// from this pod (SourceKubeArmor for the engine's agent pods, the proxy's
	// own value for the operator's proxy pods).
	Source string
	// Node is the node the pod runs on. An engine pod serves ONE node, so its
	// failure must degrade only the Loops whose sandbox runs there (pi3 E6).
	Node string
	// Created is the pod's creation time. A sandbox pod created BEFORE the
	// relay started cannot have had its whole life covered by the stream, so
	// its count is not published as a complete number (pi3 E8).
	Created time.Time
}

// Discoverer lists the pods whose logs carry alerts (and the sandbox pods that
// need a health report). Discover is called periodically, so a pod created
// later is picked up without a watch, and a pod that went away is pruned.
type Discoverer interface {
	Discover(ctx context.Context) ([]Peer, error)
}

// Attributor resolves an alert to the Loop it belongs to. The engine's lines
// name the SANDBOX pod, so the Loop comes from the operator's own label on that
// pod — never from a pod-name prefix (the ADR's attribution rule).
type Attributor interface {
	// PodLoop returns the Loop a pod belongs to (one of the operator's
	// per-Loop labels, with the pod's namespace).
	PodLoop(ctx context.Context, namespace, pod string) (loopNamespace, loopName string, ok bool)
	// LoopUID returns the Loop's UID: the count key. A Loop name is reused
	// across deletes; the UID is not.
	LoopUID(ctx context.Context, namespace, name string) (types.UID, bool)
}

// Snapshot is the relay's in-memory view of one Loop, read by the reconcile.
type Snapshot struct {
	// Count is the number of BLOCKED actions seen for this Loop. Publish it
	// only when Health is HealthHealthy; the controller writes nil otherwise.
	Count int64
	// Health is the stream's state (see Health).
	Health Health
	// Reason is the stable condition reason for a non-healthy state.
	Reason string
	// LatestTarget is the target of the most recent BLOCKED alert, so the
	// condition says WHAT was bounced, not only how often. Allowed events
	// never update it (I241: an allowed file event must not name the "latest
	// target" of proxy blocks).
	LatestTarget string
	// LatestAt is that blocked alert's own timestamp.
	LatestAt time.Time
	// Unattributed is the relay's process-wide count of alerts it could not
	// attribute to any Loop (a pod without a Loop label, a pod already gone).
	// It is a diagnostic, never a Loop's count.
	Unattributed int64
}

// Holder is the thread-safe in-memory state the relay writes and the Loop
// controller reads. The reconcile NEVER writes here and the relay NEVER writes
// status: the holder is the whole seam between the two.
type Holder struct {
	mu           sync.RWMutex
	loops        map[types.UID]Snapshot
	unattributed int64
	// learn is the bounded per-Loop summary of distinct learns-relevant records
	// (D119 = (b), R51 I236): one entry per distinct record key, so `cox policy
	// suggest` can read the whole learn run without depending on log retention.
	learn map[types.UID]*learnSummary
}

// learnSummaryMax bounds the distinct records one Loop's learn summary keeps.
const learnSummaryMax = 20000

// learnSummary is one Loop's bounded set of distinct learns-relevant records,
// keyed by the record key. dropped counts the records refused at the bound.
type learnSummary struct {
	recs    map[string]Record
	dropped int64
}

// NewHolder returns an empty holder.
func NewHolder() *Holder {
	return &Holder{loops: map[types.UID]Snapshot{}, learn: map[types.UID]*learnSummary{}}
}

// Snapshot returns the Loop's view. The second result is false when the relay
// has no news for the Loop at all — the controller then writes NOTHING (a nil
// count, no condition): "none yet" is not "zero", and it is not "unknown"
// either (a Loop with no sandbox pod yet has no stream to judge).
func (h *Holder) Snapshot(uid types.UID) (Snapshot, bool) {
	if h == nil || uid == "" {
		return Snapshot{}, false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	snap, ok := h.loops[uid]
	if !ok {
		return Snapshot{}, false
	}
	snap.Unattributed = h.unattributed
	return snap, true
}

// Unattributed returns the process-wide count of alerts the relay could not
// attribute to any Loop (a diagnostic: the controller puts it in the condition
// message so an operator can see that labels are missing rather than seeing a
// silently smaller count).
func (h *Holder) Unattributed() int64 {
	if h == nil {
		return 0
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.unattributed
}

// observe records one alert for a Loop.
func (h *Holder) observe(uid types.UID, al Alert) {
	if h == nil || uid == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	snap := h.loops[uid]
	if al.Blocked {
		snap.Count++
		snap.LatestTarget = al.Target
		snap.LatestAt = al.Time
	}
	h.loops[uid] = snap
}

// noteHealthy records that the Loop's stream coverage is established. An
// UNAVAILABLE state may be rebuilt to Healthy (a full re-read after a failure
// re-reads the whole current log, which IS complete evidence for a pod whose
// life started after the relay — pi3 E6); a GAP is never cleared, because the
// count is genuinely incomplete (I32). The gapped count is still recovered at
// the CONDITION level as a lower bound, not by clearing the state (ADR-0016
// layer 2).
func (h *Holder) noteHealthy(uid types.UID) {
	if h == nil || uid == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	snap, ok := h.loops[uid]
	if ok && snap.Health == HealthGap {
		return
	}
	if ok && snap.Health == HealthHealthy {
		return
	}
	snap.Health = HealthHealthy
	snap.Reason = ""
	h.loops[uid] = snap
}

// degrade records that the Loop's stream cannot be trusted. The FIRST degraded
// report wins so the condition reason is stable across retries; a degraded
// state is never upgraded back to Healthy (see noteHealthy for the exception).
func (h *Holder) degrade(uid types.UID, health Health, reason string) {
	if h == nil || uid == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	snap := h.loops[uid]
	if snap.Health == HealthGap || snap.Health == HealthUnavailable {
		return
	}
	snap.Health = health
	snap.Reason = reason
	h.loops[uid] = snap
}

// noteUnattributed counts an alert the relay could not attribute to a Loop.
func (h *Holder) noteUnattributed() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.unattributed++
}

// LearnKey is the summary key for one record: the identity `suggest` needs to
// deduplicate (source, action, the first detail field — KubeArmor's
// "operation=..." — and target). The Record's Time and Count are the summary's
// own bookkeeping, not part of the key.
func LearnKey(rec Record) string {
	return rec.Source + "\x00" + rec.Action + "\x00" + firstDetailField(rec.Detail) + "\x00" + rec.Target
}

// firstDetailField is the record's first ", "-separated detail field ("" for
// an empty detail).
func firstDetailField(detail string) string {
	field, _, _ := strings.Cut(detail, ",")
	return field
}

// addLearn records one learns-relevant record in the Loop's summary. An
// existing key bumps its Count and keeps the later Time; a new key is stored
// with Count 1 until the bound is reached, after which it is counted as
// dropped (D119 = (b): the summary is bounded, and the bound is honoured
// rather than overflowed).
func (h *Holder) addLearn(uid types.UID, rec Record) {
	if h == nil || uid == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.learn[uid]
	if !ok {
		s = &learnSummary{recs: map[string]Record{}}
		h.learn[uid] = s
	}
	key := LearnKey(rec)
	if prev, ok := s.recs[key]; ok {
		rec.Count = prev.Count + 1
		// Keep the later of the two times (the envelope's RFC3339Nano strings
		// compare lexicographically, which is chronological for the same layout).
		if rec.Time < prev.Time {
			rec.Time = prev.Time
		}
		s.recs[key] = rec
		return
	}
	if len(s.recs) >= learnSummaryMax {
		s.dropped++
		return
	}
	rec.Count = 1
	s.recs[key] = rec
}

// LearnSummary returns the Loop's learns-relevant records, sorted by key, as a
// COPY (the caller may keep it; the relay keeps mutating the original), the
// number of records dropped at the bound, and ok — false when the Loop has no
// summary at all (nothing learns-relevant was observed for it).
func (h *Holder) LearnSummary(uid types.UID) (recs []Record, dropped int64, ok bool) {
	if h == nil || uid == "" {
		return nil, 0, false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	s, ok := h.learn[uid]
	if !ok || len(s.recs) == 0 {
		return nil, 0, false
	}
	recs = make([]Record, 0, len(s.recs))
	for _, r := range s.recs {
		recs = append(recs, r)
	}
	slices.SortFunc(recs, func(a, b Record) int {
		return strings.Compare(LearnKey(a), LearnKey(b))
	})
	return recs, s.dropped, true
}

// Forget deletes BOTH the Loop's learn summary (D119) and its Snapshot
// (F62) (R52 I249: neither was ever pruned before; a deleted Loop's in-memory
// state lived on until the operator restarted). It is a no-op when the UID
// was never recorded.
func (h *Holder) Forget(uid types.UID) {
	if h == nil || uid == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.learn, uid)
	delete(h.loops, uid)
}

// podAttr is one pod's resolved Loop attribution, cached for the pod's life.
type podAttr struct {
	loopNS   string
	loopName string
	uid      types.UID
	resolved bool
}

// attrCache remembers what discovery already resolved. A pod's Loop label and a
// Loop's UID do not change while the pod exists, so an audit line must not cost
// two uncached API reads (pi3 E5: under audit mode that is hundreds of requests
// per second). The cache is rebuilt every discovery pass — an entry survives
// only while its pod is still discovered, so a deleted pod is forgotten.
type attrCache struct {
	mu    sync.RWMutex
	pods  map[string]podAttr
	loops map[string]types.UID
}

func newAttrCache() *attrCache {
	return &attrCache{pods: map[string]podAttr{}, loops: map[string]types.UID{}}
}

// reset starts a new discovery pass: the next lookups are unresolved until the
// pass (or a live resolve) fills them.
func (c *attrCache) reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pods = map[string]podAttr{}
	c.loops = map[string]types.UID{}
}

func (c *attrCache) pod(key string) (podAttr, bool) {
	if c == nil {
		return podAttr{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	a, ok := c.pods[key]
	return a, ok
}

func (c *attrCache) setPod(key string, a podAttr) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pods[key] = a
}

func (c *attrCache) loop(key string) (types.UID, bool) {
	if c == nil {
		return "", false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	uid, ok := c.loops[key]
	return uid, ok
}

func (c *attrCache) setLoop(key string, uid types.UID) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loops[key] = uid
}

// Relay is the leader-elected manager Runnable that follows the audit streams,
// keeps the per-Loop Holder, and emits the F63 Q4 lines.
type Relay struct {
	// Source opens the pod-log follows (LogSource in the operator; a fake in
	// the specs). Required.
	Source Source
	// Discoverer lists the pods to follow. Required.
	Discoverer Discoverer
	// Attributor resolves a line to its Loop. Required.
	Attributor Attributor
	// Holder is where the per-Loop view is written. Required.
	Holder *Holder
	// Emit is the F63 output (os.Stdout in the operator). nil disables the
	// Q4 lines — only a test, or a deliberately silent install, has nil.
	Emit io.Writer
	// Iteration joins the F63 envelope's iteration from the Loop status at
	// emit time (the proxies cannot fill it). A nil function or an unreadable
	// Loop yields "unknown": the field is never empty (R31 I107 row 24).
	Iteration func(namespace, name string) string
	// Interval is the re-discovery period (default 30s).
	Interval time.Duration
	// Retry is the re-attach delay for a stream that ended or could not be
	// opened (default 5s). The specs shorten it.
	Retry time.Duration
	// Log is the relay's logger.
	Log logr.Logger

	// mu guards the engine stream's state, the workload set and the follower
	// table: every follower goroutine reports on the engine stream, and
	// discovery reads the table when a pod appears or goes away.
	mu sync.Mutex
	// engineHealthy is "an engine agent stream is attached": what makes a
	// count of 0 a fact rather than an absence.
	engineHealthy bool
	// engineFailed is "the engine stream could not be read on the node(s) we
	// know": a sandbox pod on such a node is UNKNOWN, never 0 (I32).
	engineFailedByNode map[string]bool
	// engineLineByNode marks the nodes whose engine stream has produced at
	// least one decoded alert line (owner D111): until then the stream is
	// attached but the count is still UNKNOWN, never 0.
	engineLineByNode map[string]bool
	// workloads maps a sandbox pod's Loop UID to the node it runs on, so an
	// engine pod's failure degrades only the Loops it serves (pi3 E6).
	workloads map[types.UID]string
	// followers holds the cancel func of every running stream, keyed
	// ns/pod/container. Discovery prunes a follower whose pod is gone (pi3 E2:
	// without it every deleted pod left a goroutine retrying forever).
	followers map[string]context.CancelFunc
	// startedAt is when the relay started: a sandbox pod created before it
	// cannot have had its whole life covered (pi3 E8).
	startedAt time.Time
	// attr caches the pod→Loop and Loop→UID resolutions (pi3 E5).
	attr *attrCache
}

// Start implements manager.Runnable. It returns when ctx is done.
func (r *Relay) Start(ctx context.Context) error {
	if r.Source == nil || r.Discoverer == nil || r.Attributor == nil || r.Holder == nil {
		// Not configured: there is nothing to follow. The operator always
		// configures it (cmd/main.go exits if it cannot); a bare test
		// reconciler does not.
		return nil
	}
	interval := r.Interval
	if interval <= 0 {
		interval = DefaultDiscoverInterval
	}
	r.mu.Lock()
	if r.attr == nil {
		r.attr = newAttrCache()
	}
	if r.followers == nil {
		r.followers = map[string]context.CancelFunc{}
	}
	if r.engineFailedByNode == nil {
		r.engineFailedByNode = map[string]bool{}
	}
	if r.engineLineByNode == nil {
		r.engineLineByNode = map[string]bool{}
	}
	if r.workloads == nil {
		r.workloads = map[types.UID]string{}
	}
	r.startedAt = time.Now()
	r.mu.Unlock()

	discover := func() {
		peers, err := r.Discoverer.Discover(ctx)
		if err != nil {
			// The streams already followed are unaffected, and the peers that
			// WERE listed are still used: a permissions problem on one source
			// must not blind the other two.
			//
			// R1 (F62 review round 2): an INCOMPLETE pass must not PRUNE. Discover
			// returns the peers of the sources that listed successfully, so a
			// transient List error on one source makes every pod of that source
			// look absent. Pruning on that cancels live followers, and the next
			// complete pass restarts them with since = nil — the replay filter
			// only runs when since != nil — so each restarted follower re-reads
			// TailLines and counts every Block again, then publishes Healthy. A
			// wrong number is the one thing this relay exists to prevent.
			//
			// The per-pass attribution cache is left alone for the same reason:
			// it is only rebuilt from a full read, and clearing it here would
			// throw away resolutions that are still valid. The next COMPLETE
			// pass resets it and prunes as usual.
			r.log().Error(err, "alert relay: pod discovery was incomplete (following what was listed; not pruning this pass)")
		} else {
			r.attr.reset()
		}
		var enginePeers int
		for _, peer := range peers {
			if peer.Kind == PeerEngine {
				enginePeers++
			}
		}
		current := map[string]struct{}{}
		for _, peer := range peers {
			key := peer.Namespace + "/" + peer.Pod + "/" + peer.Container
			current[key] = struct{}{}
			r.resolvePeer(ctx, peer)
			if peer.Kind == PeerWorkload {
				r.workloadSeen(ctx, peer, enginePeers > 0)
				continue
			}
		}
		for _, peer := range peers {
			if peer.Kind != PeerWorkload {
				key := peer.Namespace + "/" + peer.Pod + "/" + peer.Container
				r.startFollower(ctx, key, peer)
			}
		}
		if err != nil {
			// R1: a partial pass leaves every follower it did not see running.
			// They are counted from their own streams (which are still attached),
			// so nothing is lost by not pruning them here.
			return
		}
		r.pruneFollowers(current)
	}
	discover()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			r.pruneFollowers(nil)
			return nil
		case <-ticker.C:
			discover()
		}
	}
}

// startFollower launches the stream for a peer that is not being followed yet.
func (r *Relay) startFollower(ctx context.Context, key string, peer Peer) {
	r.mu.Lock()
	if _, ok := r.followers[key]; ok {
		r.mu.Unlock()
		return
	}
	fctx, cancel := context.WithCancel(ctx)
	r.followers[key] = cancel
	r.mu.Unlock()
	go r.follow(fctx, peer)
}

// pruneFollowers stops the streams whose pod is no longer discovered (pi3 E2).
// Without this a deleted proxy pod (recreated per Loop, constantly) left a
// goroutine retrying a log read that can only ever return NotFound.
func (r *Relay) pruneFollowers(current map[string]struct{}) {
	r.mu.Lock()
	var stale []context.CancelFunc
	for key, cancel := range r.followers {
		if _, ok := current[key]; ok {
			continue
		}
		stale = append(stale, cancel)
		delete(r.followers, key)
	}
	r.mu.Unlock()
	for _, cancel := range stale {
		cancel()
	}
}

// emittedIndex holds the hash of every raw line a follower accepted, with the
// attach that accepted it first (T-128).
type emittedIndex map[[sha256.Size]byte]int

// reread reports whether an EARLIER attach accepted this line, and records the
// line if it is new. An identical line within ONE attach is not a re-read: the
// proxies stamp their records to the second, so two requests in one second can
// give identical lines, and both count. The one tie is a new line identical to
// a line of an earlier attach: it is skipped, which can only undercount.
func (e emittedIndex) reread(line []byte, attach int) bool {
	key := sha256.Sum256(line)
	first, seen := e[key]
	if !seen {
		e[key] = attach
		return false
	}
	return first < attach
}

// follow keeps ONE pod container's stream attached: it reads lines until the
// stream ends (a rotation, a broken read), re-attaches from the last accepted
// alert, and retries a follow that could not be opened at all. It returns when
// the pod's follower is pruned or the manager stops.
//
// D118 (R51 P1): the REPLAY filter runs only at a reattach boundary — the few
// lines the re-attach re-reads at or below the last accepted time. KubeArmor
// timestamps are NOT monotonic: on the kind-ref run 10 agent log, 30% of the
// lines carry an updatedTime EARLIER than an earlier line. A per-line "not
// strictly after the last accepted" filter therefore dropped out-of-order
// lines mid-stream (6904 of 9092 real sandbox lines relayed), and a block
// among them undercounted a healthy Loop. After the boundary is passed (the
// first line strictly after the boundary time), every line is accepted.
// ADR-0016: a re-attach whose re-read still contains the last accepted line
// (the anchor) proves the boundary was covered — it is a resync, not a gap,
// and the gap is not latched. Every re-attach logs one V(1) outcome line
// (resynced / gap), including a clean EOF.
// T-128: a re-read never emits a line again that an earlier attach accepted.
// The resync ends the boundary filter, but the lines after the anchor can be
// out-of-order lines that were accepted before the stream ended; the emitted
// index skips them.
func (r *Relay) follow(ctx context.Context, peer Peer) {
	log := r.log().WithValues("pod", peer.Namespace+"/"+peer.Pod, "container", peer.Container)
	retry := r.Retry
	if retry <= 0 {
		retry = defaultFollowRetry
	}
	var since *time.Time
	// sinceAtMax maps the raw lines accepted AT the latest accepted time (the
	// replay filter skips them on a reattach even at the same instant). It is
	// reset whenever since moves to a later time. D118.
	var sinceAtMax map[string]struct{}
	// anchor is the raw bytes of the last line accepted at the max accepted
	// time — the same value that drives since/sinceAtMax (D118/I242). ADR-0016:
	// a re-attach whose re-read still contains this line proves the file kept
	// the tail from it on, so the re-read covers the whole disconnect window
	// and the re-attach is a resync, not a gap. It is updated wherever
	// since/sinceAtMax advance.
	var anchor string
	// emitted lives as long as the follower, because a disconnect, and so the
	// re-read window, has no upper bound (T-128).
	emitted := emittedIndex{}
	attach := 0
	attached := false
	for {
		if ctx.Err() != nil {
			return
		}
		rc, err := r.Source.Follow(ctx, peer.Namespace, peer.Pod, peer.Container, since)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			// The stream never opened. Before the first attach that is
			// UNKNOWN for the affected Loop(s) — never 0 (I32).
			if !attached {
				r.degraded(ctx, peer, HealthUnavailable, ReasonStreamUnavailable)
			}
			log.V(1).Info("alert relay: follow failed; retrying", "error", err.Error(), "attached", attached)
			if !sleepCtx(ctx, retry) {
				return
			}
			continue
		}
		attached = true
		attach++
		r.attachedNow(ctx, peer)
		// gapPending: this is a RE-attach (since != nil) and the first line
		// that is not a replay decides whether the window is provable. The rule
		// (design F62): a first line later than the last accepted alert is a
		// gap → Unknown, never a smaller number. D118 keeps this rule EXACTLY
		// as it was: the skip branches below are no-ops (continue) on the
		// skipped lines, so the first NON-REPLAYED line of a reattach is what
		// trips it. ADR-0016: a re-attach whose re-read contains the anchor is
		// provable — the anchor line is skipped without tripping it (resync),
		// and every re-attach logs one V(1) outcome line (resynced / gap),
		// including a clean EOF.
		gapPending := since != nil
		// boundary is this attach's reattach point (nil on the first attach):
		// lines at or before it may be replays of lines already accepted; the
		// first line strictly AFTER it ends the filter for this attach (D118).
		var boundary *time.Time
		var boundarySeen map[string]struct{}
		// attachSeenAtBoundary: the raw lines accepted at this attach's
		// boundary instant so far — the in-attach dedup for a replayed
		// copy (D118).
		attachSeenAtBoundary := map[string]struct{}{}
		if since != nil {
			boundary = since
			boundarySeen = maps.Clone(sinceAtMax)
		}
		failures := 0
		scanner := bufio.NewScanner(rc)
		scanner.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
		for scanner.Scan() {
			al, kind := ClassifyLine(scanner.Bytes())
			if kind == LineNoise {
				// Ordinary container output (startup noise, unrelated JSON):
				// not an audit record, so not a decode failure (pi3 E1).
				continue
			}
			if kind == LineMalformed {
				failures++
				if failures >= maxDecodeFailures {
					r.degraded(ctx, peer, HealthGap, ReasonUndecodable)
				}
				continue
			}
			failures = 0
			if boundary != nil {
				// D118: the replay filter applies ONLY at this reattach
				// boundary (sinceTime is inclusive of the last accepted line).
				switch {
				case al.Time.Before(*boundary):
					// An earlier instant: a replayed line (KubeArmor
					// timestamps are not monotonic, so this is the ONLY time
					// test mid-attach — out-of-order lines are real alerts).
					continue
				case !al.Time.After(*boundary):
					// The boundary instant itself: skip the raw lines already
					// accepted at that time before this attach (a real re-read
					// replays them) and duplicates within this attach (a stream
					// that redelivers a line counts it once); any other line at
					// the same time is a new alert.
					raw := string(scanner.Bytes())
					if raw == anchor {
						// ADR-0016: the re-read contains the last accepted line,
						// so the file kept the tail from that point on and every
						// line emitted after the anchor is in this re-read: the
						// boundary is provably covered (resync). Skip the anchor
						// itself (a replay of an accepted line), end the filter,
						// and suppress the gap for this attach — attachedNow has
						// already cleared the node's flag, so the node is healthy
						// again with no restart.
						boundary = nil
						gapPending = false
						log.V(1).Info("alert relay: re-attach resynced at the last accepted line")
						continue
					}
					if _, seen := boundarySeen[raw]; seen {
						continue
					}
					if _, dup := attachSeenAtBoundary[raw]; dup {
						continue
					}
					attachSeenAtBoundary[raw] = struct{}{}
				default:
					// First line after the boundary: the re-read is exhausted,
					// the filter stops for this attach.
					boundary = nil
				}
				if gapPending {
					r.degraded(ctx, peer, HealthGap, ReasonStreamGap)
					gapPending = false
					log.V(1).Info("alert relay: re-attach gap: last accepted line not present in the re-read")
				}
			}
			if emitted.reread(scanner.Bytes(), attach) {
				// T-128: already emitted and counted on an earlier attach.
				continue
			}
			if since == nil || al.Time.After(*since) {
				// MAX update: KubeArmor lines are out of order (D118), so a
				// late-arriving earlier instant must not pull the reattach
				// window backwards.
				since = &al.Time
				sinceAtMax = map[string]struct{}{string(scanner.Bytes()): {}}
				anchor = string(scanner.Bytes())
			} else {
				// I242: only the max instant is the reattach boundary. A line
				// strictly earlier than the max is not a replay candidate (the
				// filter's Before branch already drops it), and adding it here
				// would grow the set without bound and could dedup the wrong line
				// at the boundary.
				if al.Time.Equal(*since) {
					if sinceAtMax == nil {
						sinceAtMax = map[string]struct{}{}
					}
					sinceAtMax[string(scanner.Bytes())] = struct{}{}
					anchor = string(scanner.Bytes())
				}
			}
			r.accept(ctx, peer, al)
			if peer.Kind == PeerEngine {
				r.markEngineLine(peer)
			}
		}
		if err := scanner.Err(); err != nil && ctx.Err() == nil {
			log.V(1).Info("alert relay: stream read ended", "error", err.Error())
		}
		if gapPending {
			// The re-read ended before any new line arrived: the anchor was not
			// in the re-read. ADR-0016: the outcome line is still logged — a
			// clean EOF logs nothing else, and the T-65 diagnosis had to rely on
			// the ABSENCE of log lines.
			log.V(1).Info("alert relay: re-attach gap: last accepted line not present in the re-read")
		}
		_ = rc.Close()
		if !sleepCtx(ctx, retry) {
			return
		}
	}
}

// resolvePeer caches a discovered pod's attribution for this pass (pi3 E5).
func (r *Relay) resolvePeer(ctx context.Context, peer Peer) {
	ns, name, ok := r.Attributor.PodLoop(ctx, peer.Namespace, peer.Pod)
	key := peer.Namespace + "/" + peer.Pod
	if !ok || name == "" {
		r.attr.setPod(key, podAttr{resolved: true})
		return
	}
	uid, haveUID := r.loopUID(ctx, ns, name)
	r.attr.setPod(key, podAttr{loopNS: ns, loopName: name, uid: uid, resolved: haveUID})
}

// loopUID resolves and caches a Loop's UID.
func (r *Relay) loopUID(ctx context.Context, namespace, name string) (types.UID, bool) {
	key := namespace + "/" + name
	if uid, ok := r.attr.loop(key); ok {
		return uid, uid != ""
	}
	uid, ok := r.Attributor.LoopUID(ctx, namespace, name)
	if !ok {
		// Cache the miss for this pass so a burst of alerts for a Loop that is
		// gone does not re-read the API per line.
		uid = ""
	}
	r.attr.setLoop(key, uid)
	return uid, uid != ""
}

// accept attributes one alert and records it: the per-Loop count (F62) and the
// Q4 line (F63). An alert that cannot be attributed is counted as unattributed
// and still emitted (with no Loop), never guessed.
func (r *Relay) accept(ctx context.Context, peer Peer, al Alert) {
	// T-82: credential values in the argv/resource/detail text (an
	// Authorization header, URL userinfo) are removed here, before any sink
	// sees the alert: the audit line, the Record and learn summary, and the
	// latest target the Loop's condition quotes. Since T-83 the operator's own
	// scripts keep credentials off argv; this stays the only layer for
	// user-authored acceptance checks, whose argv the operator does not build.
	al = redactAlert(al)
	al.Source = firstNonEmpty(al.Source, peer.Source)
	loopNS, loopName := al.LoopNamespace, al.Loop
	var uid types.UID
	switch {
	case loopName != "":
		// The proxy records already know their Loop.
		uid, _ = r.loopUID(ctx, loopNS, loopName)
	case al.Pod != "":
		// The engine's line names the SANDBOX pod; the Loop comes from the
		// operator-set label on that pod, resolved once per pod (E5).
		key := al.Namespace + "/" + al.Pod
		attr, ok := r.attr.pod(key)
		if !ok {
			r.resolvePeer(ctx, Peer{Namespace: al.Namespace, Pod: al.Pod})
			attr, _ = r.attr.pod(key)
		}
		loopNS, loopName, uid = attr.loopNS, attr.loopName, attr.uid
	}
	if uid == "" {
		// D117 (R50 I232): the first attach re-reads up to the recent agent
		// lines, including ones from Loops that no longer exist. A line OLDER
		// than this relay's own start is still emitted to the audit trail (the
		// line above does not change), but it is NOT counted as unattributed.
		if !al.Time.Before(r.startedAt) {
			r.Holder.noteUnattributed()
		}
		r.emit(al, "", "", unattributedDetail(loopName, al))
		return
	}
	r.Holder.observe(uid, al)
	// D119 = (b) (R51 I236): the learns-relevant records (the sandbox pod's
	// Process/File and the egress connects) are kept in the bounded per-Loop
	// learn summary, so `cox policy suggest` does not depend on log retention.
	rec := r.buildRecord(al, loopName, loopNS, al.Detail)
	if LearnRelevant(rec) {
		r.Holder.addLearn(uid, rec)
	}
	r.emit(al, loopName, loopNS, al.Detail)
}

// unattributedDetail renders the F63 detail for an alert the relay could not
// attribute: the line is still emitted (every alert is), with the reason.
func unattributedDetail(loopName string, al Alert) string {
	detail := "unattributed"
	if loopName != "" {
		detail += ": loop " + loopName + " not found"
	}
	if al.Namespace != "" || al.Pod != "" {
		detail += ": workload " + al.Namespace + "/" + al.Pod
	}
	if al.Detail != "" {
		detail += "; " + al.Detail
	}
	return detail
}

// emit writes the F63 line for one alert. iteration is joined from the Loop
// status at this moment (the proxies cannot fill it); an empty join is written
// as "unknown" so the field is never empty (R31 I107 row 24).
func (r *Relay) emit(al Alert, loopName, loopNS, detail string) {
	if r.Emit == nil {
		return
	}
	rec := r.buildRecord(al, loopName, loopNS, detail)
	if err := WriteRecord(r.Emit, rec); err != nil {
		r.log().V(1).Info("alert relay: could not write the audit line", "error", err.Error())
	}
}

// buildRecord builds the Q4 envelope for one alert exactly as emit writes it:
// the same fields, so the learn summary's records and the emitted lines agree.
// (D119 = (b) step 1 factors the construction out of emit without changing
// emit's output.)
func (r *Relay) buildRecord(al Alert, loopName, loopNS, detail string) Record {
	iteration := "unknown"
	if loopName != "" && r.Iteration != nil {
		if it := r.Iteration(loopNS, loopName); it != "" {
			iteration = it
		}
	}
	return Record{
		Time:      al.Time.UTC().Format(time.RFC3339Nano),
		Loop:      loopName,
		Namespace: firstNonEmpty(loopNS, al.Namespace),
		Iteration: iteration,
		Source:    al.Source,
		Action:    al.Action,
		Target:    al.Target,
		Verdict:   al.Verdict(),
		Detail:    detail,
	}
}

// attachedNow records a successful attach: the engine stream's state for the
// sandbox pods on its node, or one proxy pod's Loop.
func (r *Relay) attachedNow(ctx context.Context, peer Peer) {
	if peer.Kind == PeerEngine {
		r.mu.Lock()
		// The engine log carries every sandbox's alerts ON ITS NODE, so a live
		// engine stream is what lets such a Loop's count be 0 rather than
		// unknown. A Loop whose stream was already degraded to a GAP stays
		// degraded in the holder (fail-closed — the count is genuinely
		// incomplete, I32); its condition recovers as a lower bound
		// (ADR-0016 layer 2). The relay's own node flag, latched by a prior
		// gap, is cleared here by the successful attach: it had stayed
		// degraded until the re-attach proved the boundary (anchor present —
		// ADR-0016). An Unavailable one may recover (a full re-read is
		// complete evidence — pi3 E6).
		r.engineHealthy = true
		delete(r.engineFailedByNode, peer.Node)
		sawLine := r.engineLineByNode[peer.Node]
		uids := make([]types.UID, 0, len(r.workloads))
		for uid, node := range r.workloads {
			if peer.Node == "" || node == "" || node == peer.Node {
				uids = append(uids, uid)
			}
		}
		r.mu.Unlock()
		for _, uid := range uids {
			if sawLine {
				r.Holder.noteHealthy(uid)
			} else {
				// The stream is attached but has not produced a line yet:
				// the count is still UNKNOWN, never 0 (owner D111).
				r.Holder.degrade(uid, HealthUnavailable, ReasonNoAlerts)
			}
		}
		return
	}
	if peer.Kind == PeerWorkload {
		return
	}
	// A proxy stream is NOT evidence about the engine (pi3 E3): its being
	// readable says nothing about whether blocks reached us, so it must not on
	// its own make a Loop healthy. It only feeds the count of proxy-side blocks.
	if r.engineOK(peer.Node) {
		if uid := r.peerLoopUID(ctx, peer); uid != "" {
			r.Holder.noteHealthy(uid)
		}
	}
}

// degraded records a stream the relay cannot trust.
func (r *Relay) degraded(ctx context.Context, peer Peer, health Health, reason string) {
	if peer.Kind == PeerEngine {
		r.mu.Lock()
		r.engineFailedByNode[peer.Node] = true
		// The engine pod serves ONE node: degrade only the Loops whose sandbox
		// runs there, not every Loop in the cluster (pi3 E6a).
		var uids []types.UID
		for uid, node := range r.workloads {
			if peer.Node == "" || node == "" || node == peer.Node {
				uids = append(uids, uid)
			}
		}
		r.mu.Unlock()
		for _, uid := range uids {
			r.Holder.degrade(uid, health, reason)
		}
		return
	}
	if uid := r.peerLoopUID(ctx, peer); uid != "" {
		r.Holder.degrade(uid, health, reason)
	}
}

// engineOK reports whether an engine stream is attached AND has produced a
// decoded alert line for the given node (owner D111). When node is empty, a
// line seen on any node suffices.
func (r *Relay) engineOK(node string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.engineHealthy {
		return false
	}
	if node == "" {
		for _, ok := range r.engineLineByNode {
			if ok {
				return true
			}
		}
		return false
	}
	return r.engineLineByNode[node] && !r.engineFailedByNode[node]
}

// markEngineLine remembers the first decoded engine line for the node and
// marks the Loops it serves healthy (owner D111: an attached engine stream
// proves nothing until it has actually produced a line).
func (r *Relay) markEngineLine(peer Peer) {
	r.mu.Lock()
	first := !r.engineLineByNode[peer.Node]
	if first {
		r.engineLineByNode[peer.Node] = true
	}
	uids := make([]types.UID, 0, len(r.workloads))
	for uid, node := range r.workloads {
		if peer.Node == "" || node == "" || node == peer.Node {
			uids = append(uids, uid)
		}
	}
	r.mu.Unlock()
	if first {
		for _, uid := range uids {
			r.Holder.noteHealthy(uid)
		}
	}
}

// workloadSeen records a sandbox pod: with the engine stream attached on its
// node, this is the evidence that makes "0 blocked actions" a fact rather than
// an absence. Without it, the Loop's count is UNKNOWN (the engine cannot be
// read), and a sandbox that predates the relay is never claimed as complete
// (pi3 E8).
func (r *Relay) workloadSeen(ctx context.Context, peer Peer, engineDiscovered bool) {
	uid := r.peerLoopUID(ctx, peer)
	if uid == "" {
		return
	}
	r.mu.Lock()
	r.workloads[uid] = peer.Node
	engineHealthy := r.engineHealthy
	failed := r.engineFailedByNode[peer.Node]
	sawLine := r.engineLineByNode[peer.Node]
	if peer.Node == "" {
		failed = len(r.engineFailedByNode) > 0
		for _, ok := range r.engineLineByNode {
			if ok {
				sawLine = true
				break
			}
		}
	}
	r.mu.Unlock()
	switch {
	case engineHealthy && !failed:
		if !sawLine {
			// The stream attached but has produced no alert line yet: the
			// count is still UNKNOWN, never 0 (owner D111).
			r.Holder.degrade(uid, HealthUnavailable, ReasonNoAlerts)
			return
		}
		if !peer.Created.IsZero() && peer.Created.Before(r.startedAt) {
			// The sandbox existed before the relay did: its earlier life was
			// not observed, so this is a gap, not a complete count (pi3 E8).
			r.Holder.degrade(uid, HealthGap, ReasonStreamGap)
			return
		}
		r.Holder.noteHealthy(uid)
	case failed:
		// The engine stream on this node was found and could not be read: the
		// count for this Loop is UNKNOWN, never 0 (I32).
		r.Holder.degrade(uid, HealthUnavailable, ReasonStreamUnavailable)
	case engineDiscovered:
		// An engine pod exists and its stream has not attached yet: "no news
		// yet" — writing nothing is right (and the attach, or its failure,
		// decides on a later pass).
	default:
		// Sandbox pods but no engine pod at all: the engine is absent, which is
		// a fact about the count, not an absence of information.
		r.Holder.degrade(uid, HealthUnavailable, ReasonEngineUnavailable)
	}
}

// peerLoopUID resolves a discovered pod's Loop UID through the cached
// attribution (E5), then the Loop object.
func (r *Relay) peerLoopUID(ctx context.Context, peer Peer) types.UID {
	if peer.Pod == "" || r.Attributor == nil {
		return ""
	}
	key := peer.Namespace + "/" + peer.Pod
	attr, ok := r.attr.pod(key)
	if !ok {
		r.resolvePeer(ctx, peer)
		attr, _ = r.attr.pod(key)
	}
	if attr.uid != "" {
		return attr.uid
	}
	if attr.loopName == "" {
		return ""
	}
	uid, _ := r.loopUID(ctx, attr.loopNS, attr.loopName)
	return uid
}

// log returns the relay's logger.
func (r *Relay) log() logr.Logger {
	if r.Log.GetSink() == nil {
		return logr.Discard()
	}
	return r.Log
}

// sleepCtx sleeps for d unless ctx ends first (true when the sleep completed).
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ErrNotConfigured is returned by the concrete sources when their client is
// missing (a wiring mistake, surfaced instead of silently following nothing).
var ErrNotConfigured = errors.New("alerts: source is not configured")
