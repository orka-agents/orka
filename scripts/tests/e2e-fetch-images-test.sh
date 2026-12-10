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
    line="$(head -n 1 "${FAKE_GH_SEQUENCE}")"
    if [[ "$(wc -l < "${FAKE_GH_SEQUENCE}")" -gt 1 ]]; then
      sed -i '1d' "${FAKE_GH_SEQUENCE}"
    fi
    echo "${line}"
    ;;
  run)
    dest=""
    while [[ $# -gt 0 ]]; do
      if [[ "$1" == --dir ]]; then dest="$2"; fi
      shift
    done
    echo "download" >> "${FAKE_LOG}"
    for group in ${FAKE_GROUPS}; do
      mkdir -p "${dest}/e2e-images-${group}"
      echo "${group}" > "${dest}/e2e-images-${group}/${group}.tar.zst"
    done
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
export FAKE_GROUPS="${groups[*]}" FAKE_LOG="${fixture_dir}/log" FAKE_GH_SEQUENCE="${fixture_dir}/sequence"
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

all="${#groups[@]} 0"

printf '0 0\n%s\n' "${all}" > "${FAKE_GH_SEQUENCE}"
run || fail "a run whose builds finish after one poll must succeed: $(cat "${fixture_dir}/out")"
[[ "$(grep -c '^load ' "${FAKE_LOG}")" -eq "${#groups[@]}" ]] || fail "every archive must be loaded"
[[ "$(grep -c '^download' "${FAKE_LOG}")" -eq 1 ]] || fail "the archives must be downloaded once"

printf '1 1\n' > "${FAKE_GH_SEQUENCE}"
if run; then fail "a failed build job must fail the fetch"; fi
grep -q '^download' "${FAKE_LOG}" && fail "nothing may be downloaded after a build failure"

printf '0 0\n' > "${FAKE_GH_SEQUENCE}"
if E2E_IMAGE_WAIT_SECONDS=1 E2E_IMAGE_POLL_SECONDS=1 run; then fail "builds that never finish must time out"; fi

printf '%s\n' "${all}" > "${FAKE_GH_SEQUENCE}"
if FAKE_DOCKER_FAIL="${groups[0]}" run; then fail "a failed docker load must fail the fetch"; fi

echo "ok"
