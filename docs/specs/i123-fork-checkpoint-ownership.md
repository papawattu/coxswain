# A fork uses only a checkpoint that Coxswain took (I123)

**Status:** ready to build. One slice, P3.
**Origin:** I123 (F86) in `docs/REVIEW-PHASE1-R34.md:223`, open since October.
Checked again on `main` at `afd03be` (2026-12-27).

## Problem

`spec.forkOf` names a source Loop and an iteration. The operator turns the two
into a snapshot name, `checkpoint-<loop>-iter-<n>`, and uses the snapshot with
that name.

It does not check who made the snapshot. `resolveCheckpointSource`
(`internal/controller/loop_restore.go`) checks only that the snapshot exists and
is ready. The lost-volume restore does check: `checkpointEntryTrusted` (F47)
wants the source Loop's label on the snapshot. So the two paths differ:

- **The fork starts from content that Coxswain did not record.** A snapshot that
  a person or a backup tool made under that name becomes the workspace.
- **The operator writes to an object it does not own.** It puts the
  `coxswain.wattu.com/fork-of` label on that snapshot.

Reading the code showed three more gaps in the same functions:

- **A fork can remove another fork's label.** `removeForkRetentionLabel` checks
  that the label exists, not that its value is this fork's name.
- **The cleanup of old checkpoints deletes by name.** It checks the snapshot,
  then deletes whatever has that name at that moment. A snapshot that was
  replaced in between is deleted unchecked.
- **A failed read leaves no trace.** When the ownership check cannot read the
  snapshot, the operator tries again and logs nothing.

None of this was seen in a run. It comes from reading the code.

## Users

- **The Loop author** who forks a Loop and expects the recorded work.
- **The cluster operator** who keeps other snapshots in the same namespace.

## Decisions

1. **A fork may use a checkpoint of any Loop in its own namespace.** This is what
   a fork is for (ADR-0003), and the namespace is the trust boundary. The source
   Loop does not have to exist any more.
2. **The snapshot must carry the source Loop's label** (`loopLabelKey` equal to
   `spec.forkOf.loop`), the same rule as F47. Without it the fork is refused.
3. **The refusal behaves like a missing source** (`RestoreSourceMissing`), but
   with its own reason, `RestoreSourceUntrusted`. The snapshot exists, so
   "does not exist" would be untrue.
4. **One label key per snapshot stays.** Two forks that start from one snapshot
   at the same time still overwrite each other's label. That window is short and
   the label is a safety net, so it is an accepted limit. Say so in the code
   comment.

## Acceptance criteria

1. **A fork is refused** when the snapshot with the right name has no Loop label,
   or the label of another Loop. The `Restore` condition is `False`, reason
   `RestoreSourceUntrusted`, and its message names the snapshot and the source
   Loop. One Warning Event is emitted, and a second reconcile emits no other.
   No workspace volume is created.
2. **The refused snapshot is unchanged.** Its labels and `resourceVersion` are
   the same before and after, also after the fork is deleted.
3. **A normal fork still works**, including when the source Loop is deleted and
   its snapshot is still there. The existing fork specs pass unchanged, except
   for fixtures that lack the label the operator always writes. The PR lists
   each fixture it changes.
4. **A fork removes only its own label.** With the label set to another fork's
   name, completing or deleting this fork leaves the label in place.
5. **Cleanup deletes only the snapshot it checked.** Both deletes (the retention
   cleanup and the finalizer) send the UID that was read as a precondition. A
   spec replaces the snapshot between the check and the delete: the new
   snapshot survives. The retention cleanup keeps the status entry and tries
   again.
6. **A failed ownership read is logged** with the snapshot, the Loop and the
   error, at each place that decides on it. It still leads to no decision (I49).
7. **Without the VolumeSnapshot CRD, no status entry is dropped** by the
   retention cleanup. If `main` already behaves this way, add only the spec and
   say so in the PR.
8. **Mutations**, each with the exact diff, the focus command and its output:
   (a) remove the label check: criterion 1 fails; (b) remove the value
   comparison: criterion 4 fails; (c) remove the UID precondition: criterion 5
   fails.
9. **Docs:** `docs/TROUBLESHOOTING.md` has an entry for
   `RestoreSourceUntrusted`: what you see, why, and what to do. The fork section
   of `docs/QUICKSTART.md` gets one sentence on the rule.
10. `make test` and `make lint` pass.

No kind run is needed if the change adds no RBAC rule and touches no pod script.
The PR says which of the two it checked, and how.

## Out of scope

- Forks from another namespace.
- Several retention labels on one snapshot (decision 4).
- Protection against a person who may edit snapshot labels. That person can
  already replace the snapshot.
