# I284 (part 2 / D146 (a)): a per-Loop DNS forwarder records the sandbox's queries

> **Changed by T-204 ([specs/dns-name-fence.md](specs/dns-name-fence.md)):** the forwarder
> no longer forwards every query. It answers only the names that the operator itself puts
> into the sandbox and the verify Job, and refuses all others. The passages below are
> updated.

**Status: proposal (per the brief — which of the two mechanisms, proposed before
code), revised 12-04 after the review (Verdict: CHANGES).** This note lands on
a draft PR with no code; the implementation follows the merge of part 1
(#560, `fix/i284a-clone-netpol`), because the two touch the same netpol-builder
and gate functions. The revision answers the review's findings in place: the
resolver merge (`dnsPolicy: None` + the full config, P1-1), the fence's
podSelector peer (replacing the ipBlock, P1-2), the verify Job's route through
the forwarder (P2-1), the bypass-closed probe in the acceptance (P2-2), the
Calico fact on the local cluster (P3-1), the surfaced hold condition (P3-2),
and the audit line bound (P3-3).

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
(Calico on hermes, kind-ref and the local `coxswain` kind cluster —
`kube-system/calico-node` + `calico-kube-controllers` are deployed there) has
no standard per-query DNS logging feature — building it means new BPF/socket
instrumentation per CNI, CNI-specific, not portable across the two lab
clusters, and it would record only connects, not answers — the same blind spot
KubeArmor already has. **The per-Loop DNS forwarder is proposed**:
it fits the established per-Loop operator-component pattern (egress proxy,
model proxy, tool proxy) and reuses the existing Q4 relay pipeline, which
already follows the operator's per-Loop proxy pods' stdout by label
(`internal/alerts/discover.go`).

## How it works

- **The forwarder.** A per-Loop operator-owned pod `<loop>-dns` plus a plain
  ClusterIP **Service** `<loop>-dns` (the egress proxy's pod/Service pattern,
  `mutateEgressProxyService` at `loop_controller.go:4488`, labels via
  `egressProxyLabels` at `loop_controller.go:4582`). The binary is a new subcommand of the
  OPERATOR IMAGE (`cmd/dns-forwarder`, like `cmd/egress-proxy`) — no new
  image. It listens on :5353 (UDP+TCP — the Service maps its 53 port to the
  pod's 5353, `dnsForwarderPort` in `loop_dns_forwarder.go`), forwards the names of its
  list to the cluster
  DNS and refuses all others (upstream = the nameserver in the forwarder pod's own
  `/etc/resolv.conf`, i.e. the cluster DNS Service IP — read at startup,
  dialed directly by IP), and emits ONE Q4 audit JSON line per query on
  stdout:

  ```json
  {"time":"…","loop":"…","namespace":"…","source":"dns-forwarder","action":"query","target":"model-proxy.ns.svc.cluster.local","detail":"qtype=A rcode=NOERROR answers=10.96.240.10"}
  ```

  A refused query also has `"verdict":"blocked"` and `rcode=REFUSED`.
  `target` = the queried name, `detail` = qtype, rcode and the **answers**
  (A/AAAA records; CNAME targets; the rcode for NXDOMAIN/SERVFAIL) — exactly
  the "names and answers" R63 says the connect record did not carry. **The
  line rate is bounded without dropping names (P3-3):** within a short
  per-Loop window (a named constant, e.g. 5 s), a run of identical queries
  (same name, qtype, rcode, answers) coalesces into ONE line with a
  `count=N` field in `detail`; a query with a different tuple is always
  recorded on its own. A flood of identical queries yields one line per
  window (carrying the count), and the line rate is otherwise bounded by the
  number of DISTINCT names — so the information I284 asks for (names and
  answers) is never dropped; a rate limit that drops lines is not the right
  bound here, and is not chosen. The
  forwarder pod carries `coxswain.io/dns-forwarder-for=<loop>` (a new label,
  next to `coxswain.io/egress-proxy-for` / `-tool-proxy-for`,
  `internal/alerts/discover.go:62-69`) plus the proxy-component label so the
  manager's scoped Pod/Service cache (`ProxyComponentSelector`) and the relay
  see it. Readiness probe: TCP:5353 (the pod port;
  `loop_dns_forwarder.go:194-200`), like the egress proxy.
- **The list (T-204).** The operator gives the forwarder the list in the env var
  `DNS_FORWARDER_ALLOW` (`dnsForwarderAllow` in `loop_dns_forwarder.go`). It holds the
  Services of this Loop's model proxy, egress proxy and tool proxies, and an in-cluster
  repository host. The hosts of `spec.network` are not in it, because the egress proxy
  looks them up, after its own check. The sandbox and the verify Job share the list.
  - A name matches only as a whole. Letter case and a dot at the end do not count.
  - Only A and AAAA queries of class IN with one question are answered. Everything else is
    refused.
  - The forwarder writes a new query with the name of its list, so nothing else that the
    client wrote reaches the cluster DNS.
  - A name of the list plus one of the pod's search domains gets NXDOMAIN from the
    forwarder itself. A resolver then tries the name alone.
  - Without a list that it can read, the forwarder ends. The Loop shows why in
    `DNSForwarderNotReady`.
  - When the list changes, the operator replaces the pod. DNS does not answer until the new
    pod is Ready.
  - After an upgrade the operator replaces the old forwarder of every Loop that has a
    running sandbox or a verify Job, also of a held Loop. If it cannot, it stops both.
- **Routing the sandbox's resolver.** The operator already stamps
  `spec.podTemplate.spec.dnsConfig` on the sandbox (`loop_controller.go:3053-3072`,
  `ndots:1` for the KubeArmor `matchDNSQueries` allowlist) and stamps no
  `dnsPolicy` (nothing outside tests sets one), so the pod is `ClusterFirst`.
  On any policy other than `None`, `dnsConfig.nameservers` is **merged** into
  the generated resolver list (duplicates removed), not replacing it —
  stamping `nameservers: [<forwarder>]` alone would leave the cluster DNS
  FIRST in the sandbox's `resolv.conf`: the resolver uses the first
  nameserver, so queries would go to kube-dns, and once the fence blocks
  kube-dns every lookup would wait out its timeout (~5 s per query with glibc
  defaults) before falling back. The operator therefore stamps
  `dnsPolicy: None` and the WHOLE config: `nameservers: [<forwarder Service
  ClusterIP>]`, the `searches` the pod would otherwise have had
  (`<ns>.svc.cluster.local`, `svc.cluster.local`, `cluster.local`), and the
  existing `ndots: 1`. With `None` only the forwarder is in `resolv.conf`,
  and because the searches equal the ClusterFirst default, the resolver's
  query sequence for the allowlisted names is unchanged — KubeArmor's
  `matchDNSQueries` matches query NAMES, not the nameserver
  (`loop_controller.go:3072` stays true). The **Service ClusterIP** (not
  the pod IP) is the resolver target: it is stable across forwarder pod
  recreation, so a forwarder restart does not churn the sandbox pod. (The
  policy peer the fence uses is a different concern — see the fence bullet.)
  An envtest asserts the rendered pod spec (`dnsPolicy: None`, the nameserver,
  the searches, `ndots`), and the acceptance pastes the sandbox's
  `resolv.conf` from kind.
- **The fence.**
  - Agent netpol: the DNS egress rule switches from `dnsPeer()` (the
    `k8s-app: kube-dns` namespace selector, `dnsPeer()`,
    `loop_controller.go:6377`) to a
    **podSelector peer** on the forwarder pod (`coxswain.io/dns-forwarder-for=<loop>`,
    same namespace), ports 5353 UDP+TCP (`dnsForwarderIngressPorts()` — the
    forwarder **pod** port, not the service port: the policy is evaluated on
    the post-DNAT tuple, so the dport the policy sees is 5353, the same
    reason as the peer switch below) — the same shape the
    egress proxy's agent-netpol rule already uses (a podSelector on
    `egressProxyLabels`, `loop_controller.go:4582`). NOT an `ipBlock` on
    the Service ClusterIP: NetworkPolicy is evaluated on the **post-DNAT**
    destination, and kube-proxy (iptables/ipvs) rewrites the ClusterIP to a
    pod IP before Calico's policy sees the packet — so an egress rule whose
    only peer is `ipBlock: <ClusterIP>/32` allows nothing (ipBlock behaviour
    for a Service IP is implementation-defined in the K8s docs). With the
    kube-dns rule removed, that would leave the agent with no DNS at all (the
    gate holds, or the Loop fails on timeouts). The sandbox still ADDRESSES
    the Service ClusterIP in `resolv.conf`; only the policy peer changes.
    This is the same class as the "No IPBlock: an operator-resolved IP is
    unsafe" finding (`loop_verify_job.go:1952-1955`). **The direct kube-dns rule
    is removed** — otherwise the agent could bypass the forwarder by opening
    a UDP socket at the cluster DNS ClusterIP itself (an unrecorded name
    route — the I284 finding, moved one hop). The forwarder is the agent's
    only DNS route.
  - Forwarder netpol: ingress ONLY from the sandbox pod (`agentPeer`,
    `agentPodLabels`, UDP+TCP 5353 via `dnsForwarderIngressPorts()`,
    `loop_dns_forwarder.go:430`) and the verify Job pod (podSelector
    `coxswain.io/verify-for=<loop>`, the verify route below); egress ONLY to
    the cluster DNS (`dnsPeer()`) — its single outbound route.
  - KubeArmor's `matchDNSQueries` allowlist is untouched: it matches query
    NAMES, not the nameserver (`loop_controller.go:3072` stays true).
- **The gate.** The sandbox holds (Suspended) until the forwarder pod is
  owned by the Loop **and** Ready — the same `IsControlledBy`+`PodReady`
  gate as the model proxy (D35a) and egress proxy (I42b):
  `dnsForwarderReadiness` (`loop_dns_forwarder.go:481-508`), fail-closed
  (absent/unreadable → hold). The
  hold is SURFACED on the Loop (R26 I90: a held path must be visible from
  `kubectl cox describe`): a `DNSForwarderNotReady` condition — True while
  the gate holds, a stable reason phrase plus ONE Warning Event on the
  transition, cleared when the pod is owned+Ready — following the model
  proxy's `ModelProxyNotReady` pattern (F84, `loop_controller.go:3127-3156`)
  rather than the egress proxy's older silent-hold precedent (which predates
  the surfaced-hold pattern the reviewer's P3-2 flags).
- **The relay.** `alerts.PodDiscoverer` gains a third label entry
  (`DNSForwarderLabel → "dns-forwarder"`); `ParseLine`
  (`internal/alerts/alerts.go:253`) gains a DNS branch (distinctive fields:
  `source: dns-forwarder` + the `answers`/`rcode` shape — it must not be
  reachable via the `verdict`/`tool`/`Operation` branches). A
  refused lookup has the verdict `blocked` and counts in `blockedCount` (Q5), with
  the source `dns-forwarder` (T-204). KubeArmor's `matchDNSQueries` stays as a
  second layer. A lookup that KubeArmor blocks does not reach the forwarder, so it
  does not count twice.
- **The verify Job is routed through the forwarder too (P2-1).** The clone
  and deliver Jobs keep resolving through the cluster DNS directly —
  operator-owned, they execute no agent-written code. The VERIFY Job is
  different: it executes the agent's diff (`go test` / `go build` on the
  agent's workspace), and before this PR its netpol allowed `dnsPeer()`
  directly — so agent-controlled code kept an unrecorded name route, in the
  very Job that runs it. That DNS egress rule is now the forwarder peer at
  `loop_verify_job.go:1964-1981`. That is the I284 finding moved
  from the sandbox to verify, and leaving it would defeat the audit's point
  in exactly the phase where the agent's behavior is judged. The verify pod
  gets the same treatment as the sandbox: `dnsPolicy: None` +
  `nameservers: [<forwarder Service ClusterIP>]` + the default searches +
  `ndots: 1`; its netpol's DNS egress rule switches from `dnsPeer()` to the
  forwarder's podSelector peer; and the forwarder's ingress admits the
  verify pod (the podSelector above). The forwarder is alive for this: it is
  owned by the Loop (not the sandbox) and its cleanup predicate is the input
  vanishing, not the sandbox's operating mode — the sandbox is Suspended
  during `Verifying` (`loop_p2f_paused.go:165`) while the model proxy, on the
  same lifecycle, stays up.
- **Known limitation (upstream, P3):** the upstream is the first nameserver
  in the forwarder pod's OWN `/etc/resolv.conf`, read at startup and dialed by
  IP; the exchange uses the `miekg/dns` default 2 s timeout. On a cluster with
  NodeLocal DNSCache, that nameserver is the node-local cache IP
  (169.254.20.10), which the forwarder netpol's egress (kube-dns only)
  would not match — every forwarded query would SERVFAIL. The hermes-style
  clusters this project targets have no NodeLocal DNSCache, so the acceptance
  runs are unaffected; a NodeLocal cluster needs the netpol egress extended
  to the cache IP (or the upstream pinned to the cluster DNS Service IP)
  before the forwarder can be used there.
- **Unchanged:** the clone and deliver Jobs keep resolving through the
  cluster DNS directly — operator-owned, they execute no agent-written code,
  so their DNS is not an agent exfil route (part 1 moved the clone out of the
  sandbox; the Jobs were never the I284 finding).

## The ADR correction (I284 acceptance)

`ADR-0007:676-684` (the line shifted from 649-651 by I285/#565) becomes
what is actually true: the agent's egress is audited at **two points** — the
egress proxy for every TCP/HTTP(S) connection, and the per-Loop DNS forwarder
for every name resolution (name + answer) — and the DNS forwarder covers the
**verify Job as well as the sandbox pod**: the verify Job executes the agent's
diff, so its name resolutions are agent-controlled and would otherwise remain
an unrecorded route (P2-1 — decided here: the verify Job is routed through
the forwarder, NOT recorded as an accepted residual). The KubeArmor records
remain the second source for blocked raw-TCP bypasses **in the design only**:
I285 (#565, on main) showed the BPF agent emits no Network events for
short-lived user-process connects in the lab, so the ADR (as merged in #565)
carries that caveat — whether a blocked raw connect produces a KubeArmor
record at all is unproven — and the forwarder's audit does not depend on it.
The repo route no longer exists at all (part 1: the agent's netpol has no
repo rule; the clone runs in the operator Job). The failure-mode table gains
the forwarder row (gated like the model proxy, surfaced like
`ModelProxyNotReady`).
After the change, the old wording is grepped across `internal/` and
`docs/` (R39 D88, positive control).

## Acceptance evidence

- **Real component output (R49 I220):** a spec parses testdata copied byte
  for byte from a run of the REAL forwarder binary against a stub upstream
  (name + answer lines, committed as testdata); one kind run (local
  `coxswain` cluster — Calico there too, the same CNI as hermes and
  kind-ref; the fence and the resolver change use only standard
  `dnsPolicy`/`dnsConfig` and podSelector peers, no CNI-specific mechanism)
  shows the non-empty result end to end: the sandbox's `resolv.conf`
  nameserver is the forwarder ClusterIP, the forwarder's log carries the
  agent's model-proxy name + answer, and the relay's Q4 stream shows the
  `dns-forwarder` record.
- **The bypass is closed (P2-2):** a kind probe from the sandbox pod shows
  the fence, not just the recording: a query addressed straight at the
  cluster DNS (e.g. `nslookup kubernetes.default <kube-dns ClusterIP>`, or a
  raw UDP/53 send at the kube-dns address) FAILS — the netpol drop
  manifests as a client timeout (no response, no rcode), so the probe records
  the timeout as the failure — and the positive control, the SAME name
  through the forwarder, succeeds AND appears in the forwarder's log. Both
  are pasted with the file and line of each. The same probe pair runs from
  the verify Job pod (the verify route, P2-1).
- **envtest:** the forwarder pod/Service/netpols are ensured (labels, owner
  refs, the agent netpol's podSelector peer on the forwarder label and the
  removed kube-dns rule — same-Loop update spec when the rule lands); the
  sandbox pod's `dnsPolicy: None` + full `dnsConfig` (nameserver, searches,
  `ndots`) and the verify pod's; the `DNSForwarderNotReady` condition is set
  while the gate holds and cleared at owned+Ready; the gate spec (held until
  owned+Ready) FAILS when the gate is disabled (mutation in a scratch
  worktree, recorded).
- **Kind run:** a full Loop reaches Succeeded; evidence saved under
  `.samples/i284b-dns/` (forwarder log, relay stream, netpols, sandbox
  `resolv.conf`, Loop status). The lab/cluster is restored to a `main`
  build after the run.
