package main

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestAgentHarnessFlag(t *testing.T) {
	f := newAgentHarnessFlag()
	for _, v := range []string{
		"pi=registry.example/agent-pi@sha256:abc",
		"opencode=local/agent-opencode:dev,memory=2Gi,cpu=1",
	} {
		if err := f.Set(v); err != nil {
			t.Fatalf("Set(%q) = %v", v, err)
		}
	}
	want := "opencode=local/agent-opencode:dev,memory=2Gi,cpu=1;pi=registry.example/agent-pi@sha256:abc"
	if got := f.String(); got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
	if q := f.limits["opencode"][corev1.ResourceMemory]; q.String() != "2Gi" {
		t.Fatalf("opencode memory limit = %s, want 2Gi", q.String())
	}
	if _, ok := f.limits["pi"]; ok {
		t.Fatal("pi has no limits given: it must keep the default")
	}
	// D154 (b): shell=none is the operator's attestation that the adapter
	// runs no shell. It parses, round-trips through String(), and a Loop
	// whose harness carries it is exempted from D46's /bin/sh requirement.
	if err := f.Set("standard-agent=local/agent-standard-agent:1.0,shell=none"); err != nil {
		t.Fatalf("Set(shell=none) = %v", err)
	}
	if !f.shellFree["standard-agent"] {
		t.Fatal("shell=none must record the shell-free attestation")
	}
	if _, ok := f.shellFree["pi"]; ok {
		t.Fatal("pi was not declared shell-free: it must not be")
	}
	if got := f.String(); !strings.Contains(got, "standard-agent=local/agent-standard-agent:1.0,shell=none") {
		t.Fatalf("String() = %q; must round-trip shell=none", got)
	}
	// A fresh flag parses the round-tripped form back to the same state.
	f2 := newAgentHarnessFlag()
	if err := f2.Set(strings.Split(f.String(), ";")[2]); err != nil {
		t.Fatalf("re-parsing the round-tripped entry = %v", err)
	}
	if !f2.shellFree["standard-agent"] || f2.images["standard-agent"] != "local/agent-standard-agent:1.0" {
		t.Fatalf("round-trip lost the shell-free attestation or the image: %v %v", f2.shellFree, f2.images)
	}
	for _, bad := range []string{
		"pi",                          // no image
		"pi=",                         // empty image
		"Pi=img",                      // not the CRD's pattern
		"-pi=img",                     // not the CRD's pattern
		"pi=img with space",           // whitespace
		"pi=other",                    // listed twice
		"x=img,memory=lots",           // not a quantity
		"x=img,memory=0",              // not positive
		"x=img,gpu=1",                 // unknown option
		"x=img,memory=1Gi,memory=2Gi", // given twice
		"a234567890123456789012345678901234567890x=img", // 41 characters
		"y=img,shell=sh",               // "none" is the only accepted shell= value
		"y=img,shell=",                 // empty shell= value
		"y=img,shell=none,shell=none",  // given twice
		"y=img,shell",                  // no value at all
	} {
		if err := f.Set(bad); err == nil {
			t.Errorf("Set(%q) = nil; want an error", bad)
		}
	}
}
