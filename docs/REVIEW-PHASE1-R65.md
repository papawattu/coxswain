# Phase 1 review, round 65: I284 closed, I290 and I291 recorded, with the carried notes

**Scope:** the merge round R64 deferred ("This round does not review the merges since R63's `76b5d4d`; a later round does"): main `76b5d4d` (R63's main) → `1f2fe04` (#562, 12-09). Each merge passed its own PR review and QA in the round it landed in; this round does the cross-cutting work: the I284 closure tick, the I290 tick (the A2 spec's item 7), the I291 and I292 number allocations, the carried non-blocking notes (owner request, 12-09), and the ADR-0005 `/status` edge line.

## Closed

- **I284** is ticked in R63 (this round's commit), by #560 (`9e0680d`, D146 (a) part 1: the first clone runs in its own Job with its own NetworkPolicy) and #562 (`1f2fe04`, part 2: the per-Loop DNS forwarder records the sandbox's and verify Job's DNS queries). Both acceptance sides are on main:
  - **Repo route:** the clone runs in the operator-owned Job `<loop>-clone` (`ensureCloneJob`, `internal/controller/loop_clone_job.go`) with its own netpol (`ensureCloneNetworkPolicy`, `loop_clone_job.go:445`); the repo-host rule lives there (in-cluster: `repoPeer`, `:453`; external: the egress proxy via the SNI allowlist, `workspaceInitProxyHost`, `loop_controller.go:4769`). The sandbox pod's policy carries no repo rule. #560's kind run showed the agent fence's git error and the positive control from a clone-labelled pod; #562's run (T-47, head `2ccc27b`) re-proved the repo route through the clone Job.
  - **DNS:** the forwarder pod + Service; the sandbox's and verify Job's `dnsConfig` name it as their sole nameserver (`DNSPolicy=None`); every query is recorded (I220 real-output testdata, a byte-for-byte subset of the kind log; kind evidence at `2ccc27b`, `.samples/t47-dns-e68f90e/` files 16/19/21/22).
  - **ADR-0007 says what is true:** `docs/adr/0007-agentpolicy-default-deny-ebpf-audit.md:682-692` now reads TCP/HTTP(S) audited at the egress proxy, name resolutions audited at the forwarder, and the KubeArmor second source "in the design only" (I285).
  - **Mislabel note:** #572 (`3835703`) and #573 (`b521fd1`) carry the `I284` label in their subjects; they are the baseCommit-clobber work, not the egress-audit item (R63 formally assigned `I284` to the egress-proxy bypass). The number allocation for that work is I291 below; the merged subjects are not rewritten.

## P2

- [x] **I290: a commit-blocked Loop deadlocks silently — the agent that could remedy the block never sees the refusal** (`ef5b2c4`)

  **Where:** `runner/phase.go:974` (`commitFileMaxBytes`, 1 MiB), `:1140` (the refusal), `:1516`/`:1540` (the implementing prompt carries the refusal via `commitBlockSection`); the bound at `internal/controller/loop_phase_block.go:95` (`phaseBlockMaxAttempts = 3`, reason at `:84`) and `:252` (terminal `Failed`); `docs/I47-COMMIT-BLOCK-SURFACE.md` (the #570 note, `279cc49`, status now Decided).

  **Problem:** when the runner's commit step refuses a workspace commit (a new file over the 1 MiB cap, or a NUL byte — typically the agent's own build byproduct), the Loop re-enters the same implementing step and the agent re-hits the same refusal without being told about it: the refusal text never reaches the prompt, and before A+C nothing surfaced the stuck state. The run-4 shape: a 4.3 MB `round.test` byproduct; the agent re-hits the same refusal on every restart, and the only recovery in run 4 was a human `rm` (the T-36 hand-assist).

  **Fix:** A+C (on main since #571, `9bd10d8`): a `PhaseBlocked` condition naming the file + size (the hold is visible), bounded to a terminal `Failed` by `phaseBlockMaxAttempts`. A2 (T-39, #613, `ef5b2c4`): the implementing prompt carries the prior blocked commit's refusal verbatim under a fixed section header (from the persisted claim's VerificationNotes), so the agent that could remedy the block sees the refusal and can act on it; on success the claim clears and the section drops out.

  **Acceptance (verified):** the #613 review — Verdict: OK at `2684830` (CI 4/4 green at `2684830`), merged as `ef5b2c4`: the prompt-content spec (AC1, byte-identical with no blocked claim; mutation removing the injection fails), clearing and re-introduction (AC2), the unmodified #571 envtest plus the A2 re-run bound to `PhaseBlockFailed` (AC3, gate spec fails when the injection is disabled), the re-commit shape (AC4), and the kind mechanism proof (AC5, kind-coxswain with the disclosed kind-ref substitution; evidence `.samples/t39-kind-20261208/`; main redeployed and recorded). Scope item 4 is done: the #570 note's decision update is on main and cites the implementation hash (`9bd10d8`). This tick lands per item 7 (I57: title line only, box + squash hash — never before merge).

- [x] **I291: the pinned `baseCommit` can be clobbered or erased — a full status replace carrying a stale in-memory value drops the pin the tamper verdict is built on** (`b521fd1`)

  **Where:** `status.baseCommit` (ADR-0005:61 "Immutable for the Loop's life"); the incident kind run `.samples/i284a-kind-20261203/` (build `2a73073`); the provenance note `docs/I284A-BASECOMMIT-REVERSAL.md` (#577, `bdfa343`); the guards: #572 (`3835703`, the after-pin re-create reads the clone pod via the uncached apiReader) and #573 (`b521fd1`, the CRD CEL rules at `api/v1alpha1/loop_types.go:1150` (status-level) and `:1202` (field-level), the operator guard `restorePinnedBaseCommit` at `internal/controller/loop_controller.go:3607`, and the entry-sync call at `:1494`).

  **Problem:** in the incident run the pin landed at 06:06:23Z and was still in the API 21 s before the decision (E1/E2); at 06:16:35Z the object's stored status was empty (E5) while the decision read the fresh, still-pinned value. The Loop controller is the only writer of the Loop's status, and the only path that clears the field is a full status replace carrying a stale (empty) in-memory value; the demonstrated write path is `finalizeLoopStatus`. Unpinned `baseCommit` runs the tamper verdict (`git diff --name-only <baseCommit> <verifiedCommit>`) against an unpinned base, which ADR-0005 forbids.

  **Fix:** #572 closes the after-pin re-create path (the 06:16:35 re-create was exactly it) by re-reading the clone pod uncached. #573 makes the class unwritable at the API (a clear or change is refused with a 422) and defence-in-depth in the operator (a full status replace re-reads the truth and restores the pin). The provenance question — which reconcile and why the deciding object was stale — is declared not provable from the saved evidence (the note is stated, not asserted); if it recurs, the guard's entry-sync log line names the path.

  **Acceptance (verified):** the T-45 review of #573 — Verdict: OK at head `2980932`: the mutations (guard removal; M1 field-level rule; M2 status-level rule) fail the committed specs, re-run independently by the reviewer; the CRD is regenerated and chart-CRD sync holds (F29); the T-46 review of the #577 note — Verdict: OK (`8a83ada`), including the D88 grep scope fix. The residual `/status` edge is recorded in `loop_types.go:1146-1148` and in ADR-0005 (the line this round adds).

- [x] **I292: the CRD immutability rules can be bypassed by removing the parent object — a JSON-patch `remove` of `spec.agent` clears `harness` and `tmpSizeLimit`** (`8c625a2`)

  **Where:** the `x-kubernetes-validations` on `LoopSpec`/`spec.agent` in `api/v1alpha1/loop_types.go` (parent-object rules at `:970-971` for `harness` and `tmpSizeLimit`, with `restoreFrom`/`forkOf`); the spec `loop_crd_immutable_removal_envtest_test.go`; `docs/REVIEW-PHASE1-R64.md` (the R64/#573 follow-up that found it).

  **Problem:** the field-level transition rules (`self == oldSelf || oldSelf == ''`) are evaluated only when the field is present in the incoming payload; a whole-`spec.agent` removal (JSON-patch `remove` or merge-patch `null`) bypasses them and silently resets the fields.

  **Fix:** parent-object rules that reject the whole-object removal when the removed field was set (one each for `harness`, `tmpSizeLimit`, `restoreFrom`, `forkOf`), with the designed unconfigurations (the agent endpoint pair, the emptyable judge pair) exempted and documented.

  **Acceptance (verified):** the T-43 review — rounds to Verdict: OK at `5c9c64e`, merged as `8c625a2`: mutations M1–M5 (each rule removed individually) fail the committed spec (the reviewer re-ran M3: 2 specs fail, diff + exact command named); a whole-`spec.agent` removal is refused with a 422 naming the field while the legitimate unconfigurations still succeed; the CRD is regenerated (not hand-edited) and the chart-CRD sync passes (`hack/chart-crd-check.sh`). The number is allocated here per the T-43 round-1 review ("this needs one in R65").

## Merged in this window

Code and design merges (each reviewed on its PR; the docs/release-notes and housekeeping-tick commits are grouped):

| Group | Merges (squash) |
|---|---|
| I47 (the commit-blocked deadlock) | #570 `279cc49` (note) · #571 `9bd10d8` (A+C) · #613 `ef5b2c4` (A2 → I290) |
| I284 (egress audit) | #574 `a1068d4` (note) · #560 `9e0680d` (part 1) · #572 `3835703` (after-pin re-create) · #573 `b521fd1` (baseCommit guard → I291) · #577 `bdfa343` (note) · #562 `1f2fe04` (part 2) |
| I292 / CRD immutability | #576 `8c625a2` |
| ADR-0004 claim write (T-44 line) | #621 `d1fdda2` · #616 `7556e6a` · #575 `1ab1cce` · #620 `e6bf43f` · #618 `6cf0b61` · #615 `cde19a0` · #614 `61b27f3` · #619 `4d69879` |
| Activity audit (I285/I286) | #565 `1314913` · #578 `290bd39` · #579 `c5519b5` · #580 `8ead16b` · #584 `9e9ff94` · #588 `0b15fb6` |
| Fence-wait / I277–I283 | #581 `d434dde` · #586 `796b671` · #582 `d8b779a` · #585 `72977b1` · #587 `eefde37` · #589 `8533ef4` · #590 `951c6a6` · #592 `2e2abf0` |
| Standard agent | #530 `8ffdd4b` · #529 `edd0488` · #556 `8f3f179` · #555 `89f55e3` · #557 `36064a2` · #558 `415a9d1` · #532 `43237f3` · #567 `886c2b3` · #566 `a75a269` · #561 `0f5b84b` · #569 `b7da809` · #564 `031df08` (R64) · #610 `28700f3` · #611 `0be48c2` |
| Verify / proxy / runner | #594 `56f6676` · #598 `3279013` · #599 `982ba15` · #596 `7a60e3d` · #604 `b13fe75` · #605 `a120e26` · #607 `3fd83e9` · #606 `118be80` · #608 `a4d11d4` · #609 `7041766` · #591 `2b74ea3` · T-29 `509ff87`/`04f2193`/`7987717` |
| v0.3.x release line | #531 `0cdf936` · #544 `9f0014f` · #533 `fa44b1c` · #535 `487a238` · #549 `0140ec6` · #540 `faeeb07` · #541–#545, #534, #536–#538, #539–#543 (release notes and their fixes) |
| Docs / housekeeping ticks | #550 `7da24d8` (I287 fix) · #552 `a3f43f7` · #553 `7c183c8` · #559 `a1506c4` (I287 tick) · #526 `1d9db39` (R63) |

## Carried non-blocking notes (owner request, 12-09)

- **T-45 (#573, I291):** the JSON-patch `remove` of the whole `/status` still bypasses the property-scoped rules (a rule on a property does not fire when the property is absent from the payload). Recorded in `loop_types.go:1146-1148` and now in ADR-0005 (the line this round adds). The M2 mutation evidence names the removed block by its unique log message and omits the focus command line — the carried rule is to paste the exact diff + exact command (the guard file does this; the M1/M2 files should too). The stale `I284` branch label is recorded under I291 above.
- **T-47 (#562, I284 part 2):** `24b-operator-log-full-2ccc27b.log` carries neither a `# sha:` header nor a `# NOTE` header (the I168 convention, AGENTS.md) — flagged to devops under the owner's 12-09 P1 as the evidence-hygiene item. The committed testdata is a 6-of-14-line subset of the real forwarder log (extra NXDOMAIN/SERVFAIL lines omitted); accepted because the spec pins the line format and the `from=` field.
- **T-43/T-44: deployed-cluster staleness:** the kind evidence was captured on a deployed build older than the final reviewed head (T-44: image `t44-99b3524` vs head `3388449`, delta spec + lint only; T-43: CRD-only change, verified in envtest, which runs the real API server against the regenerated CRD, plus the chart-CRD sync). Carried rule: evidence names the deployed build's commit, and a stale deployed build is accepted only when the delta to the reviewed head is shown behaviour-preserving.

## What I did not verify

- The owner's 12-09 P1 (devops): bring both lab clusters to `1f2fe04` and run one accumulated end-to-end Loop (kind-coxswain currently at `b521fd1`, hermes at `v0.3.9`) — open, an operations item, not a review item.
- The ADOPTION-DEFECTS.md annotation for the T-26 12-07 evidence (owner 12-09 P2, builder) — open.
- The per-line re-review of every merge in the window: each merge passed its own PR review and QA in its round; this round's findings are the cross-cutting ones above.

## Next free IDs

I293 and D161.
