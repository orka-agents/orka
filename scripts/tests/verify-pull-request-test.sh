#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
repo="$(mktemp -d)"
trap 'rm -rf "${repo}"' EXIT

git_cmd() {
  git -C "${repo}" -c user.name=test -c user.email=test@example.com -c commit.gpgsign=false "$@"
}

write() {
  mkdir -p "$(dirname "${repo}/$1")"
  printf '%s\n' "$2" >"${repo}/$1"
}

expect() {
  local want=$1 text=$2 status=0 out
  out="$(cd "${repo}" && bash "${root}/scripts/verify-pull-request.sh" base 2>&1)" || status=$?
  if [[ ${status} -ne ${want} || "${out}" != *"${text}"* ]]; then
    printf 'FAIL: exit %s, want %s with "%s"\n%s\n' "${status}" "${want}" "${text}" "${out}" >&2
    exit 1
  fi
  git_cmd reset -q --hard base
}

git_cmd init -q
write deploy/orka.yaml old
write charts/orka/Chart.yaml old
write manifest_staging/deploy/orka.yaml new
write manifest_staging/charts/orka/Chart.yaml new
git_cmd add -A
git_cmd commit -q -m base
git_cmd branch base

git_cmd commit -q --allow-empty -s -m signed
expect 0 ''

git_cmd commit -q --allow-empty -m unsigned
expect 1 '"unsigned" has no Signed-off-by line'

write deploy/orka.yaml edited
git_cmd commit -q -s -a -m 'edit snapshot'
expect 1 'deploy/orka.yaml is a release snapshot'

write charts/orka/values.yaml added
git_cmd add -A
git_cmd commit -q -s -m 'add to snapshot'
expect 1 'charts/orka/values.yaml is a release snapshot'

write deploy/orka.yaml new
write charts/orka/Chart.yaml new
git_cmd commit -q -s -a -m 'promote snapshot'
expect 0 ''

echo "verify-pull-request tests passed"
