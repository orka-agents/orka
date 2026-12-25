#!/usr/bin/env bash
set -euo pipefail

linter="${1:?usage: $0 GOLANGCI_LINT [run flags...]}"
shift
cd "$(git rev-parse --show-toplevel)"
base="$(git merge-base HEAD origin/main 2>/dev/null || git merge-base HEAD main)"
changed="$(git diff --name-only --no-renames "${base}"; git ls-files --others --exclude-standard)"

owning_packages() {
  local file dir candidates=()
  while IFS= read -r file; do
    if [[ "/${file}" == */testdata/* || "${file}" != */* && "${file}" != *.go ]]; then continue; fi
    dir="$(dirname "${file}")"
    while [[ "${dir}" != . ]] && ! compgen -G "$1/${dir}/*.go" >/dev/null; do dir="$(dirname "${dir}")"; done
    if compgen -G "$1/${dir}/*.go" >/dev/null; then candidates+=("./${dir}"); fi
  done
  if [[ "${#candidates[@]}" -eq 0 ]]; then return; fi
  go -C "$1" list -e -f '{{if or .GoFiles .CgoFiles .TestGoFiles .XTestGoFiles .InvalidGoFiles}}{{.Dir}}{{end}}' "${candidates[@]}" \
    | sed "s|^$(cd "$1" && pwd -P)|.|" | sort -u
}

lint_module() {
  local module="$1" files owners dir packages=()
  shift
  files="$(awk -v module="${module}" '
    $0 == ".golangci.yml" { print "go.mod"; next }
    module != "." && index($0, module "/") == 1 { print substr($0, length(module) + 2) }
    module == "." && index($0, "pkg/storage/") != 1 { print }' <<<"${changed}")"
  if grep -qxE 'go\.(mod|sum)' <<<"${files}"; then
    packages=(./...)
  else
    owners="$(owning_packages "${module}" <<<"${files}")"
    while IFS= read -r dir; do
      if [[ -n "${dir}" ]]; then packages+=("${dir}"); fi
    done <<<"${owners}"
  fi
  if [[ "${#packages[@]}" -eq 0 ]]; then return; fi
  echo "linting in ${module}: ${packages[*]}"
  (cd "${module}" && "${linter}" run "$@" "${packages[@]}")
}

lint_module . "$@"
lint_module pkg/storage "$@"
