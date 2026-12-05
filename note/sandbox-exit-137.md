# Sandbox agent container `exit 137` — the I284A and D154 kind-acceptance runs

**Status: DRAFT — no code changes.** Evidence-first: every causal claim cites the
evidence file and line (logs) or field (state files). Items *shown* by the evidence
are marked **shown**; items *not* yet explained are listed as **open questions**,
never stated as a cause.

> ## Build provenance (shown; corrected per review 6199503948)
>
> Each run deployed a build whose **record names the commit it was built from**,
> and the two runs used **different** same-day builds:
>
> - **I284A** — deployed `coxswain-controller:i284-2a73073`, recorded in the run's
>   own `evidence.txt:7` as "built from branch fix/i284a-clone-netpol @ 2a73073" —
>   the I284A **round-2 head**, committed 2026-12-04T04:55:58Z. Image created
>   2026-12-04T05:12:07Z (after the commit).
> - **D154** — deployed `coxswain-controller:d154-p22`, recorded in the run's own
>   `README.md:11-13` as a build of `c18bad3` — the D154 **round-2 head**,
>   committed 2026-12-04T13:26:09Z. Image created 2026-12-04T13:39:37Z (after the
>   commit).
>
> **Correction:** an earlier draft of this note claimed the images were
> "mislabeled" and the runs "not the reviewed builds"; that was a **misreading**
> of the saved records and is **retracted**. `main-0f5b84b` (a 12-03 tag) was only
> the D154 cluster's **pre-run baseline** the cluster was *restored to* afterward
> (`README.md:22`) — it was **not** deployed during either run. The runs still
> show the same exit-137 behaviour across two different builds, so the finding is
> robust across builds.
>
> Full per-image detail (file:line, digest, creation time, `git log -1`) in §10.

## 1. The failure signature (shown)

The sandbox pod's **agent container** terminates with **exit 137** before the
operator ever reads a phase claim. `137 = 128 + 9` = a SIGKILL'd process.

Where the 137 is **shown** — note it is in the **operator's F6 events** and
(containerd) exit event, **not** in the saved pod snapshots (those captured the
agent mid-run, still `Running`):

- **I284A** — the operator's F6 events
  `…terminated without a phase claim (reason Error, exit 137)`:
  `O:191` (attempt 1 of 3), `O:310` (attempt 2 of 3), `O:393` (SandboxFailed,
  after 3 attempts), where `O = .samples/i284a-kind-20261203/raw/operator-logs-coxswain-controller-manager-7c9d5977b4-tn8gn.log`.
- **D154** — the operator's F6 events `…(reason Error, exit 137)`:
  `O:295` (attempt 1 of 3), `O:385` (attempt 2 of 3), where
  `O = .samples/d154-p22-20261204/raw/operator-logs.txt`; **and** the containerd
  exit event `exit_status:137`:
  `.samples/d154-p22-20261204/raw/d154-containerd-1344-1349.log:16`.
- **D154**'s evidence README records the same and states the **cause is unknown**:
  `.samples/d154-p22-20261204/README.md:39-48`.

The saved pod snapshots show the kubelet's **normal** termination shape for a
killed container — `lastState: {}` and `restartCount: 0` — which is *not* the
`reason: OOMKilled` shape the kubelet uses for a cgroup OOM:

- D154 saved pod `S = .samples/d154-p22-20261204/raw/pod-loop-d154-p22-sandbox.json`:
  `lastState: {}` (`S:372`), `restartCount: 0` (`S:387`). At capture the agent was
  still `state.running` (`S:391`, startedAt `13:46:20Z`).

## 2. OOM is excluded (shown)

There is **no** host-kernel OOM or memory-pressure evidence in either run's
window:

- I284A `.samples/i284a-kind-20261203/raw/kind-i284-kubelet-1345-1350.log`: no
  `memory.events` / `oom` / `Killed process` lines.
- D154 `.samples/d154-p22-20261204/raw/d154-kubelet-1344-1349.log` and
  `raw/d154-containerd-1344-1349.log`: no `oom` / `Killed process` lines (the only
  signal is the explicit `Stop`→`Kill` sequence, §5.3).

So the 137 is **not** a host or cgroup OOM. It is a SIGKILL delivered as part of a
**controller-initiated pod deletion** (below).

## 3. What actually killed the pod (shown)

In **both** runs the sandbox pod's owner is the **`Sandbox` CR** (agents.x-k8s.io),
and the **agent-sandbox-controller** deletes the pod **because
`Sandbox.spec.OperatingMode == Suspended`** — a controller-initiated delete, which
SIGKILLs the agent container → exit 137. The coxswain operator **never deletes the
pod directly**; it only writes `OperatingMode` on the `Sandbox` CR.

- D154 `S` pod: `ownerReferences[0].kind: Sandbox`, `uid 516365bc…` (`S:29`); pod
  `uid b874995c…` (`S:33`).
- I284A saved pod `P = .samples/i284a-kind-20261203/raw/sandbox-pod-probed-d3e0edd8.yaml`:
  owned by the `Sandbox` CR (the captured J2 pod).

The agent-sandbox-controller's own log says so verbatim:
`Deleting Pod because .Spec.OperatingMode is Suspended` (§4.1, §5.1).

**Why the pod is SIGKILL'd (not gracefully stopped):** the agent container is the
pod's main container; when the controller deletes the pod, kubelet/containerd stop
the container and, on timeout, SIGKILL it → exit 137.

## 4. The I284A run (`kind-i284-accept`) — ended **Failed**

Where: `O = .samples/i284a-kind-20261203/raw/operator-logs-coxswain-controller-manager-7c9d5977b4-tn8gn.log`
(2711 lines); `A = .samples/i284a-kind-20261203/raw/agent-sandbox-controller-logs-20261204T1400Z.log`
(98 lines); `L = .samples/i284a-kind-20261203/raw/loop.yaml`;
`CJ = .samples/i284a-kind-20261203/raw/clone-job.yaml`;
`P = .samples/i284a-kind-20261203/raw/sandbox-pod-probed-d3e0edd8.yaml`.
Loop `i284-loop`, repo `coxswain-i284a` (in-cluster Gitea, ref `initial`).

### 4.1 Timeline (shown)

| t (UTC) | evidence | what happened |
|---------|----------|---------------|
| 05:53:25 | `O:24`, `O:25` | coxswain operator `ensured loop sandbox … operation: created`; `Created clone Job` `i284-loop-clone`. First `Reconciler error … the object has been modified` (`O:26`). |
| 05:53:37 | `A:14` | agent-sandbox-controller `Creating a new Pod` (cycle 1). |
| 05:53:37→05:58:24 | `O:41`, `O:167`, `O:252`, `O:290`, `O:297`, `O:372` | the coxswain operator re-writes the `Sandbox` (`ensured loop sandbox … operation: updated`) while the clone gate holds it — i.e. `OperatingMode` stays `Suspended` (the gate is fail-closed, §4.3). |
| 05:58:24 | `A:24`; `O:168` | agent-sandbox-controller `Deleting Pod because .Spec.OperatingMode is Suspended` (cycle 1). coxswain emits the **clone-evidence-loss** `CloneFailed` event (`O:168`, "the clone Job … succeeded but its pod is gone and status.baseCommit was never recorded; delete the clone Job to re-run the clone"). |
| 05:58:54 | `O:191`; `A:31`–`A:33` | F6 **attempt 1** (`exit 137`, `claim is empty`). F6 deletes the `Sandbox` CR; the agent-sandbox-controller then logs `sandbox resource not found` (`A:31`) and **`Refusing to delete pod: pod is owned by a different controller`** (`A:32`–`A:33`) — it will **not** delete the now-orphaned pod. |
| 05:59:09 | `A:35` | agent-sandbox-controller `Creating a new Pod` (cycle 2). |
| 06:00:37 | `A:44`; `O:291` | `Deleting Pod … Suspended` (cycle 2); `CloneFailed` again (`O:291`). |
| 06:01:07 | `O:310`; `A:54`–`A:66`; `A:67` | F6 **attempt 2** (`exit 137`, `O:310`). agent-sandbox-controller `Reconciler error … owned by Sandbox … not by sandbox` (`A:54`–`A:66`), then `Creating a new Pod` (cycle 3, `A:67`). |
| 06:02:04 | `A:76`; `O:373` | `Deleting Pod … Suspended` (cycle 3); `CloneFailed` again (`O:373`). |
| 06:02:35 | `O:393`; `A:85` | F6 **SandboxFailed** after 3 attempts (`O:393`); `sandbox resource not found` (`A:85`). **The Loop is now `Failed`.** |
| 06:02:57→06:16:35 | `O:399`,`O:408`,`O:417`,`O:426` | the `CloneFailed` evidence-loss event keeps firing on subsequent reconciles (the loop is terminal, but the clone-evidence-loss path keeps deleting/re-creating the clone Job). |
| 06:19:02 | `A:90`; `P:9` | the clone Job's **final** re-run pod (`P`, the captured probed pod, `creationTimestamp 06:19:02Z`); the agent is healthy/`Running` (`P:203`–`P:205`), `lastState: {}` (`P:189`), `restartCount: 0` (`P:201`). |
| 06:06:18→06:06:22 | `CJ:170`,`CJ:155`,`CJ:171`,`CJ:168` | the saved clone Job `CJ`: `startTime 06:06:18Z`, `completionTime 06:06:22Z`, `succeeded: 1`, `Complete: True`, `ready: 0` — i.e. the Job **succeeded** but its pod is **gone** (`ready: 0`). |

The same `Reconciler error … the object has been modified` (`O:26`) recurs
throughout the run (e.g. `O:172`, `O:446`) — the clone-evidence-loss deletes
conflicting with the operator's own writes.

**Final state (shown):** `L:108` `phase: Failed`; `L:97`–`L:98` `Failed: True`;
`L:91`–`L:92` `WorkspaceCloneFailed: False` (the condition is *not* what failed the
loop — F6/SandboxFailed is); `L:39` `baseCommit: b4b202dc…` **is set** (the clone
did eventually record it).

### 4.2 Why the sandbox was `Suspended` (shown)

The sandbox was held `Suspended` because the **clone gate** (`I284`) was active:
the in-cluster clone Job `i284-loop-clone` had succeeded (the in-cluster Gitea repo
is reachable — the external-repo F70/F55 gate condition does **not** apply here),
but its **pod was already gone** and `status.baseCommit` had not yet been recorded,
so `cloneGateSuspended` returned `true` and the operator wrote
`OperatingMode=Suspended`. The `CloneFailed` evidence-loss event (`O:168`, …)
confirms the clone-evidence-loss path was the active gate.

The I284A agent image is `alpine/git:v2.54.0` (`L` `spec.agent.image`). It **does
not write a phase claim** in this run — every suspension therefore produces a
`claim is empty` termination, which F6 counts (shown by the `exit 137` / `claim is
empty` F6 events, `O:191`/`O:310`/`O:393`).

### 4.3 The gate is fail-closed (shown, by code at `2a73073`)

`2a73073:internal/controller/loop_clone_job.go:473` `cloneGateSuspended` returns
`true` (→ hold `Suspended`) whenever **`status.baseCommit == ""`** — the fail-closed
hold (`:482`-`:483`, the `// baseCommit empty: hold fail-closed` comment + `return
true`). When `baseCommit` is already set it holds only while a live clone pod still
exists (`clonePodStillPresent`, `:480`). The gate is called last in the
sandbox-gate sequence at
`2a73073:internal/controller/loop_controller.go:3135`. The `CloneFailed`
evidence-loss event is emitted by `surfaceCloneFailed` at
`2a73073:internal/controller/loop_clone_job.go:291`.

## 5. The D154 run (`kind-coxswain`) — ended **Succeeded** (recovered)

Where: `O = .samples/d154-p22-20261204/raw/operator-logs.txt`;
`A = .samples/d154-p22-20261204/raw/agent-sandbox-controller-logs-20261204T1405Z.log`;
`S = .samples/d154-p22-20261204/raw/pod-loop-d154-p22-sandbox.json`;
`CD = .samples/d154-p22-20261204/raw/d154-containerd-1344-1349.log`;
`RS = .samples/d154-p22-20261204/loop-status.yaml`.
Loop `loop-d154-p22`, repo `gocli` (in-cluster Gitea, ref `initial`).

> **Unlike I284A, the D154 loop did NOT end `Failed`.** It hit the same two
> `exit 137` retries, but the operator was then stopped/restarted (lab work) and
> the loop **recovered to `Succeeded`** — `RS:138` `phase: Succeeded`, `RS:44`
> `baseCommit: 5886d44f…` (set). The D154 operator log ends mid-reconcile
> (`O:693`–`O:697`, 13:52:24Z) — it was killed, not failed.

### 5.1 Timeline (shown)

| t (UTC) | evidence | what happened |
|---------|----------|---------------|
| 13:45:48 | `O:85`, `O:87` | coxswain operator `ensured loop sandbox … operation: created`; `Created clone Job` `loop-d154-p22-clone`. |
| 13:46:06 | `A:135` | agent-sandbox-controller `Creating a new Pod` (incarnation 1). |
| 13:46:10 | `A:142` | `Deleting Pod because .Spec.OperatingMode is Suspended` (incarnation 1). |
| 13:46:13 | `A:152` | `Creating a new Pod` (incarnation 2) — **this is the pod the saved `S` snapshot is of** (`S:11` `creationTimestamp 13:46:13Z`). |
| 13:46:30 | `A:165`; `CD:11`–`CD:12` | `Deleting Pod … Suspended` (incarnation 2); containerd `StopContainer`/`Stop … signal terminated` for the agent container `b3e65d6a…` (the same `containerID` as `S:369`). |
| 13:47:00 | `O:295`–`O:296`; `CD:15`–`CD:16`; `S:13` | F6 **attempt 1** (`exit 137`, `claim is empty`). containerd `Kill container` (`CD:15`) then `received exit event … exit_status:137` (`CD:16`). The `S` pod's `deletionTimestamp: 13:47:00Z` (`S:13`) matches this F6 recreation. |
| 13:47:01 | `A:189` | `Creating a new Pod` (incarnation 3, the F6 recreation). |
| 13:47:10 | `A:199` | `Deleting Pod … Suspended` (incarnation 3). |
| 13:47:41 | `O:385`–`O:386`; `A:226` | F6 **attempt 2** (`exit 137`, `claim is empty`); `Creating a new Pod` (incarnation 4). |
| 13:49:26 | `A:264` | `Creating a new Pod` (incarnation 5) — the operator had been restarted; the loop proceeds and reaches `Succeeded`. |

### 5.2 Why the sandbox was `Suspended` (shown)

Same mechanism as I284A: the clone gate held the sandbox `Suspended` while the
in-cluster clone Job ran (Gitea reachable, external-repo F70/F55 gate not
applicable). The operator held `OperatingMode=Suspended`, the
agent-sandbox-controller deleted the pod, and the agent (a `runner` binary, per
the D154 README) terminated without a claim → F6.

### 5.3 The kill, containerd (shown)

For the incarnation-2 agent container (`b3e65d6a…`, matching `S:369`):
- `CD:11`–`CD:12` (13:46:30): `StopContainer … timeout 30` → `Stop container … with signal terminated`.
- `CD:15` (13:47:00): `Kill container`.
- `CD:16` (13:47:00): `received exit event … exit_status:137`.

This is the kubelet/containerd executing a **controller-initiated delete**
(Suspended), not an OOM.

## 6. F6 recreate (shown, by design)

The F6 path (infra-failure retry) is doing exactly what it is designed to do:

- `2a73073:internal/controller/loop_s4_phase.go:1654` `applySandboxFailure` is the
  infra-retry path. On a no-claim termination it emits the `SandboxRetry` event at
  `:1728` and logs "sandbox pod failed without a claim; recreating the sandbox" at
  `:1739`.
- The recreate is **bounded to 3 attempts**: I284A shows attempts 1, 2 then
  `SandboxFailed` (`O:191`/`O:310`/`O:393`); D154 shows attempts 1, 2 before the
  operator was restarted (`O:295`/`O:385`).
- The claim read on a terminated agent returns **`claim is empty`** (the agent
  never wrote one) — the malformed/empty-claim path at
  `2a73073:internal/controller/loop_s4_phase.go:764`. An empty message is **not**
  a phase claim (ADR-0004: a valid phase claim outranks a terminated agent; here
  there is no claim at all).

F6's recreate **explicitly deletes the `Sandbox` CR** to force a fresh pod. It does
**not** wait for the old (orphaned) pod to disappear before recreating — see §8.

## 7. The clone-evidence-loss path (shown; both runs)

- `status.baseCommit` is written only when the clone Job **and** its recorded
  `sha` are available — `2a73073:internal/controller/loop_controller.go:3319`
  (`loop.Status.BaseCommit = sha`). It is the single non-test write site and is
  never cleared.
- The clone gate (`§4.3`) holds `Suspended` while `baseCommit == ""`.
- The **clone-evidence-loss** path fires when the clone Job is `Complete`/
  `Succeeded` but its **pod is gone** and `baseCommit` was never recorded: it
  **deletes the clone Job to re-run the clone** (the `CloneFailed` event,
  `O:168`/`O:291`/`O:373` in I284A; emitted by `surfaceCloneFailed` at
  `2a73073:internal/controller/loop_clone_job.go:291`).
- In I284A this path is active throughout and the saved clone Job `CJ` shows
  `succeeded: 1` / `Complete: True` / `ready: 0` (`CJ:171`/`CJ:168`/`CJ:169`) —
  the Job succeeded but its pod is gone. The loop ended `Failed` (F6 exhausted).
- In D154 the clone eventually recorded `baseCommit` (`RS:44`) and the loop
  **recovered to `Succeeded`** (`RS:138`).

## 8. Why the clone Job "succeeded but its pod is gone" — **open**

This is the one thing the evidence does **not** explain: the clone Job reaches
`Complete`/`succeeded: 1` but its pod is already deleted, so `baseCommit` is
never recorded on the first pass and the gate/evidence-loss path thrash.

Ruled out by the evidence:
- **Not Job TTL / `ttlSecondsAfterFinished`:** the Job object persists (it is
  re-read and re-evaluated on later reconciles — the `CloneFailed` events keep
  firing, `O:399`–`O:426`).
- **Not F6:** F6 deletes the **Sandbox** CR, not the clone Job or its pod.
- **Not a controller delete of the pod:** the agent-sandbox-controller
  `Refusing to delete pod: pod is owned by a different controller` (`A:32`–`A:33`)
  shows it did **not** delete the clone pod.

**Open:** what deleted the clone Job's pod between the Job succeeding and the
operator recording `baseCommit`? (A node/eviction event, a CNI/GC race, or a
kubelet pod-GC is not shown in the saved logs.) This is the item most likely to
have a real fix; it is **not** attributed to D154 or to the build (it reproduced
on two different builds).

## 9. Open questions / owner questions

1. **Build provenance (§10) — now shown.** The runs' own records name the
   deployed source commits: `i284-2a73073` → `2a73073` (I284A round-2 head),
   `d154-p22` → `c18bad3` (D154 round-2 head). Both are same-day builds of the
   round-2 head, **not** the final merged (squash) build (`9e0680d` for #560,
   `886c2b3` for #567). Residual: is acceptance at the round-2 head (vs the final
   squash) sufficient? (The exit-137 finding is unaffected either way — it is
   build-independent gate/F6 behaviour.)
2. **Clone-evidence-loss → terminal?** Is the clone-evidence-loss path (§7/§8)
   intended to drive the Loop to terminal `Failed` via F6 exhaustion (as I284A did),
   or should it retry indefinitely / surface a distinct `WorkspaceCloneFailed`?
   (In I284A the loop failed via F6/`SandboxFailed`, **not** via
   `WorkspaceCloneFailed`, which stayed `False`, `L:91`.)
3. **F6 vs orphaned pod:** should F6 wait for the orphaned sandbox pod to
   disappear before recreating? Today it deletes the `Sandbox` CR and recreates
   immediately; the old pod lingers (the agent-sandbox-controller refuses to
   delete it, `A:32`–`A:33`).
4. **The `exit 137` cause is a *consequence*, not a cause.** The 137 is shown to be
   the SIGKILL of a controller-initiated (Suspended) delete. The **root question**
   is *why the sandbox was held Suspended long enough for the agent to be killed
   before writing a claim* — i.e. the clone-gate hold (§4.2/§4.3) racing the
   agent's first claim write. Is that race acceptable, or should the gate not
   `Suspend` (delete) the pod while the clone is in progress?
5. **D154 incarnation mapping:** the saved `S` pod (`creationTimestamp 13:46:13Z`)
   is one of several incarnations; the exact per-incarnation kill attribution is
   not cleanly resolvable from the saved evidence (the agent controller restarted
   mid-run and re-listed). The README frames the captured pod as "the first
   sandbox, the one later killed" (`README.md:44`–`README.md:47`); treat the
   incarnation mapping as best-effort.

## 10. Build provenance (shown by the runs' own records)

The runs' own evidence records the deployed image and its source commit. Each is
verified below with the saved file + line, `docker image inspect` (digest +
creation time), and `git log -1` on the cited SHA. No image is called
"mislabeled"; where a tag's provenance is ambiguous (the D154 baseline
`main-0f5b84b`), that is stated as a data-quality observation.

### I284A run (`.samples/i284a-kind-20261203/`)

- Deployed operator image: `coxswain-controller:i284-2a73073`.
  - `evidence.txt:7-8`: `operator: coxswain-controller:i284-2a73073 (built from
    branch fix/i284a-clone-netpol @ 2a73073)`.
  - `evidence.txt:41`: `### 3. operator (config/dev render, image i284-2a73073)`.
  - `evidence.txt:48`: `--memory-writer-image=coxswain-controller:i284-2a73073`.
- `docker image inspect coxswain-controller:i284-2a73073`:
  created `2026-12-04T05:12:07.88004081Z`,
  id `sha256:d3cbff319cca4a8bc9ce246b5c8b652d480020df05cb915e5e6f7d46768184d5`
  (RepoDigests empty — a local build, not a registry pull).
- Recorded source commit: `2a73073` (per `evidence.txt:8`). `git log -1`:
  ```
  $ git log -1 --format="%h  %cI  %s" 2a73073
  2a73073  2026-12-04T04:55:58+00:00  I284: gofmt the N1 proxy-Ready hold (lint)
  $ git branch -r --contains 2a73073
    origin/fix/i284a-clone-netpol
  ```
  The image was created 05:12:07Z, after the 04:55:58Z commit — consistent with a
  same-day build of that commit.
- The I284A PR (#560) was merged to `main` as `9e0680d` ("I284 (D146 (a), part
  1): the first clone runs in its own Job with its own NetworkPolicy (#560)",
  2026-12-04T07:46:52Z). The deployed build (`2a73073`) is the round-2 head,
  earlier than that squash. This note's I284A code citations are pinned to
  `2a73073`, the deployed commit.

### D154 run (`.samples/d154-p22-20261204/`)

- Deployed operator image (during the run): `coxswain-controller:d154-p22`.
  - `README.md:11-13`: "Operator built from the PR branch at `c18bad3` (the
    round-2 head; the `d154-p22` image was created 13:39:37Z, after `c18bad3`
    was committed 13:26:09Z, so it is a build of `c18bad3`):
    `coxswain-controller:d154-p22`".
  - `README.md:15`: `--memory-writer-image=coxswain-controller:d154-p22`.
  - `raw/pod-loop-d154-p22-sandbox.json:194` and `:238`: the `memory-copy-in` /
    `init-phase` init containers use `image: coxswain-controller:d154-p22`.
- `docker image inspect coxswain-controller:d154-p22`:
  created `2026-12-04T13:39:37.298138196Z`,
  id `sha256:ab89839366f449ee04148154b711bf330cded4dd842a863c541b933da2f651da`
  (RepoDigests empty — a local build).
- Recorded source commit: `c18bad3` (per `README.md:11-13`, "the `d154-p22`
  image was created 13:39:37Z, after `c18bad3` was committed 13:26:09Z, so it
  is a build of `c18bad3`"), `git log -1`:
  ```
  $ git log -1 --format="%h  %cI  %s" c18bad3
  c18bad3  2026-12-04T13:26:09+00:00  D154(a) review P3-3: stop d154InitBinary from leaking its temp build dir
  ```
  The image was created 13:39:37Z, after the 13:26:09Z commit — consistent with a
  same-day build of that commit.
- The D154 PR (#567) was merged to `main` as `886c2b3` ("D154 (a): shell-free
  sandbox init containers (operator-image binary) (#567)"). The deployed build
  (`c18bad3`) is the round-2 head, earlier than that squash.
- Pre-run baseline image (**not** deployed during the run):
  `coxswain-controller:main-0f5b84b`.
  - `README.md:22`: "The cluster was restored to
    `coxswain-controller:main-0f5b84b` (original image + args)" — i.e. it was the
    baseline the cluster was returned to **after** the run.
  - `docker image inspect coxswain-controller:main-0f5b84b`:
    created `2026-11-29T17:41:50.434622044Z`,
    id `sha256:bb7e2ab6f336a759824f3b629ae2cd4c384d3de03d8c00c3c4cc41f602eef4ec`.
  - `git log -1 0f5b84b`:
    ```
    $ git log -1 --format="%h  %cI  %s" 0f5b84b
    0f5b84b  2026-12-03T22:08:04+00:00  SA3: the hook layer (Hooks §1-§4) (#561)
    ```
  - Data-quality observation: the image id `bb7e2ab6f336…` is shared with the
    tags `i284-4c6806b` and `i286-43237f3` (the same 11-29 image), so the
    `main-0f5b84b` tag does not correspond to a 12-03 build — it is a retag of an
    earlier image. Noted as a data-quality flag; it does not affect the finding,
    because `main-0f5b84b` was not the image deployed during either run.

### What this section establishes (and does not)

- **Establishes:** the two runs deployed two different, same-day builds — the
  I284A round-2 head (`2a73073`) and the D154 round-2 head (`c18bad3`) — and the
  runs' own records (`evidence.txt`, `README.md`) name those source commits.
- **Does not establish:** that either deployed build is the final merged (squash)
  build of its PR. Both runs ran at the round-2 head; the PRs were merged later
  (`9e0680d` for I284A/#560, `886c2b3` for D154/#567).
- **Retraction:** the earlier draft's claim that the images were "mislabeled" and
  the runs "not the reviewed builds" was a misreading (it attributed the D154
  pre-run baseline tag `main-0f5b84b` to the run, and misdated `2a73073`).

## 11. What the runs do and don't prove

**Do prove (shown):**
- The sandbox agent container's `exit 137` is the SIGKILL of a
  **controller-initiated pod deletion** triggered by
  `Sandbox.spec.OperatingMode == Suspended` (the agent-sandbox-controller), **not**
  a host/cgroup OOM.
- The sandbox was held `Suspended` by the **fail-closed clone gate** while the
  in-cluster clone Job ran and `baseCommit` was unrecorded.
- F6 recreate is bounded (3 attempts) and, in I284A, exhausted → Loop `Failed`.
- The **clone-evidence-loss** path (Job succeeded, pod gone, `baseCommit` unset)
  is active and deletes the clone Job to re-run the clone.
- The behaviour **reproduces across two different builds** (the I284A and D154
  round-2 heads).

**Do not prove / still open:**
- That the reviewed I284A / D154 builds pass their acceptance (build provenance,
  §10).
- What deleted the clone Job's pod between success and `baseCommit` recording (§8).
- Whether the Suspended-while-cloning race is acceptable or a defect to fix (§9.4).
- Whether F6 should wait for the orphaned pod before recreating (§9.3).
