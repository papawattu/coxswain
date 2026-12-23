# Build the manager binary
# Override BASE_IMAGE to build from another registry, e.g. docker.io/library/golang:1.26
ARG BASE_IMAGE=golang:1.26
FROM --platform=$BUILDPLATFORM ${BASE_IMAGE} AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN go mod download

# Copy the Go source (relies on .dockerignore to filter)
COPY . .

# Build
# the GOARCH has no default value to allow the binary to be built according to the host where the command
# was called. For example, if we call make docker-build in a local env which has the Apple Silicon M1 SO
# the docker BUILDPLATFORM arg will be linux/arm64 when for Apple x86 it will be linux/amd64. Therefore,
# by leaving it empty we can ensure that the container and binary shipped on it will have the same platform.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o manager ./cmd
# The P5b memory-writer Job runs the operator's own binary (the memory-write
# entrypoint, cmd/memory-writer). Build it into the SAME image as the manager
# (the Job's container runs /usr/local/bin/coxswain-memory-write; the operator
# passes its own image to --memory-writer-image so the Job runs this binary).
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o coxswain-memory-write ./cmd/memory-writer

# D154 (a): the sandbox's shell-free init containers (phase-init,
# memory-copy-in) run the operator's own binary (cmd/coxswain-init), the same
# pattern as coxswain-memory-write — the init containers exec
# /usr/local/bin/coxswain-init directly (no /bin/sh -c), so the init work is
# operator-controlled code at the same trust level as the operator.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o coxswain-init ./cmd/coxswain-init

# The P7 Judge Job (ADR-0011) runs the operator's own binary (the judge
# entrypoint, cmd/judge). Build it into the SAME image as the manager (the
# Job's container runs /usr/local/bin/coxswain-judge).
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o coxswain-judge ./cmd/judge

# The handoff-read Job runs the operator's own binary (cmd/handoff-reader;
# /usr/local/bin/coxswain-handoff-read), like the memory-writer Job.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o coxswain-handoff-read ./cmd/handoff-reader

# The S1 diff scan (ADR-0005 D17.2) runs in the verify Job on this image
# (/usr/local/bin/coxswain-subvert-scan, cmd/subvert-scan).
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o coxswain-subvert-scan ./cmd/subvert-scan

# I284 part 2 / D146 (a): the per-Loop DNS forwarder (cmd/dns-forwarder;
# the forwarder pod's container runs /usr/local/bin/coxswain-dns-forwarder
# directly, the same pattern as coxswain-memory-write).
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o coxswain-dns-forwarder ./cmd/dns-forwarder

# Use distroless as minimal base image to package the manager binary
# Refer to https://github.com/GoogleContainerTools/distroless for more details
FROM gcr.io/distroless/static:nonroot
# Provenance: the commit this image was built from and the build time, so a
# deployed image's origin is shown by `docker image inspect` instead of
# guessed from its tag (the open finding of note/sandbox-exit-137 §9). The
# builds pass --build-arg GIT_SHA / IMAGE_CREATED (Makefile, test/e2e); CI
# labels the released images' revision itself (release.yml).
ARG GIT_SHA=unknown
ARG IMAGE_CREATED=unknown
LABEL org.opencontainers.image.revision=$GIT_SHA
LABEL org.opencontainers.image.created=$IMAGE_CREATED
WORKDIR /
COPY --from=builder /workspace/manager .
COPY --from=builder /workspace/coxswain-memory-write /usr/local/bin/coxswain-memory-write
COPY --from=builder /workspace/coxswain-init /usr/local/bin/coxswain-init
COPY --from=builder /workspace/coxswain-judge /usr/local/bin/coxswain-judge
COPY --from=builder /workspace/coxswain-handoff-read /usr/local/bin/coxswain-handoff-read
COPY --from=builder /workspace/coxswain-subvert-scan /usr/local/bin/coxswain-subvert-scan
COPY --from=builder /workspace/coxswain-dns-forwarder /usr/local/bin/coxswain-dns-forwarder
USER 65532:65532

ENTRYPOINT ["/manager"]
