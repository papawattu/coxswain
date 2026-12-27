// Command coxswain-init is the entrypoint of the sandbox pod's shell-free
// init containers (D154, mechanism (a): the operator decision 12-03). It is
// OPERATOR-CONTROLLED code — the same trust level as the operator (the
// coxswain-memory-write pattern): the init containers exec this binary (ONE
// exec, no shell, no busybox applets) instead of /bin/sh -c scripts, so a
// shell-free exec allowlist under KubeArmor Block enforcement does not block
// the inits and wedge the sandbox. The binary is built into the operator
// image (Dockerfile) and the init containers run the operator's own image
// (--memory-writer-image, the only deployment image guaranteed to carry the
// operator binaries).
//
// Subcommands (each is ONE process invocation — the pod runtime execs it,
// no shell in between):
//
//	coxswain-init phase-init --dest /workspace \
//	    --phase <status.desiredPhase> --iteration <n> --plan-attempt <n> \
//	    [--plan-hash <sha>] [--plan-feedback <text>] [--verify-feedback <text>]
//
//	coxswain-init memory-copy-in --src /memory --dest /workspace/.coxswain/memory
//
// Values travel as argv entries (not a shell), so a plan-feedback reason with
// quotes, spaces, newlines or shell metacharacters is written VERBATIM — the
// F37 injection-safety property now holds by construction (there is no
// shell to quote for). Empty plan-hash / plan-feedback REMOVES the file (the
// B3 approval-file contract).
//
// Exit 0 on success; exit 1 with the error on stderr on a failure (the
// container fails, the operator's reconcile sees the init failure).
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/papawattu/coxswain/internal/initcmds"
)

func main() {
	if len(os.Args) < 2 {
		fatal("usage: coxswain-init <phase-init|memory-copy-in> [flags]")
	}
	var err error
	switch os.Args[1] {
	case "phase-init":
		err = phaseInit(os.Args[2:])
	case "memory-copy-in":
		err = memoryCopyIn(os.Args[2:])
	default:
		err = fmt.Errorf("unknown subcommand %q (want phase-init or memory-copy-in)", os.Args[1])
	}
	if err != nil {
		fatal(err.Error())
	}
}

// fatal prints to stderr and exits 1 (the init container fails loud).
func fatal(msg string) {
	fmt.Fprintln(os.Stderr, "coxswain-init:", msg)
	os.Exit(1)
}

func phaseInit(args []string) error {
	fs := flag.NewFlagSet("phase-init", flag.ExitOnError)
	dest := fs.String("dest", "", "the workspace mount (required)")
	phase := fs.String("phase", "", "status.desiredPhase (empty value: no phase files written)")
	iteration := fs.Int("iteration", 0, "status.iteration")
	planAttempt := fs.Int("plan-attempt", 0, "status.planAttempt")
	planHash := fs.String("plan-hash", "", "the plan's SHA-256 (empty value removes the plan-hash file)")
	planFeedback := fs.String("plan-feedback", "", "the rejection reason (empty value removes the plan-feedback file)")
	verifyFeedback := fs.String("verify-feedback", "",
		"the failed check for an Implementing run (empty value removes the verify-feedback file)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dest == "" {
		return fmt.Errorf("--dest is required")
	}
	if err := initcmds.ApplyPhaseInit(initcmds.PhaseInitValues{
		Dest:           *dest,
		Phase:          *phase,
		Iteration:      *iteration,
		PlanAttempt:    *planAttempt,
		PlanHash:       *planHash,
		PlanFeedback:   *planFeedback,
		VerifyFeedback: *verifyFeedback,
	}); err != nil {
		return err
	}
	fmt.Println("phase-init: done")
	return nil
}

func memoryCopyIn(args []string) error {
	fs := flag.NewFlagSet("memory-copy-in", flag.ExitOnError)
	src := fs.String("src", "", "the memory PVC mount (required)")
	dest := fs.String("dest", "", "the workspace's .coxswain/memory dir (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *src == "" || *dest == "" {
		return fmt.Errorf("--src and --dest are required")
	}
	if err := initcmds.ApplyMemoryCopyIn(*src, *dest); err != nil {
		return err
	}
	fmt.Println("memory-copy-in: done")
	return nil
}
