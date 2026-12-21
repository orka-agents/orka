#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
dest="${1:?usage: $0 DEST_DIR}"
repo="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
run_id="${GITHUB_RUN_ID:?GITHUB_RUN_ID is required}"
wait_seconds="${E2E_IMAGE_WAIT_SECONDS:-1320}"
poll_seconds="${E2E_IMAGE_POLL_SECONDS:-10}"
retry_seconds="${E2E_IMAGE_RETRY_SECONDS:-5}"
queue_grace_seconds="${E2E_IMAGE_QUEUE_GRACE_SECONDS:-600}"
all_groups="$(bash "${root}/scripts/e2e-build-images.sh" groups)"
expected="$(wc -l <<<"${all_groups}")"

fetch_group() {
  local group="$1" attempt
  for attempt in 1 2 3; do
    rm -rf -- "${dest:?}/${group}"
    if timeout 600 gh run download "${run_id}" --repo "${repo}" --name "e2e-images-${group}" --dir "${dest}/${group}" \
      && zstd -dc "${dest}/${group}/${group}.tar.zst" | docker load >/dev/null; then
      rm -f -- "${dest}/${group}/${group}.tar.zst"
      echo "loaded the ${group} images"
      return 0
    fi
    echo "attempt ${attempt} to fetch the ${group} images failed" >&2
    sleep "${retry_seconds}"
  done
  return 1
}

mkdir -p "${dest}"
declare -A started=()
pids=()
# shellcheck disable=SC2317
stop_children() {
  local pid
  for pid in "${pids[@]}"; do
    pkill -TERM -P "${pid}" 2>/dev/null || true
    kill "${pid}" 2>/dev/null || true
  done
}
trap 'stop_children; exit 143' TERM INT
status=0
failures=0
begin="${SECONDS}"
start="${begin}"
while [[ "${#started[@]}" -lt "${expected}" ]]; do
  if lines="$(gh api "repos/${repo}/actions/runs/${run_id}/jobs?per_page=100" --jq '
    .jobs[] | select(.name | startswith("Build images ("))
    | "\(if .status == "completed" then .conclusion else .status end) \(.name | sub("^Build images \\("; "") | sub("\\)$"; ""))"
  ' 2>&1)"; then
    failures=0
    while read -r state group; do
      [[ " ${all_groups//$'\n'/ } " == *" ${group:-} "* ]] || continue
      case "${state}" in
        success)
          if [[ -z "${started[${group}]:-}" ]]; then
            started["${group}"]=1
            fetch_group "${group}" &
            pids+=($!)
          fi
          ;;
        queued | pending | waiting)
          start="${SECONDS}"
          ;;
        in_progress) ;;
        *)
          echo "::error::the ${group} image build ended as ${state}" >&2
          status=1
          break 2
          ;;
      esac
    done <<<"${lines}"
  else
    failures=$((failures + 1))
    echo "listing the build jobs failed (${failures}): ${lines}" >&2
    if [[ "${failures}" -ge 30 ]]; then
      status=1
      break
    fi
  fi
  if [[ "${#started[@]}" -lt "${expected}" ]]; then
    if (( SECONDS - start > wait_seconds || SECONDS - begin > wait_seconds + queue_grace_seconds )); then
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
