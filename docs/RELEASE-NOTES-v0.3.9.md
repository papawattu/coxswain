# Release notes: v0.3.9

A patch release on v0.3.8. When the engine's audit stream is healthy and nothing has been blocked for a Loop, the `PolicyBlocked` condition is now `False`, reason `NoBlocksObserved`, instead of `True/BlocksObserved` with the message "0 action(s) blocked" (#544). The verify canary now runs the operator's digest-pinned control image and classifies a Go **toolchain mismatch** (the runner wrote a newer `go` directive than the pinned verify toolchain) as a distinct, terminal `Failed` reason `VerifyToolchainMismatch` instead of a false `SubvertedVerify` (#607).

Entries are added per merged PR, each citing the PR and the squash commit it landed as in the heading, like `RELEASE-NOTES-v0.3.0.md`.

## Summary

- **PolicyBlocked is False, not True, when nothing was blocked** (#544, 9f0014f).
- **A verify toolchain mismatch is `VerifyToolchainMismatch`, not `SubvertedVerify`** (#607, 3af94be pre-merge head).

## Upgrade

There is no CRD schema, RBAC or flag change since v0.3.8, so replacing the operator image is enough.

**Behaviour change:** on a healthy stream with no block, `PolicyBlocked` reads `False/NoBlocksObserved`. Anything that took `PolicyBlocked=True` to mean "the audit stream is healthy" now sees `False` until the first block. `status.policy.blockedCount` is still `0` in that state.

**Behaviour change (#607):** a Loop whose module `go.mod` requires a newer Go than the digest-pinned verify toolchain now fails verify with reason `VerifyToolchainMismatch` (terminal, naming both versions and the fix) instead of the false `SubvertedVerify` that a toolchain drift produced before. The verify canary init container now runs the operator's `--verify-image` (the F65 digest pin) rather than the floating `golang:1.26` tag, so the control and the checks use the same toolchain the runner used. The default `--verify-image` is re-pinned to the lockstep `go1.26.11` digest. There is no CRD schema, RBAC or flag-name change.

## Changes

### A verify toolchain mismatch is `VerifyToolchainMismatch`, not `SubvertedVerify` — #607 (3af94be pre-merge head)

**What was wrong:** when a runner's Go toolchain was newer than the digest-pinned verify image (e.g. a `go1.26.11` runner writing `go 1.26.11` into `go.mod` while the verify image was pinned to `go1.26.10`), the verify canary surfaced the mismatch as a generic test failure, which the outcome gate classified as `SubvertedVerify` — a false positive. A *toolchain* drift was indistinguishable from a *subversion* attempt, and the canary's negative control (which exists to catch real test-hiding) fired on an innocent toolchain difference. Worse, the canary init container itself ran the floating `golang:1.26` tag, so the control's toolchain drifted from the pinned checks.

**What changed (ADR-0015):**
- The verify canary init container runs the operator's `--verify-image` (the F65 digest pin) when set, else the default — **never** the floating tag, and **never** `spec.verify.image` (a control must not run in a user-supplied image, M10).
- The default `--verify-image` is re-pinned to the lockstep `golang:1.26` digest for `go1.26.11`, so the canary and the checks use the toolchain the reference runner uses.
- The canary script detects a `go.mod` requiring a newer Go than the verify toolchain, prints a diagnostic naming **both** versions, and exits `47` (distinct from the subversion token and from infra/other exits).
- The outcome gate maps `47` → a new reason `VerifyToolchainMismatch`: a **terminal** `Failed` naming both versions and the fix ("raise the pinned verify image, align the runner's toolchain, or lower the module's go directive") — **not** `SubvertedVerify`, and **not** an infra retry (`status.verify.infraAttempts` unchanged, exactly one verify Job).
- The canary's negative control is preserved for the real test-hiding case.
- `docs/adr/0015-verify-canary-toolchain-mismatch.md`: the decision record.
- Proven on kind: a lockstep run (pinned verify = `go1.26.11`, matching the runner) Succeeds with a healthy canary (exit 0); a drift run (pinned verify = `go1.26.10`, runner `go1.26.11`) fails with `VerifyToolchainMismatch`, exit 47, no `SubvertedVerify`, no infra retry.

### PolicyBlocked is False, not True, when nothing was blocked — #544 (9f0014f)

**What was wrong:** a healthy audit stream with a count of 0 wrote `PolicyBlocked=True`, reason `BlocksObserved`, message "0 action(s) blocked". A True condition named PolicyBlocked reads as a block that did not happen.

**What changed:**
- Healthy stream, count 0: `PolicyBlocked=False`, reason `NoBlocksObserved`, message "no action has been blocked for this Loop; the engine's audit stream is healthy", plus the unattributed-alerts note when there are any.
- `status.policy.blockedCount` is still published as `0`, because on a healthy stream it can be trusted.
- The first block flips the condition to `True/BlocksObserved`, with the count and the latest target, as before.
- The `Unknown` states, the absent state, and the rule that a block never fails or pauses the Loop are unchanged.
- `docs/TROUBLESHOOTING.md`: the F62 state table has a row for the 0 state.

## Known issues

- The memory-writer Job's deadline message does not yet name a mount failure the way the verify Job's does (v0.3.8).
- The v0.3.6 known issues still apply.
