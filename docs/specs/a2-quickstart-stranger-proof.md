# Spec: A2 — stranger-proof QUICKSTART (fresh cluster, every command pasted)

**Status:** accepted: T-106, #725, `2931c4a`. The proof is `docs/QUICKSTART-PROOF.md`.
(PO, 2026-12-17; amended 2026-12-27)
**Amendment (2026-12-27):** v0.3.10 is released, so the proof uses **v0.3.10**,
not a canary image. This replaces Scope 2, criterion 6's canary wording and the
image prerequisite below. The pushed-image prerequisite is met. QUICKSTART
still names `v0.3.0` in three commands or notes (lines 36, 41 and 496 at
`406515d`); they must name the tag the proof covers. A defect in the release
itself is reported and fixed in a release, never worked around in the proof.
**Amendment (2026-12-27, host):** the proof runs on the `coxswain-lab` VM, not
on the devbox. The guide installs KubeArmor, and the devbox runs kernel 6.1,
where stopping a KubeArmor agent has hung the host (ADR-0007, finding F2). The
VM runs kernel 7.0 and has more free memory.
- The transcript names the host, its kernel and the tools it already had. A tool
  that the guide needs but does not list is a finding: add it to the guide's
  prerequisites.
- Two settings are made before the first command, and the transcript shows them:
  an own `KUBECONFIG` file, because kind-ref runs on the same VM, and
  `KIND_CLUSTER`, because the Makefile's default cluster name is different. They
  do not count as changed commands. Every command still appears as in the guide.
- "Re-run from the top" means a new, empty cluster. No cluster is deleted without
  the human's word. A re-run can use a new name (`kind-proof-2`, and so on) if
  devops confirms that the VM has room.
**Amendment (2026-12-27, one PR):** all the guide fixes and the proof can go in
one PR, with one commit per fix class. The clean run uses the guide on that
branch, before the merge. This replaces "one PR per fix class" and "has the doc
fix merged" in Scope 1 and criterion 1. If a command block of the kind path changes after the clean
run, that block and the ones that depend on it run again before the merge. The
proof covers sections 1 to 5 on the kind path. It lists every block and section
that did not run, with the reason.
**Origin:** `docs/PLAN-PHASE9-ADOPTION.md`, slice A2 and its "Done when"
A2 item (unchecked): "a fresh cluster built solely from
`docs/QUICKSTART.md` reaches a completed Loop; transcript in
`docs/QUICKSTART-PROOF.md` matches the doc; result added to the canary
note". `docs/QUICKSTART-PROOF.md` does not exist. QUICKSTART has 9
sections; the plan notes the *stranger* claim (a fresh cluster from the
document alone, every command pasted, recorded transcript) is the part
not yet proven.

## Problem

QUICKSTART is the install path a stranger follows, and it is currently
trust-on-authority: its commands were written from inside the project and
have never been executed top-to-bottom on a fresh cluster by someone who
only has the document. The plan's Phase-9 outcome 2 is "a QUICKSTART a
stranger can follow — proven by a fresh cluster set up from the document
alone, every command pasted". Until that proof exists, the landscape
entry (A3, D159) and the adoption case rest on an unproven install path.

## Users

- The stranger (the install-path consumer): every command pastes and runs.
- The owner: the landscape entry and the canary note can cite a measured
  proof.
- The team: every paste-failure becomes a doc fix with a regression
  (the next proof run re-executes the fixed line).

## Scope

1. **The proof run.** A FRESH kind cluster (a new cluster named
   `kind-proof`, not kind-ref and not `kind-coxswain`; the choice is
   recorded so the proof is repeatable), built solely from
   `docs/QUICKSTART.md` top to bottom, each command pasted verbatim.
   Zero improvisation: every failure, ambiguity, or needed deviation is
   stopped and recorded in the transcript with the exact doc section and
   line, then fixed in the doc (one PR per fix class), and the document
   re-run from the top until it runs clean end to end.
2. **The tag.** The proof uses a published `main`-build image (a canary
   tag of a recorded `main` SHA — devops pushes it as a prerequisite),
   because the post-v0.3.9 work (T-78 verify-go, T-95–T-103) is not in a
   release yet. QUICKSTART's tag line is updated to the tag the proof
   actually covers (the canary channel is the standing mechanism,
   `docs/CANARY-CHANNEL.md`); the proof records SHA + tag + digest. The
   stale "v0.3.0 is the latest release" pin (QUICKSTART §2, line ~142 —
   v0.3.9 is out; v0.3.10/T-86 pending) is fixed in that same tag-line PR
   (reviewer note on the batch-2 spec, 2026-12-17): the pin becomes the
   tag the proof covers, not a second stale version.
3. **The transcript.** `docs/QUICKSTART-PROOF.md`: every command pasted,
   its output truncated to the decision-relevant lines, the cluster
   config, the date, the tag/digest, and the final `kubectl get loop`
   showing the completed Loop with the Judge column.
4. **The canary note.** The proof's result is added to
   `docs/CANARY-CHANNEL.md`'s "Measured" heading beside the E1 probe
   (plan step 5).
5. **The completed Loop.** The document's First Loop (QUICKSTART §4)
   reaches a completed (`Succeeded`) Loop on the fresh cluster with the
   lab model endpoint (`192.168.1.20:8000`, `qwen3.8-27b`).

## Out of scope

- The CNCF landscape entry (A3; owner-gated, cites this proof).
- Live-homelab-cluster procedure (A0.1).
- New QUICKSTART features (model tuning depth, extra samples) — the doc
  is proven as-is; gaps found are fixed minimally.
- arm64 (D137: "built, not run" carries; the proof is amd64 only).

## Acceptance criteria

1. **Fresh cluster, verbatim paste.** The transcript shows the fresh
   `kind-proof` cluster built and the operator installed from
   `docs/QUICKSTART.md` alone: every command appears verbatim (a diff
   between the doc's command blocks and the transcript is part of the
   evidence), with truncated output. Any command that needed a change has
   the doc fix merged (PR(s) listed in the transcript) and the re-run
   from the top is clean.
2. **Completed Loop.** The final `kubectl get loop` (paste, with the
   Judge column) shows the §4 First Loop `Succeeded` on the fresh
   cluster; the Loop's evidence (plan, verify, deliver) is captured
   alongside the transcript.
3. **No PASS for skipped steps (I84).** Every transcript step is actually
   executed; a step that cannot run is explicitly recorded as skipped
   with the reason and never carries a PASS line.
4. **Transcript in-tree.** `docs/QUICKSTART-PROOF.md` exists with: date,
   cluster config, model + endpoint, image tag/digest + `main` SHA, every
   command + truncated output, the doc fixes it triggered (PRs), and the
   final Loop state. Captures carry the `# sha:` header (I168).
5. **Canary note.** `docs/CANARY-CHANNEL.md`'s "Measured" heading carries
   the proof result beside the E1 probe (date + outcome + link to the
   transcript).
6. **QUICKSTART tag honesty.** QUICKSTART names the tag the proof covers
   (the canary tag) and how to find the current one; a reader who cannot
   reach the canary falls back to the latest release tag with the
   documented caveat (which post-release work the release lacks, if any).

## Notes for the builder

- **Prerequisites (devops, before the run):** the canary image of the
  recorded `main` SHA pushed to ghcr (tag recorded); the model endpoint
  answering. The proof's SHA is chosen after the prerequisites land.
- Work in the doc, not around it: if a command fails, the fix is in
  `docs/QUICKSTART.md` (the R26 I90 release-defect rule: a defect found
  after the fact is fixed at the source, never worked around in the
  transcript).
- The proof is a snapshot (plan risk note): the canary note is the
  standing check — a later run that diverges from the transcript is
  flagged, not silently re-blessed.
- Keep the transcript honest about truncation: "output truncated" is
  fine; omitted failures are not.
