# syntax=docker/dockerfile:1.7.1@sha256:a57df69d0ea827fb7266491f2813635de6f17269be881f696fbfdf2d83dda33e

# Build the UI
FROM --platform=$BUILDPLATFORM docker.io/oven/bun:1@sha256:1d22548f177f4ff38e0c15baa3c2c46c6c2060ba2d1bc573bb4720b407548f1d AS ui-builder
WORKDIR /app
COPY ui/package.json ui/bun.lock ./
RUN --mount=type=cache,target=/root/.bun/install/cache \
    bun install --frozen-lockfile
COPY ui/index.html ui/tsconfig.json ui/tsconfig.node.json ui/vite.config.ts ui/components.json ./
COPY ui/public/ ./public/
COPY ui/src/ ./src/
RUN bun run build

# Build the manager binary
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS builder
WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.sum ./
COPY pkg/storage/go.mod pkg/storage/go.sum ./pkg/storage/
# Download modules into BuildKit's module cache, which the Go builds of the
# other images share; the build step mounts it and the Go build cache too.
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked go mod download

# Copy only the Go packages needed to build the manager image binaries so edits
# to ui/, workers/ai/, workers/acp/, examples/, scripts/, or other commands do
# not invalidate Go compilation layers.
COPY api/ api/
COPY pkg/ pkg/
COPY workers/common/ workers/common/
COPY internal/ internal/
COPY cmd/*.go cmd/
COPY cmd/orka-admission/ cmd/orka-admission/
COPY cmd/orka-provider-auth-proxy/ cmd/orka-provider-auth-proxy/
COPY cmd/orka-scm-egress-proxy/ cmd/orka-scm-egress-proxy/
COPY cmd/orka-compat-router/ cmd/orka-compat-router/
COPY cmd/orka-host-agent/ cmd/orka-host-agent/

# Declare target platform ARGs after platform-independent COPY steps so
# multi-arch builds share the module download and source layers.
ARG TARGETOS
ARG TARGETARCH

# Build binaries that do not embed the UI before copying ui-builder output so
# UI-only edits reuse these cached layers.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -buildvcs=false -trimpath -mod=readonly -ldflags="-s -w" -o orka-admission ./cmd/orka-admission \
    && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -buildvcs=false -trimpath -mod=readonly -ldflags="-s -w" -o provider-auth-proxy ./cmd/orka-provider-auth-proxy \
    && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -buildvcs=false -trimpath -mod=readonly -ldflags="-s -w" -o scm-egress-proxy ./cmd/orka-scm-egress-proxy \
    && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -buildvcs=false -trimpath -mod=readonly -ldflags="-s -w" -o orka-host-agent ./cmd/orka-host-agent

# Copy the built UI assets into the embed directory
COPY --from=ui-builder /app/dist/ internal/uiembed/dist/

# Build binaries that embed internal/uiembed/dist
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -buildvcs=false -trimpath -mod=readonly -ldflags="-s -w" -o manager ./cmd \
    && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -buildvcs=false -trimpath -mod=readonly -ldflags="-s -w" -o compat-router ./cmd/orka-compat-router

# Use distroless as minimal base image to package the manager binary
# Refer to https://github.com/GoogleContainerTools/distroless for more details
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
WORKDIR /
COPY --from=builder /workspace/orka-admission .
COPY --from=builder /workspace/provider-auth-proxy .
COPY --from=builder /workspace/scm-egress-proxy .
COPY --from=builder /workspace/orka-host-agent .
COPY --from=builder /workspace/manager .
COPY --from=builder /workspace/compat-router .
USER 65532:65532

ENTRYPOINT ["/manager"]
