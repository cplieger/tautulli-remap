# check=error=true
FROM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS builder
# GOTOOLCHAIN=auto: a Renovate dep bump requiring a newer Go downloads that toolchain
# instead of failing the build; still reproducible because go.mod pins the
# toolchain version. `local` would hard-fail such a build.
ENV GOTOOLCHAIN=auto

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY *.go ./
COPY internal/ ./internal/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /tautulli-remap .
COPY LICENSE NOTICE ./
COPY scripts/collect-licenses.sh scripts/
RUN --mount=type=cache,target=/go/pkg/mod \
    sh scripts/collect-licenses.sh --name tautulli-remap .
RUN mkdir -p /out/config

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --chmod=755 --from=builder /tautulli-remap /tautulli-remap
# Owned by nonroot so a named volume mounted at /config starts writable.
COPY --chown=65532:65532 --from=builder /out/config /config
COPY --from=builder /out/usr/share/licenses /usr/share/licenses
USER nonroot:nonroot
# The "health" subcommand reads the /dev/shm/tautulli-remap.healthy file the
# resident process keeps. In scheduled mode it is written at startup, refreshed
# after each run, and removed after 3 consecutive failures; in resident-idle
# mode it is present while the process is alive. A trigger never touches it.
# See docs/how-it-works.md "Health and exit codes".
HEALTHCHECK --interval=30s --timeout=5s --retries=3 --start-period=15s \
    CMD ["/tautulli-remap", "health"]
ENTRYPOINT ["/tautulli-remap"]
