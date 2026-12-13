# Spec: cox CLI — dynamic client wiring tests (test-only, internal/cli)

**Dogfood run 2 item (cox-builder-1, hermes aw-coxswain).** Behaviour-preserving,
test-only. Provable by `go test ./internal/cli` (fake DYNAMIC client — NO
envtest, no kind run, no .github/workflows).

## Problem

The command specs in `internal/cli` exercise the commands through the
`fakeLoopClient` harness, which bypasses the REAL `dynamicLoopClient`
(`internal/cli/client.go`). Its methods — `Get`, `Create`, `Patch`,
`Update` — sit at 0% coverage (measured on main 6b65dda). Nothing pins the
wiring that production actually uses:

- the GVR (`coxswain.wattu.com/v1alpha1 loops`) and namespace routing;
- **Create** auto-filling `kind: Loop` + `apiVersion` on an object that
  lacks them (the B6 run 12 `cox fork` regression guard: a new Loop must go
  through Create/POST, never Update);
- **Patch** routing the `""` subresource (main resource: `spec.suspend`,
  annotations) versus the `status` subresource (the F87 approve/reject
  conditions merge patch) — a subresource mix-up passes the command tests
  (fakeLoopClient) but writes the wrong place in a real cluster;
- **Update** writing the whole object to the `status` subresource only.

## Scope

Add unit specs to `internal/cli` using
`k8s.io/client-go/dynamic/fake` (the fake dynamic client) that drive
`dynamicLoopClient` directly:

1. **Get** — returns the Loop from the right ns/GVR; a missing name yields a
   not-found error (and the right error shape the commands rely on).
2. **Create** — an object with empty kind/apiVersion is stored with
   `kind=Loop`, `apiVersion=coxswain.wattu.com/v1alpha1`, in the client's
   namespace; a non-`*unstructured.Unstructured` object is rejected.
3. **Patch** — a patch with subresource `""` lands on the main resource
   (e.g. `metadata.annotations` / `spec.suspend` change is visible on the
   main object); a patch with subresource `status` lands on the status
   subresource (the approve/reject condition is visible under
   `status.conditions`, the main spec untouched) — assert both directions so
   a swapped subresource fails a spec.
4. **Update** — the object is written to the status subresource (main
   resource unchanged where the test keeps it distinct); empty kind is
   auto-filled as for Create; a non-unstructured object is rejected.

## Out of scope

Command behaviour (the existing fakeLoopClient specs keep their job);
`ReadLearnSummary` / configmaps (separate client path, separate item if
ever wanted); any production code change.

## Acceptance criteria

- **AC1** — New specs as above in `internal/cli`; `git diff` is test-files
  only (the fake dynamic client import is allowed; no new external
  dependency beyond client-go, which is already required).
- **AC2** — `go test ./internal/cli` green. Paste BEFORE→AFTER coverage for
  the four named methods in the PR.
- **AC3** — Mutation (scratch worktree, exact diff + exact focus command +
  output): drop the subresource argument from `Patch` (always `""`); the
  status-subresource spec FAILs. (A second mutation, e.g. `Create` calling
  `Update` instead of `Create`, is welcome — it must fail a spec.)
- **AC4** — `make lint` green.
