# Phase 1 review, round 64: D154 and D155 recorded

**Scope:** a decision record. It sets down the owner's answers D154 (11-30, with its mechanism picked 12-03) and D155 (11-30), and the two items they create. Main is at `a1506c4` (#559). This round does not review the merges since R63's `76b5d4d`; a later round does.

## Closed

- **I287** is ticked in R63 (`7da24d8`), by #559 (`a1506c4`).

## P2

- [x] **I288: a harness that runs no shell must still list `/bin/sh` (D46), so its policy cannot fence the shell out** (b76e09c)

  **Where:** `internal/controller/loop_consts.go:51` (`missingShellInExecList`), the check at `internal/controller/loop_controller.go:7589` (`ExecListMissingShell`), the flag at `cmd/main.go:247` (`--agent-harness`); the init containers `phase-init` (`loop_controller.go:2482`, `sh -c`) and `memory-copy-in` (`internal/controller/loop_p5a_memory.go:282`); `config/samples/policies/agent-standard-agent.yaml`.

  **Problem:**
  - The standard-agent harness runs no shell: `docs/PLAN-STANDARD-AGENT-RUNTIME.md:205` says KubeArmor recorded no `sh` exec in learn mode. D46 still rejects any agent exec list without `/bin/sh`, so the sample lists it.
  - #563's probe (`docs/D154-SHELL-FREE-HARNESS.md` on `slice/d154-shell-free-harness`, §1 and §3) found that the exec fence is the whole pod: `internal/engine/kubearmor.go:84` emits one pod-level policy. The two init containers run `sh -c`. So skipping the check alone would block the inits under real enforcement, and the sandbox would never be Ready.

  **Fix:** per D154 below.
  - Make the two init containers shell-free with operator-image binaries (mechanism (a)).
  - Then exempt a harness declared `--agent-harness name=image,shell=none` from D46, as #563 §4 specifies.

  **Acceptance:**
  - A spec: a declared `shell=none` harness with no `/bin/sh` is valid; an undeclared harness with no `/bin/sh` still fails with `ExecListMissingShell`. Each spec FAILs when its gate is disabled.
  - The init binaries have execution tests.
  - The standard-agent sample drops `/bin/sh` and passes `kubectl apply --dry-run=server`.
  - One kind-ref Loop of the standard-agent harness runs under its enforced shell-free policy:
    - the inits complete;
    - an `sh` exec in the sandbox is shown Blocked (a positive control);
    - KubeArmor shows no denied exec the Loop needed.
  - This needs kind-ref's Block enforcement working again (§2.2 of #563's note), so it waits on the agent restart the owner approved on 12-03.

- [x] **I289: no Standard Agent package can do a coding task, so a standard-agent Loop cannot succeed** (a75a269)

  **Where:** `docs/PLAN-STANDARD-AGENT-RUNTIME.md:211`; the hello package `agents/standard-agent/runtime/test/fixtures/hello/`.

  **Problem:** the SA2 Loops on gocli reached `Failed` / `Stalled`, with 3 verify failures and no diff. The hello package has no file tools (`PLAN-STANDARD-AGENT-RUNTIME.md:211`). So no run has shown a standard-agent Loop succeed.

  **Fix:** per D155 below. Add a new slice, SA2b, after SA2: a minimal coding agent package that reads, writes and edits files, and runs a command.

  **Acceptance:** one kind Loop of the standard-agent harness on the gocli sample reaches `Succeeded`, with the verify Job's checks passing on the agent's own diff. The slice is added to the plan's "Phases and slices".

## Owner decisions

- **D154: should D46's `/bin/sh` check exempt a harness that runs no shell?** This was the SA2 question at `docs/PLAN-STANDARD-AGENT-RUNTIME.md:205`.
  - **Owner answer (11-30): (b)**: exempt a harness the operator declares shell-free (proposed `--agent-harness name=image,shell=none`).
  - **Mechanism, owner answer (12-03): (a)**, from #563 §3. The init containers become shell-free with operator-image binaries, as `coxswain-memory-write` already is. The other options were rejected:
    - (b) keep the shell for the inits, which defeats the fence;
    - (c) a per-container policy, which KubeArmor v1.7.5 does not support.
  - **Also 12-03:** the owner approved a supervised restart of kind-ref's KubeArmor agents, which ADR-0007 F2 marks as host-disruptive. It is needed to restore Block enforcement on kind-ref (#563 §2.2).
- **D155: how should a standard-agent Loop be able to do the gocli task?**
  - **Owner answer (11-30): (a)**: a new slice, SA2b, after SA2, with a minimal coding agent package (I289).
  - The text of the other options was not kept: it was lost with the devbox wipe on 11-30, before this record.
- **D160: does the SA2b coding package's `runCommand` use a shell?** The P2-b merge blocker on #566 (I289): under D154 the standard-agent harness is declared `shell=none`, and I288's shell-free premise assumes the harness runs no shell at all — a shell-backed `runCommand` would break that.
  - **Owner answer (12-05): option 1**: `runCommand` takes an `argv` array and spawns with no shell (`spawn(argv[0], argv.slice(1), { shell: false })`).
  - Implemented at `a75a269` (#566) with pinning specs (metacharacters in an argv element pass literally; a command-line string is not parsed) and the mutation (the old `sh -c` implementation fails the no-shell specs).
  - **Consequence for D154/I288:** the harness runs no shell at all, so `shell=none` no longer conflicts; `/bin/sh` in the standard-agent policy sample is the D46-required entry only, never an exec.
  - **Provenance:** the #566 thread and the 12-05 ruling call this D156; D156–D159 were consumed by the I277 renumbering of Phase 9's decisions (`docs/PLAN-PHASE9-ADOPTION.md:311-314`, per `docs/specs/i277-phase9-decision-ids.md:8-9`), so the record uses D160, R64's free pointer.

## Next free IDs

I290 and D161.
