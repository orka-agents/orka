#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

usage() {
  echo "usage: $0 seed DIR | export DIR" >&2
  exit 2
}

[[ $# -eq 2 ]] || usage
mode="$1"
dir="$2"
archive="${dir}/go-build.tar"

base="$(sed -n 's/^FROM .*\(docker\.io\/library\/golang:[^ ]*\) AS builder$/\1/p' "${root}/Dockerfile")"
[[ "${base}" == *@sha256:* ]] || {
  echo "the Dockerfile has no digest-pinned golang builder stage" >&2
  exit 1
}

case "${mode}" in
  seed)
    if [[ ! -s "${archive}" ]]; then
      echo "no image Go build cache at ${archive}; the images compile from scratch"
      exit 0
    fi
    docker build --progress=plain --build-arg "RUN_ID=$(date +%s%N)" --output type=cacheonly -f - "${dir}" <<DOCKERFILE
FROM ${base}
ARG RUN_ID
RUN --mount=type=bind,target=/seed --mount=type=cache,target=/root/.cache/go-build \
    echo "seed \${RUN_ID}" && tar -xf /seed/go-build.tar -C /root/.cache/go-build && du -sh /root/.cache/go-build
DOCKERFILE
    ;;
  export)
    mkdir -p "${dir}"
    docker build --progress=plain --build-arg "RUN_ID=$(date +%s%N)" --output "type=local,dest=${dir}" -f - "$(mktemp -d)" <<DOCKERFILE
FROM ${base} AS pack
ARG RUN_ID
RUN --mount=type=cache,target=/root/.cache/go-build \
    echo "export \${RUN_ID}" && du -sh /root/.cache/go-build && tar -cf /go-build.tar -C /root/.cache/go-build .
FROM scratch
COPY --from=pack /go-build.tar /go-build.tar
DOCKERFILE
    ls -lh "${archive}"
    if (($(stat -c %s "${archive}") < 50000000)); then
      echo "the exported Go build cache is almost empty" >&2
      exit 1
    fi
    ;;
  *)
    usage
    ;;
esac
