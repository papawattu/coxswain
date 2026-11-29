package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestAuditLineCarriesAgentPath: the audit line names the path the agent
// requested, so an unmetered 200 can be told apart (a model listing has no
// usage object; a completion that lost its usage does). The upstream has a
// base path, and the line still reports the agent's path, not the joined
// upstream path, and never the query string. The S10 T3 rule ("every 200 on
// a completion path is metered") reads this field.
func TestAuditLineCarriesAgentPath(t *testing.T) {
	var upstreamPaths []string
	up := startFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamPaths = append(upstreamPaths, r.URL.Path)
		if r.URL.Path == "/base/v1/models" {
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"usage":{"prompt_tokens":3,"completion_tokens":2}}`))
	})
	for _, tc := range []struct {
		method, target, wantPath string
		wantUsage                bool
	}{
		{http.MethodPost, "/v1/chat/completions", "/v1/chat/completions", true},
		{http.MethodPost, "/v1/responses?x=secret-ish", "/v1/responses", true},
		{http.MethodPost, "/v1/messages", "/v1/messages", true},
		{http.MethodGet, "/v1/models", "/v1/models", false},
	} {
		var audit bytes.Buffer
		p, err := NewMetered(Config{
			Upstream: mustURL(t, up.URL+"/base"),
			Model:    "m", LoopName: "l", Namespace: "ns",
			Audit: &audit,
			Meter: newTestMeter(t, "m", time.Now()),
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(tc.method, tc.target, bytes.NewBufferString(`{"model":"m"}`))
		p.Handler().ServeHTTP(httptest.NewRecorder(), req)

		var lines []map[string]any
		for sc := bufio.NewScanner(&audit); sc.Scan(); {
			var d map[string]any
			if err := json.Unmarshal(sc.Bytes(), &d); err != nil {
				t.Fatalf("%s: audit line %q is not JSON: %v", tc.target, sc.Text(), err)
			}
			lines = append(lines, d)
		}
		if len(lines) != 1 {
			t.Fatalf("%s: %d audit lines, want 1: %q", tc.target, len(lines), audit.String())
		}
		if got := lines[0]["path"]; got != tc.wantPath {
			t.Errorf("%s: audit path = %v, want %q (line %v)", tc.target, got, tc.wantPath, lines[0])
		}
		if got := lines[0]["usagePresent"]; got != tc.wantUsage {
			t.Errorf("%s: usagePresent = %v, want %v", tc.target, got, tc.wantUsage)
		}
		if lines[0]["status"] != float64(200) {
			t.Errorf("%s: status = %v, want 200", tc.target, lines[0]["status"])
		}
	}
	// Positive control: the upstream did see the joined base path, so the
	// agent path in the line is not just the outgoing path.
	if len(upstreamPaths) == 0 || upstreamPaths[0] != "/base/v1/chat/completions" {
		t.Fatalf("upstream saw %v, want the base-joined path first", upstreamPaths)
	}
}
