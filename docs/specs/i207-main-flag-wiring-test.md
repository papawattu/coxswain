# Spec: I207 (M7b) — main's flag→reconciler-options wiring is a function, covered by a test that executes it

**Status:** accepted: T-31, #615, `cde19a0`, released in v0.3.10.
Originally proposed (product-owner, 2026-12-07)
**Origin:** R46 I207 (`docs/REVIEW-PHASE1-R46.md:238-248`), the M7b half.

## Problem

The D76/D102 Secret opt-in gate is fail-closed by default; a missed wiring
in `cmd/main.go` would silently disable the gate in production. R46 M7b was
accepted as "the kind proof covers main; follow-up for R46", with the
acceptance: *"M7b gets a direct wiring test (the flag threaded to the
reconciler) on the next touch of that path."* This spec is that touch.

Today three links exist, and only two are pinned by a test that **executes
the real code**:

1. **Flag default `true`** — pinned: `cmd/loop_secrets_flag_test.go`
   (`TestSecretOptInDefaultIsFailClosed`) drives `registerSecretOptInFlag`
   (`cmd/loop_secrets_flag.go:19`).
2. **options→reconciler mapping** — pinned: `newLoopReconciler`
   (`cmd/loop_reconciler.go`) is executed by `cmd/loop_reconciler_test.go`
   (`TestNewLoopReconcilerWiresSecretOptIn`,
   `TestNewLoopReconcilerWiresFlagDerivedOptions`).
3. **main's own flag→options mapping** — `config :=
   newLoopReconcilerOptions{SecretOptInRequired: *optIn, …}` at
   `cmd/main.go:537-539` — **not executed by any test.** The wiring test
   builds its own options literal ("the test builds the options the same
   way") — it re-types the mapping instead of executing main's (the R28 I92
   "a self-test must call the code under test, never a copy" class).

So the M7b mutation — change main's mapping (e.g.
`SecretOptInRequired: false`, old `main.go:458`, today `:538`) — passes the
entire suite. The comment at `cmd/main.go:532-536` ("main's wiring of the
parsed flags into the reconciler is covered by a cmd test") overclaims for
link 3. The defect class applies to **every field** of the literal: a
dropped or mistyped mapping of any flag is a silent behaviour change with
no failing test.

## Scope

1. `cmd/main.go` — extract the `newLoopReconcilerOptions{…}` literal into a
   **non-test helper** (the `newLoopReconciler` extraction is the exact
   precedent: same file area, same purpose) that maps the registered flag
   values onto the options; `main()` calls the helper. The whole literal
   moves, not just `SecretOptInRequired` — the helper becomes *the*
   flag→options mapping and the test drives it. (Builder's choice: new file
   or `cmd/loop_reconciler.go`.)
2. `cmd/*_test.go` — a new cmd test drives the helper through a scratch
   `FlagSet`: the parsed **defaults** must produce the options exactly as
   main builds them today (assert `SecretOptInRequired == true` and the
   other flag-derived fields, incl. the placement flags), and
   `--secret-opt-in=false` must produce `SecretOptInRequired == false`.
   The test executes the real mapping — no re-typed literal.
3. `cmd/main.go:532-536` — fix the comment to name what is actually
   covered (flag→options: the new helper test; options→reconciler: the
   `newLoopReconciler` test). D88: grep the old wording with a positive
   control before the verdict.
4. Commit this spec file on the fix branch.

## Out of scope

- Flag defaults (pinned; unchanged).
- `newLoopReconciler` itself (pinned; no rework).
- The D88 *process* half of R46 I207 ("any breach named in the review
  body"): already codified as a standing rule (AGENTS.md, Test norms:
  "grep the old wording across `internal/` and `docs/` before the verdict,
  and paste the grep with a positive control"), and its two-verdict window
  has lapsed. It needs no builder work; the item's checkbox tick (housekeeping
  PR, I57/I76 — squash hash only) cites both this spec's merge and that rule.

## Acceptance criteria

1. **Helper owns the mapping.** A non-test function in `cmd/` builds the
   `newLoopReconcilerOptions` from the registered flags; `main()` contains
   no inline options literal (the mapping exists in exactly one place).
2. **The test executes the helper.** The new cmd test drives the helper
   with a scratch `FlagSet` (defaults, and `--secret-opt-in=false`) and
   asserts the options fields — including `SecretOptInRequired` true by
   default, false with the escape flag. No re-typed mapping in the test.
3. **The named M7b mutation fails the test.** The exact diff that flips the
   helper's `SecretOptInRequired` mapping to `false` (named in the PR)
   fails the new test — exact focus command and output recorded; positive
   control: the unmutated code passes.
4. **No regression.** `cmd/loop_secrets_flag_test.go` and
   `cmd/loop_reconciler_test.go` pass unmodified; `make test` and
   `make lint` green.
5. **Kind:** not required — cmd wiring only, no cluster, no shared-volume
   pod script, no RBAC. Say so in the PR.
6. **Sequencing.** T-20 (#600) and T-27 (#602) touch `cmd/main.go` and
   `cmd/loop_reconciler.go` right now: the fix branch starts from a fresh
   `main` after they merge (every fix branch starts from main).
7. **Spec committed** on the fix branch.
