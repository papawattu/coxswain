# Spec: I286 — the model proxy's per-request audit, counted and proven on kind

**Status:** accepted: T-1 and T-2, #579 and #584, `9e9ff94`, released in v0.3.10.
Originally proposed (product-owner, 2026-12-05; erratum 2026-12-05: AC4/AC5 identity corrected —
`requests` is the total of forwarded requests, `unmeteredRequests` a subset; Scope 2 run
cluster changed to devbox local kind `coxswain`, human-approved; erratum 2026-12-06: AC2
relaxed to a terminal phase with at least 1 metered request — reaching `Succeeded` is
I289's acceptance (owner PR #566, SA2b), not I286's)
**Origin:** R63 I286 (`docs/REVIEW-PHASE1-R63.md:105-116`).
**The claim it backs:** `CONTEXT.md:129` ("the model proxy itself audits every
model request") and ADR-0007 Q4's trusted-source list, as amended by #565
(`1314913`, I285).

## Problem

The activity audit's record of model traffic rests on the model proxy. Since
#565 (I285) the ADR names the eBPF source's scope limit — it records no
network events for short-lived sandbox processes, so the runner's connects to
the proxy are not recorded there — and `CONTEXT.md:129` states "the model
proxy itself audits every model request". One JSON line per forwarded request
goes to the proxy pod's stdout
(`internal/proxy/proxy.go:291-317`:
`{time, loop, namespace, source:"model-proxy", action:"usage", model,
promptTokens, completionTokens, path, status, usagePresent}`). That makes the
proxy's lines the only complete record of model traffic — and no run has ever
proven the claim on a real cluster.

- R63 I286: no lab run saved a proxy pod's log; no run shows the lines exist
  on a real Loop, or that the count is right.
- The closest existing evidence (`.samples/sa2b-20261204/`, an owner session
  on 2026-12-04 — not team evidence): `proxy4.log` holds 65
  `source:"model-proxy"` audit lines, all with `usagePresent:true` (zero lines
  with `usagePresent:false`); `loop-status-final4.yaml` shows
  `status.budget.requests: 64` and no `unmeteredRequests` (i.e. 0), with
  `lastUsageReadAt: "2026-12-04T01:44:45Z"`; the `/coxswain/usage` readings
  (`usage.json`, `usage2.json`, `usage4.json`) are all **empty files** — the
  reading was never actually captured. The 65-vs-64 delta is unreconciled and
  its cause is unknown (it cannot be explained by unmetered requests).
- The committed lab harness (`hack/agent-matrix-lab.sh:643`) saves the proxy
  log per Loop and its T3 verdict counts the audit lines, but it never
  captures the `/coxswain/usage` reading and never reconciles the count
  against it.

Until this is proven, "the model proxy audits every model request" is an
unproven ADR claim, and the audit's model-traffic coverage is an unverified
gap.

## Users

- The operator / auditor who reads the activity audit as the record of what
  the agent did, model calls included.
- Reviewers and the product owner, who need the ADR claim evidenced on kind.

## Scope

1. **The run harness.** Capture, while the proxy pod is alive and before
   cleanup, in addition to what the harness already saves:
   - the model proxy pod's full stdout (already saved per Loop at
     `hack/agent-matrix-lab.sh:643`);
   - the `/coxswain/usage` reading (the proxy's own cumulative counter
     reading: `bootID, promptTokens, completionTokens, requests,
     unmeteredRequests` — `internal/proxy/meter.go:36-49`, served on the pod's
     9090; the endpoint is operator-only) saved as a named JSON file;
   - the Loop's final YAML (already captured).
   The change lands on the committed harness (`hack/agent-matrix-lab.sh`); the
   architect decides the exact mechanism for the reading (e.g. curl the pod IP
     from the kind host, an exec, or an ephemeral pod). Per the test norms the
   changed block gets an execution test: the real changed block run with a
   stubbed `kubectl`/`curl`.
2. **One kind run.** One Loop on devbox's local kind cluster `coxswain`,
   standard-agent harness, the `samples/gocli` repo, the lab model
   (qwen3.8-27b at `192.168.1.20:8000` as in the sa2b run), run to terminal
   `Succeeded`. (Erratum, 2026-12-05, human-approved: kind-ref (b1) is
   unusable — its host disk is degraded (O_DIRECT 64k writes ~200ms, etcd
   ops up to 2.5s, agent-sandbox-controller keeps losing its leader lease),
   b2 runs on the same disk, and the fix is owner work on pve2. The local
   cluster must reach the lab model from inside the cluster; if it cannot,
   the builder reports blocked, per the note below.)
3. **Reconciliation + evidence.** The run's PR reconciles the audit-line
   count against the proxy's own reading and against `status.budget`, per the
   acceptance criteria below.

## Out of scope

- **I285 / the eBPF source:** closed by #565 (the doc change, `1314913`). This
  spec does not reopen it.
- **The relay following the model proxy:** not required by Q4 (R63 I286). The
  proxy's own stdout is the audit source; the relay captures the egress and
  tool proxies.
- **Egress / tool proxy audit lines:** a relay concern, not this spec's.
- **The audit line's format:** one line per forwarded request is the design;
  this spec checks the count, not the shape (AC3 checks the shape as a
  precondition, per R25 I84's "validate meaning, not parse").
- **A count defect, if one is found:** that is a release defect (R26 I90) —
  report it as a bug, fix it in the release code (proxy/meter), and re-run. It
  is never worked around in the harness.
- **The in-flight PRs** #562, #563, #566, #568, #573, #575, #576, #577: this
  spec neither takes them over nor amends them; the team leaves them to their
  existing flow.

## Acceptance criteria

1. The run's harness saves the model proxy log and a **non-empty**
   `/coxswain/usage` reading to named files under `.samples/<run-id>/` before
   cleanup. The PR names the file paths and shows they exist and are
   non-empty.
2. One kind Loop on `main` reaches a **terminal phase** (Succeeded or
   Failed — which terminal phase the standard-agent Loop lands in is the
   agent's property, not I286's), with **at least 1 metered model request**:
   the saved proxy log (AC1) contains at least one `source:"model-proxy"`
   line with `usagePresent:true`, and the saved `/coxswain/usage` reading
   (AC1) is non-empty. The PR pastes the final phase and the conditions it
   relies on (meaningful fields, not just that the YAML parses — R25 I84).
   **Erratum 2026-12-06 (T-2 attempt 1; product-owner mail 1671c34684, orchestrator ca1a839d5d):** the original AC2 required
   `Succeeded`, which is unprovable on `main` — `agents/Dockerfile:91` packs
   the `hello` test fixture (a calculator with no file tools) as the
   production standard-agent image, so a gocli Loop ends `Failed`/`Stalled`
   (R64 I289, being fixed by the owner's in-flight PR #566, slice SA2b —
   agreed not to touch). The property "a standard-agent Loop reaches
   `Succeeded`" is I289's own acceptance and belongs to #566's evidence, not
   I286's. The count (AC4/AC5) is phase-independent: it needs a usage
   reading, not a successful Loop.
3. Every `source:"model-proxy"` line in the saved proxy log carries the full
   record: `time`, `loop` (equal to the Loop's name), `namespace`, `source`,
   `action:"usage"`, `model`, `promptTokens`, `completionTokens`, `path`,
   `status`, `usagePresent`. The PR shows a jq assertion over the saved file
   and a positive control (R25 I84, R28 I92).
4. **The audit-line count equals the proxy's own reading:**
   `requests` from the saved `/coxswain/usage` reading — the total of
   forwarded requests. `unmeteredRequests` is a subset of `requests`, not an
   addition to it (meter.go:96,107-108: both `Add` and `AddUnmetered` bump
   `requests`), so the criterion is `audit lines == requests`. Both numbers
   are pasted. The Loop makes at least one metered request
   (`requests ≥ 1` in the reading) — a zero count proves nothing (R28 I92).
5. `status.budget.requests` from the Loop's final YAML equals the AC4
   count (the operator folds the same `requests` total into `status.budget`,
   loop_p2d_budget.go:645), or the PR explains the delta with named evidence
   (file + line) — for example the operator's last read
   (`lastUsageReadAt`) lagging the final request by a reconcile. An
   unexplained delta is not a pass.
6. If the proxy pod was recreated during the run (boot-ID change between
   reading and `status.budget.lastBootID`, or in the operator log), the saved
   log covers every boot and the per-boot counts are summed to the AC4/AC5
   totals; otherwise the PR shows one boot-ID across reading and log.
7. No skipped or unproven step prints PASS (R25 I84): if the reading or the
   log cannot be captured, the run's verdict is NOT PROVEN and the gap is
   stated, with the failing command and its output (R28 I92).
8. The evidence (file paths, commands, pasted outputs) lives in the PR body;
   nothing under `.samples/` is committed (I68).

## Notes for the team

- The AC4 comparison is the heart of the item: one audit line per
  forwarded request, metered or not — `RoundTrip` meters every forward
  (`internal/proxy/proxy.go:254-289`) and both meter paths bump
  `requests`, so `requests` is the total and `unmeteredRequests` a subset of
  it (meter.go:96,107-108). The committed testdata backs the identity:
  `hack/testdata/agent-matrix/c-hermes.proxy.log` holds 21
  `source:"model-proxy"` lines (12 with `usagePresent:false`), the reading is
  `requests=21, unmeteredRequests=12`, and `c-hermes.loop-end.json` shows
  `status.budget.requests=21` — not 33.
- The 65-vs-64 observation above is the working hypothesis to beat: if the
  new run reconciles cleanly, the spec is done with the harness change and the
  evidence; if it cannot, AC7/AC8 apply and a bug goes against the release.
- If the lab model (`192.168.1.20:8000`) is unavailable at run time, the
  builder reports blocked rather than swapping models silently.
