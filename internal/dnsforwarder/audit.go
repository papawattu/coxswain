// Package dnsforwarder is the Q4 audit envelope + the line-rate coalescer for
// the per-Loop DNS forwarder (I284 part 2 / D146 (a), docs/I284B-DNS-FORWARDER.md).
// The forwarder (cmd/dns-forwarder) is a per-Loop operator-owned pod that the
// sandbox and the verify Job resolve through: it answers only the names of its
// list (AllowList) and records every DNS query (name + answer) the agent's code makes, closing the unrecorded name route the
// egress proxy and KubeArmor both lack.
package dnsforwarder

import "encoding/json"

// AuditRecord is the Q4 audit envelope for the DNS forwarder. The forwarder
// emits one per DISTINCT DNS query on stdout as a single JSON line (a run of
// identical queries coalesces into one line carrying count=N — see Coalescer).
//
// It carries NO iteration field (the forwarder is a long-lived pod and its env
// is immutable, so it cannot read status.iteration). The relay fills iteration by
// time window, the same join it does for the model proxy and eBPF engine sources.
// A refused query has the verdict "blocked".
//
// detail carries the qtype, the rcode and the ANSWERS (A/AAAA records; CNAME
// targets; the rcode for NXDOMAIN/SERVFAIL) — exactly the "names and answers"
// R63 (I284) says the KubeArmor connect record did not carry.
type AuditRecord struct {
	Time      string `json:"time"`
	Loop      string `json:"loop"`
	Namespace string `json:"namespace"`
	Source    string `json:"source"`
	Action    string `json:"action"`
	Target    string `json:"target"`
	Verdict   string `json:"verdict,omitempty"`
	Detail    string `json:"detail"`
}

// Source is the audit source value for the DNS forwarder (distinct from
// "egress-proxy", "tool-proxy" and "kubearmor").
const Source = "dns-forwarder"

// VerdictBlocked is the verdict of a query that the forwarder refused. A query that it
// did not refuse has no verdict.
const VerdictBlocked = "blocked"

// Action is the audit action for a recorded DNS query.
const ActionQuery = "query"

// Marshal renders the record as a single-line JSON object (the form the relay
// consumes from stdout).
func (a AuditRecord) Marshal() ([]byte, error) {
	return json.Marshal(a)
}
