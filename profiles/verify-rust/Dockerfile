# syntax=docker/dockerfile:1.7.1@sha256:a57df69d0ea827fb7266491f2813635de6f17269be881f696fbfdf2d83dda33e

FROM debian:trixie-slim@sha256:020c0d20b9880058cbe785a9db107156c3c75c2ac944a6aa7ab59f2add76a7bd

ARG TARGETARCH
ARG RUST_VERSION=1.99.1
ARG RUST_RELEASE_DATE=2026-10-15
ARG RUST_SHA256_AMD64=aded4e6c1d580415e7b594a3080d8e23e9cbe06f159f97e300aa6875211f71bf
ARG RUST_SHA256_ARM64=703b190f0d723ae68985797f3bb5f62f01b1723f138464c6f30f32b766eb0abf

ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        clang \
        curl \
        gcc \
        git \
        libc6-dev \
        make \
        pkg-config \
    && case "${TARGETARCH}" in \
        amd64) \
            rust_triple="x86_64-unknown-linux-gnu" ; \
            rust_sha="${RUST_SHA256_AMD64}" ;; \
        arm64) \
            rust_triple="aarch64-unknown-linux-gnu" ; \
            rust_sha="${RUST_SHA256_ARM64}" ;; \
        *) echo "unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
    && curl -fsSL --connect-timeout 30 --max-time 600 --retry 3 --retry-all-errors \
        -o /tmp/rust.tgz "https://static.rust-lang.org/dist/${RUST_RELEASE_DATE}/rust-${RUST_VERSION}-${rust_triple}.tar.gz" \
    && echo "${rust_sha}  /tmp/rust.tgz" | sha256sum -c - \
    && mkdir -p /tmp/rust-extract \
    && tar -C /tmp/rust-extract --strip-components=1 -xzf /tmp/rust.tgz \
    && /tmp/rust-extract/install.sh --prefix=/usr/local --without=rust-docs \
    && rm -rf /tmp/rust.tgz /tmp/rust-extract \
    && apt-get purge -y --auto-remove curl \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /opt/orka-rust/cargo /opt/orka-rust/target \
    && chmod 0777 /opt/orka-rust /opt/orka-rust/cargo /opt/orka-rust/target

ENV PATH=/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    CARGO_NET_OFFLINE=true \
    CARGO_HOME=/opt/orka-rust/cargo \
    CARGO_TARGET_DIR=/tmp/orka-cargo-target

RUN /usr/local/bin/rustc --version && /usr/local/bin/cargo --version

USER 65532:65532
WORKDIR /workspace
