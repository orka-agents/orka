FROM docker.io/library/golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS builder

WORKDIR /workspace

COPY go.mod go.sum ./
COPY pkg/storage/go.mod pkg/storage/go.sum ./pkg/storage/
RUN go mod download

COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/

RUN CGO_ENABLED=0 GOOS=linux go build -o /out/orka-workspace-agent ./cmd/orka-workspace-agent

FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

COPY --from=builder /out/orka-workspace-agent /orka-workspace-agent

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl libcap2-bin \
    && setcap 'cap_net_bind_service=+ep' /orka-workspace-agent \
    && apt-get purge -y --auto-remove libcap2-bin \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /app /workspace /home/worker \
    && chmod 1777 /app /workspace /home/worker

# The workspace-agent is the PID-namespace supervisor. It runs as root so it can
# terminate/reap descendants, while every task command is dropped to the
# configured unprivileged UID/GID before exec.
USER 0:0
ENV HOME=/home/worker
WORKDIR /workspace
# Standalone image default matches the binary default and avoids privileged ports.
# ActorTemplates should still set this env explicitly so controller validation can
# compare it to the daemon port.
ENV ORKA_WORKSPACE_AGENT_LISTEN_ADDR=:8080
EXPOSE 80 8080

ENTRYPOINT ["/orka-workspace-agent"]
