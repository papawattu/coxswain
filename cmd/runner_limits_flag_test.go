package main

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestRunnerLimitsFlag(t *testing.T) {
	f := newRunnerLimitsFlag()
	if err := f.Set("memory=1Gi,cpu=1"); err != nil {
		t.Fatalf("Set(%q) = %v", "memory=1Gi,cpu=1", err)
	}
	if got, want := f.String(), "memory=1Gi,cpu=1"; got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
	if q := f.limits[corev1.ResourceMemory]; q.String() != "1Gi" {
		t.Fatalf("memory limit = %s, want 1Gi", q.String())
	}
	if q := f.limits[corev1.ResourceCPU]; q.String() != "1" {
		t.Fatalf("cpu limit = %s, want 1", q.String())
	}

	// A single key: only memory is set.
	m := newRunnerLimitsFlag()
	if err := m.Set("memory=2Gi"); err != nil {
		t.Fatalf("Set(%q) = %v", "memory=2Gi", err)
	}
	if _, ok := m.limits[corev1.ResourceCPU]; ok {
		t.Fatal("cpu limit set though not given")
	}

	// A lone cpu is valid too.
	if err := (newRunnerLimitsFlag()).Set("cpu=1"); err != nil {
		t.Fatalf("Set(%q) = %v; a lone cpu is valid", "cpu=1", err)
	}

	// Empty value means no limits.
	e := newRunnerLimitsFlag()
	if err := e.Set(""); err != nil {
		t.Fatalf("Set(\"\") = %v", err)
	}
	if len(e.limits) != 0 {
		t.Fatalf("empty value set limits %v", e.limits)
	}

	for _, bad := range []string{
		"memory=lots",           // not a quantity
		"memory=0",              // not positive
		"cpu=-1",                // not positive
		"gpu=1",                 // unknown option
		"memory=1Gi,memory=2Gi", // given twice
	} {
		if err := (newRunnerLimitsFlag()).Set(bad); err == nil {
			t.Errorf("Set(%q) = nil; want an error", bad)
		}
	}

	// Non-repeatable: a second Set errors.
	if err := f.Set("memory=1Gi"); err == nil {
		t.Fatal("a second Set succeeded; the flag is non-repeatable")
	}
}
