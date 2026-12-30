#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=scripts/lib/kind-local-registry.sh
. "${root}/scripts/lib/kind-local-registry.sh"

work="$(mktemp -d)"
trap 'rm -rf -- "${work}"' EXIT
unset KIND
nodes_mode=ok
exec_mode=ok

docker() {
  case "$1" in
    run) ;;
    port) printf '127.0.0.1:5001\n' ;;
    exec)
      [[ "${exec_mode}" == ok ]] || return 1
      if [[ "$2" == -i ]]; then
        cat >"${work}/hosts-$3"
      fi
      ;;
    *) return 1 ;;
  esac
}
curl() { :; }
kind() {
  [[ "$*" == 'get nodes --name sample' && "${nodes_mode}" == ok ]] || return 1
  printf 'sample-control-plane\nsample-worker\n'
}

orka_kind_registry_start sample owner
for node in sample-control-plane sample-worker; do
  grep -Fxq '[host."http://sample-orka-registry:5000"]' "${work}/hosts-${node}"
done

nodes_mode=error
if orka_kind_registry_start sample owner 2>"${work}/error"; then
  echo 'registry startup passed without listing the cluster nodes' >&2
  exit 1
fi
grep -Fq 'could not list the nodes of Kind cluster sample' "${work}/error"

nodes_mode=ok
exec_mode=error
if orka_kind_registry_start sample owner; then
  echo 'registry startup passed without configuring the cluster nodes' >&2
  exit 1
fi

printf '%s\n' 'ok - Kind registry startup fails when a node cannot be configured'
