package cli

// MemoryReader reads the memory PVC (the `cox memory` command's real
// boundary: a read-only peek pod against the memory PVC, the same pattern as
// peekWorkspaceReader reads the workspace PVC). The CLI inspects the shared
// lessons for a repo (P5a); it does NOT write (P5b's writer Job writes; P5c
// export/import is manual).
//
// Read returns (the memory's contents, whether any file was found, error).
// found is false when the PVC exists but is empty (a fresh repo with no
// lessons yet); a missing PVC (a repo the operator has never run a Loop on)
// is memoryNotFoundErr (the CLI prints a note, not an error).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/papawattu/coxswain/pkg/memkey"
)

type MemoryReader interface {
	// Read returns the memory PVC's contents (all files, one per block with
	// the file name as a header), whether any file was found, and an error. A
	// missing PVC is memoryNotFoundErr (a fresh repo: the CLI prints a note).
	Read(ctx context.Context, pvcName string) (string, bool, error)
}

// peekMemoryReader is the real MemoryReader: a read-only peek pod against the
// memory PVC (the same kubectl-seam pattern as peekWorkspaceReader). The peek
// pod mounts the memory PVC READ-ONLY (the CLI never writes the memory PVC)
// and cats its files (one per block, the file name as a header). It reuses
// the peekWorkspaceReader's kubectl exec seams (create/get/logs/delete) so
// the outcome parsing is testable without a cluster (the same F7 rule: a
// failed cat is an error, never content).
type peekMemoryReader struct {
	ns string

	// kubectlCreate / kubectlGet / kubectlLogs / kubectlDelete are the
	// kubectl exec seams (the same as peekWorkspaceReader; nil = the real
	// kubectl). They default to the real kubectl when nil. The create seam
	// returns the command's stdout as well: `kubectl create` prints
	// "pod/<name> created", the only place the pod's real name exists before
	// the label lookup could answer (T-197 AC5).
	kubectlCreate func(ctx context.Context, stdin string, args ...string) (string, error)
	kubectlGetFn  func(ctx context.Context, args ...string) (string, error)
	kubectlLogsFn func(ctx context.Context, args ...string) (string, error)
	kubectlDelete func(ctx context.Context, args ...string) error
}

// Read returns the memory of pvcName as (content, found, error). found is
// true when the pod reported at least one file; an empty memory is
// ("", false, nil) ONLY on a pod-reported zero count. T-197 AC3: a PVC read
// error that is not NotFound is an error, never "no memory yet".
func (p *peekMemoryReader) Read(ctx context.Context, pvcName string) (string, bool, error) {
	raw, count, err := p.runPod(ctx, pvcName, true, []string{memShell, "-c", memoryReadScript})
	if err != nil {
		return "", false, err
	}
	content, _, ok := parseCountLine(raw)
	if !ok {
		// runPod verified the count line; unreachable without a bug.
		return "", false, fmt.Errorf("cli: memory read %s: the verified log lost its count line", pvcName)
	}
	return content, count > 0, nil
}

// memoryReadScript is the read pod's script (one file per block, the file
// name as a header). It leaves out the temporary files (memkey.IsTempFile).
// T-197 AC3: the directory check is explicit — a missing or unreadable
// /memory fails loudly (exit 1 with a message on stderr). Exit 0 with empty
// output would read as "empty memory", which is how the false "empty"
// reports started. find's errors are captured, never discarded. The last
// line is the pod's report of how many files it read ("memory-files: <n>");
// the CLI verifies it before trusting the content (AC2).
const memoryReadScript = `if [ ! -d /memory ] || [ ! -r /memory ]; then echo "memory-read-failed: /memory is not a readable directory" >&2; exit 1; fi; files=$(find /memory -mindepth 1 -maxdepth 1 -type f ! -name '.tmp-*' ! -name '*.txt.tmp' 2>&1) || { echo "memory-read-failed: find: $files" >&2; exit 1; }; count=0; for f in $files; do [ -r "$f" ] || { echo "memory-read-failed: cannot read $f" >&2; exit 1; }; echo "-- ${f#/memory/}:"; cat "$f"; echo; count=$((count+1)); done; echo "memory-files: $count"`

// memoryPodImage is the pods' image, pinned (a floating tag would run
// whatever the registry serves against the memory PVC). The same image the
// RWX helper uses (hack/rwx-storage.sh).
const memoryPodImage = "docker.io/library/busybox:1.36"

// memoryPodManifest renders the hardened pod that runs a command against the
// memory PVC: non-root UID 65532 (the P5b writer's UID), read-only rootfs,
// drop ALL, no privilege escalation, seccomp RuntimeDefault, and NO
// ServiceAccount token (the pod needs no API access; the import pod mounts the
// PVC read-write, so it must not carry a credential). The PVC is mounted
// read-only unless readOnly is false (the import writer only).
func memoryPodManifest(ns, pvcName string, readOnly bool, command []string) (string, error) {
	cmdJSON, err := json.Marshal(command) // JSON is valid YAML flow syntax.
	if err != nil {
		return "", fmt.Errorf("encode memory pod command: %w", err)
	}
	return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  generateName: cox-memory-peek-
  namespace: %s
  labels:
    coxswain.io/memory-peek: "%s"
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    seccompProfile:
      type: RuntimeDefault
  containers:
  - name: peek
    image: %s
    imagePullPolicy: IfNotPresent
    securityContext:
      runAsNonRoot: true
      runAsUser: 65532
      runAsGroup: 65532
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: true
      capabilities:
        drop: ["ALL"]
    resources: %s
    command: %s
    volumeMounts:
    - name: mem
      mountPath: /memory
      readOnly: %t
  volumes:
  - name: mem
    persistentVolumeClaim:
      claimName: %s
      readOnly: %t
`, ns, memkey.Key(pvcName), memoryPodImage, peekPodResources, cmdJSON, readOnly, pvcName, readOnly), nil
}

// runPod runs one hardened pod against the memory PVC with the given command
// and returns its log (found=false when the log is empty). readOnly selects
// the PVC mount mode: Read (inspect, export) is read-only; only the P5d
// import writes (readOnly=false). A missing PVC is memoryNotFoundErr.
func (p *peekMemoryReader) runPod(ctx context.Context, pvcName string, readOnly bool, command []string) (string, int, error) {
	op := "read"
	if !readOnly {
		op = "write"
	}
	// The PVC is the signal (T-197 AC3): only the API server's NotFound means
	// "no memory yet". Any other error (forbidden, unreachable, rejected) is
	// an error — never a silent "no memory", which is how the false "empty"
	// reports started.
	pvcJSON, err := p.peekKubectlGet(ctx, "get", "pvc", pvcName, "-o", "json")
	if err != nil {
		if isKubectlNotFound(err) {
			return "", 0, memoryNotFoundErr{}
		}
		return "", 0, fmt.Errorf("cli: check memory PVC %s: %w", pvcName, err)
	}
	if strings.TrimSpace(pvcJSON) == "" {
		return "", 0, fmt.Errorf("cli: memory PVC %s: the API server returned no PVC", pvcName)
	}

	// Build the peek pod manifest (RO mount on the memory PVC). generateName
	// gives a unique name (a leftover peek pod never collides with a new one).
	// The container is hardened: non-root, read-only rootfs, drop all caps,
	// seccomp (the same as the workspace peek pod). It runs as UID 65532
	// (the coxswain non-root UID the controller uses for the agent/verify/
	// deliver pods — the memory PVC's files are written by P5b's writer Job,
	// which runs as that same UID).
	manifest, merr := memoryPodManifest(p.ns, pvcName, readOnly, command)
	if merr != nil {
		return "", 0, merr
	}

	// Create from stdin (generateName requires create, not apply).
	created, cerr := p.peekKubectlCreate(ctx, manifest, "create", "-f", "-")
	if cerr != nil {
		return "", 0, fmt.Errorf("create memory peek pod: %w", cerr)
	}
	// T-197 AC5: the pod this command created — its name from create's output,
	// the only place it exists before a lookup could answer — is the only pod
	// read or deleted. A label lookup or a label delete could take out another
	// concurrent command's peek pod.
	podName, ok := parseCreatedPodName(created)
	if !ok {
		return "", 0, fmt.Errorf("cli: create memory peek pod: no pod name in the output %q", created)
	}
	// Best-effort cleanup: delete the peek pod when we're done (by name).
	defer func() {
		_ = p.peekKubectlDelete(ctx, "delete", "pod", podName, "--wait=false", "--ignore-not-found")
	}()

	// Wait for the peek pod to reach a terminal phase and read its outcome
	// (the same bounded-poll pattern as the workspace peek pod; the F7 rule:
	// a Failed peek pod is an error, never content).
	outcome, err := p.pollPeekPodOutcome(ctx, podName)
	if err != nil {
		return "", 0, err
	}
	if outcome.error {
		return "", 0, fmt.Errorf("cli: memory %s failed (peek pod %s: phase=%s exit=%s): %s", op, podName, outcome.phase, outcome.exitCode, firstNonEmpty(outcome.terminationMsg, "the pod exited non-zero (the memory PVC is not Bound?)"))
	}
	out, err := p.peekKubectlLogs(ctx, "logs", podName)
	if err != nil {
		return "", 0, fmt.Errorf("read memory peek pod log: %w", err)
	}
	// T-197 AC2: the content is trusted only with the pod's own report. The
	// last line must be "memory-files: <n>"; a log without it (or with a
	// malformed one) is an error, never "empty".
	_, count, ok := parseCountLine(out)
	if !ok {
		return "", 0, fmt.Errorf("cli: memory %s pod %s did not report its file count (the last line must be \"memory-files: <n>\"); the read is not trusted: %q", op, podName, truncateForError(out))
	}
	// runPod returns the raw log; Read splits the report from the content.
	return out, count, nil
}

// createdPodRe matches `kubectl create`'s stdout: "pod/<name> created".
var createdPodRe = regexp.MustCompile(`pod/(\S+) created`)

// parseCreatedPodName extracts the pod's name from `kubectl create`'s output
// (T-197 AC5: the only place the name exists before a lookup could answer).
func parseCreatedPodName(out string) (string, bool) {
	m := createdPodRe.FindStringSubmatch(out)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// isKubectlNotFound reports whether a kubectl error is the API server's
// NotFound (T-197 AC3: only NotFound means "does not exist yet"; every other
// error must surface, never read as absence).
func isKubectlNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "NotFound")
}

// parseCountLine splits the pod's report from its content: the last non-empty
// line must be "memory-files: <n>" (the scripts' final line). ok=false when
// the line is missing or malformed — an unverified log is an error, never
// "empty" (T-197 AC2).
func parseCountLine(out string) (string, int, bool) {
	lines := strings.Split(out, "\n")
	i := len(lines) - 1
	for i >= 0 && strings.TrimSpace(lines[i]) == "" {
		i--
	}
	if i < 0 {
		return "", 0, false
	}
	rest := strings.TrimSpace(lines[i])
	n, ok := strings.CutPrefix(rest, "memory-files: ")
	if !ok {
		return "", 0, false
	}
	count, aerr := strconv.Atoi(n)
	if aerr != nil || count < 0 {
		return "", 0, false
	}
	content := strings.Join(lines[:i], "\n")
	if i > 0 {
		content += "\n"
	}
	return content, count, true
}

// truncateForError caps a log excerpt in an error message.
func truncateForError(s string) string {
	if len(s) > 160 {
		return s[:160] + "..."
	}
	return s
}

// peekKubectlCreate / peekKubectlGet / peekKubectlLogs / peekKubectlDelete are
// the kubectl exec seams (the same as peekWorkspaceReader; nil = the real
// kubectl, built from the CLI's --kubeconfig/--context/--namespace globals).
func (p *peekMemoryReader) peekKubectlCreate(ctx context.Context, stdin string, args ...string) (string, error) {
	if p.kubectlCreate != nil {
		return p.kubectlCreate(ctx, stdin, args...)
	}
	// The command args (create -f -) MUST follow the global flags: the
	// kind run found this call passed only the globals, so kubectl never
	// created the peek pod ("memory peek pod not found").
	full := append(append([]string{}, memoryKubeArgs()...), args...)
	cmd := exec.CommandContext(ctx, "kubectl", full...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return string(out), fmt.Errorf("%s", strings.TrimSpace(string(ee.Stderr)))
		}
		return string(out), err
	}
	return string(out), nil
}

func (p *peekMemoryReader) peekKubectlGet(ctx context.Context, args ...string) (string, error) {
	if p.kubectlGetFn != nil {
		return p.kubectlGetFn(ctx, args...)
	}
	full := append(append([]string{}, memoryKubeArgs()...), args...)
	out, err := exec.CommandContext(ctx, "kubectl", full...).Output()
	// kubectl's error detail (e.g. "Error from server (NotFound): ...");
	// runPod classifies it (T-197 AC3: only NotFound means "no memory yet"),
	// so the stderr must reach the error, not die in the ExitError.
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return string(out), fmt.Errorf("%s", strings.TrimSpace(string(ee.Stderr)))
		}
		return string(out), err
	}
	return string(out), nil
}

func (p *peekMemoryReader) peekKubectlLogs(ctx context.Context, args ...string) (string, error) {
	if p.kubectlLogsFn != nil {
		return p.kubectlLogsFn(ctx, args...)
	}
	full := append(append([]string{}, memoryKubeArgs()...), args...)
	out, err := exec.CommandContext(ctx, "kubectl", full...).Output()
	return string(out), err
}

func (p *peekMemoryReader) peekKubectlDelete(ctx context.Context, args ...string) error {
	if p.kubectlDelete != nil {
		return p.kubectlDelete(ctx, args...)
	}
	full := append(append([]string{}, memoryKubeArgs()...), args...)
	cmd := exec.CommandContext(ctx, "kubectl", full...)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// memoryKubeArgs returns the kubectl args for the CLI's current --kubeconfig /
// --context / --namespace (the same as peekWorkspaceReader's kubeArg; the
// memory peek pod lives in the CLI's namespace).
func memoryKubeArgs() []string {
	var args []string
	if Kubeconfig != "" {
		args = append(args, "--kubeconfig", Kubeconfig)
	}
	if Context != "" {
		args = append(args, "--context", Context)
	}
	if Namespace != "" {
		args = append(args, "--namespace", Namespace)
	}
	return args
}

// pollPeekPodOutcome polls a peek pod's phase/termination (the same outcome
// parsing as peekWorkspaceReader; a Failed pod or a non-zero exit is an
// error, never content — the F7 rule).
func (p *peekMemoryReader) pollPeekPodOutcome(ctx context.Context, podName string) (peekPodOutcome, error) {
	var last peekPodOutcome
	for range 30 {
		last = p.peekPodOutcome(ctx, podName)
		if last.phase == peekPodPhaseSucceeded || last.phase == peekPodPhaseFailed || last.error {
			return last, nil
		}
		time.Sleep(time.Second)
	}
	if last.phase == "" || last.phase == "Pending" {
		return last, fmt.Errorf("cli: memory peek pod did not run (phase=%s)", last.phase)
	}
	return last, nil
}

// peekPodOutcome reads the pod's phase + container termination through the
// reader's get seam (T-197: every read of the pod goes through a stubbable
// seam, so the reader's decisions are unit-testable without a cluster).
func (p *peekMemoryReader) peekPodOutcome(ctx context.Context, podName string) peekPodOutcome {
	out, err := p.peekKubectlGet(ctx, "get", "pod", podName, "-o", "json")
	if err != nil {
		return peekPodOutcome{error: true, terminationMsg: err.Error()}
	}
	return parsePeekPodOutcome(out)
}
