#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
dest="${1:?usage: $0 DEST_DIR}"
repo="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
run_id="${GITHUB_RUN_ID:?GITHUB_RUN_ID is required}"
wait_seconds="${E2E_IMAGE_WAIT_SECONDS:-1500}"
poll_seconds="${E2E_IMAGE_POLL_SECONDS:-5}"
expected="$(bash "${root}/scripts/e2e-build-images.sh" groups | wc -l)"

start="${SECONDS}"
while :; do
  summary="$(gh api "repos/${repo}/actions/runs/${run_id}/jobs?per_page=100" --jq '
    [.jobs[] | select(.name | startswith("Build images"))]
    | "\(map(select(.status == "completed" and .conclusion == "success")) | length) \(map(select(.status == "completed" and .conclusion != "success")) | length)"
  ' 2>/dev/null || true)"
  if [[ "${summary}" =~ ^([0-9]+)\ ([0-9]+)$ ]]; then
    ok="${BASH_REMATCH[1]}"
    bad="${BASH_REMATCH[2]}"
    if [[ "${bad}" -gt 0 ]]; then
      echo "::error::${bad} image build job(s) did not succeed" >&2
      exit 1
    fi
    if [[ "${ok}" -ge "${expected}" ]]; then
      break
    fi
  fi
  if (( SECONDS - start > wait_seconds )); then
    echo "::error::the image build jobs did not finish within ${wait_seconds}s" >&2
    exit 1
  fi
  sleep "${poll_seconds}"
done
echo "image builds finished after $((SECONDS - start))s"

mkdir -p "${dest}"
gh run download "${run_id}" --repo "${repo}" --pattern 'e2e-images-*' --dir "${dest}"

pids=()
status=0
for archive in "${dest}"/*/*.tar.zst; do
  (zstd -dc "${archive}" | docker load >/dev/null) &
  pids+=($!)
done
[[ "${#pids[@]}" -eq "${expected}" ]] || { echo "::error::found ${#pids[@]} image archives, want ${expected}" >&2; status=1; }
for pid in "${pids[@]}"; do
  wait "${pid}" || status=1
done
exit "${status}"
