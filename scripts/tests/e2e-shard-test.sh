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
  if [[ "${shard}" == agent-lifecycle ]]; then
    [[ /agent_runtime_codex_test.go =~ ${focus} && /ahp_host_test.go =~ ${focus} &&
       /native_session_migration_test.go =~ ${focus} && ! /agent_runtime_lifecycle_test.go =~ ${focus} ]] ||
      fail "agent-lifecycle must select Codex, AHP and native migration"
  elif [[ "${shard}" == agent-rest ]]; then
    [[ /agent_runtime_codex_test.go =~ ${skip} && /ahp_host_test.go =~ ${skip} &&
       /native_session_migration_test.go =~ ${skip} && ! /agent_runtime_lifecycle_test.go =~ ${skip} ]] ||
      fail "agent-rest must keep the adapter lifecycle container and skip all lifecycle files"
  fi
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
  autonomous_mode tools task_lifecycle otel_genai coordination webhook agent_runtime_codex \
  aimock_runtime_eval aimock_authorization_eval; do
  : > "${fixture_dir}/${name}_test.go"
done
if E2E_SHARD_SPEC_DIR="${fixture_dir}" bash "${script}" check 2>/dev/null; then
  fail "remainder shards with no unlisted spec file must fail the check"
fi

printf 'var _ = Describe("unit", func() {})\n' > "${fixture_dir}/brand_new_test.go"
if E2E_SHARD_SPEC_DIR="${fixture_dir}" bash "${script}" check 2>/dev/null; then
  fail "an empty agent-rest shard must fail the check"
fi

printf 'var _ = Describe("agent", Label("agent-runtime"), func() {})\n' > "${fixture_dir}/brand_new_agent_test.go"
E2E_SHARD_SPEC_DIR="${fixture_dir}" bash "${script}" check || fail "unlisted spec files must fall to the remainder shards"
for remainder in general-rest agent-rest; do
  rest_skip="$(bash "${script}" env "${remainder}" | sed -n 's/^E2E_GINKGO_SKIP_FILE=//p')"
  for file in /brand_new_test.go /brand_new_agent_test.go; do
    if [[ "${file}" =~ ${rest_skip} ]]; then
      fail "the ${remainder} shard must run the unlisted file ${file}"
    fi
  done
done

printf 'var _ = AfterEach(func() {})\n' > "${fixture_dir}/webhook_test.go"
if E2E_SHARD_SPEC_DIR="${fixture_dir}" bash "${script}" check 2>/dev/null; then
  fail "a listed file with a top-level setup node must fail the check"
fi
: > "${fixture_dir}/webhook_test.go"

rm -f "${fixture_dir}/agent_runtime_codex_test.go"
if E2E_SHARD_SPEC_DIR="${fixture_dir}" bash "${script}" check 2>/dev/null; then
  fail "a shard that matches no spec file must fail the check"
fi

echo "ok"
