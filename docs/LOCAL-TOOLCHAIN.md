# Local toolchain notes (devbox)

## `make lint` fails for any commit: "export data version 5 is greater than maximum supported version 4"

**Symptom.** On the devbox (go1.27.4 is the default toolchain), `make lint` fails for *any*
commit — including a green main — with a typecheck error in `internal/egress`:

```
could not load export data: internal error in importing "internal/goarch"
(cannot decode "internal/goarch", export data version 5 is greater than
maximum supported version 4); please report an issue
```

**Root cause (confirmed 2026-12-09).** The pinned golangci-lint
(`GOLANGCI_LINT_VERSION ?= v2.13.1`, `Makefile:746`) bundles an x/tools that only supports
export data up to version 4. The go1.27.4 stdlib emits export data version 5, so the
bundled x/tools cannot parse the stdlib packages at all. This is a local-only false
failure, not a code problem: CI lints with the `go.mod` toolchain
(`.github/workflows/lint.yml` → `setup-go` with `go-version-file: go.mod`,
`go 1.26.0`), which emits v4-era export data, so the same v2.13.1 pin passes there.

Reproduced locally at main:

```
$ PATH=/usr/local/go/bin:$PATH ./bin/golangci-lint-v2.13.1 run ./internal/egress/...
... cannot decode "internal/goarch", export data version 5 is greater than maximum
supported version 4 ...   (typecheck, exit 1)
```

**Workaround (verified).** Pin the toolchain the gate uses to a v4-emitting one:

```
env PATH=/usr/local/go/bin:$PATH GOTOOLCHAIN=go1.26.5 make lint
```

`make lint` then exits 0 on main (this is what the devops merge gates have been running
since 2026-12-08, and what a builder should use for any local lint gate on this box).

**Fix path (landed, T-66).** Bumping the pin to v2.16.0 (built with go1.27.4; its
x/tools reads v5) clears the typecheck error — verified locally with a v2.16.0 custom
build: `run ./internal/egress/...` → 0 issues. The two remaining pieces landed with the
bump:

1. The plugin build (`Makefile:776`, `golangci-lint custom`) must be given
   `--version $(GOLANGCI_LINT_VERSION)`. Without it, `custom` resolves the golangci-lint
   module to the plugin's MVS minimum (v2.13.1 today) and silently builds a v2.13.1-based
   binary, voiding the bump (observed: a `custom` build launched from a v2.16.0 binary
   still reported `v2.13.1-custom`).
2. v2.16.0 surfaces new `unparam` findings in the root module (the `runner` module is
   clean at 0). They are resolved behaviour-preservingly: the always-constant params are
   kept where the call sites rely on the parameterisation (the exec tests substitute a
   temp path / keep the wrapper general) and each carries a per-finding
   `//nolint:unparam` justification, as AC3 permits for justified findings. Lint stays
   green with no bare `unparam` error.

With the v2.16.0 pin in place, the `GOTOOLCHAIN=go1.26.5` workaround above is no longer
needed: a plain `make lint` typechecks under go1.27.4 because the bundled x/tools reads
export data version 5.

## golangci-lint binary layout under `bin/` (local, never committed)

`bin/golangci-lint` must be a symlink to `bin/golangci-lint-v2.16.0`, and that file must
be a **custom** build carrying the `logcheck` plugin (`.custom-gcl.yml`, imported by
`.golangci.yml`). If the symlink is missing or the file was replaced by a plain
download, the `make lint` install check rebuilds both (a plain `go install` plus the
`custom` build — several minutes). Symptom of a plain binary:

```
Error: build linters: plugin(logcheck): plugin "logcheck" not found
```

Rebuild the custom binary in place:

```
PATH=/usr/local/go/bin:$PATH \
  ./bin/golangci-lint-v2.16.0 custom --version v2.16.0 --destination ./bin \
  --name golangci-lint-custom
mv -f bin/golangci-lint-custom bin/golangci-lint-v2.16.0
ln -sf golangci-lint-v2.16.0 bin/golangci-lint
```
