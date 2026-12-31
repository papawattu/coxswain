package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// peekWorkspaceReader is the real WorkspaceReader: it runs a read-only peek pod
// against the workspace PVC (the same pattern as test/e2e's peek_workspace) to
// read a file out of the workspace. The runner image is used because it runs
// as the same UID as the sandbox (the repo is written by a different UID, and
// git refuses to operate on a repo it doesn't own).
// peekWorkspaceReader reads files from a Loop's workspace by running a command
// in a read-only "peek" pod (a cat command) on the workspace PVC. The kubectl
// exec functions are injectable fields (defaulting to the real kubectl) so the
// outcome parsing is testable without a cluster (F7: a failed cat must be an
// error, never content).
type peekWorkspaceReader struct {
	ns          string
	runnerImage string
	Loops       LoopClient

	// kubectlCreate / kubectlGet / kubectlLogs / kubectlDelete are the kubectl
	// exec seams (the test fakes return canned output). They default to the
	// real kubectl when nil. kubectlCreate returns the create stdout (the pod's
	// real name — T-197 AC6: the only name that exists before a lookup could
	// answer).
	kubectlCreate func(ctx context.Context, stdin string, args ...string) (string, error)
	kubectlGetFn  func(ctx context.Context, args ...string) (string, error)
	kubectlLogsFn func(ctx context.Context, args ...string) (string, error)
	kubectlDelete func(ctx context.Context, args ...string) error
}

// peekPodResources is the resources of the pods the CLI creates (plan peek and
// memory), as YAML: one cat or a small copy. Without them a ResourceQuota on
// CPU or memory rejects the pod (T-129).
const peekPodResources = "{requests: {cpu: 10m, memory: 32Mi}, limits: {cpu: 500m, memory: 128Mi}}"

// Read runs `cat <path>` in a read-only peek pod mounted on the
// <loop>-workspace PVC and returns the file contents.
func (p *peekWorkspaceReader) Read(ctx context.Context, loop, path string) (string, error) {
	// The image is the Loop's sandbox agent image (spec.agent.image, or the
	// operator-injected default the sandbox actually runs): it is present on the
	// cluster (the sandbox uses it), so the peek pod schedules without a pull,
	// and it exists for a released install (A5) without baking a dev tag in.
	// The Loop's spec.agent.image is authoritative when set; otherwise the
	// operator injects its --runner-image default, which we read from the
	// sandbox pod. Fall back to a small pinned busybox if neither is found.
	image := p.runnerImage
	if image == "" {
		image = p.sandboxAgentImage(ctx, loop)
	}
	if image == "" {
		image = "busybox"
	}

	// T-108: the peek pod goes where the Loop's own pods go. With no placement
	// the scheduler may pick a node that can't attach the workspace volume (one
	// without its CSI driver), and the pod stays Pending.
	placement := placementYAML(p.loopPlacement(ctx, loop))

	// Build the peek pod manifest (RO mount on the workspace PVC). generateName
	// gives a unique name (kubectl appends a random suffix), so a leftover peek
	// pod never collides with a new one. The container is hardened: non-root,
	// read-only rootfs, drop all caps, seccomp (runs in restricted namespaces).
	// It runs as UID 65532 (the coxswain non-root UID the controller uses for
	// the agent/verify/deliver pods — internal/controller/loop_agent_pod.go
	// nonRootUID, loop_deliver_job.go deliverNonRootUID) so it can read the
	// workspace files, which are written by that same UID.
	manifest := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  generateName: cox-plan-peek-%s-
  namespace: %s
  labels:
    coxswain.io/plan-peek: "%s"
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
%s  securityContext:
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
    command: ['/bin/sh', '-c', 'cat %s 2>&1 || { echo plan-read-failed-cat-exit-$? >&2; exit 1; }']
    volumeMounts:
    - name: ws
      mountPath: /workspace
      readOnly: true
  volumes:
  - name: ws
    persistentVolumeClaim:
      claimName: %s-workspace
      readOnly: true
`, loop, p.ns, loop, placement, image, peekPodResources, path, loop)

	// Create from stdin (generateName requires create, not apply). The pod is
	// created fresh with a unique name each time.
	created, err := p.peekKubectlCreate(ctx, manifest, "create", "-f", "-")
	if err != nil {
		return "", fmt.Errorf("create peek pod: %w", err)
	}
	// T-197 AC6: the pod this command created — its name from create's output —
	// is the only pod read or deleted. A label lookup or a label delete could
	// take out another concurrent command's peek pod.
	podName, ok := parseCreatedPodName(created)
	if !ok {
		return "", fmt.Errorf("cli: create peek pod: no pod name in the output %q", created)
	}
	// Best-effort cleanup: delete the peek pod when we're done (ignore the
	// error — the pod is short-lived).
	defer func() {
		_ = p.peekKubectlDelete(ctx, "delete", "pod", podName, "--wait=false", "--ignore-not-found")
	}()

	// Wait for the peek pod to reach a terminal phase and read its outcome. The
	// `cat` command exits immediately, so the pod goes Succeeded once the file
	// is read (or Failed if the file is missing or unreadable). Poll with a
	// delay up to a deadline (no back-to-back busy loop): a few 1s checks cover
	// the cat completing in ~2s, and a truly-stuck pod (scheduling/pull) is
	// caught by the deadline. A still-Pending pod after the deadline is an
	// error.
	// The B6 run 5/6 found the peek pod takes ~15s to start and fail (image
	// pull + PVC mount + container start); 8s is too short. 30s covers the
	// worst case on a slow node.
	outcome, err := p.pollPeekPodOutcome(ctx, podName)
	if err != nil {
		return "", err
	}
	if outcome.error {
		// F7 (dogfood 2 finding): a peek pod that ends Failed (or whose
		// container exited non-zero) is an ERROR, never content. Returning the
		// container log of a failed cat as the "file content" made cox approve
		// hash the cat ERROR STRING ("cat: can't open ...") instead of the plan
		// — three different plans with one approved hash. The exit code is
		// authoritative: the `cat` wrapper above exits non-zero when the file
		// is missing or unreadable (or "" when the shell is absent), and 0 only
		// when the file was read. The termination message (truncated to 4096
		// bytes by the runtime) carries the shell's stderr for the error text.
		return "", fmt.Errorf("cli: plan read failed (peek pod %s: phase=%s exit=%s): %s", podName, outcome.phase, outcome.exitCode, firstNonEmpty(outcome.terminationMsg, "the peek pod exited non-zero (file missing or unreadable)"))
	}
	// The cat output is the container's stdout, recorded in the pod's log. The
	// SUCCEEDED bytes are returned UNCHANGED: the approval contract hashes the
	// exact file bytes (the runner's plan-change check hashes the PLAN.md bytes
	// it wrote, runner/phase.go planChanged), so no trim — a trailing newline
	// is part of the hash.
	out, err := p.peekKubectlLogs(ctx, "logs", podName)
	if err != nil {
		return "", fmt.Errorf("read peek pod log: %w", err)
	}
	return out, nil
}

// peekPodOutcome is the outcome of a single read of the peek pod's status.
// It separates the pod-state parsing (testable without a cluster) from the
// polling loop (which sleeps). error is true when the pod ended in a state
// that is NOT a successful cat (phase Failed, or a container that terminated
// non-zero) — the F7 condition that must never be returned as content.
type peekPodOutcome struct {
	phase          string
	exitCode       string
	terminationMsg string
	error          bool
}

// peekPodPhaseSucceeded / peekPodPhaseFailed are the peek pod's terminal
// phases (the goconst "Succeeded"/"Failed" — the outcome parsing compares
// them; a named constant keeps the literal from recurring in three places).
const (
	peekPodPhaseSucceeded = "Succeeded"
	peekPodPhaseFailed    = "Failed"
)

// peekPodOutcome reads the peek pod once and returns its outcome. It does not
// poll or sleep (the caller does that): one Get, one parse. A pod that has not
// reached a terminal phase yet (phase "" or Pending, or a not-yet-terminated
// container) returns error=false with the phase recorded (the caller keeps
// polling). A pod that ended Failed, or a container that terminated non-zero,
// returns error=true (the F7 condition).
func (p *peekWorkspaceReader) peekPodOutcome(ctx context.Context, podName string) peekPodOutcome {
	podJSON, _ := p.peekKubectlGet(ctx, "get", "pod", podName, "-o", "json")
	return parsePeekPodOutcome(podJSON)
}

// parsePeekPodOutcome parses a peek pod's JSON status into its outcome (the
// shared outcome parsing: a Failed pod or a non-zero exit is an error, never
// content — the F7 rule). Exposed for the memory peek reader (the same
// pattern).
func parsePeekPodOutcome(podJSON string) peekPodOutcome {
	var pod struct {
		Status struct {
			Phase             string `json:"phase"`
			ContainerStatuses []struct {
				State struct {
					Terminated *struct {
						ExitCode int64  `json:"exitCode"`
						Message  string `json:"message"`
					} `json:"terminated"`
				} `json:"state"`
			} `json:"containerStatuses"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(podJSON), &pod); err != nil {
		// A parse failure is NOT an error outcome: the pod exists (the Get
		// succeeded), its status is just not readable this tick. The caller
		// keeps polling (phase "" is not terminal).
		return peekPodOutcome{phase: ""}
	}
	out := peekPodOutcome{phase: pod.Status.Phase}
	if len(pod.Status.ContainerStatuses) > 0 {
		if t := pod.Status.ContainerStatuses[0].State.Terminated; t != nil {
			out.exitCode = fmt.Sprint(t.ExitCode)
			out.terminationMsg = t.Message
			if t.ExitCode != 0 {
				out.error = true
			}
		}
	}
	if pod.Status.Phase == peekPodPhaseFailed {
		out.error = true
	}
	return out
}

// pollPeekPodOutcome polls peekPodOutcome up to 30 times (1s apart) until the
// peek pod reaches a terminal phase (Succeeded or Failed) or its container
// terminates (an error outcome), then returns the outcome. A still-Pending pod
// after the deadline is an error.
func (p *peekWorkspaceReader) pollPeekPodOutcome(ctx context.Context, podName string) (peekPodOutcome, error) {
	var last peekPodOutcome
	for range 30 {
		last = p.peekPodOutcome(ctx, podName)
		// Stop when the pod is terminal (Succeeded/Failed) or the container has
		// terminated (an error outcome, e.g. a non-zero exit while the phase is
		// still settling). A non-terminated, non-terminal pod keeps polling.
		if last.phase == peekPodPhaseSucceeded || last.phase == peekPodPhaseFailed || last.error {
			return last, nil
		}
		time.Sleep(time.Second)
	}
	if last.phase == "" || last.phase == "Pending" {
		// T-108: say why it didn't run (a volume that can't attach, no node
		// that fits) rather than only the phase.
		if why := p.pendingReason(ctx, podName); why != "" {
			return last, fmt.Errorf("cli: plan peek pod did not run (phase=%s): %s", last.phase, why)
		}
		return last, fmt.Errorf("cli: plan peek pod did not run (phase=%s)", last.phase)
	}
	return last, nil
}

// pendingReason is the last Warning event in kubectl's list order (not
// necessarily the newest: event names carry a hash, so the list is not
// chronological) of a pod that never ran, such as
// "AttachVolume.Attach failed ... does not contain driver rbd.csi.ceph.com" or
// a FailedScheduling message (T-108); "" when there is none or it can't be read.
func (p *peekWorkspaceReader) pendingReason(ctx context.Context, podName string) string {
	out, err := p.peekKubectlGet(ctx, "get", "events", "--field-selector", "involvedObject.name="+podName+",type=Warning", "-o", "json")
	if err != nil {
		return ""
	}
	var evs struct {
		Items []struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"items"`
	}
	if json.Unmarshal([]byte(out), &evs) != nil || len(evs.Items) == 0 {
		return ""
	}
	last := evs.Items[len(evs.Items)-1]
	return strings.TrimSpace(strings.TrimSpace(last.Reason + ": " + strings.Join(strings.Fields(last.Message), " ")))
}

// loopPlacement is the node placement of the Loop's own pods (T-108): the
// nodeSelector and the tolerations of a pod the controller made for the Loop,
// its model proxy (which lives as long as the Loop) or else its sandbox. The
// not-ready/unreachable tolerations the API server adds to every pod are left
// out. Both are empty when no such pod is found: the peek pod is then placed as
// before.
func (p *peekWorkspaceReader) loopPlacement(ctx context.Context, loop string) (map[string]string, []map[string]any) {
	for _, args := range [][]string{
		{"get", "pod", "-l", "coxswain.io/proxy-for=" + loop, "-o", "json"},
		{"get", "pod", loop + "-sandbox", "-o", "json"},
	} {
		out, err := p.peekKubectlGet(ctx, args...)
		if err != nil {
			continue
		}
		if sel, tol, ok := parsePlacement(out); ok {
			return sel, tol
		}
	}
	return nil, nil
}

// parsePlacement reads the nodeSelector and tolerations from a pod, or the
// first pod of a list; ok is false when there is no pod in it.
func parsePlacement(podJSON string) (map[string]string, []map[string]any, bool) {
	type podSpec struct {
		NodeSelector map[string]string `json:"nodeSelector"`
		Tolerations  []map[string]any  `json:"tolerations"`
	}
	var doc struct {
		Kind  string  `json:"kind"`
		Spec  podSpec `json:"spec"`
		Items []struct {
			Spec podSpec `json:"spec"`
		} `json:"items"`
	}
	if json.Unmarshal([]byte(podJSON), &doc) != nil {
		return nil, nil, false
	}
	var s podSpec
	switch {
	case doc.Kind == "Pod":
		s = doc.Spec
	case len(doc.Items) > 0:
		s = doc.Items[0].Spec
	default:
		return nil, nil, false
	}
	var tol []map[string]any
	for _, t := range s.Tolerations {
		if k, _ := t["key"].(string); strings.HasPrefix(k, "node.kubernetes.io/") {
			continue
		}
		tol = append(tol, t)
	}
	return s.NodeSelector, tol, true
}

// placementYAML renders a placement as pod spec lines for the peek manifest
// (JSON is YAML, so keys and values are always quoted); "" when it's empty.
func placementYAML(sel map[string]string, tol []map[string]any) string {
	var b strings.Builder
	if len(sel) > 0 {
		j, _ := json.Marshal(sel)
		fmt.Fprintf(&b, "  nodeSelector: %s\n", j)
	}
	if len(tol) > 0 {
		j, _ := json.Marshal(tol)
		fmt.Fprintf(&b, "  tolerations: %s\n", j)
	}
	return b.String()
}

// firstNonEmpty returns the first non-empty string (error detail fallbacks).
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// sandboxAgentImage resolves the Loop's sandbox agent image: first the Loop's
// spec.agent.image (authoritative when set), then the sandbox pod's agent
// container image (the operator-injected --runner-image default when the Loop
// does not set one). Returns "" if neither is found.
func (p *peekWorkspaceReader) sandboxAgentImage(ctx context.Context, loop string) string {
	if p.Loops != nil {
		if obj, err := p.Loops.Get(ctx, loop); err == nil {
			if u, ok := obj.(*unstructured.Unstructured); ok {
				if ai, ok := getNestedString(u, "spec", "agent", "image"); ok && ai != "" {
					return ai
				}
			}
		}
	}
	// The operator injects the --runner-image default into the sandbox pod;
	// read the agent container's image from the sandbox pod.
	out, err := p.kubectlGet(ctx, "get", "pod", loop+"-sandbox",
		"-o", "jsonpath={.spec.containers[?(@.name=='agent')].image}")
	if err != nil || out == "" {
		return ""
	}
	return strings.TrimSpace(out)
}

// kubectl runs a kubectl subcommand, reading stdin when -f - is used.
// peekKubectlCreate / peekKubectlGet / peekKubectlLogs / peekKubectlDelete are
// the kubectl exec seams for the peek reader. They default to the real kubectl
// (the p.kubectl* methods) when the injectable field is nil (production); a
// test sets the field to return canned output (F7: the outcome parsing must be
// testable without a cluster).
func (p *peekWorkspaceReader) peekKubectlCreate(ctx context.Context, stdin string, args ...string) (string, error) {
	if p.kubectlCreate != nil {
		return p.kubectlCreate(ctx, stdin, args...)
	}
	full := append(append([]string{}, p.kubeArg()...), args...)
	cmd := exec.CommandContext(ctx, "kubectl", full...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	// The create stdout ("pod/<name> created") is the pod's real name
	// (T-197 AC6); errors keep kubectl's stderr detail.
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return string(out), fmt.Errorf("%s", strings.TrimSpace(string(ee.Stderr)))
		}
		return string(out), err
	}
	return string(out), nil
}

func (p *peekWorkspaceReader) peekKubectlGet(ctx context.Context, args ...string) (string, error) {
	if p.kubectlGetFn != nil {
		return p.kubectlGetFn(ctx, args...)
	}
	return p.kubectlGet(ctx, args...)
}

func (p *peekWorkspaceReader) peekKubectlLogs(ctx context.Context, args ...string) (string, error) {
	if p.kubectlLogsFn != nil {
		return p.kubectlLogsFn(ctx, args...)
	}
	return p.kubectlOut(ctx, args...)
}

func (p *peekWorkspaceReader) peekKubectlDelete(ctx context.Context, args ...string) error {
	if p.kubectlDelete != nil {
		return p.kubectlDelete(ctx, args...)
	}
	return p.kubectl(ctx, "", args...)
}

func (p *peekWorkspaceReader) kubectl(ctx context.Context, stdin string, args ...string) error {
	full := append(append([]string{}, p.kubeArg()...), args...)
	cmd := exec.CommandContext(ctx, "kubectl", full...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	// The create/delete of the peek pod is housekeeping; keep the user's stdout
	// clean (only the plan itself, read via kubectl logs/exec, reaches it). Errors
	// still go to stderr.
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}
	defer func() { _ = devNull.Close() }()
	cmd.Stdout = devNull
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// kubectlGet runs a kubectl subcommand and returns its stdout.
func (p *peekWorkspaceReader) kubectlGet(ctx context.Context, args ...string) (string, error) {
	full := append(append([]string{}, p.kubeArg()...), args...)
	var buf []byte
	cmd := exec.CommandContext(ctx, "kubectl", full...)
	out, err := cmd.Output()
	buf = out
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return string(buf), fmt.Errorf("%s", strings.TrimSpace(string(ee.Stderr)))
		}
		return string(buf), err
	}
	return strings.TrimSpace(string(buf)), nil
}

// kubectlOut runs a kubectl subcommand and returns its stdout (for `logs`).
func (p *peekWorkspaceReader) kubectlOut(ctx context.Context, args ...string) (string, error) {
	full := append(append([]string{}, p.kubeArg()...), args...)
	cmd := exec.CommandContext(ctx, "kubectl", full...)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return string(out), fmt.Errorf("%s: %s", strings.TrimSpace(string(ee.Stderr)), strings.TrimSpace(string(out)))
		}
		return string(out), err
	}
	return string(out), nil
}

// kubeArg returns the kubectl global flag args for this reader's namespace
// (--context/--namespace/--kubeconfig; each omitted when empty).
func (p *peekWorkspaceReader) kubeArg() []string {
	return kubeFlagArgs(p.ns)
}
