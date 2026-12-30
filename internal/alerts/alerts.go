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

// Package alerts consumes the enforcement engines' audit streams (F62/F63,
// ADR-0007 Q4/Q5).
//
// The operator does not trust the agent for the count: the alerts are read from
// the engine's OWN container log (and from the operator's own proxy pods),
// followed over pods/log — never polled. A poller cannot tell a rotation gap
// from "nothing happened", which is exactly the I32 defect this replaces.
//
// Two consumers live on one stream:
//
//   - F62: a per-Loop count of BLOCKED actions, which the Loop controller reads
//     when it reconciles and writes to status.policy.blockedCount plus the
//     PolicyBlocked condition. The count is keyed by Loop UID (a sandbox pod is
//     recreated per phase; the ADR counts per Loop).
//   - F63: one JSON line per alert (allowed and blocked) on the operator's
//     stdout in the Q4 envelope, with `iteration` joined from the Loop status
//     at emit time — the proxies cannot fill it (their env is immutable), which
//     is R31 I107 row 24.
package alerts

import (
	"encoding/json"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Reasons the PolicyBlocked condition carries when a count cannot be trusted.
// They are stable strings (the condition reason is user-facing vocabulary).
const (
	// ReasonStreamUnavailable is a stream that never attached (a pods/log read
	// that failed, no permission, no pod) — the count is UNKNOWN, not 0 (I32).
	ReasonStreamUnavailable = "AuditStreamUnavailable"
	// ReasonStreamGap is a re-attach whose first line is later than the last
	// accepted alert: a rotation window the relay cannot rule out, so the count
	// is UNKNOWN rather than a smaller number.
	ReasonStreamGap = "AuditStreamGap"
	// ReasonEngineUnavailable is "no engine agent pod was discovered at all":
	// the count cannot exist, which is different from a stream that broke.
	ReasonEngineUnavailable = "EngineUnavailable"
	// ReasonUndecodable is a run of lines the relay could not decode: the
	// stream is not producing the audit format it expected, so it cannot be
	// trusted either. One bad line is tolerated (see maxDecodeFailures).
	ReasonUndecodable = "AuditStreamUndecodable"
	// ReasonNoAlerts is an engine stream that is attached but has produced no
	// decoded alert line yet (owner D111): the count is still UNKNOWN.
	ReasonNoAlerts = "AuditStreamNoAlerts"
	// ReasonAlertThreshold is KubeArmor's own announcement that it DROPPED
	// alerts (T-206): the engine reached its alert threshold and wrote an
	// AlertThreshold SystemEvent, so every action refused after that moment
	// may be missing from the stream. A count from such a stream is a lower
	// bound, and a 0 is not a trustworthy 0.
	ReasonAlertThreshold = "AlertThreshold"
)

// Action values a parsed alert can carry. The engine's block verdict is the
// one the count is about.
const (
	ActionBlock = "Block"
	ActionAllow = "Allow"
)

// Audit source names carried in the Q4 envelope's `source` field.
const (
	SourceKubeArmor = "kubearmor"
	SourceEgress    = "egress-proxy"
	SourceToolProxy = "tool-proxy"
	// SourceDNSForwarder is the per-Loop DNS forwarder (I284 part 2 / D146 (a)):
	// it records every DNS query the agent's code makes (name + answer). A name
	// outside its list is refused, and that record has the verdict "blocked".
	SourceDNSForwarder = "dns-forwarder"
)

// Health is the relay's assessment of the stream(s) feeding one Loop. Only
// HealthHealthy may publish a number: every other state means "unknown", never
// "zero" (I32 / ADR-0007 Q5).
type Health string

const (
	// HealthUnknown is "no news yet": no stream for this Loop has attached and
	// nothing has failed. The controller writes nothing at all.
	HealthUnknown Health = ""
	// HealthHealthy is a stream attached and readable; the count is a number.
	HealthHealthy Health = "Healthy"
	// HealthGap is a stream that re-attached and cannot prove it saw every
	// alert between the last one and the re-attach.
	HealthGap Health = "Gap"
	// HealthUnavailable is a stream that never attached, or the engine is
	// absent: there is no evidence to count.
	HealthUnavailable Health = "Unavailable"
)

// Alert is one decoded audit line, normalised across the sources (the engine's
// KubeArmor JSON and the operator's own proxy records).
type Alert struct {
	// Time is the line's own timestamp (the engine's or the proxy's), never
	// the relay's clock: the re-attach window and the replay check both key on
	// it.
	Time time.Time
	// Action is the engine's operation/action verb (Block, Allow, "connect",
	// "request").
	Action string
	// Blocked reports whether this line is a BLOCK verdict.
	Blocked bool
	// Operation is the engine's operation class (Process, Network, File, …).
	Operation string
	// Namespace and Pod name the workload the alert is about — for the engine
	// that is the SANDBOX pod (the agent pod is where the line is read from),
	// for the proxies it is the Loop's namespace and the Loop name is carried
	// in Loop.
	Namespace string
	Pod       string
	Container string
	// Loop and LoopNamespace are set by the proxy sources, which already know
	// the Loop (their records carry it). The engine lines leave them empty: the
	// relay attributes those through the sandbox pod's operator-set label.
	Loop          string
	LoopNamespace string
	// Target is what the alert is about (a file path, an endpoint, a tool
	// request) — the value a human needs to act on the block.
	Target string
	// Source is one of the Source* constants.
	Source string
	// Detail is free-form correlation data (the policy name/hash, the
	// resolved IP, the HTTP status).
	Detail string
	// ProofRefusal marks a refusal of one of the two proof files (ADR-0017). It
	// is the runner's own check only if the pod is also the Loop's sandbox pod,
	// which the relay decides.
	ProofRefusal bool
	// AlertThreshold marks KubeArmor's AlertThreshold SystemEvent (T-206):
	// the engine reached its alert threshold and is DROPPING further alerts
	// for a while. The record itself is not a block; it says the stream
	// below it is incomplete, so any count for that workload is a lower
	// bound. MaxAlertsPerSec and DroppingAlertsInterval are the threshold
	// the record carries (KubeArmor v1.7.5: 10 and 30 by default).
	AlertThreshold         bool
	MaxAlertsPerSec        int
	DroppingAlertsInterval int
}

// The files that the operator mounts so that the runner can prove that KubeArmor
// enforces the policy (ADR-0017). The runner uses the same two paths.
const (
	proofExecPath = "/coxswain-proof/exec"
	proofFilePath = "/coxswain-proof/file"
)

// isProofRefusal reports whether an engine record is the refusal of a proof file.
// The paths must match exactly, so nothing else is dropped. KubeArmor takes them
// from the kernel, not from the name that a program gives itself. With a files
// list, the refused start can also appear as a File record.
func isProofRefusal(blocked bool, operation, resource, process string) bool {
	if !blocked {
		return false
	}
	switch operation {
	case "Process":
		return resource == proofExecPath && process == proofExecPath
	case "File":
		return resource == proofExecPath || resource == proofFilePath
	}
	return false
}

// Verdict renders the alert's verdict for the Q4 envelope: the engine says
// "Block", the proxies say "blocked"; the envelope uses the same word for both.
func (a Alert) Verdict() string {
	if a.Blocked {
		return "blocked"
	}
	return "allowed"
}

// Record is the Q4 audit envelope (ADR-0007 Q4; CONTEXT.md:129): every alert,
// allowed and blocked, becomes exactly one JSON line in this shape.
type Record struct {
	Time      string `json:"time"`
	Loop      string `json:"loop"`
	Namespace string `json:"namespace"`
	Iteration string `json:"iteration"`
	Source    string `json:"source"`
	Action    string `json:"action"`
	Target    string `json:"target"`
	Verdict   string `json:"verdict"`
	Detail    string `json:"detail"`
	// Count is the record's occurrences in a learn summary; 0 means 1.
	Count int64 `json:"count,omitempty"`
}

// LearnRelevant reports whether a record feeds the relay's per-Loop learn
// summary (D119 = (b), R51 I236): the distinct allows `cox policy suggest`
// derives, kept by the operator because its own log rotates away during a
// learn run. Relevant are the sandbox pod's Process and File records (the
// allows suggest reads from KubeArmor) and egress-proxy connects (its network
// allows). Every record needs a Loop and a Target: without either the summary
// cannot say whose allowance this is or what to allow. A host that the egress
// proxy refused for its length is not relevant: the proxy cut its name.
func LearnRelevant(rec Record) bool {
	if rec.Loop == "" || rec.Target == "" || HostTooLong(rec) {
		return false
	}
	switch {
	case rec.Source == SourceKubeArmor &&
		(strings.HasPrefix(rec.Detail, "operation=Process") ||
			strings.HasPrefix(rec.Detail, "operation=File")) &&
		slices.Contains(strings.Split(rec.Detail, ", "), "pod="+rec.Loop+"-sandbox"):
		return true
	case rec.Source == SourceEgress && rec.Action == "connect":
		return true
	}
	return false
}

// hostTooLongDetail is the first detail field of a target that the egress proxy
// refused for its length (hostTooLongReason in cmd/egress-proxy).
const hostTooLongDetail = "reason=host-too-long"

// HostTooLong reports whether the egress proxy refused the record's target for
// its length. The target is then cut and names no real host.
func HostTooLong(rec Record) bool {
	return rec.Source == SourceEgress && firstDetailField(rec.Detail) == hostTooLongDetail
}

// WriteRecord writes the record as one JSON line, newline-terminated (the form
// an operator's `kubectl logs` shows one-per-line).
func WriteRecord(w io.Writer, rec Record) error {
	return json.NewEncoder(w).Encode(rec)
}

// LineKind classifies a log line so the relay can tell ordinary container
// output from a line that SHOULD be an audit record and is not (E1: counting
// startup noise as "the format changed" degraded every Loop to Unknown).
type LineKind int

const (
	// LineNoise is ordinary container output (a zap text line, an unrelated
	// JSON object): skipped silently, never a decode failure.
	LineNoise LineKind = iota
	// LineMalformed looks like an audit record of one of the three sources and
	// still failed to decode (truncated, bad timestamp): a real failure.
	LineMalformed
	// LineAlert is a decoded audit record.
	LineAlert
)

// ClassifyLine decodes one log line and says what it was. It is ParseLine plus
// the noise/malformed distinction the relay needs for its failure budget.
func ClassifyLine(line []byte) (Alert, LineKind) {
	if al, ok := ParseLine(line); ok {
		return al, LineAlert
	}
	if looksLikeAudit(line) {
		return Alert{}, LineMalformed
	}
	return Alert{}, LineNoise
}

// looksLikeAudit reports whether a line is shaped like one of the audit
// sources' records: a JSON object carrying a discriminator key (the engine's
// `Operation` / `operation`, the egress proxy's `verdict`, the tool proxy's
// `tool`). Anything else is ordinary output and is skipped without touching
// the failure budget.
func looksLikeAudit(line []byte) bool {
	trimmed := strings.TrimSpace(string(line))
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	return strings.Contains(trimmed, `"Operation"`) ||
		strings.Contains(trimmed, `"operation"`) ||
		strings.Contains(trimmed, `"verdict"`) ||
		strings.Contains(trimmed, `"tool"`) ||
		// The DNS forwarder (I284 part 2) has no verdict/tool/Operation key:
		// its discriminator is the source value.
		strings.Contains(trimmed, SourceDNSForwarder)
}

// ParseLine decodes one log line from any of the audit sources. It is a
// TOLERANT decode: unknown keys are ignored (the engine gains fields between
// releases) and a line that is not an audit line at all — a non-JSON line, a
// truncated line, an unrelated log message — reports false so the caller can
// skip it. A line whose timestamp cannot be read is also rejected: the relay
// cannot order, dedupe or gap-check it without one.
func ParseLine(line []byte) (Alert, bool) {
	trimmed := strings.TrimSpace(string(line))
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return Alert{}, false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
		return Alert{}, false
	}
	switch {
	// The KubeArmor alert JSON always carries Operation: PascalCase in the
	// KubeArmor alert format, camelCase in the agent's own stdout (F62).
	case has(raw, "Operation"), has(raw, "operation"):
		return parseKubeArmor(raw)
	// The DNS-forwarder record (internal/dnsforwarder.AuditRecord). It is recognized by
	// its source, before the verdict: a refused lookup has one too.
	case str(raw, "source") == SourceDNSForwarder:
		return parseDNSForwarder(raw)
	// The egress-proxy record (internal/egress.AuditRecord): a Q4 envelope
	// without iteration, plus a verdict.
	case has(raw, "verdict"):
		return parseEgress(raw)
	// The tool-proxy record (internal/toolproxy.AuditRecord): the Q4 envelope
	// minus verdict, with a tool/status pair instead.
	case has(raw, "tool"), has(raw, "status"):
		return parseToolProxy(raw)
	}
	return Alert{}, false
}

// parseKubeArmor decodes the engine's alert JSON. Only the fields the relay
// needs are read (the design's "tolerant decode of a few fields"); every other
// key — there are ~25 in a real line, including ones added between KubeArmor
// releases — is ignored.
func parseKubeArmor(raw map[string]json.RawMessage) (Alert, bool) {
	ts, ok := kubeArmorTime(raw)
	if !ok {
		return Alert{}, false
	}
	action := str(raw, "Action", "action")
	al := Alert{
		Time:      ts,
		Action:    action,
		Blocked:   strings.EqualFold(action, ActionBlock),
		Operation: str(raw, "Operation", "operation"),
		Namespace: str(raw, "NamespaceName", "namespaceName"),
		Pod:       str(raw, "PodName", "podName"),
		Container: str(raw, "ContainerName", "containerName"),
		Source:    SourceKubeArmor,
	}
	al.ProofRefusal = isProofRefusal(al.Blocked, al.Operation,
		str(raw, "Resource", "resource"), str(raw, "ProcessName", "processName"))
	al.Target = firstNonEmpty(str(raw, "Resource", "resource"), str(raw, "Source", "source"), str(raw, "Operation", "operation"))
	// T-206 criterion 4: AlertThreshold is KubeArmor's own SystemEvent saying
	// it reached its alert threshold and is DROPPING further alerts. The
	// record is not a block; it makes every count below it a lower bound, so
	// the relay carries the flag (and the threshold values) into the Snapshot.
	if strings.EqualFold(str(raw, "Operation", "operation"), "AlertThreshold") {
		al.AlertThreshold = true
		al.MaxAlertsPerSec = num(raw, "MaxAlertsPerSec")
		al.DroppingAlertsInterval = num(raw, "DroppingAlertsInterval")
	}
	// P6b-2: the operation (Process/File/Network) is kept first in the detail,
	// so `cox policy suggest` can tell an exec path from a file path (the
	// record's action carries KubeArmor's Action, e.g. Block or Audit).
	var parts []string
	if op := str(raw, "Operation", "operation"); op != "" {
		parts = append(parts, "operation="+op)
	}
	if pod := str(raw, "PodName", "podName"); pod != "" {
		parts = append(parts, "pod="+pod)
	}
	if policy := str(raw, "PolicyName", "policyName"); policy != "" {
		parts = append(parts, "policy="+policy)
	}
	if data := str(raw, "Data"); data != "" {
		parts = append(parts, "data="+data)
	}
	al.Detail = strings.Join(parts, ", ")
	return al, true
}

// parseEgress decodes an egress-proxy audit record (internal/egress).
func parseEgress(raw map[string]json.RawMessage) (Alert, bool) {
	ts, ok := parseTime(str(raw, "time"))
	if !ok {
		return Alert{}, false
	}
	al := Alert{
		Time:          ts,
		Action:        str(raw, "action"),
		Operation:     str(raw, "action"),
		Loop:          str(raw, "loop"),
		LoopNamespace: str(raw, "namespace"),
		Namespace:     str(raw, "namespace"),
		Target:        str(raw, "target"),
		Source:        firstNonEmpty(str(raw, "source"), SourceEgress),
		Detail:        str(raw, "detail"),
	}
	al.Blocked = strings.EqualFold(str(raw, "verdict"), "blocked")
	return al, true
}

// parseToolProxy decodes a tool-proxy audit record (internal/toolproxy).
func parseToolProxy(raw map[string]json.RawMessage) (Alert, bool) {
	ts, ok := parseTime(str(raw, "time"))
	if !ok {
		return Alert{}, false
	}
	status, _ := strconv.Atoi(str(raw, "status"))
	al := Alert{
		Time:          ts,
		Action:        firstNonEmpty(str(raw, "action"), "request"),
		Operation:     "Tool",
		Loop:          str(raw, "loop"),
		LoopNamespace: str(raw, "namespace"),
		Namespace:     str(raw, "namespace"),
		Target:        strings.TrimSpace(str(raw, "method") + " " + str(raw, "path")),
		Source:        firstNonEmpty(str(raw, "source"), SourceToolProxy),
		Detail:        toolProxyDetail(raw, status),
	}
	// The tool proxy answers 403/405/400 for a refused request; any 4xx/5xx is
	// not an allowed call.
	al.Blocked = status >= 400
	return al, true
}

// toolProxyDetail renders the tool proxy's correlation data: the response
// status and the policy hash (the egress parser keeps its policy= the same way,
// so the two sources' detail fields carry the same kind of information).
func toolProxyDetail(raw map[string]json.RawMessage, status int) string {
	detail := "status=" + strconv.Itoa(status)
	if policy := str(raw, "policy"); policy != "" {
		detail += ", policy=" + policy
	}
	return detail
}

// parseDNSForwarder decodes a DNS-forwarder audit record (internal/dnsforwarder).
// Blocked is true for a lookup that the forwarder refused; other records have no
// verdict.
func parseDNSForwarder(raw map[string]json.RawMessage) (Alert, bool) {
	ts, ok := parseTime(str(raw, "time"))
	if !ok {
		return Alert{}, false
	}
	al := Alert{
		Time:          ts,
		Action:        str(raw, "action"),
		Operation:     "DNS",
		Loop:          str(raw, "loop"),
		LoopNamespace: str(raw, "namespace"),
		Namespace:     str(raw, "namespace"),
		Target:        str(raw, "target"),
		Source:        firstNonEmpty(str(raw, "source"), SourceDNSForwarder),
		Detail:        str(raw, "detail"),
	}
	// Only a refused lookup has a verdict.
	al.Blocked = strings.EqualFold(str(raw, "verdict"), "blocked")
	return al, true
}

// kubeArmorTime reads the alert's own clock: UpdatedTime (RFC3339Nano) when
// present, else Timestamp (Unix seconds).
func kubeArmorTime(raw map[string]json.RawMessage) (time.Time, bool) {
	if ts, ok := parseTime(str(raw, "UpdatedTime", "updatedTime")); ok {
		return ts, true
	}
	if s := str(raw, "Timestamp", "timestamp"); s != "" {
		if secs, err := strconv.ParseInt(s, 10, 64); err == nil {
			return time.Unix(secs, 0).UTC(), true
		}
	}
	return time.Time{}, false
}

// parseTime parses an RFC3339(Nano) timestamp.
func parseTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts.UTC(), true
	}
	return time.Time{}, false
}

// str returns the string value of the first present key, "" when absent or not
// a string. Numbers are rendered as their literal text (the engine writes
// PIDs/exit codes as numbers, and the relay only needs the text).
func str(raw map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		v, ok := raw[k]
		if !ok {
			continue
		}
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			return s
		}
		trimmed := strings.Trim(string(v), `"`)
		if trimmed != "" && trimmed != "null" {
			return trimmed
		}
	}
	return ""
}

// has reports whether the JSON object carries the key at all (the shape
// discriminator above must not treat an explicit null as absent).
func has(raw map[string]json.RawMessage, key string) bool {
	_, ok := raw[key]
	return ok
}

// num reads a JSON number field (0 when absent or not a number: an unknown
// threshold value is shown as absent, never guessed).
func num(raw map[string]json.RawMessage, keys ...string) int {
	for _, k := range keys {
		v, ok := raw[k]
		if !ok {
			continue
		}
		var n int
		if err := json.Unmarshal(v, &n); err == nil {
			return n
		}
	}
	return 0
}

// firstNonEmpty returns the first non-empty string.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
