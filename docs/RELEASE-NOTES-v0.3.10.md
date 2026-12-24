# Release notes: v0.3.10

Everything merged since v0.3.9 (2026-11-28). It fixes a security defect in v0.3.9, moves the workspace clone out of the sandbox, records the sandbox's DNS queries, and tells the reviewer of a delivered PR what each check printed and what the agent says it left undone. It has a CRD change, a new required image flag and new defaults: read [Upgrade](#upgrade).

## Security

**v0.3.9 and earlier can log the push credential.** On a cluster running KubeArmor, the operator's audit log could carry the deliver Job's full `curl` arguments, including the `Authorization: Basic` header. This is the defect named in the notice on the [v0.3.9 release page](https://github.com/papawattu/coxswain/releases/tag/v0.3.9). Two changes fix it:

- The KubeArmor relay redacts credentials before the audit log, the learn summary and the condition text (#660, 01d42f6).
- The Jobs the operator builds no longer put git or curl credentials on a command line at all (#663, 5d97f75).

**What to do:** if anyone else can read the operator log of an affected install, treat the push token as exposed. Rotate it and update the workspace credential Secret. Upgrading does not clean old logs.

## Highlights

**For the person reviewing a delivered PR**

- The PR description shows what each acceptance check printed on the passing run (#645, 4c53409).
- It also shows what the agent says it left undone and the issues it says it found, marked as unverified claims. They never affect a gate. `kubectl cox describe` shows them too (#705, ffc6b56; #706, f07a614).
- One open PR per Loop name: a new delivery closes the older open PRs of the same Loop name, and a failed PR lookup stops the delivery instead of opening a duplicate (#683, 695c280).

**For the person writing a Loop**

- The agent is now told which acceptance checks verify will run (#702, e3ec0d2).
- Checks and goals are used exactly as written: `$$` and `$(NAME)` are no longer rewritten by Kubernetes (#703, ce18ff5; #704, 49c6459).
- New settings: `spec.loop.maxSteps` (#599, 982ba15), `spec.loop.planMaxBytes` (04f2193), `spec.verify.tmpSizeLimit` (#604, b13fe75) and `spec.workspace.sizeLimit` (#639, 8d00dc9).

**Isolation and audit**

- The first clone of the workspace runs in its own Job with its own NetworkPolicy. The sandbox no longer holds the clone credential or a network rule to the repository host (#560, 9e0680d).
- Each Loop gets a small DNS forwarder that records the names its sandbox looks up (#562, 1f2fe04).
- The sandbox's init containers run without a shell (#567, 886c2b3). A harness can be declared shell-free, so its policy can block shells (#568, b76e09c).
- The model proxy's audit line names the request path (#549, 0140ec6).

**Failures say what happened**

- A blocked agent shows `PhaseBlocked` and ends as `Failed` after three attempts instead of waiting forever (#571, 9bd10d8). Running out of steps has its own reason, `StepBudgetExhausted` (#685, 9acbd77).
- An agent that ends without a valid claim fails the Loop (#616, 7556e6a; #621, d1fdda2).
- When a verify Job dies, the message names the check that was running and its last output (#665, e390520). An evicted verify pod counts as an infrastructure failure, not as the agent's (#604, b13fe75).
- A module that needs a newer Go than the verify image fails as `VerifyToolchainMismatch`, not `SubvertedVerify` (#607, 3fd83e9). The runner and verify images are now pinned to the same Go image (#700, 7b76769).

**Other fixes**

- A finished Loop loses its proxy, DNS and tool pods and stops reconciling itself (#644, f278fab).
- Long Loop names no longer leave a Loop stuck in `Verifying` (#695, b4fb9cd).
- Deliveries and verify clones retry a short network failure (#594, 56f6676; #666, 1096a03).
- Go caches live in the sized `/tmp`, not the 350Mi scratch volume (#618, 6cf0b61).

The full list of changes is on the [compare page](https://github.com/papawattu/coxswain/compare/v0.3.9...v0.3.10).

## Upgrade

**Apply the whole `install.yaml` (or the chart), not only the new image.**

- **CRDs:** the Loop and AgentPolicy CRDs change. Apply them before, or with, the new operator. Under the old CRD, the new status fields are dropped.
- **Image flags:** `--memory-writer-image` is now required: the operator exits at start without it. `--dns-forwarder-image` is new and must be the operator image; its default is a development stand-in. `install.yaml` and the chart set both.
- **RBAC:** `config/rbac` has no change since v0.3.9.

**Behaviour changes**

- **Verify pods ask for 8Gi of node ephemeral storage by default** (was 1Gi, #667). On a smaller node the pod can't be scheduled: set `spec.verify.tmpSizeLimit` when you create the Loop. See [UPGRADE.md](UPGRADE.md).
- **Verify Jobs may run for 30 minutes by default** (was 15). `--verify-deadline-seconds` changes it (#665).
- **Finished Jobs are deleted after 24 hours** (#658). Save their logs before then if you need them.
- **A rollback verifies the restored commit again** (#661). It is rejected with `NoVerifiedCommit` when the checkpoint records no commit, which includes checkpoints taken before this upgrade.
- **Older open PRs of the same Loop name are closed** by a new delivery (#683).
- **If your checks double `$`** to work around the old rewriting, remove the doubling (#703).
- **Immutable fields can't be removed any more.** Deleting the key of `agent.harness`, `agent.tmpSizeLimit`, `restoreFrom` or `forkOf` used to get around the rule (#576).
- **The deliver Job waits for the agent's handoff**, for at most 6 minutes, before it opens the PR (#706).

## Tested

An upgrade from v0.3.9 was run on the `ref` kind cluster on 2026-12-24, with images built from the release commit `f07a614` and the manifest from `make build-installer` (`.samples/release-v0.3.10/upgrade.log`):

```
across is Verifying on v0.3.9; upgrading
after the rollout across is Verifying
across Succeeded pr 2 notDone None
old-done Succeeded pr 1 notDone None
smoke Succeeded pr 3 notDone ['the docs are not updated']
rc: forbidden 0 of 15826 lines; panics 0; restarts 0
UPGRADE PASS
```

`across` was upgraded in the middle of its verify Job and still delivered. `old-done` had finished on v0.3.9 and did not run again. `smoke` ran wholly on the new version. All three used a scripted stand-in model. Shared memory was not covered by this run: the plain v0.3.9 manifest names no shared storage class, so the memory volume never bound.

The published `install.yaml` was then applied to the `ref` cluster and to a second kind cluster. On each, a new Loop finished and delivered with 0 `forbidden` lines in the operator log, and the existing finished Loops did not change (`.samples/release-v0.3.10/deploy-ref.log`, `deploy-devbox.log`).

## Known issues

- After the alert relay reconnects, it can report KubeArmor lines it already reported, so a blocked-action count can be too high (T-128, `docs/specs/t128-relay-resync-dedup.md`).
- If a delivery reuses a PR that is already open, that PR keeps its old description.
- The arm64 images are built but not run in our tests.
- On one test cluster, reading token usage from the model proxy timed out several times, so token budgets had no effect there. The cause is unknown. It was not seen on the other test cluster.
