#!/usr/bin/env bash
set -euo pipefail

linter="${1:?usage: $0 GOLANGCI_LINT [run flags...]}"
shift
cd "$(git rev-parse --show-toplevel)"
base="$(git merge-base HEAD origin/main 2>/dev/null || git merge-base HEAD main)"
changed="$(git diff --name-only "${base}"; git ls-files --others --exclude-standard)"

lint_module() {
  local module="$1" files dir packages=()
  shift
  files="$(awk -v module="${module}" '
    $0 == ".golangci.yml" { print "go.mod"; next }
    module != "." && index($0, module "/") == 1 { print substr($0, length(module) + 2) }
    module == "." && index($0, "pkg/storage/") != 1 { print }' <<<"${changed}")"
  if grep -qxE 'go\.(mod|sum)' <<<"${files}"; then
    packages=(./...)
  else
    while IFS= read -r dir; do
      if compgen -G "${module}/${dir}/*.go" >/dev/null; then packages+=("./${dir}"); fi
    done < <(sed -n '/testdata\//d; s|^[^/]*\.go$|.|p; s|/[^/]*\.go$||p' <<<"${files}" | sort -u)
  fi
  if [[ "${#packages[@]}" -eq 0 ]]; then return; fi
  echo "linting in ${module}: ${packages[*]}"
  (cd "${module}" && "${linter}" run "$@" "${packages[@]}")
}

lint_module . "$@"
lint_module pkg/storage "$@"
