#!/usr/bin/env bash

set -Eeuo pipefail

. "$(dirname "${BASH_SOURCE[0]}")/_test_helpers.sh"
DEMO_WORKDIR="$(mktemp -d)"
. "${_demo_lib_dir}/common.sh"
demo_register_cleanup_dir "${DEMO_WORKDIR}"
. "${_demo_lib_dir}/manifests.sh"

DEMO_PROVIDER_REF=example
DEMO_AI_MODEL=chat-model
DEMO_RUNTIME_TYPE=codex
DEMO_RUNTIME_MODEL=example-model
DEMO_GIT_REPO=https://github.com/example/repo.git
DEMO_GIT_BRANCH=main
DEMO_GIT_FORK_REPO=https://github.com/example/fork.git
DEMO_PR_BASE_BRANCH=stable
DEMO_GIT_SECRET_REF=source-read
DEMO_PUBLICATION_READ_SECRET_REF=target-read
DEMO_PUBLICATION_SECRET_REF=target-write
DEMO_FORGE_SECRET_REF=forge
unset DEMO_RUNTIME_SECRET_REF
if (require_pr_demo_env) 2>"${DEMO_WORKDIR}/invalid-repo"; then
  die "accepted different source and publication repositories"
fi
assert_contains "$(cat "${DEMO_WORKDIR}/invalid-repo")" 'set DEMO_GIT_REPO to your fork'
DEMO_GIT_REPO="${DEMO_GIT_FORK_REPO}"
require_pr_demo_env
unset DEMO_GIT_FORK_REPO
require_pr_demo_env
for render in render_chat_request_file render_manual_task_manifest; do
  prompt="$("${render}")"
  assert_contains "${prompt}" 'readCredentialRef: source-read'
  assert_contains "${prompt}" 'publicationReadCredentialRef: target-read'
  assert_contains "${prompt}" 'publicationCredentialRef: target-write'
  assert_contains "${prompt}" 'forgeCredentialRef: forge'
  assert_contains "${prompt}" 'gitRepo: https://github.com/example/fork.git'
  assert_contains "${prompt}" 'use the coder task_name for both create_pull_request and check_pull_request_ci'
  assert_contains "${prompt}" 'publicationGitRepo: https://github.com/example/fork.git'
  assert_contains "${prompt}" 'prBaseBranch: stable'
  assert_contains "${prompt}" 'read-only create_container_task pinned to the verified headSHA'
  assert_contains "${prompt}" 'merge base with stable'
  assert_contains "${prompt}" 'include the complete diff in both reviewer prompts'
  assert_contains "${prompt}" 'REVIEW_BLOCKED'
done

kubectl() { printf '%s' '{"items":[],"metadata":{"name":"demo"},"status":{"phase":"Succeeded"}}'; }
orka_api() {
  case "$2" in
    */result\?*) cat "${DEMO_WORKDIR}/chat-client-result.json" ;;
    *) kubectl ;;
  esac
}
jq -n '{result: ("x" * 1300 + " https://github.com/example/fork/pull/12")}' > "${DEMO_WORKDIR}/chat-client-result.json"
for task in chat-session demo; do
  assert_real_pr_result "${task}"
  assert_eq "$(summarize_task_run "${task}" demo | jq '.result | length')" 1200
  card="$(payoff_card_pr "${task}")"
  assert_contains "${card}" 'https://github.com/example/fork/pull/12'
done
