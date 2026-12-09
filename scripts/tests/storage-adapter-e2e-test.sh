#!/usr/bin/env bash
set -Eeuo pipefail

if [[ "${BASH_VERSINFO[0]}" -lt 4 ]]; then
  echo "error: this test suite requires bash >= 4; found ${BASH_VERSION}" >&2
  exit 1
fi

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script="${root}/scripts/storage-adapter-e2e.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/storage-adapter-e2e-test.XXXXXX")"
trap 'rm -rf -- "${test_root}"' EXIT

fail() {
  echo "$*" >&2
  exit 1
}

stub_bin="${test_root}/bin"
mkdir -p "${stub_bin}"
for command in curl docker go helm jq make openssl; do
  printf '#!/usr/bin/env bash\nexit 0\n' >"${stub_bin}/${command}"
  chmod +x "${stub_bin}/${command}"
done

cat >"${stub_bin}/kind" <<'EOF_KIND'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${STUB_KIND_LOG}"
exit 0
EOF_KIND
chmod +x "${stub_bin}/kind"

cat >"${stub_bin}/kubectl" <<'EOF_KUBECTL'
#!/usr/bin/env bash
printf '%s|KUBECONFIG=%s\n' "$*" "${KUBECONFIG:-}" >>"${STUB_KUBECTL_LOG}"
case "$*" in
  "config current-context") echo "${STUB_CONTEXT}"; exit 0 ;;
esac
[[ "${STUB_KUBECTL_FAILS:-0}" != 1 ]] || exit 1
exit 0
EOF_KUBECTL
chmod +x "${stub_bin}/kubectl"

cat >"${test_root}/kindctl" <<'EOF_KINDCTL'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${STUB_KINDCTL_LOG}"
case "$1" in
  create)
    [[ "${STUB_CREATE_FAILS:-0}" != 1 ]] || { echo "cluster already exists: stub" >&2; exit 1; }
    ;;
  path)
    [[ "${STUB_PATH_FAILS:-0}" != 1 ]] || exit 1
    echo "${STUB_SCOPED_KUBECONFIG}"
    ;;
esac
exit 0
EOF_KINDCTL
chmod +x "${test_root}/kindctl"

run_script() {
  : >"${STUB_KUBECTL_LOG}"
  : >"${STUB_KINDCTL_LOG}"
  : >"${STUB_KIND_LOG}"
  (
    cd "${root}"
    PATH="${stub_bin}:${PATH}" \
      TMPDIR="${test_root}" \
      STORAGE_E2E_KINDCTL_BIN="${test_root}/kindctl" \
      STORAGE_E2E_KIND_TAG=storage-adapter-e2e-test \
      ORKA_IMAGE=orka-test:controller \
      ADAPTER_IMAGE=orka-test:adapter \
      STORAGE_E2E_CLEANUP_REPORT_DIR="${test_root}/cleanup-report" \
      bash "${script}"
  ) >"${test_root}/out.log" 2>&1
}

export STUB_KUBECTL_LOG="${test_root}/kubectl.log"
export STUB_KINDCTL_LOG="${test_root}/kindctl.log"
export STUB_KIND_LOG="${test_root}/kind.log"
export STUB_SCOPED_KUBECONFIG="${test_root}/scoped-kubeconfig"

export STUB_CREATE_FAILS=1 STUB_PATH_FAILS=0
if run_script; then fail "script succeeded although kindctl create failed"; fi
if grep -q '^delete' "${STUB_KINDCTL_LOG}"; then
  fail "script deleted a cluster it failed to create: $(cat "${STUB_KINDCTL_LOG}")"
fi
[[ ! -s "${STUB_KUBECTL_LOG}" ]] || fail "kubectl ran before a scoped kubeconfig existed after a failed create: $(cat "${STUB_KUBECTL_LOG}")"

export STUB_CREATE_FAILS=0 STUB_PATH_FAILS=1
if run_script; then fail "script succeeded although kindctl path failed"; fi
grep -q '^delete --tag storage-adapter-e2e-test$' "${STUB_KINDCTL_LOG}" || fail "script did not delete the cluster it created when kindctl path failed"
[[ ! -s "${STUB_KUBECTL_LOG}" ]] || fail "kubectl ran before a scoped kubeconfig existed after a failed path: $(cat "${STUB_KUBECTL_LOG}")"

export STUB_CREATE_FAILS=0 STUB_PATH_FAILS=0 STUB_CONTEXT=not-a-kind-context
if run_script; then fail "script succeeded against a non-kind context"; fi
grep -q '^delete --tag storage-adapter-e2e-test$' "${STUB_KINDCTL_LOG}" || fail "script did not delete its cluster after a rejected context"
if grep -v '^config current-context|' "${STUB_KUBECTL_LOG}"; then
  fail "kubectl read a cluster whose context the script rejected: $(cat "${STUB_KUBECTL_LOG}")"
fi
if grep -q 'not-a-kind-context' "${STUB_KIND_LOG}"; then
  fail "kind acted on a cluster whose context the script rejected: $(cat "${STUB_KIND_LOG}")"
fi

export STUB_CONTEXT=kind-storage-adapter-e2e-test STUB_KUBECTL_FAILS=1
if run_script; then fail "script succeeded although kubectl failed"; fi
grep -q '^delete --tag storage-adapter-e2e-test$' "${STUB_KINDCTL_LOG}" || fail "script did not delete its cluster after a later failure"
grep -q "^get pods -A -o wide|KUBECONFIG=${STUB_SCOPED_KUBECONFIG}\$" "${STUB_KUBECTL_LOG}" || fail "diagnostics did not run against the scoped kubeconfig: $(cat "${STUB_KUBECTL_LOG}")"
grep -q '^delete cluster --name storage-adapter-e2e-test$' "${STUB_KIND_LOG}" || fail "cleanup did not verify the validated kind cluster: $(cat "${STUB_KIND_LOG}")"

. "${root}/scripts/lib/image-reference.sh"

expect_image_reference() {
  local reference="$1" repository="$2" tag="$3" digest="$4"
  split_image_reference "${reference}"
  [[ "${image_repository}|${image_tag_value}|${image_digest}" == "${repository}|${tag}|${digest}" ]] ||
    fail "split_image_reference ${reference} = ${image_repository}|${image_tag_value}|${image_digest}, want ${repository}|${tag}|${digest}"
}

expect_image_reference orka/controller:e2e orka/controller e2e ""
expect_image_reference localhost:5000/orka/controller:e2e localhost:5000/orka/controller e2e ""
expect_image_reference localhost:5000/orka/controller localhost:5000/orka/controller latest ""
expect_image_reference orka/controller orka/controller latest ""
expect_image_reference localhost:5000/orka/controller@sha256:abc localhost:5000/orka/controller "" sha256:abc

echo "storage adapter E2E script tests passed"
