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
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// fakeBasic is the base64 of the FAKE pair "coxswain-test:not-a-real-token".
// No real credential is ever committed (T-82).
const fakeBasic = "Y294c3dhaW4tdGVzdDpub3QtYS1yZWFsLXRva2Vu"

// TestRedactCredentials is T-82 AC1/AC2: every credential form the relay can
// see in an alert's argv, resource or detail text is redacted, the header name
// and scheme are kept, and text with no credential is unchanged.
//
// Mutation: make RedactCredentials return its input → every redacting row fails.
func TestRedactCredentials(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{
			name: "curl -H, unquoted (KubeArmor joins argv with spaces)",
			in:   "/usr/bin/curl -sfS -H Authorization: Basic " + fakeBasic + " http://gitea.samples.svc:3000/api/v1/repos/samples/gocli",
			want: "/usr/bin/curl -sfS -H Authorization: Basic [REDACTED] http://gitea.samples.svc:3000/api/v1/repos/samples/gocli",
		},
		{
			name: "double-quoted header",
			in:   `curl -H "Authorization: Bearer ghp_fakefakefakefake" https://api.github.com`,
			want: `curl -H "Authorization: Bearer [REDACTED]" https://api.github.com`,
		},
		{
			name: "single-quoted header",
			in:   `curl -H 'Authorization: Basic ` + fakeBasic + `' x`,
			want: `curl -H 'Authorization: Basic [REDACTED]' x`,
		},
		{
			name: "JSON-escaped quotes",
			in:   `data=\"Authorization: Basic ` + fakeBasic + `\"`,
			want: `data=\"Authorization: Basic [REDACTED]\"`,
		},
		{
			name: "lower case, no space after the colon",
			in:   "curl -H authorization:basic " + fakeBasic,
			want: "curl -H authorization:basic [REDACTED]",
		},
		{
			name: "upper case",
			in:   "AUTHORIZATION: BASIC " + fakeBasic,
			want: "AUTHORIZATION: BASIC [REDACTED]",
		},
		{
			name: "git -c http.extraHeader=, unquoted (the deliver push)",
			in:   "/usr/bin/git -C /deliver -c safe.directory=/deliver -c core.hooksPath=/dev/null -c http.extraHeader=Authorization: Basic " + fakeBasic + " push origin abc:refs/heads/x",
			want: "/usr/bin/git -C /deliver -c safe.directory=/deliver -c core.hooksPath=/dev/null -c http.extraHeader=Authorization: Basic [REDACTED] push origin abc:refs/heads/x",
		},
		{
			name: "git -c http.extraHeader=, quoted",
			in:   `git -c http.extraHeader="Authorization: Basic ` + fakeBasic + `" fetch origin main`,
			want: `git -c http.extraHeader="Authorization: Basic [REDACTED]" fetch origin main`,
		},
		{
			name: "header with no scheme",
			in:   "curl -H Authorization: " + fakeBasic + " x",
			want: "curl -H Authorization: [REDACTED] x",
		},
		{
			name: "unknown scheme: the value after it is not left behind",
			in:   "curl -H Authorization: Custom abc123secret x",
			want: "curl -H Authorization: [REDACTED] x",
		},
		{
			name: "letters-only value with nothing after it",
			in:   "Authorization: lettersonlytoken",
			want: "Authorization: [REDACTED]",
		},
		{
			name: "Proxy-Authorization",
			in:   "curl -H Proxy-Authorization: Basic " + fakeBasic + " x",
			want: "curl -H Proxy-Authorization: Basic [REDACTED] x",
		},
		{
			name: "proxy-authorization, lower case and quoted",
			in:   `curl -H "proxy-authorization: Basic ` + fakeBasic + `"`,
			want: `curl -H "proxy-authorization: Basic [REDACTED]"`,
		},
		{
			name: "x-api-key",
			in:   "curl -H x-api-key: sk-fake-0123456789 https://api.example",
			want: "curl -H x-api-key: [REDACTED] https://api.example",
		},
		{
			name: "X-Api-Key quoted",
			in:   `curl -H "X-Api-Key: sk-fake-0123456789"`,
			want: `curl -H "X-Api-Key: [REDACTED]"`,
		},
		{
			name: "api-key",
			in:   "curl -H api-key: fake0123 https://example.openai.azure.com",
			want: "curl -H api-key: [REDACTED] https://example.openai.azure.com",
		},
		{
			name: "URL userinfo user:token",
			in:   "git clone https://oauth2:ghp_fakefakefake@github.com/o/r.git /w",
			want: "git clone https://oauth2:[REDACTED]@github.com/o/r.git /w",
		},
		{
			name: "URL userinfo bare token",
			in:   "git push https://ghp_fakefakefake@github.com/o/r.git",
			want: "git push https://[REDACTED]@github.com/o/r.git",
		},
		{
			name: "two headers on one line",
			in:   "curl -H Authorization: Basic " + fakeBasic + " -H x-api-key: k1 x",
			want: "curl -H Authorization: Basic [REDACTED] -H x-api-key: [REDACTED] x",
		},
		{
			name: "already redacted stays the same",
			in:   "-H Authorization: Basic [REDACTED] x",
			want: "-H Authorization: Basic [REDACTED] x",
		},
		{
			name: "shell reference in a script is not a credential",
			in:   `git -c http.extraHeader="Authorization: Basic $AUTH" fetch; API_AUTH="Authorization: Bearer $(cat /workspace-creds/password)"`,
			want: `git -c http.extraHeader="Authorization: Basic $AUTH" fetch; API_AUTH="Authorization: Bearer $(cat /workspace-creds/password)"`,
		},
		{
			name: "negative: nothing to redact",
			in:   "/usr/bin/git -C /deliver -c safe.directory=/deliver fetch origin main http://gitea.samples.svc:3000/samples/gocli.git",
			want: "/usr/bin/git -C /deliver -c safe.directory=/deliver fetch origin main http://gitea.samples.svc:3000/samples/gocli.git",
		},
		{
			name: "negative: the word authorization without a header",
			in:   "operation=File, pod=p, data=/etc/authorization.d/rules",
			want: "operation=File, pod=p, data=/etc/authorization.d/rules",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactCredentials(tc.in); got != tc.want {
				t.Errorf("RedactCredentials(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
		})
	}
}

// realGitCredAlertLines reads the testdata lines copied byte for byte from
// real KubeArmor agent alerts: the T-82 kind run's clone Job and verify Job
// git fetches (git -c http.extraHeader=Authorization: Basic ...). The real
// credential was replaced by fakeBasic in the capture pipe, before the lines
// touched disk (R49 I220; .samples/t82/02-agent-t9pw4.log).
func realGitCredAlertLines(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "kubearmor-git-credential.jsonl"))
	if err != nil {
		t.Fatalf("read testdata: %v", err)
	}
	var lines []string
	for l := range strings.SplitSeq(string(data), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		t.Fatalf("testdata holds no lines")
	}
	return lines
}

// TestRedactRealKubeArmorLine is T-82 AC2's real-input row: the parsed alert
// from a real KubeArmor line carries the fake credential before redaction
// (positive control) and none after.
func TestRedactRealKubeArmorLine(t *testing.T) {
	for _, line := range realGitCredAlertLines(t) {
		al, ok := ParseLine([]byte(line))
		if !ok {
			t.Fatalf("the real line did not parse: %s", line)
		}
		if !strings.Contains(al.Target+al.Detail, fakeBasic) {
			t.Fatalf("positive control: the parsed alert must carry the fake credential before redaction: %+v", al)
		}
		red := redactAlert(al)
		if strings.Contains(red.Target+red.Detail+red.Action, fakeBasic) {
			t.Errorf("credential survived redaction: %+v", red)
		}
		if !strings.Contains(red.Target, "Authorization: Basic "+RedactedMarker) {
			t.Errorf("the header name and scheme must stay, value replaced: target=%q", red.Target)
		}
	}
}

// TestRelayRedactsCredentialEndToEnd is T-82 AC3: a raw alert line carrying
// the header goes through the relay's accept/emit, and neither the audit line,
// the learn summary's Record nor the holder's latest target (the Loop
// condition's text) holds the credential. Both an attributed alert and an
// unattributed one (the real clone/verify Job lines are unattributed here) are fed.
//
// Mutation: drop the redactAlert call in accept → every assertion fails.
func TestRelayRedactsCredentialEndToEnd(t *testing.T) {
	base := time.Now().Add(time.Second)
	target := "/usr/bin/git -c http.extraHeader=Authorization: Basic " + fakeBasic + " push origin x"
	// A BLOCKED Process alert for the Loop's sandbox pod, so it is counted
	// (latest target), learn-relevant (pod=<loop>-sandbox) and emitted.
	sandboxPod := f62LoopName + "-sandbox"
	attributed := `{"updatedTime":"` + base.UTC().Format(time.RFC3339Nano) + `","operation":"Process",` +
		`"namespaceName":"` + f62Sandbox + `","podName":"` + sandboxPod + `","containerName":"agent",` +
		`"action":"Block","resource":"` + target + `","data":"syscall=SYS_EXECVE"}`
	lines := append([]string{attributed}, realGitCredAlertLines(t)...)

	src := &scriptedSource{attaches: []attachment{{lines: lines}}}
	relay := f62NewRelay(src)
	relay.Attributor = &fakeAttributor{
		pods: map[string][2]string{f62Sandbox + "/" + sandboxPod: {f62LoopNS, f62LoopName}},
		uids: map[string]types.UID{f62LoopNS + "/" + f62LoopName: f62UID},
	}
	var buf bytes.Buffer
	var mu sync.Mutex
	relay.Emit = &lockedWriter{w: &buf, mu: &mu}
	holder := startTestRelay(t, relay)

	waitFor(t, "every audit line", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(buf.String(), "\n") >= len(lines)
	})
	mu.Lock()
	out := buf.String()
	mu.Unlock()

	// Positive control: the audit output does carry the alerts (the header
	// name is there), so an empty or missing line cannot pass.
	if n := strings.Count(out, "Authorization: Basic "+RedactedMarker); n < len(lines) {
		t.Errorf("want the redacted header in each of the %d audit lines, got %d:\n%s", len(lines), n, out)
	}
	if strings.Contains(out, fakeBasic) {
		t.Errorf("the audit output holds the credential:\n%s", out)
	}
	for l := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		var rec Record
		if err := json.Unmarshal([]byte(l), &rec); err != nil {
			t.Fatalf("audit line is not a Record: %v (%s)", err, l)
		}
		if rec.Source != SourceKubeArmor {
			t.Errorf("audit line source = %q, want %q", rec.Source, SourceKubeArmor)
		}
	}

	recs, _, ok := holder.LearnSummary(f62UID)
	if !ok || len(recs) == 0 {
		t.Fatalf("positive control: the attributed alert must be in the learn summary (ok=%v, %d records)", ok, len(recs))
	}
	for _, rec := range recs {
		if strings.Contains(rec.Target+rec.Detail+rec.Action, fakeBasic) {
			t.Errorf("the learn summary's Record holds the credential: %+v", rec)
		}
	}

	snap, ok := holder.Snapshot(f62UID)
	if !ok || snap.Count != 1 {
		t.Fatalf("positive control: the blocked alert must be counted (ok=%v, count=%d)", ok, snap.Count)
	}
	if strings.Contains(snap.LatestTarget, fakeBasic) {
		t.Errorf("the latest target (quoted by the Loop condition) holds the credential: %q", snap.LatestTarget)
	}
}
