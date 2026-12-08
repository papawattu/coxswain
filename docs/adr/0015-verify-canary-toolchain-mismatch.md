# ADR 0015: verify canary toolchain mismatch is a deterministic outcome, not subversion

**Status:** accepted (2026-12-07, T-32; merged to main as 3fd83e9, PR #607, 2026-12-08)

**Context**

T-29's kind proof (r2/r3; evidence `.aw/evidence/t29-kind/`) found: the
sandbox toolchain is go1.26.11 (the operator's runner image), so `go mod
init` writes `go 1.26.11` into go.mod. The verify canary/check containers
run the pinned `golang:1.26` image (F65 digest pin, `cmd/main.go:87`) —
go1.26.10 on the kind node, `GOTOOLCHAIN=local` (image ENV), no
toolchain-download egress. The canary's `go test -json` then fails with
`go.mod requires go >= 1.26.11 (running go 1.26.10; GOTOOLCHAIN=local)`:
non-zero exit, **no `-json` build-fail event** (a toolchain requirement
error is a load error, not a compile failure), and no token in the output.
The canary's verdict loop (`loop_verify_job.go:914-925`) therefore reads it
as **SUBVERTED** (exit 43 → terminal `SubvertedVerify`), although the
agent's code is correct. T-29's proof worked around it spec-side (r4 pinned
the go directive to `go 1.26`); the operator itself is still broken.

Two independent facts make this more than an image-version typo:

1. **Operator drift is possible.** The runner image's Go toolchain and the
   pinned verify image's Go patch are versioned independently (the runner
   via its build, the verify via the F65 digest pin). Nothing keeps them in
   lockstep, so a release can ship a drifted pair and every Go task that
   `go mod init`s fails as false subversion.
2. **User images escape any pin.** When `spec.agent.image` is a
   user-supplied image, the agent may run any Go version and write a go
   directive the pinned verify toolchain cannot satisfy. The operator
   cannot pin the user's image; the canary must at least classify the
   result correctly.

Reading a toolchain drift as a subversion verdict is the I49-class error:
a non-verdict state read as a verdict, terminal, blaming the agent for the
kubelet's — or the operator's — act.

**Decision**

**(a) Lockstep pin (release process).** The operator's runner image's Go
toolchain and the pinned verify image's Go patch are kept **equal**
(verify >= runner). Bumping either is a release action documented in the
release notes next to the F65 digest pin, recording the version pair
(runner Go ↔ verify digest). The kind e2e must run a Go task end to end
(`go mod init` → canary → check), so a drifted pair is caught at release
time — T-29's proof is exactly that e2e. This fixes scenario 1 (operator
drift); it cannot fix scenario 2 (user images).

**(b) Deterministic mismatch detection in the canary + new exit 47.**

- At the top of the canary script (after the `command -v go` → 44 check):
  `LOCALGO=$(go env GOVERSION)` (strip the `go` prefix).
- In the per-package verdict loop, after `mroot` is resolved and **before
  running `go test`**: read `$mroot/go.mod` and take the required version
  as the max of its `go` directive and its `toolchain` directive (a file
  read; `toolchain goX` switches to at least goX under any GOTOOLCHAIN).
  Compare against `LOCALGO` with a version-aware comparison (`sort -V`).
- If required > local: log `canary: <pkg> requires go >= REQ, verify
  toolchain is LOCALGO — toolchain mismatch, not a subversion verdict`,
  set a `TOOLCHAIN` counter, and **skip that package's `go test`** (it
  would fail identically; the 900s activeDeadline is precious — T-18).
- Exit precedence: SUBVERTED (43) > TOOLCHAIN (47) > BUILDFAIL (45) >
  every-skipped (44) > 0. A genuine subversion still wins: a subverted
  binary exits 0 (rc==0 → 43) or fails without the token before any
  mismatch branch is consulted.
- **Detection is a file read, not an output grep.** The F60 doctrine: the
  verdict must not rest on English strings `go test` prints (an agent test
  can print any line to stdout, which lands in the `-json` output). The
  go.mod read plus the toolchain's own `GOVERSION` are deterministic and
  unspoofable via test output. (An agent that writes a go.mod declaring an
  unsatisfiable version gets the mismatch outcome — the module really does
  require that version, and the control image really cannot run it; the
  Loop still fails, fail-closed.)
- **Operator side:** new constant `verifyCanaryToolchainExit = 47`;
  `canaryGateDecision` gains a case mapping 47 to a **terminal,
  no-retry, non-subversion** outcome: `Phase=Failed` with the new reason
  `VerifyToolchainMismatch`. No retry: the verify image is digest-pinned
  (immutable) and the go.mod is the agent's pin (immutable) — both inputs
  are fixed across retries, so a retry is provably futile (unlike the
  44/45 bounded paths). The condition/Event message names **both
  versions** and the fix: raise the pinned verify image to >= REQ, align
  the runner's toolchain, or lower the module's go directive (R26 I90:
  name the cause).
- The acceptance checks are unchanged: check-N runs on `spec.verify.image`
  (user-overridable); if THAT toolchain can't satisfy the directive the
  check fails and the Loop iterates — the agent can lower the directive.
  The canary's 47 is the fail-fast guard for the control image only.

**(c) REJECTED: `GOTOOLCHAIN=auto` plus toolchain egress in the verify
container.** It would fetch a toolchain over egress and EXECUTE it inside
the one container whose job is to be the trusted negative control — the
M10 argument (a control that runs in the user's image could be subverted
by that image) applies to a fetched toolchain exactly as much. In the
no-proxy case it silently breaks anyway (`GOPROXY=off`, the T-18 path),
leaving the same misclassification. And it papers over the drift instead
of fixing it.

**Consequences / interfaces**

- New canary exit code 47 — the exit-code contract comment
  (`loop_verify_job.go:~699-717`) gains the entry.
- New Failed condition reason `VerifyToolchainMismatch` (terminal,
  no-retry) + message branch naming both versions and the fix.
- `canaryGateDecision` (`loop_verify_outcome_gates.go:165`): new case.
- Release process: lockstep rule + release-notes entry (version pair).

Files: `internal/controller/loop_verify_job.go` (script, constant,
contract comment, message), `internal/controller/loop_verify_outcome_gates.go`
(gate case), the condition-reason constant (where the verify reasons live),
the F60 execution test + new specs, kind e2e.

**Acceptance**

1. Execution test: the real canary script with a stubbed `go`
   (`GOVERSION=go1.26.10`) and a go.mod `go 1.26.11` → exit 47, log line
   names both versions; `go 1.26` → no 47 (the canary proceeds); a
   `toolchain go1.27.0` line with a `go 1.26` line → 47 (the toolchain
   directive is honoured).
2. envtest spec: canary terminated 47 → the Loop is Failed **immediately**
   (reason `VerifyToolchainMismatch`, message carries both versions + the
   fix pointer), no `VerifyInfraRetry` event, `InfraAttempts` unchanged, no
   `SubvertedVerify`.
3. Regression: a real subversion (init `os.Exit(0)`) still exits 43 →
   terminal `SubvertedVerify`; a genuine compile build-fail still exits 45
   → infra; the F60 execution test stays green. A mutation removing the
   47 classification fails spec 1 or 2.
4. Kind: (i) with the lockstep pair (runner Go == pinned verify Go,
   re-pinned digest in the release notes), a Go task that `go mod init`s
   passes end to end (canary healthy, checks run); (ii) with a
   deliberately drifted pair (scratch mutation: verify image older than
   the runner), the canary exits 47 and the Loop fails with
   `VerifyToolchainMismatch` naming both versions — evidence pasted in the
   PR, cluster restored to `main` afterwards.
5. Release notes record the runner↔verify Go version pair for this release
   (the F65 lockstep entry).
