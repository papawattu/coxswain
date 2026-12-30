# ADR-0017: the harness starts only after a refusal proves that KubeArmor enforces the policy

**Status:** accepted by the product-owner on 2026-12-28 (T-172, PR 761). The
build is not complete: T-175, T-177 and T-178 are on `main`; T-176, which turns the
proof on, and T-179 (the kind runs) are open.
**Spec:** `docs/specs/exec-list-start-gap.md` (PR 758). **Evidence:**
`.samples/t170/REPORT.md` and `.samples/t172/REPORT.md`.

## Context

KubeArmor enforces the `exec` and `files` lists of an AgentPolicy on a new
container only after a delay. The harness does not wait for it, so a command of
the model can run while the lists do not apply.

What we measured (one kind cluster, KubeArmor v1.7.5, Block mode):

- The delay was between 0.22 s and 30.96 s. It comes back when the container
  restarts in the same pod (up to 29.64 s).
- With a test model that answers at once, a forbidden program ran in 27 of 29
  agent containers.
- Each container has its own delay. A proof in another container of the pod says
  nothing about the agent container.

What the source of KubeArmor v1.7.5 shows
(`KubeArmor/enforcer/bpflsm/rulesHandling.go`):

- KubeArmor does not load the rules of a container in one step. It writes the
  `exec` rules first and the `files` rules after them.
- In each group it writes "refuse everything else" before the single allowed
  paths. So for a moment it can also refuse an allowed program.

## Decision

**The runner proves the enforcement itself, before it does anything else.** It
tries something that the policy forbids until KubeArmor refuses it. Without that
refusal it never starts the harness.

### 1. Who proves it, and where

The runner is the first process of the agent container, in every image that has a
harness. The operator starts it with a new flag:

```
/usr/local/bin/runner -prove-enforcement=exec,files -prove-enforcement-timeout=120s …
```

The value names the lists to prove. The proof is the first step after the flags
are read. The runner has not yet read the workspace, the engine spec or the claim,
and it has sent no model request.

### 2. What it tries

The operator mounts two small files into the agent container, read-only:

| File | Mode | Used for |
| --- | --- | --- |
| `/coxswain-proof/exec` | 0555 | start it: proves the `exec` list |
| `/coxswain-proof/file` | 0444 | open it: proves the `files` list |

They come from a `downwardAPI` volume that holds the pod name. Each file is
mounted by `subPath`, so its path is exact and has no symbolic link. No image and
no init container changes for this. The files are not a program, so a start that
is allowed does nothing: the kernel answers `ENOEXEC`.

For each list, one try has one of these answers:

| Answer | Meaning |
| --- | --- |
| `EACCES` or `EPERM`, and `access()` says that the file is usable | refused by KubeArmor |
| `ENOEXEC` (start) or success (open) | not enforced yet |
| anything else, or `access()` says no | not a proof |

`access()` checks the mode, the owner and the mount options. KubeArmor does not
answer it. So a wrong file mode is never taken for a refusal (pod `badmode-1` in
the experiment).

**A list is proven after two refusals in a row.** Each list in the flag needs its
own proof. The runner tries every 50 ms for the first 5 s, and then every 500 ms,
so that a long wait does not add many records to KubeArmor.

### 3. When there is no proof

After 120 s the runner writes the reason to its termination message and ends with
exit code 75 (`EX_TEMPFAIL`: a later try can succeed). No other path of the runner
ends with this code. The kubelet starts the container again, and the runner tries
again. The harness never starts without a proof.

The limit is about four times the longest delay that we measured. It is an
operator flag, `--enforcement-proof-timeout`, because we have no upper limit.

The operator reads the exit code from the pod status and sets:

- the condition `SandboxEnforcementNotProven=True`, reason `NoRefusal`;
- one Warning Event `EnforcementNotProven` when the condition becomes True.

The message names the KubeArmorPolicy, the lists without a proof and KubeArmor.
It says what to check: is the KubeArmor pod on this node Ready?

This is a hold, like `SandboxFenceNotReady`. It is not a failure of the agent. The
exit code must not reach the two paths that end a Loop: the malformed claim
(`failClosedTerminatedClaim`) and the count of sandbox failures
(`applySandboxFailure`).

**A pod that is deleted during the proof.** The runner stops, starts nothing, and ends
with exit code 0 and without a message. This is not a finished phase, because an
empty message is not a valid claim. While the pod is being deleted, the operator
decides nothing from it: the Loop does not advance and does not fail, there is no
Warning Event, and the condition does not become True because of it. The next pod does
its own proof. The rules of T-183 for each deleted sandbox pod stay: a valid claim
still counts, one Normal Event names the deleted pod, and the Loop fails if the pod is
still there 5 minutes after its deletion time. A pod that is not being deleted and ends
with exit code 0 and no claim still fails the Loop.

The condition becomes False in these cases:

- the runner has its proof (`Proven`). The operator sees this in one of two ways: the
  container wrote a valid phase claim, or it has run for longer than the limit plus
  30 s;
- the pod is gone or replaced (`PodGone`);
- the policy no longer has the lists that the pod must prove (`PolicyChanged`);
- the Loop is paused or has ended (`SandboxStopped`).

The operator takes the limit from the flag of the pod, not from its own flag. The two
can differ after somebody changes the operator flag. The 30 s are a margin: the runner
starts its clock a little later than the kubelet records the start.

A container that has run for a shorter time, without a claim, is no decision. The
condition stays as it is.

**An evicted pod.** The kubelet never starts a container of a Failed pod again, for example
after an eviction. So the operator deletes the Sandbox when all three are true: the pod phase
is Failed, the last end of the agent container has the exit code of "no proof", and there is no
valid claim. The next pod does its own proof. No harness ran, so this counts no attempt.

An eviction can also come while the kubelet waits before the next start. After some restarts
that wait (up to 5 minutes) is longer than the proof (2 minutes). The kubelet then writes a new end for the container: exit code 137, reason `ContainerStatusUnknown`. The
code of "no proof" stands only in the state before it. The operator looks past that new end.
We saw this status in three of three real evictions on kind with kubelet v1.34.0
(`.samples/t177/kubelet-status-2.txt`).

One Warning Event `HeldSandboxReplaced` for each replaced pod gives the reason and the message of
the kubelet, so that a fault of the node is not hidden behind "no proof". The operator replaces
only a pod that is at least one minute old. So there is at most one replacement per minute.

**Budget and stall.** The wait counts as active time for `spec.budget.maxWallClock`
(`internal/controller/loop_p2d_budget.go:174-190`). `SandboxFenceNotReady` does the
same today. So with `onExceeded: Fail` a held Loop can end as Failed, with reason
`BudgetExceeded`. With `Pause` it pauses. In both cases the message must also name the
missing proof and KubeArmor, when `SandboxEnforcementNotProven` is True at that time.
The stall count does not change, because it counts finished iterations and a held Loop
finishes none.

**Restart delay.** The kubelet waits before each new start: 10 s, then twice as long
each time, up to 5 minutes. These are its defaults. If the runner is trying when
KubeArmor comes back, the Loop goes on with the first refusals. If the kubelet is
waiting, the Loop can wait up to 5 minutes more, plus the delay of the new container.

### 4. When there is nothing to prove

The operator leaves the flag and the two files out when KubeArmor will refuse
nothing:

- learn mode (every policy of the Loop is `auditOnly`);
- `--allow-unenforced`;
- a Block policy without an `exec` list and without a `files` list, such as
  `default-deny.yaml` and `go-toolchain.yaml`;
- an agent image that is not a runner. It runs `sleep infinity` and no harness.

With one list, the flag names only that list.

### 5. When a list covers the proof path

If a user's list allows `/coxswain-proof/…`, the try is never refused. The
operator can see this before the pod starts. It holds the sandbox and sets
`SandboxEnforcementNotProven=True` with reason `ProofPathAllowed`. The message
names the policy and the entry. The hold ends when the entry is gone.

We chose a hold and not a second path. The operator reserves this directory, so no
policy needs an entry for it. If the operator misses a form of
entry that covers the path, the runner gets no refusal and the Loop is held by
section 3.

### 6. When the policy changes while a pod exists

The flag is part of the pod. agent-sandbox v1.0.4 does not change a running pod
when the template changes (`reconcileExistingPod`). Two cases follow:

- **The lists went away**, but the pod still asks for a proof. After a restart the
  runner would wait for a refusal that never comes. So when the runner reports
  "no proof" and the flag of the pod does not match the current lists, the operator
  deletes the Sandbox. The next reconcile creates it with the correct flag. No
  harness runs at that time, so no work is lost.
- **A list was added** while a pod runs. The running container gets the new rules
  late, as it does today. The proof of the new list applies from the next pod, which
  is the next phase at the latest. The same holds for a second list: the flag of the
  pod names only the first one, so a restart in the same pod proves only that one.
  This stays a known limit.

## Why the model or a repository cannot fake or skip it

- **Skip:** the flag is in the pod spec, which the operator writes. The agent has no
  Kubernetes credentials. The runner checks the flag before it reads any byte of
  the repository or of a model.
- **Fake:** the kernel gives the answer. The files are read-only mounts, and the
  root file system is read-only. A process of the agent cannot change their mode or
  replace them, also not for the next container of the same pod.
- **Left-over processes:** when the first process of a container ends, the kernel
  ends all others in it. No process of an earlier run is there during a new proof.
- **Environment:** `spec.agent.env` can set `LD_PRELOAD` or `PATH`. The runner is a
  static binary and uses absolute paths, so neither has an effect.
- **The exit code:** the runner does not pass on the exit code of a harness. If
  somebody could produce the "no proof" code, the result is a hold and not a start.
- **An old image:** a runner without the flag prints "flag provided but not defined"
  and ends with exit code 2 (`.samples/t172/old-runner-flag.txt`). It does not start
  the harness. An environment variable would be ignored by an old runner, so we use
  a flag.

**Restart, phases, harnesses.** The kubelet uses the same command after a restart,
so the proof runs again. Every phase has its own pod with the same command. All
six harness images start the harness through the runner. The proof uses system
calls of the runner and no shell, so it works for a harness without a shell.

## The experiment

54 containers on kind-ref, with the policies that the operator renders: the six
shipped samples, a short `exec` list, a `files` list, and both lists. The prototype
is a script and is not merged. The output is in `.samples/t172/kind`.

| Question | Result |
| --- | --- |
| Proof reached, no new entry in any policy | 54 of 54 containers |
| Forbidden start or open succeeded before the proof | in 54 of 54 containers |
| Forbidden start or open succeeded after the proof | 0 in 12,580 rounds of tries |
| Allowed program or file refused after the proof | 0 |
| Learn mode, no lists, no policy, covered path, wrong file mode | never a proof, as expected |

Because no allowed program was refused after the proof, the runner does not wait
any longer after the second refusal.

An earlier run had a limit of 8 s. 8 of its 32 containers had no proof when it
ended. Three of them had enforcing lists. The other five were the pods that can
never have a proof.

## One busy agent and other Loops on the node

We cannot say that one busy agent makes the delay longer. The run had ten probe
pods per phase on one node (`.samples/t172/kind/busy-summary.txt`):

| Phase | Smallest | Middle | Largest | KubeArmor records per second (middle, max) |
| --- | --- | --- | --- | --- |
| Quiet | 0.36 s | 0.83 s | 1.12 s | 0, 567 |
| One busy pod | 0.59 s | 0.97 s | 1.29 s | 268, 2272 |
| Six busy pods | 0.52 s | 1.42 s | 5.22 s | 1196, 5209 |

- With one busy pod there is no clear difference.
- With six busy pods, two of ten values are above 4 s. The second quiet phase did
  not run, so another cause is possible.
- The values near 31 s did not come back.

The second quiet phase did not run because the kernel killed KubeArmor for its
memory use, 12 times on the five kind nodes of the VM. The first kills came
while the six busy pods ran. The cause is not proven. T-173 measures it.

**What happens to a Loop that waits:** it waits up to 120 s, shows the condition,
and tries again after the restart delay. It uses no model tokens in that time, but its
wall-clock budget goes on (section 3). While KubeArmor is down on the node, a new Loop
is held. It starts after KubeArmor is back and refuses.

## The check is not noise

KubeArmor writes one record for each refusal of the check. The relay drops a record
only when all of these are true:

- the action is `Block`;
- the pod is the sandbox pod of a Loop;
- the resource is exactly `/coxswain-proof/exec` or `/coxswain-proof/file`. For a
  record of a start, the process name must also be `/coxswain-proof/exec`.

The relay drops it before it counts or saves anything. So it reaches neither the
audit count (`PolicyBlocked`) nor the learn summary nor `cox policy suggest`. In
learn mode the check does not run at all.

**This cannot hide a real refusal.** KubeArmor takes the path from the kernel, not
from the name that a program gives itself. In the experiment we started
`/usr/bin/nproc` with the false name `/coxswain-proof/exec`. Every record still
named `/usr/bin/nproc` (`.samples/t172/kind/totals.txt`). The agent can start or
open the proof files later, and that refusal is dropped too. It hides nothing: the
files hold only the pod name.

Three facts for the build:

- The relay remembers its last accepted line, to continue after a break (ADR-0016). A
  dropped record must still count as accepted there. Otherwise the relay can report
  a gap that does not exist.
- The relay must use the pod name, not the container name. In some records
  KubeArmor puts the container ID in the field for the container name.
- With a `files` list, the refused start can appear as a record of a file. The
  relay must accept both kinds for `/coxswain-proof/exec`.

At most a few refusals per container occur, which is below KubeArmor's limit of 10
alerts per second. So the check does not make KubeArmor drop alerts of the agent.

## Other options, and why not

1. **A fixed wait.** It is not a proof. The largest value that we knew grew from
   1.42 s to 30.96 s in one evening.
2. **A proof in an init container**, like `fence-wait`. Each container has its own
   delay, so this proves nothing for the agent container. It also does not run
   again when only the agent container restarts.
3. **The operator watches KubeArmor's log** and then lets the harness start. The log
   says that KubeArmor began to write rules, not that the kernel refuses. The gate
   would also need a new signal into the pod, and the relay can lose records.
4. **A wrapper program from the operator image** that proves and then starts the
   runner. It would work with old images. But the start of the runner by the wrapper
   needs an entry in the user's `exec` list, and the spec forbids that.
5. **The model proxy holds the first request** until enforcement is shown. The proxy
   is another pod and cannot see the agent container. A harness can also run
   commands before its first request.
6. **An extra Block rule for the proof file** in the KubeArmorPolicy. Its refusal
   proves that this one rule is loaded. It does not prove that the lists are loaded.

## Limits of this design

- **An eviction while a proof runs.** The kubelet stops the runner, so its last end is not the
  exit code of "no proof". This is so for the first proof and for each later one. The operator
  cannot tell this from an eviction during the work: in both cases the container ends with 137.
  It counts as a failed attempt, like any eviction. After three attempts the Loop fails.
- **A container that the kubelet lost.** `ContainerStatusUnknown` can also stand for a container
  that was running and that the kubelet could not find. If the end before it was "no proof", the
  operator replaces the pod and counts no attempt, although the harness may have run.
- **Only the start.** The proof does not see KubeArmor stop later, or lose its rules
  while the harness runs. T-173 measures what happens then.
- **A policy with both lists.** KubeArmor can refuse the start of the proof file
  because of the `files` list. In v1.7.5 the `exec` rules are written first, so that
  refusal also means that the `exec` rules are there. We read this order only for the
  BPF enforcer. Three pods with both lists (six containers) agree with it, which is
  few. So the kind run in row 2 below uses at least 10 new containers. A new KubeArmor
  version can change the order, so that run is repeated when we change the version.
- **Learn mode** has no proof, because nothing is refused. Its rules probably load with
  the same delay. Then a program that starts in the first moments is missing from the
  learn summary, and a suggested policy can be too short. We have not measured this.
  Build task 5 checks it. A fix would be a separate task.
- **Another security module** that refuses only these two files would look like a
  proof. We know of none in our setup.
- **`EPERM` for another reason.** If the kernel refuses each new process with `EPERM`
  for a reason other than KubeArmor, the runner takes that for a refusal of the `exec`
  list. `access()` checks only the file, so it does not show this.
- **More start time.** A Loop waits for the delay at each phase. In the experiment
  the first refusal came after 1.91 s (middle value).

## The proxy pods

The same delay exists for the proxy pods, because KubeArmor treats their containers
in the same way. It matters less there. A proxy runs only code of the operator. It
runs no command from a model and no file from a repository. Its network limit comes
from the NetworkPolicy, and `fence-wait` proves that limit before the proxy starts.
We did not measure whether somebody can use the delay through a request to a proxy.
This design does not change the proxy pods. The verify, deliver and memory Jobs have
no KubeArmorPolicy with these lists, so this question does not apply to them.

## How each criterion of the spec is met

| # | Criterion | How the design meets it | What shows it |
| --- | --- | --- | --- |
| 1 | No early command | The runner starts no harness before the proof | Kind: 20 new agent containers with the fast test model, and the same run on the build without the fix |
| 2 | The `files` list, and both lists | One proof per list | Runner spec: one of two lists proven, no start. Kind: one run with a `files` list, at least 10 new containers with both. There, after the proof, the first forbidden start and the first forbidden open outside `/coxswain-proof` are refused |
| 3 | Restart | Same command in the same pod | Kind: a restart after exit code 1, as in T-170 |
| 4 | Load | The proof waits as long as needed, up to the limit | Kind: 10 containers with busy CPUs, 10 with many records. Only on a cluster that devops names, with a guard that runs all the time |
| 5 | No proof, no start | Exit code, condition, one Event | Runner spec with a false clock. Envtest: before the limit no decision, after it the condition and one Event, no Failed Loop. Kind: a pod whose policy never applies, and no request in the log of the model proxy |
| 6 | A user's own lists | The proof path is outside every list, and the KubeArmorPolicy does not change | Spec: the rendered policy is the same as before. Experiment above |
| 7 | Nothing to refuse | No flag | Envtest for each of the three cases. Kind: `go-toolchain.yaml` |
| 8 | A list covers the path | Hold with `ProofPathAllowed` | Envtest: file entry, directory entry, `exec` entry, and the hold ends after an edit. Kind: a `files` list with `/coxswain-proof/` |
| 9 | The cost | The runner logs the time of the proof | Kind: smallest, middle and largest from the runs for 1 to 4 |
| 10 | Not noise | The relay drops the exact records | Relay spec with real records from the experiment, and with the false name. Kind: `blockedCount` stays 0 for an agent that does nothing forbidden, and counts one real refusal |
| 11 | The docs | Task 5 below | The PR of task 5 |

## What changes

| File | Change |
| --- | --- |
| `runner/cmd/main.go` | two flags; the proof is the first step |
| `runner/enforcement_proof.go` (new) | the proof, with its clock and its tries replaceable in specs |
| `internal/controller/loop_agent_pod.go` | the flags, the volume and the two mounts |
| `internal/controller/loop_enforcement_proof.go` (new) | which lists to prove; the covered path; the condition and the Event; the delete of an outdated Sandbox |
| `internal/controller/loop_controller.go` | `sandboxSuspendedByGate` holds for `ProofPathAllowed` |
| `internal/controller/loop_s4_phase.go` | the new exit code is a hold; clear the condition when the Loop stops |
| `internal/controller/loop_p2d_budget.go` | the budget message names the missing proof |
| `config/samples/policies/agent-*.yaml` | only a sample that fails the kind run of task 2 |
| `api/v1alpha1/loop_types.go` | the name of the condition |
| `cmd/main.go`, `cmd/loop_reconciler.go` | `--enforcement-proof-timeout`, default 120 s |
| `internal/alerts/alerts.go`, `internal/alerts/relay.go` | drop the records of the check |
| `docs/OPERATOR.md`, `docs/TROUBLESHOOTING.md`, `README.md`, release notes | the new behaviour |

- **CRD fields:** none. There is no new field in `spec` or `status`.
- **Condition:** `SandboxEnforcementNotProven`. Reasons for True: `NoRefusal`,
  `ProofPathAllowed`. Reasons for False: `Proven`, `PodGone`, `PolicyChanged`,
  `SandboxStopped`.
- **Images:** the operator, the runner, and all six harness images, because each
  contains the runner. No Dockerfile changes.
- **RBAC:** no new rule. The operator already reads the pod and deletes the Sandbox.

## Upgrade

- **A policy that works only because of the gap stops working.** Today the harness
  starts while the lists do not apply. So its first programs and files can succeed
  although no list allows them. With the proof they are refused. The experiment did
  not test this, because it started no harness.
  - A shipped sample may be affected. `agent-claude-code.yaml:16-18` says that the real
    binary `claude.exe` is not listed and that the Loop still Succeeded. The gap is a
    possible reason, but it is not proven.
  - The release that turns the proof on also contains the corrected samples. Each of
    the six finishes a phase with its real harness after the proof. If one cannot, the
    docs say which one and why.
  - A new entry in a sample needs its reason in the PR: the program that the harness
    starts, and the KubeArmor record that shows it.
  - The operator never adds an entry to a user's own policy. The release notes say what
    to look for: a harness that worked before is now refused, the record that names the
    program, and how to add it to the list.
- **A Loop with a running pod** keeps that pod, without the proof. Its next phase has
  a new pod with the proof. Until then the old gap stays, also after a restart of the
  container. The release notes say this.
- **A paused Loop** gets a new pod when it resumes, with the proof.
- **The operator and the images must be upgraded together.** With a new operator and
  an old harness image (`--agent-harness`), the runner ends with exit code 2 and the
  Loop fails. It is not a hold, because waiting does not help. The message names the
  image and the upgrade, and says that the image *can* be older than the operator.
  It cannot say more. A Go program that panics also ends with code 2. The text of the
  flag error goes only to the container log, and the operator does not read that log.
  We do not copy the log into the termination message
  (`FallbackToLogsOnError`), because the operator reads the phase claim there and the
  log can hold text from the model.
- **A new image with an old operator** works as before, because the flag is absent.
- **Going back** to an older operator removes the flag. New pods then have the old gap.

## Build tasks

Tasks 1 to 4 can merge one by one. Task 2 turns the proof on, so it merges last of
the four.

1. **Runner:** the two flags and the proof. Specs for each answer, one of two lists,
   the limit, and an unknown value of the flag. Nothing uses it yet.
2. **Operator, pod:** the flags, the files, the three cases without a proof, the
   covered path, and the outdated flag. Needs 1, 3 and 4. Before it merges, a kind run
   of its branch shows that each of the six sample policies finishes a phase with its
   real harness after the proof. The PR also corrects a sample that fails.
3. **Operator, status:** the exit code, the condition, the Event, the two paths that
   must not end the Loop, the budget message, and the message for an old image. One
   spec has a container that has run for the limit but not for the margin: no decision.
4. **Relay:** drop the records of the check, with real records as test data.
5. **Kind runs and docs:** criteria 1 to 10 on kind, the added start time, the check
   of learn mode, and the docs with the release notes. The load runs need a cluster and a guard from devops.

No release contains task 2 without the images of task 1.
