package dnsforwarder

import (
	"fmt"
	"strings"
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

// TestCoalesceSweepOnlyEmitsClosedWindows pins the P3-1 fix: the periodic
// sweep must emit ONLY runs whose window has closed. An unconditional
// Flush on the 1 s ticker made the effective coalesce window ~1 s, not the
// documented 5 s — identical queries recorded at t=0 and t=0.9 s coalesced
// into one line only because no ticker tick separated them; the sweep keeps
// them pending until the window (1 s here) has genuinely closed.
func TestCoalesceSweepOnlyEmitsClosedWindows(t *testing.T) {
	c, set := testCoalescer(t)
	a := tuple("a.example.com", "10.0.0.1")
	set(time.Unix(0, 0))
	c.Record(a)
	// Inside the window: the sweep must NOT emit the run (it is still
	// coalescing).
	set(time.Unix(0, int64(0.9*float64(time.Second))))
	if got := c.Sweep(); len(got) != 0 {
		t.Fatalf("a sweep inside the window emits nothing, got %d lines", len(got))
	}
	// The window is closed: the sweep emits the run.
	set(time.Unix(0, int64(1.1*float64(time.Second))))
	if got := c.Sweep(); len(got) != 1 {
		t.Fatalf("a sweep past the window emits the run, got %d lines", len(got))
	}
	// A new run stays pending until ITS window closes.
	set(time.Unix(0, int64(1.2*float64(time.Second))))
	c.Record(a)
	set(time.Unix(0, int64(1.5*float64(time.Second))))
	if got := c.Sweep(); len(got) != 0 {
		t.Fatalf("the new run is still inside its window, got %d lines", len(got))
	}
}

// TestCoalesceLineStampsQueryTime pins the P3-3 fix: the audit line's time is
// the run's FIRST query (the query time the audit is about), not the emission
// time. A run recorded at t=0 and flushed at t=30 s must carry t=0.
func TestCoalesceLineStampsQueryTime(t *testing.T) {
	c, set := testCoalescer(t)
	set(time.Unix(0, 0))
	c.Record(tuple("a.example.com", "10.0.0.1"))
	set(time.Unix(30, 0))
	fl := c.Flush()
	if len(fl) != 1 {
		t.Fatalf("the run flushes, got %d lines", len(fl))
	}
	if fl[0].Time != time.Unix(0, 0).UTC().Format(time.RFC3339) {
		t.Fatalf("the line's time must be the query time (1970-01-01T00:00:00Z), not the emission time, got %q", fl[0].Time)
	}
}

// TestCoalesceDistinctClientsStaySeparate pins the client-address identity:
// the same name/qtype/rcode/answers from TWO different clients (the sandbox
// pod and the verify pod) are different tuples — separate lines, each tagged
// with its client, so the audit can tell them apart.
func TestCoalesceDistinctClientsStaySeparate(t *testing.T) {
	c, set := testCoalescer(t)
	set(time.Unix(0, 0))
	c.Record(QueryTuple{Name: "a.example.com", QType: "A", RCode: "NOERROR", Answers: "10.0.0.1", From: "10.244.0.5"})
	c.Record(QueryTuple{Name: "a.example.com", QType: "A", RCode: "NOERROR", Answers: "10.0.0.1", From: "10.244.0.9"})
	fl := c.Flush()
	if len(fl) != 2 {
		t.Fatalf("two clients' identical queries stay separate lines, got %d", len(fl))
	}
	for _, r := range fl {
		if !strings.Contains(r.Detail, "from=10.244.0.") {
			t.Fatalf("each line carries its client address, got %q", r.Detail)
		}
	}
}

func TestLongNameIsCut(t *testing.T) {
	c, _ := testCoalescer(t)
	fits := strings.Repeat("a", maxTargetLen)
	c.Record(tuple(fits, ""))
	c.Record(tuple(fits+"bcd", ""))
	got := map[string]bool{}
	for _, r := range c.Flush() {
		got[r.Target] = true
	}
	if len(got) != 2 || !got[fits] || !got[fits+"..."] {
		t.Errorf("targets %v, want the name that fits and the name that is cut", got)
	}
}

// TestRefusedNamesAreCountedAgain pins that the maxRefusedPending limit on
// refused names starts again after the pending lines are written: the Coalescer
// writes at most maxRefusedPending refused names one by one and folds the rest
// into "(other names)"; once those lines are emitted, the next refused name is
// tracked on its own again.
func TestRefusedNamesAreCountedAgain(t *testing.T) {
	t.Run("Flush", func(t *testing.T) {
		c, set := testCoalescer(t)
		set(time.Unix(0, 0))
		for i := 0; i <= maxRefusedPending; i++ {
			c.Record(QueryTuple{Name: fmt.Sprintf("r%d.example.com", i), QType: "A", RCode: "REFUSED", Reason: "forbidden"})
		}
		// Empty the Coalescer: maxRefusedPending named lines + the "(other names)" line.
		out := c.Flush()
		if len(out) != maxRefusedPending+1 {
			t.Fatalf("first flush emits %d lines (the limit of names plus the over-limit line), got %d", maxRefusedPending+1, len(out))
		}
		// The limit restarted: one new refused name yields exactly one line.
		c.Record(QueryTuple{Name: "fresh.example.com", QType: "A", RCode: "REFUSED", Reason: "forbidden"})
		fl := c.Flush()
		if len(fl) != 1 {
			t.Fatalf("the new refused name is tracked on its own after the flush, got %d lines", len(fl))
		}
		if fl[0].Target != "fresh.example.com" {
			t.Fatalf("target = %q, want fresh.example.com", fl[0].Target)
		}
	})

	t.Run("Sweep", func(t *testing.T) {
		c, set := testCoalescer(t)
		set(time.Unix(0, 0))
		for i := 0; i <= maxRefusedPending; i++ {
			c.Record(QueryTuple{Name: fmt.Sprintf("r%d.example.com", i), QType: "A", RCode: "REFUSED", Reason: "forbidden"})
		}
		// Empty the Coalescer with Sweep: the window closed, so all pending lines go out.
		set(time.Unix(2, 0))
		sw := c.Sweep()
		if len(sw) != maxRefusedPending+1 {
			t.Fatalf("sweep after the window emits %d lines (the limit of names plus the over-limit line), got %d", maxRefusedPending+1, len(sw))
		}
		// The limit restarted: one new refused name, once its window closes, yields exactly one line.
		set(time.Unix(3, 0))
		c.Record(QueryTuple{Name: "fresh.example.com", QType: "A", RCode: "REFUSED", Reason: "forbidden"})
		set(time.Unix(4, 0))
		sw2 := c.Sweep()
		if len(sw2) != 1 {
			t.Fatalf("the new refused name is tracked on its own after the sweep, got %d lines", len(sw2))
		}
		if sw2[0].Target != "fresh.example.com" {
			t.Fatalf("target = %q, want fresh.example.com", sw2[0].Target)
		}
	})
}
