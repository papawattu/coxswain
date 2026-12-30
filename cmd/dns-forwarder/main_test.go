package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/miekg/dns"

	"github.com/papawattu/coxswain/internal/dnsforwarder"
)

// stubWriter captures the response the forwarder writes to the client (the
// dns.ResponseWriter the handler is given).
type stubWriter struct {
	msg *dns.Msg
}

func (s *stubWriter) LocalAddr() net.Addr { return &net.UDPAddr{} }
func (s *stubWriter) RemoteAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(10, 244, 0, 5), Port: 4242}
}
func (s *stubWriter) WriteMsg(m *dns.Msg) error { s.msg = m; return nil }
func (s *stubWriter) Write(b []byte) (int, error) {
	return len(b), nil
}
func (s *stubWriter) Close() error        { return nil }
func (s *stubWriter) TsigStatus() error   { return nil }
func (s *stubWriter) TsigTimersOnly(bool) {}
func (s *stubWriter) Hijack()             {}

// startStubUpstream starts a real DNS server on a random UDP port that answers
// A queries with a fixed IP (10.99.0.1) — the forwarder's upstream. It returns
// the "ip:port" the forwarder dials + a stop func.
func startStubUpstream(t *testing.T) (string, func()) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen stub upstream: %v", err)
	}
	mux := dns.NewServeMux()
	mux.HandleFunc(".", func(w dns.ResponseWriter, req *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(req)
		if len(req.Question) > 0 && req.Question[0].Qtype == dns.TypeA {
			m.Answer = append(m.Answer, &dns.A{
				Hdr: dns.RR_Header{Name: req.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 30},
				A:   net.IPv4(10, 99, 0, 1),
			})
		}
		_ = w.WriteMsg(m)
	})
	srv := &dns.Server{PacketConn: pc, Handler: mux}
	go func() { _ = srv.ActivateAndServe() }()
	return pc.LocalAddr().String(), func() {
		_ = srv.Shutdown()
	}
}

// newTestForwarder builds a forwarder whose emit captures the Q4 lines into the
// returned buffer (the queries are handled sequentially, so the capture is not
// raced).
func newTestForwarder(t *testing.T, upstream string) (*forwarder, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	f := &forwarder{
		upstream: upstream,
		allow: testAllowList(t, "model-proxy.samples.svc.cluster.local", "a.example.com",
			"does-not-exist.example.com", "big-answers.samples.svc.cluster.local"),
		coalescer: dnsforwarder.NewCoalescer(),
		mu:        &sync.Mutex{},
		loopName:  "i284-loop",
		namespace: "samples",
	}
	f.emit = f.emitLines(&buf)
	return f, &buf
}

// query builds an A query for name (fully-qualified, as the client's resolver
// sends it — a relative name is rejected by the upstream exchange).
func query(name string) *dns.Msg {
	if !strings.HasSuffix(name, ".") {
		name += "."
	}
	m := new(dns.Msg)
	m.SetQuestion(name, dns.TypeA)
	m.Id = 0x1234
	return m
}

func lastLine(buf *bytes.Buffer) string {
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) == 0 {
		return ""
	}
	return lines[len(lines)-1]
}

func mustParseRecord(t *testing.T, line string) dnsforwarder.AuditRecord {
	t.Helper()
	var r dnsforwarder.AuditRecord
	if err := json.Unmarshal([]byte(line), &r); err != nil {
		t.Fatalf("parse the Q4 line %q: %v", line, err)
	}
	return r
}

// TestForwarderRecordsAQuery runs a REAL A query through the forwarder handler
// (forwarded to the stub upstream) and verifies the emitted Q4 line carries the
// name, qtype, rcode and the answer — the real forwarder output the spec parses
// as testdata.
func TestForwarderRecordsAQuery(t *testing.T) {
	upstream, stop := startStubUpstream(t)
	defer stop()
	f, buf := newTestForwarder(t, upstream)

	w := new(stubWriter)
	f.handle(context.Background(), w, query("model-proxy.samples.svc.cluster.local"))

	// The client got the upstream's answer (the forward worked).
	if w.msg == nil || w.msg.Rcode != dns.RcodeSuccess || len(w.msg.Answer) != 1 {
		t.Fatalf("the client must get the upstream's A answer, got %+v", w.msg)
	}
	if got := w.msg.Answer[0].(*dns.A).A.String(); got != "10.99.0.1" {
		t.Fatalf("the forwarded answer = %q, want 10.99.0.1", got)
	}

	// The coalescer buffers the first query; Flush emits the real line.
	f.mu.Lock()
	recs := f.coalescer.Flush()
	f.mu.Unlock()
	f.emit(recs)

	line := lastLine(buf)
	if line == "" {
		t.Fatalf("no Q4 line emitted; buffer=%q", buf.String())
	}
	r := mustParseRecord(t, line)
	if r.Source != dnsforwarder.Source {
		t.Fatalf("source = %q, want %q", r.Source, dnsforwarder.Source)
	}
	if r.Loop != "i284-loop" || r.Namespace != "samples" {
		t.Fatalf("loop/namespace = %q/%q, want i284-loop/samples", r.Loop, r.Namespace)
	}
	if r.Action != dnsforwarder.ActionQuery {
		t.Fatalf("action = %q, want %q", r.Action, dnsforwarder.ActionQuery)
	}
	if r.Target != "model-proxy.samples.svc.cluster.local." {
		// miekg/dns normalises the name to a fully-qualified name (trailing dot).
		t.Fatalf("target = %q, want the FQDN of the queried name", r.Target)
	}
	if !strings.Contains(r.Detail, "qtype=A") || !strings.Contains(r.Detail, "rcode=NOERROR") ||
		!strings.Contains(r.Detail, "answers=10.99.0.1") {
		t.Fatalf("detail = %q, must carry qtype=A rcode=NOERROR answers=10.99.0.1", r.Detail)
	}
}

// TestForwarderCoalescesIdenticalQueries runs a run of identical queries through
// the real handler and verifies the coalesced line carries count=N (the real
// forwarder's coalescing, end to end).
func TestForwarderCoalescesIdenticalQueries(t *testing.T) {
	upstream, stop := startStubUpstream(t)
	defer stop()
	f, buf := newTestForwarder(t, upstream)

	for range 3 {
		w := new(stubWriter)
		f.handle(context.Background(), w, query("a.example.com"))
	}
	// All three are identical + within the window: coalesced into one line with
	// count=3 on Flush.
	f.mu.Lock()
	recs := f.coalescer.Flush()
	f.mu.Unlock()
	f.emit(recs)

	if n := strings.Count(strings.TrimSpace(buf.String()), "\n") + 1; n != 1 {
		t.Fatalf("a run of identical queries yields one line, got %d (buffer=%q)", n, buf.String())
	}
	r := mustParseRecord(t, lastLine(buf))
	if !strings.Contains(r.Detail, "count=3") {
		t.Fatalf("the coalesced line must carry count=3, got %q", r.Detail)
	}
	if !strings.Contains(r.Detail, "answers=10.99.0.1") {
		t.Fatalf("the coalesced line must still carry the answers, got %q", r.Detail)
	}
}

// TestForwarderServesNXDomain records an NXDOMAIN (the rcode is the signal; the
// answers are empty) — a name the agent could not resolve is in the audit trail.
func TestForwarderServesNXDomain(t *testing.T) {
	// A stub upstream that answers NXDOMAIN (no answer).
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	mux := dns.NewServeMux()
	mux.HandleFunc(".", func(w dns.ResponseWriter, req *dns.Msg) {
		m := new(dns.Msg)
		m.SetRcode(req, dns.RcodeNameError)
		_ = w.WriteMsg(m)
	})
	srv := &dns.Server{PacketConn: pc, Handler: mux}
	go func() { _ = srv.ActivateAndServe() }()
	defer func() {
		_ = srv.Shutdown()
	}()

	f, buf := newTestForwarder(t, pc.LocalAddr().String())
	w := new(stubWriter)
	f.handle(context.Background(), w, query("does-not-exist.example.com"))
	f.mu.Lock()
	recs := f.coalescer.Flush()
	f.mu.Unlock()
	f.emit(recs)

	r := mustParseRecord(t, lastLine(buf))
	if !strings.Contains(r.Detail, "rcode=NXDOMAIN") {
		t.Fatalf("an NXDOMAIN must carry rcode=NXDOMAIN, got %q", r.Detail)
	}
	if strings.Contains(r.Detail, "answers=") {
		t.Fatalf("an NXDOMAIN has no answers to list, got %q", r.Detail)
	}
}

// TestForwarderRealUDPServer runs a REAL UDP query through the production
// server wiring (newServers — the mux and handler exactly as main() installs
// them) against the stub upstream, and asserts the client gets the upstream's
// A answer. This is the guard for the I284B kind-run finding: the handler was
// registered under the mux pattern "/" (CanonicalName("/") == "/." — a zone
// named "/", not the root), so every real query fell through to the mux's
// REFUSED fallback and the sandbox's whole DNS path answered REFUSED. A spec
// that calls f.handle() directly (as the other specs here do) cannot see that
// defect — only a query through the real server wiring can.
func TestForwarderRealUDPServer(t *testing.T) {
	upstream, stop := startStubUpstream(t)
	defer stop()
	f, buf := newTestForwarder(t, upstream)

	udp, tcp, err := newServers(context.Background(), f, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("newServers: %v", err)
	}
	defer func() { _ = udp.Shutdown(); _ = tcp.Shutdown() }()
	go func() { _ = udp.ActivateAndServe() }()

	addr := udp.PacketConn.LocalAddr().String()
	c := &dns.Client{Net: "udp"}
	resp, _, err := c.Exchange(query("model-proxy.samples.svc.cluster.local"), addr)
	if err != nil {
		t.Fatalf("the client's query failed: %v", err)
	}
	if resp.Rcode != dns.RcodeSuccess {
		t.Fatalf("rcode = %s, want NOERROR (a REFUSED here means the handler is not the root-zone catch-all)",
			dns.RcodeToString[resp.Rcode])
	}
	if len(resp.Answer) != 1 || resp.Answer[0].(*dns.A).A.String() != "10.99.0.1" {
		t.Fatalf("the client must get the stub upstream's A answer 10.99.0.1, got %+v", resp.Answer)
	}

	// The real server path also emits the Q4 line (via the shared coalescer).
	f.mu.Lock()
	recs := f.coalescer.Flush()
	f.mu.Unlock()
	f.emit(recs)
	if r := mustParseRecord(t, lastLine(buf)); r.Target != "model-proxy.samples.svc.cluster.local." {
		t.Fatalf("the Q4 line target = %q, want the queried FQDN", r.Target)
	}
}

// TestForwarderTCPClientGetsFullAnswer proves the P2-3 fix through the REAL
// server wiring: a client that queries over TCP (a large answer, beyond one
// 512-byte UDP datagram) must get the full answer from the upstream over TCP,
// not a truncated one. Before the fix, forward() always queried the upstream
// over UDP, so a TCP client's large answer came back truncated (kind: 60 A
// records gave answers=60 TC=false direct, but answers=29 TC=true through the
// forwarder), and the client's TCP retry hit the forwarder again — the
// truncation persisted forever.
func TestForwarderTCPClientGetsFullAnswer(t *testing.T) {
	// A stub upstream that speaks TCP (and UDP) on the SAME ip:port (the
	// forwarder dials one "host:port" upstream for both transports) and answers
	// A queries with 60 distinct A records — well beyond one 512-byte UDP
	// datagram.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen stub tcp upstream: %v", err)
	}
	shared := ln.Addr().String()
	pc, err := net.ListenPacket("udp", shared)
	if err != nil {
		t.Fatalf("listen stub udp upstream on the shared port: %v", err)
	}
	answer60 := func(w dns.ResponseWriter, req *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(req)
		if len(req.Question) > 0 && req.Question[0].Qtype == dns.TypeA {
			for i := 1; i <= 60; i++ {
				m.Answer = append(m.Answer, &dns.A{
					Hdr: dns.RR_Header{Name: req.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 30},
					A:   net.IPv4(10, 99, byte(i/256), byte(i%256)),
				})
			}
		}
		_ = w.WriteMsg(m)
	}
	mux := dns.NewServeMux()
	mux.HandleFunc(".", answer60)
	tcpSrv := &dns.Server{Listener: ln, Handler: mux}
	udpSrv := &dns.Server{PacketConn: pc, Handler: mux}
	go func() { _ = tcpSrv.ActivateAndServe() }()
	go func() { _ = udpSrv.ActivateAndServe() }()
	defer func() {
		_ = tcpSrv.Shutdown()
		_ = udpSrv.Shutdown()
	}()

	f, buf := newTestForwarder(t, shared)
	udp, tcp, err := newServers(context.Background(), f, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("newServers: %v", err)
	}
	defer func() { _ = udp.Shutdown(); _ = tcp.Shutdown() }()
	go func() { _ = udp.ActivateAndServe() }()
	go func() { _ = tcp.ActivateAndServe() }()

	addr := tcp.Listener.Addr().String()
	// Control: a TCP client against the STUB UPSTREAM DIRECTLY (not through
	// the forwarder) gets all 60 answers — proof the stub really answers 60
	// distinct records (an answer set that does not fit one 512-byte UDP
	// datagram).
	stubResp, _, err := (&dns.Client{Net: "tcp"}).Exchange(query("big-answers.samples.svc.cluster.local"), shared)
	if err != nil {
		t.Fatalf("the direct stub control query failed: %v", err)
	}
	if len(stubResp.Answer) != 60 {
		t.Fatalf("the stub must answer 60 records directly, got %d", len(stubResp.Answer))
	}

	// The fixed path: a TCP client through the real server wiring gets all 60
	// answers, untruncated, because the forwarder now queries the upstream
	// over TCP for TCP clients.
	tcpResp, _, err := (&dns.Client{Net: "tcp"}).Exchange(query("big-answers.samples.svc.cluster.local"), addr)
	if err != nil {
		t.Fatalf("the tcp client's query failed: %v", err)
	}
	if tcpResp.Truncated {
		t.Fatalf("a tcp client's answer must not be truncated, got answers=%d",
			len(tcpResp.Answer))
	}
	if len(tcpResp.Answer) != 60 {
		t.Fatalf("the tcp client must get all 60 answers, got %d", len(tcpResp.Answer))
	}

	// The audit line records the FULL answer set (the truncation no longer
	// poisons the trail either).
	f.mu.Lock()
	recs := f.coalescer.Flush()
	f.mu.Unlock()
	f.emit(recs)
	r := mustParseRecord(t, lastLine(buf))
	if n := strings.Count(r.Detail, "10.99."); n != 60 {
		t.Fatalf("the audit detail must carry all 60 answers, got %d (detail=%q)", n, r.Detail)
	}
}

// TestUpstreamAddrFrom reads the upstream from a temp resolv.conf (the testable
// form of upstreamAddr).
func TestUpstreamAddrFrom(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/resolv.conf"
	if err := os.WriteFile(path, []byte("nameserver 10.96.0.10\nsearch samples.svc.cluster.local\n"), 0o644); err != nil {
		t.Fatalf("write temp resolv.conf: %v", err)
	}
	addr, err := upstreamAddrFrom(path)
	if err != nil {
		t.Fatalf("upstreamAddrFrom: %v", err)
	}
	if addr != "10.96.0.10:53" {
		t.Fatalf("upstream = %q, want 10.96.0.10:53", addr)
	}
}
