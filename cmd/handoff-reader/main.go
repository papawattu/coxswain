// Command handoff-reader is the handoff-read Job's entrypoint (slice M2 of
// docs/PLAN-VOYAGES.md). It is operator code: it reads the agent's
// .coxswain/handoff.json from the read-only workspace mount, screens it
// (pkg/handoff) and writes one bounded JSON line to its termination message.
//
// Env:
//
//	COX_WORKSPACE            the workspace mount (default /workspace)
//	COX_HANDOFF_REPORT_PATH  the termination-message path (required)
//
// A missing or refused handoff is a report, not a failure: the command exits 0
// whenever it wrote the report, and 1 only when it could not.
package main

import (
	"fmt"
	"os"

	"github.com/papawattu/coxswain/pkg/handoff"
)

func main() { os.Exit(run()) }

func run() int {
	workspace := os.Getenv("COX_WORKSPACE")
	if workspace == "" {
		workspace = "/workspace"
	}
	report := handoff.ReadWorkspace(workspace)
	path := os.Getenv("COX_HANDOFF_REPORT_PATH")
	if path == "" {
		fmt.Fprintln(os.Stderr, "handoff-reader: COX_HANDOFF_REPORT_PATH is not set")
		return 1
	}
	if err := os.WriteFile(path, []byte(report.Line()), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "handoff-reader: could not write the report")
		return 1
	}
	// The pod log says what happened without repeating the agent's text.
	fmt.Printf("handoff-reader: status=%s reason=%q\n", report.Status, report.Reason)
	return 0
}
