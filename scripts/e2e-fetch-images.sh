#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
dest="${1:?usage: $0 DEST_DIR}"
repo="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
run_id="${GITHUB_RUN_ID:?GITHUB_RUN_ID is required}"
wait_seconds="${E2E_IMAGE_WAIT_SECONDS:-1500}"
poll_seconds="${E2E_IMAGE_POLL_SECONDS:-5}"
expected="$(bash "${root}/scripts/e2e-build-images.sh" groups | wc -l)"

fetch_group() {
  local group="$1"
  gh run download "${run_id}" --repo "${repo}" --name "e2e-images-${group}" --dir "${dest}/${group}"
  zstd -dc "${dest}/${group}/${group}.tar.zst" | docker load >/dev/null
  echo "loaded the ${group} images"
}

mkdir -p "${dest}"
declare -A started=()
pids=()
status=0
start="${SECONDS}"
while [[ "${#started[@]}" -lt "${expected}" ]]; do
  if lines="$(gh api "repos/${repo}/actions/runs/${run_id}/jobs?per_page=100" --jq '
    .jobs[] | select(.name | startswith("Build images (")) | select(.status == "completed")
    | "\(.conclusion) \(.name | sub("^Build images \\("; "") | sub("\\)$"; ""))"
  ' 2>/dev/null)"; then
    while read -r conclusion group; do
      [[ -n "${group:-}" ]] || continue
      if [[ "${conclusion}" != success ]]; then
        echo "::error::the ${group} image build ended as ${conclusion}" >&2
        status=1
        break 2
      fi
      if [[ -z "${started[${group}]:-}" ]]; then
        started["${group}"]=1
        fetch_group "${group}" &
        pids+=($!)
      fi
    done <<<"${lines}"
  fi
  if [[ "${#started[@]}" -lt "${expected}" ]]; then
    if (( SECONDS - start > wait_seconds )); then
      echo "::error::the image build jobs did not finish within ${wait_seconds}s" >&2
      status=1
      break
    fi
    sleep "${poll_seconds}"
  fi
done

for pid in "${pids[@]}"; do
  wait "${pid}" || status=1
done
exit "${status}"
