#!/usr/bin/env bash
set -Eeuo pipefail

if [ "${BASH_VERSINFO[0]}" -lt 4 ]; then
  echo "error: this test suite requires bash >= 4; found ${BASH_VERSION}" >&2
  exit 1
fi

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script="${root}/scripts/live-github-oidc-e2e.sh"

. "${root}/scripts/lib/github-oidc-e2e.sh"
unset ORKA_GITHUB_OIDC_ALLOWED_SUBJECTS GITHUB_REPOSITORY GITHUB_REPOSITORY_OWNER_ID GITHUB_REPOSITORY_ID
[[ "$(github_oidc_e2e_subjects)" == 'repo:orka-agents/orka:*' ]]
GITHUB_REPOSITORY=sample-owner/project.name
[[ "$(github_oidc_e2e_subjects)" == 'repo:sample-owner/project.name:*' ]]
GITHUB_REPOSITORY_OWNER_ID=123
GITHUB_REPOSITORY_ID=456
[[ "$(github_oidc_e2e_subjects)" == 'repo:sample-owner/project.name:*,repo:sample-owner@123/project.name@456:*' ]]
[[ "$(ORKA_GITHUB_OIDC_ALLOWED_SUBJECTS='repo:explicit/check:*' github_oidc_e2e_subjects)" == 'repo:explicit/check:*' ]]

for ids in '123:' ':456' '123:*' '1?:456' '123:456,789' '123:0'; do
  if GITHUB_REPOSITORY_OWNER_ID="${ids%:*}" GITHUB_REPOSITORY_ID="${ids#*:}" github_oidc_e2e_subjects >/dev/null 2>&1; then
    echo 'invalid GitHub IDs were accepted' >&2
    exit 1
  fi
done
for repo in '' 'owner' 'owner/repo/other' 'owner/*' 'owner/one,other'; do
  if GITHUB_REPOSITORY="${repo}" github_oidc_e2e_subjects >/dev/null 2>&1; then
    echo 'invalid GitHub repository was accepted' >&2
    exit 1
  fi
done
printf '%s\n' 'ok - GitHub OIDC E2E pins both forms of the same repository identity'

grep -Fq 'oidc_namespace="${ORKA_GITHUB_OIDC_NAMESPACE:-${namespace}}"' "${script}"
grep -Fq '[[ "${namespace}" == "orka-system" ]]' "${script}"
grep -Fq '[[ "${oidc_namespace}" == "${namespace}" ]]' "${script}"
grep -Fq -- '--arg namespace "${oidc_namespace}"' "${script}"
grep -Fq 'namespace:$namespace' "${script}"

if grep -Fq 'namespace:"default"' "${script}"; then
  echo 'live GitHub OIDC E2E still submits Tasks to the pre-isolation default namespace' >&2
  exit 1
fi

printf '%s\n' 'ok - live GitHub OIDC identity and Task namespaces match the canonical isolated controller'

work="$(mktemp -d)"
trap 'rm -rf -- "${work}"' EXIT
clean_logs() { printf 'controller started\n'; }
leaking_logs() {
  printf 'request authorized with fixture-oidc-token\n'
  seq 1 200000
}
failing_logs() {
  printf 'controller started\n'
  return 1
}
github_oidc_e2e_require_token_absent fixture-oidc-token "${work}/controller.log" clean_logs
for logs in leaking_logs failing_logs true; do
  if github_oidc_e2e_require_token_absent fixture-oidc-token "${work}/controller.log" "${logs}" 2>/dev/null; then
    echo "the controller log check passed for ${logs}" >&2
    exit 1
  fi
done
grep -Fq 'github_oidc_e2e_require_token_absent "${token}"' "${script}"

printf '%s\n' 'ok - live GitHub OIDC E2E fails when the token is logged or the logs cannot be read'

cleanup_source="$(sed -n '/^cleanup() {$/,/^}$/p' "${script}")"
[[ -n "${cleanup_source}" ]]
mkdir "${work}/run"
set +e
# shellcheck disable=SC2034
(
  set -e
  log() { :; }
  orka_kind_registry_stop() { return 1; }
  kind() { printf '%s\n' "$*" >"${work}/kind-calls"; }
  api_pf_pid=""
  backup="${work}/absent"
  cluster=fixture-cluster
  workdir="${work}/run"
  eval "${cleanup_source}"
  trap cleanup EXIT
)
cleanup_status=$?
set -e
if [[ "${cleanup_status}" -eq 0 || ! -f "${work}/kind-calls" || -d "${work}/run" ]]; then
  echo 'a failed registry removal skipped the rest of the cleanup' >&2
  exit 1
fi
grep -Fxq 'delete cluster --name fixture-cluster' "${work}/kind-calls"

printf '%s\n' 'ok - live GitHub OIDC E2E deletes the cluster and work directory when registry removal fails'
