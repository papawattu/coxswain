# Troubleshooting

Symptoms alpha users have hit, with the documented cause and the documented
fix. Every entry cites the review doc, PR, or evidence file it comes from.
Install steps are in `docs/QUICKSTART.md`; one-off upgrade issues are in
`docs/UPGRADE.md`.

## `ModelAvailable=False` / `ModelUnavailable` on the Loop

**What you see:** `kubectl cox describe` shows the `ModelAvailable`
condition `False` with reason `ModelUnavailable` ("model backend
unavailable: …"), and the Loop is making little or no progress.

**Cause:** the runner's model call timed out and its bounded retries were
exhausted. By default the runner uses a 120-second per-request timeout
(`spec.loop.modelTimeoutSeconds` overrides it) with 3 retries
and exponential backoff (2s, 4s, 8s) — `defaultModelTimeout` /
`defaultModelRetries` / `defaultModelRetryBackoff` in `runner/runner.go`
(fixed in PR #135, squash commit e5af830). The runner also retries a request
that never reached the server: a DNS failure, or a connection that could not be
opened (refused, no route). It does **not** retry an HTTP error such as 500, or a
connection that broke after the request was sent
(`isRetryableModelError` in `runner/runner.go`). When all attempts fail, the runner surfaces `ModelUnavailable`
in its claim and exits blocked; the operator maps the claim to the
`ModelAvailable=False` condition (reason `ModelUnavailable`) so the state is
visible — `applyModelAvailableCondition` in
`internal/controller/loop_s4_phase.go` (fixed in PR #136, squash commit
06a0157). The
condition is diagnostic only; it does not gate the phase machine.

**Worst case:** by default about 8 minutes before the condition appears — 4
model calls of 120s (4 × the timeout when `modelTimeoutSeconds` is set) plus 14s of backoff (2s, 4s, 8s; QUICKSTART §8, written with
I89). Before the fix, the same hang meant a single 10-minute timeout
followed by kubelet restarts with no named reason.

The original finding (I89, `docs/REVIEW-PHASE1-R26.md`) recorded: "in #124,
the vLLM backends went silent for about 24 minutes. Each runner call hung
for its full 10-minute timeout before the runner exited".

**Tuning:** if you see `ModelUnavailable` on a healthy backend, the model is
slow, not dead. A legitimate response on a local 27B-class model under load
can approach 120s (PR #124 observed a 60s single-call tail on the healthy
endpoint). Raise `spec.loop.modelTimeoutSeconds` (1-3600, passed to the runner as
`COX_MODEL_TIMEOUT`) if the backend is healthy but slow; unset keeps 120s. The
retry count and backoff base are constants
(`defaultModelRetries = 3`, `defaultModelRetryBackoff = 2s` in
`runner/runner.go`) and not user-tunable. A success claim resets the
condition to `True` (reason `Recovered`) — so the condition returning to
`True` means the backend recovered, not that it was fixed by tuning.

**Note for the original hang:** the I89 finding's root cause (the vLLM
backends behind the nginx LB stopped serving model calls for about 24
minutes) was an endpoint-side fault, not a coxswain defect — the operator
digest was byte-identical to the release and the identical e2e path
completed in ~4 min on healthy backends (PR #124, merged 4653e9a; evidence
`.samples/implementing-stall-*` and the PR's evidence tables). The fix
changed how the failure looks (it now surfaces as a named, bounded
`ModelUnavailable` condition), but it did not change the underlying cause
(the backend outage).

### Reading the evidence when the model endpoint is slow or down

Where to look: the proxy log (`kubectl cox logs <loop> --component proxy`). A
completed request produces one audit line (source
`model-proxy`, the HTTP `status`, `usagePresent`); a hung call produces
**no** audit line at all, since the line is written only after the upstream
responds. A 502 means the proxy could not dial the upstream at all (the
reverse proxy's default failure). The model proxy itself sets **no**
timeouts and does **not** retry — one request dials the upstream exactly
once, and a non-2xx response is returned as-is (`internal/proxy`);
the bound is on the runner side.

What times out: the runner bounds each model request with a per-request
timeout, 120 seconds by default (`defaultModelTimeout` in `runner/runner.go`;
`spec.loop.modelTimeoutSeconds` overrides it via `COX_MODEL_TIMEOUT`). There
is deliberately no client-level timeout: a client-level timeout would race
the per-request context and could cut a long request.

What happens after a timeout: a timeout (context deadline exceeded) is
retried up to 3 more times with exponential backoff (2s, 4s, 8s). A DNS failure
and a connection that could not be opened (refused, no route) are retried in the
same way, because the request never reached the server. An HTTP error such as 500
is **not** retried: the server answered. A connection that broke after the request
was sent is not retried either, because the server may have done the work
already. When all attempts fail, the
runner exits blocked with a claim carrying `ModelUnavailable: <cause>`;
the operator maps the claim to the `ModelAvailable=False` condition
(reason `ModelUnavailable`, set in `applyModelAvailableCondition`,
`internal/controller`). Worst case to the condition: ~8 minutes by default (4 × 120s
+ 14s backoff; 4 × the timeout + 14s when it is set). A success claim resets the condition to `True` (reason
`Recovered`), so the condition returning to True means the backend
recovered, not that anything was tuned.

Tuning: raise `spec.loop.modelTimeoutSeconds` (1-3600, passed as
`COX_MODEL_TIMEOUT`); unset keeps 120s. The retry count and backoff base
remain constants.

## Service DNS NXDOMAIN from a fresh kind cluster

**What you see:** on a freshly created kind cluster, lookups of
`<service>.<ns>.svc.cluster.local` fail (NXDOMAIN) from inside the cluster,
and `nslookup` reports the node IP (`172.21.0.1`) as the DNS server instead
of CoreDNS.

**What the alpha runs showed.** A1–A6 are the work items of the alpha plan
(`docs/PLAN-ALPHA.md`). A6 is the alpha acceptance, and "the A6 run" below
means that acceptance run against a fresh cluster.

These are observations; the cause was not established.

- **The alpha.1 A6 run** (evidence: `.samples/alpha-e2e-1791784606/summary.txt`,
  "BLOCKERS FOUND ON THE FRESH CLUSTER" item 2): on the fresh `coxswain-alpha`
  cluster, "Service DNS broken on the fresh kind node: kube-dns.<ns>.svc
  does not resolve (nslookup server = node IP 172.21.0.1, not CoreDNS
  10.96.0.10; NXDOMAIN for all svc FQDNs). CoreDNS pods are 2/2 Running." The
  deliver Job's `clone-base` step uses
  `HTTPS_PROXY=http://<loop>-egress-proxy.<ns>.svc…`, which could not be
  resolved, so the deliver Job failed (`DeliveryFailed`). The Loop agent
  cycle still reached Succeeded only because the model endpoint is an IP.
- **The alpha.3 A6 run** (`.samples/alpha-e2e-1791806082/dns-eth0.log`, the
  a6 preflight probe `dns-eth0` run from a pod via
  `test/e2e/alpha-e2e.sh:358-383`): `nslookup
  kubernetes.default.svc.cluster.local` returned `Address: 10.96.0.1` via
  `Server: 10.96.0.10` — cluster DNS resolved from a pod on that run.

**Cause:** not established. The two runs differ (one NXDOMAIN, one resolved)
and the alpha.1 evidence does not isolate which component is at fault, so
no cause is asserted here.

**What to check when you hit it:**
1. The failing pod's `/etc/resolv.conf`:
   `kubectl -n <ns> exec <pod> -- cat /etc/resolv.conf` — is the nameserver
   the node IP or CoreDNS, and is the `cluster.local` search path present?
2. The kubelet `clusterDNS` setting (on the node, `kubelet --cluster-dns`
   or the `--cluster-dns` flag in the kubelet args) — it must point at the
   in-cluster DNS service IP (`10.96.0.10` by default).
3. The `kube-dns` Service and its endpoints in `kube-system`:
   `kubectl -n kube-system get svc,endpoints kube-dns` — the Service must
   have the CoreDNS pod IPs as endpoints.
4. CoreDNS logs: `kubectl -n kube-system logs -l k8s-app=kube-dns` — look
   for resolution errors during the failing window.

## `cannot list resource configmaps at the cluster scope` on a pre-alpha.2 install

**What you see:** the operator wedges after a fresh install of
`v0.1.0-alpha.1`; the controller log repeats `cannot list resource
configmaps at the cluster scope` and Loops do not start.

**Cause (I86, `docs/REVIEW-PHASE1-R26.md:83`):** An earlier change (A4)
added a ConfigMap read that goes through the controller-runtime cache. The
RBAC comment (which renders the ClusterRole) only granted
`get;create;update;delete`, but the cache also needs `list;watch` on every
type it reads.

**Fix:** upgrade to `v0.1.0-alpha.2` or later (I86, merged b72ece1 / PR
#127, adds `list;watch` to the marker; `rbac_coverage_test.go` asserts
`get;list;watch` for every type read through the cache). A live workaround
used during the A6 run was to add `list;watch` to the
`coxswain-manager-role` ClusterRole by hand (`.samples/alpha-e2e-1791784606/summary.txt`,
"BLOCKERS FOUND ON THE FRESH CLUSTER" item 1) — but that is a release
defect worked around in place, not the supported path (see also AGENTS.md:
"a release defect found by an e2e is reported and fixed in the release,
never worked around in the script").

## `kubectl debug` denied on a coxswain pod

**What you see:** `kubectl debug` on a coxswain component pod (agent,
model-proxy, egress-proxy, tool-proxy) is rejected:

```
The pods "<pod>" is invalid: : ValidatingAdmissionPolicy
'coxswain-deny-ephemeral-containers' with binding
'coxswain-deny-ephemeral-containers' denied request: Adding ephemeral
containers to coxswain component pods (agent, model-proxy, egress-proxy,
tool-proxy) is denied: the container would run outside the KubeArmor fence
and share the pod's network namespace.
```

**Cause: expected, by design (I85, `docs/REVIEW-PHASE1-R26.md:60`).** The
alpha.4 release ships a `ValidatingAdmissionPolicy`
(`coxswain-deny-ephemeral-containers`) and its binding, so an ephemeral
container added to a coxswain pod would run **outside** the KubeArmor fence
and share the pod's network namespace — the same pod's egress controls would
no longer apply to it. Releases alpha.1–alpha.3 shipped the policy but no
working binding, so the denial was not active in those releases. PR #130
(squash commit 41635e9) added the working binding to the rendered
`install.yaml`, and the alpha.4 smoke test recorded the denial
(`.samples/alpha4-smoke-1791809703/summary.md`, "kubectl debug DENIED").
To inspect the workspace, use `kubectl exec` / `kubectl cp` into the
sandbox agent container, which has a shell (the agent policy has no
exec-deny rule). The proxy pods are distroless (no shell, no `tar`) and
mount no workspace, so `exec`/`cp` into them cannot work. The model,
egress and tool proxies are separate pods (no sidecars), and ephemeral
containers are intentionally unavailable.

## `NetworkEnforced=False` with `--allow-unenforced-network`

**What you see:** the Loop runs, but `NetworkEnforced` is `False` (reason
`EnforcementDisabled`) and the condition message reads:
"--allow-unenforced-network is set: the Loop runs but the CNI does NOT
police pod → host-network egress (dev escape hatch)"
(`cniNetworkStatus` in `internal/controller/loop_controller.go`).

**What it means:** the operator's CNI gate (D38) needs an **enforcing CNI**
(e.g. Calico) to actually police pod → host-network egress. kindnet does
not. `--allow-unenforced-network` is the dev escape hatch that lets the Loop
run anyway on a non-enforcing CNI; the condition records that the CNI does
not police that egress. It is separate from `--allow-unenforced` (the
KubeArmor gate); the two flags are independent.

**The supported topology is decided (D57).** The open question from the
R26 review (Q2) is answered: the alpha ships **KubeArmor-only**. The
KubeArmor policy gate (A1, ADR-0007) is the alpha's enforcement layer
and is **required**; the D38 network gate is a second,
network-layer gate that needs a CNI that enforces NetworkPolicy (e.g.
Calico — the tested profile is `test/e2e/d38-cni-e2e.sh`). On a CNI that
doesn't enforce NetworkPolicy (kindnet included), the released
`install.yaml` is fail-closed: Loops are held Suspended with
`NetworkEnforced=False` (reason `CNIUnenforced`). To run anyway on a
non-enforcing CNI (dev/kind only), add `--allow-unenforced-network` to the
manager args — see the QUICKSTART "Network gate (D38)" section for the exact
`kubectl patch` command and what that gives up (the CNI does not police pod →
host-network egress; the only egress control left on that path is the
proxy's own code, the same accepted limitation as the D50 DNS-fence note).

**Why the alpha used it:** A6 proved the KubeArmor policy gate but ran the
D38 network gate with this flag on a kindnet cluster — "the network gate was
not exercised: A6 ran with `--allow-unenforced-network`, labelled as the
escape hatch. See Q2." (`docs/REVIEW-PHASE1-R26.md`). That open question (R26
Q2) is now answered by D57 (see above). Note: `config/calico/kustomization.yaml`
is the **D38 test profile** — Calico without KubeArmor, so it sets
`--allow-unenforced` to keep the operator from holding Loops on the KubeArmor
policy while the CNI enforcement is tested. It is **not a supported
configuration**: that `--allow-unenforced` disables the KubeArmor policy gate
that D57 makes required. A supported enforcing setup is **Calico plus
KubeArmor, with neither flag** (`--allow-unenforced` nor
`--allow-unenforced-network`).

**The probe is one-node evidence (D80, decided 2026-11-01).** The CNI probe
runs ONE probe pod on ONE node (`internal/cni/pod_prober.go`), so the gate
verifies enforcement on that node only. On a multi-node cluster, a node whose
CNI does not enforce NetworkPolicy would not be detected, and Loops landing on
it would run with the network fence unpoliced there. A per-node probe (one
probe pod per node, each sandbox gated on its own node's result) is
deliberately deferred until multi-node clusters are a support target (D80(b)).

## `suggest` says no learn summary

**What you see:** `kubectl cox policy suggest <loop> -n <ns>` (D119 = (b):
the learn summary is the default input) comes back with no records for the
Loop.

**Cause:** the `<loop>-learn-summary` ConfigMap is written only for a
**learn-mode** Loop — every policy it references `auditOnly: true` — and only
once its sandbox has produced records. An enforcing Loop, or a learn-mode Loop that has not done anything
recordable yet, has none.

**What to do:**

1. `kubectl get cm <loop>-learn-summary -n <ns>` — if it exists, the summary
   is there; the suggest error then names the input and usually means the run
   produced no records for this Loop.
2. If it does not exist, check the Loop's Events for
   `LearnSummaryWriteFailed` (a ConfigMap write error) or
   `LearnSummaryNameTaken` (a ConfigMap of that name exists that the Loop
does not own; the operator leaves it alone and will not record the summary):

   ```bash
   kubectl get events -n <ns> --field-selector involvedObject.kind=Loop,involvedObject.name=<loop>
   ```

3. Otherwise run the Loop in learn mode until its sandbox produces activity,
   then retry. A captured operator log works too: `kubectl cox policy suggest
   <loop> -n <ns> -f <file|->`.

## The learn summary is incomplete

**What you see:** one or more of these:

- The operator logs `Learn summary reached a limit; new records of this Loop are
  dropped`. The line names the Loop and the limit, and appears once per Loop.
- `kubectl cox policy suggest <loop>` warns that the learn summary is incomplete,
  and that records were dropped `at least N time(s)`. The number counts drops, not
  different records.
- `suggest` fails with `the learn summary of Loop <ns>/<loop> is incomplete: the
  operator had no room for its records`.

**Cause:** the operator limits the memory of the learn summaries (the limits are
in [OPERATOR.md](OPERATOR.md#learn-mode-auditonly-policies-p6b)). The `limit` in
the log line says which one was reached:

- `20000 records for one Loop` or `8 MiB for one Loop`: this Loop used very many
  different files, commands or hosts, or very long ones.
- `24 MiB for all Loops together`: the learn-mode Loops together left no room. This
  Loop may have few records or none.

**What to do:**

1. For the limit of all Loops, run fewer learn-mode Loops at a time. A finished
   Loop gives its memory back after 60 seconds, and a deleted Loop at once. Then
   run the Loop again.
2. For the limit of one Loop, look at what it did: the operator's log has every
   record. Many different hosts or paths in a short time are not normal work.
3. Review the candidate policy with care. Allows can be missing.

## A request is refused with `host-too-long`

**What you see:** the agent gets `403 host too long`, and the egress proxy's audit
line has `reason=host-too-long`. Its target ends in `...[cut]` when it was longer
than 300 bytes.

**Cause:** the host is longer than 253 bytes, or the host and port together are
longer than 259 bytes. No DNS name is that long, so the request cannot work. An
allowlist entry does not change that.

**What to do:** nothing, when the agent made a mistake. Many such lines from one
Loop can mean that the agent tries to fill the operator's log or memory. The
requests count as blocked in `status.policy.blockedCount`, and `suggest` leaves
them out.

## A DNS lookup in the sandbox or in a check is refused

**What you see:** a program says `Could not resolve host`, `REFUSED` or `Temporary failure
in name resolution`. The log of the DNS forwarder has the name with
`"verdict":"blocked"`, and `PolicyBlocked` can name it with the source `dns-forwarder`.

**Cause:** the Loop's DNS forwarder answers only the names that the operator puts into the
pods. A host of `spec.network` is not one of them, because the egress proxy looks it up.

**What to do:**

1. If the host is in `spec.network`, make the program use the proxy in `HTTPS_PROXY` or
   `HTTP_PROXY`. A program that ignores them cannot reach the host, also without this
   refusal.
2. If the host is not in `spec.network` and the work needs it, add it there.
3. Otherwise do nothing: the refusal is right. In an Alpine image a refused lookup takes
   about 5 seconds.

## `DNSForwarderNotReady=True`

The sandbox and the verify Job wait for the DNS forwarder. The message says why:

- **`the forwarder pod is not Ready yet: …`** The text after the colon is the last
  message of the forwarder. If it names `DNS_FORWARDER_ALLOW`, the forwarder could not read
  its list. Use the operator and the forwarder image of the same release.
- **`the forwarder pod is older than …`** or **`is being deleted`:** the operator replaces
  the pod. Wait.
- **`it answers every name and cannot be replaced: …`** The forwarder is from an older
  operator, and the text says what failed. The operator stopped the sandbox and the verify
  Job. Repair what the text names. The operator tries again by itself.
- **`a foreign forwarder pod occupies the name`:** a pod that does not belong to the Loop
  has the name `<loop>-dns`. Delete or rename that pod.

## `suggest` refuses the learn summary: `is not owned by Loop …; refusing to use it`

**What you see:** `kubectl cox policy suggest <loop> -n <ns>` fails with:

```
ConfigMap <ns>/<loop>-learn-summary is not owned by Loop <ns>/<loop>; refusing to use it (it was not written by the operator)
```

**Cause:** the ConfigMap has no controller ownerReference to this Loop (kind
`Loop`, the same name and uid). It was not written by the operator — the
operator's summary is always owned by the Loop, so a ConfigMap of that name
without that owner is foreign. Note the check stops stray ConfigMaps but not a
namespace writer who forges the ownerReference (see OPERATOR.md, "Getting a
starting policy", **Trust**).

**What to do:** delete the foreign ConfigMap (`kubectl delete cm
<loop>-learn-summary -n <ns>`) so the operator can create its own, or pass an
operator log instead: `kubectl cox policy suggest <loop> -n <ns> -f <file|->`.

## The memory report says "empty" — was the read verified? (T-197)

**What you see:** `cox memory list` or a Loop export says there are no
lessons, and the Loop shows `MemoryLoaded=False reason=EmptyExistingMemory`
with a `MemoryStartedEmpty` Event — or `MemoryLoaded=Unknown
reason=MemoryCountUnavailable`. Or (before this fix) the same commands said
"empty" for a memory volume that was never empty.

**What it means:** before T-197, a read that FAILED — a missing directory, a
directory without read permission, a storage backend that went unreachable —
printed no output, and "no output" was reported as "no lessons". The two
states were indistinguishable. The fix makes every read report a verified
count: the memory pod's last line is `memory-files: <n>`, and a pod that does
not report it is an error, never a silent zero. Now:

- `MemoryLoaded=True reason=MemoryLoaded` — the copy-in pod verified a
  non-zero lesson count. The message names the count.
- `False reason=EmptyNewRepo` — this Loop created the memory PVC and the pod
  verified zero lessons. A fresh repo has no memory yet; this is expected and
  sends no Event.
- `False reason=EmptyExistingMemory` — the PVC already existed and the pod
  verified zero lessons. Suspect: the volume was here and holds nothing now.
  One Warning Event (`MemoryStartedEmpty`) names the PVC.
- `Unknown reason=MemoryCountUnavailable` — the count could not be verified:
  the copy-in failed, its termination message carries no `memory-files: <n>`
  line, or the sandbox pod could not be read. Unverified is never zero.

**What to do:** for `EmptyExistingMemory`, check the memory PVC
(`kubectl get pvc <repo-hash>` — the name `memkey.PVCName` prints) and the
memory-writer Job's outcome (`MemoryWriteDone` on the Loop, above). For
`MemoryCountUnavailable`, read the copy-in init container's termination
message (`kubectl get pod <loop>-sandbox -o jsonpath='{.status.initContainerStatuses[?(@.name=="memory-copy-in")].state.terminated.message}'`):
a failed copy-in names the failed read, and the Loop's next reconcile retries.
A CLI read that errors names the PVC and the failing step; only a PVC that the
API server says does not exist means "no memory yet".

## Reading the memory write outcome

Source: the memory-writer changes F31 (#229), F32 (#233), F33 (#234),
all merged on 2026-10-24, and the writer Job itself (P5b).

When a Loop ends in a qualifying outcome (Succeeded, or Failed with
reason `Stalled`), the operator creates a memory-writer Job
(`<loop>-memory-write-<iteration>`, in
`internal/controller/loop_memory_writer_job.go`) that screens the
runner's proposed lessons and writes the survivors to the shared memory
PVC. The outcome is recorded on the Loop's `MemoryWriteDone`
condition; a failed write does not fail the Loop.

### The MemoryWriteDone condition

The condition type is always set with status `True`; the **reason**
carries the outcome (function names rather than line numbers, which
change as main moves on). The message prefixes shown below are the
shape as recorded today; the condition message is truncated, so treat
them as "starts with".

- **`MemoryWritten` — "memory write completed — audit: …"** — the
  Job's pod succeeded. The eligible lessons are on the memory PVC; the
  message is the audit trail (below).
- **`MemoryWritten` — "memory write completed (the Job's pod
  succeeded; …)"** — the pod carried no termination message (it
  crashed before the summary was written, or the message is empty):
  the same outcome, no per-lesson audit.
- **`MemoryWritten` — "memory write completed (the Job is Complete;
  its pod is gone, …)"** — F31: the Job's own `Complete` condition is
  `True` but its pod no longer exists (pod GC, eviction, an admission
  reject). Nobody read the pod, so the operator records the completion
  without the per-lesson audit (`recordMemoryWriterOutcomeNoPod`). When
  the pod list itself failed, the message says the pod **could not be
  read** (`…could not be read: <error>…`) instead (F73): the Job is
  still decided rather than requeued for ever, and the operator does not
  claim a cause it did not observe.
- **`MemoryWriteFailed` — "memory write failed (the Job's pod failed);
  …"** — the Job's pod is `Failed`. A Warning Event is also emitted,
  once: both the metric and the Event fire on the condition transition
  (F73), so a re-reconcile of the same failure re-emits neither.
- **`MemoryWriteFailed` — "memory write failed (the Job hit its
  activeDeadlineSeconds deadline — …)"** — the pod was stuck (e.g.
  `CreateContainerConfigError`) and the Job's `activeDeadlineSeconds`
  (300 s) killed it (Job reason `DeadlineExceeded`). The message names
  the deadline so a review sees the hang. F73: the Job's own `Failed`
  condition is read **before** the pod, so this is recorded even while
  the stuck pod is still there (the pod never reaches a terminal phase,
  and deciding from the pod first hot-looped and never recorded
  `MemoryWriteDone`).
- **`MemoryWriteFailed` — "memory write failed (the Job failed with
  reason <reason>…)"** — F31/F73: the Job's own `Failed` condition is
  `True` (reason as stamped by the batch controller, or `unknown`). The
  decision is taken from the Job, not from the pod, so the message no
  longer claims the pod is gone: the condition is decided whether or not
  a pod exists.
- **`MemoryWriteSkipped`** — no Job is created. Three forms: the Loop
  ended in a non-qualifying terminal reason (not Succeeded or
  Failed:Stalled — e.g. `SandboxFailed`, `BudgetExceeded`); the claim
  did not report lessons (`lessonsAvailable` is false or absent, or
  there is no progress record carrying the claim); or the Loop has no
  workspace repo (no memory PVC to write to).

The Events carry the same reason string as the condition in each case:
the Warning Event on a failed write has reason `MemoryWriteFailed`
(`loop_memory_writer_job.go`, `Eventf(..., EventTypeWarning,
memoryWriteFailedReason, ...)`), and the one-time `Normal` audit Event
has reason `MemoryWritten`. `kubectl get events --field-selector
involvedObject.name=<loop>` shows them.

The `MemoryWriteDone` condition is only meaningful once the Loop has
terminated: on a non-terminal phase the operator sets no condition and
creates no Job.

### The audit lines

On a `MemoryWritten` with a summary, the condition message (and the
one-time `Normal` `memory write audit: …` Event) carries the writer's
bounded summary: a counts line, the audit lines, then one line per
lesson (`cmd/memory-writer/main.go`), in this shape:

```
summary: total=11 written=2 dropped=9
evicted <sha12> cap
rescreened <sha12> <static rule>
kept <sha12> the text (0 bytes) does not fit the file name
truncated 3 lessons over the batch cap 20
lesson-001 <sha12> written eligible
lesson-002 <sha12> dropped curator: <free model text>
lesson-003 <sha12> written curator-keep: <free model text>
lesson-004 <sha12> dropped duplicate
```

The counts line is first, then the audit lines, so the 1000-byte
truncation of the condition message cuts the per-lesson lines first. The
audit lines are:

- `evicted <sha12> cap` — one line per lesson file the writer evicted
to enforce the per-PVC cap (100 lessons). The `<sha12>` is the evicted
file's name truncated to 12 hex chars. Eviction happens after a
successful write, oldest-first by file mtime (ties by name), and never
touches a lesson written in the same run.
- `rescreened <sha12> <static rule>` — the writer deleted a saved lesson
that breaks a current rule.
- `kept <sha12> the text (N bytes) does not fit the file name` — the text
of a saved lesson is empty, cut or changed: its SHA-256 is not the file
name. The writer read it twice, 0.5 seconds apart, and did not delete it.
If the line comes back in each Loop, the file is damaged. The writer
repairs it when a Loop proposes the same lesson again. A damaged file with
a secret in it is deleted, with a `rescreened` line.
- `truncated N lessons over the batch cap 20` — the input had more than
the per-write cap (20 lessons) and the surplus was not processed (the
lessons file is writable by the agent, so the count is untrusted).

The per-lesson lines carry `<sha12>` (the first 12 hex chars of the
lesson's SHA-256 — enough to correlate a lesson without leaking its
content), `written` or `dropped`, and the rule:

- `written eligible` — the survivor passed the static screen and the
curator; the rule column stays `eligible` for a survivor with no drop
reason.
- `dropped <static rule>` — a static-rule drop (the secrets patterns,
the 500-char size cap, single-line, non-blank —
`pkg/memorywrite/policy.go`), `dropped ineligible-outcome` (a
non-qualifying outcome drops every lesson), or `dropped curator
unavailable` (the curator gate is fail-closed: a call failure, a
malformed verdict, an unparseable response, the 120 s overall curator
budget, or no model endpoint at all drops the lesson —
`pkg/curator/curator.go`).
- `dropped duplicate` — the lesson's SHA-256 matched a lesson file
already on the PVC (not written again), or an identical lesson appeared
earlier in the same batch (F33 de-duplicates within a batch too, so the
per-lesson lines, the counts and the metric agree).
- `dropped curator: <reason>` / `written curator-keep: <reason>` — the
Memory Curator's verdict. **A curator reason is free model text**
(CR/LF-stripped and cut at 200 runes) and **may quote the lesson**: the
lesson already passed the secrets screen, so this is not a credential
leak, but the audit is not guaranteed lesson-free.

A failure (no write) is NOT audited: `MemoryWriteFailed` carries the
plain failure message, because a failed write is unreliable evidence and
the operator does not fabricate an audit for a write that did not
happen. The `memoryWriteAuditText` copy of the audit is capped at 1000
bytes (the client-go Event cap is 1024; the Job's termination message is
bounded to 4000 by the writer — F80, under the kubelet's 4096-byte cap), so a
long write is cut in the **condition message**.
The cut is line-oriented: whole lines are kept, then `… N more lines`
says how many were dropped; there is never a half line. The counts line
(`summary: total=…`) and the audit lines come first, so they are kept.
Only a single line longer than the cap is cut on a rune boundary.
To see the cut-off per-lesson lines, read the Job log, which carries
the full summary.

The writer's own bound (the termination-message copy, ≤4000 bytes) cuts whole
lines too, per-lesson lines first, and its marker is
`… N more lines (M lesson lines)`: `M` is how many of the cut lines were
per-lesson lines, so a reader can tell a complete per-lesson audit from a cut
one. That is also why the metric's drop split is only as complete as the file:
`coxswain_memory_lessons_total` takes `kept` and the total dropped from the
counts line (always kept), but when the marker says lesson lines were cut the
`curator-drop`/`static-drop` split covers only the lessons whose lines survived
— the cut lessons' drops are left unattributed rather than padded into
`static-drop` (F80b). The Job log has the complete list.

### The caps

- **Lessons per PVC: 100** — oldest-first by mtime eviction (ties by
  name; a lesson written this run is never evicted).
  `pkg/memorywrite/policy.go`; the writer Job.
- **Lessons per write: 20** — surplus is not processed and is counted
  in the audit. `pkg/memorywrite/policy.go`.
- **Lesson length: 500 characters** — a longer lesson is dropped by
  the static screen. `pkg/memorywrite/policy.go`.
- **Reader's per-file cap: 2000 bytes per lesson file** — a 500-rune
  lesson is up to 2000 UTF-8 bytes; a file above the cap is read
  truncated. `runner/phase.go`.
- **Reader's section cap: 16 KiB** for the whole "SHARED MEMORY"
  prompt section. The reader stops adding whole files at the cap (never
  half a lesson) and logs a warning instead of dropping the whole
  section — F32. `runner/phase.go`.

The reader's warning goes to the **runner's log** (not the Loop status):
`memory section truncated: remaining lesson files not included`, with
the cap and the first omitted file name.

### Where to look

- **`kubectl cox describe <loop>`** (or `kubectl get loop <loop> -o
  yaml`): the `MemoryWriteDone` condition and its reason/message (the
  list above). `cox describe` shows conditions only, not Events.
- **The `memory write audit` Event** (emitted once per Loop, on the
  condition's transition to the recorded reason): `kubectl get events
  --field-selector involvedObject.kind=Loop,involvedObject.name=<loop>`
  or `kubectl describe loop <loop>`.
- **The memory-writer Job log**: `kubectl logs -n <loop-ns>
  job/<loop>-memory-write-<iteration>`. The Job writes the **full** summary to
  stdout; the termination message carries the bounded copy (≤4000 bytes, whole
  lines, marked `… N more lines (M lesson lines)`), so the log carries the **full** per-lesson
  audit when the condition message's 1000-byte copy or the termination
  message's 4000-byte copy is truncated. The per-lesson lines carry only the
  12-hex SHA prefix for the lesson itself; a curator reason may quote the
  lesson (see above).
- **The runner's log**: the `memory section truncated` warning when the
  shared-memory prompt section hits its 16 KiB cap.

## The agent's command was stopped at the time limit

**What you see:** the agent reports that a build or a test was stopped, and the
command's output ends with this line:

```
[runner] The runner stopped this command at its time limit of 300 seconds.
```

**Cause:** the reference runner stops a shell command that runs longer than its
time limit, and kills every process in the command's process group. The default
is 300 seconds. The line appears only when the limit ended the command.
`(exit: signal: killed)` without the line means that something else killed it.

**What to do:** set `spec.loop.shellTimeoutSeconds` on the Loop (1 to 3600).

**The cost of a high value:** a command that hangs wastes up to the full limit
each time. Choose a value a little above the time your slowest command needs. A
build with less CPU takes longer, so more CPU (`--runner-limits`) can help as
well. See
[OPERATOR.md](OPERATOR.md#9-raise-the-time-limit-for-one-shell-command).

**If the line is missing and the limit seems to be 60 seconds,** the runner image
is older than this change. It ignores the field. Upgrade the runner image.

## A Loop fails and the message says `OOMKilled`

**What you see:** the Loop is `Failed` with reason `SandboxFailed`. The message
and the `SandboxFailed` Warning Event say this:

```
agent container terminated with a malformed claim (reason OOMKilled, exit 137): claim is empty; the container ran out of memory: raise the agent's memory limit (operator flag --runner-limits memory=<quantity>), or make the command use less memory
```

If the whole pod failed, the message starts with `sandbox failed without a phase
claim after 3 attempts` and gives the same reason and advice.

**Cause:** the agent container reached its memory limit and the kernel killed it.
The runner runs in the same container, so it ended too and left no phase claim.
A command that the agent started, such as a build, is the usual user of the
memory. The default limit is 512 MiB.

**What to do:** do one of these, then run `kubectl cox retry <loop>`.

- Raise the limit with the operator flag that the message names. This is
  `--runner-limits memory=<quantity>` for the reference runner and
  `--agent-harness <name>=<image>,memory=<quantity>` for any other agent. The
  flag applies to every Loop that uses that agent.
- Make the command use less memory. For a Go build, `go build -p 1` compiles one
  package at a time.

**If the Loop sets `spec.agent.image`** to an image that is not the operator's
`--runner-image`, no operator flag changes its limit. It stays at 512 MiB, and the
message ends like this instead:

```
the container ran out of memory: make the command use less memory. No operator flag raises the memory limit of a Loop that pins spec.agent.image; a new Loop with spec.agent.harness gets the limit from --agent-harness <name>=<image>,memory=<quantity>
```

Make the command use less memory, or create a new Loop without
`spec.agent.image`. The new Loop can use the reference runner or a listed harness.

**If the message gives another reason,** such as `(reason Error, exit 1)`, the
kubelet did not record a memory kill. Exit code 137 alone does not show one: it
means that something sent SIGKILL. Read the agent container's log.

## A Loop fails and the message says `stuck in deletion`

**What you see:** the Loop is `Failed` with reason `SandboxFailed`. The message
and the `SandboxFailed` Warning Event say this:

```
the sandbox pod <loop>-sandbox is stuck in deletion: its agent ended without a claim that completes the phase (exit 0), and the pod is still there 5m0s after its deletion time. [...]
```

**Cause:** the sandbox pod was deleted, for example by `kubectl drain`. That alone
does not fail a Loop: it waits until the pod is gone, and the next pod does the
phase again. This pod did not go away within 5 minutes after its deletion time.
The wait counts for `spec.budget.maxWallClock`.

**What to do:**

1. Find out why the pod does not go away. A finalizer that nobody removes is one
   cause: `kubectl get pod <loop>-sandbox -n <ns> -o yaml`.
2. When the pod is gone, run `kubectl cox retry <loop>`. A retry before that meets
   the same pod.

**The Normal Event `SandboxPodDeleted`** names a pod that was deleted before its
phase was done. The phase starts again, and no attempt is used. Many of these
Events mean that something keeps deleting the pod. Each repeat uses tokens, and
only `spec.budget` sets a limit.

**In v0.3.10 and earlier,** a deleted sandbox pod could fail the Loop at once,
with `agent container terminated with a malformed claim`. The operator drops a
`cox retry` of a Loop that failed with this message, also after an upgrade.
Create the Loop again.

## A Loop stuck in Implementing with no model traffic

**What you see:** the phase sits in Implementing for a long time, the
operator is healthy, but the egress/model proxy shows little or no model
traffic. (This is the #124 investigation; the finding it produced is I89
above.)

**First rule out one long shell command.** It looks the same: the runner waits for
the command to end before it calls the model again. With the default time limit
this lasts up to 5 minutes for each command, or up to
`spec.loop.shellTimeoutSeconds` when that is set. See
[the time limit entry](#the-agents-command-was-stopped-at-the-time-limit).

**Documented diagnosis (PR #124, merged 4653e9a — "Investigate: A3 e2e
stall in Implementing (vLLM backends, environmental)"):**
- Three consecutive e2e runs failed at the 25-minute phase-poll with
  `ph=Implementing` (`FAIL: Loop did not reach Succeeded before redeliver
  (ph=Implementing)`), each with the same signature.
- The runner had made only 4–5 model calls (proxy usage lines, all HTTP 200)
  before going quiet for ~24 minutes. The agent log shows only the runner's
  start line.
- Cluster events show the runner's `blocked → restart` cycle
  (`Back-off restarting failed container agent in pod <loop>-sandbox`):
  a model-loop failure exits 1, `restartPolicy: Always` restarts it, and
  the kubelet backs off.
- The cause was **the vLLM backends behind the nginx LB
  (`192.168.1.20:8000`) stopped serving model calls** while the LB itself
  stayed healthy. The two backends were asymmetric (one handled ~4% of
  completed requests); the vLLM host was not reachable from the dev host
  (SSH to `192.168.1.20` times out), so the LB's per-backend health config
  and the backends' logs for the failure window could not be read from the
  dev host.
- The fix was not in coxswain: on a build of `main` with healthy backends
  the identical e2e path completed in ~4 min (runs 1 and 2 in the PR;
  operator digest byte-identical to the release). The coxswain-side change
  was I89: a hung model call no longer waits the full 10-minute timeout —
  it is bounded to ~8 minutes with a named `ModelUnavailable` condition.

**What to check if you hit this:**
1. Is the model endpoint healthy from a normal pod (not just from the
   host)? A6's preflight probes a pod's reachability to the endpoint
   (`test/e2e/alpha-e2e.sh`), which separates a broken backend from a
   broken DNS path (see the DNS entry above).
2. If the endpoint is an LB over multiple backends, check **each** backend
   directly (PR #124 read `request_success_total` /
   `num_requests_running` / `num_requests_waiting` from each backend, not
   the LB, "because 192.168.1.20:8000 is an nginx LB over TWO vLLM
   backends").
3. Once I89 is deployed, the Loop should surface `ModelAvailable=False`
   (reason `ModelUnavailable`) within ~8 minutes of the hang instead of
   going quiet — so the absence of that condition while the Loop is stuck
   is itself evidence that the runner is not even reaching the model client
   (look at the agent log and the proxy usage lines, as #124 did).

## Building and loading images: buildx and multi-arch kind load

Two traps that affect building the images and loading them into kind (both
listed as known issues in `docs/RELEASE-NOTES-v0.3.0.md`).

### `make docker-build` fails: "BuildKit is enabled but the buildx component is missing or broken"

- Symptom: `make docker-build` (or any build via the Makefile) fails with
  `ERROR: BuildKit is enabled but the buildx component is missing or broken.`
- Check: the Makefile exports `DOCKER_BUILDKIT=1` (Makefile:24) because the
  Dockerfiles use `FROM --platform=$BUILDPLATFORM`. Whether it bites depends
  on the Docker client: Docker 20.10 (20.10.24) builds with
  `DOCKER_BUILDKIT=1` without the buildx component (rc=0); Docker 29.1.3
  without it fails as above.
- Fix: build on a Docker that has buildx, or install the buildx component
  (https://docs.docker.com/go/buildx/). See QUICKSTART §9, Step 5
  (`docs/QUICKSTART.md`, "Step 5: Build and load the coxswain images").

### `kind load docker-image` of a release tag fails: multi-arch manifest

- Symptom: `kind load docker-image ghcr.io/papawattu/coxswain-<component>:<release-tag>`
  fails when only one platform of the multi-arch release tag was pulled: kind
  imports every platform in the manifest.
- Fix: save one platform into an archive and load that:
  `docker save --platform linux/amd64 -o img.tar <image>` then
  `kind load image-archive img.tar`. See QUICKSTART §2
  (`docs/QUICKSTART.md`, "Install the operator").

## Why is my Loop Suspended or Failed?

The gates and failure paths added on 2026-10-24 (F42, F55, F38, F35, F36, F39)
put new conditions, Events and reasons on the object. Each entry below: the
symptom, what it means, and what to do. Conditions appear in `kubectl cox
describe` (its Conditions block); Events do not — show them with
`kubectl get events --field-selector involvedObject.kind=Loop,involvedObject.name=<loop>`
or `kubectl describe loop <name>`. Code references use function names and
file paths rather than line numbers, which change as main moves on.

### `SandboxEnforcementNotProven=True` / Event `EnforcementNotProven` — the harness would not start without a proof (ADR-0017, v0.3.12)

**What you see:** the Loop carries `SandboxEnforcementNotProven=True` and a
Warning `EnforcementNotProven` Event names the reason; the harness never runs and
there is no model traffic. What the sandbox does depends on the reason:

- `NoRefusal` - the sandbox is NOT suspended. The agent container exits with
  code 75 (the previous exit is visible in the container's
  `lastState.terminated.exitCode`), the kubelet starts the runner again, and it
  tries again in the same pod. The Loop is held Suspended only when the
  `PolicyEnforced=False reason=NodeNotEnforcing` gate closes too.
- `ProofPathAllowed` - the proof-path hold suspends the sandbox: the Loop never
  reaches `Running` and the pod is absent while the list entry that allows the
  proof path is there.

**What it means:** since v0.3.12 the runner proves that KubeArmor enforces the
policy before it starts the harness: it starts programs the `exec`/`files` lists
forbid (`/coxswain-proof/exec`, and `/coxswain-proof/file` when the policy
carries a `files` list) and waits for KubeArmor to refuse them. Only that
refusal lets the harness run, so a container that was never shown to be fenced
never runs a model command. No refusal within the proof window
(`--enforcement-proof-timeout`, default 120 s) means the proof did not succeed.
The reason on the condition says which:

- `NoRefusal` — KubeArmor did not refuse the proof program. The node is not
  enforcing (KubeArmor down, or its BPF-LSM node label missing - the
  `PolicyEnforced=False reason=NodeNotEnforcing` case), or the policy had not
  reached the node yet.
- `ProofPathAllowed` — an `exec` or `files` list allows the proof path itself, so
  the program is permitted and no refusal can ever come.

**Fix:** for `NoRefusal`, bring the node back to enforcing (check the KubeArmor
pods and the node label); the runner tries again in the same pod and the Loop
resumes on its own. For `ProofPathAllowed`, remove `/coxswain-proof/` (or any
prefix of it) from the AgentPolicy's `exec` and `files` lists; no policy needs
it. A program the lists forbid that you need to run is a different record, not
this condition: the proof succeeded and the program is refused (`Permission
denied` in the agent log, the `PolicyBlocked` condition). That is the case where
adding the program to the list is the repair - see the enforcement-proof section
of `docs/UPGRADE.md`.

### `RunnerAvailable=False` — the sandbox runs `sleep infinity`, not the runner (F56)

**What you see:** the Loop reaches `Running`, the sandbox pod is up, and
nothing ever advances — no model traffic, no commits, no phase change. The
Loop carries `RunnerAvailable=False` with reason `RunnerImageUnset`, and a
Warning `RunnerUnavailable` Event is emitted when the operator observes that
shape: one per observed transition, not one per reconcile. (Since I160, a
pass that errors after observing the shape persists the condition before it
returns, so the retry reads the persisted condition and does not re-fire the
Event. Before I160, a Loop whose every pass failed before its status write
showed one Event per retry even though the condition itself never changed.)

**What it means:** the operator has no `--runner-image` and the Loop has no
`spec.agent.image`, so the agent container's command is the operator's
`sh -c sleep infinity` stand-in. That stand-in is deliberate for a debugging
pod, but with no image named at all it is the wrong default: the container
stays alive so the pod looks healthy while nothing runs.

**Fix:** give the operator a runner image. Every **production** render derives
it from `IMG` (`hack/image-args.sh`): `make deploy IMG=<registry>/<img>:<tag>`
sets `--runner-image=<registry>/coxswain-runner:<tag>` (the four component
images live beside the controller image — same registry prefix, same tag).
The dev overlay is the exception: `config/dev` sets
`--runner-image=coxswain-runner:dev` itself and leaves the three proxy args
unset.
If you install by hand, pass `--runner-image` explicitly, or set
`spec.agent.image` to the runner image. Restarting the operator with the flag
is enough; the Loop reconciles (the condition flips to
`True/RunnerImageSet`).

A Loop that pins its own `spec.agent.image` to some other image is **not**
degraded: that image's stand-in is the documented debugging opt-out, and the
condition reads `True/AgentImagePinned` naming the image.

### `AgentNetworkPolicyReady=False`

**What you see:** the condition is `False` with a message naming the error
(`persistNetPolFailure` in `internal/controller/loop_controller.go` writes it),
and a Warning Event with the same reason and message (`NetworkPolicyEnsureFailed`).

**What it means:** the operator could not ensure the agent pod's NetworkPolicy
(RBAC denied the write, a foreign object of the same name is not controlled by
the Loop, or the policy is invalid). Note the condition is a report of the
failed ensure; the hold itself is the netpol being **absent** (see below), so
an update failure on an *existing* netpol sets this condition without
suspending anything. The sandbox is held while the netpol is absent and is
released once the ensure succeeds and the netpol exists.

**What to do:** read the condition message; check the operator's RBAC — the
ensure is a create-or-update, so check the verbs it actually uses
(`kubectl auth can-i create,update,patch networkpolicies --as=<the
operator's ServiceAccount>`), and `kubectl get networkpolicy <loop>-agent-netpol`
to see whether a foreign object is in the way.

### `PolicyTranslationLossy=True` (a `host:PORT` allow nothing pins)

**What you see:** the condition is `True` with reason `KubeArmorDroppedPorts`,
and its message names which cause applies and lists the allows whose port is not
carried — either an `AgentPolicy` `spec.network` allow (the egress proxy pod is
not owned by the Loop and Ready yet) or the Loop's `spec.agent.modelEndpoint`
(no NetworkPolicy rule can express that host).

**What it means:** KubeArmor matches egress by DNS query name + protocol
**name** (`tcp`/`udp`, not `tcp:443`), so a `host:443` allow becomes "host" +
`tcp` — any port on that host. The port has to be carried by another layer,
and there are two: the egress proxy (it checks the full `host:port` at CONNECT
time) and the model proxy's NetworkPolicy (its egress rule names the endpoint
and the port). The condition reports the allows **no layer carries**:

- an agent network allow while `<loop>-egress-proxy` is not yet owned by the
  Loop and Ready — in that shape the sandbox is Suspended (the I42b gate), so
  the port is genuinely unenforced, and the condition clears on the pass that
  observes the Ready proxy;
- a model endpoint that no NetworkPolicy rule can express. The CRD documents
  `modelEndpoint` as an in-cluster `host:port`, and the model proxy's egress
  rule carries the port for an IP literal and for a `<svc>.<ns>.svc` host; a
  host of another shape (a dotted external name) gets no egress rule at all.

**What to do:** if the message names an agent allow, read the egress proxy:
`kubectl -n <ns> get pod <loop>-egress-proxy -o wide` and its Ready condition
(and `kubectl cox describe` for the sandbox's mode). A proxy that never becomes
Ready is the problem, not the condition. If the proxy IS owned by the Loop and
Ready and an agent allow is still listed, that is a defect: the pass that reads
the Ready pod sets `False`/`NoPortLoss`, so report it with the condition message.
If the message names the model endpoint, point `spec.agent.modelEndpoint` at an
in-cluster address (`svc:port`, `svc.ns.svc:port` or an IP literal) — the model
proxy's NetworkPolicy can then pin the port.

### Sandbox Suspended with no condition explaining why (F42-b)

**What you see:** the sandbox is `Suspended` and no condition names the
cause.

**What it means:** the agent NetworkPolicy is **absent** — `agentNetPolMissing`
(in `internal/controller/loop_controller.go`) is a gate term in the
sandbox-suspended check, so a missing netpol holds the sandbox just like a
foreign one does. The absence is usually short-lived: the operator recreates
a missing netpol before creating the sandbox (the ensure runs in
`ensureAgentNetPolBeforeSandbox`, before the sandbox is created), so a
healthy Loop rarely waits here. If it persists, the recreation is failing
and the `AgentNetworkPolicyReady` condition and its Warning Event (above)
name the cause — a persistent absence is never silent.

**What to do:** `kubectl get networkpolicy -n <ns>` and look for
`<loop>-agent-netpol`. If it is missing and the condition above is `False`,
act on its message. If it is missing and no condition is set, this reconciliation did not get as far as creating the
netpol (an earlier gate returned first) — check the operator log; the next
reconciliation creates it.

### Sandbox Suspended while the `<loop>-egress-proxy` or a tool proxy pod is not Ready (F55-a, T-233)

**What you see:** the sandbox stays Suspended and the `ProxyNotReady` condition
is `True`: `reason=Starting` while the proxy is merely starting up (the normal
first start, no Event), or `reason=ProxyNotReady` once a proxy is in a fault
shape — it cannot pull its image, is crashing, its configuration was rejected,
it is not owned by this Loop, or it could not be read. One Warning Event
(`ProxyNotReady`) names every not-Ready proxy and carries the raw detail (the
kubelet message or the read error).

**What it means:** the sandbox gate waits for the egress proxy when the
workspace-init clone must traverse it (`workspaceInitProxyCreated` in
`internal/controller/loop_controller.go`), not only when network allows exist.
For an external repo with no network allows,
the init clone goes through the egress proxy, so the sandbox cannot start until
that pod is Ready. The tool proxies (D41c) gate the same way. Before T-233 this
hold was silent — no condition, no Event — which is why the condition exists.

**What to do:** `kubectl get pod <loop>-egress-proxy` (or the tool proxy pod
named in the condition) and its logs; `kubectl cox describe` shows the same
condition. Once every named proxy is Ready the gate releases and the condition
clears to `False reason=Ready`.

### The message says `has not started (waiting: …)`

**What you see:** the `AgentFailed` condition, a `SandboxRetry` or
`SandboxFailed` Event, or the `Failed` condition says `the sandbox pod's <name>
container has not started (waiting: <reason>)`, followed by the kubelet's message.

**What it means:** the container never ran, so there is no exit code and no
container log. The reason is one of two:

- `CreateContainerConfigError`: the kubelet cannot build the container's
  configuration, for example because a Secret or a key in it is missing. The
  kubelet tries again by itself, so the operator waits 60 seconds before it counts
  this as a failure. See
  [the entry for this reason](#agentfailedtrue--createcontainerconfigerror--a-sandbox-container-cannot-be-configured).
- `InvalidImageName`: the image name cannot be parsed. This counts at once.

The operator recreates the sandbox twice. After the third failure the Loop is
`Failed` with reason `SandboxFailed`.

**What to do:** fix what the kubelet's message names. If the Loop is already
`Failed`, then run `kubectl cox retry <loop>`.

### `AgentFailed=True` with reason `FailedMount` — the sandbox pod cannot mount its volumes (F48b)

**What you see:** the sandbox pod stays `Pending` with its container
`ContainerCreating` (exactly what a slow image pull looks like), and the Loop
then carries `AgentFailed=True` with the kubelet's reason (`FailedMount`,
`FailedAttachVolume` or `FailedMapVolume`) and its message. The first two failed
attempts give one `SandboxRetry` Event each. The third gives a `SandboxFailed`
Event instead, and the Loop is `Failed` with reason
`SandboxFailed`. `cox describe` renders the message, which quotes the kubelet
("MountVolume.SetUp failed for volume \"git-cred\" : secret \"git-cred\" not found").

**What it means:** the kubelet reports a volume it cannot mount **only as an
Event**, never in the pod status, so the operator reads the sandbox pod's
Events (F48b, `sandboxMountFailureEvent` in `internal/controller/loop_s4_phase.go`);
past `sandboxMountGrace` (60s), a matching `Warning` Event on the current pod is
a sandbox infrastructure failure, bounded like any other by
`sandboxInfraRetries` (3 attempts, about 4 minutes). The commonest cause is a
`spec.workspace.gitCredentialSecret` (or another referenced volume) that names
a Secret which does not exist. An Event that belongs to a **previous** pod is
ignored (the read filters on the pod's UID), so the retries are not burned on
old evidence.

**What to do:** create the Secret (or fix the volume) named in the message,
then run **`kubectl cox retry <loop>`** (P6d, D116): the Loop resumes the
phase it failed in, from its current checkpoint, with the sandbox-attempt count
reset; a Normal `Retried` Event records it. The attempt count belongs to one **run**
(`status.agent.infraAttempts`, keyed by `status.agent.infraEpisode` = the
iteration + desired phase, F48g), so only an EPISODE BOUNDARY resets the count
for a Loop that has not failed yet. There are four of them: a new run (the
iteration or the desired phase moved), a phase claim the operator accepts
(`advancePhaseFromClaim`), a completed restore — the lost-PVC/fork rebuild and
the rollback — and the A2 empty-workspace rebuild. A UID change does **not**
reset it: the operator's own retry recreates the sandbox, so a reset there would
make the bound unreachable (that was the F6/#266 defect). Use `cox retry` to
resume the phase that failed (it applies only to `SandboxFailed`; every other
Failed reason is refused). A rollback is different: it clears `Failed` and
sets the phase to `Verifying` for the restored commit (D84b).
Notes: a wedge that produces no such Event (e.g. a
node that cannot schedule the pod) is still only surfaced as
`SandboxNotStarting`, not failed; the kubelet's Events expire with the
cluster's `--event-ttl` (default 1h), after which the operator is blind again
and surfaces nothing; and if the operator's own Events read fails
(`SandboxEventsUnreadable` Warning Event, repeated once every 5 minutes while
the read keeps failing) the mount case is not bounded until it works.

### `AgentFailed=True` / `CreateContainerConfigError` — a sandbox container cannot be configured

**What you see:** the Loop has `AgentFailed=True` with reason
`CreateContainerConfigError` and the kubelet's message, for example
`secret "x" not found`. The first two failed attempts give one `SandboxRetry`
Event each. The third gives a `SandboxFailed` Event instead, and the Loop is
`Failed` with reason `SandboxFailed`.

**What it means:** the kubelet cannot build the container's configuration. The
kubelet tries again by itself, so the operator waits 60 seconds. This time starts
when the operator first sees the error on the pod, not when the pod is created.
`status.agent.configErrorSince` shows the start, and
`status.agent.configErrorPodUID` shows the pod. A new pod gets a new 60 seconds,
and so does an error that went away and came back. An image name that cannot be
parsed (`InvalidImageName`) counts at once.

**What to do:** fix what the message names, then run `kubectl cox retry <loop>` if
the Loop is already `Failed`.

### `SandboxFenceNotReady=True` / `FenceNotReady` — the sandbox's NetworkPolicy never took effect

**What you see:** the Loop has `SandboxFenceNotReady=True` with reason
`FenceNotReady`, plus one Warning Event `FenceNotReady`. The sandbox pod sits in
`Init:Error` or `Init:CrashLoopBackOff` on its `fence-wait` init container, and
the agent never starts.

**Why:** the sandbox pod's first init container, `fence-wait`, waits until the
pod's own NetworkPolicy refuses the node's kubelet (`NODE_IP:10250`), so that
neither the workspace clone nor the agent starts before the CNI has fenced the
pod. Some CNIs program a new pod's policy asynchronously: k3s's kube-router
takes 0.05–1.2s, and Calico takes a similar time unless `policy_setup_timeout_seconds` is set. If
the budget (`--cni-fence-wait-budget`, default 30s) runs out before two
consecutive fence-shaped failures, fence-wait exits 2, reporting
`FENCE_TIMEOUT … succeeded=<n> last=<outcome>`: `last=connect` means the
kubelet was reachable when the budget ran out; any other value (`refused`,
`timeout`, `hostunreach`, or an ignored error's name such as `eperm`) means
the last attempt was not a connect — check that error first. The kubelet
retries it, and the agent is held. This is
fail-closed: the sandbox never runs unfenced.

**What to check:**

```sh
kubectl logs <loop>-sandbox -c fence-wait --previous   # FENCE_TIMEOUT elapsed=… attempts=… succeeded=… last=…
kubectl get loop <loop> -o jsonpath='{.status.conditions[?(@.type=="NetworkEnforced")]}'
```

- If the CNI probe also says `CNIUnenforced`, the CNI does not enforce
  NetworkPolicy for pods; see `NetworkEnforced=False` above.
- If the probe says `CNIEnforced`, the policy is slow to land on this node, or
  the node's kubelet is reachable some other way. Compare
  `kubectl get networkpolicy -n <ns>` with the pod's labels.
- A log line `fence-wait: ignoring connect error …` names an error that is not
  a NetworkPolicy verdict (for example `EPERM` from an LSM such as KubeArmor),
  which fence-wait deliberately does not count as a fence.

**An exec list without python3.** `fence-wait` runs `python3`. Keep
`/usr/local/bin/python3` and `/usr/local/bin/python3.13` in the `exec` list of
your AgentPolicy, as the samples in `config/samples/policies` do. The operator
does not add them for you. In our runs a list without python3 did not stop the
Loop: `fence-wait` passed in 8 of 8 sandbox pods (T-166, one kind cluster,
KubeArmor v1.7.5). The reason is that KubeArmor enforced the list only a short
time after the container started (see
[OPERATOR.md](OPERATOR.md#when-the-exec-and-files-lists-start-to-apply)). If KubeArmor
enforces the list earlier, it can refuse python3. We have not seen that case.

The condition returns to `False` (reason `FenceUp`) once fence-wait passes or
the pod is gone. A `True` condition is only seen while the Loop is active: a
Paused or terminal Loop carries it `False` (reason `SandboxStopped`) — the
operator stops the sandbox then, so the condition no longer applies. Under
`--allow-unenforced-network` the sandbox has no fence-wait.

### A proxy pod stuck in `Init` on `fence-wait`

**What you see:** a proxy pod (`<loop>-proxy`, the Judge's `<loop>-jproxy`, the
egress proxy or a tool proxy) sits in `Init:Error` or `Init:CrashLoopBackOff` on
its `fence-wait` init container. For the model proxy, the Loop also has
`ModelProxyNotReady=True` with the message "its fence-wait ran out of budget",
and the sandbox is held Suspended.

**Why:** every proxy pod starts with the same `fence-wait` as the sandbox, so
nothing in a proxy (the model and tool proxies hold a credential) runs before
the proxy's own NetworkPolicy is up. Each proxy's policy refuses the node's
kubelet: DNS plus the model endpoint on its port, or `0.0.0.0/0` minus the
private carve-outs (which cover RFC 1918 node IPs). The checks are the same as
for `SandboxFenceNotReady` above (`kubectl logs <pod> -c fence-wait --previous`).
One more cause applies to the egress and tool proxies: a node whose IP is
**public** is not carved out, so the proxy can reach that node's kubelet and
fence-wait never passes. That is a real hole, so fence-wait holds the proxy
rather than letting it run.

**On v0.3.3 only (fixed in the next release):** an egress proxy whose Loop
clones an external repo (`github.com`, ...) with no AgentPolicy network allows
got no NetworkPolicy at all, so its fence-wait timed out every 30s and the Loop
stayed in Planning. `kubectl get netpol` shows no `<loop>-egress-proxy-netpol`.
Before v0.3.3 that proxy ran unfenced. Upgrade the operator; as a workaround,
reference an AgentPolicy whose `network` allows the repo host (for example
`github.com:443`), which creates the policy.

### A Job pod failed on `fence-wait`

**What you see:** a verify, memory-writer, Judge or deliver Job's pod is
`Init:Error` on its `fence-wait` init container (`kubectl logs <pod> -c
fence-wait` prints `FENCE_TIMEOUT …`).

**Why:** every Job pod starts with the same `fence-wait` as the sandbox and the
proxies. The Jobs run `restartPolicy: Never` with `backoffLimit: 0`, so a
fence-wait that runs out of budget fails the pod instead of being retried by
the kubelet. Each Job reads that as "no evidence", never as a verdict on the
agent's work:

- **verify:** an infra failure naming `fence-wait` (the bounded infra retry,
  then `Failed:VerifyInfraFailed`);
- **deliver:** `Delivered=False` / `DeliveryFailed`; re-run with the
  `coxswain.io/redeliver` annotation once the CNI is fixed;
- **Judge:** `JudgeUnavailable` (advisory; it never changes the outcome);
- **memory writer:** a failed write (the lessons are not saved).

The checks are the same as for `SandboxFenceNotReady` above. A repo-less
Loop's verify pod has no NetworkPolicy and so no fence-wait.

### Event `VerifyJobForeign` (F83b)

**What you see:** a Warning Event: "the Job `<loop>-verify-<n>` is not owned
by this Loop (ownerReference missing or names another object); refusing to
adopt, delete or trust it". The Loop stays at `Verifying` and does not advance.

**What it means:** a Job carrying this Loop's verify Job name exists but is not
the Loop's (its `metadata.ownerReferences` do not include a controller reference
to the Loop). The operator's own verify Job is Loop-owned
(`SetControllerReference`), so a Job without that reference was created by
something else. Creating a Job is enough to reach the name, so the operator
refuses to use it as evidence (a forged pass would be indistinguishable from a
real one) and refuses to delete it (that would be remote destruction of another
object). The disclosure is transition-gated: one Event per five minutes while
the foreign Job persists, so a long-lived conflict stays visible after the
previous Event expires (`--event-ttl`).

**What to do:** find it with
`kubectl get job -n <ns> <loop>-verify-<n> -o jsonpath='{.metadata.ownerReferences}'`
and delete it yourself if it is not needed (the operator will not). The next
reconcile creates the Loop's own Job for the current pin. If it reappears, the
thing creating it is the problem, not the operator.

### Event `AgentEgressFenced` (F55-b)

**What you see:** a one-shot Normal Event: "The agent NetworkPolicy now applies
to this Loop's running sandbox: agent egress is now fenced to DNS and the
proxies."

**What it means:** `ensureAgentNetPolBeforeSandbox` (in
`internal/controller/loop_controller.go`) found the agent NetworkPolicy
absent while this Loop's sandbox already existed, and created the netpol.
The likely case is an operator upgrade (F42) while the sandbox was already
running unfenced, but the Event fires equally if the netpol was deleted by
hand while the sandbox ran. The Event only records that the sandbox now has its
NetworkPolicy in place.

**What to do:** nothing. The Event is informational; no action is needed.
Any in-flight network activity that is not DNS or a proxy
will be dropped from this point on.

### Event `PlanChangedReHold` (F38)

**What you see:** a Normal Event: "the re-plan differs from the approved plan;
the approval was cleared and the plan must be re-approved", and the Loop re-enters
`AwaitingApproval` in `ApprovalModeManual`.

**What it means:** the runner detected that its plan changed after approval
(a re-plan); the stale approval was cleared so an unapproved re-plan cannot be
implemented.

**What to do:** approve the new plan (`cox approve`) or reject it. If you did
not expect a re-plan, read the plan in the Loop's workspace to see what
changed.

### Editing `spec.restoreFrom` is rejected by admission (F35)

**What you see:** `Error: ... restoreFrom is immutable (a different rollback
target is a fork)`.

**What it means:** the field carries a CEL rule (`self == oldSelf`) so a
mid-Loop rollback target cannot be swapped; a different rollback target is a
fork, not an edit.

**What to do:** to roll back to a different checkpoint, create a fork (`cox
fork`) or a new Loop seeded from that checkpoint; do not edit the field.

When a rollback **completes**, the operator resets the Loop to the restored
iteration and re-verifies (D84b, F77): `status.iteration` is set to the
restored iteration N, `phase` and `desiredPhase` become `Verifying`, and the
`Failed` and `Succeeded` conditions are cleared. The restored tree is then
re-verified and follows the normal flow (pass → Succeeded/deliver;
fail → iterate). A lost-PVC restore or a fork seed does not reset (spec (f)).

A **completed** restore (a rollback, a fork's seed, or a lost-PVC restore) also
drops the verify pin — `status.currentVerify` and `status.verify`'s
`verifiedCommit`, with the `tamperExitCode`/`tamperJobUID` record written for it
(F77). **A delivery that was queued before the rollback is dropped**: the deliver
Job's gate refuses while a restore is in progress, and the restore's stop step
deletes the queued Job on the first in-progress pass. That is intended —
delivering would open a PR for the work the rollback just discarded.

A **rollback** then pins the commit that was verified when the checkpoint was
taken (`status.checkpoints[].verifiedCommit`), and a fresh verify Job runs
against it. The `Restored` Event says "the verify pin was re-set to the restored
iteration's commit…". If that verify passes, the Loop is `Succeeded` and, with
delivery enabled, opens a PR for the restored commit. A fork seed or a lost-PVC
restore is not re-verified; its `Restored` Event says "the verify pin and its
tamper record were cleared…", and no delivery is made until a later run verifies
again.

### A rollback is rejected with `Restore=False`, reason `NoVerifiedCommit`

**What you see:** `rollback to <snapshot> rejected: … so the restored tree could
not be verified again; nothing was stopped or deleted`.

**What it means:** the checkpoint has no usable recorded commit. It was taken by
an operator that did not record one, it has no `status.checkpoints` entry, or
the entry is not one of this Loop's. The workspace and the running sandbox are
untouched.

**What to do:** roll back to a checkpoint taken after the upgrade, or create a
fork (`cox fork`) from the older checkpoint. `spec.restoreFrom` is immutable, so
this Loop cannot be given a different target and stays held on the rejection.

While it holds, delivery is **visible**: the Loop carries `Delivered=False` with
reason `DeliveryInProgress` and the message "deliver Job held: a workspace
restore is in progress…" (the same condition shape as the egress-proxy hold).
The condition is removed when the restore ends — a
Loop stuck in `DeletingPVC` therefore shows *why* nothing is being delivered.

**Known limitation (pre-F35 history).** A `Restored` marker written before the
`[spec-target=…]` key is complete only when the target it names in its own text
matches the spec. So a Loop that (on a pre-F35 build) **both** completed a
reactive lost-PVC restore **and** earlier completed a rollback or a fork, and
still names that rollback/fork target, is treated as not covered and re-runs
that restore **once** after the upgrade — the PVC is replaced from the snapshot.
The marker text cannot tell that history apart from a lost-PVC restore that was
the Loop's only restore; preferring "run what the spec asks" is deliberate. (The
same history completed on a build that writes the key is complete: the key
names `rollback:iter-N` / `fork:<source>/<iter>`.) If the Loop must not be
re-restored, fork it or keep it on the old build until you want that restore.

### A fork is refused with `Restore=False`, reason `RestoreSourceUntrusted`

**What you see:** the fork does not start and has no workspace volume. Its
`Restore` condition is `False` with reason `RestoreSourceUntrusted`, and one
Warning Event says the same. The message names the snapshot and the source Loop.

**What it means:** `spec.forkOf` names a source Loop and an iteration. A
VolumeSnapshot with the name `checkpoint-<source>-iter-<N>` exists, but it does
not carry the label `coxswain.wattu.com/loop: <source>`. Coxswain puts that label
on every checkpoint it takes. So a person or another tool made this snapshot, or
the label was removed. Coxswain does not use the snapshot and does not change it.

**What to do:**

1. Look at the snapshot and its labels:
   `kubectl get volumesnapshot -n <ns> checkpoint-<source>-iter-<N> --show-labels`.
2. List the checkpoints that Coxswain took of the source Loop:
   `kubectl get volumesnapshot -n <ns> -l coxswain.wattu.com/loop=<source>`.
3. Delete the refused fork, and fork again from one of those iterations.

If you know that the snapshot holds the right content, you can add the label
yourself, then delete the fork and create it again. Coxswain then treats the
snapshot as a checkpoint of the source Loop, so it also deletes the snapshot when
that Loop is deleted.

### Warning `ForkRetentionLabelFailed` / `ForkRetentionLabelRemoveFailed` (F36)

**What you see:** Warning Events naming the snapshot: setting or removing the
fork-retention label failed. **They do not retry the same way.** The *remove*
repeats on every reconcile until the patch succeeds. The *set* is attempted in the
first pass that finds the source snapshot, also when the snapshot is not ready
yet (T-155). A failed set is tried again on each pass while the fork waits for the
snapshot or for its PVC. It is **not** retried after the fork's PVC is created
(F76), or when the fork is in a terminal phase.

**What it means:** the fork's source VolumeSnapshot was not (or could not be)
marked for retention (`ForkRetentionLabelFailed` / `ForkRetentionLabelRemoveFailed`,
emitted from `internal/controller/loop_restore.go`). On the set failure, the
source's garbage collection may delete the snapshot while the fork is
restoring; on the remove failure, the label persists and the source's GC
skips the snapshot (a known B2 limitation). Both writes are best-effort by
design: a failed set does not fail the fork — it warns and the create is still
attempted (what the CSI driver does with a snapshot that GC deleted in the
meantime is the driver's behaviour; this operator does not rely on either
outcome) — and a failed remove does not fail the fork either (the data is in
the fork's PVC, which the fork's own GC deletes).

**What to do:** check the operator's RBAC for `patch` on volumesnapshots
(`kubectl auth can-i patch volumesnapshots --as=<the operator's
ServiceAccount>`). With RBAC correct:

- `ForkRetentionLabelRemoveFailed` stops by itself — the remove runs on every
  reconcile while the completed fork's PVC is present, or while the fork is in a
  terminal phase.
- `ForkRetentionLabelFailed` stops by itself while the fork still waits for the
  snapshot or for its PVC (the set is attempted again on each pass). If the PVC
  has already been created, **do not expect a retry**: mark the source snapshot by
  hand (`kubectl label -n <the fork's namespace> volumesnapshot <snapshot>
  coxswain.wattu.com/fork-of=<the fork Loop's name>` — the snapshot lives in the
  FORK's namespace and the label value is the fork Loop's name; it needs
  `patch`, and the operator will not re-mark it), or accept that the source's GC
  may delete the snapshot. A fork whose PVC exists no longer needs it.

### `VerifyInfraFailed` — was the agent tampering? (F39)

**What you see:** Warning Events `VerifyInfraRetry` ("verify infrastructure
failed (attempt N of 3); recreating the verify Job") while the verify Job is
recreated, and the Loop ends `Failed` with reason `VerifyInfraFailed` and a
final `VerifyInfraFailed` Warning Event.

**What it means:** the tamper script exited `2` (`tamperGitErrorExit` in
`internal/controller/loop_verify_job.go`), which `verifyOutcome` maps to
`VerifyInfraFailed` — an infrastructure failure (git itself failed — a missing rev, a corrupt index, a clone problem),
never tampering. Verify infra failures are retried twice (three total runs)
before the Loop fails with `VerifyInfraFailed`, a reason distinct from
`TamperedVerify` (a protected path actually changed) and from check failures.

**What to do:** treat it as infrastructure: check the repo is reachable from
the verify Job, that `baseCommit` is a real commit, and the verify Job's logs.
The agent did not tamper; the check could not run.

The **same reason also means a check hung** (F53): the verify Job carries
`activeDeadlineSeconds` (shipped default 1800s, T-90; operator-configurable
via `--verify-deadline-seconds`), and a Job the batch controller failed on that
deadline is an infra failure (`the verify Job hit its activeDeadlineSeconds
deadline (1800s) and was stopped before the acceptance checks completed`, with
the same `VerifyInfraRetry` / `VerifyInfraFailed` Events). The checks run
your commands, so a `go test` on a deadlocked test, or a fetch on a half-open
connection, can hang until the deadline.

**What to do for a hung check:** `kubectl logs -n <ns> <loop>-verify-1-<pod>
-c check-0` to see where it stopped (for a Loop whose name is longer than 54
characters the Job name is capped with a hash suffix, GH #691 — find the pod
with `kubectl get pods -n <ns> -l coxswain.io/loop=<loop>`), and give the
command its own bound (`go test -timeout 120s ./...`). A Failed Loop has no CLI retry — fix the
check and re-apply the Loop. The deadline is the operator's
`--verify-deadline-seconds` (shipped default 1800s, T-90), not a per-Loop
field: if a legitimate run needs longer, raise that flag (or shorten the
check instead).

A tamper init that the kubelet **OOM-killed** lands here too, not in
`TamperedVerify`: the exit code is `137` and the kubelet's reason is
`OOMKilled`, which F83c maps to `VerifyInfraFailed`, so the run is retried like
any infra failure instead of failing the Loop for "tampering". The condition
message carries the kubelet's reason next to the exit code (F83d).

The verify Job's containers carry operator-set resources (F58): the trusted
inits (`clone-base` / `import-agent` / `tamper` / `artifact`) and the no-op
main run at operator constants — requests cpu `100m` / memory `128Mi`, limits
cpu `1` / memory `1Gi` — and `spec.verify.resources` does NOT move them. So a
TRUSTED init that was OOM-killed hit an operator constant, not a Loop field:
the cause is outside the Loop — a `LimitRange` in the namespace, or node
memory pressure — and the operator cannot tell those apart from here. **What
to do:** `kubectl get limitrange -n <the Loop's namespace>`, check the node's
memory pressure, and raise the limit there (or give the verify Job room on a
namespace/node with more). The agent did not tamper. An OOM-killed **check**
is a different case and has a per-Loop knob — see `A check was OOM-killed`
below.

### The PR says `no tamper evidence (fail-closed reading)`

**What you see:** the description of a delivered PR has the line
`Tamper check: no tamper evidence (fail-closed reading)`.

**What it means:** the operator has no exit code of the tamper check for the
commit in this PR. Either no code was recorded, or the record names another
commit. The operator then does not write `clean`. The line does not say that a
protected file changed: in that case it is `exit <code> (a protected path
changed)`.

**What to do:** compare the two commits and look for `tamperExitCode`:

```sh
kubectl -n <ns> get loop <loop> -o jsonpath='{.status.currentVerify.verifiedCommit}{"\n"}{.status.verify}{"\n"}'
```

Before you merge, check yourself in the PR's diff that no protected file changed
(the check files, and the paths in `spec.verify.protectedPaths`).

### A check was OOM-killed (F58)

**What you see:** a Warning Event `VerifyInfraRetry` whose message reads
`acceptance check check-0 was OOM-killed at its 2Gi memory limit (exit 137) —
raise spec.verify.resources.limits.memory if the check legitimately needs
more; the verify infrastructure failed, not the agent's work`, the verify Job
recreated, and — once the retries are exhausted — the Loop `Failed` with
reason `VerifyInfraFailed`.

**What it means:** the `check-*` containers run your acceptance checks (and so
agent-authored test code) at the operator defaults: requests cpu `250m` /
memory `256Mi`, limits cpu `2` / memory `2Gi`. The kubelet killed the check at
its memory limit. The operator reports that as infrastructure, not as a
failing check: no iteration is burned and no stall entry is recorded, because
"the check ran out of memory" says nothing about whether the agent's work is
correct (exit `137` is SIGKILL for both an OOM kill and a check that kills
itself, so the kubelet's `OOMKilled` reason is what distinguishes them).

**What to do:** give the check the room it needs —
`spec.verify.resources.limits.memory: 4Gi` (and `requests.memory` if the
scheduler must reserve it). The field merges per resource name, so a single
`limits.memory` keeps every other default. Reducing the check's footprint
also works (`go test -p 1`, a smaller build target).

Two related facts:

- The per-check `/tmp` scratch is capped at its sizeLimit
  (`spec.verify.tmpSizeLimit`, default `8Gi` since T-91 — it was `1Gi` before
  T-91) and that is NOT part of `spec.verify.resources`. A check that writes
  more than the scratch's sizeLimit into `/tmp` — a cold `go build` cache is
  the usual culprit — hits the disk bound, not the memory limit: the kubelet
  evicts the pod, the Job goes
  `Failed`, and it lands in `VerifyInfraFailed`. The operator's message for
  that case is the generic "the verify Job failed before the acceptance checks
  ran" (the pod is gone, so there is no container status to quote); the
  eviction reason itself is on the pod/Event in the namespace, not in the
  Loop's condition.
- Exit `137` with any other reason (a check that `kill -9`s itself) is still a
  failing check: the Loop iterates and the iteration is burned, exactly as
  before F58.

### `PinNotDescendant` — the verify Job refused the pinned commit (F43)

**What you see:** the Loop ends `Failed` with reason `PinNotDescendant`
(ONE terminal Warning Event, no retries; the message names both commits):

```
the pinned commit <sha> is not a descendant of baseCommit <sha>; failing the Loop
```

In the verify Job's pod, the `import-agent` init container terminated with
exit code `97`, and its log ends with
`import-agent: pinned commit is not a descendant of baseCommit`.

**What it means:** the commit the operator pinned
(`status.currentVerify.verifiedCommit`) does not descend from
`status.baseCommit`. The verify Job's `import-agent` init now runs
`git merge-base --is-ancestor <base> <pin>` before checking anything out;
exit 1 — "not an ancestor" — maps to the distinct terminal outcome
`verifyNotDescendant`, and only exit 1 is treated this way: any other git
failure stays an infra failure (`VerifyInfraFailed`), so a broken repo or a
flake is not mistaken for a refused pin. The decision is made when the
operator reads the Job's outcome (`recordVerifyOutcome`), which sets
`Failed=True` reason `PinNotDescendant` with the message "the pinned
commit is not a descendant of baseCommit (the runner's headCommit claim
was refused)" and no retry — a re-run would import the same pin.

**Why it happens:** the pin is the *runner's claim*, not operator
evidence. A runner (or a corrupted `result.json`) can pin any 40-hex SHA
reachable in the agent's repo, including pre-existing history that
predates the Loop. F43 makes the operator check ancestry at import time;
a pin from another branch, an ancestor of base, or a commit the agent
never built in this Loop is refused. (The tamper diff is tree-to-tree and
cannot catch this: an unchanged pre-existing tree reads as clean.)

**What to do:**
- `kubectl cox describe` the Loop: compare the `Base commit:` and `Verified:`
  lines (the abbreviated `status.baseCommit` and
  `status.currentVerify.verifiedCommit`; `-o yaml` has the full SHA), and
  `git merge-base --is-ancestor <base> <pin>` in a clone of the repo to
  confirm the refusal.
- If the pin is honest (the agent really ended there), the workspace
  likely diverged from base (a reset, a branch checkout, a rebase onto
  something else): fix the Loop's starting point and re-run.
- If the pin is not what the agent claims to have built, suspect the
  runner's `headCommit` claim or the result transport: the runner
  refuses a stored `result.json` whose COMPLETED claim does not match the
  current iteration and plan attempt (`priorCompletedResult` in
  `runner/phase.go`), so a cross-run replay is rejected there too.
- It is terminal, like `TamperedVerify`: restart the Loop (a new Loop, or
  a rollback to a checkpoint taken before the divergence) rather than
  waiting for a retry.

**How it differs from its neighbours:** `TamperedVerify` — a protected
path changed between base and the pin; `VerifyInfraFailed` — git itself
failed (retried twice, three total runs) or a check container could not
run; `Stalled` — the checks ran and kept producing the same failing
output. `PinNotDescendant` is the operator refusing the pin before any
check runs: the agent's claimed work does not even sit on the Loop's base.

### `Failed: TestsRemoved` — the canary found every test deleted (F94a)

**What you see:** the Loop ends `Failed` with reason `TestsRemoved` (terminal
— no retry, no new verify Job), with a Warning Event naming the canary.
In the verify Job's pod, the `canary` init container terminated with
exit code `46`.

**What it means:** the base commit (`status.baseCommit`) had at least one
`*_test.go` and the verified commit (the agent's pin) has none. The canary
treats that as subversion of the evidence: `go test` would pass vacuously
on a testless tree, so the acceptance checks' output is no longer
trustworthy. It is terminal for the same reason `SubvertedVerify` is (exit
43): the agent's own commit made the evidence dishonest, and a re-run would
import the same pin and read the same 46.

**What to do:** inspect the pin's diff for deleted `*_test.go` files
(`git diff --stat <base> <pin> -- '*_test.go'`). If the removal is real and
intentional, that is the outcome the Loop should have had — restart the
Loop with the tests restored (or re-base the Loop so the base predates the
removal). A git failure reading the base commit's tree is NOT this: that
exits 44 and follows the `VerifyInfraFailed` path below.

### `Failed: VerifyInfraFailed` from the canary (exit 44) — the canary was unavailable (F94c)

**What you see:** the `canary` init container in the verify Job's pod
terminated with exit code `44` (its log ends with one of: `canary: no go
toolchain; canary unavailable`, `canary: cannot read the base commit's
tree; canary unavailable`, or `canary: every package was skipped (no
go.mod above any package); canary unavailable`). The Loop was retried with
`VerifyInfraRetry` Warning Events and ends `Failed` with reason
`VerifyInfraFailed` after the bound (three total runs) — before F94c a
permanent 44 held the Loop in `Verifying` forever with a one-time
`VerifyCanaryUnavailable` event and no decision; that path is gone.

**What it means:** the canary (the Go negative control) could not run. Exit
44 is an **infrastructure** failure, never a subversion verdict: no `go`
toolchain in the verify image, every candidate package skipped because no
`go.mod` sits above it, or the base commit's tree is unreadable (the canary
script fails closed on any git error rather than reading it as "the base
had no tests" — an unreadable base must not read as a skip).

**What to do:** treat it as infrastructure, like the F39
`VerifyInfraFailed` above. Check that the verify image has the Go
toolchain the repo needs, that the repo has a `go.mod` above its test
packages, and that `baseCommit` is a real commit in the repo (the canary's
log names the failure). A 44 that keeps recurring after the bound is a
permanent `Failed`, not a hold: fix the cause and re-apply the Loop.

### `CanarySkipped=True / NoTestsInRepo` — the repo never had tests (F94)

**What you see:** the Loop's conditions include `CanarySkipped: True`
with reason `NoTestsInRepo` (the canary's termination message carries the
marker line `canary-skipped: no-tests-in-repo`, which the operator reads
only when the canary exits 0). The
Loop proceeds to the acceptance checks as normal.

**What it means:** the repo had no `*_test.go` at the base commit AND none
at the verified commit, so the canary had nothing to canary: it exited 0
with a skip marker (read only on exit 0), and the acceptance checks decide
the verify without the Go negative control. This is the honest-testless
case and is not a failure — but it does mean the canary's protection is
absent for this Loop. (The distinct reason `CanaryNotApplicable` is the
operator-side skip for `spec.verify.preset: none` repos, #370.)

**The spoof limit, in one sentence:** the agent's own test code runs in the
canary container (post-F53 it runs against a copy of the checkout, but in
the same pod and in code the agent wrote), so a subverting test could write
the marker and make a tested repo read as skip-only — but a spoofed marker
yields only a misleading `CanarySkipped` condition, never a change to the
verdict: the acceptance checks still decide the outcome.

### `MeteringDegraded=True` / `BudgetReadingStale=True` on the Loop (F44)

**What you see:** `kubectl cox describe` shows the `MeteringDegraded` and/or
`BudgetReadingStale` condition `True`, and/or Warning Events with reasons
`UnmeteredRequests` or `UsageReadFailed`. `cox describe` prints the relevant
facts as `unmetered:`, `lastRead:` and `readFails:` (from
`status.budget.unmeteredRequests`, `lastUsageReadAt` and
`consecutiveReadFailures`).

**Background:** for a Loop with a model endpoint (`spec.agent.endpointSecretRef`),
each reconcile the operator reads the Loop's model proxy's
cumulative usage endpoint (`http://<proxy-pod-ip>:9090/coxswain/usage`) and
folds the reading into `status.budget`. F44 (merged as 0f6915a) surfaces the
two ways that read — or the metering behind it — can be wrong **without the
Loop knowing**: requests the proxy forwarded but could not meter, and the
operator being unable to read the endpoint at all. Both are **surfacing only
— they do not hold the Loop** (the condition doc comments in
`api/v1alpha1/loop_types.go` say "it does not hold the Loop"). Whether the
Loop should be held when the reading is stale is owner decision **D77**,
which is still open; until it lands, a stale reading means the caps keep
evaluating the last successful reading (fail-open by design), not a frozen
Loop.

**`MeteringDegraded`.** True for the reconcile(s) after a read that saw new
unmetered requests (a pulse, not a state: a read with no new unmetered
requests clears it) — the upstream response carried no parseable usage object.
Those requests are **not** counted toward the token or cost caps, and their
count is in `status.budget.unmeteredRequests`. Common causes:

- the upstream model ignores `include_usage` even though the proxy forced
  `stream_options.include_usage=true` on the request (the proxy always
  forces it on streaming requests — `shapeRequest` in
  `internal/proxy/shape.go`);
- a non-streaming response whose body lacks a `usage` object
  (`parseUsage` in `internal/proxy/shape.go`);
- a stream that ended without a final usage chunk (`parseStreamUsage`,
  `internal/proxy/shape.go`);
- the agent sent a non-JSON or non-object request body: the proxy forwards
  it unmodified, the upstream usually answers with an error that has no usage
  object, and that response is what gets counted as unmetered (metering is
  response-side, `internal/proxy/proxy.go`).

It sets when a successful usage read shows the unmetered counter advanced
(`noteUnmetered` in `internal/controller/loop_p2d_budget.go`), and it
clears on the next successful read with no new unmetered request (reason
`MeteringOK`). The cluster-wide view is the `coxswain_unmetered_requests_total`
metric (`docs/OPERATOR.md`, metrics table); the per-Loop view is this
condition.

**`BudgetReadingStale`.** True while the operator's read of the proxy's
`/coxswain/usage` endpoint has failed 3 consecutive times
(`budgetReadFailureThreshold`, `internal/controller/loop_p2d_budget.go`).
A proxy pod that is still starting is **not** a read failure (F84). Three
shapes are `proxy.ErrNotReady` and are neither counted nor cleared:
- a pod that exists, has a pod IP, and is younger than
  `proxyUsageStartGrace` (60s) — it may still be starting (the Judge proxy's
  final read before it is deleted is the one exception: it always attempts the
  read, and a failure there is `JudgeUsageUnread`);
- a proxy pod that **does not exist** (yet), and one that has **never obtained
  an IP**. These two are not time-bounded by this condition — a proxy that
  never comes up is surfaced as `ModelProxyNotReady` on the Loop (below), not
  as `BudgetReadingStale`. That surface appears once the earlier holds (the
  restore, approval and D30 gates) have cleared: the sandbox gate returns at
  the first hold, so on a cluster where the D30 gate still holds (no
  `--allow-unenforced`), `ModelProxyNotReady` is not written yet.

A read failure **after** the pod has been up for 60s is what counts toward the
three-failure threshold. While it is
`True`, the token and cost caps are evaluating the **last successful**
reading — they cannot fire on new spend — so "no cap firing" is not
evidence that usage is low. It sets via `noteUsageReadFailed` (same file)
with the read error in the message, and `status.budget` is otherwise
untouched on a failed read — no delta, no reset (the decision is always on
the last successful read). It clears on the next successful read
(`noteUsageReadOK`, reason `UsageReadRecovered`), which also resets
`consecutiveReadFailures` to 0.

**`status.budget.lastUsageReadAt` and `consecutiveReadFailures`.**
`lastUsageReadAt` is when the operator last **successfully** read the usage
endpoint (the caps decide on this reading, so a stale value means the caps
are evaluating old numbers); empty before the first good read.
`consecutiveReadFailures` counts failed reads since the last good one; at
or past 3 the `BudgetReadingStale` condition is set, and a good read
resets it to 0. Both fields are in `api/v1alpha1/loop_types.go` (`BudgetStatus`).

**Warning Events.** `UnmeteredRequests` — one per degradation episode:
emitted on the transition to `MeteringDegraded=True`, not again while it
stays `True`, and not for a re-degrade within 5 minutes of a clear (a
stream that alternates metered and unmetered reads must not flap an Event
per reconcile). `UsageReadFailed` — one per stale episode: emitted on the
transition to `BudgetReadingStale=True`, not on every later failed read.
Both are in `internal/controller/loop_p2d_budget.go`. Check them with:

```sh
kubectl get events --field-selector reason=UnmeteredRequests -n <loop-namespace>
kubectl get events --field-selector reason=UsageReadFailed -n <loop-namespace>
```

**Operator check.** For `MeteringDegraded`: look at
`status.budget.unmeteredRequests` and whether it is still growing. If it is
pinned while the agent is still active, the upstream endpoint is likely
dropping usage data (check the model backend's chat-completions response,
and whether `stream` is set with a value the endpoint mishandles); a
one-shot count that stopped growing is a historical miss, not a live
problem. For `BudgetReadingStale`: first read the F84 signal — is
`ModelProxyNotReady` `True`, and is the proxy pod still inside its 60s start
grace? A pod that is starting, absent, or has no IP is not counted, so it
cannot be the cause. What does count is a proxy that keeps failing after that
grace with an IP and a Ready pod (e.g. a crashlooping container, a non-200
response, an undecodable body); check whether the pod (`<loop>-proxy` in the
Loop's namespace, label `app.kubernetes.io/component=model-proxy`) exists, is
Ready, and is reachable at port 9090, and confirm recovery with
`lastUsageReadAt` advancing.

**What these do not mean:** neither condition pauses, fails, or holds the
Loop, and neither means the budget caps are wrong — the caps keep running
on the best reading the operator has. Whether a stale reading should
instead hold the Loop (owner decision D77, raised in review round R30: the
recommendation is hold on `maxCost`, surface-only on `maxTokens`) is still open as of
this entry; do not assume a hold is coming.

### The other holds on a Suspended sandbox

The entries above cover the holds added on 2026-10-24. A sandbox can also be
held by earlier gates: a tool proxy that the Loop does not own or that is
not Ready (owned = carries the Loop as its controller owner;
`toolProxyGatesSuspended` in `internal/controller/loop_controller.go`; since
T-233 this hold is surfaced as `ProxyNotReady=True` — see
[the egress/tool proxy entry](#sandbox-suspended-while-the-loop-egress-proxy-or-a-tool-proxy-pod-is-not-ready-f55-a-t-233)), the
Manual-approval hold at `AwaitingApproval` (`approvalHoldPhase` in
`internal/controller/loop_approval.go`), the restore-in-progress hold
(`loop_restore.go`), a budget pause (token/cost cap reached), and the engine
hold (`PolicyEnforced` condition, `internal/controller/loop_controller.go`).
The `NetworkEnforced=False` hold has its own section above
(`NetworkEnforced=False` with `--allow-unenforced-network`).

**The engine hold with no KubeArmorPolicy CRD (F92).** On a cluster where
the `KubeArmorPolicy` CRD is not installed and the operator runs **without**
`--allow-unenforced`, every Loop is held `Suspended` by the D30 gate. Before
F92 that hold was invisible: the reconcile returned the enforcer's error
(`get KubeArmorPolicy …: KubeArmor CRD not installed (and --allow-unenforced
is not set)`) before any status write, so a fresh Loop carried `status: {}` —
no phase, no condition, no Event — and the only trace was the operator log.

Now the Loop carries `PolicyEnforced=False` **with the missing CRD named in
the message**, and one Warning `PolicyEnforcementUnavailable` Event fires on
the transition (not per reconcile). The condition's **reason** is whatever the
engine observation reports, and on a cluster with no KubeArmor-labelled node
that is `NodeNotEnforcing` (the node-label fact is checked first), not
`EngineUnavailable` — the CRD wording comes from the tolerated write error, so
it is present in either case. `kubectl cox describe` shows the phase the Loop
was already in — the hold does not move it (the only phase advance here turns
`Pending` into `Planning`, in `loop_controller.go`, so a **fresh** Loop shows
`Planning` while a Loop that was already at `Implementing`, `Verifying`, …
keeps that phase) — and, unlike the pre-F92 shape, where the pass returned
before the bootstrap, its sandbox **is created and held `Suspended`** (the D30
gate sets the object's operating mode; it does not prevent the object), along
with the workspace PVC. Both are visible on kind: `f92-kubearmor-sandbox  Suspended` and
`persistentvolumeclaim/f92-kubearmor-workspace` waiting for its first consumer.
The sandbox is held, not deleted, so nothing starts in it while the hold is on.
Nothing runs in it either: the sandbox is held `Suspended`, and that mode keeps
no pod — the sandbox controller terminates the backing pod and retains the object
(`Suspended` in the F92 capture at `.samples/f92-kind/06-loop-final.txt:17`, with
`SandboxSuspended` Events at `:20-21`; the workspace PVC is still
`WaitForFirstConsumer` at `:26` and `:33`, and no `FailedScheduling` Event appears
in the events block at `:19-33`). So there is no pod to exec into, which is the
shape you want here. Two caveats: the template also carries a *required* node
affinity for the BPF-labelled node (`applyBPFNodeAffinity` in
`internal/controller/loop_controller.go`, applied by `ensureSandbox`;
`kubearmor.io/enforcer In bpf` by default, from
`KubeArmorEnforcer.BPFNodeAffinity` in `internal/engine/kubearmor_enforcer.go`),
so even a `Running` sandbox would not schedule on a cluster with no KubeArmor
agent — though that affinity is dropped under `--allow-unenforced`
(`BPFNodeAffinity` returns nil),
the escape hatch "What to do" above offers, and the F92 capture ran without it
(`06-loop-final.txt:1`); and the capture included no `kubectl get pods`, so the pod
list itself is not recorded — the object state above is.

**What to do:** install KubeArmor so the CRD **and** the enforcer agents are
present (the supported configuration — see `docs/QUICKSTART.md` step 3), or
set `--allow-unenforced` if you knowingly run the development escape hatch.
Installing only the CRD is not enough: with no node carrying the BPF-LSM
label the engine still reports `NodeNotEnforcing` and the hold continues.
The Loop waits either way; it does not fail. While held for this cause the
operator re-checks on a bounded window (one minute). A Loop still in the
clone-pending stage takes the ordinary 5s work requeue first (that is the
cadence a fresh Loop shows on kind), and a terminal Loop takes no window at all,
so no restart is needed for the hold to clear once the cause does.

**A labelled node with no Ready agent.** KubeArmor being installed and its
agents Ready on the other nodes is not enough: `Enforcing` requires a Ready,
DaemonSet-owned agent pod on **every** node carrying the BPF-LSM node label
(`kubearmor.io/enforcer=bpf` by default), so a labelled node with no Ready
agent still reports `NodeNotEnforcing` and holds every Loop. The symptom is
`PolicyEnforced=False` with reason `NodeNotEnforcing` even though KubeArmor is
installed and its agents are Ready elsewhere. Check which nodes carry the
label and whether each one actually has a Ready agent:

```
kubectl get nodes -l kubearmor.io/enforcer=bpf
# and, for each labelled node:
kubectl -n kubearmor get pods -l kubearmor-app=kubearmor --field-selector spec.nodeName=<node>
# and compare the agent DaemonSet's DESIRED count with the labelled node count:
kubectl -n kubearmor get ds
```

A DESIRED count above the Ready-agent count (or below the labelled node count)
means at least one labelled node has no agent running on it. Fix it one of two
ways: let the agent run on that node (for example, a toleration for the node's
taint), or remove the label from a node that should not run Loops:
`kubectl label node <node> kubearmor.io/enforcer-`. A tainted control-plane
node carrying the label is one way this happens (seen on kind, 2026-11-14:
all three kind-ref nodes carried the label but the agent DaemonSet had only
DESIRED 2 — the control-plane node's `NoSchedule` taint kept the agent off it
and every Loop sat held); why the label was there was not determined.

**KubeArmor restarted under the agent (`KubeArmorRestarted`).** The operator
compares the start time of KubeArmor on the node with the start time of the agent
container. If KubeArmor is newer, or both are equal, the agent ran for a time
without its lists. The operator then stops the agent and starts it again in a new
pod. The Loop does the phase again and uses no sandbox attempt, but it uses tokens
again.

- When the operator sees the restart only afterwards, for example because it was
  itself away, there is one Warning Event `KubeArmorRestarted`.
- When the operator sees KubeArmor away, the reason is `NodeNotEnforcing` for that
  time, and there is no Warning Event. The Normal Event `SandboxPodDeleted` shows
  that the agent was stopped.

One such stop after a planned restart is normal. Many mean that KubeArmor restarts
again and again. Look for the reason:

```
kubectl -n kubearmor get pods -l kubearmor-app=kubearmor -o wide
kubectl -n kubearmor get pods -l kubearmor-app=kubearmor -o jsonpath='{range .items[*]}{.spec.nodeName}{" "}{.status.containerStatuses[0].lastState.terminated.reason}{"\n"}{end}'
```

`OOMKilled` means that the memory limit of KubeArmor is too low for the node.

**The model proxy hold (`ModelProxyNotReady`).** With
`spec.agent.endpointSecretRef` set, the sandbox is held `Suspended` until the
Loop's model proxy pod is Ready (`modelProxyHold` in
`internal/controller/loop_controller.go`), because the proxy is the agent's only
model egress. Since F84 the hold is visible: the Loop carries
`ModelProxyNotReady=True` (the message names the pod and why it is not Ready),
with one Warning Event on the transition. It clears to `False`/`Ready` when the
pod is Ready and to `False`/`NoEndpoint` if the Loop loses its model endpoint.
It also clears to `False`/`LoopTerminal` when the Loop reaches a terminal phase
(`Succeeded`/`Failed`): a finished Loop is Suspended for that phase itself, so
the condition must not outlive the hold it described (F84b). That clear does not
depend on the other gates — it runs before every hold that can return early
(`validateStep`'s policy/endpoint validation, the restore hold, the
`NetworkEnforced` gate, and the deleting path that persists a Loop's final
conditions) (F84c). If the proxy pod cannot be **read** (an API error, not
`NotFound`), the condition says `could not be read`: that phrase is stable on
purpose, so a held Loop does not rewrite its status every pass. The error itself
is in the Warning Event — which carries the FIRST error of the hold, because the
Event is emitted on the transition — and in the operator log at `-v=1`, which
carries the current one (F84c).
The usual causes are a pod that cannot be scheduled, an image that cannot be
pulled, or the proxy's Secret missing; look at
`kubectl get events -n <ns> | grep <loop>-proxy`. While this condition is True
the budget read is not counted as a failure (see `BudgetReadingStale` above), so
the caps are inert — the condition is the signal.

### `CheckpointEntryUntrusted` Warning Event on a Loop

**What you see:** `kubectl get events --field-selector
involvedObject.kind=Loop,involvedObject.name=<loop>` (or `kubectl describe
loop <loop>`; `kubectl cox describe` shows conditions only) shows a Warning Event on the Loop with reason `CheckpointEntryUntrusted` and a
message like:

```
status.checkpoints entry "checkpoint-other-loop-iter-7" is not a checkpoint
of this Loop; dropped without deleting anything
```

It is removed from the status by whichever of the two consumers evaluates it
next: the checkpoint step (for an entry at the iteration it is about to take
— F87) or the retention GC (for any other entry, when the GC runs over it).
No snapshot is deleted. Before F87 an untrusted entry whose `iteration`
matched the current one suppressed the checkpoint outright — the operator
believed it was already taken — leaving that iteration with no snapshot and a
later lost-PVC restore or fork with no source. A status write cannot fail a
Loop; it can only hide a checkpoint, which is why the entry is dropped and the
real checkpoint taken.

**What it means:** a `status.checkpoints` entry named a VolumeSnapshot that
the operator did not write for this Loop. Only the operator may write
`status`: the policy `coxswain-deny-loop-status-writes` refuses every other
writer (P6c, D114), and `cox approve` / `cox reject` write an annotation. The
operator still does not trust a name it read from status, because a cluster
without that policy, or an entry from before it, gives no such protection. An entry is "trusted" only when **both** of these hold
(`checkpointEntryTrusted` in `internal/controller/loop_checkpoint.go`):

1. the name has exactly the shape `checkpoint-<loop>-iter-<N>` for this
   Loop **and the entry's recorded iteration matches the number in the
   name** (`checkpointNameShapeOK` rejects an entry whose iteration and
   name disagree, since the restore path re-derives the snapshot name from
   the iteration); **and**
2. a VolumeSnapshot with that name exists in the Loop's namespace and
   carries the `coxswain.wattu.com/loop: <loop>` label (the operator sets
   that label via `loopLabelKey` when it creates its own snapshots in
   `newVolumeSnapshotObj`).

An entry fails the trust check — and gets the `CheckpointEntryUntrusted`
Event — when the name has the wrong shape (a different Loop's name, a
hand-typed name, or a name with no/blank or a negative/non-numeric
iteration suffix), the entry's iteration disagrees with the iteration in
its name, **or** the snapshot exists but does not carry this Loop's label
(it belongs to another Loop, or was created by hand without the label).

**What the operator does with an untrusted entry:** nothing is deleted and
nothing is restored from it.

- **GC / retention path** (`applyCheckpointRetention` in
  `internal/controller/loop_checkpoint.go`): when a status entry outside
  the keep-set is found untrusted, the operator drops the *entry* from
  `status.checkpoints` and emits the Warning Event. The VolumeSnapshot the
  entry named is **not deleted** — a forged name could point at another
  Loop's snapshot, and the operator must not delete an object this Loop
  does not own.
- **Restore path** (`b2LostPVCTarget` in
  `internal/controller/loop_restore.go`): when the workspace PVC is lost
  and the operator looks for a restore source, it scans `status.checkpoints`
  backwards and takes the last entry whose verdict is `checkpointTrusted`
  or `checkpointGone` — an untrusted entry is skipped entirely, so it is
  never used as a restore source. If **every** recorded entry is
  untrusted, the restore does not pick a snapshot at all: the Loop is
  failed terminally (the `Failed` condition with reason `WorkspaceLost`,
  D84(c)) and the `Restore` condition is set to `RestoreReasonNoUsableCheckpoint`
  with a message saying none of the `status.checkpoints` entries is a checkpoint
  of this Loop. A `NoUsableCheckpoint` Event is emitted. It is
  visible, never a silent restore from a foreign snapshot, and the operator
  does not seed the failed Loop with an empty workspace (the pre-D84
  fallback that recreated the PVC empty and carried on is gone).
- A well-formed name whose snapshot simply does not exist (`checkpointGone`)
  is a different case, not an Event: the entry is dropped from status in
  GC, and on the restore path it stays the target and the Loop is failed
  terminally (the `WorkspaceLost` terminal, D84(c); the `NoUsableCheckpoint`
  cause record is on the `Restore` condition).
- A failed snapshot *read* (neither absent nor found, e.g. a transient
  API error) is `checkpointUnknown`: the operator makes no decision and
  requeues.

**What to check:**

1. **Who wrote the entry.** `status.checkpoints` is writable by the editor
   role. Check the audit log for writes to the Loop's `/status` subresource
   (or who ran a `cox` status subcommand) around the time the Event
   appeared. If you did not edit the status, someone/something else did —
   treat that as a credential or access question, not a Loop bug.
2. **The snapshot the entry named.** `kubectl get volumesnapshot
   <name> -n <loop-namespace> -o json` and look at its labels.
   Operator-written checkpoints carry `app.kubernetes.io/managed-by:
   coxswain` and `coxswain.wattu.com/loop: <loop>`. A snapshot without the
   `coxswain.wattu.com/loop` label for this Loop is not one the operator
   created — it was created by hand or by another system.
3. **The name shape and the iteration.** A legitimate entry for this Loop
   is `checkpoint-<loop>-iter-<N>` with `N >= 0`, and the entry's
   recorded iteration must equal the `N` in its name. Anything else
   (a different Loop name in the middle of the string, `iter--1`,
   `iter-07`, a trailing suffix, or a name/iteration pair that disagrees)
   is the shape check failing.
4. **Whether anything was lost.** The Event means the entry was dropped
   from `status.checkpoints` only. The named snapshot — if it exists — is
   untouched and still present. If it was a real checkpoint this Loop
   should have (e.g. you hand-edited status and mistyped), re-check that
   the matching trusted entries are still in `status.checkpoints` before
   the retention GC moves past them (retention keeps the last 3 plus
   milestone checkpoints).

**Where the fix lives:** F47 (raised in review round R30), PR #254 (merged
as `1cad554`). Before the fix, a forged status entry that named a real but
foreign snapshot could cause the operator to delete (GC path) or restore
from (restore path) a snapshot belonging to a different Loop. After the
fix, the trust check (name shape + matching iteration + Loop label) gates
both paths: untrusted entries are dropped from status with a Warning
Event and are never deleted or restored from.

### `PolicyBlocked` is `Unknown`, or `blockedCount` is absent (F62)

The Loop's `status.policy.blockedCount` is the operator's own count of the
actions the engine **blocked** for that Loop (ADR-0007 Q5). It is derived from
the engine's audit stream — the operator follows the container logs of the
engine's agent pods and of the Loop's own proxy pods (`pods/log`), so the agent
can never forge the number.

Four states, four different meanings:

| `status.policy.blockedCount` | `PolicyBlocked` | Means |
|---|---|---|
| a number above 0 | `True`, reason `BlocksObserved` | at least that many actions were blocked; the message names the latest blocked target. If the stream is degraded (a gap or outage), or KubeArmor has written an `AlertThreshold` record (it reached its alert threshold and dropped further alerts), the message says "at least N" and names why — the number is a proven lower bound (ADR-0016, T-206) |
| `0` | `False`, reason `NoBlocksObserved` | no blocked action has been **reported** for this Loop. KubeArmor does not report every action it refuses (T-173 measured 40 refused DNS lookups with no alert line for them), so this is **not** a claim that nothing was blocked |
| absent | `Unknown` | there is **no trustworthy number** — never read this as "nothing was blocked" (I32) |
| absent | no condition | the relay has no news for this Loop yet (no sandbox pod, or no stream attached yet) |

`Unknown` carries the reason:

- `AuditStreamUnavailable` — the stream could not be read (no permission, the
  engine's pod is not there, or the pod log could not be opened). Check
  `kubectl auth can-i get pods/log --as=<the operator's ServiceAccount>` and
  the operator log for `alert relay` lines.
- `EngineUnavailable` — no engine agent pod was discovered at all (the engine's
  namespace/label are the operator's `--kubearmor-agent-namespace` /
  `--kubearmor-agent-pod-label`).
- `AuditStreamGap` — the stream re-attached (a log rotation, a restarted agent)
  and the re-read did not contain the last accepted alert: the operator cannot
  rule out a window it never saw. With a count of 0 it publishes no number (not a
  smaller one); with a count above 0 it reports `True` with an "at least N"
  lower bound (ADR-0016). A re-attach whose re-read does contain the last
  accepted alert is a resync, not a gap, and recovers without an operator
  restart. The other cause is the limit of remembered lines, described below.
- `AuditStreamUndecodable` — a run of lines it could not decode (the engine's
  alert format changed, or the stream is not the one it expected).
- `AuditStreamNoAlerts` — the engine's log is readable but no KubeArmor alert line has arrived from that node yet (D111). Usually KubeArmor is running with `logPath=none`; see "No KubeArmor line ever arrives" below.
- `AlertThreshold` — KubeArmor reached its alert threshold and wrote an `AlertThreshold` record: it dropped further alerts for a while, so a counted 0 cannot rule out refused actions. The count is cleared, never published as a trustworthy 0 (T-206, the same rule a gap gives a 0). With a count above 0 the condition stays `True` with an "at least N" lower bound.

**The operator logs `Alert relay reached its limit of remembered lines`.** The
relay remembers the lines it accepted, so that a re-attach does not count them
again. It remembers at most 5,000 lines per followed container and forgets them
when a later line arrives. The log line names the followed pod and appears once
for each followed container. It means that more than 5,000 lines arrived without
a later time, for example because the node's clock jumped, or in the first
seconds after the relay attached.

- While the stream stays attached, nothing is lost and the count is exact.
- If the stream re-attaches before a later line arrives, the relay cannot tell a
  new line from one it already counted. It skips those lines and reports
  `AuditStreamGap`. The count is then a **lower bound**: at least that many
  actions were blocked, and there may be more. It is never too high.
- A gap does not clear for that Loop. For a KubeArmor agent pod it applies to
  every Loop with a sandbox on that node.

**No KubeArmor line ever arrives.** The relay follows the KubeArmor agent
pods' stdout, and the agent writes alerts there only with `logPath=stdout` —
the default `none` sends them over gRPC only, so no line the relay can read is
ever produced. Set it with:

```bash
kubectl -n kubearmor patch kubearmorconfig kubearmorconfig-default --type merge -p '{"spec":{"globalEnv":[{"name":"LOGPATH","value":"stdout"}]}}'
```

and check the agent log's `Final Configuration` line, which shows `LogPath:stdout`
(the `Arguments` line shows only the command-line flag, which stays `none`).

**Lines arrive, but none from the Loop's sandbox (or none at all in learn mode).**
Two notes here: before D118 (#426), the relay dropped out-of-order KubeArmor
lines; and cluster-wide visibility makes the agent log a visibility event for
every pod on the node, so keep it scoped to the Loop namespaces to limit the
volume. With `defaultVisibility: none` and no annotation on the namespace, KubeArmor
reports only a few of the blocked actions — in T-173 the Loop showed 6 of
1,170 refused actions — and learn mode records little or nothing. Keep cluster-wide visibility off, and annotate each namespace that runs
Loops with `kubearmor-visibility=process,file,network` (QUICKSTART Step 3).

**The operator says it: `VisibilityOff`** (T-213). When a Loop's namespace
has no `kubearmor-visibility` annotation and the cluster's visibility is
`none`, the Loop carries a `VisibilityOff` condition (`True`, reason
`NamespaceNotAnnotated`) whose message names the namespace and the
annotation to set, and one Warning Event (reason `VisibilityOff`) fires for
the change. The Event fires once per change, not once per pass, and the
condition clears when the annotation is set or the cluster's visibility is
not `none`. In enforcing mode the same fact appears as a suffix on the
`PolicyBlocked` message — "; KubeArmor visibility is off for this Loop's
namespace (no kubearmor-visibility annotation), so blocked actions may be
missing from this count" — instead of a second condition. Nothing is held
or failed by it (Q5): it is a report, like a block. A Loop whose visibility
cannot be read (the posture ConfigMap is absent) gets no `VisibilityOff`
condition; the engine's own surfaces report that.

The message also names how many alerts could not be attributed to **any** Loop:
a sandbox pod without the operator's `coxswain.io/loop` label (hand-created, or
an old pod) is a diagnostic, never a guessed attribution.

**Nothing is held or failed by a block** (Q5): a `PolicyBlocked` change never
changes the phase, never pauses, and never produces a terminal reason. Fixing a
count means fixing the stream (the RBAC grant, the engine namespace, the pod
labels) — not the Loop spec.

The Q4 audit trail is separate: every alert, allowed and blocked, is written as
one JSON line on the operator's stdout (`{time, loop, namespace, iteration,
source, action, target, verdict, detail}`), with `iteration` joined from the
Loop's status at emit time.

## `SecretsUsable=False` — the Loop is held on a Secret it names (D76/D102)

**What you see:** a Loop that names a Secret — in `spec.workspace.
gitCredentialSecret`, `spec.agent.endpointSecretRef`, or the AgentPolicy tools'
`credentialSecretRef` — is held BEFORE the sandbox is created (no sandbox, no
verify/deliver Job, no proxy objects) with a `SecretsUsable=False` condition
(the message names the blocking Secret and the field that references it) and
requeues until it is fixed:

| Reason | Means |
|---|---|
| `NamespaceNotEnabled` | the namespace has no `RoleBinding` from the `coxswain-secret-reader` ClusterRole to the operator's ServiceAccount (the D102 per-namespace opt-in is missing) |
| `SecretNotOptedIn` | the Secret exists but does not carry the label `coxswain.io/usable: "true"` (D76(a)) |
| `SecretNotFound` | the named Secret does not exist in the Loop's namespace |
| `SecretReadFailed` (the condition is `Unknown`) | the API server gave an error, so the operator does not know the state of the Secret |

**What it means:** the D76 confused-deputy fix. A Loop author could previously
name ANY Secret in their namespace, and the operator mounted it and presented
it to a host the SAME author chose — so the operator was a confused deputy
that let one author read any Secret. The operator's ClusterRole has no
`secrets` rule at all (no cluster-wide Secret read); a namespace is enabled by
an ADMIN binding the shipped `coxswain-secret-reader` ClusterRole (`get` on
secrets only) to the operator's ServiceAccount, and each Secret is opted in
by the `coxswain.io/usable: "true"` label. The operator reads only the
Secret's METADATA (a `PartialObjectMetadata` read through the API reader —
never the data), and re-checks on every reconcile, so labelling the Secret or
creating the RoleBinding releases the SAME Loop on its next reconcile (no
restart), and unlabelling or removing the binding re-holds it (fail-closed).

**While the agent is already running:** if the Secret is not usable for one minute,
the operator stops the agent, because it does not check the token, cost and time
limits during the hold (T-191). After the repair the phase starts again. The files in
the workspace stay, and the time after the stop does not count for
`spec.budget.maxWallClock`. A Secret that you replace within a minute does not stop
the agent. For a longer change, pause the Loop first: `kubectl cox pause <loop>`.

**`SecretsUsable=Unknown reason=SecretReadFailed`:** you do not need to change the
Secret. The operator reads it again, at the latest after one minute. An agent that works
goes on in the meantime. If the message says that the operator stopped the agent, the
Loop was on hold before, and the agent stays stopped until the operator can read the
Secret. If the condition stays, look at the API server.

**What to do:**

```bash
# 1. Enable the namespace (an admin; defaults shown). --clusterrole=
# coxswain-secret-reader for a Helm chart install; a dist/install.yaml install
# renders the ClusterRole as coxswain-coxswain-secret-reader (kustomize
# namePrefix) — use that name there.
kubectl -n <namespace> create rolebinding coxswain-secret-reader \
  --clusterrole=coxswain-secret-reader \
  --serviceaccount=coxswain-system:coxswain-controller-manager

# 2. Opt in the Secret the condition names (the message says which field):
kubectl -n <namespace> label secret <name> coxswain.io/usable=true
```

For `SecretNotFound`, create the Secret (or fix the Loop's spec to name the
right one). A Loop that names no Secret is unaffected: it carries
`SecretsUsable=True reason=NoSecrets` (the condition is always set, never
absent). See `docs/OPERATOR.md` (Secret opt-in) and `docs/UPGRADE.md` (the
D76/D102 section).

## `BudgetHold=True` / `StaleReading` — the Loop holds on a stale usage reading (D77)

**What you see:** a Loop with a `spec.budget.maxCostUsd` cap (a maxTokens-only
Loop is never held this way) carries `BudgetHold=True` with reason
`StaleReading` and `BudgetReadingStale=True` (F44), and its running sandbox is
**suspended** (the sandbox pod's `status.conditions` shows `Suspended=True`,
or `kubectl get sandbox` shows the sandbox pod stopping). The phase does not
advance and no new iteration starts while held. A `UsageReadFailed` Warning
Event names the failed read.

**What it means:** the operator cannot read the per-Loop model proxy's usage
endpoint (consecutive read failures past the F44 threshold set
`BudgetReadingStale=True`), so it cannot enforce the maxCost cap from the
reading. D77 (R30, owner choice (b) for maxCost): a maxCost Loop HOLDS while
the reading is stale rather than running on uncapped — the agent spends model
money, so the operator stops it. The proxy itself is left running (its read IS
the release) and the usage read keeps being retried on every reconcile. The
hold releases **on its own** on the next fresh reading: the operator sets
`BudgetHold=False` (reason `ReadingFresh`) and resumes the sandbox — no
restart, no manual resume. The gate is inert in Paused (the decision
re-evaluates on resume), in the delivery hold, and in terminal phases.

**What to do:** check the model proxy pod and its usage endpoint:

```bash
# the per-Loop proxy pod (the namespace is <loop-namespace>)
kubectl -n <namespace> get pods -l coxswain.io/proxy-for=<loop-name>
kubectl -n <namespace> logs <proxy-pod> --tail=50

# the operator's read attempts (the UsageReadFailed reason)
kubectl -n <namespace> get events --field-selector involvedObject.kind=Loop,involvedObject.name=<loop>,reason=UsageReadFailed

# the condition (the hold and the stale reading surface)
kubectl -n <namespace> get loop <loop-name> -o jsonpath='{.status.conditions[?(@.type=="BudgetHold")]}{"\n"}{.status.conditions[?(@.type=="BudgetReadingStale")]}{"\n"}'
```

A proxy that never comes up (image pull, crashloop, port) or an unreachable
endpoint is the usual cause — fix the proxy and the reading recovers. While
the reading stays stale the hold re-queues every 30s; once one read succeeds
the hold clears on the next reconcile. See `docs/UPGRADE.md` (the "Upgrading
from v0.1.2" section) for the behaviour change and the F44 stale-reading
surfacing that the hold builds on.

### PodUnschedulable=True — a Loop pod cannot be scheduled (F93a)

The `PodUnschedulable` condition is `True` when at least one of the Loop's
pods (sandbox, model proxy, egress proxy, or tool proxy) has
`PodScheduled=False` with `Reason=Unschedulable` — the scheduler has
explicitly rejected it. The condition message names every stuck pod and the
scheduler's own message (usually "0/N nodes are available: …").

**What it means.** The node pool has no node that can schedule the pod:
no node matches the `--loop-node-selector` / `--loop-tolerations` flags, all
matching nodes are tainted or cordoned, or the node pool is empty. The
operator cannot fix the cluster; only a cluster change (a node added or
labelled, a taint removed, or the flags corrected) resolves the state.

**Diagnosis.**

1. `kubectl describe pod <pod-name> -n <ns>` — the `FailedScheduling`
   event carries the scheduler's exact reason (which nodes were considered
   and why each was rejected).
2. `kubectl get events -n <ns> --sort-by='.lastTimestamp'` — the
   `PodUnschedulable` Warning Event fires once on the transition.
3. Check the operator's flags: `kubectl get deploy -n coxswain-system
   coxswain-controller-manager -o jsonpath='{.spec.template.spec.containers[0].args}'`
   — look for `--loop-node-selector` and `--loop-tolerations` and confirm
   at least one node matches: `kubectl get nodes -l <selector>`.
4. If the selector is correct and nodes exist, check for untolerated taints:
   `kubectl describe node <node> | grep -A5 Taints`.

**Resolution and the 10-minute bound.** Once the stuck state lasts 10
minutes the Loop fails with `reason=PodUnschedulable` (phase `Failed`).
The bound's clock resets when the Loop enters `Paused` (the annotation is
removed), so pausing the Loop while the owner fixes the node pool prevents
the failure; the clock re-starts on the first stuck pass after resume.
Fixing the node pool (adding or labelling a node) clears the condition on
the next reconcile before the bound trips.

### Failed with reason `WorkspaceLost` — the workspace PVC was lost and no usable checkpoint exists (F74/D84)

The Loop fails with `Failed: WorkspaceLost` when the workspace PVC
(`<loop>-workspace`) is lost and the operator cannot find a usable
checkpoint to restore from. The condition message names the lost
checkpoint (the `NoUsableCheckpoint` cause record on the `Restore`
condition) and the fix: a fresh Loop clones from scratch — delete and
re-apply the Loop.

**What it means.** The checkpoint's content is gone: either the
checkpoint's VolumeSnapshot was deleted (or never created — the
VolumeSnapshot CRD is not installed, which the message names), or every
`status.checkpoints` entry is untrusted (none is a checkpoint of this
Loop). Before D84 the operator would recreate the workspace PVC empty
and carry on (the A2 fallback); the decision (owner, 2026-11-01, D84(c))
is a terminal failure instead, because the agent would run in an empty
workspace and `status.baseCommit` staying set means the clone never re-runs
(the clone Job runs only while baseCommit is empty).

**Diagnosis.**

1. `kubectl get pvc -n <ns>` — the workspace PVC (`<loop>-workspace`) is
   absent.
2. `kubectl get volumesnapshot -n <ns> -l coxswain.wattu.com/loop=<loop>`
   — the checkpoint's snapshot (named in the Failed condition's message) is
   absent (or the VolumeSnapshot CRD is not installed, which the message
   names).
3. `kubectl get loop <loop> -n <ns> -o jsonpath='{.status.conditions[?(@.type=="Restore")].message}'`
   — the `NoUsableCheckpoint` cause record (the variant names the cause:
   the missing snapshot, the all-untrusted entries, or the missing CRD).

**Resolution.** The checkpoint's content is lost; the operator will not
seed the failed Loop with an empty workspace. A fresh Loop clones from
scratch — delete and re-apply the Loop. A `forkOf` of the Loop (when the
fork's source is still a ready snapshot) is an alternate re-apply that
preserves the content. To make the loss survivable in the first place,
keep the checkpoint's snapshot alive: the checkpoint's VolumeSnapshot and
its content are the restore source, so a cluster without a
snapshot-controller (or with the PVC's content deleted out from under it)
makes every lost-PVC loss a terminal one.
