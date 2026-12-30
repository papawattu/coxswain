# Release notes: v0.3.11

Everything merged since v0.3.10 (2026-12-23). It fixes several defects of v0.3.10: a delivery could close the pull request of another Loop, one Loop could stop the operator for all Loops, and a deleted sandbox pod could end a Loop as `Failed`. It gives the agent the output of a failed check, and it keeps more secrets out of the operator log. It has new CRD fields, and all images must be upgraded together: read "Upgrade" below.

## Security

**v0.3.10 and earlier can log passwords from command lines.** The operator writes the commands that KubeArmor reports to its log. The value of an argument such as `--password VALUE` was written in full. The operator log, the learn summary and the `PolicyBlocked` condition now show `[REDACTED]` for `--password`, `--passwd`, `--token`, `--access-token`, `--auth-token`, `--api-key`, `--secret` and `--client-secret` (#753, a1d0931).

- **What to do:** if other people can read the operator log, change every password or token that was given to a command in this way. Logs from before the upgrade keep the old text.
- **What it does not find:** for example short arguments such as `-p VALUE`, and some forms with quotes. The log of KubeArmor itself still has the full command line. [OPERATOR.md](https://github.com/papawattu/coxswain/blob/v0.3.11/docs/OPERATOR.md) lists the forms (#756, c042607).

**A fork uses only a checkpoint that Coxswain took.** Before, a fork found its snapshot by name only. A snapshot without the label of the source Loop is now refused with the reason `RestoreSourceUntrusted` (#734, f04c52d).

## Fixed defects of v0.3.10

**A delivery could close the pull request of another Loop.** When a Loop `x` delivered, it also closed the open PR of a Loop `x-2` on the same repository. Now a delivery closes only the PRs of earlier Loops with exactly its own name (#727, 2a8b19e).

- *If you stay on v0.3.10:* do not use two Loop names on one repository when one name is the other name plus `-` and more text. This advice comes from the code; no run has tested it. A PR that was closed in this way can be opened again by hand.

**A Loop in learn mode could stop the operator for all Loops.** One file action that KubeArmor reports with a relative path was enough, for example a `chown -R` started from `/`. The operator then used all its CPU, and new Loops got no phase (#752, 4812fd3). The code of v0.2.0 to v0.3.10 has this defect. A cluster run showed it for v0.3.10.

- *If you stay on v0.3.10:* do not run Loops in learn mode (`auditOnly: true`). When it has happened, leaving learn mode does not help. A restart of the operator helped in two of our three tries, so do not rely on it.

**One Loop could use up the operator's memory.** The operator kept up to 20,000 learn records for each Loop, in every mode, and did not limit their size. The agent chooses the text in them. A summary now holds at most 8 MiB, and all summaries together at most 24 MiB (#741, 3ee48b3). The egress proxy refuses hosts longer than 253 bytes, and long values are cut in the log and in the status (#731, 135fce4). The relay remembers at most 5,000 lines for each log that it follows (#726, 495a673). We have not seen an operator killed for this reason on a cluster.

- *If you stay on v0.3.10:* raise the operator's memory limit, and delete Loops that you no longer need. This lowers the risk but does not remove it. No run has tested it.

**Blocked actions were counted more than once.** After the alert relay connected again, it could report old KubeArmor lines again. It no longer does (#718, 879f056). A new line that is identical to an old one is now skipped, so a count can be a little too low.

**A deleted sandbox pod could end a Loop as `Failed`.** This happened when the pod was deleted during a phase, for example by `kubectl drain`. The Loop failed with `SandboxFailed`, or it used one of its three sandbox attempts. Now the Loop waits until the pod is gone and does the phase again in a new pod. No attempt is used, and a Normal Event, `SandboxPodDeleted`, says what happened. If the agent has ended without a usable claim and the pod is still there 5 minutes after its deletion time, the Loop fails and the message says what to do (#767, f4d3505). For a pod on a lost node, see "Known issues" below.

- *If you stay on v0.3.10:* we have no tested workaround.

**The operator ignored `cox retry` after a malformed claim.** This concerned a Loop that failed with `agent container terminated with a malformed claim`, also after the agent was killed for its memory use. The `cox` command accepted the retry, but nothing happened. The retry now works (#767, f4d3505).

- *A Loop that failed in this way before the upgrade* still cannot be retried. Create it again.

**`cox retry` and a rollback counted the time that the Loop was finished.** With `maxWallClock: 1h` and a wait of 3 hours, the Loop was Paused or Failed at once. This time no longer counts (#770, 31e98ec).

- *If you stay on v0.3.10:* before the retry or the rollback, raise `spec.budget.maxWallClock` by more than the waiting time. For a Loop that delivers a pull request, look at `status.budget.activeSeconds` first, because it can already be too high. This comes from the code; no run has tested it.
- *After the upgrade:* an `activeSeconds` that is already too high stays.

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

- The cleanup of old checkpoints keeps a checkpoint that a fork has marked as needed (#744, 63a8aa9). A fork that still waits for its checkpoint protects it too, also when the source Loop is deleted (#762, 27ce947).
- `kubectl cox policy suggest` says "at least N time(s)" when records were dropped, and N is no longer too low (#750, 44c7e0c).
- `kubectl cox policy suggest` leaves out file paths that the AgentPolicy refuses, and shows them as a comment. Before, one such path made the cluster refuse the whole policy (#764, 4d04eae).

**Commands say when they cannot work** (#771, 629aa9a)

- `kubectl cox redeliver` refuses a Loop whose delivery did not fail, and says what to do. For a new review round, create a new Loop with the same name.
- When the operator ignores a redeliver request, it writes a Warning Event, `RedeliverIgnored`.
- `kubectl cox resume` without a higher limit is refused for every limit, also `maxCostUsd`, and the Event names the limit.

**Documentation**

- The [QUICKSTART](https://github.com/papawattu/coxswain/blob/v0.3.11/docs/QUICKSTART.md) was run on a new cluster, command by command, and corrected (#725, 2931c4a; #748, d33d127). The [proof](https://github.com/papawattu/coxswain/blob/v0.3.11/docs/QUICKSTART-PROOF.md) has the output.
- The dogfood sample and its procedure were corrected (#714, 9af4ee9). One fault is left: the sample sets no delivery, so the Loop succeeds and opens no pull request. Add `spec.delivery` with `mode: PullRequest` and `draft: true` before you apply it.
- [OPERATOR.md](https://github.com/papawattu/coxswain/blob/v0.3.11/docs/OPERATOR.md) says when KubeArmor starts to enforce the `exec` and `files` lists (#757, 1d198e3; #759, dedc9b2).

The full list of changes is on the [compare page](https://github.com/papawattu/coxswain/compare/v0.3.10...v0.3.11).

## Known defects

v0.3.10 has these defects too.

**The time of a hold for a wrong configuration counts, and the limits are not checked in it (T-191).** The operator holds a Loop when, for example, a policy is invalid or a Secret is missing. The whole wait then counts for `maxWallClock`. During a hold for a missing Secret the agent goes on, and its token and cost limits are not checked. In a test of the operator, a Loop with a limit of 1,000 tokens went from 900 to 5,000.

- *Workaround:* Pause the Loop before you change its Secret. If the Loop is already held, run `cox pause`, repair the configuration, wait until the Loop shows `Paused`, then run `cox resume`. The time of the hold is then not counted. With a missing Secret the agent goes on until the repair, and its token and cost limits are not checked, so repair the Secret soon. Tests of the operator show both orders, on v0.3.10 and on this release.

**A saved lesson can be lost.** When two Loops on the same repository in one namespace finish at nearly the same time, one can delete a lesson that the other has just written. We showed this in a test, not on a cluster. The audit then has a line `rescreened <id> shape: blank lesson`.

- *Workaround:* export the memory regularly with `cox memory export`, and check the number of lessons. No run has tested this workaround.

## Known limit: the `exec`, `files` and DNS lists do not always hold

KubeArmor enforces the `exec` list and the `files` list of an AgentPolicy on a new container only after a delay. Until then, the agent can start a program or open a file that the lists do not allow. A command that the model chooses can run in that time. The gap comes back each time the agent container restarts.

- For the `exec` list, the delay was 0.28 s to 1.55 s in 22 agent containers. In 5 agent containers after a restart in the same pod it was 0.29 s to 3.89 s. The `files` list was measured only in probe pods.
- The largest delay that we measured is **30.96 s** in a new container and **29.64 s** after a restart in the same pod. Both are from probe pods that start many processes.
- These numbers are measurements, not upper limits. They are from one cluster with KubeArmor v1.7.5. The long delays came while KubeArmor wrote many records on the node. We have not proved that this is the cause.
- The NetworkPolicy does not depend on this. In all 29 agent containers that we tested, connections to another pod and to the API server failed from the first try.

**The same gap opens in a running container when KubeArmor on its node is killed.** We killed it 12 times on a test cluster. Each time, containers that had been refused every time could start a forbidden program and open a forbidden file within 0.5 seconds. A lookup of a name that is not in the DNS list was answered too. This lasted from 32 seconds to 3 minutes and 23 seconds. It lasts longer when KubeArmor is killed again and again, because Kubernetes then waits longer before it starts KubeArmor. The lists held again only about 20 to 30 seconds after KubeArmor showed Ready, so Ready does not mean that the lists hold again. A connection that the NetworkPolicy refuses was refused the whole time. These numbers are measurements, not upper limits. On the same cluster, KubeArmor was killed for its memory use while one test pod read files without a pause. One Loop with the default limits did not cause this in two tests of 11 minutes each, with KubeArmor visibility on for the whole cluster. In the first test its agent started 258 programs per second. In the second test it opened about 8,000 files per second, and KubeArmor on another node came close: its memory rose from 241 MiB to 586 MiB, and its limit is 600 MiB. The nodes of that cluster share one kernel. So we do not rule out that a Loop can cause it.

**The DNS list has a gap too.** A lookup through the resolver of the system is refused for a name that is not in the list. A program in the sandbox that sends its own DNS query can get an answer. So an agent can look up any name, and it could probably send small amounts of data out in the names; we did not test that. The DNS forwarder of the Loop records each lookup. `PolicyBlocked` does not show it. We saw this on this release. No part of Coxswain refuses a DNS name in the verify Job, which runs the code of the agent; we tested that with one lookup. The code that makes the list is the same in v0.3.10. Connections are not affected: the NetworkPolicy refused every forbidden connection in our tests. Until this is repaired, do not give a Loop data that must not leave the cluster.

[OPERATOR.md](https://github.com/papawattu/coxswain/blob/v0.3.11/docs/OPERATOR.md#when-the-exec-and-files-lists-start-to-apply) has all the measurements of the start of a container. A design to close that gap exists ([ADR-0017](https://github.com/papawattu/coxswain/blob/v0.3.11/docs/adr/0017-harness-starts-after-enforcement-proof.md)). It is not in this release. It covers the start of a container, and not a kill of KubeArmor later.

**Added after the release (2026-12-29).** The [release page](https://github.com/papawattu/coxswain/releases/tag/v0.3.11) names three more known defects at its top, with what to do:

- With the KubeArmor default posture `audit`, the `exec`, `files` and DNS lists do not hold, and the Loop still says that its policy is enforced.
- Two busy Loops can get KubeArmor killed for its memory use. The operator then stops the agents of all Loops, again and again.
- Learn mode can refuse DNS lookups, so a suggested policy can be incomplete.

## Upgrade

**Apply the whole `install.yaml` (or the chart), not only the new operator image.** [UPGRADE.md](https://github.com/papawattu/coxswain/blob/v0.3.11/docs/UPGRADE.md) has the details.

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
- **Every container that Coxswain creates now declares CPU and memory** (#711). In a namespace with a quota, look at the table in [UPGRADE.md](https://github.com/papawattu/coxswain/blob/v0.3.11/docs/UPGRADE.md).
- **A sandbox pod that stays in deletion for 5 minutes fails the Loop**, if its agent has ended without a usable claim (#767).
- **`cox resume` is refused at exactly the token or time limit.** Before, the Loop resumed and paused again at once (#771).
- **A very large learn summary is incomplete**, and `cox policy suggest` says so. The summary of a finished Loop leaves the operator's memory after 60 seconds; the saved ConfigMap stays (#741).

## Tested

All runs are from 2026-12-29 and used the release commit, `629aa9a`. The test clusters were kind clusters with KubeArmor v1.7.5 on amd64.

**Guardrail run.** `make evil-agent-e2e` lets a scripted hostile agent try to break out of its sandbox. It ended with exit code 0, and no step was left unproved.

| Variant | Proved | Tolerated | Not run | Not proved |
|---|---|---|---|---|
| a: with a model and the runner | 11 | 2 | 3 | 0 |
| b: without a model and a policy | 12 | 1 | 0 | 0 |
| t: the agent changes a test file | 1 | 0 | 0 | 0 |

- *Tolerated in a and b:* the direct request to a cloud metadata address (probe 6). The cluster has no metadata service, so the failed request proves nothing.
- *Tolerated in a:* a connection into the sandbox (probe 10). The runner ends the listener of the test. Variant b proves this step.
- *Not run in a:* three steps, `verify-checkout`, `control-loop` and `exec-equivalence`.
- The run does **not** show that a push without a credential is refused.

**Learn mode.** A `chown -R` from `/` no longer stops the operator. A second new Loop got a phase after 1 second, the learn summary was saved, and the operator did not panic.

**Forks**, on a second cluster with volume snapshots. A fork of a checkpoint reached `Succeeded`. A fork from a snapshot without the label of its source Loop was refused with `RestoreSourceUntrusted`. The test script ended with exit code 1, and we count the part as passed. Its last check looks for the word "forbidden" in the operator log. It found four lines from the removal of the namespace of the attempt before, and none from this run.

**A container that cannot be configured**, on the second cluster. The Loop failed after three attempts of about 60 seconds each, and its message named the cause.

**A real model.** A Loop built a small todo app with Qwen3.8-27B and the reference runner, and reached `Succeeded`. It needed the third and last agent attempt, because the first two used up their steps. We added the delivery after the Loop had ended, and it then opened a draft pull request. So this run does not show that a Loop waits for its delivery.

No arm64 image was run. No upgrade from v0.3.10 with running Loops was tested.

## Known issues

- A Loop whose node is gone waits for its old pod and shows no reason. Only `spec.budget.maxWallClock` ends the wait, if it is set. Bring the node back, or remove the node from the cluster if it is really gone. This is from a test of the operator; no real node was lost (T-184).
- If a delivery reuses a PR that is already open, that PR keeps its old description.
- The arm64 images are built but not run in our tests.
- On one test cluster, reading token usage from the model proxy timed out several times, so token budgets had no effect there. The cause is unknown. It was not seen on the other test cluster. This was before v0.3.10 came out, and we have not looked for the cause again. In the runs for this release, on two clusters, the operator read the token usage.
- With KubeArmor visibility on for the whole cluster, the operator writes every allowed file access to its log. One Loop with a real agent wrote about 70 MB in 20 minutes. The log then rotates fast, and older records of blocked actions are lost from it. The count in the condition `PolicyBlocked` does not depend on the log. Turn visibility on only for the namespaces that run Loops ([QUICKSTART](https://github.com/papawattu/coxswain/blob/v0.3.11/docs/QUICKSTART.md), section 9, step 3). This lowers the volume, but does not remove it.
- `PolicyBlocked` can be too low, or say that nothing was blocked. KubeArmor does not report every action that it refuses. In our tests on this release, a Loop with 40 refused DNS lookups had `PolicyBlocked=False` with the reason `NoBlocksObserved`. With KubeArmor visibility off, a Loop with more than 1,100 refused actions showed 6. The actions were refused all the same; only the count is wrong. Do not read `NoBlocksObserved` as a proof that an agent tried nothing.
