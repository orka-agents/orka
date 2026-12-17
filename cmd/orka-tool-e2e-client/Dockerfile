FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS builder

ARG TARGETARCH

WORKDIR /workspace

COPY go.mod go.sum ./
COPY pkg/storage/go.mod pkg/storage/go.sum ./pkg/storage/
RUN go mod download

COPY api/ api/
COPY internal/ internal/
COPY pkg/ pkg/
COPY cmd/orka-tool-e2e-client/ cmd/orka-tool-e2e-client/

RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH:-amd64} \
    go build -a -ldflags="-s -w" -o /out/orka-tool-e2e-client ./cmd/orka-tool-e2e-client

FROM gcr.io/distroless/static:nonroot

COPY --from=builder /out/orka-tool-e2e-client /orka-tool-e2e-client

USER 65532:65532

ENTRYPOINT ["/orka-tool-e2e-client"]
