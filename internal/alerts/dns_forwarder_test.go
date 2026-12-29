package alerts

import (
	"os"
	"strings"
	"testing"
)

// The lines are the output of the forwarder binary, copied byte for byte.
func TestParseLineDNSForwarderRefusedLookup(t *testing.T) {
	data, err := os.ReadFile("testdata/dns-forwarder-refused.log")
	if err != nil {
		t.Fatal(err)
	}
	blocked := map[string]bool{}
	for line := range strings.Lines(string(data)) {
		al, kind := ClassifyLine([]byte(line))
		if kind != LineAlert || al.Source != SourceDNSForwarder || al.Operation != "DNS" || al.Action != "query" ||
			al.Loop != "t204" || al.LoopNamespace != "samples" {
			t.Errorf("alert = %+v (kind %d) for %s", al, kind, line)
		}
		blocked[al.Target] = al.Blocked
	}
	want := map[string]bool{"data.example.com.": true, "gitea.samples.svc.cluster.local.": true, "gitea.samples.svc.": false}
	if len(blocked) != len(want) {
		t.Fatalf("targets = %v, want %v", blocked, want)
	}
	for target, b := range want {
		if blocked[target] != b {
			t.Errorf("%s: blocked = %v, want %v", target, blocked[target], b)
		}
	}
}
