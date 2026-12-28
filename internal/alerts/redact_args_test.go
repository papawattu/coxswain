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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// fakeArgSecret is a made-up argument value. No real secret is ever committed.
const fakeArgSecret = "made-up-Pa55,w0rd;x"

// TestRedactSecretArgNames is T-161 criterion 1: the value of each long
// argument is replaced in both forms and in any letter case, and the name stays.
func TestRedactSecretArgNames(t *testing.T) {
	for _, name := range []string{
		"password", "passwd", "token", "access-token", "auth-token", "api-key", "secret", "client-secret",
	} {
		for _, arg := range []string{"--" + name, "--" + strings.ToUpper(name)} {
			for _, sep := range []string{" ", "="} {
				in := "/usr/bin/tool login " + arg + sep + fakeArgSecret + " --email a@b.example"
				want := "/usr/bin/tool login " + arg + sep + "[REDACTED] --email a@b.example"
				if got := RedactCredentials(in); got != want {
					t.Errorf("RedactCredentials(%q)\n got: %q\nwant: %q", in, got, want)
				}
			}
		}
	}
}

// TestRedactSecretArgValues is T-161 criteria 1 and 5: where a value ends.
func TestRedactSecretArgValues(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"at the end of the text", "tool --password hunter2", "tool --password [REDACTED]"},
		{"at the start of the text", "--password=hunter2 x", "--password=[REDACTED] x"},
		{"two arguments", "tool --token t1 --password=p1 x", "tool --token [REDACTED] --password=[REDACTED] x"},
		{"more than one space", "tool --password  hunter2 x", "tool --password  [REDACTED] x"},
		{"a line that continues", "tool --password \\\n  hunter2 x", "tool --password \\\n  [REDACTED] x"},
		{"a value that starts with a dash, after =", "tool --password=-hunter2 x", "tool --password=[REDACTED] x"},
		{"a dollar sign inside the value", "tool --password hun$ter2 x", "tool --password [REDACTED] x"},
		{"a value that is no variable name", "tool --password $2b$10$abc x", "tool --password [REDACTED] x"},
		{"a reference with text after it", "tool --password ${A}hunter2 x", "tool --password [REDACTED] x"},
		{"double quotes", `tool --password "my pass word" x`, `tool --password "[REDACTED]" x`},
		{"double quotes after =", `tool --password="my pass word" x`, `tool --password="[REDACTED]" x`},
		{"single quotes", `tool --password 'my pass word' x`, `tool --password '[REDACTED]' x`},
		{"escaped quotes", `sh -c \"tool --password \"my pass word\" x\"`, `sh -c \"tool --password \"[REDACTED]\" x\"`},
		{"an escaped quote in double quotes", `tool --password "my \"pass word" x`, `tool --password "[REDACTED]" x`},
		{"text after the closing quote", `tool --password "my pass"word x`, `tool --password "[REDACTED]" x`},
		{"a dash in quotes", `tool --password "-my pass" x`, `tool --password "[REDACTED]" x`},
		{"quotes around the whole argument", `tool "--password=my pass word" x`, `tool "--password=[REDACTED]" x`},
		{"quotes around the name only", `tool '--password='hunter2 x`, `tool '--password=[REDACTED] x`},
		{"lost quotes: only the first word goes", "tool --password my pass word", "tool --password [REDACTED] pass word"},
		{"already redacted", `tool --password [REDACTED] --token="[REDACTED]" x`, `tool --password [REDACTED] --token="[REDACTED]" x`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactCredentials(tc.in); got != tc.want {
				t.Errorf("RedactCredentials(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestRedactSecretArgsKeeps is T-161 criteria 3 and 4: text that holds no
// secret stays. A control in each row shows that the rule is on.
func TestRedactSecretArgsKeeps(t *testing.T) {
	for _, in := range []string{
		"tool --password $PASS x",
		"tool --password=$PASS x",
		"tool --password ${PASS} x",
		"tool --password $(cat /run/pass) x",
		`tool --password "$PASS" x`,
		`tool --password="${PASS}" x`,
		`tool --password "$(cat "/run/pass")" x`,
		`tool "--password=$PASS" x`,
		`sh -c "tool --password $PASS"`,
		"tool --must-change-password=false x",
		"tool --password-file /run/pass x",
		"tool --token-file=/run/token x",
		"tool --secret-name my-name x",
		"tool --password --email x",
		"tool --password -u x",
		"tool --password= --email x",
		`tool --password "" x`,
		"tool password hunter2",
	} {
		if got := RedactCredentials(in); got != in {
			t.Errorf("RedactCredentials(%q) changed the text: %q", in, got)
		}
		got := RedactCredentials(in + " --token t1")
		if want := in + " --token [REDACTED]"; got != want {
			t.Errorf("control: got %q, want %q", got, want)
		}
	}
	// The argument without a value does not hide the next secret.
	if got, want := RedactCredentials("tool --password --token t1"), "tool --password --token [REDACTED]"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestRedactRealKubeArmorArgLines is T-161 criterion 6. The lines are copied
// byte for byte from the KubeArmor agent log of the T-161 kind run
// (.samples/t161/kind/agent-old.jsonl). The secrets were made up for that run,
// so nothing had to be replaced. KubeArmor joins argv with spaces: line 4 has
// lost the quotes of a value with a space, and in line 5 sh -c keeps them.
func TestRedactRealKubeArmorArgLines(t *testing.T) {
	const madeUp = "madeup-t161-"
	want := []string{
		"/bin/echo user create run-old --password [REDACTED] --must-change-password=false --email a@b.example",
		"/bin/echo user create run-old --password=[REDACTED] --password-file /run/pass",
		"/bin/echo user create run-old --Client-Secret [REDACTED] --token [REDACTED] --secret-name kept-name",
		"/bin/echo user create run-old --password [REDACTED] second-word --email a@b.example",
		"/bin/sh -c /bin/true run-old --api-key '[REDACTED]' --password $PASS; exit 0",
		"/bin/true run-old --api-key [REDACTED] two --password",
	}
	data, err := os.ReadFile(filepath.Join("testdata", "kubearmor-secret-args.jsonl"))
	if err != nil {
		t.Fatalf("read testdata: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != len(want) {
		t.Fatalf("testdata has %d lines, want %d", len(lines), len(want))
	}
	for i, line := range lines {
		al, ok := ParseLine([]byte(line))
		if !ok {
			t.Fatalf("the real line %d did not parse: %s", i+1, line)
		}
		if !strings.Contains(al.Target, madeUp) {
			t.Fatalf("control: line %d must hold the made-up secret before redaction: %q", i+1, al.Target)
		}
		red := redactAlert(al)
		if red.Target != want[i] {
			t.Errorf("line %d\n got: %q\nwant: %q", i+1, red.Target, want[i])
		}
		if strings.Contains(red.Target+red.Detail+red.Action, madeUp) {
			t.Errorf("line %d still holds the made-up secret: %+v", i+1, red)
		}
	}
}

// TestRelayRedactsSecretArgEndToEnd is T-161 criterion 2: the secret reaches
// neither the audit line, nor the learn summary, nor the latest target that the
// Loop's condition quotes.
func TestRelayRedactsSecretArgEndToEnd(t *testing.T) {
	sandboxPod := f62LoopName + "-sandbox"
	now := time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano)
	line := func(pod string) string {
		return `{"updatedTime":"` + now + `","operation":"Process","namespaceName":"` + f62Sandbox + `","podName":"` + pod +
			`","action":"Block","resource":"/usr/bin/tool login --password ` + fakeArgSecret + ` --email x",` +
			`"Data":"args=--token=` + fakeArgSecret + `"}`
	}
	lines := []string{line(sandboxPod), line("no-loop")}
	relay := f62NewRelay(&scriptedSource{attaches: []attachment{{lines: lines}}})
	relay.Attributor = &fakeAttributor{
		pods: map[string][2]string{f62Sandbox + "/" + sandboxPod: {f62LoopNS, f62LoopName}},
		uids: map[string]types.UID{f62LoopNS + "/" + f62LoopName: f62UID},
	}
	var buf bytes.Buffer
	var mu sync.Mutex
	relay.Emit = &lockedWriter{w: &buf, mu: &mu}
	holder := startTestRelay(t, relay)
	audit := func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
	waitFor(t, "every audit line", func() bool { return strings.Count(audit(), "\n") >= len(lines) })

	recs, _, ok := holder.LearnSummary(f62UID)
	if !ok || len(recs) != 1 {
		t.Fatalf("want one learn record, got ok=%v, %d records", ok, len(recs))
	}
	snap, ok := holder.Snapshot(f62UID)
	if !ok || snap.Count != 1 {
		t.Fatalf("want one blocked action, got ok=%v, count=%d", ok, snap.Count)
	}
	const shown = "/usr/bin/tool login --password [REDACTED] --email x"
	for sink, text := range map[string]string{
		"audit line":    audit(),
		"learn summary": recs[0].Target + "\n" + recs[0].Detail,
		"latest target": snap.LatestTarget,
	} {
		if strings.Contains(text, fakeArgSecret) {
			t.Errorf("the %s holds the secret: %s", sink, text)
		}
		if !strings.Contains(text, shown) {
			t.Errorf("the %s does not show %q: %s", sink, shown, text)
		}
	}
	if n := strings.Count(audit(), "--token=[REDACTED]"); n != len(lines) {
		t.Errorf("want the redacted detail in %d audit lines, got %d: %s", len(lines), n, audit())
	}
}
