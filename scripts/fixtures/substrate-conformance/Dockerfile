FROM docker.io/library/golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS builder
WORKDIR /workspace
COPY go.mod go.sum ./
COPY pkg/storage/go.mod pkg/storage/go.sum ./pkg/storage/
RUN go mod download
COPY api/ api/
COPY internal/ internal/
COPY scripts/fixtures/substrate-conformance/ scripts/fixtures/substrate-conformance/
RUN CGO_ENABLED=0 GOOS=linux go build -o /out/conformance ./scripts/fixtures/substrate-conformance
FROM gcr.io/distroless/static:nonroot
COPY --from=builder /out/conformance /conformance
ENTRYPOINT ["/conformance"]
