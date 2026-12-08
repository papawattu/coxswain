# egress-proxy is a package in the root coxswain module (no separate go.mod).
# Build from the repository root:
#   docker build -f cmd/egress-proxy/Dockerfile .
#
# UID 65534 (nonroot) — distinct from the agent (65532) and the model proxy
# (65533), per ADR-0007's hardening parity table.
FROM --platform=$BUILDPLATFORM golang:1.26 AS build
ARG TARGETOS
ARG TARGETARCH

WORKDIR /app
COPY go.mod go.sum ./
COPY cmd/egress-proxy/main.go ./cmd/egress-proxy/main.go
COPY internal/egress/ ./internal/egress/
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -o /app/egress-proxy ./cmd/egress-proxy

FROM gcr.io/distroless/static:nonroot
# Provenance: the commit this image was built from and the build time, so a
# deployed image's origin is shown by `docker image inspect` instead of
# guessed from its tag (note/sandbox-exit-137 §9). The builds pass
# --build-arg GIT_SHA / IMAGE_CREATED.
ARG GIT_SHA=unknown
ARG IMAGE_CREATED=unknown
LABEL org.opencontainers.image.revision=$GIT_SHA
LABEL org.opencontainers.image.created=$IMAGE_CREATED
COPY --from=build /app/egress-proxy /usr/local/bin/egress-proxy
USER 65534
ENTRYPOINT ["/usr/local/bin/egress-proxy"]
