#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script="${root}/scripts/e2e-fetch-images.sh"
if [[ -z "${E2E_IMAGE_SUITE:-}" ]]; then
  for suite in standard gateway substrate approval; do
    E2E_IMAGE_SUITE="$suite" bash "${BASH_SOURCE[0]}"
  done
  exit 0
fi
case "${E2E_IMAGE_SUITE}" in
  standard) workflow="${root}/.github/workflows/test-e2e.yml" ;;
  gateway) workflow="${root}/.github/workflows/gateway-e2e.yml" ;;
  substrate) workflow="${root}/.github/workflows/agent-substrate-e2e.yml" ;;
  approval) workflow="${root}/.github/workflows/human-approval-v2-e2e.yml" ;;
  *) exit 2 ;;
esac
fixture_dir="$(mktemp -d)"
trap 'rm -rf -- "${fixture_dir:?}"' EXIT
fake_bin="${fixture_dir}/bin"
mkdir -p "${fake_bin}"
mapfile -t groups < <(bash "${root}/scripts/e2e-build-images.sh" groups)

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

if [[ "${E2E_IMAGE_SUITE}" != standard ]]; then
  grep -qxF "  E2E_IMAGE_SUITE: ${E2E_IMAGE_SUITE}" "${workflow}" || fail "the workflow selects the wrong image suite"
fi
workflow_groups="$(sed -n 's/^ *group: \[\(.*\)\]$/\1/p' "${workflow}" | tr -d ' ' | tr ',' '\n' | sort | tr '\n' ' ')"
script_groups="$(printf '%s\n' "${groups[@]}" | sort | tr '\n' ' ')"
[[ "${workflow_groups}" == "${script_groups}" ]] || fail "the workflow's build matrix (${workflow_groups}) differs from the script's groups (${script_groups})"
grep -qF 'name: Build images (${{ matrix.group }})' "${workflow}" || fail "the build job name is not the one the fetch script looks for"

cat > "${fake_bin}/gh" <<'FAKE'
#!/usr/bin/env bash
set -Eeuo pipefail
case "$1" in
  api)
    if [[ -f "${FAKE_GH_API_FAILS:-}" && -s "${FAKE_GH_API_FAILS}" ]]; then
      sed -i '1d' "${FAKE_GH_API_FAILS}"
      echo "HTTP 502" >&2
      exit 1
    fi
    expr=""
    while [[ $# -gt 0 ]]; do
      if [[ "$1" == --jq ]]; then expr="$2"; fi
      shift
    done
    jq -r "${expr}" "${FAKE_GH_JOBS}"
    ;;
  run)
    name="" dest=""
    while [[ $# -gt 0 ]]; do
      if [[ "$1" == --name ]]; then name="$2"; fi
      if [[ "$1" == --dir ]]; then dest="$2"; fi
      shift
    done
    group="${name#e2e-images-}"
    echo "download ${group}" >> "${FAKE_LOG}"
    if [[ -n "${FAKE_DOWNLOAD_HANG:-}" ]]; then
      echo "$$" >> "${FAKE_DOWNLOAD_HANG}"
      exec sleep 30
    fi
    if [[ "${FAKE_DOWNLOAD_FAIL:-}" == "${group}" ]]; then
      exit 1
    fi
    mkdir -p "${dest}"
    echo "${group}" > "${dest}/${group}.tar.zst"
    ;;
esac
FAKE
cat > "${fake_bin}/zstd" <<'FAKE'
#!/usr/bin/env bash
cat "$2"
FAKE
cat > "${fake_bin}/docker" <<'FAKE'
#!/usr/bin/env bash
set -Eeuo pipefail
payload="$(cat)"
echo "load ${payload}" >> "${FAKE_LOG}"
[[ "${FAKE_DOCKER_FAIL:-}" != "${payload}" ]]
FAKE
chmod +x "${fake_bin}"/*

export PATH="${fake_bin}:${PATH}"
export GITHUB_REPOSITORY=orka-agents/orka GITHUB_RUN_ID=1
export FAKE_LOG="${fixture_dir}/log" FAKE_GH_JOBS="${fixture_dir}/jobs.json"
export E2E_IMAGE_POLL_SECONDS=0 E2E_IMAGE_RETRY_SECONDS=0

run() {
  : > "${FAKE_LOG}"
  rm -rf -- "${fixture_dir:?}/dest"
  bash "${script}" "${fixture_dir}/dest" > "${fixture_dir}/out" 2>&1
}

jobs_with() {
  local state="$1" group status conclusion
  shift
  status=completed conclusion="${state}"
  if [[ "${state}" == queued || "${state}" == in_progress ]]; then
    status="${state}" conclusion=null
  fi
  for group in "$@"; do
    jq -n --arg name "Build images (${group})" --arg status "${status}" --arg conclusion "${conclusion}" \
      '{name: $name, status: $status, conclusion: (if $conclusion == "null" then null else $conclusion end)}'
  done | jq -s '{jobs: (. + [{name: "General (core)", status: "in_progress", conclusion: null}])}' > "${FAKE_GH_JOBS}"
}

jobs_with success "${groups[@]}"
run || fail "finished builds must be fetched and loaded: $(cat "${fixture_dir}/out")"
[[ "$(grep -c '^load ' "${FAKE_LOG}")" -eq "${#groups[@]}" ]] || fail "every archive must be loaded"
[[ "$(grep -c '^download ' "${FAKE_LOG}")" -eq "${#groups[@]}" ]] || fail "every archive must be downloaded once"

jobs_with failure "${groups[0]}"
if run; then fail "a failed build job must fail the fetch"; fi
jobs_with cancelled "${groups[0]}"
if run; then fail "a cancelled build job must fail the fetch"; fi

jobs_with in_progress "${groups[0]}"
if E2E_IMAGE_WAIT_SECONDS=1 E2E_IMAGE_POLL_SECONDS=1 run; then fail "builds that never finish must time out"; fi

jobs_with queued "${groups[0]}"
if E2E_IMAGE_WAIT_SECONDS=1 E2E_IMAGE_QUEUE_GRACE_SECONDS=1 E2E_IMAGE_POLL_SECONDS=1 run; then fail "builds that stay queued must hit the hard deadline"; fi

jobs_with success "${groups[@]}"
printf '1\n1\n' > "${fixture_dir}/api-fails"
FAKE_GH_API_FAILS="${fixture_dir}/api-fails" run || fail "transient API failures must be retried: $(cat "${fixture_dir}/out")"

jobs_with success "${groups[@]}"
if FAKE_DOWNLOAD_FAIL="${groups[0]}" run; then fail "a download that keeps failing must fail the fetch"; fi
[[ "$(grep -c "^download ${groups[0]}\$" "${FAKE_LOG}")" -eq 3 ]] || fail "a failing download must be tried three times"

if FAKE_DOCKER_FAIL="${groups[0]}" run; then fail "a failed docker load must fail the fetch"; fi

jobs_with success "${groups[@]}"
: > "${FAKE_LOG}"
rm -rf -- "${fixture_dir:?}/dest" "${fixture_dir:?}/hang-pids"
FAKE_DOWNLOAD_HANG="${fixture_dir}/hang-pids" bash "${script}" "${fixture_dir}/dest" > "${fixture_dir}/out" 2>&1 &
fetch_pid=$!
for _ in $(seq 1 50); do
  [[ -f "${fixture_dir}/hang-pids" && "$(wc -l < "${fixture_dir}/hang-pids")" -ge "${#groups[@]}" ]] && break
  sleep 0.2
done
[[ -s "${fixture_dir}/hang-pids" ]] || fail "the downloads never started"
kill -TERM "${fetch_pid}"
wait "${fetch_pid}" || true
sleep 1
while read -r pid; do
  if kill -0 "${pid}" 2>/dev/null; then
    kill "${pid}" 2>/dev/null || true
    fail "a stopped fetch must not leave downloads running"
  fi
done < "${fixture_dir}/hang-pids"

echo "ok"
