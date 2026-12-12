# D154(b): the shell-free harness exemption — kind probe finding + design

**Status:** finding reported per the brief's order ("report that finding on a draft PR
before writing the exemption"). The decided part (the flag + the exemption) is specified
below and implemented on this branch after the owner picks the init-container mechanism
(section 4). KIND acceptance is blocked on the owner's call about the lab's KubeArmor
state (section 2.2).

**Origin:** D46 owner decision 11-30 (R63 item D146's sibling stream, recorded in the
review queue): "the standard-agent harness is shell-free (the runtime is `node`, the CLI
engine #529 runs it). D46's /bin/sh-in-exec-list check **exempts harnesses the operator
declares shell-free**." The mechanism the owner proposed:
`--agent-harness name=image,shell=none`.

## 1. The question the brief asked

> Show on kind whether a shell-free AgentPolicy still lets those init containers run. Is
> the exec fence agent-container-only, or the whole pod? If the init containers need a
> shell under the fence, the exemption must not break them.

The answer, from the kind probe + the code + the documented policy model:

1. **The exec fence is the WHOLE pod, init containers included.** The operator emits ONE
   pod-level KubeArmorPolicy per Loop (selector = the sandbox pod's labels;
   `internal/engine/kubearmor.go:84`: "the selector is pod-level, so this emits ONE
   pod-level policy"; `spec.selector.matchLabels` at :164). KubeArmor applies a
   pod-selected policy's process rule to every container in the matched pod — the
   v1.7.5 policy schema has no per-container scoping for process rules.
2. **The sandbox's init containers are shell-based** (operator-authored scripts, not
   harness code):
   - `phase-init`: `Command: ["sh","-c", phaseInitScript(…)]`
     (`internal/controller/loop_controller.go:2478-2481`, `verifySh = "/bin/sh"`);
   - `memory-copy-in`: `Command: ["sh","-c", memoryCopyInScript(…)]`
     (`internal/controller/loop_p5a_memory.go:334`; the script needs `mkdir -p`, `cp -a`).
   - (the fence-wait is already shell-free: `/usr/local/bin/python3 -c` on the pinned
     python image, `internal/cni/fence_wait.go:70-73`; after I284 part 1 (#560) the
     workspace-clone init is in the clone Job, not the sandbox pod.)
3. **Consequence: the exemption cannot be a pure check skip.** Under real Block
   enforcement, a shell-free policy (no `/bin/sh` in the exec list) blocks the inits'
   `/bin/sh` execs → the sandbox never reaches Ready. The sample policy's header already
   states the model the policy was built against (`config/samples/policies/agent-
   standard-agent.yaml:5-6`): "With a non-empty exec list the Loop's KubeArmorPolicy is
   an allowlist under Block for the WHOLE sandbox pod, init containers included, so the
   list holds … the init containers' tools (cat, cp, mkdir, base64, rm) … and the shell"
   — with the shell "listed [only] because the controller rejects an agent exec list
   without /bin/sh (D46, ExecListMissingShell)".

So the owner's D46 decision (exempt the declared shell-free harness) is implemented by
the flag + the check change (section 4), **paired with making the sandbox init containers
shell-free** — otherwise declaring the standard-agent harness shell-free would wedge every
standard-agent sandbox under real enforcement. Section 3 lists the mechanism options; the
probe could not settle them because of the lab state below.

## 2. The kind probe (2026-12-01, kind-ref)

### 2.1 What ran

Two probe namespaces (`d154-shfree`, `d154-allowsh`), each a pod with:

- an `init-sh` init container: the workspace image `docker.io/alpine/git:v2.54.0`,
  `command: ["/bin/sh","-c","printf ..."]` — the real `/bin/sh -c` shape the sandbox
  inits use;
- an agent container: the pinned `docker.io/library/python:3.13-alpine` probe image
  (the fence-wait image), running `python3 -c ...` (shell-free).

plus a pod-level KubeArmorPolicy mirroring the operator's emitter shape
(`selector.matchLabels`, `action: Block`, `process.action: Allow`, `process.matchPaths`):

- `d154-shfree`: exec allows WITHOUT `/bin/sh` (only the python3 paths) — the shell-free
  shape;
- `d154-allowsh`: the same + `/bin/sh` + `/bin/busybox` — the positive control.

Both pods reached `1/1 Running` with the init `Completed`, exit 0 — the shell-free SHAPE
coexists with the pod-level Block policy (it schedules, pulls, inits and stays up).
The manifests and the evidence are under `.samples/d154-probe-20261201/` (this repo,
uncommitted) and on the lab at `/home/jamie/projects/coxswain/.samples/d154-probe-20261201/`.

### 2.2 Finding: the lab's KubeArmor Block enforcement has regressed (owner call needed)

> **Superseded (2026-12-12, T-63):** the "no longer enforce" state below is the
> pre-12-03 picture. After the owner-approved 12-03 agent restart, Block
> enforcement on kind-ref is **active** again (defaultFilePosture: block armed at
> agent start); the 12-03/12-04 "disallowed execs pass" reports are policy-coverage
> semantics (unmatched pods are not armed), not an enforcement failure, and the
> 12-02 #563 root cause remains unknown. See `docs/ADR0007-KIND-OPS.md`.

The probe could not show a live Block/Allow contrast, because the running KubeArmor
agents no longer enforce:

- **Three disallowed execs passed while Block should have fired** (the probe's `/bin/sh`
  init in `d154-shfree`; the init and the regular-container `/bin/busybox id` control in
  the recreated namespaces after visibility was restored): all `Completed`, exit 0;
  `grep -c Blocked` over the saved agent daemon logs for the probe pods: 0
  (`evidence-*.txt` in the evidence dir).
- **This contradicts the same agents at 21:34 (11-30)**, where a real Process Block fired
  (builder 1's run, `.samples/kindref-d142/ka-blocked.txt`), and the 11-29 learn runs
  where KubeArmor recorded exec alerts.
- **Root-caused as far as possible without a restart:** `KubeArmorConfig`
  (`kubearmorconfig-default`) had been edited to `defaultVisibility: none` (generation 3)
  — no alerts anywhere. Patching `defaultVisibility` back to `process,file,network`
  (the canonical `make kind-up` posture, ADR-0007 F1) took effect LIVE within seconds
  (every namespace re-reconciled `visibility configured {File:true Process:true
  Network:true …}` at 00:01:20) and alerts resumed immediately (real file-open alerts in
  `samples`), but the execs of containers started while visibility was off are not
  retroactively armed, and the FRESH pods' disallowed execs still passed with 0 Blocked.
  The ADR-0007 F1 pattern (an edited config / the gen-3 history) is the consistent
  explanation; confirming it needs an agent restart.
- **Lab state restored after the probe:** `defaultVisibility` back to `none`, probe
  namespaces/KAPs/pods deleted, 0 KubeArmorPolicies, the operator deployment unchanged
  (`local/coxswain/main:i286-43237f3`).

**Owner call needed** (ADR-0007 F2: an agent stop/restart can wedge the node's BPF
subsystem on this kernel; recovery may be a host reboot): approve a supervised KubeArmor
agent restart on kind-ref (restore canonical posture + restart the agents + re-probe),
or accept the PARTIAL probe verdict for D154(b) (shape proven; enforcement half
unproven on this lab until the regression is resolved).

### 2.3 Secondary observation

KubeArmor's container attribution on kind is noisy: raw log lines attributed kind-node
host scripts (`/kind/bin/mount-product-files.sh`) and `/dev/tty` opens to the probe
containers. The relay's consumer filters by pod label + containerID, so this noise is
expected to be filtered there (the same stream the I285 work probes) — noted, no action.

## 3. Mechanism options for the shell-free inits (owner pick)

The exemption (section 4) only holds if the pod's init containers don't exec a shell
when the harness is declared shell-free. The options:

- **(a) Shell-free inits via operator-image binaries — RECOMMENDED.**
  New small operator-controlled binaries built into the operator image (the established
  pattern: `coxswain-memory-write`, `coxswain-judge`, `coxswain-subvert-scan` —
  `Dockerfile:25-29,44-47`), e.g. one `coxswain-init` binary with `phase-init` and
  `memory-copy-in` subcommands. Each init container then runs ONE exec of that binary;
  the mkdir/write/copy happens in Go, no shell, no busybox applets. Consequence for the
  exec list: the KAP's pod-wide list must include the binary's path for the inits to run
  — the operator adds it as an operator-owned entry in the KAP translation (documented in
  the ADR; the agent gains no general shell — only the exact init binary). The
  standard-agent sample's init-applet entries (cat, cp, mkdir, base64, rm) are then no
  longer exec'd and drop from the sample.
- **(b) Keep the shell for the inits (the policy keeps `/bin/sh`).** Rejected: the
  process rule is pod-wide, so the agent could exec the shell too — the D44 security
  property the plan wants ("the fence is the only exec allowlist for the agent") is
  defeated, and so is D154(b) itself.
- **(c) Per-container fencing (agent-only process rule).** Not supported: KubeArmor
  v1.7.5 policies select PODS (`spec.selector`), and a policy's process rule cannot be
  scoped to one container of the pod.

Option (a) is the only one that keeps both properties: the agent's fence stays a true
exec allowlist (the harness's binaries + the fence-wait's python3 + the init binary), and
the inits stay operator-controlled trusted code.

## 4. The decided mechanism (flag + exemption)

Implemented on this branch once the owner confirms section 3 (option (a) assumed):

1. **Flag** (`cmd/agent_harness_flag.go`):
   `--agent-harness name=image[,memory=Q][,cpu=Q][,shell=none]`. `shell=none` is the only
   accepted `shell=` value (anything else is a startup error); a duplicate `shell=` is an
   error. New `shellFree map[string]bool` alongside `images`/`limits`; `String()`
   round-trips it.
2. **Controller** (`internal/controller/loop_controller.go`):
   `AgentHarnessShellFree map[string]bool` on the reconciler (next to
   `AgentHarnesses`/`AgentHarnessLimits`, :556-566); `cmd/main.go:537` passes it.
   `validateAgentPolicies` (the D46 site, :7589-7592): when the Loop's
   `spec.agent.harness` is declared shell-free, the `missingShellInExecList(unionExec)`
   rejection is skipped (the check is over the referenced policies' exec lists; the
   exemption is keyed on the Loop's harness, which the operator attested shell-free).
   The rejection message is unchanged for undeclared harnesses.
3. **Specs** (the brief's list):
   - a declared shell-free harness whose referenced exec list has no `/bin/sh` is VALID;
   - an undeclared harness (no `shell=none`) with no `/bin/sh` still fails with
     `ExecListMissingShell` (existing D46 specs keep covering this);
   - a gate mutation for each: ignoring the shell-free declaration (always enforce
     `missingShellInExecList`) must fail the new valid spec; the existing D46 mutation
     (remove the check) must fail the invalid spec.
4. **Sample** (`config/samples/policies/agent-standard-agent.yaml`): drop the shell
   entries (`/bin/sh`, `/usr/bin/sh`, `/usr/bin/dash`) ONLY because the standard-agent
   harness is declared `shell=none` (the operator args that ship the sample must carry
   the declaration), and update the header comment's D46 paragraph; then
   `kubectl apply --dry-run=server` against a cluster with the current CRD (R49
   I226(e)).
5. **Docs**: `docs/PLAN-STANDARD-AGENT-RUNTIME.md:36,94,205` (Q12, the SA2 finding) and
   `docs/OPERATOR.md` (the flag line), then grep the old wording across `internal/` and
   `docs/` (R39 D88).
6. **Kind acceptance (kind-ref):** a standard-agent Loop under the shell-free policy
   (no `/bin/sh`) reaches Succeeded — the sandbox inits complete shell-free, the agent
   works — with KubeArmor events showing the allowed execs and a disallowed-exec
   positive control Blocked. **Blocked by section 2.2** (the enforcement regression).
