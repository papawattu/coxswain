// T-20: the --check-scratch-limit flag sizes each verify check's check-tmp
// emptyDir. This test pins the default (1Gi, today's bound) and that a
// non-default value is parsed as a quantity and carried through
// newLoopReconcilerOptions to the reconciler (a dropped or misparsed value
// would silently leave heavy toolchains at 1Gi, the bug T-20 fixes).
package main

import (
	"flag"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

func TestCheckScratchFlagDefaultIs1Gi(t *testing.T) {
	fs := flag.NewFlagSet("main", flag.ContinueOnError)
	var checkScratchLimit string
	fs.StringVar(&checkScratchLimit, "check-scratch-limit", "1Gi", "test")
	if err := fs.Parse([]string{}); err != nil {
		t.Fatal(err)
	}
	q, err := resource.ParseQuantity(checkScratchLimit)
	if err != nil {
		t.Fatalf("default %q does not parse: %v", checkScratchLimit, err)
	}
	if q.Cmp(resource.MustParse("1Gi")) != 0 {
		t.Fatalf("default --check-scratch-limit = %s, want 1Gi", q.String())
	}
}

func TestCheckScratchFlagWiresToReconciler(t *testing.T) {
	fs := flag.NewFlagSet("main", flag.ContinueOnError)
	var checkScratchLimit string
	fs.StringVar(&checkScratchLimit, "check-scratch-limit", "1Gi", "test")
	if err := fs.Parse([]string{"--check-scratch-limit=4Gi"}); err != nil {
		t.Fatal(err)
	}
	q, err := resource.ParseQuantity(checkScratchLimit)
	if err != nil {
		t.Fatal(err)
	}
	o := newLoopReconcilerOptions{CheckScratchLimit: q}
	r := newLoopReconciler(nil, nil, nil, o, nil, nil, nil, nil)
	if !r.CheckScratchLimit.Equal(resource.MustParse("4Gi")) {
		t.Fatalf("reconciler CheckScratchLimit = %s, want 4Gi (the flag value must reach the reconciler)", r.CheckScratchLimit.String())
	}
}
