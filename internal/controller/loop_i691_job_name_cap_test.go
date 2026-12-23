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

// I691 (GH #691): operator-derived Job names must stay within 63 bytes.
//
// A batchv1.Job's pod template is defaulted by the apiserver with the label
// job-name=<job.Name> (SetDefaults_Job), and label values are capped at 63
// bytes: the uncapped <loop>-verify-N / <loop>-memory-write-1 /
// <loop>-judge-N names for a long eval-style Loop name were rejected at
// admission ("spec.template.labels ... must be no more than 63 bytes"), so
// the Job was never created and its Succeeded was never persisted (the Loop
// parked in Verifying until the harness timeout). The derive functions are
// routed through the existing derivedName cap (the same one the clone,
// egress-proxy and deliver Jobs use); these unit tests pin the cap, the
// stability/collision properties, and the short-name regression gate.
//
// Pure unit tests (no apiserver): the end-to-end admission behaviour is
// pinned by the I691 envtest spec (loop_i691_long_name_envtest_test.go).
package controller

import (
	"regexp"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// k8sJobNameShape is the DNS-1035 label shape: lowercase alphanumerics and
// '-', starts and ends alphanumeric, at most 63 bytes (the Job name doubles
// as the defaulted job-name label value).
var k8sJobNameShape = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// i691EvalLoopName is the exact 49-char Loop name from GH #691, whose
// memory-writer Job name was 64 bytes ("<49>-memory-write-1") and rejected.
const i691EvalLoopName = "eval-t107-steps120-refresh-cox-policyblocked-zero"

func i691Loop(name string, iteration int) *coxv1alpha1.Loop {
	return &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     coxv1alpha1.LoopStatus{Iteration: iteration},
	}
}

// assertI691JobName checks the I691 acceptance shape of a derived Job name:
// <= 63 bytes, a valid K8s object name, and stable across calls (the
// operator would otherwise create a new Job per reconcile). It returns the
// name for the caller's further assertions.
func assertI691JobName(t *testing.T, fn func(*coxv1alpha1.Loop) string, label string, loop *coxv1alpha1.Loop) string {
	t.Helper()
	got := fn(loop)
	if len(got) > 63 {
		t.Fatalf("%s: %q is %d bytes (must be <= 63 — the batchv1.Job job-name label default rejects >63 at admission, GH #691)", label, got, len(got))
	}
	if !k8sJobNameShape.MatchString(got) {
		t.Fatalf("%s: %q is not a valid K8s object name", label, got)
	}
	if again := fn(i691Loop(loop.Name, loop.Status.Iteration)); again != got {
		t.Fatalf("%s: %q is not stable across calls (the operator would create a new Job per reconcile)", label, got)
	}
	return got
}

// i691LongLoopNames returns two Loop names over 200 chars that share the
// truncation prefix (the collision-safety pair: only the name hash may
// distinguish the derived names).
func i691LongLoopNames() (string, string) {
	return strings.Repeat("a", 220), strings.Repeat("a", 219) + "b"
}

func TestI691VerifyJobName(t *testing.T) {
	// AC1: a >200-char Loop name derives a <= 63-byte, valid, stable name.
	long, other := i691LongLoopNames()
	got := assertI691JobName(t, verifyJobName, "verify (220-char loop)", i691Loop(long, 1))
	// Collision-safe: the two loops share the 44-char truncation prefix, so
	// the hash must distinguish them.
	if got2 := verifyJobName(i691Loop(other, 1)); got2 == got {
		t.Fatalf("collision: loops %q... and %q... both derive %q (the hash must carry the full name)", long[:20], other[:20], got)
	}
	// The iteration still rides the name (I65 recreate-by-UID depends on the
	// name changing per iteration).
	if n2 := verifyJobName(i691Loop(long, 2)); n2 == got {
		t.Fatalf("iteration 2 must derive a different name (I65 recreate-by-UID): got the same %q", n2)
	}
	// AC3 regression gate: short names are byte-for-byte unchanged.
	if n := verifyJobName(i691Loop("loop-a", 0)); n != "loop-a-verify-1" {
		t.Fatalf("short name changed: got %q, want loop-a-verify-1", n)
	}
	if n := verifyJobName(i691Loop("loop-a", 3)); n != "loop-a-verify-3" {
		t.Fatalf("short name changed: got %q, want loop-a-verify-3", n)
	}
	// Boundary: 54 chars + "-verify-1" = exactly 63 bytes -> raw form.
	if n := verifyJobName(i691Loop(strings.Repeat("b", 54), 1)); n != strings.Repeat("b", 54)+"-verify-1" {
		t.Fatalf("54-char loop must stay raw (63 bytes exactly): got %q", n)
	}
	// 55 chars + "-verify-1" = 64 bytes -> capped to 63.
	if n := verifyJobName(i691Loop(strings.Repeat("b", 55), 1)); len(n) != 63 {
		t.Fatalf("55-char loop must be capped to 63 bytes: got %q (%d bytes)", n, len(n))
	}
}

func TestI691MemoryWriterJobName(t *testing.T) {
	// AC1: a >200-char Loop name derives a <= 63-byte, valid, stable name.
	long, other := i691LongLoopNames()
	got := assertI691JobName(t, memoryWriterJobName, "memory-writer (220-char loop)", i691Loop(long, 0))
	if got2 := memoryWriterJobName(i691Loop(other, 0)); got2 == got {
		t.Fatalf("collision: loops %q... and %q... both derive %q (the hash must carry the full name)", long[:20], other[:20], got)
	}
	// The exact defect case from GH #691: the 49-char eval Loop name derived
	// a 64-byte memory-writer Job name pre-fix; it must now be <= 63.
	if n := memoryWriterJobName(i691Loop(i691EvalLoopName, 0)); len(n) > 63 {
		t.Fatalf("#691 eval name: %q is %d bytes (was 64 pre-fix, rejected at admission)", n, len(n))
	}
	// AC3 regression gate: short names are byte-for-byte unchanged.
	if n := memoryWriterJobName(i691Loop("loop-a", 0)); n != "loop-a-memory-write-1" {
		t.Fatalf("short name changed: got %q, want loop-a-memory-write-1", n)
	}
	// Boundary: 48 chars + "-memory-write-1" = exactly 63 bytes -> raw form;
	// 49 chars = 64 -> capped (the #691 threshold).
	if n := memoryWriterJobName(i691Loop(strings.Repeat("c", 48), 0)); n != strings.Repeat("c", 48)+"-memory-write-1" {
		t.Fatalf("48-char loop must stay raw (63 bytes exactly): got %q", n)
	}
	if n := memoryWriterJobName(i691Loop(strings.Repeat("c", 49), 0)); len(n) != 63 {
		t.Fatalf("49-char loop must be capped to 63 bytes: got %q (%d bytes)", n, len(n))
	}
}

func TestI691JudgeJobName(t *testing.T) {
	// AC1: a >200-char Loop name derives a <= 63-byte, valid, stable name.
	long, _ := i691LongLoopNames()
	loop := i691Loop(long, 1)
	got := assertI691JobName(t, judgeJobName, "judge (220-char loop)", loop)
	// The judge reuses the verify Job's name with the component word swapped
	// (the operator lists both side by side in the pod list).
	if want := strings.Replace(verifyJobName(loop), "-verify-", "-judge-", 1); got != want {
		t.Fatalf("judge must reuse the verify name with the judge suffix: got %q, want %q", got, want)
	}
	// AC3 regression gate: short names are byte-for-byte unchanged (also
	// pinned in loop_judge_job_test.go; kept here next to the long-name
	// tests as the I691 regression gate).
	if n := judgeJobName(i691Loop("loop-a", 0)); n != "loop-a-judge-1" {
		t.Fatalf("short name changed: got %q, want loop-a-judge-1", n)
	}
}

func TestI691DerivedNameCap(t *testing.T) {
	// The cap itself (shared by verify/memory-writer/judge and the
	// pre-existing clone/egress/deliver callers): the same (name, suffix)
	// pair always derives the same capped name, and a name that already fits
	// the budget is returned unchanged.
	const suffix = "-verify-1"
	long := strings.Repeat("d", 220)
	first := derivedName(long, suffix)
	if len(first) != 63 {
		t.Fatalf("derivedName must cap to 63 bytes: got %q (%d bytes)", first, len(first))
	}
	if again := derivedName(long, suffix); again != first {
		t.Fatalf("derivedName is not deterministic: %q vs %q", first, again)
	}
	if short := derivedName("loop-a", suffix); short != "loop-a-verify-1" {
		t.Fatalf("derivedName must leave fitting names unchanged: got %q", short)
	}
	// Collision-safe: two 220-char loops sharing the 44-char prefix derive
	// different names.
	long2 := strings.Repeat("d", 219) + "e"
	if derivedName(long2, suffix) == first {
		t.Fatalf("collision: two long loops with a shared prefix derive the same name %q", first)
	}
}

func TestI691HandoffJobName(t *testing.T) {
	long, other := i691LongLoopNames()
	got := assertI691JobName(t, handoffJobName, "handoff (220-char loop)", i691Loop(long, 0))
	if got2 := handoffJobName(i691Loop(other, 0)); got2 == got {
		t.Fatalf("two Loops share the Job name %q", got)
	}
	if n := handoffJobName(i691Loop("loop-a", 3)); n != "loop-a-handoff-3" {
		t.Fatalf("short name = %q", n)
	}
}
