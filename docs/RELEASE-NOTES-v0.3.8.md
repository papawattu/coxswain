# Release notes: v0.3.8

A patch release on v0.3.7. When a verify pod cannot mount its volumes and the verify Job hits its deadline, the `VerifyInfraRetry` Event and the `VerifyInfraFailed` condition now name the mount failure instead of saying "the check hung" (#542).

Entries are added per merged PR, each citing the PR and the squash commit it landed as in the heading, like `RELEASE-NOTES-v0.3.0.md`.

## Summary

- **A verify deadline caused by a mount failure is reported as one** (#542, 8de603a).

## Upgrade

There is no CRD schema, RBAC or flag change since v0.3.7, so replacing the operator image is enough. Only a message changes: the retry count and the `Failed` outcome are as before.

## Changes

### A verify deadline caused by a mount failure is reported as one — #542 (8de603a)

**What was wrong:** when the verify pod could not mount its volumes (for example a `Multi-Attach error` on a ReadWriteOnce volume), it sat in Init until the Job's `activeDeadlineSeconds`. The message then said the check hung, which pointed at the agent's acceptance check, although no check ever ran.

**What changed:**
- On a deadline kill, the operator reads the kubelet's Events for this Job's pods. The Job controller has deleted the pod by then, but its Events remain.
- A `FailedMount`, `FailedAttachVolume` or `FailedMapVolume` Event counts only if it is on one of this Job's pods, is newer than the Job (a retry reuses the Job name), and no later Event shows the mount succeeded.
- When one is found, the message reads: "the verify pod never started: the kubelet could not mount its volumes (`<Reason>`: `<message>`) until the Job's activeDeadlineSeconds deadline (`N`s) stopped it, so no acceptance check ran — the verify infrastructure failed, not the agent's work".
- If the Events cannot be read, the old message is kept.

## Known issues

- The `PolicyBlocked` condition can read `True/BlocksObserved` with the message "0 action(s) blocked".
- The memory-writer Job's deadline message does not yet name a mount failure the same way.
- The v0.3.6 known issues still apply.
