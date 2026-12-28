package main

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/papawattu/coxswain/internal/cni"
)

// The defaults are part of the operator's interface: a change here changes
// what every install does without a flag.
func TestDefaultCNIProbeTimings(t *testing.T) {
	d := defaultCNIProbeTimings()
	if err := d.validate(); err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}
	if d.ProbeTimeout != 120*time.Second {
		t.Errorf("default --cni-probe-timeout = %s, want 120s", d.ProbeTimeout)
	}
	if d.FenceWaitBudget != cni.DefaultFenceWaitBudget {
		t.Errorf("default --cni-fence-wait-budget = %s, want %s", d.FenceWaitBudget, cni.DefaultFenceWaitBudget)
	}
}

// I280: a budget that is not positive, or that is not below the probe timeout,
// is a startup error that names both flags and both values.
//
// Mutation: remove the check from validate → every rejecting case fails.
func TestCNIProbeTimingsValidate(t *testing.T) {
	const s = time.Second
	cases := []struct {
		name    string
		in      cniProbeTimings
		wantErr string
	}{
		{"just below the timeout", cniProbeTimings{ProbeTimeout: 120 * s, FenceWaitBudget: 120*s - 1}, ""},
		{"smallest positive budget", cniProbeTimings{ProbeTimeout: 120 * s, FenceWaitBudget: 1}, ""},
		{"zero budget", cniProbeTimings{ProbeTimeout: 120 * s, FenceWaitBudget: 0},
			"--cni-fence-wait-budget (0s) must be positive and below --cni-probe-timeout (2m0s)"},
		{"negative budget", cniProbeTimings{ProbeTimeout: 120 * s, FenceWaitBudget: -s},
			"--cni-fence-wait-budget (-1s) must be positive and below --cni-probe-timeout (2m0s)"},
		{"budget equal to the timeout", cniProbeTimings{ProbeTimeout: 120 * s, FenceWaitBudget: 120 * s},
			"--cni-fence-wait-budget (2m0s) must be positive and below --cni-probe-timeout (2m0s)"},
		{"budget above the timeout", cniProbeTimings{ProbeTimeout: 120 * s, FenceWaitBudget: 121 * s},
			"--cni-fence-wait-budget (2m1s) must be positive and below --cni-probe-timeout (2m0s)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.in.validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("validate() = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// runMainEnv makes TestMainRejectsBadCNIProbeTimings run main() in a child
// process, because main ends with os.Exit.
const runMainEnv = "COXSWAIN_TEST_RUN_MAIN_ARGS"

// I280: main must call the check. The child never reaches a cluster: without
// the check it stops at the next startup check, the empty
// --memory-writer-image, which is also the control case.
//
// Mutation: remove the validate call from main → the rejecting case fails.
func TestMainRejectsBadCNIProbeTimings(t *testing.T) {
	if args, ok := os.LookupEnv(runMainEnv); ok {
		os.Args = append([]string{"manager"}, strings.Fields(args)...)
		main()
		return
	}
	const (
		budgetMsg = "Invalid CNI probe timings"
		imageMsg  = "Invalid --memory-writer-image"
	)
	cases := []struct {
		name, args string
		want       []string
		notWant    string
	}{
		{"budget equal to the timeout", "--cni-fence-wait-budget=45s --cni-probe-timeout=45s",
			[]string{budgetMsg, "--cni-fence-wait-budget (45s) must be positive and below --cni-probe-timeout (45s)"}, imageMsg},
		{"control: the default timings pass", "--memory-writer-image=", []string{imageMsg}, budgetMsg},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestMainRejectsBadCNIProbeTimings$")
			cmd.Env = append(os.Environ(), runMainEnv+"="+tc.args)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("main ended with %v, want exit code 1; output:\n%s", err, out)
			}
			for _, want := range tc.want {
				if !strings.Contains(string(out), want) {
					t.Errorf("output does not contain %q:\n%s", want, out)
				}
			}
			if strings.Contains(string(out), tc.notWant) {
				t.Errorf("output contains %q:\n%s", tc.notWant, out)
			}
		})
	}
}
