# Test map — coxswain (per `aw guide test-strategy`)

Machine map: `qa/test-map.json` (version 1, base 9405bc6, generated 2026-12-15).
60 units: 31 test-bearing Go packages, 12 script guards, 1 JS runtime suite,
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

The 7 `make test` guards + the JS runtime suite (8 units, all ~<10s, cluster-free
or docker-only). They protect the rendered/installed surface (image args,
chart/CRB drift, image provenance, agent matrix harness, evil-agent verdict
gate, rwx storage, memory-writer image) and the standard-agent package itself.

## Escape check (bugs of the last month, guide 2.5)

| bug | would selection have caught it? |
|---|---|
| T-8 (POD_NAMESPACE env + 9090 usage netpol missing on kind-coxswain) | **Miss (path gap) -> fixed**: the defect lived in `config/manager/manager.yaml` + `config/dev/kustomization.yaml`; p2b-e2e would catch it but its triggers didn't cover those files. Both globs are now in p2b-e2e `paths` and in `big_change.paths`. |
| T-9 (standard-agent image shipped the `hello` fixture) | **Miss (missing test)**: the change selects image-provenance-test + evil-agent-e2e, but no test asserts the shipped image contains the calculator package, not the fixture. Improvement: a guard that runs the built image and checks its package/entrypoint. |
| T-16 (lab harness detached the shared checkout) | **Miss (missing assertion)**: agent-matrix-lab-test runs on a harness change but doesn't assert the R43 "shared tree stays on main" invariant. Improvement: self-test asserts shared HEAD unchanged after a lab run (stubbed git). |
| T-34 (testdata CRD fixtures stale vs config/crd/bases) | **Miss (missing test)**: a testdata change selects the controller unit, but no spec byte-diffs the fixtures against `config/crd/bases`. Improvement: a crd-fixture-drift guard in `make test`. |
| T-77 (flaky adoption spec) | **Covered**: the adoption spec is the catching test (controller unit, tagged `flaky`, deflake merged). |

Per the guide, a miss means a missing path or a missing test: T-8's missing
path is fixed in this map; T-9/T-16/T-34 are **missing tests** — file as tasks
(outside QA writes).

## Known limitations (honest)

- **The controller suite dominates.** 97.9% of the root wall is one Ginkgo suite
  (446 specs, 25+ min). A change to any core package still costs ~25 min because
  the controller unit (and most e2e groups) is selected. Real wins need the
  suite split/focused/parallelized (guide 2.4), not smarter selection.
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
