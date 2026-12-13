# syntax=docker/dockerfile:1
#
# verify-go: the verify check image for Loops on this repository (T-78,
# ruling 7f9e6f71df, mechanism (b) offline). It is the operator's default Go
# verify image (cmd/main.go pinnedVerifyImage) plus:
#   - the project's custom golangci-lint, built by the repo's OWN
#     `make golangci-lint` (Makefile GOLANGCI_LINT_VERSION is the only pin);
#   - a warm module download cache (served via GOPROXY=file:// first, then the
#     Loop's allowlisted proxy.golang.org for a go.mod delta: zero new hosts);
#   - a warm Go build cache and golangci-lint cache, seeded into the per-check
#     writable /tmp by the golangci-lint wrapper.
# Build from the repo root:
#   docker build -f images/verify-go/Dockerfile -t <img> .
# (images/verify-go/Dockerfile.dockerignore selects the context.)

ARG GO_IMAGE=docker.io/library/golang:1.26@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62

FROM ${GO_IMAGE} AS build
# The SAME paths the verify check containers use (verifyCheckEnv: HOME=/tmp,
# GOPATH=/tmp/gopath, GOCACHE=/tmp/gocache, XDG_CACHE_HOME=/tmp/.cache; the
# checkout at /verify): Go's build-cache keys include package directories, so
# the warm cache only hits at run time if it was built at these paths.
ENV HOME=/tmp GOPATH=/tmp/gopath GOCACHE=/tmp/gocache XDG_CACHE_HOME=/tmp/.cache GOFLAGS=
WORKDIR /verify

# The linter, built by the Makefile's own target into /opt/coxswain/bin, with
# separate module/build caches so its closure does not bloat the warm caches.
COPY Makefile .custom-gcl.yml go.mod go.sum ./
RUN GOMODCACHE=/tmp/tool/mod GOCACHE=/tmp/tool/cache make golangci-lint LOCALBIN=/opt/coxswain/bin \
 && /opt/coxswain/bin/golangci-lint version \
 && rm -rf /tmp/tool

# The project's module closure (both modules; runner/ has no requirements
# today, so it has no go.sum), then the source.
COPY runner/go.mod ./runner/
RUN go mod download all && cd runner && go mod download all
COPY . .
# Warm the build and lint caches by linting this commit. The result does not
# gate the image (a finding here is the CI lint job's business); print it.
RUN /opt/coxswain/bin/golangci-lint run ./... ; echo "warm lint (root) exit $?" ; \
    cd runner && /opt/coxswain/bin/golangci-lint run ./... ; echo "warm lint (runner) exit $?"

FROM ${GO_IMAGE}
COPY --from=build /opt/coxswain/bin/golangci-lint /opt/coxswain/bin/golangci-lint
COPY --from=build /tmp/gopath/pkg/mod/cache/download /opt/coxswain/warm/gomod/cache/download
COPY --from=build /tmp/gocache /opt/coxswain/warm/gocache
COPY --from=build /tmp/.cache/golangci-lint /opt/coxswain/warm/golangci-lint
COPY images/verify-go/golangci-lint /usr/local/bin/golangci-lint
ENV GOPROXY=file:///opt/coxswain/warm/gomod/cache/download,https://proxy.golang.org,direct
