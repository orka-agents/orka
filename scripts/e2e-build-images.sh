#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
repo=ghcr.io/orka-agents/orka

builds=(
  "controller|${repo}:latest|make docker-build IMG=${repo}:latest"
  "ai-worker|${repo}/ai-worker:latest|make docker-build-ai-worker AI_WORKER_IMG=${repo}/ai-worker:latest"
  "ai-worker|${repo}/harness-v2-e2e-fixture:e2e|docker build -t ${repo}/harness-v2-e2e-fixture:e2e -f cmd/orka-harness-v2-e2e-fixture/Dockerfile ."
  "general-worker|${repo}/general-worker:latest|make docker-build-general-worker GENERAL_WORKER_IMG=${repo}/general-worker:latest"
  "general-worker|${repo}/e2e-fakeforge:e2e|docker build -t ${repo}/e2e-fakeforge:e2e -f test/fixtures/fakeforge/Dockerfile ."
  "general-worker|${repo}/e2e-aimock-capture:e2e|docker build -t ${repo}/e2e-aimock-capture:e2e -f test/fixtures/aimockcapture/Dockerfile ."
  "general-worker|${repo}/e2e-aimock-authority:e2e|docker build -t ${repo}/e2e-aimock-authority:e2e -f test/fixtures/aimockauthority/Dockerfile ."
  "general-worker|${repo}/e2e-fake-entra:e2e|docker build -t ${repo}/e2e-fake-entra:e2e -f test/fixtures/fakeentra/Dockerfile ."
  "publisher|${repo}/workspace-publisher:e2e|make docker-build-workspace-publisher WORKSPACE_PUBLISHER_IMG=${repo}/workspace-publisher:e2e"
  "acp-a|${repo}/acp-codex-runtime:e2e|make docker-build-acp-codex-runtime ACP_CODEX_RUNTIME_IMG=${repo}/acp-codex-runtime:e2e"
  "acp-a|${repo}/acp-claude-runtime:e2e|make docker-build-acp-claude-runtime ACP_CLAUDE_RUNTIME_IMG=${repo}/acp-claude-runtime:e2e"
  "acp-b|${repo}/acp-copilot-runtime:e2e|make docker-build-acp-copilot-runtime ACP_COPILOT_RUNTIME_IMG=${repo}/acp-copilot-runtime:e2e"
  "acp-b|${repo}/acp-opencode-runtime:e2e|make docker-build-acp-opencode-runtime ACP_OPENCODE_RUNTIME_IMG=${repo}/acp-opencode-runtime:e2e"
)

usage() {
  echo "usage: $0 plan | groups | build GROUP ARCHIVE" >&2
  exit 2
}

group_entries() {
  local entry
  for entry in "${builds[@]}"; do
    if [[ "${entry%%|*}" == "$1" ]]; then
      printf '%s\n' "${entry}"
    fi
  done
}

build_group() {
  local group="$1" archive="$2" entry image command
  local entries=() images=() pids=() cmd status=0
  mapfile -t entries < <(group_entries "${group}")
  if [[ "${#entries[@]}" -eq 0 ]]; then
    echo "unknown E2E image group: ${group}" >&2
    exit 2
  fi
  cd "${root}"
  for entry in "${entries[@]}"; do
    image="$(cut -d'|' -f2 <<<"${entry}")"
    command="$(cut -d'|' -f3- <<<"${entry}")"
    images+=("${image}")
    read -r -a cmd <<<"${command}"
    (
      began="${SECONDS}"
      "${cmd[@]}"
      echo "built ${image} in $((SECONDS - began))s"
    ) &
    pids+=($!)
  done
  for pid in "${pids[@]}"; do
    wait "${pid}" || status=1
  done
  [[ "${status}" -eq 0 ]] || exit 1
  mkdir -p "$(dirname "${archive}")"
  docker save "${images[@]}" | zstd -T0 -3 -q -o "${archive}"
}

case "${1:-}" in
  plan)
    for entry in "${builds[@]}"; do
      printf '%s\t%s\n' "${entry%%|*}" "$(cut -d'|' -f3- <<<"${entry}")"
    done
    ;;
  groups)
    printf '%s\n' "${builds[@]%%|*}" | awk '!seen[$0]++'
    ;;
  build)
    [[ $# -eq 3 ]] || usage
    build_group "$2" "$3"
    ;;
  *)
    usage
    ;;
esac
