# Spec: Delivery — carry the declared checks' output into the PR (the T-64 evidence gap)

**Status:** implemented (T-73, #645, `4c53409`, 2026-12-13; spec drafted PO, 2026-12-12)
**Origin:** T-64 dogfood incident — across 3 Loop deliveries (#630/#633/#640) the
content was right but the AC2 grep paste never reached the PR: the deliver body is
a pure function of the Loop's spec+status, and the acceptance checks' output is
never persisted on a passing verify (only the failure tail is read, for the stall
normaliser). The orchestrator closed T-64 with a manual one-comment paste.
**Companion:** T-69 (#637, `0a57a22`, merged 2026-12-12) made the AUTHORING side
honest (declared checks, out-of-verify declarations, body states the fact). This
spec made the DELIVERY side honest: the checks' own output actually reaches the
PR, recorded operator-side. Together they closed the T-64 gap (both merged).

## Problem

The project's evidence norm (I76 / R25 I84: a "shown working" claim carries the
actual command + output in the PR) is not satisfiable by the delivery mechanism
itself. Acceptance checks run in the verify Job and their stdout is teed to the
termination log (`checkTeed`), but the operator reads that log **only on failure**.
On a passing verify the checks' output is discarded, so:

- the deliver body (rendered into the ConfigMap the deliver Job posts as the PR
  body) can only state "the N declared checks passed" — it cannot show *what the
  checks saw* (a grep with its positive control, a before/after count, …);
- nothing asserts that a required evidence artifact landed anywhere;
- the only way to satisfy an evidence-in-PR AC is a manual paste by the
  orchestrator/reviewer — which is exactly what happened three times on T-64
  before max_rounds.

## Users

- The dogfood builders (coxswain building coxswain on hermes): their Loops can
  carry their own evidence without manual intervention.
- The reviewer and the human: the PR shows the check output, not just a pass claim.

## Scope

1. **Record on pass (operator-side, same trust path as today's failure read).**
   When a verify run PASSES, the operator records a bounded tail of each declared
   check's output in the Loop's status, attributed to the passing iteration, read
   from the operator's own terminationMessage path — **no new pod-log read** (the
   F83 trust design is unchanged: the operator reads verify output only from the
   operator's own record). A check that produced no output is recorded as empty —
   never fabricated.
2. **Carry in the body.** The deliver description renders a labeled "Verify
   output" section (per-check, attributed to the verified commit/iteration) when
   and only when the F69 match holds (pin exists and the record belongs to this
   pin). The body stays a pure function of spec+status (the A4 spec is
   unchanged). No record (legacy Loop, no pin, mismatched record) → the section
   is absent or explicitly "(none recorded)" — never evidence that was not
   actually recorded (fail-closed, F83e semantics).
3. **Bounded and marked.** Per-check tail bounded at the operator's
   terminationMessage read cap; the total section bounded with a documented
   overall cap; truncation carries a visible marker (T-29 pattern) — never a
   silent cut.
4. **The ADOPTION-DEFECTS entry.** The T-64 incident gets its entry
   (symptom / root cause / slice / proposed fix / status open) and the entry is
   dated-closed at merge (the T-26/T-49 entry pattern).

## Out of scope

- PR comments as a carrier (the body is the carrier; the deliver Job already
  posts it).
- Carrying agent-authored prose or claims (F69: only the checks' own output, as
  the operator's record of it).
- Failure-output sections beyond the existing stall history / Last-verify line.
- The authoring side (T-69 owns it, in review).
- Larger artifacts (files, full diffs): a bounded output tail is what the
  carrier can carry.
- Any change to the check command contract, the verify Job's trust boundary, or
  the F69 VerifyAccepted keying.

## Acceptance criteria

1. **Record on pass.** After a passing verify, the Loop's status carries a
   bounded per-check output tail for the passing iteration (operator-side, read
   from the terminationMessage path — no pod-log read). Envtest spec: a Loop with
   ≥2 declared checks (one producing output, one silent) passes verify → status
   carries the outputting check's tail and records the silent check as empty;
   the record is attributed to the passing iteration.
2. **Body carries it, fail-closed.** The rendered deliver body includes the
   labeled "Verify output" section (per-check, named commit/iteration) when and
   only when VerifyAccepted holds; a mismatched or absent record renders as
   absent/“(none recorded)”, never as evidence. The body remains a pure function
   of spec+status (the A4 pure-reader spec still passes unchanged). The section
   is bounded; a check output over the tail cap shows the tail plus a visible
   truncation marker.
3. **Mutations (exact diff + focus command + output in the PR).**
   (a) remove the record-on-pass step → the AC1 spec FAILs;
   (b) render the section without the pin match (a record whose commit differs
   from the pin) → the AC2 spec FAILs (mismatched record reads as no evidence).
4. **Tests green + same-Loop update.** `make test` and `make lint` green. An
   envtest spec asserts the deliver description ConfigMap is UPDATED when the
   verify record appears on a later reconcile (not only at creation) — I43.
5. **Kind run.** One kind run: a Succeeded Loop whose deliver description
   ConfigMap / PR body carries the "Verify output" section with the checks' real
   output (evidence file with the `# sha:` header, I168). Cluster restored to a
   build of `main` afterwards, said in the PR.
6. **Defect entry + D88 grep.** docs/ADOPTION-DEFECTS.md gains the T-64-sourced
   entry (status open → dated-closed at merge). Before the verdict: grep the old
   deliver-body wording (the body-content descriptions in internal/ and docs/
   that do not mention the Verify output section) and paste the grep with a
   positive control (D88).

## Notes for the builder

- The tee wrapper (`checkTeed`) already writes every check's output to the
  termination log on both pass and fail; today's change is the operator
  READING it on pass and persisting it — the verify Job script may not need to
  change at all (if it does, an execution test per the shell-script norm).
- Suggested status shape (design may refine): a bounded
  `status.verify` record per check (iteration, check identity, output tail),
  written at the passing-verify transition from the same source the stall
  normaliser reads on failure.
- The body section is the operator's record, so its framing follows the F69
  convention: it presents what the checks' output was, attributed to the pinned
  commit — not a claim that "the acceptance checks passed" beyond the fact line.

## Design ruling (architect, 2026-12-12)

Rulings `1e9345ebba` (21:21Z) and `312fc369c4` (21:46Z); the second replaces
the first's size rule.

- **Record:** `status.verify.checkOutputs []{check, output, state}`, a list
  map keyed on `check` (the container, `check-<i>`); `state` is `complete`,
  `truncated` or `not-recorded`. Written in the same status write as the
  passing verify's iteration and pin, and replaced as a whole. No per-check
  iteration.
- **Source:** each check container's termination message, through the
  existing check-output seam. No pod-log read.
- **Size:** `1e9345ebba` assumed the message is a 4 KiB tail. It is not: the
  kubelet keeps the first 12 KiB/containers of the last 4 KiB (measured on
  kind v1.34.0: 4096 bytes with 2 containers, 1755 with 7, 1117 with 11), a
  middle slice. So the check script bounds the file itself: when the output
  is over B bytes it writes a marker line, then the last B bytes, with
  B = min(4096, floor(12288/containers)) - len(marker) - 1, counted over all
  the verify pod's containers at Job build. Stdout still carries everything.
- **State:** the marker line means `truncated`; no marker means `complete`
  (empty and `complete` is a silent check); no terminated record means
  `not-recorded`. The marker is one constant shared by script and parser.
- **Total:** 16 KiB, filled in check order, whole or not at all. The
  per-check bound is what binds (16 checks come to under 8 KiB).
- **Body:** shown only when the record names the current pin (the same gate
  as the `Last verify` line), each output labelled with its declared command
  and container name, under that line.
- **Failure path:** the same script serves it, so a long failing output is
  now marker plus end. Stall hashes of such output change once at rollout.
- No ADR: the contract is in the field's doc comment and this addendum.
