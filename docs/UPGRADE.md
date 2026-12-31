# Upgrade notes

## The dogfood sample's fence was permissive before the deny-all fence (T-218, T-199)

A namespace created from the v0.3.10 or v0.3.11 `dogfood-homelab.yaml`
carries a `dogfood-fence` with four egress allow rules (DNS, the model
endpoint, the git host, the image registries). NetworkPolicies are additive
and an operator upgrade does not change an existing NetworkPolicy: those
namespaces keep the permissive fence after you upgrade, and their agent and
verify pods can reach those addresses directly, past the operator's proxies
and DNS forwarder. If you keep such a namespace, replace its
`dogfood-fence` with the deny-all fence of the current sample
(`podSelector: {}`, no ingress or egress rules), or delete the namespace.
The current sample ships the deny-all fence (T-218).

## The harness starts only after KubeArmor is proven to enforce the lists (ADR-0017, v0.3.12)

KubeArmor enforces the `exec` and `files` lists of an AgentPolicy on a new
container only after a delay: the lists did not hold for 0.22 to 30.96 s in
measurement, and the gap returns each time the agent container restarts. Before
this release a harness could run its first command inside that gap, so a program
the lists forbid could succeed once.

Now the runner proves enforcement before it starts the harness. When the agent
container starts, the runner starts programs the lists forbid
(`/coxswain-proof/exec`, and when the policy carries a `files` list also
`/coxswain-proof/file`) and waits for KubeArmor to refuse them. Only that refusal
lets the harness start. The proof window is the operator flag
`--enforcement-proof-timeout` (default 120 s).

If the refusal does not come, the runner exits with code 75: the Loop shows
`SandboxEnforcementNotProven=True` with a Warning event `EnforcementNotProven`,
and no harness runs. This is the expected behaviour, not a regression, and no
program you added caused it. The reason on the condition names the repair, and
neither repair is "add the program":

- `NoRefusal` - KubeArmor did not refuse the proof program: the node is not
  enforcing (KubeArmor down, or the BPF-LSM label missing), or the policy has not
  reached the node yet. The sandbox is not suspended for this reason - the pod
  stays, the kubelet starts the runner again, and it tries again. The Loop is
  held Suspended only when the D30 gate closes too (`PolicyEnforced=False
  reason=NodeNotEnforcing`). Bring the node back to enforcing.
- `ProofPathAllowed` - an exec or files list allows the proof path itself, so no
  refusal can ever come. The proof-path hold suspends the sandbox and the pod is
  absent. REMOVE the list entry that allows the proof path: KubeArmor never
  refuses an allowed path, so the proof can never succeed. Do not add
  `/coxswain-proof/` (or a prefix of it) to any list.

**A program the harness always started can now be refused instead.** This is the
upgrade's real risk, and its record is different: the proof succeeded and the
Loop runs, but a program the lists forbid - one the harness ran inside the old
gap where the lists did not hold - is now refused. The Loop does not get
`SandboxEnforcementNotProven` here. The record is the refusal itself:
`Permission denied` in the agent log, the `PolicyBlocked` condition, and the
KubeArmor record. A `blockedCount` of 0 does not show that nothing was refused
(T-206: the count is a lower bound, and 0 reads as no signal). Here, and only
here, adding the program is the repair - add it to the `exec` (or `files`) list
of the AgentPolicy the Loop references.

```bash
kubectl -n <ns> describe loop <loop>          # SandboxEnforcementNotProven (proof failed) or PolicyBlocked (program refused)
```

**A pod that was already running keeps the old behaviour until its next phase.**
The proof runs in the agent container, so a container that started under the old
operator keeps the gap until it starts again (the next phase or a restart). Only
containers started after the upgrade run the proof.

**Keep the operator and the runner images on the same release.** An older runner
may not know the proof flags; it exits with code 2. The Loop surfaces this, not
only the operator log: it ends as Failed, and the failure message names the
image - "the image <image> can be older than the operator: its runner may not
know the flag". Use an image of the same release as the operator.

Every release up to and including v0.3.11 has the gap; the proof ships in
v0.3.12.

## Loops are held when the KubeArmor posture does not enforce their lists (T-216)

KubeArmor has a posture for files and one for the network. With `audit` it only
records, and the `exec`, `files` and DNS lists of an AgentPolicy do not hold. The
operator used to report `PolicyEnforced=True` anyway, so a Loop could say its policy
was enforced while no list held. The network fence (NetworkPolicy) held.

Now the operator reads the posture that applies to the namespace of the Loop — the
cluster setting, and any annotation on the namespace — before it lets an enforcing
Loop run. When a list the policy carries would not hold, the Loop is held as
Suspended and `PolicyEnforced` is not True. The reason is `PostureNotBlocking` (the
posture is not `block`), `PostureUnknown` (the operator cannot read the setting), or
`NamespaceNotTracked` (the namespace is in the KubeArmor `untrackedNs` list). A Loop
in learn mode is not held, and with `--allow-unenforced` nothing changes.

**A cluster with the posture `audit` holds every enforcing Loop after the upgrade.**
Check the posture BEFORE you upgrade, with the same commands as the release notice:

```bash
kubectl -n kubearmor get cm kubearmor-config -o jsonpath='{.data.defaultFilePosture} {.data.defaultNetworkPosture}{"\n"}'
# must print: block block
```

Look also at the namespaces of your Loops: the annotation `kubearmor-file-posture`
or `kubearmor-network-posture` replaces the cluster setting. If the check prints
anything else or an error, pause your Loops, set both values to `block`, check again,
and resume them. If a namespace has one of the two posture annotations, set BOTH
to block, not only the annotated one: the unannotated posture is the one
KubeArmor can keep stale after a cluster change, so a Loop resumed there can say
Enforcing while a list does not hold (T-259, a known P2 defect of this release).
Do not only remove the annotations: KubeArmor can keep the old value
until its agent restarts, so set them to `block`.

```bash
kubectl -n kubearmor patch kubearmorconfig kubearmorconfig-default --type merge -p '{"spec":{"defaultFilePosture":"block","defaultNetworkPosture":"block"}}'
```

The operator needs one new right, `get` on `namespaces`, which the release install and
the Helm chart bring. Without it every enforcing Loop waits with `PostureUnknown` and
the message names the missing right; no Loop fails because of it.

## A restart of KubeArmor stops the agents on its node (T-212)

KubeArmor enforces the lists of an AgentPolicy. While it restarts, they do not
hold for the agents that run on its node. A restart can take only 2 to 3 seconds,
and until now the operator did not always see it: the agent went on.

Now the operator compares two start times. When KubeArmor on the node started
after the agent container, or in the same second, the operator stops the agent and
starts it again in a new pod. The operator also looks at once when a KubeArmor pod
changes. The Loop shows `PolicyEnforced=False`: with the reason
`NodeNotEnforcing` while KubeArmor is away, or `KubeArmorRestarted` when the
operator sees the restart only afterwards.

- **A planned restart of KubeArmor stops the running Loops too,** for example an
  upgrade or a changed memory limit. If you did not pause them first, each Loop
  does its current phase again. It uses no sandbox attempt, and the files in the
  workspace stay. But the phase uses tokens again, and the time counts for
  `spec.budget.maxWallClock`.
- **To avoid that,** pause the Loops first with `kubectl cox pause <loop>`. Resume
  them when all KubeArmor pods are Ready.
- **The upgrade of the operator can stop a Loop once.** This happens when KubeArmor
  restarted earlier under an agent that still runs.
- **A Loop in learn mode is stopped more often than before,** when it runs on the node
  of the restart. The start times are not compared for it. But the operator now looks
  at once when KubeArmor changes, and it stops the Loop when it sees KubeArmor away.
- With `--allow-unenforced` nothing changes.

## Pin the KubeArmor operator and set its memory limit (T-208)

Older install steps pinned only the KubeArmor agent. The operator came from the
tag `:stable`, so your cluster can have a memory limit of 600Mi for the agent,
or none. 600Mi is too low: two busy Loops got KubeArmor killed again and again,
and then the `exec`, `files` and DNS lists do not hold. See "The memory limit
of KubeArmor" in [OPERATOR.md](OPERATOR.md).

**Check** what you have:

```sh
kubectl -n kubearmor get pods -o custom-columns='POD:.metadata.name,IMAGE:.spec.containers[0].image,MEMORY:.spec.containers[0].resources.limits.memory'
```

Check the visibility too. The first command shows the setting of the cluster,
the second one the namespaces that have their own:

```sh
kubectl -n kubearmor get kubearmorconfig kubearmorconfig-default -o jsonpath='{.spec.defaultVisibility}{"\n"}'
kubectl get ns -o custom-columns='NAMESPACE:.metadata.name,VISIBILITY:.metadata.annotations.kubearmor-visibility'
```

Check the posture as well. With `audit` KubeArmor only records, and the lists do not
hold. An annotation on a namespace wins over the setting of the cluster:

```sh
kubectl -n kubearmor get kubearmorconfig kubearmorconfig-default -o jsonpath='{.spec.defaultFilePosture} {.spec.defaultNetworkPosture}{"\n"}'
kubectl get ns -o custom-columns='NAMESPACE:.metadata.name,FILE:.metadata.annotations.kubearmor-file-posture,NETWORK:.metadata.annotations.kubearmor-network-posture'
```

Nothing to do if no image has the tag `:stable` or `:latest`, each
`kubearmor-bpf-...` pod has `2Gi`, the cluster has the visibility `none` and the
posture `block block`, and each namespace that runs Loops has the visibility
`process,file,network` and no posture other than `block`. If a namespace has another
posture, set both annotations to `block`; do not remove them.

**Change it.** This restarts KubeArmor on every node, and the lists do not hold
in that time. So pause the Loops first.

1. Pause every running Loop: `kubectl cox pause <loop> -n <namespace>`.
2. Install the pinned operator. It needs karmor v1.4.9:
   `karmor install --operator-tag v1.7.8 --skip-deploy`.
3. Compare our configuration with yours:
   `kubectl diff -f config/kubearmor/kubearmorconfig.yaml`. It replaces your
   values. **It also turns KubeArmor visibility off for the cluster**
   (`defaultVisibility: none`). So first turn it on for each namespace that runs
   Loops:
   `kubectl annotate ns <namespace> kubearmor-visibility=process,file,network --overwrite`.
   Without the annotation the lists still hold, but learn mode records little or
   nothing, and the count of blocked actions (`PolicyBlocked`) is too low.
4. Apply it: `kubectl apply -f config/kubearmor/kubearmorconfig.yaml`.
5. Run the check again until every `kubearmor-bpf-...` pod is there with `2Gi`.
   Then wait one more minute: KubeArmor is Ready up to 30 seconds before the
   lists hold.
6. The new operator labels the nodes again. If a control-plane node is tainted,
   KubeArmor cannot run there, and the label holds every Loop
   (`PolicyEnforced=False`, `NodeNotEnforcing`). List the labelled nodes:
   `kubectl get nodes -l kubearmor.io/enforcer=bpf`. Remove the label from each
   node that has no `kubearmor-bpf-...` pod:
   `kubectl label node <node> kubearmor.io/enforcer-`.
   **Do this again after each restart of the KubeArmor operator,** also when its
   pod moves to another node. In our test the label was back after 7 seconds.
   Without a restart it stayed away.
7. Start the Loops again: `kubectl cox resume <loop> -n <namespace>`.

On kernel 6.1 a stop of the KubeArmor agent can hang and block the node until a
reboot (ADR-0007, F2). Change one cluster at a time, and not while you need it.

## The DNS forwarder answers only the names that a Loop needs (T-204)

Each Loop has a DNS forwarder for its sandbox and its verify Job. It used to answer every
name. A DNS name can carry data out of the cluster, so it now answers only the names of
the Loop's own proxies and of an in-cluster repository.

- **All other names are refused,** for the agent and for the checks of the verify Job. A
  check that looks up another in-cluster Service fails now.
- **A program can no longer look up a host of `spec.network` itself.** It must use the
  egress proxy, as `HTTPS_PROXY` tells it. The proxy looks up the host.
- **Refused lookups count** in `status.policy.blockedCount` and can set `PolicyBlocked`.
- **Use the forwarder image of the same release.** If you set `--dns-forwarder-image`
  yourself, change it too: an older image ignores the list and still answers every name.
  `install.yaml` and the Helm chart set it to the operator's image.
- **During the upgrade** the operator replaces the forwarder of each running Loop, so its
  DNS is away until the new pod is Ready, about 10 seconds in our test. The agent goes on
  in the same pod. If the operator cannot replace a forwarder, it
  stops the sandbox and the verify Job, and `DNSForwarderNotReady` says why.

## A hold for a wrong configuration stops the agent (T-191)

The operator holds a Loop while its configuration is wrong, for example when a
Secret is missing. The agent used to go on in such a hold, except for an invalid
policy. Now the operator stops it after one minute, and the time after that does
not count for `spec.budget.maxWallClock`. After the repair the phase starts
again. See "A hold for a wrong configuration" in [OPERATOR.md](OPERATOR.md).

- **Apply the new Loop CRD.** The operator keeps the times in a new field,
  `status.configurationHold`. With the old CRD the API server drops it, so the
  agent is not stopped after the minute.
- **To change a Secret of a running Loop,** pause the Loop first:
  `kubectl cox pause <loop>`.

## The operator's memory for learn summaries is limited (T-136)

Up to v0.3.10 the operator limited a Loop's learn summary to 20,000 records, but
not in bytes, and it kept one for every Loop. An agent that requests many very
long hosts could make the summary larger than the manager's memory limit. A
summary now holds at most 8 MiB, and all of them together at most 24 MiB. The
limits are in `docs/OPERATOR.md` under "Learn mode".

- **Upgrade the egress proxy image too.** The new proxy refuses hosts longer than
  253 bytes and cuts long values in its log. The limits in the operator also
  hold with an older proxy.
- **`GOMEMLIMIT`:** `install.yaml` and the Helm chart now set `GOMEMLIMIT=60MiB`
  on the manager. If you replace the chart's `manager.env` list, add it. If you
  raise the memory limit, raise it too.
- **Upgrade the `cox` CLI too.** An older CLI says "no audit records" for a Loop
  that got no room in the summary.

## A fork needs a checkpoint that Coxswain took (T-143)

A fork from a snapshot without the source Loop's label worked before. It is now
refused, with the reason `RestoreSourceUntrusted` on the `Restore` condition.
Checkpoints that Coxswain took have the label, so forks from them work as before.
See [TROUBLESHOOTING.md](TROUBLESHOOTING.md) for what to do.

## A shell command may run for 300 seconds by default (T-133)

The reference runner used to stop every shell command after 60 seconds. The
default is now **300 seconds**, and `spec.loop.shellTimeoutSeconds` (1 to 3600)
changes it for one Loop. When the limit ends a command, the agent is told so.

- **What you may notice:** a command that hangs now wastes up to 5 minutes, not
  1. For the old behaviour, set `shellTimeoutSeconds: 60` on the Loop.
- **Install the new CRDs before you use the field.** Without them, the API server
  does not know the field.
- **Upgrade the runner image too.** An older runner image ignores the field and
  keeps its fixed limit of 60 seconds.

## A new config error on an old sandbox pod gets its full 60 seconds (T-146)

When a sandbox container reports `CreateContainerConfigError`, the operator waits
60 seconds before it counts a failed attempt. This time now starts when the
operator first sees the error. It used to start when the pod was created, so an
error after a slow init container counted at once.

- **Apply the new Loop CRD.** The operator keeps the start time in two new fields,
  `status.agent.configErrorSince` and `status.agent.configErrorPodUID`. With the
  old CRD, the API server drops them, so the 60 seconds never end and the Loop
  waits instead of failing.
- **An error that is there during the upgrade** gets a new 60 seconds.

## Every pod Coxswain creates declares CPU and memory (T-129)

Some containers that the operator and the `cox` CLI create used to declare no
CPU or memory. A namespace whose ResourceQuota caps CPU or memory rejected
those pods, so a Loop there failed at its first clone, and `cox plan` and
`cox approve` could not read the plan. They now have these values:

| pod | container | requests | limits |
|---|---|---|---|
| clone Job | `clone` | cpu `100m`, memory `128Mi` | cpu `1`, memory `1Gi` |
| deliver Job | `clone-base`, `import-agent`, `push` | cpu `100m`, memory `128Mi` | cpu `1`, memory `1Gi` |
| memory-writer Job | `memory-write` | cpu `100m`, memory `128Mi` | cpu `1`, memory `1Gi` |
| sandbox | `init-phase`, `memory-copy-in` (init containers) | cpu `10m`, memory `32Mi` | cpu `500m`, memory `128Mi` |
| `cox` plan and memory pods | `peek` | cpu `10m`, memory `32Mi` | cpu `500m`, memory `128Mi` |

The clone and deliver values are the ones the verify Job's own clone of the
same repository already had. The sandbox init containers stay below the
agent's values, so the sandbox counts the same against a quota as before.

**What to do:** nothing in a namespace without a CPU or memory quota. With one,
upgrade the `cox` CLI as well as the operator. If you
removed those keys from a quota to let Loops run, you can put them back. The
values are fixed: no Loop field changes them.

## A failed check's output reaches the agent (T-119, after v0.3.10)

When a verify check fails and the Loop goes back to Implementing, the next
prompt now includes the check's command, its exit code and the end of its
output. When you upgrade the operator past v0.3.10, do both of these:

- **Apply the new Loop CRD.** The operator keeps the failure in a new field,
  `status.verify.lastCheckFailure`. With the old CRD, the API server drops the
  field, so the agent does not get the output.
- **Move `--memory-writer-image` to the new operator image.** `install.yaml` and
  the Helm chart already set it to the operator image. If you set the flag
  yourself, for example in the chart's `manager.args` value, change it in the
  same upgrade. An older image does not know the new
  `--verify-feedback` option, so the sandbox's init container fails. The operator
  passes that option only after a failed check, so the upgrade can look healthy
  at first.

## Verify Jobs may run for 30 minutes by default (T-90, v0.3.10)

A verify Job's deadline is now **1800 seconds** (was 900). A cold Go build and
test did not always fit in 15 minutes.

- **What you may notice:** a verify that can never finish takes longer to fail.
  The operator runs a verify at most 3 times when the infrastructure fails, so
  the worst case before `VerifyInfraFailed` is now **90 minutes** (was 45).
- **To change it:** set the manager flag `--verify-deadline-seconds`. It applies
  to every Loop. For the old behaviour, use `900`.

## Verify clones retry, and git's error is kept (T-93, v0.3.10)

The verify Job retries a short network failure when it fetches the repository.
If the fetch still fails, the events and the Loop's final `Failed` condition
include git's own message, after `git fetch stderr:`. The message is still there
after the pod is deleted. No action is needed.

## Verify scratch default raised from 1Gi to 8Gi (T-91)

`spec.verify.tmpSizeLimit` defaults to **8Gi** (was 1Gi). The 1Gi default
was sized for the shipped sample apps; two cold `go build` / `go test`
checks of a real Kubernetes-operator monorepo write ~1.7Gi of scratch each
(Go modules + build cache), and the pod-level ephemeral-storage eviction
budget is the MAX over the init containers' limits (KEP-753), so the 1Gi
default evicted the verify pod mid-check (the t23 eval failed the same way
with an explicit 4Gi override).

No migration is required:

- **Loops that set `spec.verify.tmpSizeLimit`** are unchanged (the field is
  immutable and wins over the default).
- **Loops that leave it unset** pick up the 8Gi default on their next verify
  Job (a new pin) — the operator never mutates a running Job.

Operational effect: a verify pod now REQUESTS 8Gi of node ephemeral
storage by default (request = limit = the scratch, so the scheduler
accounts for it and the pod is the one evicted when full). On a node with
less than 8Gi of allocatable `ephemeral-storage`, an unset-default verify
pod is unschedulable — recreate the Loop with a smaller
`spec.verify.tmpSizeLimit` (the field is immutable, so it cannot be added
to an existing Loop).

## Tool proxy NetworkPolicies created before D41d

Tool proxy NetworkPolicies created before PR #74 (D41d) carry no
`coxswain.io/tool-proxy-for` or `coxswain.io/tool` label. The operator does
not recreate them: `createOrUpdateNP` merges the labels into the live
object in place (`maps.Copy(np.Labels, desired.Labels)` in
`createOrUpdateNP`, `internal/controller/loop_controller.go`), so on the first reconcile
post-upgrade the **live** tool netpols are labelled in place and heal.

The leak is narrower than it looks: `cleanupStaleToolProxyNetpols`
(`internal/controller/loop_controller.go`) lists by the
`coxswain.io/tool-proxy-for` label, so a pre-D41d netpol for a tool that is
**still in the Loop's policy** is healed on the first reconcile (labelled in
place) and is no longer stale. Only netpols whose tool was **removed from
the policy before the upgrade** are never reconciled again (the ensure path
skips tools not in the effective policy, so their netpol is never
labelled) and they leak. This is a **one-time** issue: after the first
reconcile, every live tool netpol carries the label, and subsequent
removals are cleaned up correctly.

## The one-time fix

**Precondition:** the upgraded operator must have reconciled every Loop at
least once, so that every **live** tool netpol has been labelled in place
by `createOrUpdateNP` (`internal/controller/loop_controller.go`).
Verify this before running the delete:

```bash
# For each Loop in the namespace: confirm its live tool netpols carry the
# coxswain.io/tool-proxy-for label. A live tool netpol WITHOUT the label
# means the operator has not yet reconciled that Loop (or the tool was just
# added post-upgrade) — do NOT delete anything until every live tool netpol
# is labelled.
NS=<ns>
# NOTE: read each netpol's label by NAME, not from the first list's columns
# (a range over the names keeps the name paired with its own label). The
# jsonpath below escapes the dot in the label key: coxswain\.io.
kubectl -n $NS get networkpolicy \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' \
  | grep -E '\-tool\-.*\-netpol$' \
  | while IFS= read -r np; do
      loop=$(kubectl -n $NS get networkpolicy "$np" -o jsonpath='{.metadata.labels.coxswain\.io/tool-proxy-for}')
      tool=$(echo "$np" | sed 's/.*-tool-//; s/-netpol//')
      # Check if this tool is in the Loop's effective policy:
      in_policy=$(kubectl -n $NS get agentpolicy -o json 2>/dev/null | python3 -c "
import json,sys
data=json.load(sys.stdin)
found=False
for ap in data.get('items',[]):
  for t in ap.get('spec',{}).get('tools',[]):
    if t.get('name')=='$tool': found=True
print('yes' if found else 'no')
" 2>/dev/null || echo "unknown")
      if [ -z "$loop" ] && [ "$in_policy" = "yes" ]; then
        echo "  [WARN] $np: tool '$tool' is in the policy but the netpol is UNLABELLED — the operator has not reconciled this Loop yet. DO NOT run the delete until this is labelled."
      elif [ -z "$loop" ]; then
        echo "  [OK] $np: tool '$tool' is NOT in the policy (leaked, safe to delete)"
      else
        echo "  [OK] $np: labelled (loop=$loop)"
      fi
    done
```

**Do not run the delete until the precondition above passes** (every live
tool netpol is labelled; any unlabelled tool netpol is for a tool no
longer in the policy). If the precondition does not pass, trigger a
reconcile (e.g. `kubectl -n $NS get loop <loop> -o json | kubectl
apply -f -`) and re-check.

Delete the pre-D41d tool netpols for tools that are no longer in the
policy. A tool netpol is safe to delete **only if** its tool is absent from
the Loop's effective policy (the union of `spec.policyRefs[].spec.tools`):
deleting a **live** tool's netpol opens an egress hole — until the next
reconcile recreates it, no policy selects that tool proxy pod, which means
allow-all egress for it.

The command below lists every NetworkPolicy whose name matches the tool
netpol pattern (`-tool-…-netpol`; `derivedName`
(`internal/controller/loop_controller.go`) shortens near-63-char Loop
names with a hash, so match on the suffix, not the full Loop name) and, for
each, checks the `coxswain.io/tool-proxy-for` label. It prints the leaked
ones (unlabelled) and deletes them; it keeps the live ones (labelled by the
first post-upgrade reconcile) and skips non-tool netpols (wrong name
pattern).

```bash
NS=<ns>
K="kubectl -n $NS"
# List + classify every netpol in the namespace:
$K get networkpolicy \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.labels.coxswain\.io/tool-proxy-for}{"\n"}{end}' \
  | while IFS=$'\t' read -r np label; do
      case "$np" in
        *-tool-*-netpol)
          if [ -n "$label" ]; then
            echo "LIVE (labelled, kept): $np"
          else
            echo "LEAKED (unlabelled, would delete): $np"
          fi ;;
        *) echo "NOT A TOOL NETPOL (skipped): $np" ;;
      esac
    done
# To delete the leaked ones (review the list first):
$K get networkpolicy \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.labels.coxswain\.io/tool-proxy-for}{"\n"}{end}' \
  | while IFS=$'\t' read -r np label; do
      case "$np" in
        *-tool-*-netpol)
          [ -z "$label" ] && $K delete networkpolicy "$np" ;;
      esac
    done
# Verify (prints nothing when the leak is cleared):
$K get networkpolicy \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.labels.coxswain\.io/tool-proxy-for}{"\n"}{end}' \
  | while IFS=$'\t' read -r np label; do
      case "$np" in
        *-tool-*-netpol)
          [ -z "$label" ] && echo "LEAKED: $np" ;;
      esac
    done
```

**Why the operator's own cleanup doesn't just do this:**
`cleanupStaleToolProxyNetpols` lists by the
`coxswain.io/tool-proxy-for` label. A pre-D41d netpol for a removed tool has
no label, so the list never sees it, and it is never deleted. Manual
deletion is the one-time fix for netpols created before the label existed.

**Shown working on kind** (context `kind-coxswain-dev`, namespace
`i70-demo`, 2026-10-07): three netpols created — one unlabelled tool netpol
(the leak), one labelled tool netpol (live), one non-tool netpol. The list
command classified all three correctly (lived kept, leaked flagged, non-tool
skipped); the delete command removed only the leaked one; the verify
command printed nothing; the live and non-tool netpols were untouched.

A fresh install is unaffected (every tool netpol is created labelled from
the start).

## Upgrading from v0.1.2

The following changes landed after v0.1.2. Each entry says what changed and
what you must DO (or why there is nothing to do).

- **BREAKING (D76/D102): every namespace that runs Loops that name Secrets
  now needs the per-namespace `RoleBinding` and the per-Secret label, or its
  Loops hold with `SecretsUsable=False`.** The operator's ClusterRole has no
  `secrets` rule; a namespace is enabled by binding the shipped
  `coxswain-secret-reader` ClusterRole to the operator's ServiceAccount, and
  each named Secret must carry `coxswain.io/usable: "true"`. Enable each
  namespace and label each Secret:

  ```bash
  kubectl -n <namespace> create rolebinding coxswain-secret-reader \
    --clusterrole=coxswain-secret-reader \
    --serviceaccount=coxswain-system:coxswain-controller-manager
  kubectl -n <namespace> label secret <name> coxswain.io/usable=true
  ```

  (With a `dist/install.yaml` install the ClusterRole is rendered as
  `coxswain-coxswain-secret-reader` — the kustomize `namePrefix` doubles the
  prefix; use that name in `--clusterrole=` for such an install.) The full
  section below has the details and the `SecretsUsable` reasons.

- **Upgrade the `cox` CLI together with the operator.** Plan approval moved
  to a one-shot metadata annotation (D85): `cox approve` / `cox reject`
  patch the Loop's `coxswain.io/approve` / `coxswain.io/reject` annotation
  instead of the `loops/status` subresource, and the editor role's
  `loops/status` grant is now `get` only. An older CLI's approve and reject
  now fail for editor-bound users (they still write the status subresource,
  which the editor role no longer allows) — upgrade the CLI with the
  operator, not separately.

- **Behaviour change (F94): the verify canary's exit 44 is now a bounded
  infra retry, and a testless repo proceeds instead of holding.** Before
  F94, a canary exit 44 (unavailable) held the Loop in `Verifying` forever
  with a one-time `VerifyCanaryUnavailable` event and no decision. It is
  now a bounded infrastructure retry (`VerifyInfraRetry` events, three total
  runs) that ends `Failed` with reason `VerifyInfraFailed`. A repo that
  never had `*_test.go` (at the base or the verified commit) now proceeds
  to the acceptance checks with the condition
  `CanarySkipped=True / NoTestsInRepo` — the acceptance checks decide
  without the Go negative control — and a verified commit that REMOVED
  every test (the base had tests, the pin has none) now fails the Loop
  terminally with reason `TestsRemoved` instead of passing vacuously.
  Nothing to do at upgrade time; Loops mid-`Verifying` pick the new
  behaviour up on the next verify outcome read.

### The operator's ClusterRole gained a serviceaccounts rule

The ClusterRole now includes `serviceaccounts` (create, get, list, watch)
(F29, PR #199). A standard `kubectl apply -f dist/install.yaml` picks it up
automatically; there is nothing to do. If your RBAC is managed separately
(not via `install.yaml`), apply the new rule to your ClusterRole.

### New CRD: ClusterAgentPolicy (P6a)

The operator now **watches** `ClusterAgentPolicy` (a Loop's `spec.policyRefs`
entry may name one; #386). The watch is registered unconditionally at
startup, so the CRD must be installed **before the new manager starts** —
with the CRD missing, the manager cannot sync its cache and does not start.
Both shipped install paths install it: `helm upgrade` ships it under the
chart's `templates/crd/`, and `kubectl apply -f dist/install.yaml` includes
it. Bumping **only the image** over an old install that lacks the CRD will
not start the operator — apply the new CRD (or the full installer) first,
then the new image.

The operator's ClusterRole also gained `clusteragentpolicies`
(`get;list;watch`) (the operator only reads cluster policies, never writes
them). Same note as the `serviceaccounts` rule above: a standard installer
picks it up automatically; if your RBAC is managed separately (not via
`install.yaml`), apply the new rule to your ClusterRole.

### `spec.workspace.restoreFrom` is now immutable

`restoreFrom` is immutable (F35, PR #215). Changing it on an existing Loop
is now rejected by the API server; there is nothing to do. A different
rollback target is a fork, not a re-task of the same Loop.

### Two new manager flags

`--memory-storage-class` (P5a, PR #191) sets the StorageClass for the
per-(namespace, git-URL) memory PVC; empty is the cluster default.
`--memory-writer-image` (P5b, PR #182; D154 (a)) sets the operator's own
image — the image every operator-binary container runs (the memory-writer
Job, the verify-scan init and judge Job, and the sandbox's phase-init and
memory-copy-in init containers). It is REQUIRED: the operator refuses to
start without it (the operator image is the only one that carries those
binaries, and an empty value would otherwise wedge every sandbox's init
phase). `config/default`
(`config/manager/manager.yaml`) passes `--memory-writer-image`; if your
install is not `config/default`, set it (or the operator will not start). Set `--memory-storage-class` to a
ReadWriteMany-capable class if your cluster's default StorageClass does not
support ReadWriteMany.

### A third new manager flag: `--secret-opt-in`

`--secret-opt-in` (D76/D102) defaults to `true` (fail-closed): Loops whose
named Secrets are not opted in are held with `SecretsUsable=False` (see the
D76/D102 section below). `--secret-opt-in=false` is a dev/kind escape hatch
for a fresh cluster without the RoleBinding/labels — never for production.
Do not set it to false in a production install.

**For Helm installs:** the chart also emits `--memory-writer-image`
derived from `manager.image` (before `manager.args`), so if you put it in
`manager.args` as well it appears twice and the last occurrence wins. Set
`manager.image` instead, and leave it out of `manager.args` (see the note in
`dist/chart/values.yaml`). For `--memory-storage-class`, `hack/rwx-storage.sh`
installs a dynamic ReadWriteMany StorageClass (with `bindingMode: Immediate`,
so a memory PVC cannot sit unbound under `WaitForFirstConsumer`) on a cluster
whose default class is RWO-only — point `--memory-storage-class` at it.

### The agent NetworkPolicy is always created

The operator now always creates the `<loop>-agent-netpol` NetworkPolicy,
even when `spec.agent.endpointSecretRef` is empty and the policy has no
network allows (F42, PR #213). Before this change, such a Loop's agent ran
with no ingress or egress restrictions. After the upgrade, the agent netpol
carries deny-all ingress, and egress only to DNS plus the narrow set every
Loop gets: the model proxy (if the Loop has one), the egress proxy (for an
external repo's init clone), the repo host (for an in-cluster repo), and its
tool proxies.

The operator creates the netpol on the first reconcile after the upgrade,
before it touches the sandbox, so there is nothing to do. But it applies to
running pods at once: a Loop that is mid-implementation loses any network
access it had been relying on and can start failing straight away. If a Loop
needs a host, add it to the Loop's `AgentPolicy` network allows (or add the
tool to the policy) so the egress or tool proxy carries it. Terminal Loops
are unaffected.

### The sandbox waits for the egress proxy for the init clone

For a Loop whose workspace-init clone must traverse the egress proxy (an
external repo before the first clone), the sandbox is held `Suspended` until
the egress proxy pod is `Ready` (F55, PR #220). Before
this change, such a Loop could start before the proxy was ready and the
init clone would fail. On upgrade, such a Loop may briefly be held
`Suspended` if the proxy is not yet ready. There is nothing to do.

### A maxCost Loop holds when its usage reading is stale (D77)

A Loop with a `spec.budget.maxCostUsd` cap now **holds** when its usage
reading is stale (`BudgetReadingStale=True`, F44: consecutive proxy
usage-endpoint read failures past the threshold): the operator sets
`BudgetHold=True` (reason `StaleReading`) and **suspends the running sandbox**
— a maxCost cap cannot be enforced without a fresh reading, so the Loop
waits instead of running on uncapped. The proxy stays up (its read is the
release), and the hold **releases on its own** on the next fresh reading
(`BudgetHold=False` reason `ReadingFresh`, sandbox resumed) — no restart, no
manual resume. Loops with only `maxTokens` (or no budget cap) are **unchanged**:
stale readings are still surfaced (`BudgetReadingStale=True`, the
`UsageReadFailed` Event) but never hold.

There is nothing to do; the hold is automatic and self-releasing. If a held
Loop should not hold (e.g. the proxy is expected to be intermittently
unreachable), fix the proxy and its usage endpoint — see
`docs/TROUBLESHOOTING.md` (the `BudgetHold=True` / `StaleReading` entry).

### Memory PVC binding is now visible (P5a)

While a Loop's new memory PVC is unbound (the class is not ReadWriteMany,
or the provisioner has not created it yet), the Loop runs without memory —
no lessons are seeded and nothing is written back. A Warning Event
`MemoryPVCUnbound` (listable via `kubectl get events`) flags the binding
wait. The Event is not a one-shot (R39 I144): while the Loop runs and the PVC
stays unbound it re-announces every 5 minutes, because one Event is gone after
the cluster's `--event-ttl` (default 1h) while a class without ReadWriteMany
leaves the PVC unbound for much longer. The operator schedules a reconcile for
that window, so an otherwise idle Loop still repeats it. A paused or completed
(Succeeded or Failed) Loop is not warned about its memory PVC at all (a paused
Loop re-announces after it resumes, if the PVC is still unbound). The last
Event's time is recorded on the Loop with the
`coxswain.io/memory-pvc-unbound-notified` annotation (a pre-upgrade `true`
value there simply announces once and is rewritten). There is nothing to do
unless you want the seeding: point `--memory-storage-class` at a
ReadWriteMany-capable class (see the flag entry above).

### Memory lesson cap

The memory-writer Job keeps at most 100 lessons per memory PVC, evicting the
oldest by mtime after a successful write (F32, PR #233). An existing PVC with
more than 100 lessons is trimmed on the next memory-writer run that has at
least one eligible lesson, even if every eligible lesson is a duplicate (a
run with no eligible lessons performs no eviction). The memory
reader also now stops adding whole files at its 16 KiB section cap instead of
silently dropping the whole memory section past that size. There is nothing
to do.

### The verify Job checks get a read-only checkout and the Job a deadline

The verify Job's acceptance checks now mount the verified checkout
(`/verify`) **read-only**, each check container gets its **own** writable
`/tmp` scratch, and the Job carries `activeDeadlineSeconds: 900` (F53).
The read-only mount closes the gap where check-0 could rewrite a `*_test.go`
that check-1 compiles (ADR-0005 D19 said the checkout is read-only
unconditionally).

A check that wrote into the checkout now fails with `read-only file system`.
The writable places are the check's own `/tmp` (also `HOME`, `TMPDIR`,
`GOCACHE`, `GOPATH`, `XDG_CACHE_HOME`, and `PYTHONPYCACHEPREFIX`, which keeps
`python3 -m compileall .` working). The shipped samples moved their build
output off the tree (`go build -o /tmp/<name> ./...`); a check of your own
that emits a binary or a cache into the checkout needs the same treatment:
write under `/tmp`. A check that hangs is now bounded — the Job is killed at
the deadline and the Loop is retried (then fails with `VerifyInfraFailed`,
which names the deadline in the message) instead of staying in `Verifying`
for ever.

There is nothing to do for an existing Loop unless one of its checks writes
into the checkout.

### The operator's default images are digest-pinned (F65)

Three images the operator pulls at run time now carry a registry digest:
`--cni-probe-image` (`docker.io/library/python:3.13-alpine@sha256:bf12ecc0…`),
`--workspace-git-image` (`docker.io/alpine/git:v2.54.0@sha256:e8ceedc7…`) and
`--verify-image` (`docker.io/library/golang:1.26@sha256:672c944c…`). The
workspace-git image is the container that mounts the git credential, and a tag
is mutable, so what runs could otherwise change under the operator between two
Loops.

Two consequences:

- **The CNI probe image moved from `python:3-alpine` to `python:3.13-alpine`**
  (version-exact, then pinned). A probe on a node whose cached `3-alpine` was a
  different minor version now runs 3.13. The probe script only uses the standard
  library, so nothing else changes.
- **The probe container pulls `IfNotPresent`** (explicit, instead of the policy
  the kubelet derives from the reference shape). A node with no cached copy
  pulls the exact digest; a node with one keeps it. A cluster that cannot reach
  Docker Hub must pre-load the image (the `kind-calico-up` target's `kind load`
  loop does, and its list now carries `python:3.13-alpine` to match the pin).

There is nothing to do unless you override one of the three flags: an override
is yours to pin. `grep -c 'sha256:' dist/install.yaml` is non-zero for the
operator's own image, as before.

### The verify Job's containers are resource-bounded (F58)

Every container in the verify Job now carries CPU and memory requests **and**
limits (F58). Before this the Job was BestEffort: the first pod the kubelet
evicts under node pressure, and a check that allocated without bound could
take the node (and the sandbox on it) with it.

| container | requests | limits |
|---|---|---|
| `clone-base`, `import-agent`, `tamper`, `artifact` (trusted) | cpu `100m`, memory `128Mi` | cpu `1`, memory `1Gi` |
| `check-*` (your acceptance checks) | cpu `250m`, memory `256Mi`, ephemeral-storage `1Gi` | cpu `2`, memory `2Gi`, ephemeral-storage `2Gi` |
| `noop` (the no-op main) | cpu `10m`, memory `16Mi` | cpu `100m`, memory `64Mi` |

The `check-*` containers are the ones that run your commands, so they are the
only ones with a knob: `spec.verify.resources` (a standard
`ResourceRequirements`) replaces the defaults **per resource name** — setting
only `limits.memory` keeps every other default. The trusted containers keep
the operator's constants, and no Loop field moves them.

Two behaviours of that knob are worth knowing before you copy a value in from
somewhere else (F58): **lowering** a limit lowers the matching request with it
(each name merges independently, and a request above its own limit is an invalid
Job, so the operator lowers the request to the limit — `limits.memory: 128Mi`
runs the check at 128Mi/128Mi), and **raising a request alone changes nothing**
(`requests.memory: 4Gi` without a limit is lowered to the default `2Gi` limit).
Only `requests` and `limits` are honoured: `claims` is accepted by the schema
because the field is a whole `ResourceRequirements`, but it is **ignored** — the
verify Job template carries no claim set, so a claim could never be satisfied.

The per-check `/tmp` scratch is bounded too: each `check-tmp-<i>` emptyDir
carries a `1Gi` `SizeLimit`. That is a constant, not part of
`spec.verify.resources` (an ephemeral-storage *limit* only makes the kubelet
evict sooner; the SizeLimit is what caps the disk). The `verify` checkout
volume stays unbounded on purpose — its size is your repository.

An acceptance check the kubelet **OOM-kills** is now reported as an
infrastructure failure (`VerifyInfraRetry`, then `VerifyInfraFailed` at the
bound), with the memory limit and the field that raises it in the message. It
no longer comes back as `check-0 failed (exit 137)` and burns an iteration.
Exit `137` with any other reason (a check that kills itself) still iterates.

**What to do:** nothing, for an existing Loop whose checks fit cpu `2` /
memory `2Gi` and write less than `1Gi` into `/tmp`. A heavier build sets
`spec.verify.resources` (e.g. `limits.memory: 4Gi`). A check that legitimately
needs more than `1Gi` of scratch cannot raise it yet — that bound is a
follow-up field; write less, or clean up as you go.

### The chart no longer renders a second VAP binding

Helm installs from v0.1.0–v0.1.2 rendered **two** `ValidatingAdmissionPolicyBinding` objects for the one ephemeral-container `ValidatingAdmissionPolicy`: the literal `coxswain-deny-ephemeral-containers` (correct), plus a templated one named after the release's fullname, `{{ fullname }}-deny-ephemeral-containers`, whose `policyName` named the templated name and therefore no existing VAP — so the second one was **inert** (it bound nothing; the gate still worked). PR #249 (F45) removed the templated template. `helm upgrade` normally deletes objects that the previous release tracked but the new manifest no longer carries, but that is not guaranteed if the binding was created out-of-band (a hand-rendered `helm template` piped to `kubectl apply`, a switch from `install.yaml` to Helm, or lost release history) — so run the manual check below either way. It is harmless: the stale binding is inert, and deleting it cannot weaken or disable the ephemeral-container gate.

**At release name `coxswain` (the default): there is nothing to do.** The two released templates collide on one object whose `policyName` names the real VAP, so there is nothing stale.

**At any other release name, check for and delete the stale binding.** (The stale name is `{{ fullname }}-deny-ephemeral-containers`, where `fullname` is the release name when it contains "coxswain", otherwise `<release>-coxswain`; the check below is name-agnostic, so you do not need to work it out.)

```sh
# 1. Should be exactly one binding, `coxswain-deny-ephemeral-containers`, with
#    POLICY = the VAP's name. A binding whose POLICY names no existing
#    ValidatingAdmissionPolicy is the stale one.
kubectl get validatingadmissionpolicybindings \
  -o custom-columns=NAME:.metadata.name,POLICY:.spec.policyName
kubectl get validatingadmissionpolicy coxswain-deny-ephemeral-containers

# 2. Delete the stale one if present (inert: it binds nothing, so this cannot
#    weaken or disable the ephemeral-container gate).
kubectl delete validatingadmissionpolicybinding <stale-name>

# 3. Confirm the gate still works (it is a Deny, so the command should be
#    refused).
kubectl debug -it <a coxswain pod> --image=busybox
```

If the check in step 1 shows two bindings for one release, keep the literal `coxswain-deny-ephemeral-containers` and delete the other.

### The CNI probe runs a second, no-policy pod (D103)

The D38 CNI probe now runs **TWO pods** in `coxswain-cni-probe` (D103, #392):
`coxswain-cni-probe-control` first (its label is not selected by the probe's
NetworkPolicy, so **no policy applies** — it is the baseline that tells a
policy-induced REJECT from a port nothing listens on), then
`coxswain-cni-probe` on the same node under the allow-list. Both passes share
the probe timeout, which now **defaults to 120s** (it was 60s).

**If you set `--cni-probe-timeout` explicitly to 60s, raise it** (120s is a
safe floor): the two passes now share the one timeout, so the old value halves
each pass's time and a slow node can tip the probe into `ProbeUnavailable`.

No config change is otherwise needed; both probe pods are operator-managed —
each pass's pod is deleted right after that pass, and any leftover is removed
by the cleanup at the start of the next probe. One behavioural note: a cluster
that previously reported `ProbeUnavailable` because every target was refused
(a refusing policy controller, e.g. k3s's embedded one) may now report
`CNIEnforced` — the control pass is what makes a REJECT-style controller
measurable, not a behaviour change in the CNI.

## Stricter Secret-name validation (F48)

`spec.workspace.gitCredentialSecret` and `spec.agent.endpointSecretRef` are
now validated by the CRD: at most 253 characters and a DNS-1123 subdomain
(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`).
A Loop whose existing value does not match (for example uppercase letters
or an underscore) is not deleted or changed. Two update paths behave
differently. A spec or metadata update (a `kubectl edit`, or the operator
removing its finalizer) is validated: on Kubernetes 1.30 and later,
CRD validation ratcheting lets it through when it leaves that field
unchanged, so only an update that changes the field must make it valid; on
an older API server it may be rejected until the field is fixed. A status
update never validates the spec on any version, so the operator's status
writes are not blocked. (Not verified against a live API server for this
CRD.) Kubernetes cannot have created a Secret with such
a name, so a non-matching value was already a Loop that could never start.
Before upgrading, list the values and look for non-matching ones:

```bash
kubectl get loops -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\t"}{.spec.workspace.gitCredentialSecret}{"\t"}{.spec.agent.endpointSecretRef}{"\n"}{end}'
```

## Sandbox-failure counts recorded before F48g (no run key), and the terminal mount failure

An operator older than F48g wrote `status.agent.infraAttempts` and
`status.agent.infraSandboxUID` but no `status.agent.infraEpisode`. The key is
what scopes the count to one run, and an absent key reads as "a run that is not
the current one", so an in-flight failure episode restarts on the first failure
the upgraded operator counts: a Loop that had used 2 of its 3 attempts restarts
at attempt 1 instead of failing terminally on the next failure, gets the full
bound again (up to `sandboxInfraRetries`, 2, extra recreate cycles), and still
ends at `Failed:SandboxFailed` if the cause persists. If the recorded
`infraSandboxUID` still names the live Sandbox, the UID guard skips that first
failure instead (it is the one already counted), so nothing is double counted.
Nothing needs doing and nothing is migrated: the next counted failure writes the
key, and a Loop that is not mid-episode (no count) is unaffected. The upgrade is
visible as one more "attempt 1 of 3" Warning Event on a Loop that was
mid-episode, and the terminal failure is unchanged. `status.agent.infraEpisode`
is a new optional status field; it needs no schema migration, and a downgrade
simply ignores it. `status.verify.infraAttempts` needs no upgrade line: it has
no episode key, a pre-I65 status has no count, and its reset rule (a new pin) is
unchanged by this work.

A sandbox volume the kubelet cannot mount (for example a Secret deleted or
changed after the Loop started; a Secret missing at the start is held earlier,
with `SecretsUsable=False`, D76) now ends at `Failed:SandboxFailed`, with one attempt per recreate up
to the bound rather than an unbounded recreate loop. Create or fix the Secret, then run `kubectl cox retry <loop>` (P6d).
(Since D84b, a completed rollback (`spec.restoreFrom`) also clears the
terminal `Failed` condition, sets the verify pin to the checkpoint's recorded
`verifiedCommit` and runs a fresh verify Job at its iteration, but it does not
fix the cause: create or fix the Secret first. A checkpoint taken before the
operator recorded `verifiedCommit` cannot be rolled back to: the rollback is
rejected with `Restore=False`, reason `NoVerifiedCommit`.)

## Stricter `ref`, `acceptanceChecks` and delivery-branch validation (F68)

Admission now bounds four fields that reach the verify and deliver scripts
as git/shell arguments:

| field | rule |
|---|---|
| `spec.workspace.ref` | at most 255 characters; characters `[A-Za-z0-9._/@+]` and `-`; may not start with `-`; **empty stays valid** (it means the repo's default branch) |
| `spec.verify.acceptanceChecks[]` | at most 16 entries, each 1–4096 characters and containing a non-whitespace character (the contents are otherwise free — a check is a shell command) |
| `spec.delivery.baseBranch` | characters `[A-Za-z0-9._/-]`; may not start with `-` (it is interpolated into the deliver Job's `git fetch origin <base>`) |
| `spec.delivery.branchPrefix` | the same character set and the same no-leading-dash rule |

A value that starts with `-` is refused because git parses a dash-leading
argument as an **option**: `ref: -f` or `baseBranch: --all` changes what the
credentialed clone fetches instead of naming a branch. The other bounds exist
because these strings are unbounded today: a 16 KiB check, a 40-entry list, or
a 300-character ref.

**Nothing is migrated, and no Loop is changed by the upgrade.** What changes is
what the API server will accept *from now on*. An existing Loop outside these
bounds behaves differently depending on whether your API server enforces
updates against the new schema:

- **On an API server with CRD validation ratcheting (Kubernetes 1.30 and
  later), an update that does not change the offending field is still
  admitted** — the same behaviour the F48 Secret-name bounds rely on (see the
  section above). Since the operator's status writes and its finalizer removal
  never touch `ref`/`acceptanceChecks`/the delivery branch fields, such a Loop
  keeps running and can still be deleted normally.
- **On an older API server, every update of that Loop is rejected** (422
  Invalid, naming the field), because the whole stored object is validated.
  That freezes the Loop: its status cannot be written, and on delete its
  checkpoint finalizer cannot be removed, so it sits in `Terminating`. On
  1.30+ this only applies to an update that *changes* the offending field.

If a Loop is frozen this way (or you simply want it inside the new bounds), the
remediation is to patch the offending field to a valid value. That update is
valid, so it is accepted, and the operator can then write status and remove its
finalizer:

```bash
# ref: reset to the default branch (empty is valid)
kubectl -n <ns> patch loop <name> --type=merge -p '{"spec":{"workspace":{"ref":""}}}'
# acceptanceChecks: trim the list (or shorten an entry) to fit the bounds
kubectl -n <ns> patch loop <name> --type=json \
  -p '[{"op":"replace","path":"/spec/verify/acceptanceChecks","value":["go test ./..."]}]'
# delivery branches: drop the leading dash / fix the characters
kubectl -n <ns> patch loop <name> --type=merge -p '{"spec":{"delivery":{"baseBranch":"main"}}}'
```

A frozen deleting Loop also emits a `FinalizerRemovalBlocked` Warning Event
naming this document (the same Event a terminating namespace produces), so
`kubectl describe loop <name>` shows why it is stuck.

(Not verified against a live API server for this CRD: the ratcheting split
above is the behaviour the F48 section documents, and the finalizer-removal
Event is covered by a spec.)

## Secret opt-in: `SecretsUsable` holds Loops in namespaces without the binding (D76/D102)

A Loop can name Secrets in three places — `spec.workspace.gitCredentialSecret`,
`spec.agent.endpointSecretRef`, and the AgentPolicy tools' `credentialSecretRef`
(the tool proxy). After this change the operator checks each named Secret
BEFORE it uses it: the operator's ClusterRole has no `secrets` rule at all
(no cluster-wide Secret read), and a Secret is usable only when (a) the
namespace has the D102 opt-in — a `RoleBinding` from the shipped
`coxswain-secret-reader` ClusterRole (`get` on secrets only) to the operator's
ServiceAccount — and (b) the Secret itself carries the label
`coxswain.io/usable: "true"`. The operator reads only the Secret's METADATA
(never the data), and the check is re-run on every reconcile.

A Loop in a namespace without the binding, or naming a Secret without the
label, is HELD before the sandbox is created (no sandbox, no verify/deliver
Job, no proxy objects) with
`SecretsUsable=False reason=NamespaceNotEnabled|SecretNotOptedIn|
SecretNotFound` (the message names the blocking Secret and the field that
references it), and it requeues until the label or the binding is added.
Label the Secret or bind the namespace and the SAME Loop proceeds on its
next reconcile — no restart.

If you use Secrets in any namespace, enable it on upgrade (one command per
namespace):

```bash
# Enable the namespace (defaults: the operator's namespace/serviceaccount).
# --clusterrole=coxswain-secret-reader for a Helm chart install; with a
# `kubectl apply -f dist/install.yaml` install the ClusterRole is rendered as
# coxswain-coxswain-secret-reader (the kustomize namePrefix doubles the
# prefix) and that name must be used in --clusterrole=.
kubectl -n <namespace> create rolebinding coxswain-secret-reader \
  --clusterrole=coxswain-secret-reader \
  --serviceaccount=coxswain-system:coxswain-controller-manager

# Opt in each Secret the Loops name (git credential, model endpoint, tool credentials):
kubectl -n <namespace> label secret <name> coxswain.io/usable=true
```

Loops that name no Secret are unaffected (`SecretsUsable=True
reason=NoSecrets`). The check is metadata-only, so labelling does not expose
any Secret data to the operator, and unlabelling a Secret (or deleting the
RoleBinding) re-holds the Loop on its next reconcile (fail-closed). The
`kubectl describe loop` `SecretsUsable` condition names the blocking Secret
and the field; the same condition appears in `docs/OPERATOR.md` (Key
conditions to watch) and `docs/TROUBLESHOOTING.md`.

## F93a: the unschedulable Loop pod is bounded (10 minutes)

Previously, a Loop whose proxy pod (model, egress, or tool) or sandbox pod
was rejected by the scheduler (`PodScheduled=False` with reason
`Unschedulable`) sat forever with no decision. The sandbox case sat
`SandboxNotStarting` for 20h+ (the F48b unmountable-volume bound only counts
mount Events, so it never trips on a `FailedScheduling` pod), and with the
C2 placement flags (`--loop-node-selector` / `--loop-tolerations`) a Loop
with no matching node held at Planning with `ModelProxyNotReady=True`
forever.

Now the operator surfaces the stuck pod with a `PodUnschedulable` condition
(Warning, naming the pod + the scheduler's own message) and a Warning Event
on the transition. If the stuck state lasts more than **10 minutes** (the
bound: `unschedulableLoopPodsBound`), the Loop **fails** with the
`PodUnschedulable` reason (Failed condition, phase Failed). The clock is the
operator's own clock, measured by a metadata annotation
(`coxswain.io/loop-unschedulable-since`) stamped on the transition into the
stuck state. When the scheduler succeeds (the node pool is fixed), the
condition clears (Normal, `reason=AllSchedulable`) and the annotation is
removed — the Loop proceeds. While the Loop is Paused, the annotation is
removed (the bound measures a contiguous run while unpaused; a Loop paused
for more than 10 minutes does not fail on resume).

This is a **new failure mode** for Loops that were previously stuck
forever. If you run a cluster where Loops are routinely unschedulable (a
small cluster, or a placement flag that matches no node), the 10-minute
bound will now fail them instead of holding them. Adjust the node pool or
the placement flags; the bound is not configurable (it is a safety valve,
like the other Loop bounds).

The same behavior is documented in `docs/OPERATOR.md` (the `PodUnschedulable`
condition in Key conditions to watch) and `docs/TROUBLESHOOTING.md` (how to
clear it).
