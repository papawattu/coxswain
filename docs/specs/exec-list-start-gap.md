# The agent starts only after KubeArmor enforces its policy

**Status:** draft. P1. It needs a design before any code. It does not hold the
next release; the release notes name the limit.
**Origin:** T-166 and T-170, measured on 2026-12-28.

## Problem

An AgentPolicy lists the programs that the agent may start (`exec`). KubeArmor
enforces that list on a new container only after a short time. The harness starts
at once and does not wait. So a command that the model chooses can run while the
list is not enforced.

T-170 measured this in the agent container of real Loops (one kind cluster,
operator v0.3.10, KubeArmor v1.7.5, Block mode). Times are seconds after
containerd started the container.

| What | Smallest | Middle | Largest |
| --- | --- | --- | --- |
| First refusal of a program that is not in the list (11 containers) | 0.29 | 0.53 | 1.42 |
| First answer of the real model with a shell command (10 containers) | 1.14 | 2.23 | 8.01 |

- With a test model that answers at once, the model's command ran
  `/usr/bin/true` in 11 of 12 containers. That program is not in the list. In
  the 12th container the command came after 2.04 s and was refused.
- With the real model, the two ranges overlap. No run showed both in one
  container.
- After the first refusal, no forbidden start succeeded again.
- In the same 12 containers, connections to another pod and to the API server
  failed on every try. The connection to the model proxy worked.

These numbers are measurements, not upper limits. The `files` list, the effect
of load and a restart in the same pod are not measured yet. T-170 continues with
them.

The README says that the agent may do only what the policy grants. That is not
true in this time.

## Users

- **The cluster operator** who relies on the `exec` and `files` lists.
- **The Loop author** whose Loop must still start, and must say why if it does
  not.

## Decisions

1. **The gap is closed, not only documented.** Until then the docs and the
   release notes name it.
2. **No proof means no start.** If enforcement cannot be shown, the harness does
   not start. A fixed wait is not enough, because the measured times are not
   upper limits.
3. **It is not a release gate.** v0.3.10 has the gap too, so holding the release
   protects nobody. The release carries the fix for T-164, which stops all Loops.
4. **The design comes first.** It is reviewed before any code.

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
   forbids. If T-170 shows that this list has no gap, that evidence is enough.
3. **A restart is covered.** When the agent container restarts in the same pod,
   criterion 1 holds for the restarted container.
4. **Load is covered.** Criterion 1 holds in at least 10 containers with load on
   the node. The PR says what the load was.
5. **No proof, no start.** When enforcement never begins, the harness does not
   start and no model request is sent. After a bounded time the Loop shows a
   condition with its own reason, and one Warning Event. The message names the
   policy and KubeArmor. A spec covers the time before the limit (no decision)
   and after it.
6. **The proof works with a user's own lists.** It does not need a new entry in
   the user's policy, and it does not add one silently.
7. **Learn mode and `--allow-unenforced` still work.** Nothing is blocked there,
   so the Loop does not wait for a refusal.
8. **The cost is known.** The PR reports the added start time: smallest, middle
   and largest.
9. **The check is not noise.** A refusal that the check causes does not count as
   a blocked action of the agent, and does not appear in the learn summary.
10. **The docs match.** `docs/OPERATOR.md`, `docs/TROUBLESHOOTING.md` and the
    README describe the new behaviour. The text about the gap names the releases
    that have it.
