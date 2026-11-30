#!/usr/bin/env bash
set -Eeuo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
readonly module=github.com/microsoft/agent-host-protocol/clients/go
readonly repository=https://github.com/microsoft/agent-host-protocol.git
readonly output=internal/ahphost/versions_generated.go
readonly go_types=clients/go/ahptypes/actions.generated.go

cd "${root_dir}"
version="$(go list -m -f '{{.Version}}' "${module}")"
go mod download "${module}@${version}"
module_dir="$(go list -m -f '{{.Dir}}' "${module}")"

src="$(mktemp -d)"
trap 'rm -rf "${src}"' EXIT
git -c advice.detachedHead=false clone --quiet --depth 1 --filter=blob:none --no-checkout \
  --branch "clients/go/${version}" "${repository}" "${src}"
git -C "${src}" sparse-checkout set --no-cone \
  /types/version/registry.ts /types/action-origin.generated.ts "/${go_types}"
git -C "${src}" -c advice.detachedHead=false checkout --quiet

if ! cmp -s "${src}/${go_types}" "${module_dir}/${go_types#clients/go/}"; then
  printf 'clients/go/%s in %s does not match the %s module in go.sum\n' "${version}" "${repository}" "${module}" >&2
  exit 1
fi

go run ./hack/ahpversions -src "${src}" -out "${output}"
