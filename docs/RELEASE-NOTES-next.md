# Release notes: NEXT-VERSION

<!-- DRAFT (T-194). NEXT-VERSION and RELEASE-COMMIT are placeholders. Replace them, and rename this file to RELEASE-NOTES-<version>.md, when the orchestrator names the release commit. Search for "DRAFT" before the release: no such comment may stay. -->

Everything merged since v0.3.10 (2026-12-23). It fixes several defects of v0.3.10: a delivery could close the pull request of another Loop, and one Loop could stop the operator for all Loops. It gives the agent the output of a failed check, and it keeps more secrets out of the operator log. It has new CRD fields, and all images must be upgraded together: read [Upgrade](#upgrade).

## Security

**v0.3.10 and earlier can log passwords from command lines.** The operator writes the commands that KubeArmor reports to its log. The value of an argument such as `--password VALUE` was written in full. The operator log, the learn summary and the `PolicyBlocked` condition now show `[REDACTED]` for `--password`, `--passwd`, `--token`, `--access-token`, `--auth-token`, `--api-key`, `--secret` and `--client-secret` (#753, a1d0931).

- **What to do:** if other people can read the operator log, change every password or token that was given to a command in this way. Logs from before the upgrade keep the old text.
- **What it does not find:** for example short arguments such as `-p VALUE`, and some forms with quotes. The log of KubeArmor itself still has the full command line. [OPERATOR.md](OPERATOR.md) lists the forms (#756, c042607).

**A fork uses only a checkpoint that Coxswain took.** Before, a fork found its snapshot by name only. A snapshot without the label of the source Loop is now refused with the reason `RestoreSourceUntrusted` (#734, f04c52d).

## Fixed defects of v0.3.10

**A delivery could close the pull request of another Loop.** When a Loop `x` delivered, it also closed the open PR of a Loop `x-2` on the same repository. Now a delivery closes only the PRs of earlier Loops with exactly its own name (#727, 2a8b19e).

- *If you stay on v0.3.10:* do not use two Loop names on one repository when one name is the other name plus `-` and more text. This advice comes from the code; no run has tested it. A PR that was closed in this way can be opened again by hand.

**A Loop in learn mode could stop the operator for all Loops.** One file action that KubeArmor reports with a relative path was enough, for example a `chown -R` started from `/`. The operator then used all its CPU, and new Loops got no phase (#752, 4812fd3). The code of v0.2.0 to v0.3.10 has this defect. A cluster run showed it for v0.3.10.

- *If you stay on v0.3.10:* do not run Loops in learn mode (`auditOnly: true`). When it has happened, leaving learn mode does not help. A restart of the operator helped in two of our three tries, so do not rely on it.

**One Loop could use up the operator's memory.** The operator kept up to 20,000 learn records for each Loop, in every mode, and did not limit their size. The agent chooses the text in them. A summary now holds at most 8 MiB, and all summaries together at most 24 MiB (#741, 3ee48b3). The egress proxy refuses hosts longer than 253 bytes, and long values are cut in the log and in the status (#731, 135fce4). The relay remembers at most 5,000 lines for each log that it follows (#726, 495a673). We have not seen an operator killed for this reason on a cluster.

- *If you stay on v0.3.10:* raise the operator's memory limit, and delete Loops that you no longer need. This lowers the risk but does not remove it. No run has tested it.

**Blocked actions were counted more than once.** After the alert relay connected again, it could report old KubeArmor lines again. It no longer does (#718, 879f056). A new line that is identical to an old one is now skipped, so a count can be a little too low.

## Highlights

**For the person writing a Loop**

- **The agent learns why a check failed.** The next `Implementing` run gets the command of the failed check, its exit code and the end of its output (#712, ab89e36).
- **A shell command may run for 300 seconds**, not 60. `spec.loop.shellTimeoutSeconds` (1 to 3600) changes it for one Loop, and the agent is told when the limit ends a command (#723, e04f5e5).
- **Loops work in a namespace with a CPU or memory quota.** Every container that Coxswain creates now declares CPU and memory (#711, a200649).
- `kubectl cox fork` accepts `--iteration 0`, the checkpoint of a Loop that passed at the first attempt (#746, 27b4655).

**Failures say what happened**

- A Loop whose agent was killed for its memory use now says `OOMKilled` and names what to do (#728, 842c2cd). The advice also covers a Loop with a pinned image (#754, 802787c).
- A new `CreateContainerConfigError` on an old sandbox pod gets its full 60 seconds before it counts as a failed attempt (#737, 25efc5e).

**Checkpoints and learn mode**

- The cleanup of old checkpoints keeps a checkpoint that a fork has marked as needed (#744, 63a8aa9).
- `kubectl cox policy suggest` says "at least N time(s)" when records were dropped, and N is no longer too low (#750, 44c7e0c).

**Documentation**

- The [QUICKSTART](QUICKSTART.md) was run on a new cluster, command by command, and corrected (#725, 2931c4a; #748, d33d127). The [proof](QUICKSTART-PROOF.md) has the output.
- The dogfood sample and its procedure work as written (#714, 9af4ee9).
- [OPERATOR.md](OPERATOR.md) says when KubeArmor starts to enforce the `exec` list (#757, 1d198e3).

The full list of changes is on the [compare page](https://github.com/papawattu/coxswain/compare/v0.3.10...NEXT-VERSION).

<!-- DRAFT BLOCK, START: approved, but NOT merged on 2026-12-29. Move a line out of this block only after its PR is merged, and add the commit hash. If a PR is not in the release commit, delete its line. Delete the block before the release. -->

> **DRAFT: approved but not merged. Nothing in this block is in the release yet.**
>
> *Fixes that a user can see*
>
> - #767: a deleted sandbox pod no longer fails the Loop, and `cox retry` works after a missing claim. When merged: move the two T-183 entries from "Known defects" to "Fixed defects of v0.3.10".
> - #770: the time that a Loop was finished is not active time. When merged: move the T-189 entry in the same way.
> - #766: a path with `..` no longer makes a directory entry in the learn summary that is too wide. v0.3.10 does not have this defect; it came with #752. The release waits for this PR, and it merges after #764.
> - #764: `cox policy suggest` leaves out file paths that the AgentPolicy refuses. Before, one such path made the cluster refuse the whole policy.
> - #762: a fork that still waits for its checkpoint protects it from both cleanups.
> - #771: `cox redeliver` refuses when it cannot work and says why. An ignored request gives a Warning Event, `RedeliverIgnored`. `cox resume` names the limit that is still exceeded, also for `maxCostUsd`.
> - #759: OPERATOR.md gives the measured times for the `exec` and `files` lists. When merged: link that section from "Known limit".
>
> *Only if #770 and the T-191 fix are both in the release*
>
> - What `maxWallClock` counts: The time counts, except when the Loop is paused, finished, waits for an approval, or waits for you to repair its configuration. While the Loop waits for the Judge or for its delivery, the limit does not stop it.
>
> *Tests, tools and design only; these get no line in the notes:* #758, #760, #761, #763, #765, #768, #769.

<!-- DRAFT BLOCK, END -->

## Known defects

v0.3.10 has these defects too. <!-- DRAFT: true for the main branch at c042607. Check each entry against the release commit. -->

**A deleted sandbox pod can end a Loop as `Failed` (T-183, fix in #767).** This can happen when the pod is deleted during a phase, for example by `kubectl drain`. The Loop fails with `SandboxFailed`, or it uses one of its three sandbox attempts. We have no tested workaround.

**The operator ignores `cox retry` after a malformed claim (T-183, fix in #767).** This concerns a Loop that failed with `agent container terminated with a malformed claim`, also after the agent was killed for its memory use. The `cox` command accepts the retry, but nothing happens. Create the Loop again. This is also necessary after the upgrade to a version with the fix, for a Loop that failed before it.

**`cox retry` and a rollback count the time that the Loop was finished (T-189, fix in #770).** With `maxWallClock: 1h` and a wait of 3 hours, the Loop is Paused or Failed at once.

- *Workaround:* before the retry or the rollback, raise `spec.budget.maxWallClock` by more than the waiting time. For a Loop that delivers a pull request, look at `status.budget.activeSeconds` first, because it can already be too high. A number that is too high stays after an upgrade. This comes from the code; no run has tested it.

**The time of a hold for a wrong configuration counts, and the limits are not checked in it (T-191, no PR yet).** The operator holds a Loop when, for example, a policy is invalid or a Secret is missing. The whole wait then counts for `maxWallClock`. During a hold for a missing Secret the agent goes on, and its token and cost limits are not checked. In a test of the operator, a Loop with a limit of 1,000 tokens went from 900 to 5,000.

- *Workaround:* Pause the Loop before you change its Secret. If the Loop is already held, run `cox pause`, repair the configuration, wait until the Loop shows `Paused`, then run `cox resume`. The time of the hold is then not counted. With a missing Secret the agent goes on until the repair, and its token and cost limits are not checked, so repair the Secret soon. Tests of the operator show both orders, on v0.3.10 and on main.

## Known limit: the `exec` and `files` lists do not hold from the first moment

KubeArmor enforces the `exec` list and the `files` list of an AgentPolicy on a new container only after a delay. Until then, the agent can start a program or open a file that the lists do not allow. A command that the model chooses can run in that time. The gap comes back each time the agent container restarts.

- For the `exec` list, the delay was 0.28 s to 1.55 s in 22 agent containers. In 5 agent containers after a restart in the same pod it was 0.29 s to 3.89 s. The `files` list was measured only in probe pods.
- The largest delay that we measured is **30.96 s** in a new container and **29.64 s** after a restart in the same pod. Both are from probe pods that start many processes.
- These numbers are measurements, not upper limits. They are from one cluster with KubeArmor v1.7.5. The long delays came while KubeArmor wrote many records on the node. We have not proved that this is the cause.
- The network fence does not depend on this. In all 29 agent containers that we tested, connections to another pod and to the API server failed from the first try.

A design to close this gap exists (ADR-0017, #761). It is not in this release.

## Upgrade

<!-- DRAFT: true for c042607. Compare Upgrade and Behaviour changes with the diff of the release commit. #762 changes descriptions in the Loop CRD, and the T-191 fix adds a status field. -->

**Apply the whole `install.yaml` (or the chart), not only the new operator image.** [UPGRADE.md](UPGRADE.md) has the details.

- **CRDs:** the Loop CRD has one new spec field and three new status fields. Apply it before, or with, the new operator. The AgentPolicy CRDs do not change.

  | New field | Without the new CRD |
  |---|---|
  | `spec.loop.shellTimeoutSeconds` | the API server does not know the field |
  | `status.verify.lastCheckFailure` | the agent does not get the output of the failed check |
  | `status.agent.configErrorSince`, `status.agent.configErrorPodUID` | a Loop with a container config error waits and does not fail |

- **Images:** upgrade the runner and the egress proxy too. An older runner keeps the limit of 60 seconds. An older egress proxy does not refuse long hosts.
- **`--memory-writer-image` must be the new operator image.** `install.yaml` and the chart set it. If you set it yourself, change it in the same upgrade. With an older image, the sandbox fails to start after the first failed check, so the upgrade can look healthy at first.
- **Operator flags:** none is new, removed or changed.
- **New environment variable:** `install.yaml` and the chart set `GOMEMLIMIT=60MiB` on the operator. If you replace the chart's `manager.env` list, add it. If you raise the memory limit, raise it too.
- **RBAC:** `config/rbac` has no change since v0.3.10.
- **The `cox` CLI:** upgrade it too. With a quota, an older CLI cannot read the plan for `cox plan` and `cox approve`. It also says "no audit records" for a Loop that got no room in the learn summary.

**Behaviour changes**

- **A shell command that hangs wastes up to 5 minutes**, not 1. For the old limit, set `spec.loop.shellTimeoutSeconds: 60` (#723).
- **A fork from a snapshot without the label of the source Loop is refused** (#734). Checkpoints that Coxswain took have the label.
- **The egress proxy answers 403 to a host longer than 253 bytes**, also when the host is in the allowlist (#731).
- **Every container that Coxswain creates now declares CPU and memory** (#711). In a namespace with a quota, look at the table in [UPGRADE.md](UPGRADE.md).
- **A very large learn summary is incomplete**, and `cox policy suggest` says so. The summary of a finished Loop leaves the operator's memory after 60 seconds; the saved ConfigMap stays (#741).

## Tested

<!-- DRAFT: fill this in after the release run (T-147) on RELEASE-COMMIT. Name the commit, the clusters, the command, the exit code, and each step that was not proved. Do not say that the run shows that a push without a credential is refused: probe 11 no longer shows it (#738). -->

*Not filled in yet. The release run has not started.*

## Known issues

- A Loop whose node is gone waits for its old pod and shows no reason. Only `spec.budget.maxWallClock` ends the wait, if it is set. Bring the node back, or remove the node from the cluster if it is really gone. This is from a test of the operator; no real node was lost (T-184).
- If a delivery reuses a PR that is already open, that PR keeps its old description.
- The arm64 images are built but not run in our tests.
- On one test cluster, reading token usage from the model proxy timed out several times, so token budgets had no effect there. The cause is unknown. It was not seen on the other test cluster. This was before v0.3.10 came out, and we have not looked at it again. <!-- DRAFT: keep this comment until T-147 has run. If T-147 shows usage readings on that cluster, correct this entry. -->
