# Phase 1 review, round 66: health-gate run at `afd03be`; I293 and I294 recorded

**Scope:** a project-level health and structure review at `main` `afd03be` (the v0.3.10 line), run 2026-12-28 on the devbox machine. This is not a merge-window round: it runs the repository's own gates and records the structural findings they surface. The 95 merges from R65's `1f2fe04` (#562) to `afd03be` (#721) each passed their own PR review and QA in the round they landed in; this round does not re-review them line by line. The 16 PRs open at review time (the builder swarm's T-xxx slices and specs, #714–#738) are the live queue and are not reviewed here.

## Health (gates run at `afd03be`)

Every gate the project defines was run on a synced `main`. All pass.

| Gate | Result |
|---|---|
| `go build ./...` | pass (exit 0) |
| `make lint` | pass (exit 0): golangci-lint v2.16.0, the shellcheck sweep, the I68 tracked-evidence guard, the I290 shell guard |
| `make test` | pass, **0 failures** |
| — `internal/controller` (envtest) | `ok` 1118.5s, **89.0%** statement coverage |
| — `runner` module (separate go.mod) | `ok`, **87.3%** |
| — standard-agent runtime (node:test) | 209/210 pass, 1 skipped, 0 fail |
| Whole-repo coverage | **79.5%** (up from 78.8% at the 12-21 run) |
| Codegen sync | `make test`'s `manifests`/`generate`/`fmt`/`vet` left the tree unmodified (no drift) |
| Repo hygiene | no tracked `.samples/`/`.gnosis/`/`.aw/`; `cover.out` untracked; 1 stray TODO/FIXME in non-test Go |

The four `FAIL` strings in the test log are test *names*, not failures (e.g. `PASS: an all-UNPROVEN run FAILS … (exit 1)` is the F72 evil-agent verdict-gate self-test proving a bad run exits 1). Full run logs are on the devbox machine (`/tmp/cox-test.log`, `/tmp/cox-lint.log`); they are local gate runs for this review, not committed evidence.

## P2

- [ ] **I293: `loop_controller.go` is a god file and the change gravity well**

  **Where:** `internal/controller/loop_controller.go` — 8,379 lines, 209 functions. `Reconcile` at `:1144` spans ~390 lines and is ~69% comments. The longest helpers: `ensureNetworkPolicy` (`:5934`, 415 lines), `agentPodSpec` (`:2670`, 346), `ensureSandbox` (`:3055`, 265), `SetupWithManager` (`:7756`, 157). The package is already split along seams (`loop_verify_job.go`, `loop_deliver_job.go`, `loop_checkpoint.go`, `loop_restore.go`, `loop_memory_writer_job.go`, `loop_judge_job.go`, …), but this one file remains the center of gravity.

  **Problem:** every slice touches this file, so merge conflicts and review load concentrate here. The controller package's 89% coverage mitigates correctness risk but does not reduce the reading and maintenance cost. The issue-ID comment density in `Reconcile` (B1, B2, D116, D119, I160, F84c, F56 …) is excellent for traceability but makes the hot path hard to scan; the comments now outweigh the code in the function that decides every Loop's next step.

  **Fix:** continue the extraction that has already started, along the existing seams. The pod-spec builders (`agentPodSpec`, `buildModelProxyPod`, `buildEgressProxyPod`, `buildToolProxyPod`, `buildWorkspaceInitContainer`) and the `ensure*` family (`ensureNetworkPolicy`, `ensureSandbox`, `ensureProxy`, `ensureEgressProxy`, `ensureToolProxies`) are natural next files. No behavior change; a refactor PR with the controller suite as the safety net. Not a blocker — the suite is green and the code is correct; this is a maintainability item.

  **Acceptance (not yet met):** `loop_controller.go` materially smaller (a target, e.g. under ~5,000 lines), the extracted code covered by the existing suite with no new behavior, and `Reconcile`'s decision order unchanged. A refactor PR that changes the decision sequence is a behavior change and needs its own review.

## P3

- [ ] **I294: the B1/B2 comment block was duplicated verbatim in `Reconcile`** (fix PR #739 open)

  **Where:** `internal/controller/loop_controller.go`, in `Reconcile`. The ~17-line "B1 (finalizer) … B2: a Loop being deleted …" paragraph appeared twice in a row, at `:1160` and `:1187` (pre-fix line numbers): once above the `b2Deleting := !loop.DeletionTimestamp.IsZero()` computation and once immediately above the `if b2Deleting` branch it describes.

  **Problem:** an accidental copy-paste. The first copy was orphaned above the flag computation; the second is the one that belongs next to the branch. Harmless to behavior, but it is noise in the hottest function and undercuts the precision the file's comments otherwise project.

  **Fix:** PR #739 (branch `fix/i294-duplicate-comment`, head `bc1a136`) drops the orphaned first copy and keeps the one adjacent to the `if b2Deleting` branch. Comment-only: 21 deletions, no code path, no test depends on the comment. Verified `gofmt`-clean, `go build`/`go vet` on `internal/controller` pass, and the duplicate grep count went 2 → 1.

  **Acceptance (not yet verified — the fix is unmerged):** once #739 merges, the grep count for the block is 1 and the package builds/vets/lints clean. Per I57/I76 the box is ticked only after the merge, citing the squash hash on `main` — not before. #739 is left for the owner to merge (it is a code change; the builder does not merge code PRs).

## Notes (no ID — observations)

- **`internal/controller` package size.** 286 Go files, 252 of them tests (88%), 31,827 non-test LOC. The test-per-issue pattern (`loop_i290…`, `loop_f62_blocked…`, `loop_t133_shelltimeout…`) is a strength and the reason the package holds 89% coverage, but the package is now large enough that file discovery and compile time are felt. Worth watching as it grows; not actionable today.
- **Coverage spread.** Whole-repo 79.5% is healthy, but a few packages are thin: `cmd/judge` 13.4%, `cmd/proxy-standin` 20.0%, `runner/cmd` 48.3%, and several `cmd/*` main packages at 0% (thin `main` wiring, expected). Not findings; noted for completeness.

## What I did not verify

- The per-line re-review of the 95 merges since R65: each passed its own PR review and QA in its round; this round's findings are the cross-cutting and structural ones above.
- The 16 open PRs (#714–#738): the live builder queue, not reviewed in this round.
- A line-level audit of all ~174k LOC of non-test Go: this is a health-and-structure pass that sampled the largest files, the API (`api/v1alpha1`, 3 CRDs, 139 markers), the repo hygiene, and the gate results.
- The two lab clusters' deployed builds and the owner's 12-09 accumulated end-to-end Loop item (carried from R65, still open, an operations item).

## Next free IDs

I295 and D161.