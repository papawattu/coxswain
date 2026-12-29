package runner

// The enforcement proof (ADR-0017): KubeArmor enforces the exec and files lists
// of an AgentPolicy on a new container only after a delay. The runner tries
// something that the lists forbid until KubeArmor refuses it, and it starts no
// harness before that.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
)

// ExitNoEnforcementProof is the runner's exit code when it has no proof inside
// the limit. The operator holds the Loop for it, so no other path may end with
// this code. It is EX_TEMPFAIL of sysexits.h: a later try can succeed.
const ExitNoEnforcementProof = 75

// The lists that can be proven, as the operator names them in the flag.
const (
	proofListExec  = "exec"
	proofListFiles = "files"
)

// The files that the operator mounts for the proof. No list may allow them.
const (
	proofExecPath = "/coxswain-proof/exec"
	proofFilePath = "/coxswain-proof/file"
)

const (
	// proofRefusals is how many refusals in a row prove a list.
	proofRefusals = 2
	// The runner tries often at first. A long wait has fewer tries, because each
	// refusal is a record in KubeArmor.
	proofFastTime     = 5 * time.Second
	proofFastInterval = 50 * time.Millisecond
	proofSlowInterval = 500 * time.Millisecond
)

// The modes of access(2).
const (
	accessExec = 0x1
	accessRead = 0x4
)

// ParseProofLists reads the value of -prove-enforcement: the names of the lists,
// with a comma between them. An unknown or missing name is an error, because a
// list without a proof must never look proven.
func ParseProofLists(value string) ([]string, error) {
	lists := strings.Split(value, ",")
	for _, list := range lists {
		if list != proofListExec && list != proofListFiles {
			return nil, fmt.Errorf("unknown list %q (known: %s, %s)", list, proofListExec, proofListFiles)
		}
	}
	return lists, nil
}

// ProveEnforcement returns nil after KubeArmor refused a try for each list, and
// logs how long that took. Without a proof inside the limit it writes the reason
// to the termination message (terminationLog, or the default path if empty) and
// returns an error. If ctx ends first, it returns the error of ctx and writes
// nothing, because the pod is being deleted.
func ProveEnforcement(ctx context.Context, lists []string, limit time.Duration, terminationLog string) error {
	return newEnforcementProof(lists, limit).prove(ctx, terminationLog)
}

// enforcementProof is one proof. Specs replace the clock and the kernel calls.
type enforcementProof struct {
	lists []string
	limit time.Duration

	now  func() time.Time
	wait func(ctx context.Context, d time.Duration)

	start  func(path string) error
	open   func(path string) error
	access func(path string, mode uint32) error
}

func newEnforcementProof(lists []string, limit time.Duration) enforcementProof {
	return enforcementProof{
		lists: lists, limit: limit,
		now: time.Now, wait: waitFor,
		start: startFile, open: openFile, access: syscall.Access,
	}
}

func (p enforcementProof) prove(ctx context.Context, terminationLog string) error {
	log.Printf("runner: waiting up to %s until KubeArmor enforces: %s", p.limit, strings.Join(p.lists, ", "))
	report, err := p.run(ctx)
	if err == nil {
		log.Printf("runner: KubeArmor enforces the policy: %s", report)
		return nil
	}
	if ctx.Err() != nil {
		return err
	}
	if terminationLog == "" {
		terminationLog = claimWritePath
	}
	if werr := os.WriteFile(terminationLog, []byte(err.Error()), 0o644); werr != nil {
		log.Printf("runner: could not write the termination message: %v", werr)
	}
	return err
}

// proofState is what the tries for one list gave so far.
type proofState struct {
	list     string
	tries    int
	refusals int // in a row
	proven   bool
	after    time.Duration // when it was proven
	last     string        // why the last try was not a refusal
}

// run tries each list until it is proven. The report names the time of each list.
func (p enforcementProof) run(ctx context.Context) (report string, err error) {
	begin := p.now()
	states := make([]proofState, len(p.lists))
	for i, list := range p.lists {
		states[i].list = list
	}
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		for i := range states {
			if s := &states[i]; !s.proven {
				p.try(s)
				s.after = p.now().Sub(begin)
			}
		}
		if ctx.Err() != nil { // the pod was deleted during the tries
			return "", ctx.Err()
		}
		if !slices.ContainsFunc(states, func(s proofState) bool { return !s.proven }) {
			return provenReport(states), nil
		}
		elapsed := p.now().Sub(begin)
		if elapsed >= p.limit {
			return "", noProofError(states, p.limit)
		}
		interval := proofSlowInterval
		if elapsed < proofFastTime {
			interval = proofFastInterval
		}
		p.wait(ctx, min(interval, p.limit-elapsed))
	}
}

// try makes one try for the list of s and counts the answer.
func (p enforcementProof) try(s *proofState) {
	s.tries++
	refused, why := p.refused(s.list)
	if !refused {
		s.refusals, s.last = 0, why
		return
	}
	s.refusals++
	s.last = "refused only once"
	s.proven = s.refusals >= proofRefusals
}

// refused reports whether KubeArmor refused one try for the list, and if not, why
// the answer is no proof.
//
// access(2) checks the mode, the owner and the mount options, and KubeArmor does
// not answer it. So a refusal counts only if access(2) allows the same use:
// otherwise a wrong file mode would look like a proof.
func (p enforcementProof) refused(list string) (bool, string) {
	try, path, mode, use := p.start, proofExecPath, uint32(accessExec), "start"
	if list == proofListFiles {
		try, path, mode, use = p.open, proofFilePath, accessRead, "open"
	}
	err := try(path)
	switch {
	case err == nil, list == proofListExec && errors.Is(err, syscall.ENOEXEC):
		return false, fmt.Sprintf("the %s of %s was not refused", use, path)
	case !errors.Is(err, syscall.EACCES) && !errors.Is(err, syscall.EPERM):
		return false, fmt.Sprintf("the %s of %s gave another error: %v", use, path, err)
	}
	if aerr := p.access(path, mode); aerr != nil {
		return false, fmt.Sprintf("%s is not usable, so its refusal proves nothing: %v", path, aerr)
	}
	return true, ""
}

func provenReport(states []proofState) string {
	parts := make([]string, len(states))
	for i, s := range states {
		parts[i] = fmt.Sprintf("%s list proven after %s (%d tries)", s.list, s.after.Round(time.Millisecond), s.tries)
	}
	return strings.Join(parts, ", ")
}

// noProofError names each list without a proof and its last answer.
func noProofError(states []proofState, limit time.Duration) error {
	var parts []string
	for _, s := range states {
		if !s.proven {
			parts = append(parts, fmt.Sprintf("%s list (%s)", s.list, s.last))
		}
	}
	return fmt.Errorf("EnforcementNotProven: the agent was not started, because there was no proof within %s "+
		"that KubeArmor enforces the policy. Without a proof: %s", limit, strings.Join(parts, ", "))
}

// waitFor waits for d or until ctx ends.
func waitFor(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// startFile starts the file as a program and returns the answer of the kernel. The
// proof file is not a program, so the answer is an error. If something did start,
// startFile ends it.
func startFile(path string) error {
	proc, err := os.StartProcess(path, []string{path}, &os.ProcAttr{})
	if err != nil {
		return err
	}
	_ = proc.Kill()
	_, _ = proc.Wait()
	return nil
}

// openFile opens the file for reading and closes it again.
func openFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}
