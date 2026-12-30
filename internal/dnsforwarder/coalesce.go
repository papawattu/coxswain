package dnsforwarder

import (
	"fmt"
	"time"
)

// coalesceWindow is the per-Loop window within which a run of IDENTICAL
// queries (same name, qtype, rcode, answers) coalesces into one audit line
// carrying a count=N field. A query with a different tuple is always recorded
// on its own. A flood of identical queries yields one line per window
// (carrying the count), and the line rate is otherwise bounded by the number
// of DISTINCT names — so the names and answers I284 asks for are never
// dropped; a rate limit that drops lines is not the right bound here.
const coalesceWindow = 5 * time.Second

// QueryTuple is the identity of a DNS query for coalescing: the queried name,
// the qtype, the rcode, the answers and the client address. Two queries with
// the same tuple are identical (they coalesce into one line with a count);
// a query with a different tuple is always recorded on its own.
//
// The A/AAAA round-robin of a modern resolver produces two DIFFERENT tuples
// for the same name (different qtype/answers), so they are intentionally
// separate lines — the answers differ, so they are different audit events
// (the kind log's alternating AAAA/A lines for one name are the expected
// shape, not a coalescing bug).
type QueryTuple struct {
	// Name is the queried name.
	Name string
	// QType is the query type (A, AAAA, CNAME, …).
	QType string
	// RCode is the response code (NOERROR, NXDOMAIN, SERVFAIL, …).
	RCode string
	// Answers is the answer summary (the A/AAAA records; the CNAME targets).
	// Empty for a NXDOMAIN/SERVFAIL (the rcode is the signal there).
	Answers string
	// From is the querying client's address (the sandbox pod and the verify
	// pod have different IPs, so their queries for the same name stay
	// distinguishable in the audit trail — and coalesce separately).
	// Empty in tests that do not model a client.
	From string
	// Reason says why the forwarder refused the query. Empty for a query that it did
	// not refuse.
	Reason string
}

// maxRefusedPending limits the refused queries that are pending at one time. The client
// chooses those names, so their number has no other limit. The queries over the limit are
// counted in one line (overLimit). Queries that are not refused have a limited number of
// names: the list and its search forms.
const maxRefusedPending = 50

// maxTargetLen limits the name in a line. A complete DNS name has at most 253 characters;
// only a name with escaped bytes is longer.
const maxTargetLen = 253

// overLimit is the tuple of the refused queries over maxRefusedPending.
var overLimit = QueryTuple{Name: "(other names)", QType: "any", RCode: "REFUSED", Reason: "too-many-names"}

// pendingQuery is a run of coalesced identical queries awaiting emission.
type pendingQuery struct {
	tuple QueryTuple
	count int
	since time.Time
}

// Coalescer bounds the forwarder's line rate without dropping names. It is
// per-Loop (one per forwarder pod). It is not safe for concurrent use; the
// forwarder serialises queries through it (one goroutine per upstream reply).
type Coalescer struct {
	now    func() time.Time
	window time.Duration
	pend   map[QueryTuple]*pendingQuery
	// refused is the number of refused queries in pend, without overLimit.
	refused int
}

// NewCoalescer returns a Coalescer with the production window (5 s) and the
// wall clock. Tests inject a clock + a window.
func NewCoalescer() *Coalescer {
	return &Coalescer{now: time.Now, window: coalesceWindow, pend: make(map[QueryTuple]*pendingQuery)}
}

// Record processes one query at now. It returns the audit lines to emit — at
// most one per call: the PREVIOUSLY-pending line for this tuple, if its window
// has closed (a fixed window from the run's first query, not a sliding one).
// A query that falls inside the pending window coalesces (its count is folded
// in) and emits nothing; the pending line is emitted when the next
// different-window query for the same tuple arrives or Flush is called.
//
// The window is fixed (anchored at the run's first query) so a continuous
// flood of identical queries still yields one line per window — it does not
// slide the window forward on every identical query, which would delay
// emission indefinitely under a sustained flood.
func (c *Coalescer) Record(t QueryTuple) []AuditRecord {
	now := c.now()
	if len(t.Name) > maxTargetLen {
		t.Name = t.Name[:maxTargetLen] + "..."
	}
	p, ok := c.pend[t]
	if !ok && t.Reason != "" && c.refused >= maxRefusedPending {
		t = overLimit
		p, ok = c.pend[t]
	}
	if ok && now.Sub(p.since) < c.window {
		p.count++ // coalesce: identical tuple inside the window
		return nil
	}
	var out []AuditRecord
	if ok {
		// The window has closed: emit the previous run's line (with its count).
		out = append(out, c.line(p))
		c.remove(t)
	}
	c.pend[t] = &pendingQuery{tuple: t, count: 1, since: now}
	if countsAsRefused(t) {
		c.refused++
	}
	return out
}

func countsAsRefused(t QueryTuple) bool { return t.Reason != "" && t != overLimit }

func (c *Coalescer) remove(t QueryTuple) {
	delete(c.pend, t)
	if countsAsRefused(t) {
		c.refused--
	}
}

// Flush emits any pending lines (the forwarder calls it on shutdown). It is
// idempotent: a Flush with nothing pending emits nothing.
func (c *Coalescer) Flush() []AuditRecord {
	if len(c.pend) == 0 {
		return nil
	}
	var out []AuditRecord
	for _, p := range c.pend {
		out = append(out, c.line(p))
		c.remove(p.tuple)
	}
	return out
}

// Sweep emits only the pending runs whose WINDOW HAS CLOSED (now - since >=
// window); younger runs stay pending. The forwarder's periodic ticker calls
// Sweep (not Flush): a periodic Flush every second would emit every run after
// ~1 s, defeating the documented 5 s coalesce window (the effective window
// would be the flush interval, not the window).
func (c *Coalescer) Sweep() []AuditRecord {
	now := c.now()
	var out []AuditRecord
	for t, p := range c.pend {
		if now.Sub(p.since) >= c.window {
			out = append(out, c.line(p))
			c.remove(t)
		}
	}
	return out
}

// line renders the coalesced run as a single audit line. The detail carries
// the qtype, the rcode, the answers, the client address and the count (count=N
// is present only when more than one query coalesced, so a lone query reads
// plainly). Time is the run's FIRST query (p.since — the query time the audit
// is about), not the emission time.
func (c *Coalescer) line(p *pendingQuery) AuditRecord {
	detail := fmt.Sprintf("qtype=%s rcode=%s", p.tuple.QType, p.tuple.RCode)
	if p.tuple.Answers != "" {
		detail += " answers=" + p.tuple.Answers
	}
	verdict := ""
	if p.tuple.Reason != "" {
		verdict = VerdictBlocked
		detail += " reason=" + p.tuple.Reason
	}
	if p.tuple.From != "" {
		detail += " from=" + p.tuple.From
	}
	if p.count > 1 {
		detail += fmt.Sprintf(" count=%d", p.count)
	}
	return AuditRecord{
		Time:    p.since.UTC().Format(time.RFC3339),
		Action:  ActionQuery,
		Target:  p.tuple.Name,
		Verdict: verdict,
		Source:  Source,
		Detail:  detail,
	}
}
