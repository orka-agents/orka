#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
spec_dir="${E2E_SHARD_SPEC_DIR:-${root}/test/e2e}"

agent_label='agent-runtime'
general_label='!agent-runtime'

declare -A shard_label=(
  [general-scheduling]="${general_label}"
  [general-coordination]="${general_label}"
  [general-core]="${general_label}"
  [general-rest]="${general_label}"
  [agent-lifecycle]="${agent_label}"
  [agent-evals]="${agent_label}"
  [agent-rest]="${agent_label}"
)

declare -A shard_files=(
  [general-scheduling]='scheduled_task|fake_forge'
  [general-coordination]='coordination_advanced|agent_runtime_matrix'
  [general-core]='controller_features|autonomous_mode|tools|task_lifecycle|otel_genai|coordination|webhook'
  [agent-lifecycle]='agent_runtime_codex|ahp_host|native_session_migration'
  [agent-evals]='aimock_runtime_eval|aimock_authorization_eval'
)

declare -A rest_of=(
  [general-rest]="${general_label}"
  [agent-rest]="${agent_label}"
)

shards=(
  general-scheduling general-coordination general-core general-rest
  agent-lifecycle agent-evals agent-rest
)

usage() {
  echo "usage: $0 env SHARD | list | check" >&2
  exit 2
}

file_regexp() {
  printf '/(%s)_test\\.go' "$1"
}

rest_skip() {
  local label="$1" shard names=()
  for shard in "${shards[@]}"; do
    if [[ -n "${shard_files[${shard}]:-}" && "${shard_label[${shard}]}" == "${label}" ]]; then
      names+=("${shard_files[${shard}]}")
    fi
  done
  local joined
  joined="$(IFS='|'; echo "${names[*]}")"
  file_regexp "${joined}"
}

emit_env() {
  local shard="$1"
  if [[ -z "${shard_label[${shard}]:-}" ]]; then
    echo "unknown E2E shard: ${shard}" >&2
    exit 2
  fi
  echo "E2E_GINKGO_LABEL_FILTER=${shard_label[${shard}]}"
  if [[ -n "${shard_files[${shard}]:-}" ]]; then
    echo "E2E_GINKGO_FOCUS_FILE=$(file_regexp "${shard_files[${shard}]}")"
    echo "E2E_GINKGO_SKIP_FILE="
  else
    echo "E2E_GINKGO_FOCUS_FILE="
    echo "E2E_GINKGO_SKIP_FILE=$(rest_skip "${shard_label[${shard}]}")"
  fi
}

check() {
  local status=0 shard file matches
  local files=()
  while IFS= read -r file; do
    files+=("${file}")
  done < <(find "${spec_dir}" -maxdepth 1 -name '*_test.go' -printf '/%f\n' | sort)
  for shard in "${shards[@]}"; do
    [[ -n "${shard_files[${shard}]:-}" ]] || continue
    matches=0
    for file in "${files[@]}"; do
      if [[ "${file}" =~ ^/(${shard_files[${shard}]})_test\.go$ ]]; then
        matches=$((matches + 1))
      fi
    done
    if [[ "${matches}" -eq 0 ]]; then
      echo "shard ${shard} matches no spec file" >&2
      status=1
    fi
  done
  for file in "${files[@]}"; do
    matches=0
    for shard in "${shards[@]}"; do
      [[ -n "${shard_files[${shard}]:-}" ]] || continue
      if [[ "${file}" =~ ^/(${shard_files[${shard}]})_test\.go$ ]]; then
        matches=$((matches + 1))
      fi
    done
    if [[ "${matches}" -gt 1 ]]; then
      echo "${file#/} is claimed by ${matches} shards" >&2
      status=1
    fi
  done
  local unclaimed_general=0 unclaimed_agent=0
  for file in "${files[@]}"; do
    matches=0
    for shard in "${shards[@]}"; do
      [[ -n "${shard_files[${shard}]:-}" ]] || continue
      if [[ "${file}" =~ ^/(${shard_files[${shard}]})_test\.go$ ]]; then
        matches=$((matches + 1))
      fi
    done
    if [[ "${matches}" -eq 0 ]] && grep -Eq '^var _ = (Describe|DescribeTable)\(' "${spec_dir}${file}"; then
      if grep -Eq 'Label\(.*"agent-runtime"' "${spec_dir}${file}"; then
        unclaimed_agent=$((unclaimed_agent + 1))
      else
        unclaimed_general=$((unclaimed_general + 1))
      fi
    fi
  done
  if [[ "${unclaimed_general}" -eq 0 ]]; then
    echo "no unlisted spec file is left for the general-rest shard" >&2
    status=1
  fi
  if [[ "${unclaimed_agent}" -eq 0 ]]; then
    echo "no unlisted spec file is left for the agent-rest shard" >&2
    status=1
  fi
  for shard in "${shards[@]}"; do
    [[ -n "${shard_files[${shard}]:-}" ]] || continue
    for file in "${files[@]}"; do
      if [[ "${file}" =~ ^/(${shard_files[${shard}]})_test\.go$ ]] \
        && grep -Eq '^var _ = (Before|After|JustBefore|JustAfter)Each\(' "${spec_dir}${file}"; then
        echo "${file#/} registers a top-level setup node, so listing it would run every spec in its lane in ${shard}" >&2
        status=1
      fi
    done
  done
  return "${status}"
}

case "${1:-}" in
  env)
    [[ $# -eq 2 ]] || usage
    emit_env "$2"
    ;;
  list)
    printf '%s\n' "${shards[@]}"
    ;;
  check)
    check
    ;;
  *)
    usage
    ;;
esac
