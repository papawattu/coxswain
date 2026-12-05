package dnsforwarder

import (
	"testing"
	"time"
)

// testCoalescer returns a Coalescer with a controllable clock (the returned
// setter) and a fixed 1s window (shorter than the production 5s so the tests
// can step the clock across windows without sleeping).
func testCoalescer(t *testing.T) (*Coalescer, func(time.Time)) {
	t.Helper()
	var now time.Time
	c := &Coalescer{now: func() time.Time { return now }, window: time.Second, pend: make(map[QueryTuple]*pendingQuery)}
	return c, func(d time.Time) { now = d }
}

// tuple builds an A/NOERROR query tuple (the tests only vary name and
// answers; every query in this package is an A query that the stub upstream
// answers with NOERROR).
func tuple(name, answers string) QueryTuple {
	return QueryTuple{Name: name, QType: "A", RCode: "NOERROR", Answers: answers}
}

func detailOf(recs []AuditRecord) string {
	if len(recs) == 0 {
		return "<none>"
	}
	return recs[len(recs)-1].Detail
}

func TestCoalesceIdenticalWithinWindow(t *testing.T) {
	c, set := testCoalescer(t)
	a := tuple("a.example.com", "10.0.0.1")
	set(time.Unix(0, 0))
	if got := c.Record(a); len(got) != 0 {
		t.Fatalf("first query emits nothing (it is buffered), got %d lines", len(got))
	}
	// Two identical queries inside the 1s window: coalesce, no line.
	if got := c.Record(a); len(got) != 0 {
		t.Fatalf("identical query inside the window coalesces, got %d lines", len(got))
	}
	if got := c.Record(a); len(got) != 0 {
		t.Fatalf("identical query inside the window coalesces, got %d lines", len(got))
	}
	// Flush emits the coalesced run as ONE line with count=3.
	fl := c.Flush()
	if len(fl) != 1 {
		t.Fatalf("the coalesced run emits one line, got %d", len(fl))
	}
	if fl[0].Target != "a.example.com" {
		t.Fatalf("target = %q, want a.example.com", fl[0].Target)
	}
	if fl[0].Source != Source {
		t.Fatalf("source = %q, want %q", fl[0].Source, Source)
	}
	want := "qtype=A rcode=NOERROR answers=10.0.0.1 count=3"
	if fl[0].Detail != want {
		t.Fatalf("detail = %q, want %q", fl[0].Detail, want)
	}
}

func TestCoalesceDistinctTuplesAlwaysRecorded(t *testing.T) {
	c, set := testCoalescer(t)
	a := tuple("a.example.com", "10.0.0.1")
	b := tuple("b.example.com", "10.0.0.2")
	set(time.Unix(0, 0))
	_ = c.Record(a) // buffer a
	// A DIFFERENT tuple (b) is always recorded on its own: it emits a's line
	// (a's window... a was recorded at t=0, b at t=0.2s, a's window (1s) has
	// NOT closed, so a is still pending — but b is a NEW tuple, so it is
	// buffered separately. Both are emitted on Flush.
	set(time.Unix(0, int64(0.2*float64(time.Second))))
	_ = c.Record(b)
	fl := c.Flush()
	if len(fl) != 2 {
		t.Fatalf("two distinct tuples emit two lines, got %d", len(fl))
	}
	// Each is recorded on its own (no coalescing across distinct names).
	sawA, sawB := false, false
	for _, r := range fl {
		switch r.Target {
		case "a.example.com":
			sawA = true
			if r.Detail != "qtype=A rcode=NOERROR answers=10.0.0.1" {
				t.Fatalf("a's line must not carry a count (a lone query), got %q", r.Detail)
			}
		case "b.example.com":
			sawB = true
		}
	}
	if !sawA || !sawB {
		t.Fatalf("both distinct tuples must be recorded: sawA=%v sawB=%v", sawA, sawB)
	}
}

func TestCoalesceFixedWindowEmitsPerWindow(t *testing.T) {
	c, set := testCoalescer(t)
	a := tuple("a.example.com", "10.0.0.1")
	set(time.Unix(0, 0))
	_ = c.Record(a) // run 1 starts at t=0
	set(time.Unix(0, int64(0.5*float64(time.Second))))
	_ = c.Record(a) // still inside run 1's window (1s): coalesce
	// Step PAST run 1's fixed window (t=1.5s > t=0 + 1s): the previous run is
	// emitted (count=2) and a NEW run starts.
	set(time.Unix(0, int64(1.5*float64(time.Second))))
	got := c.Record(a)
	if len(got) != 1 {
		t.Fatalf("a query past the fixed window emits the previous run's line, got %d", len(got))
	}
	want := "qtype=A rcode=NOERROR answers=10.0.0.1 count=2"
	if detailOf(got) != want {
		t.Fatalf("previous run's line = %q, want %q", detailOf(got), want)
	}
	// The new run (count=1) is buffered; Flush emits it (no count for a lone).
	fl := c.Flush()
	if len(fl) != 1 || fl[0].Detail != "qtype=A rcode=NOERROR answers=10.0.0.1" {
		t.Fatalf("new run flushes as one lone line, got %v", detailOf(fl))
	}
}

func TestCoalesceWindowDoesNotSlide(t *testing.T) {
	c, set := testCoalescer(t)
	a := tuple("a.example.com", "10.0.0.1")
	// A sustained flood: identical queries every 0.4s. The window is FIXED
	// (anchored at the run's first query), so it does NOT slide — the run's
	// line is emitted once the fixed window (1s) has closed, not indefinitely
	// deferred by the flood.
	set(time.Unix(0, 0))
	_ = c.Record(a) // t=0 (run anchored)
	set(time.Unix(0, int64(0.4*float64(time.Second))))
	_ = c.Record(a) // t=0.4 (inside the fixed window from t=0)
	set(time.Unix(0, int64(0.8*float64(time.Second))))
	_ = c.Record(a) // t=0.8 (still inside the fixed window from t=0)
	// t=1.4 is PAST the fixed window from t=0 (1s): the run (count=3) is
	// emitted. If the window slid on every identical query, the window would
	// be anchored at t=0.8 and this query (t=1.4) would still be inside it —
	// deferring the line. The fixed window guarantees emission here.
	set(time.Unix(0, int64(1.4*float64(time.Second))))
	got := c.Record(a)
	if len(got) != 1 {
		t.Fatalf("the fixed window emits the run once it has closed even under a flood, got %d", len(got))
	}
	if want := "qtype=A rcode=NOERROR answers=10.0.0.1 count=3"; detailOf(got) != want {
		t.Fatalf("flood run's line = %q, want %q", detailOf(got), want)
	}
}

func TestCoalesceFlushIdempotent(t *testing.T) {
	c, set := testCoalescer(t)
	set(time.Unix(0, 0))
	if fl := c.Flush(); len(fl) != 0 {
		t.Fatalf("Flush with nothing pending emits nothing, got %d", len(fl))
	}
	c.Record(tuple("a.example.com", "10.0.0.1"))
	if fl := c.Flush(); len(fl) != 1 {
		t.Fatalf("Flush emits the pending run, got %d", len(fl))
	}
	if fl := c.Flush(); len(fl) != 0 {
		t.Fatalf("Flush after emission is empty, got %d", len(fl))
	}
}
