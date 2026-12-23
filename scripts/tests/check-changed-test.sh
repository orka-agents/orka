#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
repo="${work}/repo"
mkdir -p "${repo}" "${work}/bin"

git_cmd() {
  git -C "${repo}" -c user.name=test -c user.email=test@example.com -c commit.gpgsign=false "$@"
}

for tool in make go bun; do
  printf '#!/usr/bin/env bash\necho "%s $*" >>"%s/log"\n' "${tool}" "${work}" >"${work}/bin/${tool}"
done
chmod +x "${work}/bin/"*

expect() {
  local file=$1 content=$2 want
  shift 2
  mkdir -p "$(dirname "${repo}/${file}")"
  printf '%s\n' "${content}" >"${repo}/${file}"
  : >"${work}/log"
  (cd "${repo}" && MAKE='' PATH="${work}/bin:${PATH}" bash "${root}/scripts/check-changed.sh" base) >"${work}/out" 2>&1
  want="$(printf '%s\n' "$@")"
  if ! diff <(printf '%s\n' "${want}") <(grep -v '^go list ' "${work}/log") >&2; then
    printf 'FAIL: %s ran the commands above marked ">", want "<"\n' "${file}" >&2
    exit 1
  fi
  git_cmd reset -q --hard base
  git_cmd clean -fdq
}

git_cmd init -q
mkdir "${repo}/ui"
touch "${repo}/ui/keep"
git_cmd add -A
git_cmd commit -q -m base
git_cmd branch base

repocheck='go test -count=1 ./hack/repocheck'
expect README.md text "${repocheck}"
expect internal/tools/a.go 'package tools' 'make lint-fix vet' 'go test -timeout 20m ./internal/tools' "${repocheck}"
expect api/v1alpha1/task_types.go 'package v1alpha1' \
  'make generate manifests' 'make lint-fix vet' 'go test -timeout 20m ./api/v1alpha1' "${repocheck}"
expect config/rbac/x.yaml 'a: b' 'make generate manifests' "${repocheck}"
expect pkg/storage/v1/provider.go 'package storage' \
  'make generate manifests' 'make lint-fix vet' 'go -C pkg/storage test -timeout 20m ./v1' "${repocheck}"
expect cmd/cli/x.go 'package main' \
  'make lint-fix vet' 'go test -timeout 20m ./cmd/cli' 'make docs-cli-check' "${repocheck}"
expect ui/src/x.ts 'export {}' 'bun run lint' 'bun run test' "${repocheck}"

if printf 'if\n' >"${repo}/broken.sh" && (cd "${repo}" && PATH="${work}/bin:${PATH}" bash "${root}/scripts/check-changed.sh" base) >/dev/null 2>&1; then
  echo 'FAIL: accepted a shell syntax error' >&2
  exit 1
fi

echo "check-changed tests passed"
