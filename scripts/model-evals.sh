#!/usr/bin/env bash

set -Eeuo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd "${script_dir}/.." && pwd)"

vekil_version="${ORKA_EVAL_VEKIL_VERSION:-v0.17.0}"
vekil_sha256_amd64="${ORKA_EVAL_VEKIL_SHA256_AMD64:-5499945b64c79130c7ba7d43f3a50807b679b8fc2dc2ceef7c4b0d9f131e0002}"
vekil_sha256_arm64="${ORKA_EVAL_VEKIL_SHA256_ARM64:-d2bb85aedbdb0f9fb46ea9e4e42da35df8e36a3a29221e2cdba2bff9055a15f7}"
vekil_port="${ORKA_EVAL_VEKIL_PORT:-}"
foundry_base_url="${AZURE_FOUNDRY_BASE_URL:?AZURE_FOUNDRY_BASE_URL must be set}"
eval_model="${ORKA_EVAL_MODEL:-gpt-5.4-mini}"
eval_suite="${ORKA_EVAL_SUITE:-all}"
eval_trials="${ORKA_EVAL_TRIALS:-3}"
eval_min_pass_rate="${ORKA_EVAL_MIN_PASS_RATE:-0}"
eval_timeout="${ORKA_EVAL_TIMEOUT:-90s}"
eval_go_timeout="${ORKA_EVAL_GO_TIMEOUT:-35m}"
out_dir="${ORKA_EVAL_OUTPUT_DIR:-${RUNNER_TEMP:-${TMPDIR:-/tmp}}/orka-model-evals}"

mkdir -p "${out_dir}"
work_dir="$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/orka-model-evals-run.XXXXXX")"
vekil_pid=""

cleanup() {
  if [[ -n "${vekil_pid}" ]]; then
    kill "${vekil_pid}" 2>/dev/null || true
    wait "${vekil_pid}" 2>/dev/null || true
  fi
  rm -rf "${work_dir}"
}
trap cleanup EXIT

arch="$(uname -m)"
case "${arch}" in
  x86_64|amd64)
    vekil_asset="vekil-linux-amd64"
    vekil_expected_sha="${vekil_sha256_amd64}"
    ;;
  aarch64|arm64)
    vekil_asset="vekil-linux-arm64"
    vekil_expected_sha="${vekil_sha256_arm64}"
    ;;
  *)
    echo "Unsupported architecture for Vekil binary: ${arch}" >&2
    exit 1
    ;;
esac

vekil_bin="${ORKA_EVAL_VEKIL_BIN:-}"
if [[ -z "${vekil_bin}" ]]; then
  vekil_bin="${work_dir}/vekil"
  vekil_url="https://github.com/sozercan/vekil/releases/download/${vekil_version}/${vekil_asset}"
  curl -fsSL --retry 3 --retry-delay 2 -o "${vekil_bin}" "${vekil_url}"
  actual_sha="$(sha256sum "${vekil_bin}" | awk '{print $1}')"
  if [[ "${actual_sha}" != "${vekil_expected_sha}" ]]; then
    echo "Vekil SHA256 mismatch: got ${actual_sha}, want ${vekil_expected_sha}" >&2
    exit 1
  fi
  chmod 0755 "${vekil_bin}"
fi

providers_file="${work_dir}/providers.yaml"
cat <<EOF > "${providers_file}"
providers:
  - id: azure-evals
    type: azure-openai
    default: true
    base_url: ${foundry_base_url}
    auth_mode: azure_identity
    models:
      - public_id: ${eval_model}
        deployment: ${eval_model}
        endpoints:
          - /responses
EOF

if [[ -z "${vekil_port}" ]]; then
  if command -v python3 >/dev/null 2>&1; then
    vekil_port="$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()')"
  else
    vekil_port="18337"
  fi
fi

vekil_log="${out_dir}/vekil.log"
scorecard_path="${out_dir}/scorecard.json"
summary_path="${out_dir}/summary.md"
rm -f "${scorecard_path}" "${summary_path}"

if curl -fsS "http://127.0.0.1:${vekil_port}/readyz" >/dev/null 2>&1; then
  echo "Port 127.0.0.1:${vekil_port} is already serving another listener; choose a free ORKA_EVAL_VEKIL_PORT" >&2
  exit 1
fi

if ! command -v ss >/dev/null 2>&1 && ! command -v lsof >/dev/null 2>&1; then
  echo "Neither ss nor lsof is available to verify Vekil listener ownership" >&2
  exit 1
fi

vekil_owns_port() {
  if command -v ss >/dev/null 2>&1; then
    ss -H -ltnp "sport = :${vekil_port}" 2>/dev/null | grep -F "pid=${vekil_pid}," >/dev/null
    return $?
  fi
  lsof -nP -a -p "${vekil_pid}" -iTCP:"${vekil_port}" -sTCP:LISTEN >/dev/null 2>&1
}

if [[ -z "${AZURE_TOKEN_CREDENTIALS:-}" ]]; then
  if [[ -n "${AZURE_FEDERATED_TOKEN_FILE:-}" ]]; then
    AZURE_TOKEN_CREDENTIALS="WorkloadIdentityCredential"
  else
    AZURE_TOKEN_CREDENTIALS="AzureCLICredential"
  fi
fi

AZURE_TOKEN_CREDENTIALS="${AZURE_TOKEN_CREDENTIALS}" \
  "${vekil_bin}" \
  -host 127.0.0.1 \
  -port "${vekil_port}" \
  -providers-config "${providers_file}" \
  -token-dir "${work_dir}/vekil-tokens" \
  > "${vekil_log}" 2>&1 &
vekil_pid=$!

ready=0
for _ in $(seq 1 40); do
  if ! kill -0 "${vekil_pid}" 2>/dev/null; then
    break
  fi
  if vekil_owns_port && curl -fsS "http://127.0.0.1:${vekil_port}/readyz" >/dev/null 2>&1 && kill -0 "${vekil_pid}" 2>/dev/null; then
    ready=1
    break
  fi
  sleep 0.5
done

if [[ "${ready}" -ne 1 ]]; then
  echo "Vekil failed to become ready on 127.0.0.1:${vekil_port}" >&2
  cat "${vekil_log}" >&2 || true
  exit 1
fi

curl -fsS "http://127.0.0.1:${vekil_port}/v1/models" | grep -F "\"${eval_model}\"" >/dev/null || {
  echo "Model ${eval_model} not advertised by Vekil /v1/models" >&2
  exit 1
}

cd "${repo_root}"
make ensure-ui-embed

set +e
ORKA_EVAL_BASE_URL="http://127.0.0.1:${vekil_port}/v1" \
  ORKA_EVAL_MODEL="${eval_model}" \
  ORKA_EVAL_SUITE="${eval_suite}" \
  ORKA_EVAL_TRIALS="${eval_trials}" \
  ORKA_EVAL_MIN_PASS_RATE="${eval_min_pass_rate}" \
  ORKA_EVAL_TIMEOUT="${eval_timeout}" \
  ORKA_EVAL_SCORECARD_PATH="${scorecard_path}" \
  ORKA_EVAL_SUMMARY_PATH="${summary_path}" \
  go test -tags=modeleval -v -count=1 -timeout "${eval_go_timeout}" ./test/modeleval/...
test_rc=$?
set -e

if [[ -n "${GITHUB_STEP_SUMMARY:-}" && -f "${summary_path}" ]]; then
  cat "${summary_path}" >> "${GITHUB_STEP_SUMMARY}"
fi

exit "${test_rc}"
