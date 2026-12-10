#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script="${root}/scripts/e2e-shard.sh"
fixture_dir="$(mktemp -d)"
trap 'rm -rf -- "${fixture_dir:?}"' EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

bash "${script}" check || fail "the repository's spec files do not partition cleanly"

mapfile -t shards < <(bash "${script}" list)
[[ "${#shards[@]}" -gt 0 ]] || fail "no shards listed"

for shard in "${shards[@]}"; do
  env_output="$(bash "${script}" env "${shard}")"
  grep -q '^E2E_GINKGO_LABEL_FILTER=.\+' <<<"${env_output}" || fail "${shard} has no label filter"
  focus="$(sed -n 's/^E2E_GINKGO_FOCUS_FILE=//p' <<<"${env_output}")"
  skip="$(sed -n 's/^E2E_GINKGO_SKIP_FILE=//p' <<<"${env_output}")"
  if [[ -n "${focus}" && -n "${skip}" ]]; then
    fail "${shard} sets both a focus and a skip pattern"
  fi
  if [[ -z "${focus}" && -z "${skip}" ]]; then
    fail "${shard} selects every file in its lane"
  fi
done

if bash "${script}" env no-such-shard 2>/dev/null; then
  fail "an unknown shard must be rejected"
fi

for name in scheduled_task fake_forge coordination_advanced agent_runtime_matrix controller_features \
  autonomous_mode tools task_lifecycle otel_genai coordination webhook agent_runtime_lifecycle \
  aimock_runtime_eval aimock_authorization_eval; do
  : > "${fixture_dir}/${name}_test.go"
done
if E2E_SHARD_SPEC_DIR="${fixture_dir}" bash "${script}" check 2>/dev/null; then
  fail "remainder shards with no unclaimed spec file must fail the check"
fi

: > "${fixture_dir}/brand_new_test.go"
E2E_SHARD_SPEC_DIR="${fixture_dir}" bash "${script}" check || fail "an unlisted spec file must fall to the remainder shard"
rest_skip="$(bash "${script}" env general-rest | sed -n 's/^E2E_GINKGO_SKIP_FILE=//p')"
if [[ "/brand_new_test.go" =~ ${rest_skip} ]]; then
  fail "the remainder shard must run an unlisted spec file"
fi

printf 'var _ = AfterEach(func() {})\n' > "${fixture_dir}/webhook_test.go"
if E2E_SHARD_SPEC_DIR="${fixture_dir}" bash "${script}" check 2>/dev/null; then
  fail "a listed file with a top-level setup node must fail the check"
fi
: > "${fixture_dir}/webhook_test.go"

rm -f "${fixture_dir}/agent_runtime_lifecycle_test.go"
if E2E_SHARD_SPEC_DIR="${fixture_dir}" bash "${script}" check 2>/dev/null; then
  fail "a shard that matches no spec file must fail the check"
fi

echo "ok"
