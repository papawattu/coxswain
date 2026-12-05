// Command dns-forwarder is the per-Loop DNS forwarder (I284 part 2 / D146 (a),
// docs/I284B-DNS-FORWARDER.md). It is a per-Loop operator-owned pod (the
// coxswain-dns-<loop> name; the same operator image as the manager, egress
// proxy and model proxy) that the sandbox and the verify Job resolve through
// (their dnsPolicy: None + dnsConfig nameserver points at the forwarder
// Service). It is a FORWARDER, not a resolver: it records every DNS query the
// agent's code makes (name + answer) and forwards it to the cluster DNS,
// closing the unrecorded name route the egress proxy and KubeArmor both lack
// (the eBPF engine only records the resolved IP, and the egress proxy records
// a resolved IP only when the agent uses the proxy at all).
//
// It RECORDS; it never blocks (enforcement stays with KubeArmor's
// matchDNSQueries + the netpol fence). Every DISTINCT query emits one Q4 audit
// JSON line on stdout (a run of identical queries coalesces into one line
// carrying count=N — see internal/dnsforwarder.Coalescer). The relay (the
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
	coalescer *dnsforwarder.Coalescer
	mu        *sync.Mutex
	loopName  string
	namespace string
	emit      func([]dnsforwarder.AuditRecord)
}

func (f *forwarder) handle(ctx context.Context, w dns.ResponseWriter, req *dns.Msg) {
	if len(req.Question) == 0 {
		// No question (malformed / a probe with an empty question section):
		// answer REFUSED. There is nothing to record (no name) and nothing to
		// forward.
		refuse(w)
		return
	}
	q := req.Question[0]
	// Forward the query to the upstream by IP. A forward failure is answerable
	// as SERVFAIL (the client retries / the resolver falls back); it is also
	// recorded (rcode=SERVFAIL) so the failure is in the audit trail.
	//
	// The upstream transport mirrors the client's (P2-3): a TCP client's
	// query is sent upstream over TCP, so a large answer (or a truncated one)
	// comes back in full. Forwarding a TCP client's query over UDP returns a
	// truncated response, and the client's TCP retry hits THIS forwarder
	// again — so the truncation would persist forever (kind: 60 A records
	// gave answers=60 over direct TCP but answers=29 TC=true through the
	// forwarder).
	fwdNet := "udp"
	if w.RemoteAddr().Network() == "tcp" {
		fwdNet = "tcp"
	}
	resp, fwdErr := forward(ctx, fwdNet, f.upstream, req)
	var msg *dns.Msg
	if fwdErr != nil {
		msg = serveFail(req)
	} else {
		msg = resp
	}
	// Record the query (name + qtype + rcode + answers) + emit the coalesced
	// line, if any.
	tup := dnsforwarder.QueryTuple{
		Name:    q.Name,
		QType:   dns.Type(q.Qtype).String(),
		RCode:   dns.RcodeToString[msg.Rcode],
		Answers: summarizeAnswers(msg),
		From:    w.RemoteAddr().String(),
	}
	f.mu.Lock()
	recs := f.coalescer.Record(tup)
	f.mu.Unlock()
	f.emit(recs)
	// Answer the client with the upstream's response (or the SERVFAIL).
	respMsg := *msg
	respMsg.Id = req.Id
	_ = w.WriteMsg(&respMsg)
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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	f := &forwarder{
		upstream:  upstream,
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

// newServers builds the forwarder's UDP+TCP dns.Servers for addr (the
// handler is shared: one query path, two transports). The handler is
// registered under the ROOT zone ".": miekg/dns's ServeMux treats "." as the
// catch-all for every zone (the match() last-resort root lookup). Registering
// under "/" instead registers the zone "/." (CanonicalName("/") == "/."), and
// every real query falls through to the mux's REFUSED fallback — the I284B
// kind run found the sandbox's whole DNS path answering REFUSED because of
// exactly this (no f.handle()-direct spec can see it; only a query through
// the real server wiring can, see TestForwarderRealUDPServer).
func newServers(ctx context.Context, f *forwarder, addr string) (*dns.Server, *dns.Server, error) {
	mux := dns.NewServeMux()
	mux.HandleFunc(".", func(w dns.ResponseWriter, req *dns.Msg) { f.handle(ctx, w, req) })

	udpConn, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen udp %s: %w", addr, err)
	}
	udpSrv := &dns.Server{PacketConn: udpConn, Handler: mux}
	tcpLn, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen tcp %s: %w", addr, err)
	}
	tcpSrv := &dns.Server{Listener: tcpLn, Handler: mux}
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

// forward sends req to the upstream by IP and returns the response.
// network is "udp" or "tcp" (the client's own transport — see handle).
func forward(ctx context.Context, network string, upstream string, req *dns.Msg) (*dns.Msg, error) {
	c := &dns.Client{Net: network}
	resp, _, err := c.ExchangeContext(ctx, req, upstream)
	return resp, err
}

// serveFail builds a SERVFAIL response mirroring req's question (a forward
// failure: the client gets an answer, not a dropped query).
func serveFail(req *dns.Msg) *dns.Msg {
	m := new(dns.Msg)
	m.SetRcode(req, dns.RcodeServerFailure)
	return m
}

// refuse answers REFUSED (used for a query with no question section).
func refuse(w dns.ResponseWriter) {
	m := new(dns.Msg)
	m.SetRcode(new(dns.Msg), dns.RcodeRefused)
	_ = w.WriteMsg(m)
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
