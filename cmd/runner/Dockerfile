# syntax=docker/dockerfile:1
# S3b (GAP 1): the Coxswain runner agent image.
#
# Base golang:1.26, DIGEST-PINNED to the exact same golang digest as the verify
# image (cmd/main.go pinnedVerifyImage / Dockerfile.verify GO_IMAGE — the
# ADR-0015(a) lockstep pair) + the compiled runner binary + git (the init
# container clones; the agent may inspect the repo) + python3 (the pylib sample
# app's toolchain) + curl (health/debug).
#
# WHY DIGEST-PINNED (T-118 / T-113-D7): the runner's Go writes the go.mod that
# the verify checks load. A floating `golang:1.26` base drifted the runner to
# go1.26.12 while the verify image stayed pinned at go1.26.11, so `go mod init`
# wrote `go 1.26.12` and every verify `go test` was refused under
# GOTOOLCHAIN=local (3 identical failures -> StallDetected, the T-113 run-2
# terminal). Pinning the runner base to the verify digest makes the pair
# mechanically equal; bumping either is a release operation (ADR-0015(a)), and
# the images/verify-go lockstep test fails `make test` if the two digests
# drift.
#
# The binary is copied from a build stage (the runner is its own Go module,
# runner/go.mod — the root module does not build it). The agent runs as the
# platform non-root UID (65532, set by the operator's securityContext), so the
# binary must be readable/executable by that UID (it is: 0755 root-owned).
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.26@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3 AS build
WORKDIR /src
# The runner is a separate module (runner/go.mod); the root go.mod does not
# cover it. Copy the sources and build hermetically (GOFLAGS=-mod=mod so a
# missing go.sum is written from the module cache rather than failing the
# COPY). The build is for the target platform, not the builder's.
COPY runner/ ./
ARG TARGETOS
ARG TARGETARCH
ENV CGO_ENABLED=0
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} GOFLAGS=-mod=mod go build -o /out/runner ./cmd

FROM docker.io/library/golang:1.26@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3
# Provenance: the commit this image was built from and the build time, so a
# deployed image's origin is shown by `docker image inspect` instead of
# guessed from its tag (note/sandbox-exit-137 §9). The builds pass
# --build-arg GIT_SHA / IMAGE_CREATED.
ARG GIT_SHA=unknown
ARG IMAGE_CREATED=unknown
LABEL org.opencontainers.image.revision=$GIT_SHA
LABEL org.opencontainers.image.created=$IMAGE_CREATED
RUN apt-get update && apt-get install -y --no-install-recommends \
        git \
        python3 \
        curl \
        ca-certificates \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/runner /usr/local/bin/runner
# The operator's init-container and agent both run as UID 65532; the binary
# and its dir are world-readable (default root:root 0755).
USER 65532:65532
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/runner"]
