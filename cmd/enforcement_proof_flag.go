package main

import (
	"flag"

	ctrl "github.com/papawattu/coxswain/internal/controller"
)

const enforcementProofFlag = "enforcement-proof-timeout"

// registerEnforcementProofFlag registers --enforcement-proof-timeout (ADR-0017).
// buildLoopReconcilerOptions rejects a value that is not above 0: the runner would
// refuse it and end at once.
func registerEnforcementProofFlag(fs *flag.FlagSet) {
	fs.Duration(enforcementProofFlag, ctrl.DefaultEnforcementProofTimeout,
		"How long the runner of a new agent container waits for the proof that KubeArmor enforces the exec and files "+
			"lists of the policy. Without the proof the agent does not start, the Loop shows the condition "+
			"SandboxEnforcementNotProven, and the runner tries again. Must be more than 0.")
}
