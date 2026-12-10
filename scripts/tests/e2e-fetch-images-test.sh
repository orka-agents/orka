#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script="${root}/scripts/e2e-fetch-images.sh"
fixture_dir="$(mktemp -d)"
trap 'rm -rf -- "${fixture_dir:?}"' EXIT
fake_bin="${fixture_dir}/bin"
mkdir -p "${fake_bin}"
mapfile -t groups < <(bash "${root}/scripts/e2e-build-images.sh" groups)

cat > "${fake_bin}/gh" <<'FAKE'
#!/usr/bin/env bash
set -Eeuo pipefail
case "$1" in
  api)
    cat "${FAKE_GH_JOBS}"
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
export FAKE_LOG="${fixture_dir}/log" FAKE_GH_JOBS="${fixture_dir}/jobs"
export E2E_IMAGE_POLL_SECONDS=0

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

run() {
  : > "${FAKE_LOG}"
  rm -rf -- "${fixture_dir:?}/dest"
  bash "${script}" "${fixture_dir}/dest" > "${fixture_dir}/out" 2>&1
}

jobs_with() {
  local conclusion="$1" group
  shift
  : > "${FAKE_GH_JOBS}"
  for group in "$@"; do
    echo "${conclusion} ${group}" >> "${FAKE_GH_JOBS}"
  done
}

jobs_with success "${groups[@]}"
run || fail "finished builds must be fetched and loaded: $(cat "${fixture_dir}/out")"
[[ "$(grep -c '^load ' "${FAKE_LOG}")" -eq "${#groups[@]}" ]] || fail "every archive must be loaded"
[[ "$(grep -c '^download ' "${FAKE_LOG}")" -eq "${#groups[@]}" ]] || fail "every archive must be downloaded once"

jobs_with success "${groups[@]:1}"
echo "failure ${groups[0]}" >> "${FAKE_GH_JOBS}"
if run; then fail "a failed build job must fail the fetch"; fi
grep -q "^download ${groups[0]}\$" "${FAKE_LOG}" && fail "a failed build must not be downloaded"

jobs_with success "${groups[0]}"
if E2E_IMAGE_WAIT_SECONDS=1 E2E_IMAGE_POLL_SECONDS=1 run; then fail "builds that never finish must time out"; fi
grep -q "^download ${groups[0]}\$" "${FAKE_LOG}" || fail "a finished build is fetched while others are pending"

jobs_with success "${groups[@]}"
if FAKE_DOCKER_FAIL="${groups[0]}" run; then fail "a failed docker load must fail the fetch"; fi

echo "ok"
