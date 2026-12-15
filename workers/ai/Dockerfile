# Build stage
FROM golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS builder

WORKDIR /workspace

# Copy go mod files
COPY go.mod go.sum ./
COPY pkg/storage/go.mod pkg/storage/go.sum ./pkg/storage/
RUN --mount=type=cache,target=/go/pkg/mod go mod download

# Copy source
COPY . .

# Build the worker
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -buildvcs=false -trimpath -mod=readonly -ldflags="-s -w" -o worker ./workers/ai

# Runtime stage - using python slim for code_exec tool support
FROM python:3.15-slim@sha256:41ffdbb4535cfbbf0217721cee1e491b961b3e72f2bd53b5504317a11f3ad381

# Install Node.js for JavaScript execution
RUN apt-get update && apt-get install -y --no-install-recommends \
    nodejs \
    && rm -rf /var/lib/apt/lists/*

# Create non-root user
RUN useradd -u 65532 -m nonroot

WORKDIR /

COPY --from=builder /workspace/worker /worker

# Create work directory for code execution
RUN mkdir -p /tmp/orka-exec && chown nonroot:nonroot /tmp/orka-exec

USER 65532:65532

ENTRYPOINT ["/worker"]
