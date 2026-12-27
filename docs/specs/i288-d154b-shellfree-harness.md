# Spec: I288/D154 (b) — exempt a harness attested shell-free (`shell=none`) from D46's `/bin/sh` check (#568)

**Status:** accepted: T-55, #568, `b76e09c`, released in v0.3.10.
Originally proposed (builder, 2026-12-11, for T-55)
**Origin:** R64 I288 (`docs/REVIEW-PHASE1-R64.md:11`) and D154
(`docs/REVIEW-PHASE1-R64.md:45`, owner 11-30, mechanism 12-03), probe PR #563
(`docs/D154-SHELL-FREE-HARNESS.md`, findings re-verified on `main` `6b65dda` by
the architect, 2026-12-11), implementation PR #568 (rebased onto `6b65dda`).

## Problem

D46 requires `/bin/sh` in every agent policy's exec list
(`missingShellInExecList`, `internal/controller/loop_consts.go`): a Loop whose
AgentPolicy fences the shell out is rejected with `ExecListMissingShell` and
held with no sandbox. A harness that runs no shell at all (the standard-agent
adapter after D160: `runCommand` is argv-only, spawned with no shell) can never
pass D46, so its policy can never fence the shell out of the whole sandbox pod.

## Decision (D154 (b), mechanism picked 12-03)

The operator attests per harness that it runs no shell. The attestation is a
new flag element, `--agent-harness <name>=<image>[,shell=none]`; a Loop on an
attested harness is exempted from D46's `/bin/sh` requirement. Everything
else about D46 is unchanged: a harness NOT attested `shell=none` still needs
`/bin/sh` in its exec list, and so does the reference runner.

## Contract

### Attestation syntax and strict parsing

- One new element in the `--agent-harness` value grammar:
  `name=image[,memory=<Q>][,cpu=<Q>][,shell=none]`.
- `shell=` takes exactly one value, `none`. Any other value is a parse error
  (`shell= takes only the value none`), as is a second `shell=` for the same
  name. Parsing is strict: an unknown element or a malformed quantity rejects
  the whole flag (the existing `Set` behavior, unchanged).
- The attestation travels in the flag's own state (`shellFree map[string]bool`)
  and round-trips through `String()`, so a re-`Set` of the flag's own string is
  lossless.

### The exemption is keyed on the attestation, never on the harness name

- The controller consults
  `r.AgentHarnessShellFree[loop.Spec.Agent.Harness]`
  (`internal/controller/loop_controller.go`): the exemption applies iff the
  operator started with `shell=none` for THAT harness name. There is no
  built-in list of shell-free harnesses; a name the operator lists without
  `shell=none` (including `standard-agent`) gets no exemption.
- An empty harness (the reference runner) is never exempt.
- The gate stays D46's own: the exemption only skips the
  `missingShellInExecList` check; every other validity rule (the union of the
  referenced policies, the proxy policy's rules) is unchanged.

### Wiring (pinned by tests, M7b norm)

- `cmd/agent_harness_flag.go`: parse + store + render `shell=none`.
- `cmd/loop_reconciler.go`: `LoopReconcilerOptions.AgentHarnessShellFree`
  (flag → options, `buildLoopReconcilerOptions`) and
  `LoopReconciler.AgentHarnessShellFree` (options → reconciler).
- `internal/controller/loop_controller.go`: the exempted D46 check and the
  `ExecListMissingShell` reason for the non-exempted path.
- Pinning tests (the default-flags test cannot catch a dropped mapping — both
  sides empty):
  - `TestBuildLoopReconcilerOptionsHarnessShellFree`
    (`cmd/loop_reconciler_build_test.go`): a scratch FlagSet with
    `--agent-harness <name>=…,shell=none` maps to
    `opts.AgentHarnessShellFree[<name>]==true`; a harness attested WITHOUT
    `shell=none` does not appear in the map.
  - `TestLoopReconcilerBuildWiresHarnessFlags`
    (`cmd/loop_reconciler_test.go`): the options field reaches the reconciler.
  - The envtest specs in `internal/controller/loop_d154b_shellfree_test.go`:
    shell-attested harness + fenced list → valid and sandbox created;
    same list on a non-attested harness (and on the reference runner) →
    `ExecListMissingShell`, no sandbox; and the same-Loop update spec (an
    attestation change and an exec-list edit re-reconcile into the EXISTING
    KubeArmorPolicy in place, I43 norm).
  - Gate-off mutations (scratch worktree, exact diff + focus command in the PR
    body): the exemption forced off makes the shell-free spec FAIL; the D46
    check removed makes the rejection spec FAIL.

## The sample decision (D160, 12-05)

D160 (the owner's ruling on SA2b's P2-b blocker; recorded as D160, called D156
in the #566 thread before the I277 renumbering consumed D156–D159) makes the
standard-agent harness's `runCommand` argv-only, spawned with no shell — the
harness runs no shell at all. With D160 merged (`a75a269`, #566), the hold on
the sample drop lifts, and this PR lands it:

- `config/samples/policies/agent-standard-agent.yaml` lists **no shell** and
  fences it out of the whole sandbox pod (init containers included — the
  operator's own inits are shell-free too, D154 (a): each execs
  `/usr/local/bin/coxswain-init` once, which the KAP translation adds to every
  non-empty exec list, `internal/policy/effective.go` `InitBinaryPath`).
- The sample's header says it is shell-free **by D160** and names the coupling:
  a Loop on this sample must run with
  `--agent-harness standard-agent=<image>,shell=none`, or D46 rejects the list
  with `ExecListMissingShell`. `docs/OPERATOR.md`'s `--agent-harness` line says
  the same (D160 cited as the basis), and the
  `docs/PLAN-STANDARD-AGENT-RUNTIME.md` bullets record the hold lifting.

## Out of scope

- The mechanism's pod-wide scope is unchanged: the fence is one pod-level
  KubeArmorPolicy (the #563 probe finding, re-verified on `6b65dda`); per-
  container scoping is not this item.
- No API/CRD change: the attestation is an operator flag, by D154.
- The reference runner and unattested harnesses keep the D46 requirement.

## Acceptance (T-55, per the PO's final ACs 2026-12-11)

1. #563 (docs-only) rebased onto `6b65dda` and merged first; #568's base is
   `6b65dda`.
2. This spec doc committed on the branch.
3. The code is on rebased #568 with the wiring pinned by
   `buildLoopReconcilerOptions` + `TestBuildLoopReconcilerOptions…`.
4. The two create specs plus the same-Loop update spec pass.
5. Mutations X (attestation ignored) and Y (D46 check removed) re-run on the
   final head, exact diff + focus command + output in the PR.
6. The kind run (kind-coxswain, KubeArmor enforcing): an attested `shell=none`
   Loop on the fenced sample reaches `Succeeded` with no `/bin/sh` in its exec
   allow list; a disallowed-exec control shows the fence blocks an exec the
   allow list omits while an allowed exec succeeds. A recorded KubeArmor Block
   alert is NOT claimed on this cluster: the agent recorded no alert line even
   with `enableStdOutAlerts`/`logPath: stdout` (see the run evidence
   `23-no-alert-line-finding.txt`) — the behavioral half is proven, the
   recorded-alert half is not, per the I84 norm.
7. The sample drop is re-landed (AC7, hold lifted), the revised sample passes
   a server-side dry-run against the real CRD, and the OPERATOR.md / PLAN
   bullets carry the explicit D160 coupling.
