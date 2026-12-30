# Spec: the DNS forwarder refuses names that are not allowed

**Status:** accepted: T-204, #784, `3155ef9`, on `main` and not in a release yet.
Priority P1. Left: two missing specs (T-217), and criterion 15 with the release.
**Origin:** T-173 (evidence in `.samples/t173/0-dns.txt` and `.samples/t173/0-dns/`).
**Changes:** `docs/I284B-DNS-FORWARDER.md` ("The forwarder RECORDS; it never blocks") and ADR-0007.

## Problem

An agent needs to look up only the names of its own proxies, and of its repository when
that is in the cluster. Today the list also has the hosts of `spec.network`
(`internal/policy/effective.go:196-198`). Only KubeArmor refuses other names, and it does
not refuse all of them.

- **Shown on 629aa9a (T-173):** a lookup through the resolver of the system is refused
  for a name that is not in the list. A program in the agent container that sends its own
  query gets an answer, 10 of 10 times, also for a name on the internet.
- **Read in the code, not run:** the verify Job runs code that the agent wrote. Its DNS
  goes through the same forwarder, and the engine writes no KubeArmorPolicy for it
  (`internal/engine` has policies for the agent and the proxies only). So no part of the
  system refuses a name there.
- **Read in the code, not run:** the code that makes the list is the same in v0.3.10.

A DNS name can carry data. A program could send small amounts of data out of the cluster
in the names that it looks up. The per-Loop forwarder records each lookup, but nothing
blocks it. By the code, a forwarder record never counts as blocked
(`parseDNSForwarder` in `internal/alerts/alerts.go`). Whether KubeArmor reports such a
lookup in `PolicyBlocked` is not measured: in the T-173 run no KubeArmor alert reached
the operator, also not for the lookups that KubeArmor refused.

Connections are not affected. The NetworkPolicy refused every forbidden connection in the
T-173 tests.

## Users

- The owner of a cluster, who relies on the fence to keep the data of a Loop inside.
- The person who reads `PolicyBlocked` and the audit, and must see a refused lookup.

## Scope

1. The per-Loop DNS forwarder gets a list of allowed names from the operator. It answers
   those names and refuses all others. This works without KubeArmor.
2. The list has only names that the operator itself puts into the pods: the model proxy,
   the egress proxy, the tool proxies, and an in-cluster repository when the pod talks to
   it directly. Names of an AgentPolicy (`spec.network`) are **not** in the list: the
   egress proxy looks them up, not the agent. **This is a change for users:** a program
   that looks up an allowed host itself, before it uses the proxy, works today and will
   fail.
3. The agent and the verify Job share one list with the names of both. All of these are
   names of the platform inside the cluster, and the NetworkPolicy still decides who can
   connect. Two lists would need two ports or a second forwarder.
4. A refused lookup is a blocked action in the audit and in `PolicyBlocked`.

## Out of scope

- The gap in the `exec` and `files` lists (ADR-0017 and T-173).
- A change of KubeArmor, or a report to its project. That is a separate decision.
- The clone, deliver, Judge and memory Jobs. They run no code that the agent wrote.
- A list of DNS names that a user can set.

## Acceptance criteria

1. **Refused.** For a name that is not in the list, the forwarder answers `REFUSED`. It
   sends nothing to the cluster DNS. A spec with a stub upstream shows that the upstream
   gets no query, over UDP and over TCP.
2. **Exact names.** A name is allowed only if it is equal to a name in the list, without
   regard to upper and lower case and a dot at the end. A name below an allowed name
   (`data.<allowed name>`) is refused, except the forms in criterion 2a. The list uses the
   same cluster domain as the URLs of the proxies (`clusterDomain()`), and so does the
   search list of the pods, which has `cluster.local` fixed today.
   - **2a. Search-list forms.** For a name in the list, the forwarder also knows the exact
     forms that the search list makes from it. It answers those itself with `NXDOMAIN`, and
     sends nothing to the cluster DNS. `REFUSED` is wrong here: glibc then stops, and an
     allowed short name such as `gitea.samples.svc` fails
     (`.samples/t204-review/resolver-refused.txt`). A spec runs the real order of queries
     of a resolver for a short name.
3. **Only address lookups.** For an allowed name, only the types A and AAAA are sent on.
   Another type, another class, or a message with more than one question is refused.
4. **No free text goes upstream.** The forwarder builds a new query from the name in its
   list and the type, with a new query ID. It does not send the bytes of the client on: a
   spec shows that the ID, extra sections, options and the letter case of the client do not
   reach the upstream. The answer to the client has the client's own ID and question, with
   its letter case. A spec with a mixed-case question covers both directions.
5. **Fails closed.** Without a list, or with a list that it cannot read, the forwarder
   refuses every name, and the Loop shows why. It never answers all names.
6. **The list follows the Loop.** When a tool proxy, the egress proxy or the repository
   changes, the list changes too. A same-Loop envtest spec changes the input and
   reconciles again. The PR says how long DNS is away during the change. The two points of
   criterion 11 apply here too.
7. **The verify Job.** From a verify Job, a name outside the list is refused, and the
   checks of a Loop with an in-cluster repository and of a Loop with an external
   repository still pass.
8. **Visible.** A refused lookup is written with the verdict `blocked`, the name, and the
   source `dns-forwarder`. It counts for `PolicyBlocked`. When KubeArmor and the
   forwarder both refuse the same lookup, the PR says if it counts once or twice. Long
   names and many different names cannot flood the log or the memory of the operator: the
   limits that exist for the relay apply, and a spec shows it. A spec parses a real line of
   the new forwarder and checks the source and the count: today `ParseLine` sends each
   record with a `verdict` key to `parseEgress`, and `parseDNSForwarder` always sets
   `Blocked` to false.
9. **Learn mode.** For a Loop in learn mode (all its policies are `auditOnly`, D108), the
   PR states what the forwarder does with a name outside the list. The default is that it
   refuses it too, because the list holds only names of the platform and not names that
   the user must learn. If that breaks learn mode, stop and ask the product-owner.
10. **Without KubeArmor.** With `--allow-unenforced` the forwarder still refuses names.
11. **The upgrade.** After an operator upgrade, a Loop that is running gets a forwarder
    with a list, or is held with a reason. It never goes on with an old forwarder that
    answers all names without anyone seeing it. Two paths break this today, and each needs
    a spec:
    - `dnsForwarderReadiness` checks the owner and `Ready` only. It must accept only a pod
      with the current spec hash that is not being deleted. Until then, the gates for the
      sandbox and the verify Job hold.
    - `ensureDNSForwarder` runs after `validateStep`, so a Loop that is held there keeps its
      old forwarder. The operator must replace the forwarder of such a Loop too. If it
      cannot, it stops the sandbox and the verify Job of the Loop. A pod that runs code of
      the agent never goes on with an old forwarder because its Loop is held.
12. **Each rule can fail.** For each of the criteria 1 to 5, a mutation that removes the
    rule makes a spec fail. The PR has the exact diffs, commands and output.
13. **Kind run with KubeArmor.** In the agent container of a real Loop, repeat the three
    ways of `.samples/t173/0-dns.txt`, over UDP and TCP, for a name on the internet and a
    name in the cluster. All are refused. The control, the model proxy, resolves in all
    ways. The same build from before the change answers one of them, as the positive
    control. The probe and its output stay in `.samples`; the PR names the result and the
    file, and does not describe the way around the list before the fix is released.
    KubeArmor runs with `logPath=stdout`, and an alert for a refused lookup shows that its
    records reach the operator (for criterion 8). The Loop reaches `Succeeded`, and the operator log has 0 `forbidden` lines.
14. **The other ways out.** In the same run: a query sent straight to the cluster DNS gets
    no answer, from the agent and from the verify Job. A host that the egress proxy does
    not allow is refused before the proxy looks it up (`cmd/egress-proxy/main.go` checks
    the list first in `handleConnect`; a spec covers this for CONNECT and for plain HTTP).
15. **Docs.** `docs/I284B-DNS-FORWARDER.md`, ADR-0007, OPERATOR.md, TROUBLESHOOTING.md and
    QUICKSTART.md ("a direct DNS lookup for a non-allowlisted name is blocked") say what is
    true after the change. UPGRADE.md names two changes: names outside the list are refused
    for the agent and the verify Job, and a program can no longer look up a host of
    `spec.network` itself. It must use the egress proxy, as `HTTPS_PROXY` tells it. Paste the search for the old
    wording ("never blocks") with a positive control. The release notes name the fix, and
    the notices on the pages of v0.3.10 and v0.3.11 name the release that has it (D136).

## Limits that stay

- With musl (Alpine images), a refused lookup takes about 5 seconds, because musl waits for
  a better answer. An allowed short name also fails with musl today; this does not change.
- A program can still try names. The number and the time of its refused lookups are visible
  in the audit, but they do not leave the cluster.
- The forwarder protects only pods that use it. The NetworkPolicy is what keeps the agent
  from another DNS server. On a cluster whose network plugin does not enforce
  NetworkPolicy, this fence does not hold.
