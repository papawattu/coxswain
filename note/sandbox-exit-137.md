# Sandbox agent container `exit 137` — the I284A and D154 kind-acceptance runs

**Status: DRAFT — no code changes.** Evidence-first: every causal claim cites an
evidence file + line (logs) or field (state files). Items **shown** by the
evidence are marked *shown*; items *not yet* explained are listed as
**open questions** or labelled **hypothesis**, and are never stated as causes.

> ## Build provenance (shown; corrected in review round 2, 6199702823)
>
> Each run deployed a build whose **record names the commit it was built
> from**, and the two runs used **different** same-day builds:
>
> - **I284A** — deployed `coxswain-controller:i284-2a73073`, recorded in the
>   run's own `evidence.txt:7-8` as "built from branch
>   fix/i284a-clone-netpol @ 2a73073". `2a73073` is the **final head of #560**
>   (the PR's `head.sha`), committed 2026-12-04T04:55:58Z, and is **identical
>   to the merged squash `9e0680d` on `internal/` and `cmd/`**
>   (`git diff --shortstat 2a73073 9e0680d -- internal cmd` → no output). The
>   I284A run ran the **merged** #560 operator code. Image created
>   2026-12-04T05:12:07Z.
> - **D154** — deployed `coxswain-controller:d154-p22`, recorded in the run's
>   own `README.md:11-13` as a build of `c18bad3` — the D154 **round-2 head**,
>   committed 2026-12-04T13:26:09Z, *earlier* than the final squash `886c2b3`
>   (which differs from `c18bad3` on `internal/`/`cmd/`: 4 files, §10). Image
>   created 2026-12-04T13:39:37Z.
>
> **Corrections (round 2):**
> - "2a73073 = round-2 head, not the final merged build" was **wrong**: it is
>   the final head of #560 and is identical to the squash on
>   `internal/`/`cmd/` — the I284A run ran the merged #560 operator code.
> - "the image was created after the commit, so it is a build of X" is a
>   **weak** inference (the retagged `bb7e2ab6` image predates all three of
>   its tags, §10). The stronger provenance evidence is: (a) the D154 pod's
>   init container ran imageID `sha256:ab89839366…` (`S:477-478`) = the
>   `docker image inspect` ID for `d154-p22`; and (b) the operator-log stack
>   frames match the claimed build — I284A's `loop_controller.go:909`/`:1134`
>   matches `2a73073` (= `9e0680d` on `internal/`/`cmd/`) and D154's
>   `:905`/`:1130` matches `c18bad3`/`886c2b3` — **not** `0f5b84b` (§10).
> - `main-0f5b84b` (the 12-03-tagged baseline) was only the D154 cluster's
>   **pre-run baseline** that the cluster was *restored to* afterwards
>   (`README.md:26-27`) — it was **not** deployed during either run.
>
> The runs still show the same exit-137 behaviour across two different
> builds, so the finding is robust across builds. Full per-image detail
> (file:line, digest, creation time, `git log -1`) is in §10.

## 1. Failure signature (shown)

The sandbox pod's **agent container** terminates with **exit 137** before the
operator reads a phase claim. `137 = 128 + 9` = a SIGKILL'd process.

Where the 137 is **shown** — in the **operator's F6 events** and (for D154
attempt 1) the containerd exit event, **not** in the saved pod snapshots
(they captured the pod before the kill, or belong to a later loop instance):

- **I284A** — the operator's F6 events
  `…terminated without a phase claim (reason Error, exit 137)`: `O:191`
  (attempt 1 of 3), `O:310` (attempt 2 of 3), `O:393` (`SandboxFailed`, after
  3 attempts). Here
  `O = .samples/i284a-kind-20261203/raw/operator-logs-coxswain-controller-manager-7c9d5977b4-tn8gn.log`.
- **D154** — the operator's F6 events `…(reason Error, exit 137)`: `O:295`
  (attempt 1 of 3), `O:385` (attempt 2 of 3), where
  `O = .samples/d154-p22-20261204/raw/operator-logs.txt`; **and** the
  containerd exit event `exit_status:137`:
  `.samples/d154-p22-20261204/raw/d154-containerd-1344-1349.log:16` (`CD:16`).
- **D154**'s evidence README records the same and states the **cause is
  unknown**: `.samples/d154-p22-20261204/README.md:39-51`
  ("The **cause of the exit 137 is unknown** … probably not D154-specific,
  but it is unexplained").

The saved pod snapshots **say nothing about the 137**: D154's
`S = …/raw/pod-loop-d154-p22-sandbox.json` was captured at **13:46:36Z**
(file mtime) — **before** the 13:47:00Z SIGKILL — with the agent still
`state.running` (`S:391`, startedAt `13:46:20Z`) and `lastState: {}`
(`S:372`) / `restartCount: 0` (`S:387`): the normal shape of a container that
had not yet terminated. I284A's `P` is the sandbox pod of a *later* loop
instance (§4.1, 06:19:02 line).

## 2. OOM — positively excluded only for D154 attempt 1

- **D154 attempt 1 (shown, positively excluded):** containerd shows the
  explicit stop → timeout → SIGKILL sequence of a controller-initiated
  deletion: `CD:11`-`CD:12` (13:46:30.163Z) `StopContainer … timeout 30 (s)`
  → `Stop container … with signal terminated`; `CD:15` (13:47:00.182Z)
  `Kill container` — exactly **+30s**; then `CD:16` `received exit event …
  exit_status:137`. A cgroup OOM kill would not carry a `StopContainer`/SIGTERM
  prelude and would not land exactly at the 30s stop timeout.
- **The other four kills (rests on timing; not shown):** each has a
  30-second (±1s) delete→137 gap — I284A `05:58:24→05:58:54` (`A:24` →
  `O:191`), `06:00:37→06:01:07` (`A:44` → `O:310`), `06:02:04→06:02:35`
  (`A:76` → `O:393`); D154 `13:47:10→13:47:41` (`A:199` → `O:385`) —
  consistent with SIGKILL at stop-timeout on deletion. For these the OOM
  exclusion rests on timing and on the absence of OOM evidence in the
  **captured** logs, and is **not shown**: the D154 kubelet/containerd
  excerpts are 57/20-line selections whose filter is not recorded (absence in
  an excerpt is not absence in the full log), and a kernel OOM kill is
  recorded in the **kernel** log, which was not captured in either run.

So: the 137 is **not shown** to be a host/cgroup OOM for any kill; for D154
attempt 1 it is **shown** to be a controller-initiated stop→timeout SIGKILL,
and for the others the same shape is inferred from timing.

## 3. What actually killed the pod (shown)

In **both** runs the sandbox pod's owner is the **`Sandbox` CR**
(agents.x-k8s.io), and the **agent-sandbox-controller** deletes the pod
**because `Sandbox.spec.OperatingMode == Suspended`** — a controller-initiated
deletion. That stops the agent container and SIGKILLs it at stop-timeout →
exit 137. The coxswain operator **never directly deletes the pod**; on these
paths it acts on the `Sandbox` CR — it writes `OperatingMode`, and on the F6
retry and the phase advance it deletes the `Sandbox` CR itself (`DeleteSandboxForRetry`,
`2a73073:internal/controller/loop_s4_phase.go:1769`, §6; `O:514`) — the pod
delete is the agent-sandbox-controller's.

- D154 `S` pod: `ownerReferences[0].kind: Sandbox` (`S:27`),
  `uid 516365bc…` (`S:29`); pod `uid b874995c…` (`S:33`).
- I284A saved pod `P = .samples/i284a-kind-20261203/raw/sandbox-pod-probed-d3e0edd8.yaml`
  (`i284-loop-sandbox` in `samples`): owned by the `Sandbox` CR
  `i284-loop-sandbox` (owner ref, `P:17`-`P:23`).

The agent-sandbox-controller's own log says so verbatim: `Deleting Pod because
.Spec.OperatingMode is Suspended` (§4.1, §5.1).

**Why the container ignored SIGTERM (30s before the SIGKILL):** the captured
agent command is `sh -c "sleep infinity"` as PID 1 — **shown for the later
instance `P`** (`P:29`-`P:32`); that the killed incarnation ran the same
command is **inferred from the same `spec.agent`** in the failed Loop
(`L:18`-`L:19`, the `spec.agent.image`), not shown directly. `sleep infinity`
as PID 1 ignores SIGTERM. For the D154 runner, why SIGTERM did not stop it is
**not shown** (only the D154 attempt-1 stop→+30s→kill sequence is shown,
§2/§5.3).

## 4. The I284A run (`kind-i284-accept`) — ended **Failed**

Where: `O = …` (2711 lines); `A = …` (98 lines); `L = loop.yaml` (the failed
Loop, uid `eefc5b4e`, `L:16`, captured 06:16:14Z); `CJ = clone-job.yaml`;
`P = sandbox-pod-probed-d3e0edd8.yaml`; `LP = loop-probed-d3e0edd8.yaml` (a
**later** Loop instance, uid `d3e0edd8`, `LP:8`/`LP:15`, created
06:18:48Z).
Loop `i284-loop` (namespace `samples`), repo
`http://gitea.samples.svc:3000/samples/gocli.git` (`L:33`; the probed Loop
shows the same, `LP:32`), ref `initial` (`L:32`).

### 4.1 Timeline (shown)

| t (UTC) | evidence | what happened |
|---------|----------|---------------|
| 05:53:25 | `O:24`, `O:25` | coxswain operator `ensured loop sandbox … operation: created`; `Created clone Job` `i284-loop-clone`. First `Reconciler error … the object has been modified` (`O:26`). |
| 05:53:37 | `A:14`, `O:41` | agent-sandbox-controller `Creating a new Pod` (incarnation 1); the coxswain operator writes the `Sandbox` (`O:41` `operation: updated`). |
| 05:53:37→05:58:24 | `A:14`→`A:24`; `O:42`–`O:166` | the sandbox pod **ran for ~5 minutes**, during which the operator judged the `Sandbox` `unchanged` 122 times. **Under the fail-closed gate (§4.3), a running incarnation means the gate was not holding — i.e. `baseCommit` was *set* at 05:53:37 — and the 05:58:24 `Suspended` delete with `CloneFailed` "baseCommit was never recorded" (`O:168`) means it was *empty* at 05:58:24: a set→empty reversal in the operator's view, the unexplained core (§8.2, §9.6).** |
| 05:58:24 | `A:24`; `O:167`, `O:168` | agent-sandbox-controller `Deleting Pod because .Spec.OperatingMode is Suspended` (incarnation 1); the operator writes the `Sandbox` (`O:167` `operation: updated`); coxswain emits the **clone-evidence-loss** `CloneFailed` event (`O:168`: "the clone Job … succeeded but its pod is gone and status.baseCommit was never recorded; delete the clone Job to re-run the clone"). |
| 05:58:54 | `O:191`; `A:31`–`A:33` | F6 **attempt 1** (`exit 137`, `claim is empty`) — 30s after the delete. F6 deletes the `Sandbox` CR; the agent-sandbox-controller then logs `sandbox resource not found` (`A:31`) and **`Refusing to delete pod: pod is owned by a different controller`** (`A:32`–`A:33`) — it will **not** delete the now-orphaned **sandbox** pod. |
| 05:59:06 | `O:247` | `Created clone Job` (re-creation 1 of 7). |
| 05:59:09 | `A:35` | agent-sandbox-controller `Creating a new Pod` (incarnation 2). |
| 06:00:37 | `A:44`; `O:291`, `O:293` | `Deleting Pod … Suspended` (incarnation 2); `CloneFailed` again (`O:291`); clone Job re-created (`O:293`). |
| 06:01:07 | `O:310`; `A:54`–`A:67` | F6 **attempt 2** (`exit 137`, `O:310`) — 30s after the delete. agent-sandbox-controller `Reconciler error … owned by Sandbox … not by sandbox` (`A:54`–`A:66`), then `Creating a new Pod` (incarnation 3, `A:67`). |
| 06:02:04 | `A:76`; `O:373`, `O:375` | `Deleting Pod … Suspended` (incarnation 3); `CloneFailed` again (`O:373`); clone Job re-created (`O:375`). |
| 06:02:35 | `O:393`; `A:85` | F6 **SandboxFailed** after 3 attempts (`O:393`) — 31s after the delete; `sandbox resource not found` (`A:85`). **The Loop is now `Failed`.** |
| 06:02:57→06:16:35 | `O:399`,`O:408`,`O:417`,`O:426`; `O:401`,`O:410`,`O:419`,`O:428` | the `CloneFailed` event keeps firing on later reconciles (the loop is terminal, but the evidence-loss check keeps failing). The clone Job is **deleted and re-created 7 times** (`Created clone Job` at `O:247`,`O:293`,`O:375`,`O:401`,`O:410`,`O:419`,`O:428`); **no log line shows who deletes it** (the operator's only Job-delete path is the drift path, `loop_clone_job.go:256-258`, and `Deleted drifted` count is 0). |
| 06:06:18→06:06:22 | `CJ:170`,`CJ:155`,`CJ:171`,`CJ:168` | the saved clone Job `CJ`: `startTime 06:06:18Z`, `completionTime 06:06:22Z`, `succeeded: 1`, `Complete: True` — one of the re-creations. (`ready: 0` (`CJ:169`) counts Ready pods — a completed Job always reports 0; it is **not** evidence the pod is gone. The pod-gone fact is the `CloneFailed` event text — the operator's own check, `O:168` et seq.) |
| 06:18:41 | `O:434`–`O:441` | the failed Loop (`eefc5b4e`) is **deleted**: `Deleting Loop: entering the B2-deleting early return` … finalizer removed. |
| 06:18:48 | `LP:8`,`LP:15`; `O:444`,`O:445` | a **new Loop instance** (`d3e0edd8`) is created; the operator ensures its sandbox and `Created clone Job` (`O:445`) — the second instance's own clone Job, **not** a re-creation of the failed loop's. |
| 06:19:02 | `A:90`; `P:9` | the new instance's **sandbox pod** (`P`, `i284-loop-sandbox`, agent container; **not** a clone pod) is created; the agent is healthy/`Running` (`P:203`–`P:205`, startedAt 06:19:03Z), `lastState: {}` (`P:189`), `restartCount: 0` (`P:201`). |

The same `Reconciler error … the object has been modified` (`O:26`) recurs
throughout the run (e.g. `O:172`, `O:446`). What conflicts with what is not
shown.

**Final state of the failed Loop (shown):** `L:108` `phase: Failed`;
`L:97`–`L:98` `Failed: True`; `L:91`–`L:92` `WorkspaceCloneFailed: False` (the
condition is *not* what failed the loop — F6/SandboxFailed is); `L:39`
`baseCommit: b4b202dc…` **is set** — yet the last `CloneFailed`
(`O:426`, 06:16:35Z, 21s **after** `L` was captured at 06:16:14Z) still says
"baseCommit was never recorded". That is the same set→empty reversal as
05:53:37→05:58:24 (§4.1), and it is the unexplained core.

### 4.2 Why the sandbox was `Suspended` — shown at the deletion seconds; the reversal is open

**Shown:** at each deletion second (05:58:24 `A:24`, 06:00:37 `A:44`,
06:02:04 `A:76`) the pod was deleted `because .Spec.OperatingMode is
Suspended`, and at 05:58:24 / 06:00:37 / 06:02:04 the coxswain operator
emitted the clone-evidence-loss `CloneFailed` event ("the clone Job …
succeeded but its pod is gone and status.baseCommit was never recorded",
`O:168`/`O:291`/`O:373`). Under the fail-closed gate (§4.3), that is
consistent with `baseCommit == ""` at those seconds.

**Not explained (open, §8.2/§9.6):** incarnation 1 ran 05:53:37→05:58:24
while the operator judged the `Sandbox` `unchanged` throughout
(`O:42`–`O:166`). Under the fail-closed gate, a *running* sandbox pod means
the gate was **not** holding — i.e. `baseCommit` was **set** at 05:53:37
(with no live clone pod) — and the code never clears `baseCommit` (single
write site, `loop_controller.go:3319`). Yet at 05:58:24 the operator's own
event says it was empty, and at 06:16:35 it said the same while the saved CR
shows it set. The set→empty reversal in the operator's view is the anomaly
these deletions expose; it is **not** explained by the saved evidence. (The
earlier narrative — "the clone-evidence-loss path held the sandbox while the
clone ran" — is contradicted by the 5-minute running incarnation.)

The I284A agent image is `alpine/git:v2.54.0` (`L:18-19`
`spec.agent.image`), and the captured agent command is
`sh -c "sleep infinity"` (`P:29`-`P:32`) — it **cannot write a phase claim**.
Every suspension that kills the pod therefore produces a `claim is empty`
termination, which F6 counts (the `exit 137` / `claim is empty` F6 events,
`O:191`/`O:310`/`O:393`).

### 4.3 The gate is fail-closed (shown, by code at `2a73073`)

`2a73073:internal/controller/loop_clone_job.go:473` `cloneGateSuspended`
returns `true` (→ hold `Suspended`) whenever **`status.baseCommit == ""`** —
the fail-closed hold (`:482`-`:483`, the `// baseCommit empty: hold
fail-closed` comment + `return true`). When `baseCommit` is already set it
holds only while a live clone pod still exists (`clonePodStillPresent`,
`:480`). The gate is called last in the sandbox-gate sequence at
`2a73073:internal/controller/loop_controller.go:3135`. The `CloneFailed`
evidence-loss event is raised from the clone-failure check at
`2a73073:internal/controller/loop_clone_job.go:291` (message literal; the
emitting `surfaceCloneFailed` is `:319`-`:325`).

(`2a73073` is the final head of #560, identical to the merged squash
`9e0680d` on `internal/`/`cmd/`, so these citations describe the deployed
operator code, §10.)

## 5. The D154 run (`kind-coxswain`) — ended **Succeeded** (recovered)

Where: `O = .samples/d154-p22-20261204/raw/operator-logs.txt` (697 lines; the
operator ran continuously — exactly one `Starting manager`, `O:3`,
13:45:22Z); `A = …` (the cited lines are all for the
`samples/loop-d154-p22-sandbox` Sandbox); `S = …` (captured 13:46:36Z,
**before** the first kill); `CD = …`; `RS = …`;
`K = raw/d154-kubelet-1344-1349.log` (57-line excerpt, selection not
recorded).
Loop `samples/loop-d154-p22` (uid `d60d6ad2`), repo `gocli` (in-cluster Gitea,
ref `initial`).

> **Unlike I284A, the D154 loop did NOT end `Failed`.** It hit the same two
> `exit 137` retries (13:47:00Z, 13:47:41Z); incarnation 4 (`A:226`,
> 13:47:41Z) then ran to completion — the phase advanced `Planning →
> Implementing` (`O:513`, 13:49:24Z) — the operator
> deleted the sandbox **for the phase advance** (`O:514`), incarnation 5
> (`A:264`, 13:49:26Z) handled the next phase, and the Loop reached
> `Succeeded` (`RS:138`) with `baseCommit` pinned (`RS:44`). The operator log
> runs continuously (one `Starting manager`, `O:3`); its last line
> (`O:697`, 13:52:24Z) matches the file mtime — it was **captured** at that
> point, after the memory-write audit (`O:695`), not killed mid-reconcile.

> **Log-scoping caveat (shown):** the D154 operator log also contains events
> for **residual** loops on the same cluster (24 lines for
> `i284a-kind/i284a-clone`, e.g. `O:99`, plus `f70-src`, `f70-fork`,
> `f53-hang`, `loop-fix-failing-test`, `f48b-mount`). The timeline below uses
> only `samples/loop-d154-p22` lines.

### 5.1 Timeline (shown)

| t (UTC) | evidence | what happened |
|---------|----------|---------------|
| 13:45:48 | `O:85`, `O:87` | coxswain operator `ensured loop sandbox … operation: created`; `Created clone Job` `loop-d154-p22-clone` (the only clone Job creation in the run). |
| 13:46:01 | `K:14` | kubelet: the first clone pod `loop-d154-p22-clone-8pjb2` observed. |
| 13:46:06 | `A:135` | agent-sandbox-controller `Creating a new Pod` (incarnation 1). |
| 13:46:10 | `A:142`; `K:19`–`K:21` | `Deleting Pod because .Spec.OperatingMode is Suspended` (incarnation 1); kubelet: a **new** clone pod `-sjf2r` appears the same second, failing volume attach with `context canceled` (consistent with being deleted mid-attach). |
| 13:46:13 | `A:152` | `Creating a new Pod` (incarnation 2) — **the pod the saved `S` snapshot is of** (`S:11` `creationTimestamp 13:46:13Z`). |
| 13:46:30 | `A:165`; `CD:11`–`CD:12`; `K:27`–`K:29` | `Deleting Pod … Suspended` (incarnation 2); containerd `StopContainer`/`Stop … signal terminated` (timeout 30s) for the agent container `b3e65d6a…` (same `containerID` as `S:369`); a **new** clone pod `-hwtkr` appears the same second (same `context canceled` attach). |
| 13:46:36 | `S` file mtime | the `S` snapshot is captured — incarnation 2 still running, **before** the kill. |
| 13:47:00 | `O:295`–`O:296`; `CD:15`–`CD:16` | F6 **attempt 1** (`exit 137`, `claim is empty`). containerd `Kill container` (`CD:15`) — exactly +30s after the `StopContainer` — then `received exit event … exit_status:137` (`CD:16`). |
| 13:47:01 | `A:189` | `Creating a new Pod` (incarnation 3, the F6 recreation). |
| 13:47:10 | `A:199`; `K:49` | `Deleting Pod … Suspended` (incarnation 3); a **new** clone pod `-xxqd5` appears the same second (same `context canceled` attach). |
| 13:47:41 | `O:385`–`O:386`; `A:226` | F6 **attempt 2** (`exit 137`, `claim is empty`) — 30s after the delete; `Creating a new Pod` (incarnation 4). |
| 13:49:24 | `O:513`, `O:514` | `phase advanced Planning -> Implementing` (`O:513`); `sandbox desired-phase annotation differs; deleting for phase advance` (`O:514`). |
| 13:49:26 | `A:264` | `Creating a new Pod` (incarnation 5) — the phase-advance recreation, **not** an operator restart. |
| 13:52:24 | `O:693`–`O:697` | last log lines; the memory-write audit event (`O:695`); file mtime matches (captured at this point). |

**Post-recovery (shown):** `RS:138` `phase: Succeeded`; `RS:44`
`baseCommit: 5886d44f…` (pinned).

Note on `S`: `S:13` `deletionTimestamp: 13:47:00Z` = the incarnation-2
deletion time (13:46:30Z, `A:165`) + the 30s grace period (`S:12`) — **not**
the F6 recreation. `S` was captured at 13:46:36Z, during the deletion, before
the 13:47:00Z SIGKILL.

### 5.2 Why the sandbox was `Suspended` — the clone-pod cycle (shown); the deleter (hypothesis)

**What D154 shows:** the sandbox was deleted `because .Spec.OperatingMode is
Suspended` three times (13:46:10 `A:142`, 13:46:30 `A:165`, 13:47:10
`A:199`), and each deletion second is when a **new** clone pod appears
(`-sjf2r` 13:46:10 `K:19`, `-hwtkr` 13:46:30 `K:27`, `-xxqd5` 13:47:10
`K:49`; the first clone pod `-8pjb2` at 13:46:01 `K:14`), with
`Created clone Job` exactly once (`O:87`). The later clone pods hit
`Error syncing pod … unmounted volumes=[workspace workspace-creds] …
context canceled` (`K:21`,`K:29`,`K:49`) — consistent with being deleted
mid-volume-attach. The D154 loop's own network dimension was satisfied by the
time of the first suspension: `O:82` (13:45:48Z) `NetworkEnforced=Unknown …
held Suspended (fail-closed)` → `O:184`-`O:185` (13:46:06Z) `NetworkEnforced=True`
(`CNIEnforced`) — 4s before the 13:46:10Z suspension. (The other
`NetworkEnforced` events in that window — e.g. `O:22`-`O:99` and
`O:178`-`O:202` — belong to the residual loops; the window contains both.)

**What D154 does not show:** any clone failure — `CloneFailed` count is 0
(positive control: 7 in I284A), and `RS` has no `WorkspaceCloneFailed`. The
clone-evidence-loss path (§7) was **not** active in D154.

**Hypothesis (not shown):** the cycle is consistent with `cleanupCloneJob`
deleting the clone pod — `2a73073:internal/controller/loop_clone_job.go:338-354`
(the pod, **not** the Job, is deleted; the comment at `:330`-`:337`: the gate
"holds the sandbox while ANY live labelled pod exists, so deleting a foreign
labelled pod is what makes that hold resolve"), called from `ensureCloneJob`
at `:196` once `baseCommit` is pinned — with the Job controller then
replacing the pod and the `clonePodStillPresent` hold (`:480`)
re-suspending the sandbox. That is the leading answer to "what deleted the
clone pods" (§8.3). It is **not** confirmed by the saved D154 evidence (no
log line records the pin or the clone-pod delete).

The agent is the `runner` binary — `S:39`-`S:40`
`command: ["/usr/local/bin/runner"]`, `S:370`
`image: ghcr.io/papawattu/coxswain-runner:p6-6eb74c2-…` — and incarnations
1–3 terminated without a claim → F6.

### 5.3 The kill, containerd (shown)

For the incarnation-2 agent container (`b3e65d6a…`, matching `S:369`):

- `CD:11`–`CD:12` (13:46:30.163Z): `StopContainer … timeout 30 (s)` →
  `Stop container … with signal terminated`.
- `CD:15` (13:47:00.182Z): `Kill container` — exactly +30s.
- `CD:16` (13:47:00Z): `received exit event … exit_status:137`.

This is the kubelet/containerd executing a **controller-initiated delete**
(Suspended): stop → SIGTERM ignored → SIGKILL at timeout. It is the only kill
in either run for which the mechanism is shown end-to-end, and it positively
excludes OOM for this kill (§2).

## 6. F6 recreate (shown, by design)

- `2a73073:internal/controller/loop_s4_phase.go:1654` `applySandboxFailure`
  is the infra-retry path. On a no-claim termination it emits the
  `SandboxRetry` event at `:1728` and logs "sandbox pod failed without a
  claim; recreating the sandbox" at `:1739`.
- The recreate is **bounded to 3 attempts**: I284A shows attempts 1, 2 then
  `SandboxFailed` (`O:191`/`O:310`/`O:393`); D154 shows attempts 1, 2 then a
  **recovered** incarnation (`O:295`/`O:385`).
- The claim read on a terminated agent returns **`claim is empty`** (the
  agent never wrote one) — the malformed/empty-claim path at
  `2a73073:internal/controller/loop_s4_phase.go:764`. A valid claim **wins**
  over a terminated agent under the F6 claim-wins check at
  `2a73073:internal/controller/loop_s4_phase.go:1137`-`:1142`; here there is
  no claim at all, so it does not win.
- F6's recreate **explicitly deletes the `Sandbox` CR** to force a fresh
  pod. It does **not** wait for the old (orphaned) pod to disappear before
  recreating — see §8.

## 7. The clone-evidence-loss path (shown in I284A; not active in D154)

- `status.baseCommit` is written only when the clone Job **and** its recorded
  `sha` are available — `2a73073:internal/controller/loop_controller.go:3319`
  (`loop.Status.BaseCommit = sha`). It is the single non-test write site, and
  is never cleared by operator code.
- The clone gate (§4.3) holds `Suspended` while `baseCommit == ""`.
- The **clone-evidence-loss** path fires when the clone Job is
  `Complete`/`Succeeded` but its **pod is gone** and `baseCommit` is unset.
  `surfaceCloneFailed`
  (`2a73073:internal/controller/loop_clone_job.go:319`-`:325`; the function
  ends before the `cleanupCloneJob` doc comment at `:326`-`:337`) **sets the
  `WorkspaceCloneFailed` condition (reason `CloneFailed`) and emits the
  `CloneFailed` event** (message literal at `:291`). It does **not** delete the Job —
  the code comment at `:67`-`:68`: the operator "keeps the failed Job in
  place (evidence) and never deletes it"; the event text instructs a human to
  "delete the clone Job to re-run the clone".
- **I284A:** this path is shown active (7 `CloneFailed` events,
  `O:168`,`O:291`,`O:373`,`O:399`,`O:408`,`O:417`,`O:426`). The saved `CJ`
  shows `succeeded: 1` / `Complete: True` (`CJ:171`/`CJ:168`). Yet the Job
  object was **deleted and re-created 7 times**
  (`O:247`,`O:293`,`O:375`,`O:401`,`O:410`,`O:419`,`O:428`) — no saved log
  line shows who deletes it (the operator's only Job-delete path is the drift
  path `loop_clone_job.go:256-258`; `Deleted drifted` count 0). The loop
  ended `Failed` (F6 exhausted).
- **D154:** **not active** — `CloneFailed` count 0, no `WorkspaceCloneFailed`
  in `RS`. `baseCommit` was pinned (`RS:44`) and the loop **recovered to
  `Succeeded`** (`RS:138`).

## 8. What the evidence does not explain

### 8.1 I284A: who deleted the clone Job (and its pods)?

The clone Job reaches `Complete`/`succeeded: 1`, its pod is already gone (the
`CloneFailed` event text — the operator's own check), `baseCommit` is not
recorded on the first pass, and the whole Job is deleted and re-created 7
more times.

Ruled out / not shown:

- **Not the operator's clone-evidence-loss path:** `surfaceCloneFailed` only
  sets a condition and an event; it never deletes the Job (§7).
- **Not the operator's drift path:** `Deleted drifted` count 0
  (`loop_clone_job.go:256-258` is the only Job-delete path).
- **Not *shown* to be the agent-sandbox-controller (not ruled out):** its
  post-F6 delete-related lines (`A:32`–`A:33`, `Refusing to delete pod: pod
  is owned by a different controller`) are about the orphaned **sandbox**
  pod (owned by the deleted `Sandbox` CR); the saved log shows no line of it
  deleting a clone pod — and that silence does not exclude it.
- **Not Job TTL:** the saved `CJ` spec has no `ttlSecondsAfterFinished`; and
  the 7 re-creations show the Job object did **not** persist.

**Leading hypothesis (both runs): the operator's own `cleanupCloneJob`.** It
runs when the first clone is no longer needed (e.g. `baseCommit` pinned),
deletes **any live clone-for-labelled pod**, and keeps the Job object
(`loop_clone_job.go:326`-`:337` doc comment at `2a73073`). It is **not** a
clone-failure path, so `CloneFailed` = 0 says nothing about it. For I284A:
if the operator's view had `baseCommit` set at 05:53:37 (the §4.1 gate
inference), `cleanupCloneJob` would delete the clone pod, which fits the
05:58:24 `CloneFailed` "its pod is gone" (`O:168`). For D154: its
`-sjf2r`/`-hwtkr`/`-xxqd5` clone pods died mid-attach (`K:21`/`K:29`/`K:49`) —
D154's clone Job was created once (`O:87`) and its pods were **replaced
under that one Job**, which is **not** the same behaviour as I284A's 7 Job
re-creations; `CloneFailed` 0 is consistent with a non-failure deleter (or
with the Job controller's own backoff, `backoffLimit` 3,
`loop_clone_job.go:69`/`:152`). No deleter is shown in either run's saved
logs.

**Still open:** what deleted the clone **Job object** 7 times in I284A?
(`cleanupCloneJob` keeps the Job; a node/eviction event, an external actor,
or a kubelet pod-GC is not shown in the saved logs.)

### 8.2 I284A: the baseCommit set→empty reversal (the unexplained core)

The gate's own logic implies the operator's view of `status.baseCommit` was
**set** at 05:53:37 (incarnation 1 created and kept running, `Sandbox` judged
`unchanged`, `A:14`, `O:42`–`O:166`) and **empty** at 05:58:24
(`Suspended` delete + `CloneFailed` "never recorded", `A:24`/`O:168`) — and
the same reversal at 06:16:35 (`O:426`) against the saved `L:39` (set; `L`
captured 06:16:14Z). The operator code never clears `baseCommit` (single
write site, `loop_controller.go:3319`). What made the view flip — a stale
cache read, an external writer, or something else — is **not shown**. (This
is the #572/#573 "stale baseCommit view / after-pin re-create" question.)

### 8.3 D154: who deleted the clone pods?

Shown: four distinct clone pods, each replaced the second a sandbox
incarnation was deleted for `Suspended` (§5.1); the later three died
mid-attach (`context canceled`). Hypothesis: the `cleanupCloneJob`
pod-delete cycle (§5.2). Not confirmed: no saved line records the
`baseCommit` pin, the clone-pod delete, or the replacement decision.

### 8.4 D154: what held the sandbox `Suspended` at each second?

The three D154 suspensions (13:46:10/13:46:30/13:47:10) coincide with the
clone-pod cycle (§5.1). The operator *does* log the network-gate state as
events for the D154 loop — `O:82` `NetworkEnforced=Unknown` (13:45:48Z) and
`O:184`-`O:185` `NetworkEnforced=True` (13:46:06Z) — so the network gate was
**released** before the first suspension. The other gate-hold reasons (model
proxy, D30 engine, clone gate, foreign/tool proxy pods) are **not** logged
per-gate as events in the saved log. What the operator was holding at each
second is therefore **not shown** for D154 — the clone-gate hypothesis
(§5.2) is the leading candidate, given the clone-pod cycle coincidence.

## 9. Open questions / owner questions

1. **Build provenance (§10).** I284A ran the merged #560 operator code
   (shown: `2a73073` = final head of #560, identical to `9e0680d` on
   `internal/`/`cmd/`). D154 ran the round-2 head `c18bad3`, which differs
   from the final squash `886c2b3` on `internal/`/`cmd/` (4 files). Residual:
   is D154 acceptance at the round-2 head (vs the final squash) sufficient?
   (The exit-137 finding is unaffected either way — it is gate/F6
   behaviour.)
2. **Clone-evidence-loss → terminal?** The I284A loop ended `Failed`
   (SandboxFailed, F6 exhausted) — *not* via the `WorkspaceCloneFailed`
   condition. Is a lost-clone-evidence state acceptable to surface only as
   F6/SandboxFailed, or should it be its own terminal/visible condition?
3. **F6 vs orphaned pod:** F6 deletes the `Sandbox` CR to recreate; the
   agent-sandbox-controller then **refuses** to clean the orphaned pod
   (`A:32`-`A:33`, `A:54`-`A:66`) and the next incarnation rides on the
   *previous* pod until the gate suspends it. Should F6 wait for the pod to
   be gone, or ask the agent-sandbox-controller to GC the orphan?
4. **The `exit 137` cause is a *consequence*, not a cause.** The 137 is the
   SIGKILL the deletion path applies to the agent container (shown for D154
   attempt 1, §2/§5.3; timing for the rest, §2). Fixing the *deletions*
   (Suspended-while-cloning; the I284A reversal, §8.2) is what fixes the 137.
5. **D154 incarnation mapping:** the saved `S` pod
   (`creationTimestamp 13:46:13Z`, captured 13:46:36Z) is incarnation 2 per
   the `A`/`S` timestamps; the README frames the captured pod as "the FIRST
   sandbox, the one later killed" (`README.md:45-46`). The kill of the
   saved `S` pod itself is resolved (`S:369` container
   `b3e65d6a` = the `CD:15`-`CD:16` kill at 13:47:00Z, §5.3); what stays
   best-effort is the incarnation **label** (`A`/`S` timestamps say
   incarnation 2, the README's "first sandbox" framing says incarnation 1)
   and the attribution of the first kill (13:46:30Z, `CD:11`-`CD:12`) to a
   saved pod, since the killed pod's JSON was not captured for it. (The D154
   agent-sandbox-controller log has no setup/Starting lines — a continuous
   stream from 01:09:30Z through the run, so no mid-run restart; the I284A
   A-log has exactly one pre-run `starting manager`, 05:47:56Z.)
6. **The I284A baseCommit set→empty reversal (§8.2)** — the unexplained core
   of the I284A run (the #572/#573 "stale baseCommit view / after-pin
   re-create" question).

## 10. Build provenance (shown by the runs' own records + the deployed code's stack frames)

### I284A run

- Deployed operator image: `coxswain-controller:i284-2a73073`.
  - `evidence.txt:7`-`8`: `operator: coxswain-controller:i284-2a73073 (built
    from branch fix/i284a-clone-netpol @ 2a73073)`.
  - `evidence.txt:41`: `### 3. operator (config/dev render, image
    i284-2a73073)`.
  - `evidence.txt:48`: `--memory-writer-image=coxswain-controller:i284-2a73073`.
- `docker image inspect coxswain-controller:i284-2a73073`: created
  `2026-12-04T05:12:07.88004081Z`, id
  `sha256:d3cbff319cca4a8bc9ce246b5c8b652d480020df05cb915e5e6f7d46768184d5`
  (RepoDigests empty — a local build, not a registry pull).
- Recorded source commit: `2a73073` (per `evidence.txt:8`).
  `git log -1`:
  ```
  $ git log -1 --format="%h  %cI  %s" 2a73073
  2a73073  2026-12-04T04:55:58+00:00  I284: gofmt the N1 proxy-Ready hold (lint)
  ```
- **`2a73073` is the final head of #560** (the PR's `head.sha`), merged as
  `9e0680d` ("I284 (D146 (a), part 1): the first clone runs in its own Job
  with its own NetworkPolicy (#560)", 2026-12-04T07:46:52Z).
  `git diff --shortstat 2a73073 9e0680d -- internal cmd` → **no output**: the
  deployed build **is** the merged #560 operator code. (An earlier draft
  called it "the round-2 head, not the final merged build" — wrong;
  retracted.)
- The image-creation time (05:12:07Z, after the 04:55:58Z commit) is
  consistent with a same-day build but is **weak evidence on its own** (the
  retagged `bb7e2ab6` image, §10 D154 baseline, predates all three of its
  tags). The stronger evidence:
  - **The operator log's stack frames match `2a73073` (= `9e0680d` on
    `internal/`/`cmd/`):** `O:194`–`O:200` (the `phase claim read failed;
    requeueing` stack) names `loop_s4_phase.go:764`
    (`advancePhaseFromClaim`), `loop_controller.go:909`
    (`s4ClaimAndVerifyJob`) and `loop_controller.go:1134` (`Reconcile`); at
    `2a73073` those lines are exactly those call sites. At `0f5b84b` they are
    unrelated code (`:905` a comment, `:909` an `errors.Is` check, `:1130` a
    comment, `:1134` a comment — `// terminal Job records the verdict …`,
    the J1c3 Judge block).

### D154 run

- Deployed operator image (during the run):
  `coxswain-controller:d154-p22`.
  - `README.md:11`-`13`: "Operator built from the PR branch at `c18bad3` (the
    round-2 head; the `d154-p22` image was created 13:39:37Z, after `c18bad3`
    was committed 13:26:09Z, so it is a build of `c18bad3`)".
  - `README.md:15`: `--memory-writer-image=coxswain-controller:d154-p22`.
  - `raw/pod-loop-d154-p22-sandbox.json:194` and `:238`: the
    `memory-copy-in` / `init-phase` init containers use
    `image: coxswain-controller:d154-p22`.
- `docker image inspect coxswain-controller:d154-p22`: created
  `2026-12-04T13:39:37.298138196Z`, id
  `sha256:ab89839366f449ee04148154b711bf330cded4dd842a863c541b933da2f651da`
  (RepoDigests empty — a local build).
- **The deployed pod ran that image:** `S:477`-`S:478` — the init container's
  `image: docker.io/library/coxswain-controller:d154-p22`,
  `imageID: sha256:ab89839366f449ee…` = the inspect id above.
- Recorded source commit: `c18bad3` (per `README.md:11`-`13`), `git log -1`:
  ```
  $ git log -1 --format="%h  %cI  %s" c18bad3
  c18bad3  2026-12-04T13:26:09+00:00  D154(a) review P3-3: stop d154InitBinary from leaking its temp build dir
  ```
- The D154 PR (#567) was merged to `main` as `886c2b3` ("D154 (a): shell-free
  sandbox init containers (operator-image binary) (#567)",
  2026-12-04T20:34:36Z). The deployed build (`c18bad3`) is **earlier** than
  that squash: `git diff --shortstat c18bad3 886c2b3 -- internal cmd` →
  `4 files changed, 103 insertions(+), 13 deletions(-)`.
- **The operator log's stack frames match `c18bad3` (and `886c2b3`; both have
  the same lines):** `O:299`–`O:305` (the `phase claim read failed;
  requeueing` stack) names `loop_s4_phase.go:764`
  (`advancePhaseFromClaim`), `loop_controller.go:905`
  (`s4ClaimAndVerifyJob`) and `loop_controller.go:1130` (`Reconcile`); at
  `c18bad3`/`886c2b3` those lines are exactly those call sites. At
  `0f5b84b` they are unrelated code.
- Pre-run baseline image (**not** deployed during the run):
  `coxswain-controller:main-0f5b84b`.
  - `README.md:26`-`27`: "The cluster was restored to
    `coxswain-controller:main-0f5b84b` (original image + args)" — the
    baseline the cluster was returned to **after** the run.
  - `docker image inspect coxswain-controller:main-0f5b84b`: created
    `2026-11-29T17:41:50.434622044Z`, id
    `sha256:bb7e2ab6f336a759824f3b629ae2cd4c384d3de03d8c00c3c4cc41f602eef4ec`.
  - `git log -1 0f5b84b`:
    ```
    $ git log -1 --format="%h  %cI  %s" 0f5b84b
    0f5b84b  2026-12-03T22:08:04+00:00  SA3: the hook layer (Hooks §1-§4) (#561)
    ```
  - Data-quality observation: the image id `bb7e2ab6f336…` is shared with the
    tags `i284-4c6806b` and `i286-43237f3` (the same 11-29 image), so the
    `main-0f5b84b` tag does not correspond to a 12-03 build — it is a retag
    of an earlier image. That is why "created after the commit" is treated as
    weak evidence throughout.

### What this section establishes (and does not)

- **Establishes:** the two runs deployed two different same-day builds.
  I284A's **is** the merged #560 operator code (shown: final head, identical
  `internal/`/`cmd/`, matching stack frames). D154's is the round-2 head
  `c18bad3` (shown: the runs' records, the pod's imageID, the stack frames),
  which differs from the final squash `886c2b3` on `internal/`/`cmd/`
  (4 files).
- **Does not establish:** that the D154 build is the final merged (squash)
  build of #567 (it is 4 files earlier on `internal/`/`cmd/`).
- **Retraction:** the earlier draft's claims that the images were "mislabeled"
  / the runs "not the reviewed builds", and that `2a73073` was "not the final
  merged build", were misreadings.

## 11. What the runs do and don't prove

**Do prove (shown):**

- The D154 attempt-1 `exit 137` is the SIGKILL of a **controller-initiated
  pod deletion** (`Sandbox.spec.OperatingMode == Suspended`,
  agent-sandbox-controller), shown end-to-end in containerd (stop → +30s →
  SIGKILL, `CD:11`–`CD:16`) — **not** a host/cgroup OOM.
- The other four kills each carry a 30s delete→137 gap consistent with the
  same mechanism; OOM is excluded for them by timing, not shown (§2).
- In I284A, the sandbox suspensions at 05:58:24 / 06:00:37 / 06:02:04
  coincide with the clone-evidence-loss `CloneFailed` event (baseCommit
  "never recorded" at those seconds) — and F6 recreate is bounded (3
  attempts), exhausted → Loop `Failed`.
- The behaviour **reproduces across two different builds** (the merged #560
  code and the D154 round-2 head).

**Do not prove / still open:**

- What deleted the clone Job and its pods in I284A (7 re-creations, no
  deleter shown) — §8.1.
- The I284A baseCommit set→empty reversal (the unexplained core) — §8.2.
- Who deleted the D154 clone pods (the `cleanupCloneJob` cycle is a
  hypothesis) — §8.3.
- What held the D154 sandbox `Suspended` at each second (the clone-gate
  hypothesis is leading, not shown) — §8.4.
- Whether the Suspended-while-cloning race is acceptable or a defect to fix
  (§9.4).
- Whether F6 should wait for the orphaned pod before recreating (§9.3).
- Whether D154 acceptance at the round-2 head `c18bad3` (vs the final squash
  `886c2b3`) is sufficient (§9.1).
