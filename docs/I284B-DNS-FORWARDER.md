# I284 (part 2 / D146 (a)): a per-Loop DNS forwarder records the sandbox's queries

**Status: proposal (per the brief — which of the two mechanisms, proposed before
code).** This note lands on a draft PR with no code; the implementation
follows the merge of part 1 (#560, `fix/i284a-clone-netpol`), because the two
touch the same netpol-builder and gate functions.

## The problem (R63 I284, D146)

`docs/REVIEW-PHASE1-R63.md:50-68`: the sandbox pod's NetworkPolicy allows
port 53 to kube-dns for every Loop, and that route bypasses the egress proxy,
so the activity audit holds at most a connect record (KubeArmor logged
`sin_port=53 sin_addr=10.96.0.10` — no name, no answer). ADR-0007
(`docs/adr/0007-agentpolicy-default-deny-ebpf-audit.md:649-651`) says "every
external connection the agent makes goes through the egress proxy, so every
connection is audited" — not true for DNS. D146 (a) (owner answer, R63:124-133):
close the repo route (part 1, #560) **and record the DNS names (and answers)**
"from the CNI's DNS log or a per-Loop DNS forwarder" (D146 (a), R63:129-133).

## Which mechanism: a per-Loop DNS forwarder (proposed)

D146 offers two sources. **The CNI's DNS log is rejected**: the fleet's CNI
(Calico on hermes and kind-ref; the kind default on the local `coxswain`
cluster) has no standard per-query DNS logging feature — building it means
new BPF/socket instrumentation per CNI, CNI-specific, not portable across the
two lab clusters, and it would record only connects, not answers — the same
blind spot KubeArmor already has. **The per-Loop DNS forwarder is proposed**:
it fits the established per-Loop operator-component pattern (egress proxy,
model proxy, tool proxy) and reuses the existing Q4 relay pipeline, which
already follows the operator's per-Loop proxy pods' stdout by label
(`internal/alerts/discover.go`).

## How it works

- **The forwarder.** A per-Loop operator-owned pod `<loop>-dns` plus a plain
  ClusterIP **Service** `<loop>-dns` (the egress proxy's pod/Service pattern,
  `loop_controller.go:4227` / `:4523`). The binary is a new subcommand of the
  OPERATOR IMAGE (`cmd/dns-forwarder`, like `cmd/egress-proxy`) — no new
  image. It listens on :53 (UDP+TCP), forwards every query to the cluster
  DNS (upstream = the nameserver in the forwarder pod's own
  `/etc/resolv.conf`, i.e. the cluster DNS Service IP — read at startup,
  dialed directly by IP), and emits ONE Q4 audit JSON line per query on
  stdout:

  ```json
  {"time":"…","loop":"…","namespace":"…","source":"dns-forwarder","action":"query","target":"model-proxy.ns.svc.cluster.local","detail":"qtype=A rcode=NOERROR answers=10.96.240.10"}
  ```

  `target` = the queried name, `detail` = qtype, rcode and the **answers**
  (A/AAAA records; CNAME targets; the rcode for NXDOMAIN/SERVFAIL) — exactly
  the "names and answers" R63 says the connect record did not carry. The
  forwarder pod carries `coxswain.io/dns-forwarder-for=<loop>` (a new label,
  next to `coxswain.io/egress-proxy-for` / `-tool-proxy-for`,
  `internal/alerts/discover.go:56-60`) plus the proxy-component label so the
  manager's scoped Pod/Service cache (`ProxyComponentSelector`) and the relay
  see it. Readiness probe: TCP:53, like the egress proxy.
- **Routing the sandbox's resolver.** The operator already stamps
  `spec.podTemplate.spec.dnsConfig` on the sandbox (`loop_controller.go:2752-2762`,
  `ndots:1` for the KubeArmor `matchDNSQueries` allowlist). It additionally
  stamps `nameservers: [<forwarder Service ClusterIP>]` — `dnsConfig.nameservers`
  REPLACES the kubelet-injected cluster DNS, so every resolver in the sandbox
  pod (agent and any future sidecars; pod-wide setting) sends its queries to
  the forwarder. The **Service ClusterIP** (not the pod IP) is the target:
  it is stable across forwarder pod recreation, so a forwarder restart does
  not churn the sandbox pod.
- **The fence.**
  - Agent netpol: the DNS egress rule switches from `dnsPeer()` (the
    `k8s-app: kube-dns` namespace selector, `loop_controller.go:5951`) to an
    `ipBlock` peer on the forwarder Service ClusterIP (`/32`), ports 53
    UDP+TCP (`dnsPorts()`). **The direct kube-dns rule is removed** —
    otherwise the agent could bypass the forwarder by opening a UDP socket
    at the cluster DNS ClusterIP itself (an unrecorded name route — the I284
    finding, moved one hop). The forwarder is the agent's only DNS route.
  - Forwarder netpol: ingress ONLY from the sandbox pod (`agentPeer`,
    `agentPodLabels`, UDP+TCP 53); egress ONLY to the cluster DNS
    (`dnsPeer()`) — its single outbound route.
  - KubeArmor's `matchDNSQueries` allowlist is untouched: it matches query
    NAMES, not the nameserver (`loop_controller.go:2755-2758` stays true).
- **The gate.** The sandbox holds (Suspended) until the forwarder pod is
  owned by the Loop **and** Ready — the same `IsControlledBy`+`PodReady`
  gate as the model proxy (D35a) and egress proxy (I42b,
  `loop_controller.go:3015`), fail-closed (absent/unreadable → hold).
  Follows the egress proxy's precedent: gated without a new Loop condition —
  the ADR failure-mode table documents alerting on the pod's `Ready`
  condition.
- **The relay.** `alerts.PodDiscoverer` gains a third label entry
  (`DNSForwarderLabel → "dns-forwarder"`); `ParseLine`
  (`internal/alerts/alerts.go:245`) gains a DNS branch (distinctive fields:
  `source: dns-forwarder` + the `answers`/`rcode` shape — it must not be
  reachable via the `verdict`/`tool`/`Operation` branches). The forwarder
  RECORDS; it never blocks (enforcement stays with KubeArmor's
  `matchDNSQueries` + the netpol fence), so `blockedCount` (Q5) is
  unaffected.
- **Unchanged:** the clone/verify/deliver Jobs keep resolving through the
  cluster DNS directly — operator-owned, not the agent's surface, their DNS
  is not an agent exfil route (part 1 moved the clone out of the sandbox;
  the Jobs were never the I284 finding).

## The ADR correction (I284 acceptance)

`ADR-0007:649-651` becomes what is actually true: the agent's egress is
audited at **two points** — the egress proxy for every TCP/HTTP(S)
connection, and the per-Loop DNS forwarder for every name resolution (name
+ answer); the KubeArmor records remain the second source for blocked
raw-TCP bypasses. The repo route no longer exists at all (part 1: the
agent's netpol has no repo rule; the clone runs in the operator Job). The
failure-mode table gains the forwarder row (gated like the model proxy).
After the change, the old wording is grepped across `internal/` and
`docs/` (R39 D88, positive control).

## Acceptance evidence

- **Real component output (R49 I220):** a spec parses testdata copied byte
  for byte from a run of the REAL forwarder binary against a stub upstream
  (name + answer lines, committed as testdata); one kind run (local
  `coxswain` cluster — the fence + forwarder are CNI-agnostic) shows the
  non-empty result end to end: the sandbox's `resolv.conf` nameserver is the
  forwarder ClusterIP, the forwarder's log carries the agent's model-proxy
  name + answer, and the relay's Q4 stream shows the `dns-forwarder` record.
- **envtest:** the forwarder pod/Service/netpols are ensured (labels, owner
  refs, the agent netpol's ClusterIP ipBlock rule and the removed
  kube-dns rule — same-Loop update spec when the ClusterIP lands); the gate
  spec (held until owned+Ready) FAILS when the gate is disabled (mutation
  in a scratch worktree, recorded).
- **Kind run:** a full Loop reaches Succeeded; evidence saved under
  `.samples/i284b-dns/` (forwarder log, relay stream, netpols, sandbox
  `resolv.conf`, Loop status). The lab/cluster is restored to a `main`
  build after the run.
