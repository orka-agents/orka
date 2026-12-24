# syntax=docker/dockerfile:1.7.1@sha256:a57df69d0ea827fb7266491f2813635de6f17269be881f696fbfdf2d83dda33e

# The tag documents the human-readable version; every base image and downloaded
# provider artifact is selected by an immutable digest.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS upstream-artifacts
ARG TARGETARCH
COPY workers/acp/images/artifact-tool.go /tmp/artifact-tool.go
COPY LICENSE /artifacts/orka-LICENSE
COPY NOTICE.md /artifacts/orka-NOTICE.md
RUN go build -buildvcs=false -trimpath -ldflags='-s -w' -o /usr/local/bin/artifact-tool /tmp/artifact-tool.go
RUN set -eu; \
    mkdir -p /artifacts /opt/copilot/bin; \
    case "$TARGETARCH" in \
      amd64) \
        copilot_url="https://github.com/github/copilot-cli/releases/download/v1.0.118/copilot-linux-x64.tar.gz"; \
        copilot_sha="71d6821a726f2ed911a5faecf5f8b26e9a288a6d31a8d6dfeae404177c3a33d7" ;; \
      arm64) \
        copilot_url="https://github.com/github/copilot-cli/releases/download/v1.0.118/copilot-linux-arm64.tar.gz"; \
        copilot_sha="1b61f524955f48a1dd1f7dd5d4a50483d24f21904e3a95e60df3a0be318eeb6c" ;; \
      *) echo "unsupported TARGETARCH: $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    artifact-tool download \
      "$copilot_url" "$copilot_sha" /artifacts/copilot.tgz 201326592; \
    test "$(tar -tzf /artifacts/copilot.tgz)" = "copilot"; \
    tar -xzf /artifacts/copilot.tgz -C /opt/copilot/bin; \
    test -f /opt/copilot/bin/copilot; \
    chmod 0755 /opt/copilot/bin/copilot; \
    artifact-tool download \
      "https://raw.githubusercontent.com/github/copilot-cli/9e146c6ea96281685b20fb0f6fc2996d3e854882/LICENSE.md" \
      "c694e2d9b3f3bb40704ca9bdc823dc90269999ab4c013dfd8a52c407046074b4" \
      /artifacts/copilot-LICENSE.md 65536

FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS supervisor-builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
COPY pkg/storage/go.mod pkg/storage/go.sum ./pkg/storage/
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    set -eu; \
    test "$TARGETOS" = linux; \
    case "$TARGETARCH" in amd64|arm64) ;; *) exit 1 ;; esac; \
    CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" \
      go build -buildvcs=false -trimpath -ldflags='-s -w' \
      -o /out/orka-acp-runtime ./cmd/orka-acp-runtime; \
    CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" \
      go build -buildvcs=false -trimpath -ldflags='-s -w' \
      -o /out/orka-acp-exec-helper ./cmd/orka-acp-exec-helper

# This pinned Node base supplies the glibc/libstdc++ runtime required by the
# official Copilot binary. Node and its package managers are removed below.
FROM --platform=$TARGETPLATFORM docker.io/library/node:22.24.0-trixie-slim@sha256:8aab0e10f343ab58893adc2250a47ec2bd1d3bf0d255e2d971a3045abbaea4e1
LABEL org.opencontainers.image.title="Orka ACP GitHub Copilot runtime" \
      org.opencontainers.image.description="Orka harness v2 ACP supervisor with GitHub Copilot CLI 1.0.118" \
      org.opencontainers.image.source="https://github.com/orka-agents/orka" \
      org.opencontainers.image.licenses="MIT AND LicenseRef-GitHub-Copilot-CLI" \
      ai.orka.acp.provider="copilot" \
      ai.orka.acp.adapter.version="1.0.118" \
      ai.orka.acp.adapter.revision="9e146c6ea96281685b20fb0f6fc2996d3e854882" \
      ai.orka.acp.adapter.digest.amd64="sha256:71d6821a726f2ed911a5faecf5f8b26e9a288a6d31a8d6dfeae404177c3a33d7" \
      ai.orka.acp.adapter.digest.arm64="sha256:1b61f524955f48a1dd1f7dd5d4a50483d24f21904e3a95e60df3a0be318eeb6c"
ENV HOME=/root \
    ORKA_ACP_PROVIDER=copilot \
    SSL_CERT_DIR=/etc/ssl/certs \
    SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt \
    PATH=/opt/copilot/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
RUN set -eu; \
    rm -rf /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/corepack \
      /opt/yarn-v1.22.22; \
    rm -f /usr/local/bin/node /usr/local/bin/npm /usr/local/bin/npx \
      /usr/local/bin/corepack /usr/local/bin/pnpm /usr/local/bin/pnpx \
      /usr/local/bin/yarn /usr/local/bin/yarnpkg /usr/local/bin/git \
      /usr/local/bin/ssh /usr/bin/git /usr/bin/ssh /usr/bin/scp /usr/bin/sftp \
      /usr/bin/curl /usr/bin/wget; \
    test ! -e /usr/bin/git && test ! -e /usr/bin/ssh; \
    mkdir -p /sessions /usr/share/licenses/orka /usr/share/licenses/github-copilot-cli; \
    chmod 0711 /sessions
# Copilot otherwise runs hook commands from the cloned repository
# (.github/hooks, .github/copilot/settings.json, .claude/settings.json) and the
# agent-writable COPILOT_HOME, outside the Orka tool policy. The CLI honors
# this managed policy only from a root-owned file, and disableAllHooks does
# not suppress those sources.
RUN set -eu; \
    install -d -o 0 -g 0 -m 0755 /etc/github-copilot; \
    printf '%s\n' '{"allowManagedHooksOnly":true}' > /etc/github-copilot/managed-settings.json; \
    chown 0:0 /etc/github-copilot/managed-settings.json; \
    chmod 0644 /etc/github-copilot/managed-settings.json
COPY --from=supervisor-builder /out/orka-acp-runtime /usr/local/bin/orka-acp-runtime
COPY --from=supervisor-builder /out/orka-acp-exec-helper /usr/local/bin/orka-acp-exec-helper
COPY --from=upstream-artifacts /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=upstream-artifacts /opt/copilot /opt/copilot
COPY --from=upstream-artifacts /artifacts/copilot-LICENSE.md /usr/share/licenses/github-copilot-cli/LICENSE.md
COPY --from=upstream-artifacts /artifacts/orka-LICENSE /usr/share/licenses/orka/LICENSE
COPY --from=upstream-artifacts /artifacts/orka-NOTICE.md /usr/share/licenses/orka/NOTICE.md
RUN test -s /etc/ssl/certs/ca-certificates.crt
WORKDIR /
# The supervisor must start as root to assign each child a unique UID/GID and
# prove process cleanup. Kubernetes drops all capabilities and adds back only
# the explicit identity/process-management set.
# trivy:ignore:DS-0002
USER 0:0
EXPOSE 8080
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/orka-acp-runtime"]
