package controller

import "slices"

// Shared production string constants (goconst): values that repeat across the
// controller builders (agent / verify / deliver / egress-proxy / checkpoint)
// and would otherwise trip goconst's min-occurrences threshold. Kept out of
// the individual files so the constant is defined once.
const (
	// partOfCoxswain is the common "app.kubernetes.io/part-of" / managed-by
	// label value.
	partOfCoxswain = "coxswain"

	// managedByLabel is the "app.kubernetes.io/managed-by" label key.
	managedByLabel = "app.kubernetes.io/managed-by"

	// labelAppName is the "app.kubernetes.io/name" label key (the per-Loop
	// component pods: egress proxy, tool proxy, DNS forwarder).
	labelAppName = "app.kubernetes.io/name"

	// serviceClusterIPNone is the ClusterIP the apiserver assigns to a
	// headless Service. The per-Loop Service builders (egress proxy, DNS
	// forwarder) reset Spec.ClusterIP="" only on the create path — when the
	// object is new or headless — and leave the assigned IP alone on updates
	// (the D33 no-op-reconcile pattern).
	serviceClusterIPNone = "None"

	// loopLabelKey is the "coxswain.wattu.com/loop" label key (the per-Loop
	// scope label the checkpoint, proxy, and sandbox builders share).
	loopLabelKey = "coxswain.wattu.com/loop"

	// workspaceCredsMount is the read-only mount path for the Git credential
	// secret (username/password items) the workspace-init and verify builders
	// reference in their credential-helper scripts.
	workspaceCredsMount = "/workspace-creds"

	// gitBasicAuthEnv (T-83) hands the Basic-auth header built in $AUTH to
	// every later git call in the script through git's GIT_CONFIG_* env, not
	// a '-c http.extraHeader=...' flag: a -c flag is on the process argv,
	// which /proc/<pid>/cmdline and KubeArmor record (T-82 found the deliver
	// Job's token in the operator audit log). Used by the workspace-init
	// fetch and both deliver git containers, whose container env carries no
	// GIT_CONFIG_* of its own; the verify clone-base, whose env already holds
	// safe.directory at index 0, appends at index 1 (cloneCredScript).
	gitBasicAuthEnv = `export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=http.extraHeader GIT_CONFIG_VALUE_0="Authorization: Basic $AUTH"`

	// deliverAuthVol / deliverAuthPath / deliverCurlConfig (T-83): the push
	// container's curl calls read the provider API header from a 0600 curl
	// config file (-K) on a memory-backed emptyDir mounted in the push
	// container only, never from a -H argument on argv.
	deliverAuthVol    = "deliver-auth"
	deliverAuthPath   = "/run/loop-auth"
	deliverCurlConfig = deliverAuthPath + "/curl.conf"

	// githubHost is the GitHub delivery host (the deliver provider + the
	// egress-proxy SNI allowlist + api.github.com all key off it).
	githubHost = "github.com"

	// runnerShellPath is the ABSOLUTE path of the runner's shell: the runner
	// executes every tool call via exec.Command("sh", "-c", …) (runner/runner.go)
	// and the PATH in the sandbox image resolves "sh" to /bin/sh (the verify
	// scripts use #!/bin/sh; verifySh in loop_verify_job.go). D46 gate input.
	runnerShellPath = "/bin/sh"

	// runnerShellBase is the shell's binary name (for messages: "via sh -c").
	runnerShellBase = "sh"
)

// missingShellInExecList (D46) reports whether a NON-EMPTY union of referenced
// AgentPolicy exec lists omits the runner's shell (runnerShellPath). An empty
// list is a clean pass: with no exec allows the KubeArmor policy carries no
// process rule, so exec is unrestricted (the default-deny minimum the demo
// runs). A list that exists but cannot run the runner's tool calls wedges the
// Loop under an enforcing Block policy, so it is the rejection case.
func missingShellInExecList(exec []string) bool {
	if len(exec) == 0 {
		return false
	}
	return !slices.Contains(exec, runnerShellPath)
}
