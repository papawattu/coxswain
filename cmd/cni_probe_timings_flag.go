package main

import (
	"fmt"
	"time"

	"github.com/papawattu/coxswain/internal/cni"
)

// cniProbeTimings holds the two flags that bound the CNI self-test (D38):
// --cni-probe-timeout and --cni-fence-wait-budget.
type cniProbeTimings struct {
	ProbeTimeout    time.Duration
	FenceWaitBudget time.Duration
}

func defaultCNIProbeTimings() cniProbeTimings {
	return cniProbeTimings{
		ProbeTimeout:    120 * time.Second,
		FenceWaitBudget: cni.DefaultFenceWaitBudget,
	}
}

// validate rejects a fence-wait budget that cannot work (I280). The probe's
// policy pass starts with the fence-wait, so the budget must end before the
// probe's own timeout does.
func (t cniProbeTimings) validate() error {
	if t.FenceWaitBudget <= 0 || t.FenceWaitBudget >= t.ProbeTimeout {
		return fmt.Errorf("--cni-fence-wait-budget (%s) must be positive and below --cni-probe-timeout (%s)",
			t.FenceWaitBudget, t.ProbeTimeout)
	}
	return nil
}
