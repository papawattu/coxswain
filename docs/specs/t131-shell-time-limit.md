# Long commands: a longer, visible time limit, and a named memory kill (T-131-D1)

**Status:** accepted, not in a release yet. Slice 1 (P1): T-133, #723, `e04f5e5`.
Slice 2 (P2): T-134, #728, `842c2cd`.
**Origin:** T-131, defect T-131-D1 in `docs/ADOPTION-DEFECTS.md` (PR #715).

## Problem

The reference runner stops every shell command after 60 seconds
(`defaultShellTimeout`, `runner/runner.go:75`). No flag, environment variable or
Loop field changes that.

T-131 measured it on the homelab, with 1 CPU and 4 GiB:

- A cold `go build ./internal/controller/` was killed after about 60 seconds.
- The same build, moved out of reach of the runner's kill, took 206 and 208
  seconds and passed.
- Memory was not the cause. The killed build peaked at 1.18 GB, with no
  out-of-memory kill. The builds that finished peaked at 2.87 GB, so use that
  figure to size memory for this build.

So an agent working on this repository cannot check its own build. It is not
told why either. It sees `(exit: signal: killed)`, and in both runs it blamed
resource limits. One of those guesses was saved as a lesson that later Loops
read.

A real memory kill is worse. It ends the whole container, runner included. The
pod status says `OOMKilled`, but the Loop's `Failed` message says only "claim is
empty".

## Users

- **The Loop author** with a repository that takes minutes to build or test.
- **The agent**, which needs the true reason to choose its next step.
- **The person reading a failed Loop.**

## Decisions

1. **The default limit becomes 300 seconds.** That fits the measured cold build
   with some room. The cost: a command that hangs now wastes up to 5 minutes, not
   1. A larger default would make that worse for everyone. The build was measured
   at 1 CPU and 4 GiB. The runner's own default is 500m CPU and 512 MiB, and we
   have not shown that this build fits 300 seconds there.
2. **The author can change it per Loop** with `spec.loop.shellTimeoutSeconds`,
   from 1 to 3600. It follows `spec.loop.modelTimeoutSeconds`: absent means the
   runner's default.
3. **The agent is told the limit** before it runs a command, and again when the
   limit ends one.

## Slice 1: the time limit (runner, CRD, operator)

1. **Default.** With the field absent, a command may run for 300 seconds. The
   operator sets no variable on the agent container.
2. **Per Loop.** With the field set to N, the agent container has
   `COX_SHELL_TIMEOUT=<N>s` and the runner stops a command after N seconds. A test
   runs the real runner binary with a short limit and shows it was applied.
3. **Validation.** The API server rejects 0, a negative number and 3601.
4. **Update.** A same-Loop envtest changes the value, then removes it. The agent
   container follows each time, as the `modelTimeoutSeconds` spec shows.
5. **The agent knows the limit first.** The shell tool's description, which is
   sent with each model request, gives the limit in seconds.
6. **The agent knows when the limit ended a command.** The tool output keeps what
   the command printed. It ends with a line that says the runner stopped the
   command at the time limit, and gives the limit in seconds. The line is still
   there when the output is long enough to be cut.
7. **No false claim.** The time-limit line does not appear when the command:
   - fails by itself;
   - is killed by a signal from somewhere else;
   - is stopped because the phase is stopping (SIGTERM).

   There is a test for each.
8. **The kill still works.** The existing tests for background children pass
   unchanged. At the limit, the whole process group is killed.
9. **The gates are proven.** Two mutations in a scratch worktree each fail a named
   test: (a) the operator does not set the variable; (b) the runner does not add
   the time-limit line. The PR gives the diff, the command and the output.
10. **It works on kind.** With a scripted stand-in model, one Loop with a short
    limit runs a command that exceeds it. The evidence shows the next model
    request with the time-limit line in it. A second Loop, with the field absent,
    completes a command that takes more than 60 seconds.
11. **The docs match.** `docs/OPERATOR.md` and `docs/TROUBLESHOOTING.md` give the
    field, the default, and the cost of a high value. `docs/OPERATOR.md` also says
    that a build with less CPU can need a higher limit. `docs/UPGRADE.md` says the
    default changed from 60 to 300 seconds, that the new CRD is needed for the
    field, and that an older runner image ignores it.

## Slice 2: name the memory kill (operator)

1. When the agent container ended with `OOMKilled` and left an empty or malformed
   claim, the Loop's `Failed` message and its Warning Event say `OOMKilled` and
   the exit code. The condition's reason stays `SandboxFailed`.
2. The message also says what to do: raise the agent's memory limit, or make the
   command use less. It names the operator flag that applies: `--runner-limits`
   for the reference runner, `--agent-harness <name>=<image>,memory=` for any
   other agent.
3. For any other termination with an empty claim, the message gives the kubelet's
   reason and exit code. It does not mention memory.
4. A container that was killed once, restarted and then left a valid claim is not
   reported as failed. The claim decides, as it does today.
5. While the container is Waiting or Running, no failure is recorded.
6. A mutation that drops the kubelet's reason fails a named spec. The PR gives the
   diff, the command and the output.
7. One kind run has a command that uses more memory than the limit. The evidence
   shows the pod's `OOMKilled` status beside the Loop's `Failed` message.
8. `docs/TROUBLESHOOTING.md` has an entry for this message.

## Out of scope

- A per-command limit chosen by the agent.
- Other agents. The standard agent's `runCommand` has its own limit.
- Memory limits per Loop. They stay operator settings.
- Keeping Go's build cache between sandboxes.
- Lesson `896c1bd6bf31`. devops corrects or removes it before T-126 starts.

## Notes for the builder

- The two slices touch different code, so they can be built in either order.
- `runConfig` and `PhaseConfig` already have a `ShellTimeout` field. Only the
  command line in `runner/cmd/main.go` does not set it.
- The memory kill in T-131 went through the malformed-claim path. Its message came
  from there, not from `sandboxFailureMessage`, which does name the reason.
- An API change needs `make manifests` and `make generate`. The chart's CRD and the
  copies in `internal/controller/testdata` must match (T-97's guard).
