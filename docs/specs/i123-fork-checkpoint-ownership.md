# A fork uses only a checkpoint that Coxswain took (I123)

**Status:** accepted: T-143, #734, `f04c52d`. Not in a release yet. P3.
Follow-ups: T-148 and T-155.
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
   at the same time still overwrite each other's label. The window is usually
   short, but it lasts as long as a fork's volume create keeps failing. The limit
   is accepted, because each retry sets the label again. Give that reason in the
   code comment.

## Acceptance criteria

1. **A fork is refused** when the snapshot with the right name has no Loop label,
   or the label of another Loop. The `Restore` condition is `False`, reason
   `RestoreSourceUntrusted`, and its message names the snapshot and the source
   Loop. One Warning Event is emitted, and a second reconcile emits no other.
   No workspace volume is created. The label is checked before readiness: a
   snapshot without the right label that is also not ready gives
   `RestoreSourceUntrusted`, not `RestoreSourceNotReady`.
2. **The refused snapshot is unchanged.** Its labels and `resourceVersion` are
   the same before and after, also after the fork is deleted.
3. **A normal fork still works**, including when the source Loop is deleted and
   its snapshot is still there. The existing fork specs pass unchanged, except
   for fixtures that lack the label the operator always writes. The PR lists
   each fixture it changes.
4. **A fork removes only its own label.** With the label set to another fork's
   name, completing or deleting this fork leaves the label in place.
5. **Cleanup deletes only the snapshot it checked.** Both deletes (the retention
   cleanup and the finalizer) send the UID that was read as a precondition. For
   each delete, a spec replaces the snapshot between the check and the delete.
   The new snapshot has no Loop label.
   - Retention cleanup: the new snapshot survives this pass and the next one. The
     pass with the UID conflict keeps the status entry. The next pass drops the
     entry with `CheckpointEntryUntrusted`.
   - Finalizer: the conflict keeps the finalizer, and the next pass lists the
     snapshots again. The new snapshot is not in that list, so it survives and
     the finalizer can finish.

   A new snapshot that does carry this Loop's label is this Loop's checkpoint.
   The next pass may delete it.
6. **A failed ownership read is logged** with the snapshot, the Loop and the
   error, at each place that decides on it. It still leads to no decision (I49).
7. **Without the VolumeSnapshot CRD, a reconcile drops no status entry.** `main`
   already behaves this way, because `ensureCheckpoint` returns before the
   cleanup. Add only a spec that goes through the reconcile. A direct call of
   `applyCheckpointRetention` without the CRD is not covered.
8. **Mutations**, each with the exact diff, the focus command and its output:
   (a) remove the label check: criterion 1 fails; (b) remove the value
   comparison: criterion 4 fails; (c) remove the UID precondition: criterion 5
   fails.
9. **Docs:** `docs/TROUBLESHOOTING.md` has an entry for
   `RestoreSourceUntrusted`: what you see, why, and what to do. The fork section
   of `docs/QUICKSTART.md` gets one sentence on the rule. `docs/UPGRADE.md` says
   that a fork from a snapshot without the source Loop's label worked before and
   is now refused.
10. `make test` and `make lint` pass.

No kind run is needed if the change adds no RBAC rule and touches no pod script.
The PR says which of the two it checked, and how.

## Out of scope

- Forks from another namespace.
- Several retention labels on one snapshot (decision 4).
- Protection against a person who may edit snapshot labels. That person can
  already replace the snapshot.
