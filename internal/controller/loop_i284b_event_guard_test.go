package controller

// I284B (review round 1 P1-2): the DNSForwarderNotReady event-flap guard.
//
// Four test helpers (loop_p2d_budget_test.go drainEvents,
// loop_d38_cni_event_test.go drainEvents, loop_f58_verify_resources_envtest_test.go
// f58Events, loop_f73_memory_writer_decision_envtest_test.go
// f73DrainWarningEvents) filter the DNSForwarderNotReady event out of their
// assertions because they test other events. Round-1 review found that the
// filter HID a real defect: the condition flapped True/False/True within one
// reconcile, so the transition check in surfaceDNSForwarderNotReady saw a
// fresh False->True every pass and emitted a Warning Event on EVERY reconcile
// — the helpers discarded all of them.
//
// The guard turns the filter from hiding into detecting: every occurrence is
// counted PER RECORDER (each spec builds its own FakeRecorder) and a SECOND
// transition event on the same recorder fails the spec. A healthy spec sees
// at most one (the single False->True transition while the forwarder becomes
// Ready). The strong assertion (exactly one event for the whole hold, then
// silence) lives in the dedicated gate spec
// (loop_i284b_dns_forwarder_gate_test.go).

import (
	"fmt"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	"k8s.io/client-go/tools/record"
)

var dnsNotReadyFlapCounts = struct {
	sync.Mutex
	m map[*record.FakeRecorder]int
}{m: map[*record.FakeRecorder]int{}}

// dnsNotReadyFlapGuard records one DNSForwarderNotReady event occurrence for
// the recorder and fails the spec on a second (the flap).
func dnsNotReadyFlapGuard(rec *record.FakeRecorder) {
	dnsNotReadyFlapCounts.Lock()
	defer dnsNotReadyFlapCounts.Unlock()
	dnsNotReadyFlapCounts.m[rec]++
	if n := dnsNotReadyFlapCounts.m[rec]; n > 1 {
		Fail(fmt.Sprintf("DNSForwarderNotReady event #%d on the same recorder: the condition is flapping (I284B round-1 P1-2)", n))
	}
}
