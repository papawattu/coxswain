# Test map — coxswain (per `aw guide test-strategy`)

Machine map: `qa/test-map.json` (version 1, base ce78055, generated 2026-12-30).
68 units: 33 test-bearing Go packages, 18 script guards, 1 JS runtime suite,
1 Go e2e suite, 15 e2e groups. Shape: `big_change{paths,max_files,max_lines}`,
`units[{name,kind,paths,tags,seconds,flaky_rate}]`, `smoke[]`.

Paths are factual, not guessed: package `paths` come from `go list -deps -test`
(the package's own dir + every repo package it or its tests import); guard/e2e
paths are the files/components each guard script or e2e script actually reads
(hand-derived from the scripts and Makefile targets). Changing any file that
matches a unit's `paths` runs that unit; the `smoke` units always run.

## Big change (full regression)

A change is **big** if it touches any `big_change.paths` glob
(api/, go.mod/sum, controller, engine, the five shared cores + memkey/memorywrite,
config/crd|rbac|webhook|manager|dev, dist/, Makefile, any Dockerfile, the Go e2e
suite files) OR the scoped diff exceeds `max_files: 12` files or `max_lines: 500`
(scoping excludes `*.md`, `qa/**`, `.samples/**`, `.gnosis/**`, `.aw/**`).

Where the numbers come from: observed single-purpose PRs are 1-4 files / <150
lines; 12 files or 500 lines is already cross-area work. **Circuit breaker
(documented addition beyond the guide):** a targeted selection covering >=50% of
test-bearing units runs everything anyway (selection is a savings, not a
guarantee).

## The controller specs (since T-195)

`TestControllers` runs through `make controller-specs`, in 4 processes. `make
test` leaves it out of its `go test` line. If you run a selection by hand and it
names `internal/controller`, run both parts:

- `make controller-specs` for the specs;
- `go test -skip '^TestControllers$' ./internal/controller` for the other tests
  (set `KUBEBUILDER_ASSETS`).

A plain `go test ./internal/controller` still works, but it runs the specs in
one process and is about 3 times slower.

| CI run on main | `internal/controller` |
|---|---|
| cc5c39b, 48f7eb0, d8aaee0 (before) | 863 s, 792 s, 842 s, one process |
| 8a09e73, ce78055 (after) | specs 289 s, 258 s in 4 processes; other tests 13 s, 45 s |

These are job times on shared CI nodes, two runs after the change. The nodes
differ, so read the gain as "about 3 times", not as an exact figure.

## Metrics (measured 2026-12-14/15, base 9405bc6)

| date | full-suite time | typical targeted run | flaky tests | escapes |
|---|---|---|---|---|
| 2026-12-14 | root 1464s + runner 59s (serial 1575s; controller suite 1432.7s = 97.9% of root wall); guards 0.7-8.0s | leaf PR (proxy/policy) ~2-30s; core importer PR ~24-25 min (controller suite dominates) | 0 in clean runs; 1 load-only flake (envtest bootstrap, ledger) | T-8 path gap fixed; T-9/T-16/T-34 missing-test candidates |

Measured per unit (`go test -json` via `aw run`, `-count=1`): controller 1461.7s,
egress-proxy 17.4s, cni 8.5s, judge 8.0s, dockerguard 1.8s, engine 1.8s,
alerts 1.7s, cli 1.6s, coxswain-init 1.5s, memory-writer 0.9s, proxy 0.9s,
cmd 0.7s, verify-go 0.7s, curator 0.3s, initcmds 0.1s, policy 0.1s, stall 0.1s,
toolproxy 0.1s, judge-pkg 0.1s; runner 58.4s, runner/cmd 8.6s.
Guards: memory-writer-image 3.5s, image-args 1.9s, rwx-storage 0.7s,
agent-matrix-lab 8.0s, image-provenance 3.3s, evil-agent-selftest 5.7s,
chart-drift 7.9s. JS runtime suite ~19s (210 node:test specs, excludes npm ci).

`flaky_rate` is 0.0 for every unit from this clean run. The guide's flaky rate
(reruns that passed ÷ runs, per test, over a week) needs a week of repeated runs
to be meaningful; until then the **ledger** below is the flake record:

- envtest kube-apiserver bootstrap timeout under load — 1/20 loaded at T-77,
  rerun 2/2 green (suite_test.go:129). Tag: controller `flaky`.
- I42d controller spec under load — 1/9 at T-79; the go test limit (20m then,
  40m since T-169) makes it red with 0 spec failures (hit twice at T-83). Tag: controller `flaky`.
- `TestRelayReattachGapLogsOutcomeLine` order-dependent flake — deflated T-85
  (now `t.Run` per variant + 20s wall).
- I2 adoption-spec owner-ref flake — fixed T-77 (`t.Run` subtests).

## Smoke (always runs, per guide 2.2)

The cluster-free `make test` guards + the JS runtime suite (13 units). Most take
under 10 s; on CI evil-agent-e2e-selftest takes 40 s and secret-opt-in 12 s.
`agent-image-package-test` needs Docker and about 45 s, so its paths select it. They protect the rendered/installed surface (image args,
chart/CRB drift, image provenance, agent matrix harness, evil-agent verdict
gate, rwx storage, memory-writer image) and the standard-agent package itself.

## Escape check (bugs of the last month, guide 2.5)

| bug | would selection have caught it? |
|---|---|
| T-8 (POD_NAMESPACE env + 9090 usage netpol missing on kind-coxswain) | **Miss (path gap) -> fixed**: the defect lived in `config/manager/manager.yaml` + `config/dev/kustomization.yaml`; p2b-e2e would catch it but its triggers didn't cover those files. Both globs are now in p2b-e2e `paths` and in `big_change.paths`. |
| T-9 (standard-agent image shipped the `hello` fixture) | **Miss (missing test) -> fixed by T-95** (`agent-image-package-test`). At the time: the change selects image-provenance-test + evil-agent-e2e, but no test asserts the shipped image contains the calculator package, not the fixture. Improvement: a guard that runs the built image and checks its package/entrypoint. |
| T-16 (lab harness detached the shared checkout) | **Miss (missing assertion)**: agent-matrix-lab-test runs on a harness change but doesn't assert the R43 "shared tree stays on main" invariant. Improvement: self-test asserts shared HEAD unchanged after a lab run (stubbed git). |
| T-34 (testdata CRD fixtures stale vs config/crd/bases) | **Miss (missing test) -> fixed by T-97** (`crd-fixture-test`). At the time: a testdata change selects the controller unit, but no spec byte-diffs the fixtures against `config/crd/bases`. Improvement: a crd-fixture-drift guard in `make test`. |
| T-77 (flaky adoption spec) | **Covered**: the adoption spec is the catching test (controller unit, tagged `flaky`, deflake merged). |

Per the guide, a miss means a missing path or a missing test: T-8's missing
path is fixed in this map; T-9 and T-34 have a test now. T-16 is not checked again
in this refresh.

## Known limitations (honest)

- **The controller suite is still the longest unit**, about 5 min on CI since
  T-195 (1364 specs). A change to any core package selects it.
- `kubearmor-install-test` also reads `docs/QUICKSTART.md`. The selector leaves
  out `*.md`, so a change to only that file selects nothing. `make test` in CI
  still runs the guard.
- e2e `seconds` are null (not measured in a single kind run this round); use
  the script headers: evil-agent ~15 min, fast ~6 min, a3-cli ~7 min,
  standard-agent-runtime ~19s.
- `flaky_rate` will be populated with the guide's weekly-rerun method when that
  runs exist; today it is 0.0 (clean) + the ledger above.
- `examples/gocli` is a separate module (own go.mod, tests behind
  `//go:build task2`, not in make test/CI): not mapped.
- Kind e2e groups run the operator image built from the tested tree, so a full
  operator change is captured by `big_change`, not by the group's trigger globs
  (noted on each e2e unit).
- Go e2e suite (`test/e2e`, build tag `e2e`) is invisible to default `go list`
  and is mapped as its own unit.

## Keeping the map current (guide 2.6)

- After dependency or suite structure changes: regenerate package `paths` with
  `go list -deps -test -f '{{.ImportPath}}' ./<pkg>` (root) and the equivalent
  in `runner/`; re-measure with
  `aw run --timeout 45m -- 'go test -json ./... > /tmp/t.json; cat /tmp/t.json'`
  (root and runner).
- New guard/e2e group: add a unit with the script's real file dependencies as
  `paths`, measured `seconds`, and the right tags.
- A unit that starts flaking: tag `flaky`, add a ledger entry, and check the
  guide's "flaky tag + skip list" path (no skip list exists yet; if one is
  created it goes in this doc with the reason and the ticket to unskip).
