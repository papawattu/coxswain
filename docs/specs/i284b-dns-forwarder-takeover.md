# Spec: I284B (D146a) part 2 — takeover of PR #562: the per-Loop DNS forwarder

**Status:** accepted: T-47, #562, `1f2fe04`, released in v0.3.10.
Originally proposed (product-owner, 2026-12-09)

**Origin:** R63 I284 (`docs/REVIEW-PHASE1-R63.md:50-68`): the sandbox's
direct-to-kube-dns route bypasses the egress proxy, so the activity audit
holds at most a connect record — no name, no answer; ADR-0007's "every
external connection is audited" claim is false for DNS. **D146** (R63:129-133,
owner answer 11-29): **(a)** close the repo route (part 1, done via #560)
**and record the DNS names and answers** — "from the CNI's DNS log or a
per-Loop DNS forwarder". This spec covers part 2 as implemented by
**PR #562** (`note/i284b-dns-forwarder`, head `9b38280`, last moved 12-05).
Requested by the orchestrator (mail ddeed3366d, 2026-12-09) as the last
stale-queue item, with the acceptance items: kind proof of real DNS-query
audit records per I220, RBAC `can-i`, and the I226(e) dry-run.

## The design is DECIDED — no architect pass needed

The orchestrator asked whether D146(a) part 2 needs the architect. It does
not; the design is fully settled on the branch:

- **The mechanism choice is made and documented**: the design note
  (`docs/I284B-DNS-FORWARDER.md`, on the branch) rejects D146's
  CNI-DNS-log option with reasons (no standard per-query DNS logging on the
  fleet's CNI — new BPF/socket instrumentation per CNI, not portable across
  the two lab clusters, and connect-only: the same blind spot KubeArmor
  already has) and adopts the **per-Loop DNS forwarder**: a new subcommand
  of the OPERATOR image (`cmd/dns-forwarder`, like the egress proxy — no new
  image), a per-Loop pod `<loop>-dns` + ClusterIP Service, and the sandbox
  and verify Job routed through it (`DNSPolicy=None` + explicit
  `dnsConfig`), with the direct-kube-dns egress rule removed so the forwarder
  is the only DNS path (podSelector peer on 5353 UDP+TCP).
- **Two review rounds are done.** Round 2 (verdict CHANGES, review
  `6203079235`) carried three P1s (no `searches` list → short names broke;
  the gate waited for a ClusterIP instead of an owned+Ready pod; the
  release wiring) plus P2/P3 items; all are addressed on the branch
  (fixes through `8eb3382`/`9b38280`, the F93b spec sequence fixed, and an
  unpatched kind rerun SUCCEEDED on 12-05, loop `samples/i284b-dns2`).
- **The ADR correction and the single write-site discipline** (the
  `DNSForwarderNotReady` condition is written only by
  `ensureDNSForwarder`, one flap-guarded Warning Event) are in.

This task is therefore a **takeover of a reviewed implementation**: rebase,
re-verify, complete the acceptance proofs that the orchestrator names, get
the round-3 verdict, merge. It is NOT a redesign.

## State of the branch (2026-12-09, main at `b521fd1`)

- `mergeable=CONFLICTING`, `mergeStateStatus=DIRTY` — the rebase is real
  work. Expect conflicts where main moved after 12-05: `Dockerfile` (#575
  provenance labels), `hack/image-args*.sh` (#575/#620),
  `internal/controller/loop_controller.go` (T-26's `GOCACHE`/`GOMODCACHE`
  env append beside the sandbox routing), `api/v1alpha1/loop_types.go` + the
  regenerated CRDs (#576's parent-object immutability rules, #573's status
  guard). Resolve conflicts **mechanically** (keep both sides' behaviour);
  a conflict that can only be resolved by changing gate, routing, or
  readiness semantics is a STOP — go to the orchestrator/architect.
- Review state: the latest verdict is the round-2 CHANGES; the builder's
  fixes and the unpatched kind rerun are recorded in the PR, but **no
  round-3 verdict exists yet** — the reviewer re-checks the P1 fixes and the
  rebase at the new head and issues it. PENDING review list is `[]`.
- Round-2 P1s were caught by mutations (b1/b2/c/d in the PR body); the
  gate-mutation (d) is re-run at the new head as part of this task.

## Scope (takeover — one builder, one PR #562)

1. **Rebase onto the current `main`** (in a worktree, never the shared
   checkout; push as the branch moves). Then: full controller suite green,
   `make lint` green, the `cmd/dns-forwarder` specs green, at the new head —
   all recorded in the PR with the focus commands and output.
2. **Round-3 re-review** with the reviewer on the rebased head (comment
   review; a later `Verdict: OK` supersedes the round-2 CHANGES per house
   convention). The builder addresses findings with follow-up commits and
   never resolves its own threads.
3. **Kind acceptance — a NEW run on the rebased head** (the 12-05 capture
   predates the rebase and stands as provenance only; house rule R42/R43:
   the behaviour PR's evidence must reflect the merged tree):
   - (a) *I220 real-component output:* regenerate the relay testdata from a
     run of the REAL forwarder binary at the new head and diff it against
     the committed `internal/alerts/testdata/dns-forwarder.log` — byte
     identical (or the testdata is updated from the real output, never
     hand-edited); then one kind Loop whose evidence shows the non-empty
     audit end to end: the sandbox's `resolv.conf` nameserver IS the
     forwarder ClusterIP (with the `searches` and `ndots:1`), the
     forwarder's log carries the agent's query with name + answer, and the
     relay's Q4 stream shows the `source=dns-forwarder` record (with file +
     line for each claim).
   - (b) *The bypass is closed (P2-2), both routes:* a probe from the
     sandbox pod AND from the verify pod shows a query addressed straight at
     the kube-dns address timing out (the netpol drop) while the SAME name
     through the forwarder succeeds and appears in the forwarder's log.
     Both probes, with their file/line, in the evidence.
   - (c) *Exactly ONE `DNSForwarderNotReady` Warning Event* for the whole
     run (the flap guard) and the Loop reaches `Succeeded`
     (`verify.verifiedCommit` set, no new conditions beyond the
     forwarder's own).
4. **RBAC coverage proof (house rule B1-P1):** the diff adds **NO**
   `kubebuilder:rbac` markers (verified by grepping the branch diff — the
   forwarder reuses the operator's existing pods/services/networkpolicies/
   events rules). On the kind cluster, show `kubectl auth can-i <verb>
   <resource> --as=<the operator's ServiceAccount>` returning `yes` for
   every verb/resource the new code paths use (the forwarder pod's
   create/update/get/list/watch/delete, the Service's
   create/update/patch/get/list, the NetworkPolicies'
   create/update/get/list, events create/patch), and **zero** `forbidden`
   lines in the operator log across the whole Loop lifecycle (create +
   delete). If a rule is actually missing, that is a gap to STOP and report
   (with the failing `can-i` output), not a workaround.
5. **I226(e) dry-run:** render `install.yaml` and the chart at the new head
   and `kubectl apply --dry-run=server` both against a lab cluster with the
   current CRDs — clean; and `hack/image-args-test.sh` passes (exactly one
   `--dns-forwarder-image=<manager image>` in every render).
6. **Gate mutation re-run at the new head:** disable the owned+Ready gate
   (the PR-recorded mutation d: `if false && dnsNotReady && …`) in a scratch
   worktree; the gate spec FAILs; record the exact diff + focus command +
   output; delete the worktree.
7. **Docs carry over:** the ADR-0007 correction (superseded wording marked)
   and the design note land with the rebase; line references refreshed where
   the rebase moved code. The R63 I284 item tick (part 2) is a LATER
   review-doc PR with the squash hash (I57) — not this PR.
8. **Evidence hygiene (R42 I168 / R25 I84 / I76):** every capture opens
   with `# sha: <head>`; no Secret data; the cluster is restored to a
   `main` build after the run and the PR says so.

## Out of scope

- **The `workspace.repo` CEL finding** (the PR's "Finding for review": the
  rule allows unresolvable `.svc` short names, so a Loop with such a URL
  fails its verify clone with `Could not resolve host`). Ruled: tracked
  separately, NOT part of this takeover. The forwarder recording that
  NXDOMAIN is the audit working as designed, and the clone failure already
  surfaces a clear error; tightening the CEL rule is an API-surface change
  (validation semantics + CRD regeneration) with its own spec.
- **D154** (#563/#568, the shell-free exemption) — still held, its own
  track, untouched.
- **Any change to the forwarder's mechanism** (UDP+TCP with TCP-mirrored
  upstream, the 5 s coalescer with client-address identity, the
  owned+Ready gate, the single condition write site): these are
  review-decided. If the rebase forces a behaviour change to resolve a
  conflict, STOP and report — do not redesign inline.

## Acceptance criteria

1. **Rebased and green.** PR #562's branch is rebased onto the `main`
   current at merge time; at the new head: full controller suite
   `go test ./internal/controller/ -count=1` exit 0, `make lint` exit 0,
   `go test ./cmd/dns-forwarder/ ./internal/dnsforwarder/ -count=1` exit 0 —
   commands + output in the PR; `mergeable=MERGEABLE` (or the equivalent
   re-checked after the final push).
2. **Round-3 verdict OK.** The reviewer's round-3 comment review on the
   rebased head carries `Verdict: OK` (or OK + notes) and supersedes the
   round-2 CHANGES; no review threads unresolved, no PENDING reviews
   (`[]` by the API check).
3. **I220 real-output kind proof (new run, rebased head):** the testdata
   diff against the real binary's output at the new head is byte-identical
   (or updated from it); the kind Loop's evidence shows, each with file +
   line: the sandbox `resolv.conf` nameserving the forwarder ClusterIP with
   the search list + `ndots:1`; a forwarder log line carrying the agent's
   model-proxy name with its answer; a relay Q4 record with
   `source=dns-forwarder` and the answers/rcode shape.
4. **Bypass closed + flap guard + Succeeded (kind):** the
   direct-kube-dns probe times out and the same-name-through-forwarder
   probe succeeds (and is logged) from BOTH the sandbox pod and the verify
   pod; exactly one `DNSForwarderNotReady` Warning Event for the run; the
   Loop reaches `Succeeded` with `verify.verifiedCommit` set.
5. **RBAC proof (B1-P1):** the branch diff adds zero
   `kubebuilder:rbac` markers (grep, pasted); `kubectl auth can-i` prints
   `yes` for every verb/resource the new code paths use, run `--as` the
   operator's ServiceAccount; zero `forbidden` lines in the operator log
   over the full Loop lifecycle. Both pasted.
6. **I226(e) dry-run clean:** `kubectl apply --dry-run=server` of the
   rendered `install.yaml` and the chart succeeds against the lab cluster
   with the current CRDs; `hack/image-args-test.sh` exit 0 with the
   exactly-one-`--dns-forwarder-image` assertion output.
7. **Gate mutation at the new head:** the exact PR-recorded diff
   (gate disabled) in a scratch worktree makes the gate spec FAIL (the
   failing spec named), with the diff + focus command + output recorded;
   worktree removed.
8. **Scope discipline:** the diff against the pre-rebase branch head
   contains only the conflict resolutions (mechanical, behaviour-preserving)
   plus any rebase-driven line-reference refreshes in the docs; the
   ADR-0007 correction and the design note are present; no out-of-scope
   files touched (the `workspace.repo` CEL rule is NOT modified).
9. **Evidence hygiene + restore:** captures carry `# sha:` headers; no
   Secret data in any capture; the cluster is restored to a `main` build
   and the PR records it (I76).
