#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
repo="${work}/repo"
mkdir -p "${repo}/api" "${repo}/store/testdata/x" "${repo}/pkg/storage/wire"
cd "${repo}"
git init -q -b main
git config user.name test
git config user.email test@example.com
for file in api/a.go store/s.go store/testdata/x/t.go pkg/storage/wire/w.go; do echo 'package p' >"${file}"; done
mkdir -p store/assets e2e
touch store/assets/policy.yaml README.md
printf '//go:build e2e\n\npackage p\n' >e2e/e.go
printf 'module example.com/root\n\ngo 1.26\n' >go.mod
printf 'module example.com/root/pkg/storage\n\ngo 1.26\n' >pkg/storage/go.mod
git add -A
git commit -qm init
git checkout -q -b change

cat >"${work}/linter" <<'STUB'
#!/usr/bin/env bash
printf '%s|%s\n' "${PWD##*/}" "$*" >>"${LINT_LOG}"
exit "${LINT_EXIT:-0}"
STUB
chmod +x "${work}/linter"
export LINT_LOG="${work}/log"
mkdir "${work}/broken"
printf '#!/usr/bin/env bash\nexit 1\n' >"${work}/broken/go"
chmod +x "${work}/broken/go"

expect() {
  : >"${LINT_LOG}"
  bash "${root}/scripts/lint-changed.sh" "${work}/linter" "${@:2}" >/dev/null
  if [[ "$(<"${LINT_LOG}")" != "$1" ]]; then
    printf 'want:\n%s\ngot:\n%s\n' "$1" "$(<"${LINT_LOG}")" >&2
    exit 1
  fi
}

expect ''
echo change >>README.md
expect ''
echo '' >>api/a.go
git commit -qam 'first commit'
echo '' >>store/s.go
git commit -qam 'second commit'
expect 'repo|run ./api ./store'
echo 'package p' >api/new.go
echo '' >>store/testdata/x/t.go
echo '' >>pkg/storage/wire/w.go
expect $'repo|run --fix ./api ./store\nstorage|run --fix ./wire' --fix
if LINT_EXIT=1 bash "${root}/scripts/lint-changed.sh" "${work}/linter" >/dev/null; then
  echo 'ignored a lint failure' >&2
  exit 1
fi
echo 'package p' >root.go
echo 'package p' >pkg/storage/root.go
expect $'repo|run . ./api ./store\nstorage|run . ./wire'
rm root.go pkg/storage/root.go
git rm -q store/s.go
expect $'repo|run ./api\nstorage|run ./wire'
git reset -q --hard
git clean -qfd
if PATH="${work}/broken:${PATH}" bash "${root}/scripts/lint-changed.sh" "${work}/linter" >/dev/null 2>&1; then
  echo 'ignored a package listing failure' >&2
  exit 1
fi
git checkout -q main
git checkout -q -b assets
echo 'x: 1' >store/assets/policy.yaml
echo '' >>e2e/e.go
expect 'repo|run ./store'
git checkout -q -f main
git checkout -q -b rename
echo 'package p' >api/b.go
git add -A
git commit -qm 'second file'
git branch -f main
git mv api/b.go store/b.go
git commit -qm move
expect 'repo|run ./api ./store'
touch .golangci.yml
expect $'repo|run ./...\nstorage|run ./...'
printf 'lint changed tests passed\n'
