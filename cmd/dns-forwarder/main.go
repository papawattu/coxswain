// Command dns-forwarder is the per-Loop DNS forwarder (I284 part 2 / D146 (a),
// docs/I284B-DNS-FORWARDER.md). It is a per-Loop operator-owned pod (the
// coxswain-dns-<loop> name; the same operator image as the manager, egress
// proxy and model proxy) that the sandbox and the verify Job resolve through
// (their dnsPolicy: None + dnsConfig nameserver points at the forwarder
// Service). It is a FORWARDER, not a resolver: it records every DNS query the
// agent's code makes (name + answer) and forwards the allowed ones to the cluster DNS,
// closing the unrecorded name route the egress proxy and KubeArmor both lack
// (the eBPF engine only records the resolved IP, and the egress proxy records
// a resolved IP only when the agent uses the proxy at all).
//
// It answers only the names that the operator gives it (DNS_FORWARDER_ALLOW) and
// refuses all others, with or without KubeArmor (docs/specs/dns-name-fence.md). A DNS
// name can carry data out of the cluster, so nothing that the client chose goes to the
// cluster DNS: the forwarder writes a new query from the name of its list and the type.
//
// Every DISTINCT query emits one Q4 audit JSON line on stdout (a run of identical
// queries coalesces into one line carrying count=N — see
// internal/dnsforwarder.Coalescer). The relay (the
// manager's alerts package) parses the dns-forwarder source and joins the
// records into the Q4 stream.
package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/miekg/dns"

	"github.com/papawattu/coxswain/internal/dnsforwarder"
)

// flushInterval is how often the forwarder sweeps pending coalesced lines
// (dnsforwarder.Coalescer.Sweep: it emits only runs whose window has CLOSED,
// so the periodic sweep does not shorten the documented 5 s coalesce window —
// an unconditional Flush on this ticker would make the effective window the
// flush interval, not the window).
const flushInterval = time.Second

// forwarder serves one Loop's DNS queries: it records them (the Q4 line) and
// forwards them to the upstream (the cluster DNS). It is the unit the handler
// and the tests share.
type forwarder struct {
	upstream  string
	allow     *dnsforwarder.AllowList // the names that it answers; nil refuses every name
	coalescer *dnsforwarder.Coalescer
	mu        *sync.Mutex
	loopName  string
	namespace string
	emit      func([]dnsforwarder.AuditRecord)
}

func (f *forwarder) handle(ctx context.Context, w dns.ResponseWriter, req *dns.Msg) {
	resp, tup := f.answer(ctx, w.RemoteAddr().Network(), req)
	tup.RCode = dns.RcodeToString[resp.Rcode]
	tup.Answers = summarizeAnswers(resp)
	tup.From = clientHost(w.RemoteAddr())
	f.mu.Lock()
	recs := f.coalescer.Record(tup)
	f.mu.Unlock()
	f.emit(recs)
	_ = w.WriteMsg(resp)
}

// answer decides about the query and gives the response for the client, with the name,
// type and reason for the record.
func (f *forwarder) answer(ctx context.Context, network string, req *dns.Msg) (*dns.Msg, dnsforwarder.QueryTuple) {
	tup := dnsforwarder.QueryTuple{Name: ".", QType: "none"}
	if len(req.Question) > 0 {
		tup.Name, tup.QType = req.Question[0].Name, dns.Type(req.Question[0].Qtype).String()
	}
	if !addressLookup(req) {
		tup.Reason = "query-not-allowed"
		return reply(req, dns.RcodeRefused), tup
	}
	decision, name := f.allow.Decide(tup.Name)
	switch decision {
	case dnsforwarder.Forward:
		tup.Name = name
		return f.forward(ctx, network, name, req), tup
	case dnsforwarder.SearchForm:
		tup.Name = name
		return reply(req, dns.RcodeNameError), tup
	default:
		tup.Reason = "name-not-allowed"
		return reply(req, dns.RcodeRefused), tup
	}
}

// addressLookup reports whether the message is one question for the address of a name.
func addressLookup(req *dns.Msg) bool {
	if req.Opcode != dns.OpcodeQuery || len(req.Question) != 1 {
		return false
	}
	q := req.Question[0]
	return q.Qclass == dns.ClassINET && (q.Qtype == dns.TypeA || q.Qtype == dns.TypeAAAA)
}

// forward asks the cluster DNS for name, which comes from the list. The query is new: the
// ID, the flags, the extra sections and the letter case of the client stay here. A failure
// is answered with SERVFAIL, so that the client can try again.
//
// The transport is the one of the client (P2-3): a TCP client asks because an answer was
// cut, and a UDP query to the upstream would be cut again.
func (f *forwarder) forward(ctx context.Context, network, name string, req *dns.Msg) *dns.Msg {
	query := new(dns.Msg)
	query.SetQuestion(name, req.Question[0].Qtype) // sets a random ID
	if network != "tcp" {
		network = "udp"
	}
	up, _, err := (&dns.Client{Net: network}).ExchangeContext(ctx, query, f.upstream)
	if err != nil {
		return reply(req, dns.RcodeServerFailure)
	}
	resp := reply(req, up.Rcode)
	resp.Truncated, resp.RecursionAvailable = up.Truncated, up.RecursionAvailable
	resp.Answer, resp.Ns = up.Answer, up.Ns
	return resp
}

// reply is a response with the ID and the question of the client.
func reply(req *dns.Msg, rcode int) *dns.Msg {
	return new(dns.Msg).SetRcode(req, rcode)
}

// clientHost is the address of the client without the port. Each lookup has a new port, so
// with it equal queries would never share a line.
func clientHost(addr net.Addr) string {
	if host, _, err := net.SplitHostPort(addr.String()); err == nil {
		return host
	}
	return addr.String()
}

// emitLines renders + writes the coalesced lines (stamping the Loop identity).
func (f *forwarder) emitLines(w io.Writer) func([]dnsforwarder.AuditRecord) {
	return func(recs []dnsforwarder.AuditRecord) {
		for _, r := range recs {
			r.Loop = f.loopName
			r.Namespace = f.namespace
			data, err := r.Marshal()
			if err != nil {
				continue
			}
			data = append(data, '\n')
			if _, err := w.Write(data); err != nil {
				log.Printf("dns-forwarder: audit write: %v", err)
			}
		}
	}
}

func main() {
	port := envOr("DNS_FORWARDER_PORT", "53")
	loopName := os.Getenv("LOOP_NAME")
	namespace := os.Getenv("LOOP_NAMESPACE")

	// The upstream is the cluster DNS: the nameserver in the forwarder pod's
	// OWN /etc/resolv.conf (the cluster DNS Service IP — a stable ClusterIP,
	// not a DNS name, so it is dialed directly by IP). Read at startup.
	upstream, err := upstreamAddr()
	if err != nil {
		log.Fatalf("dns-forwarder: no upstream nameserver: %v", err)
	}

	// Without a list the forwarder does not start, so no name is answered. The message
	// becomes the termination message, which the operator shows on the Loop.
	allow, err := dnsforwarder.ParseAllowList(os.Getenv(dnsforwarder.EnvAllow))
	if err != nil {
		log.Fatalf("dns-forwarder: %s: %v", dnsforwarder.EnvAllow, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	f := &forwarder{
		upstream:  upstream,
		allow:     allow,
		coalescer: dnsforwarder.NewCoalescer(),
		mu:        &sync.Mutex{},
		loopName:  loopName,
		namespace: namespace,
	}
	f.emit = f.emitLines(os.Stdout)

	// The flush ticker sweeps pending coalesced lines on a short interval; the
	// sweep emits only runs whose window has closed, so a run is still emitted
	// promptly without the ticker shortening the window.
	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		t := time.NewTicker(flushInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				f.mu.Lock()
				recs := f.coalescer.Sweep()
				f.mu.Unlock()
				f.emit(recs)
			}
		}
	}()

	// UDP :53 (the primary path; the kubelet and the agent's resolver use UDP)
	// + TCP :53 (truncated responses + larger answers).
	udpSrv, tcpSrv, err := newServers(ctx, f, net.JoinHostPort("", port))
	if err != nil {
		log.Fatalf("dns-forwarder: %v", err)
	}

	go func() {
		if err := udpSrv.ActivateAndServe(); err != nil {
			log.Printf("dns-forwarder: udp: %v", err)
		}
	}()
	go func() {
		if err := tcpSrv.ActivateAndServe(); err != nil {
			log.Printf("dns-forwarder: tcp: %v", err)
		}
	}()
	log.Printf("dns-forwarder: listening on :%s (udp+tcp), loop=%s ns=%s upstream=%s\n",
		port, loopName, namespace, upstream)

	<-ctx.Done()
	_ = udpSrv.Shutdown()
	_ = tcpSrv.Shutdown()
	<-flushDone
	// Emit any final pending lines on shutdown.
	f.mu.Lock()
	recs := f.coalescer.Flush()
	f.mu.Unlock()
	f.emit(recs)
}

// newServers builds the forwarder's UDP+TCP dns.Servers for addr. Both give every query to
// the one handler, also those that the library refuses by default (no question, more than
// one, another opcode): the handler refuses and records them.
func newServers(ctx context.Context, f *forwarder, addr string) (*dns.Server, *dns.Server, error) {
	handler := dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) { f.handle(ctx, w, req) })
	accept := func(h dns.Header) dns.MsgAcceptAction {
		if h.Bits&(1<<15) != 0 { // a response, not a query
			return dns.MsgIgnore
		}
		return dns.MsgAccept
	}

	udpConn, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen udp %s: %w", addr, err)
	}
	udpSrv := &dns.Server{PacketConn: udpConn, Handler: handler, MsgAcceptFunc: accept}
	tcpLn, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen tcp %s: %w", addr, err)
	}
	tcpSrv := &dns.Server{Listener: tcpLn, Handler: handler, MsgAcceptFunc: accept}
	return udpSrv, tcpSrv, nil
}

// upstreamAddr reads the nameserver from the pod's own /etc/resolv.conf (the
// cluster DNS Service IP) and returns the "ip:53" upstream. It uses the first
// nameserver line; if none is present the forwarder cannot know its upstream
// and fails at startup (it must not guess — a wrong upstream resolves nothing
// and the Loop would be blind to its own DNS).
func upstreamAddr() (string, error) {
	return upstreamAddrFrom("/etc/resolv.conf")
}

// upstreamAddrFrom is the testable form (the path is injected so tests point
// it at a temp resolv.conf).
func upstreamAddrFrom(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "nameserver") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				return net.JoinHostPort(fields[1], "53"), nil
			}
		}
	}
	return "", fmt.Errorf("no nameserver line in %s", path)
}

// summarizeAnswers renders the answer section the audit's detail wants: the
// A/AAAA records (the IPs) and the CNAME targets, in order. Empty for an
// answer with no A/AAAA/CNAME (the rcode — NXDOMAIN, SERVFAIL, NOERROR with an
// empty answer — is the signal there).
func summarizeAnswers(msg *dns.Msg) string {
	var parts []string
	for _, ans := range msg.Answer {
		switch rr := ans.(type) {
		case *dns.A:
			parts = append(parts, rr.A.String())
		case *dns.AAAA:
			parts = append(parts, rr.AAAA.String())
		case *dns.CNAME:
			parts = append(parts, rr.Target)
		}
	}
	return strings.Join(parts, ",")
}

// envOr returns the env value or def when the env is empty.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
