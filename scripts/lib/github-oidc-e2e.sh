#!/usr/bin/env bash

github_oidc_e2e_subjects() {
  local repository="${GITHUB_REPOSITORY:-orka-agents/orka}"
  local owner_id="${GITHUB_REPOSITORY_OWNER_ID:-}" repo_id="${GITHUB_REPOSITORY_ID:-}"

  if [[ -n "${ORKA_GITHUB_OIDC_ALLOWED_SUBJECTS:-}" ]]; then
    printf '%s\n' "${ORKA_GITHUB_OIDC_ALLOWED_SUBJECTS}"
    return
  fi
  if [[ ! "${repository}" =~ ^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$ ]]; then
    printf 'error: expected GITHUB_REPOSITORY to identify one owner and repository\n' >&2
    return 1
  fi
  if [[ -z "${owner_id}" && -z "${repo_id}" ]]; then
    printf 'repo:%s:*\n' "${repository}"
    return
  fi
  if [[ -z "${GITHUB_REPOSITORY:-}" || ! "${owner_id}" =~ ^[1-9][0-9]*$ || ! "${repo_id}" =~ ^[1-9][0-9]*$ ]]; then
    printf 'error: expected the GitHub repository and both numeric repository and owner IDs\n' >&2
    return 1
  fi
  printf 'repo:%s:*,repo:%s@%s/%s@%s:*\n' "${repository}" "${repository%/*}" "${owner_id}" "${repository#*/}" "${repo_id}"
}

github_oidc_e2e_require_token_absent() {
  local token="$1" log_file="$2"
  shift 2

  if ! "$@" >"${log_file}" || [[ ! -s "${log_file}" ]]; then
    printf 'error: could not read the controller logs to check them for the GitHub OIDC token\n' >&2
    return 1
  fi
  if grep -Fq -- "${token}" "${log_file}"; then
    printf 'error: GitHub OIDC token appeared in controller logs\n' >&2
    return 1
  fi
}
