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

package main

// T-141 (docs/specs/learn-summary-size.md, decisions 1 and 2): the proxy
// refuses a host longer than 253 bytes, and no audit record holds more than
// 300 bytes of one value the agent chose.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/papawattu/coxswain/internal/alerts"
	"github.com/papawattu/coxswain/internal/egress"
	"github.com/papawattu/coxswain/internal/egress/egresstest"
)

const (
	// The limits are written out here, not taken from main.go, so that a
	// change there fails these specs.
	specMaxHost   = 253
	specMaxLogged = 300
	specCutMarker = "...[cut]"

	specHostTooLong = "reason=host-too-long"
	specPublicIP    = "151.101.0.223"
)

// auditLines receives the proxy's audit lines (one Write per record).
type auditLines chan []byte

func (a auditLines) Write(b []byte) (int, error) {
	a <- append([]byte(nil), b...)
	return len(b), nil
}

// next returns the next audit record and checks that the relay accepts it.
func (a auditLines) next(t *testing.T) egress.AuditRecord {
	t.Helper()
	select {
	case line := <-a:
		if _, kind := alerts.ClassifyLine(line); kind != alerts.LineAlert {
			t.Fatalf("ClassifyLine does not accept the record (kind %v): %.400s", kind, line)
		}
		var rec egress.AuditRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("decode the record: %v", err)
		}
		return rec
	case <-time.After(5 * time.Second):
		t.Fatal("no audit record")
		return egress.AuditRecord{}
	}
}

// none fails when another audit record was written.
func (a auditLines) none(t *testing.T) {
	t.Helper()
	select {
	case line := <-a:
		t.Errorf("want one audit record, got another: %.400s", line)
	default:
	}
}

// hostOfLength returns a host name of n bytes with labels of at most 63.
func hostOfLength(n int) string {
	b := []byte(strings.Repeat("a", n))
	for i := 63; i < n-1; i += 64 {
		b[i] = '.'
	}
	return string(b)
}

// longHostProxy starts the real handler. Every name resolves to a public
// address, and both dials reach a local upstream.
func longHostProxy(t *testing.T, allows ...string) (addr string, p *h, lines auditLines) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	lines = make(auditLines, 16)
	p = newHandlerWithResolver(allows, nil, "l", "ns", "hash",
		&mockResolver{ips: []netip.Addr{netip.MustParseAddr(specPublicIP)}})
	p.auditOut = lines
	p.relayIdle = 200 * time.Millisecond
	p.dialTunnel = func(string) (net.Conn, error) { return net.Dial("tcp", upstream.Listener.Addr().String()) }
	p.dialer = func(context.Context, string, string) (net.Conn, error) {
		return net.Dial("tcp", upstream.Listener.Addr().String())
	}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String(), p, lines
}

// The three ways a client names a target.
const (
	formConnect  = "CONNECT"
	formAbsolute = "GET, absolute URL"
	formOrigin   = "GET, Host header"
)

// sendTo sends one request for target and returns the response code. A tunnel
// that opens gets the given bytes.
func sendTo(t *testing.T, addr, form, target string, tunnel []byte) int {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial the proxy: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	line := map[string]string{
		formConnect:  "CONNECT " + target,
		formAbsolute: "GET http://" + target + "/",
		formOrigin:   "GET /",
	}[form]
	if _, err := io.WriteString(conn, line+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n"); err != nil {
		t.Fatalf("send the request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read the response: %v", err)
	}
	_ = resp.Body.Close()
	if form == formConnect && resp.StatusCode == http.StatusOK {
		if _, err := conn.Write(tunnel); err != nil {
			t.Fatalf("send the ClientHello: %v", err)
		}
	}
	return resp.StatusCode
}

// TestLongHostRefused is criterion 1: a long host or a long port is refused
// before the allowlist check, with one record that says why.
func TestLongHostRefused(t *testing.T) {
	long := hostOfLength(specMaxHost + 1)
	allows := []string{long + ":443", long + ":80", "short.example:443", "short.example:80"}
	for name, target := range map[string]string{
		"254-byte host with :443":             long + ":443",
		"254-byte host without a port":        long,
		"short host with a 300-byte port":     "short.example:" + strings.Repeat("4", 300),
		"254-byte host with the longest port": long + ":65535",
	} {
		for _, form := range []string{formConnect, formAbsolute, formOrigin} {
			t.Run(name+"/"+form, func(t *testing.T) {
				addr, _, lines := longHostProxy(t, allows...)
				if code := sendTo(t, addr, form, target, nil); code != http.StatusForbidden {
					t.Errorf("response code = %d, want 403", code)
				}
				rec := lines.next(t)
				if rec.Verdict != "blocked" || !strings.HasPrefix(rec.Detail, specHostTooLong) {
					t.Errorf("record = %s %q, want blocked with %s", rec.Verdict, rec.Detail, specHostTooLong)
				}
				lines.none(t)
			})
		}
	}
}

// TestLongestHostIsHandledAsBefore is the other half of criterion 1: a
// 253-byte host is allowed or refused by the allowlist, and logged in full.
func TestLongestHostIsHandledAsBefore(t *testing.T) {
	host := hostOfLength(specMaxHost)
	for _, port := range []string{":443", ":65535"} {
		for _, form := range []string{formConnect, formAbsolute, formOrigin} {
			target := host + port
			t.Run("allowed "+port+"/"+form, func(t *testing.T) {
				addr, _, lines := longHostProxy(t, target)
				want := http.StatusNoContent
				if form == formConnect {
					want = http.StatusOK
				}
				if code := sendTo(t, addr, form, target, egresstest.BuildClientHello(host)); code != want {
					t.Errorf("response code = %d, want %d", code, want)
				}
				if rec := lines.next(t); rec.Verdict != "allowed" || rec.Target != target {
					t.Errorf("record = %s %q (%s), want allowed with the whole target", rec.Verdict, rec.Target, rec.Detail)
				}
			})
			t.Run("not in the allowlist "+port+"/"+form, func(t *testing.T) {
				addr, _, lines := longHostProxy(t, "other.example:443")
				if code := sendTo(t, addr, form, target, nil); code != http.StatusForbidden {
					t.Errorf("response code = %d, want 403", code)
				}
				if rec := lines.next(t); !strings.HasPrefix(rec.Detail, "reason=not-allowed") || rec.Target != target {
					t.Errorf("record = %q %q, want reason=not-allowed with the whole target", rec.Detail, rec.Target)
				}
			})
		}
	}
}

// checkShort fails when a logged value holds more than 300 bytes, and when a
// value that was cut does not say so.
func checkShort(t *testing.T, what, got string, sent int) {
	t.Helper()
	if len(got) > specMaxLogged {
		t.Errorf("%s holds %d bytes, want at most %d", what, len(got), specMaxLogged)
	}
	if !utf8.ValidString(got) {
		t.Errorf("%s is not valid UTF-8", what)
	}
	if sent > specMaxLogged && !strings.HasSuffix(got, specCutMarker) {
		t.Errorf("%s was cut but does not end with %s: %.40q", what, specCutMarker, got)
	}
}

// TestAuditRecordsAreShort is criterion 2: 200,000-byte hosts and long SNI
// names, through every path that logs text from the agent.
func TestAuditRecordsAreShort(t *testing.T) {
	const huge = 200_000
	for name, target := range map[string]string{
		"host with a port":    hostOfLength(huge) + ":443",
		"host without a port": hostOfLength(huge),
		"port":                "short.example:" + strings.Repeat("4", huge),
	} {
		for _, form := range []string{formConnect, formAbsolute, formOrigin} {
			t.Run(name+"/"+form, func(t *testing.T) {
				addr, _, lines := longHostProxy(t, "short.example:80")
				sendTo(t, addr, form, target, nil)
				checkShort(t, "target", lines.next(t).Target, len(target))
				lines.none(t)
			})
		}
	}

	// The SNI name comes from the agent too. A TLS record holds up to 16 KiB.
	for name, sni := range map[string]string{
		"SNI":                    strings.Repeat("s", 16_000),
		"SNI, multi-byte":        "s" + strings.Repeat("é", 8_000),
		"SNI, not valid UTF-8":   strings.Repeat("\xff", 16_000),
		"SNI, 200 invalid bytes": strings.Repeat("\xff", 200),
	} {
		t.Run(name, func(t *testing.T) {
			addr, _, lines := longHostProxy(t, "short.example:443")
			sendTo(t, addr, formConnect, "short.example:443", egresstest.BuildClientHello(sni))
			rec := lines.next(t)
			got, ok := strings.CutPrefix(rec.Detail, "sni=")
			got, rest, found := strings.Cut(got, ", ip=")
			if !ok || !found || !strings.HasSuffix(rest, "policy=hash") {
				t.Fatalf("detail = %.400q, want sni=..., ip=..., policy=hash", rec.Detail)
			}
			// The relay reads an invalid byte as U+FFFD, which is 3 bytes.
			checkShort(t, "SNI name", got, len(string([]rune(sni))))
		})
	}

	// The paths after the length checks can only see a short host. A failed
	// dial is one of them; the central cut in audit() covers them all.
	t.Run("failed dial", func(t *testing.T) {
		target := hostOfLength(specMaxHost) + ":443"
		addr, p, lines := longHostProxy(t, target)
		p.dialTunnel = func(string) (net.Conn, error) { return nil, errors.New("refused") }
		sendTo(t, addr, formConnect, target, nil)
		if rec := lines.next(t); rec.Target != target || !strings.HasPrefix(rec.Detail, "reason=dial-failed") {
			t.Errorf("record = %q %q, want reason=dial-failed with the whole target", rec.Detail, rec.Target)
		}
	})
	t.Run("audit cuts any target", func(t *testing.T) {
		_, p, lines := longHostProxy(t)
		for _, target := range []string{
			strings.Repeat("a", huge),
			"a" + strings.Repeat("é", huge),
			strings.Repeat("a", specMaxLogged),
		} {
			p.audit("connect", target, "blocked", "reason=not-allowed")
			got := lines.next(t).Target
			checkShort(t, "target", got, len(target))
			if len(target) <= specMaxLogged && got != target {
				t.Errorf("a %d-byte target was changed", len(target))
			}
		}
	})
}
