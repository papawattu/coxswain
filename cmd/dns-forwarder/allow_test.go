package main

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/miekg/dns"

	"github.com/papawattu/coxswain/internal/dnsforwarder"
)

const allowedName = "gitea.samples.svc.cluster.local."

func testAllowList(t *testing.T, names ...string) *dnsforwarder.AllowList {
	t.Helper()
	a, err := dnsforwarder.ParseAllowList(`{"names":["` + strings.Join(names, `","`) +
		`"],"searches":["ns.svc.cluster.local","svc.cluster.local","cluster.local"]}`)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// recordingUpstream answers over UDP and TCP on one address, and keeps each query.
type recordingUpstream struct {
	mu   sync.Mutex
	seen []*dns.Msg
	addr string
}

func (u *recordingUpstream) queries() []*dns.Msg {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.seen)
}

func startRecordingUpstream(t *testing.T) *recordingUpstream {
	t.Helper()
	u := &recordingUpstream{}
	h := dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		u.mu.Lock()
		u.seen = append(u.seen, req.Copy())
		u.mu.Unlock()
		m := new(dns.Msg)
		m.SetReply(req)
		if len(req.Question) == 1 && req.Question[0].Qtype == dns.TypeA {
			hdr := dns.RR_Header{Name: req.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 30}
			m.Answer = []dns.RR{&dns.A{Hdr: hdr, A: net.IPv4(10, 99, 0, 1)}}
		}
		_ = w.WriteMsg(m)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u.addr = ln.Addr().String()
	pc, err := net.ListenPacket("udp", u.addr)
	if err != nil {
		t.Fatal(err)
	}
	acceptAll := func(dns.Header) dns.MsgAcceptAction { return dns.MsgAccept }
	for _, s := range []*dns.Server{
		{Listener: ln, Handler: h},
		{PacketConn: pc, Handler: h, MsgAcceptFunc: acceptAll},
	} {
		go func() { _ = s.ActivateAndServe() }()
		t.Cleanup(func() { _ = s.Shutdown() })
	}
	return u
}

// serve starts the servers of main() and gives a client for each transport.
func serve(t *testing.T, f *forwarder) map[string]func(*dns.Msg) *dns.Msg {
	t.Helper()
	udp, tcp, err := newServers(context.Background(), f, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*dns.Server{udp, tcp} {
		go func() { _ = s.ActivateAndServe() }()
		t.Cleanup(func() { _ = s.Shutdown() })
	}
	ask := func(network, addr string) func(*dns.Msg) *dns.Msg {
		return func(m *dns.Msg) *dns.Msg {
			t.Helper()
			resp, _, err := (&dns.Client{Net: network}).Exchange(m, addr)
			if err != nil {
				t.Fatalf("%s query: %v", network, err)
			}
			return resp
		}
	}
	return map[string]func(*dns.Msg) *dns.Msg{
		"udp": ask("udp", udp.PacketConn.LocalAddr().String()),
		"tcp": ask("tcp", tcp.Listener.Addr().String()),
	}
}

func flushed(f *forwarder) []dnsforwarder.AuditRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.coalescer.Flush()
}

func TestNameOutsideTheListIsRefused(t *testing.T) {
	up := startRecordingUpstream(t)
	f, _ := newTestForwarder(t, up.addr)
	f.allow = testAllowList(t, allowedName)
	for network, ask := range serve(t, f) {
		for _, name := range []string{"github.com", "kubernetes.default.svc.cluster.local", "data." + allowedName} {
			if resp := ask(query(name)); resp.Rcode != dns.RcodeRefused || len(resp.Answer) != 0 {
				t.Errorf("%s %s: rcode %s, %d answers; want REFUSED",
					network, name, dns.RcodeToString[resp.Rcode], len(resp.Answer))
			}
		}
		if n := len(up.queries()); n != 0 {
			t.Errorf("%s: the upstream got %d queries, want 0", network, n)
		}
	}
	// The control: the upstream does see an allowed name, over both transports.
	for network, ask := range serve(t, f) {
		before := len(up.queries())
		if resp := ask(query(allowedName)); resp.Rcode != dns.RcodeSuccess || len(resp.Answer) != 1 {
			t.Errorf("%s: allowed name: %v", network, resp)
		}
		if n := len(up.queries()) - before; n != 1 {
			t.Errorf("%s: the upstream got %d queries for the allowed name, want 1", network, n)
		}
	}
}

func TestOnlyAddressLookupsGoOn(t *testing.T) {
	up := startRecordingUpstream(t)
	f, _ := newTestForwarder(t, up.addr)
	f.allow = testAllowList(t, allowedName)
	msgs := map[string]*dns.Msg{}
	for _, q := range []uint16{dns.TypeTXT, dns.TypeCNAME, dns.TypeSRV, dns.TypeANY, dns.TypeNULL, 65280} {
		m := query(allowedName)
		m.Question[0].Qtype = q
		msgs[dns.Type(q).String()] = m
	}
	chaos := query(allowedName)
	chaos.Question[0].Qclass = dns.ClassCHAOS
	msgs["class CHAOS"] = chaos
	two := query(allowedName)
	two.Question = append(two.Question, dns.Question{Name: "data.example.com.", Qtype: dns.TypeA, Qclass: dns.ClassINET})
	msgs["two questions"] = two
	none := query(allowedName)
	none.Question = nil
	msgs["no question"] = none
	notify := query(allowedName)
	notify.Opcode = dns.OpcodeNotify
	msgs["opcode NOTIFY"] = notify
	form := query("gitea.samples.svc.")
	form.Question[0].Qtype = dns.TypeTXT
	msgs["TXT for a form of the search list"] = form
	for network, ask := range serve(t, f) {
		for what, m := range msgs {
			if resp := ask(m); resp.Rcode != dns.RcodeRefused {
				t.Errorf("%s %s: rcode %s, want REFUSED", network, what, dns.RcodeToString[resp.Rcode])
			}
		}
		aaaa := query(allowedName)
		aaaa.Question[0].Qtype = dns.TypeAAAA
		before := len(up.queries())
		if resp := ask(aaaa); resp.Rcode != dns.RcodeSuccess {
			t.Errorf("%s AAAA: rcode %s, want NOERROR", network, dns.RcodeToString[resp.Rcode])
		}
		if n := len(up.queries()); n != before+1 || before > 1 {
			t.Errorf("%s: the upstream has %d queries, want only the AAAA ones", network, n)
		}
	}
}

// The client chooses the ID, the letter case, the flags and the extra sections. None of
// them may reach the upstream, because each can carry data.
func TestNothingOfTheClientGoesUpstream(t *testing.T) {
	up := startRecordingUpstream(t)
	f, _ := newTestForwarder(t, up.addr)
	f.allow = testAllowList(t, allowedName)
	const mixed = "GiTeA.sAmPlEs.SVC.cluster.LOCAL."
	for network, ask := range serve(t, f) {
		sameID := 0
		for i := range 8 {
			m := query(mixed)
			m.Id = uint16(0x4000 + i)
			m.CheckingDisabled, m.AuthenticatedData, m.Zero, m.RecursionDesired = true, true, true, false
			m.SetEdns0(4096, true)
			m.IsEdns0().Option = append(m.IsEdns0().Option, &dns.EDNS0_LOCAL{Code: 65001, Data: []byte("secret")})
			hdr := dns.RR_Header{Name: "secret.example.", Rrtype: dns.TypeTXT, Class: dns.ClassINET}
			m.Extra = append(m.Extra, &dns.TXT{Hdr: hdr, Txt: []string{"secret"}})
			before := len(up.queries())
			resp := ask(m)
			if resp.Id != m.Id || len(resp.Question) != 1 || resp.Question[0] != m.Question[0] {
				t.Errorf("%s: the client must get its own ID and question back, got %d %v", network, resp.Id, resp.Question)
			}
			if resp.Rcode != dns.RcodeSuccess || len(resp.Answer) != 1 {
				t.Errorf("%s: the client must get the answer, got %v", network, resp)
			}
			seen := up.queries()
			if len(seen) != before+1 {
				t.Fatalf("%s: the upstream got %d queries, want 1", network, len(seen)-before)
			}
			got := seen[before]
			if got.Id == m.Id {
				sameID++
			}
			want := new(dns.Msg)
			want.SetQuestion(allowedName, dns.TypeA)
			want.Id = got.Id
			if got.String() != want.String() {
				t.Errorf("%s: the upstream got\n%s\nwant\n%s", network, got, want)
			}
		}
		if sameID > 1 { // a new random ID can be equal once by chance
			t.Errorf("%s: %d of 8 queries went on with the ID of the client", network, sameID)
		}
	}
}

// resolve asks as glibc does with ndots:1: a name with a dot first as it is, then with
// each search domain. NXDOMAIN goes on to the next form; REFUSED ends the lookup
// (.samples/t204-review/resolver-refused.txt).
func resolve(ask func(*dns.Msg) *dns.Msg, name string) (asked []string, rcode int) {
	forms := []string{name + "."}
	for _, s := range []string{"ns.svc.cluster.local.", "svc.cluster.local.", "cluster.local."} {
		forms = append(forms, name+"."+s)
	}
	if !strings.Contains(name, ".") {
		forms = append(forms[1:], forms[0])
	}
	for _, form := range forms {
		resp := ask(query(form))
		asked, rcode = append(asked, form), resp.Rcode
		if rcode != dns.RcodeNameError {
			return asked, rcode
		}
	}
	return asked, rcode
}

func TestResolverFindsAnAllowedShortName(t *testing.T) {
	up := startRecordingUpstream(t)
	f, _ := newTestForwarder(t, up.addr)
	f.allow = testAllowList(t, allowedName, "l-proxy.ns.svc.cluster.local")
	for network, ask := range serve(t, f) {
		for name, want := range map[string]struct{ asked, rcode int }{
			"gitea.samples.svc":               {4, dns.RcodeSuccess},
			"gitea.samples.svc.cluster.local": {1, dns.RcodeSuccess},
			"l-proxy":                         {1, dns.RcodeSuccess},
			"l-proxy.ns.svc":                  {4, dns.RcodeSuccess},
			"github.com":                      {1, dns.RcodeRefused},
		} {
			before := len(up.queries())
			asked, rcode := resolve(ask, name)
			if len(asked) != want.asked || rcode != want.rcode {
				t.Errorf("%s %s: asked %v, rcode %s", network, name, asked, dns.RcodeToString[rcode])
			}
			wantUp := 0
			if want.rcode == dns.RcodeSuccess {
				wantUp = 1
			}
			if n := len(up.queries()) - before; n != wantUp {
				t.Errorf("%s %s: the upstream got %d queries, want %d: a form of the search list stays here",
					network, name, n, wantUp)
			}
		}
	}
}

func TestWithoutAListEveryNameIsRefused(t *testing.T) {
	up := startRecordingUpstream(t)
	f, _ := newTestForwarder(t, up.addr)
	f.allow = nil
	for network, ask := range serve(t, f) {
		for _, name := range []string{allowedName, "gitea.samples.svc", "github.com"} {
			if resp := ask(query(name)); resp.Rcode != dns.RcodeRefused {
				t.Errorf("%s %s: rcode %s, want REFUSED", network, name, dns.RcodeToString[resp.Rcode])
			}
		}
	}
	if n := len(up.queries()); n != 0 {
		t.Errorf("the upstream got %d queries, want 0", n)
	}
}

func TestRefusedLookupIsRecordedAsBlocked(t *testing.T) {
	up := startRecordingUpstream(t)
	f, _ := newTestForwarder(t, up.addr)
	f.allow = testAllowList(t, allowedName)
	txt := query(allowedName)
	txt.Question[0].Qtype = dns.TypeTXT
	for _, c := range []struct {
		m                       *dns.Msg
		target, verdict, detail string
	}{
		{query("Data.Example.com"), "Data.Example.com.", "blocked",
			"qtype=A rcode=REFUSED reason=name-not-allowed from=10.244.0.5"},
		{txt, allowedName, "blocked", "qtype=TXT rcode=REFUSED reason=query-not-allowed from=10.244.0.5"},
		{query("GITEA.samples.svc"), "gitea.samples.svc.", "", "qtype=A rcode=NXDOMAIN from=10.244.0.5"},
		{query(strings.ToUpper(allowedName)), allowedName, "", "qtype=A rcode=NOERROR answers=10.99.0.1 from=10.244.0.5"},
	} {
		f.handle(context.Background(), new(stubWriter), c.m)
		recs := flushed(f)
		if len(recs) != 1 || recs[0].Target != c.target || recs[0].Verdict != c.verdict || recs[0].Detail != c.detail {
			t.Errorf("records = %+v, want one with %q %q %q", recs, c.target, c.verdict, c.detail)
		}
	}
}

// A program can ask for as many names as it wants. The log has a limit.
func TestManyRefusedNamesDoNotFloodTheLog(t *testing.T) {
	f, buf := newTestForwarder(t, "127.0.0.1:1")
	f.allow = testAllowList(t, allowedName)
	long := strings.Repeat(strings.Repeat("\\200", 63)+".", 3)
	for i := range 5000 {
		f.handle(context.Background(), new(stubWriter), query(fmt.Sprintf("n%d.%s", i, long)))
	}
	f.emit(flushed(f))
	if n := strings.Count(buf.String(), "\n"); n < 2 || n > 100 {
		t.Errorf("5000 refused names in one window gave %d lines, want at most 100", n)
	}
	if buf.Len() > 100*600 {
		t.Errorf("5000 long refused names gave %d bytes", buf.Len())
	}
	if !strings.Contains(buf.String(), "count=49") {
		t.Errorf("the lookups over the limit must be counted, got %s", lastLine(buf))
	}
}
