#!/usr/bin/env bash
set -Eeuo pipefail

cd "$(git rev-parse --show-toplevel)"
make_cmd=${MAKE:-make}
base=$(git merge-base "${1:-origin/main}" HEAD 2>/dev/null || git rev-parse HEAD)

changed=$({
  git diff --name-only "${base}"
  git ls-files --others --exclude-standard
} | sort -u)
present=$(while IFS= read -r file; do
  if [[ -f "${file}" ]]; then printf '%s\n' "${file}"; fi
done <<<"${changed}")

touches() {
  grep -Eq "$1" <<<"${changed}"
}

failed=()
run() {
  echo "==> $*" >&2
  "$@" || failed+=("$*")
}

if [[ -z "${changed}" ]]; then
  echo "No changes since ${base}." >&2
  exit 0
fi

run go test -count=1 ./hack/repocheck

while IFS= read -r script; do
  if [[ -n "${script}" ]]; then run bash -n "${script}"; fi
done < <(grep -E '\.sh$' <<<"${present}" || true)

if touches '^(api|config|cmd/build/helmify|manifest_staging)/|^pkg/storage/|zz_generated|_gen\.go$' ||
  git diff "${base}" -- '*.go' | grep '^[+-]\s*//\s*+kubebuilder' >/dev/null; then
  run "${make_cmd}" generate manifests
fi

if touches '\.go$|(^|/)go\.(mod|sum)$'; then
  run "${make_cmd}" lint-fix vet
  root_packages=()
  storage_packages=()
  while IFS= read -r dir; do
    case ${dir} in
    '' | test/e2e*) ;;
    pkg/storage | pkg/storage/*) storage_packages+=(".${dir#pkg/storage}") ;;
    *) if go list "./${dir}" >/dev/null 2>&1; then root_packages+=("./${dir}"); fi ;;
    esac
  done < <(grep -E '\.go$' <<<"${present}" | xargs -r -n1 dirname | sort -u)
  if ((${#root_packages[@]})); then run go test -timeout 20m "${root_packages[@]}"; fi
  if ((${#storage_packages[@]})); then run go -C pkg/storage test -timeout 20m "${storage_packages[@]}"; fi
fi

if touches '^cmd/cli/|^website/docs/reference/cli-commands\.md$'; then
  run "${make_cmd}" docs-cli-check
fi

if touches '^ui/'; then
  run bun --cwd=ui run lint
  run bun --cwd=ui run test
fi

if ((${#failed[@]})); then
  printf 'Failed: %s\n' "${failed[@]}" >&2
  exit 1
fi
