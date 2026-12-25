# syntax=docker/dockerfile:1
# Test-only: never substitute this image for a production worker.
FROM --platform=$BUILDPLATFORM golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace
COPY go.mod go.sum ./
COPY pkg/storage/go.mod pkg/storage/go.sum ./pkg/storage/
COPY cmd/orka-gateway-e2e-worker/ cmd/orka-gateway-e2e-worker/
# The fixture invokes the real tool/client, including their worker dependencies.
COPY api/ api/
COPY internal/ internal/
COPY pkg/ pkg/
COPY workers/common/ workers/common/
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -trimpath -ldflags="-s -w" -o /out/worker ./cmd/orka-gateway-e2e-worker
FROM gcr.io/distroless/static:nonroot
COPY --from=builder /out/worker /worker
USER 1000:1000
ENTRYPOINT ["/worker"]
