# Release notes: v0.3.9

A patch release on v0.3.8. When the engine's audit stream is healthy and nothing has been blocked for a Loop, the `PolicyBlocked` condition is now `False`, reason `NoBlocksObserved`, instead of `True/BlocksObserved` with the message "0 action(s) blocked" (#544).

Entries are added per merged PR, each citing the PR and the squash commit it landed as in the heading, like `RELEASE-NOTES-v0.3.0.md`.

## Summary

- **PolicyBlocked is False, not True, when nothing was blocked** (#544, 9f0014f).

## Upgrade

There is no CRD schema, RBAC or flag change since v0.3.8, so replacing the operator image is enough.

**Behaviour change:** on a healthy stream with no block, `PolicyBlocked` reads `False/NoBlocksObserved`. Anything that took `PolicyBlocked=True` to mean "the audit stream is healthy" now sees `False` until the first block. `status.policy.blockedCount` is still `0` in that state.

## Changes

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
