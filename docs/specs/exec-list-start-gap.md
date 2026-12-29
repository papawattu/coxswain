# The agent starts only after KubeArmor enforces its policy

**Status:** accepted (PR 758), in work. P1. The design is ADR-0017 (PR 761).
On `main`: T-175 (#781), T-177 (#782) and T-178 (#780). Nothing turns the proof on
yet: T-176 (the agent pod) and T-179 (the kind runs) are open. v0.3.11 has the gap,
and its release notes name it.
**Origin:** T-166, T-170 and T-172, measured on 2026-12-28. Design: T-172.

## Problem

An AgentPolicy lists the programs that the agent may start (`exec`). KubeArmor
enforces that list on a new container only after a short time. The harness starts
at once and does not wait. So a command that the model chooses can run while the
list is not enforced.

T-170 and T-172 measured this on one kind cluster (operator v0.3.10, KubeArmor
v1.7.5, Block mode). Times are seconds after containerd started the container,
until KubeArmor first refused something that the policy forbids.

| Containers | Number | Smallest | Middle | Largest |
| --- | --- | --- | --- | --- |
| Agent container of a Loop, first in its pod | 22 | 0.28 | 0.65 | 1.55 |
| Agent container after a restart in the same pod | 5 | 0.29 | 1.09 | 3.89 |
| Probe pods, `exec` list | 20 | 0.27 | 0.82 | 1.96 |
| Probe pods, `files` list | 20 | 0.22 | 0.69 | 1.17 |
| Probe pods, `exec` list, 12 of 16 CPUs busy | 12 | 0.51 | 1.03 | 1.65 |
| Probe pods, `files` list, 12 of 16 CPUs busy | 12 | 0.45 | 0.72 | 2.04 |
| Probe pods that start many processes, first container | 27 | 0.41 | 1.91 | 30.96 |
| Probe pods that start many processes, after a restart | 27 | 0.42 | 2.44 | 29.64 |

- **The time can be long.** All values above 5 s came from one node, while
  KubeArmor wrote up to 5100 records per second there. The cause is not proven.
  If many records do cause the delay, one busy agent can make the gap longer for
  other Loops on the same node.
- **The model can be faster.** With a test model that answers at once, the
  model's command could run `/usr/bin/true`, which is not in the list, in 27 of
  29 agent containers. In the other two the command came after 2 s and was
  refused.
- **The real model** gave its first shell command after 1.14 s (smallest), 2.23 s
  (middle) and 8.01 s (largest) in 10 containers. The ranges overlap. No run
  showed both times in one container.
- **After the first refusal,** no forbidden start succeeded again.
- **The network fence held.** In 29 of 29 agent containers, connections to
  another pod and to the API server failed on every try. The connection to the
  model proxy worked. Ten control pods without a NetworkPolicy reached the same
  two addresses.

These numbers are measurements, not upper limits. Evidence:
`.samples/t170/REPORT.md` and `.samples/t172/kind/gaps.txt`.

The docs call the lists a limit on the agent. That is not true in this time.

A policy without these lists is not affected: by an owner decision (ADR-0007,
"no exec fencing for agents in the MVP"), the agent may then start any program.
The network fence, the missing credentials and the verify Job protect the system
there.

## Users

- **The cluster operator** who relies on the `exec` and `files` lists.
- **The Loop author** whose Loop must still start, and must say why if it does
  not.

## Decisions

1. **The gap is closed, not only documented.** Until then the docs and the
   release notes name it.
2. **No proof means no start.** If the policy has a rule that can refuse a start
   or an open, and enforcement cannot be shown, the harness does not start. A fixed
   wait is not enough: the largest measured time grew from 1.42 s to 30.96 s
   within one evening.
3. **Each list needs its own proof.** A policy with an `exec` list and a `files`
   list needs both. A policy with one list needs the proof for that list only.
4. **Nothing to refuse means no wait.** Without an `exec` list and a `files` list,
   KubeArmor has no such rule and never refuses. The Loop starts at once. The
   samples `default-deny.yaml` and `go-toolchain.yaml` have this shape.
5. **The check never tries a path that a list allows.** Such a try is never
   refused and proves nothing. The check uses a path outside the lists. If it
   has none, the Loop is held, and the message names the entry in the way.
6. **It is not a release gate.** v0.3.10 has the gap too, so holding the release
   protects nobody. The release carries the fix for T-164, which stops all Loops.
7. **The design comes first.** It is reviewed before any code.

## Scope

The agent container of a Loop whose policy is enforced (Block), in every phase
that starts a harness.

## Out of scope

- A change to KubeArmor.
- The network fence. It did not depend on this in the T-170 runs.
- The proxy pods, which have their own KubeArmorPolicy. The design says in one
  paragraph if the same gap matters there; a fix would be a separate task.

## Acceptance criteria

1. **No early command.** With a test model that answers at once, no command of
   the model can start a program that is not in the `exec` list, in at least 20
   new agent containers on kind. The same run on the build without the fix shows
   at least one such start.
2. **The `files` list too.** The same proof for a path that the `files` list
   forbids. This list has the same gap. One of the runs has a policy with both
   lists. A spec shows that the harness does not start when only one of the two
   is proven.
3. **A restart is covered.** When the agent container restarts in the same pod,
   criterion 1 holds for the restarted container.
4. **Load is covered.** Criterion 1 holds in at least 10 containers with busy
   CPUs on the node, and in at least 10 while other pods on the node make
   KubeArmor write many records, as in the T-172 run. The PR says what the load
   was.
5. **No proof, no start.** When enforcement never begins, the harness does not
   start and no model request is sent. After a time limit well above 31 s the
   Loop shows a condition with its own reason, and one Warning Event. The
   message names the policy and KubeArmor. A spec covers the time before the
   limit (no decision) and after it.
6. **The proof works with a user's own lists.** It does not need a new entry in
   the user's policy, and it does not add one silently.
7. **Loops with nothing to refuse still work.** In learn mode, with
   `--allow-unenforced`, and with a Block policy that has neither list, the Loop
   starts without a wait. Each case has a spec. A kind run shows the third case
   with the shipped `go-toolchain.yaml`.
8. **A list that covers the check's path is handled.** A kind run uses a policy
   whose `files` list covers the usual path of the check. The Loop starts after a
   proof with another path, or it is held with a message that names the entry.
   It never starts without a proof.
9. **The cost is known.** The PR reports the added start time: smallest, middle
   and largest.
10. **The check is not noise.** A refusal that the check causes does not count as
   a blocked action of the agent, and does not appear in the learn summary.
11. **The docs match.** `docs/OPERATOR.md`, `docs/TROUBLESHOOTING.md` and the
    README describe the new behaviour. The text about the gap names the releases
    that have it.
