# ADR-0012: the verify canary fetches Go modules through the Loop's egress proxy

**Status:** accepted (architect, 2026-12-06, for T-19 — the human-filed bug on Loop
`cox-builder-1-t-18-1`, operator v0.3.9, `verify.preset: go`; merged to main as
3279013, PR #598, 2026-12-07).

## Context

The F60/D17.1 negative-control canary (the verify Job's `canary` init container)
generates a forced-`t.Fatal` canary test in each tested package (≤ CAP 50) and
judges each package on a random token in the `go test -json` stream. Exit
contract: 0 = control held; 43 = subverted (terminal); 44 = unavailable (infra,
bounded); 45 = build-fail (infra, bounded); 46 = tests removed (terminal)
(`internal/controller/loop_verify_job.go:724-953`).

The canary runs in the operator's built-in Go image on its own scratch and today
carries **no network**: "It needs no git credential and no network (go test on
local packages; a module that needs a fetch would fail to build → 45, the
correct fail-closed behaviour)" (`loop_verify_job.go:669`). On a repo whose
tested packages import outside modules, every such package build-fails —
deterministically, on every attempt.

Measured (T-19): the canary has no proxy env, so `go` dials
`proxy.golang.org` directly; the verify NetworkPolicy drops the connection;
each of 34 packages build-fails after ~1 min of TCP timeout ≈ 30 min against
the Job's `activeDeadlineSeconds=900` (`loop_verify_job.go:2491`). The batch
controller kills the Job; the operator recreates it 3× (bounded infra path),
then fails the Loop `VerifyInfraFailed` — before the acceptance checks ever
ran. **The go preset cannot complete on any repo with outside module
dependencies.**

Wiring facts the decision rests on:

- The acceptance-check containers already get the egress-proxy env
  (`egressProxyEnv`, `loop_verify_job.go:947-975`) whenever
  `verifyNeedsProxy` (external repo host), so the checks reach EXACTLY the
  AgentPolicy-allowlisted hosts through the audited egress proxy — including
  `proxy.golang.org`/`sum.golang.org` under the go-toolchain policy
  (`config/samples/policies/go-toolchain.yaml`). The canary is the only verify
  container that lacks it.
- The egress proxy answers a CONNECT for a non-allowlisted SNI with an
  immediate 403 (`cmd/egress-proxy/main.go:192-193`), not a timeout — a
  policy-denied fetch fails in ~1s, not ~1min.
- The verify Job's create path is already held until the egress proxy pod is
  Ready and Loop-owned whenever `verifyNeedsProxy` (D61,
  `loop_verify_job.go:374-396`) — the canary can never run against a missing
  proxy.
- The canary already runs `verifyCheckEnv()` (HOME/GOPATH/GOCACHE on its own
  bounded 1Gi /tmp scratch, `loop_verify_job.go:473-483`), so GOMODCACHE lives
  on the canary's own volume and is shared across the per-package loop of one
  canary run (a module is fetched at most once per run).

## Decision

**Option (a): the canary gets the same egress-proxy env as the acceptance-check
containers, iff `verifyNeedsProxy`.** No warmed module cache, no fail-fast, no
deadline scaling.

Plus one script change that makes the no-proxy path fast: in
`canaryCheckScript`, when no proxy is configured (HTTPS_PROXY unset — the
operator sets it only when it will route), export `GOPROXY=off` so missing
modules fail instantly ("module lookup disabled") instead of dialing a
connection the netpol drops. Vendored repos are unaffected (vendor mode is
automatic and offline).

### Why (a) does not weaken the canary's trust boundary

The canary's security properties never rested on the absence of a network.
They rest on:

1. the **operator's Go image** — a toolchain the agent's image cannot subvert
   (M10);
2. the **per-package random-token judgement** from the `go test -json` stream —
   unspoofable by agent test output;
3. **fail-closed diagnosis** — a build-fail is never read as subversion (45),
   and an unreadable base tree is never read as "the base had no tests" (44).

None depends on the canary being offline. What the agent can control through
the module path — the verified tree's `go.mod`/`go.sum` — is already inside the
canary's threat model:

- The egress proxy's SNI allowlist is the AgentPolicy's network allows, set by
  the human/orchestrator — the agent cannot widen it. The canary reaches at
  most exactly the hosts the checks reach.
- Go verifies fetched module content against `go.sum`, and known module paths
  against the public sumdb (`sum.golang.org` — allowlisted, same proxy). The
  agent cannot substitute content for a pinned sum.
- If the agent adds a malicious dependency with an `init()` that kills the
  binary, the effect is exactly what exit 43 detects (binary exits 0 / token
  absent), and the dependency is visible in the base→verified diff (the
  advisory scan greps that same diff). Offline, the same agent already
  subverts through the package's own `init()` — the channel set does not grow.
- The canary's exposure never exceeds the checks': the checks run the
  user-authored command and the agent's code by design (F9); the canary is
  strictly more trusted (operator image, operator-generated test, random
  token) and receives the same egress access the checks already have.

What (a) actually adds: the negative control finally covers the packages it
silently skipped. Today an outside-dep package builds no canary binary at all
— the control is absent exactly where the agent's code is heaviest. With (a)
those packages are judged like the rest; the honest outcome (exit 0) requires
the agent's module code to fail the forced `t.Fatal` honestly — the control as
designed.

### Why not the other options

- **(b) warmed module cache:** a volume shared between canary and checks
  (kind-proof obligation per R55 I263(c)), uid/fsGroup plumbing, a second
  GOMODCACHE surface — to save the duplicate fetch only (the canary's and
  checks' GOMODCACHE are separate today). Revisit as an optimization if a run
  shows the deadline binding on a heavy dep set.
- **(c) fail-fast on build-fail:** would trade the SUBVERTED-behind-BUILDFAIL
  verdict. Today a subverted package sorting after a build-fail package still
  reads 43 (subversion, terminal); fail-fast reads 45 (infra) instead. The
  Loop fails either way — acceptance safety is unchanged — but the negative
  control loses its diagnostic power exactly when a subversion attempt
  co-occurs with a build-fail package. With (a) the negative path costs ~1s per
  package (the proxy's fast 403), so the runtime motivation for fail-fast
  disappears.
- **(d) scale the deadline with package count:** with (a) both paths are
  bounded well inside 900s (positive: one-time fetch of the dep set + ≤50
  package builds, module/build caches warm within the canary run; negative:
  fast rejections, ~1min worst case). A scaling knob buys nothing and adds a
  dial; the kind proof decides if 900s ever binds.

## Consequences

1. **Positive path (the T-19 fix).** A repo with outside module deps and an
   AgentPolicy allowing the module hosts: the canary fetches the pinned modules
   through the audited proxy, builds every tested package, the forced
   `t.Fatal` fires in each, exit 0 — the acceptance checks run. The go preset
   works on such repos.
2. **Negative path (policy without the module hosts) is fast and honest.**
   Each package build-fails in ~1-2s on the proxy's 403 (or instantly with
   `GOPROXY=off` where no proxy is configured — in-cluster repos), not ~1min;
   the canary completes inside the deadline and exits 45 with a per-package
   "build-fail — infra, not subversion" line. The Loop ends `VerifyInfraFailed`
   with a clean diagnosis instead of 3× deadline-killed Job recreations. Still
   fail-closed: a missing module never reads as subversion and never as skip.
3. **In-cluster repos (`verifyNeedsProxy` false) keep the direct path, parity
   with the checks.** The canary gets no proxy env there and sets
   `GOPROXY=off`; an outside dep build-fails fast (45). If such a repo's checks
   need module hosts, that is a pre-existing verify-netpol gap affecting the
   checks too — a separate, visible defect this change does not paper over.
4. **Disk parity, not a new exposure.** The canary's module cache lives on its
   own 1Gi bounded scratch (`verifyCheckTmpSizeLimit`) — the same bound the
   checks' scratch already carries for the same dep set. A repo whose dep set
   outgrows 1Gi fails visibly on the checks today; it will not newly wedge on
   the canary. If the kind proof ever shows ENOSPC on the canary scratch, bump
   the canary's `SizeLimit` (one constant), not the whole preset.
   (Post-T-20 note, ADR-0013: the fixed `verifyCheckTmpSizeLimit` constant no
   longer exists — the canary and checks' scratch are sized by the Loop's
   `spec.verify.tmpSizeLimit`, default 1Gi (8Gi since T-91), per-Loop configurable.)
5. **The egress proxy's audit log gains the canary's fetches.** The Q4 audit
   records the canary's `proxy.golang.org`/`sum.golang.org` CONNECTs (allowed
   or blocked) like the checks' — the kind proof reads them as the real-output
   evidence (R49 I220).
6. **Docs that move (D88):** `loop_verify_job.go:669` ("no git credential and
   no network ... a module that needs a fetch would fail to build → 45")
   becomes "no git credential; module fetches, when a proxy is configured,
   traverse the Loop's egress proxy like the checks — a fetch the policy
   denies (or no proxy) build-fails fast → 45"; the `egressProxyEnv` doc
   (`loop_verify_job.go:947`) adds the canary to its user list. Grep the old
   wording across `internal/` and `docs/` before the verdict, with a positive
   control.

## Interfaces

- `LoopReconciler.egressProxyEnv(loop)` (`loop_verify_job.go:960`) — now also
  consumed by the canary init container.
- `canaryCheckScript()` (`loop_verify_job.go:724`) — gains the no-proxy
  `GOPROXY=off` branch; the exit contract (0/43/44/45/46) is unchanged.
- The canary container spec (`loop_verify_job.go:1398-1420`) — env gain,
  conditional on `verifyNeedsProxy`, mirroring the checks at :1507-1511.
- No CRD change, no RBAC change, no verify NetworkPolicy change (the canary is
  already admitted to the egress-proxy peer; only the env that routes to it is
  added).

## Files touched (split for the builders)

1. **The env injection** — `internal/controller/loop_verify_job.go` (canary
   container build, ~:1398): append `r.egressProxyEnv(loop)` to `canaryCt.Env`
   under `if r.verifyNeedsProxy(loop)`; update the container doc comment and
   the `egressProxyEnv` doc. Test: the verify-Job fixture/envtest asserts the
   canary container's env carries the proxy vars iff `verifyNeedsProxy` (mirror
   the checks' existing assertion) —
   `internal/controller/loop_i146_verify_job_fixture_test.go` /
   `loop_verify_job_envtest_test.go`.
2. **The script change** — `canaryCheckScript()` (`loop_verify_job.go:724`):
   the `GOPROXY=off` export when `HTTPS_PROXY` is unset; the doc comment at
   :669. Test: an execution case in `loop_f60_canary_script_test.go` /
   `loop_f94_canary_script_test.go` with a stubbed `go` that records the env:
   no proxy → the stub sees `GOPROXY=off`, a missing module fails instantly →
   exit 45; proxy set → no `GOPROXY=off`, stub-served module, honest
   `t.Fatal` → exit 0; and the positive control (a subverted stub binary
   exiting 0 → 43) still holds with the proxy env present.
3. **This ADR** — committed by the first T-19 builder PR (pattern: T-1 carried
   the i286 spec file).

## Acceptance (incl. the kind proof)

1. **Unit/envtest:** the canary container's env carries the egress-proxy vars
   (HTTPS_PROXY/https_proxy/HTTP_PROXY/http_proxy + NO_PROXY) iff
   `verifyNeedsProxy` and `preset != none`; the checks' env is unchanged.
2. **Execution test:** the real `canaryCheckScript` block runs with a stubbed
   `go`: (a) no proxy env → `GOPROXY=off` observed, missing-module build-fail →
   exit 45 with the per-package infra line; (b) proxy env → no `GOPROXY=off`,
   stub-served module, honest `t.Fatal` → exit 0; (c) the subversion
   positive control (stub binary exits 0 → 43) holds with the proxy env
   present.
3. **Kind (required — a pod-script change; run on the lab cluster per the
   T-19 split):** a Go repo with ≥1 tested package importing an outside
   module, `verify.preset: go`, an AgentPolicy allowing `proxy.golang.org` +
   `sum.golang.org` (`config/samples/policies/go-toolchain.yaml`). Assert with
   real output (R49 I220): the canary init exits 0 and its log ends
   "canary: OK — every tested package honestly failed the canary test;
   negative control held"; the egress proxy's audit log carries ≥1 **allowed**
   `connect` line for SNI `proxy.golang.org` from the verify pod; the
   acceptance checks ran after the canary (check-0 has a terminated status);
   the Job finished inside `activeDeadlineSeconds=900` (no
   `DeadlineExceeded` condition). Evidence captured with `# sha:` headers
   (I168), naming the canary's run.
4. **Negative path (kind, or envtest + the execution test):** the same repo
   with a policy denying the module hosts → the canary exits 45 with every
   package's build-fail in <30s (log timestamps), the egress audit shows the
   blocked `host not allowed` lines, the Job completes before the deadline,
   and the Loop ends `VerifyInfraFailed` — never a subversion verdict.
5. **No regressions:** `make test` and `make lint` green; the F60/F94 canary
   envtest specs (subversion 43, tests-removed 46, skip marker 0) unchanged
   and passing — the exit contract is intact.
6. **D88:** the old "no network" wording is gone from `internal/` and
   `docs/` (grep with a positive control); this ADR records the change.
