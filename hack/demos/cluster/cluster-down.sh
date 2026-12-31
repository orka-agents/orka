#!/usr/bin/env bash

set -Eeuo pipefail

cluster_name="${ORKA_DEMO_CLUSTER:-orka-demo}"
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd "${script_dir}/../../.." && pwd)"
# shellcheck source=scripts/lib/kind-local-registry.sh
. "${repo_root}/scripts/lib/kind-local-registry.sh"

listed=0
kind_clusters="$(kind get clusters)" || listed=$?
if [[ "${listed}" -ne 0 ]]; then
  printf '==> cannot list kind clusters; %s may still exist\n' "${cluster_name}" >&2
elif grep -Fxq -- "${cluster_name}" <<<"${kind_clusters}"; then
  printf '==> Deleting kind cluster %s\n' "${cluster_name}" >&2
  kind delete cluster --name "${cluster_name}"
else
  printf '==> kind cluster %s not found; nothing to do\n' "${cluster_name}" >&2
fi

orka_kind_registry_stop "${cluster_name}"
exit "${listed}"
