# syntax=docker/dockerfile:1.7.1@sha256:a57df69d0ea827fb7266491f2813635de6f17269be881f696fbfdf2d83dda33e

FROM debian:trixie-slim@sha256:020c0d20b9880058cbe785a9db107156c3c75c2ac944a6aa7ab59f2add76a7bd

ARG TARGETARCH
ARG GO_VERSION=1.27.4
ARG GO_SHA256_AMD64=7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840
ARG GO_SHA256_ARM64=3392582988a273a87ab5043ee1b2c9c17a2c3c00580bf9326c47a2e0aaaeac92
ARG ENVTEST_VERSION=v1.37.0
ARG ENVTEST_SHA256_AMD64=f03faedfc68d2a78cee5cb02618bb44e7f67044f4c5fc957f72d3307fda61a9c
ARG ENVTEST_SHA256_ARM64=ff2a0cdcadd0a6b3181faa4758e28fc63b774d2e40f29f62645dd7fa0b881a2c

ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        gcc \
        git \
        libc6-dev \
        make \
        pkg-config \
    && case "${TARGETARCH}" in \
        amd64) \
            go_sha="${GO_SHA256_AMD64}" ; \
            envtest_sha="${ENVTEST_SHA256_AMD64}" ;; \
        arm64) \
            go_sha="${GO_SHA256_ARM64}" ; \
            envtest_sha="${ENVTEST_SHA256_ARM64}" ;; \
        *) echo "unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
    && curl -fsSL --connect-timeout 30 --max-time 300 --retry 3 --retry-all-errors \
        -o /tmp/go.tgz "https://go.dev/dl/go${GO_VERSION}.linux-${TARGETARCH}.tar.gz" \
    && echo "${go_sha}  /tmp/go.tgz" | sha256sum -c - \
    && tar -C /usr/local -xzf /tmp/go.tgz \
    && rm -f /tmp/go.tgz \
    && curl -fsSL --connect-timeout 30 --max-time 300 --retry 3 --retry-all-errors \
        -o /tmp/envtest.tgz "https://github.com/kubernetes-sigs/controller-tools/releases/download/envtest-${ENVTEST_VERSION}/envtest-${ENVTEST_VERSION}-linux-${TARGETARCH}.tar.gz" \
    && echo "${envtest_sha}  /tmp/envtest.tgz" | sha256sum -c - \
    && mkdir -p /usr/local/kubebuilder/bin \
    && tar -C /usr/local/kubebuilder/bin --strip-components=2 -xzf /tmp/envtest.tgz \
    && rm -f /tmp/envtest.tgz \
    && test -x /usr/local/kubebuilder/bin/kube-apiserver \
    && test -x /usr/local/kubebuilder/bin/etcd \
    && test -x /usr/local/kubebuilder/bin/kubectl \
    && apt-get purge -y --auto-remove curl \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /opt/orka-go/cache /opt/orka-go/tmp /opt/orka-go/mod \
    && chmod 0777 /opt/orka-go /opt/orka-go/cache /opt/orka-go/tmp /opt/orka-go/mod

ENV PATH=/usr/local/go/bin:/usr/local/kubebuilder/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    GOTOOLCHAIN=local \
    GOPROXY=off \
    GOSUMDB=off \
    CGO_ENABLED=1 \
    GOCACHE=/tmp/orka-go-cache \
    GOTMPDIR=/tmp \
    GOMODCACHE=/opt/orka-go/mod \
    KUBEBUILDER_ASSETS=/usr/local/kubebuilder/bin

RUN /usr/local/go/bin/go version \
    && /usr/local/kubebuilder/bin/etcd --version \
    && /usr/local/kubebuilder/bin/kube-apiserver --version

USER 65532:65532
WORKDIR /workspace
