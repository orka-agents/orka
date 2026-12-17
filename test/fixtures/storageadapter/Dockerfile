# syntax=docker/dockerfile:1.7.1@sha256:a57df69d0ea827fb7266491f2813635de6f17269be881f696fbfdf2d83dda33e
# Test-only storage adapter for scripts/storage-adapter-e2e.sh. Never publish
# this image: it is not a supported way to run SQLite over the network.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace
COPY go.mod go.sum ./
COPY pkg/storage/go.mod pkg/storage/go.sum ./pkg/storage/
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY internal ./internal
COPY pkg ./pkg
COPY test/fixtures/storageadapter ./test/fixtures/storageadapter
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -trimpath -o /storage-adapter-fixture ./test/fixtures/storageadapter/cmd

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=builder /storage-adapter-fixture /storage-adapter-fixture
USER 65532:65532
ENTRYPOINT ["/storage-adapter-fixture"]
