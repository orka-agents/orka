#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
repo=ghcr.io/orka-agents/orka

controller="${repo}:latest|make docker-build IMG=${repo}:latest"
publisher="${repo}/workspace-publisher:e2e|make docker-build-workspace-publisher WORKSPACE_PUBLISHER_IMG=${repo}/workspace-publisher:e2e"
ai_worker="${repo}/ai-worker:latest|make docker-build-ai-worker AI_WORKER_IMG=${repo}/ai-worker:latest"
harness="${repo}/harness-v2-e2e-fixture:e2e|docker build -t ${repo}/harness-v2-e2e-fixture:e2e -f cmd/orka-harness-v2-e2e-fixture/Dockerfile ."
general_worker="${repo}/general-worker:latest|make docker-build-general-worker GENERAL_WORKER_IMG=${repo}/general-worker:latest"

case "${E2E_IMAGE_SUITE:-standard}" in
  approval)
    builds=("approval-controller|${controller}" "approval-publisher|${publisher}")
    ;;
  substrate)
    builds=(
      "substrate-controller|${controller}"
      "substrate-tools|${repo}/mcp-e2e-server:e2e|docker build -t ${repo}/mcp-e2e-server:e2e -f cmd/orka-mcp-e2e-server/Dockerfile ."
      "substrate-tools|${repo}/tool-e2e-client:e2e|docker build -t ${repo}/tool-e2e-client:e2e -f cmd/orka-tool-e2e-client/Dockerfile ."
    )
    ;;
  gateway)
    builds=(
      "gateway-controller|${controller}"
      "gateway-publisher|${publisher}"
      "gateway-ai|${ai_worker}"
      "gateway-ai|${harness}"
      "gateway-workers|${general_worker}"
      "gateway-workers|${repo}/gateway-reference-adapter:e2e|docker build -t ${repo}/gateway-reference-adapter:e2e -f cmd/orka-gateway-reference-adapter/Dockerfile ."
      "gateway-workers|${repo}/gateway-e2e-worker:e2e|docker build -t ${repo}/gateway-e2e-worker:e2e -f cmd/orka-gateway-e2e-worker/Dockerfile ."
    )
    ;;
  standard)
    builds=(
      "controller|${controller}"
      "ai-worker|${ai_worker}"
      "ai-worker|${harness}"
      "general-worker|${general_worker}"
      "general-worker|${repo}/e2e-fakeforge:e2e|docker build -t ${repo}/e2e-fakeforge:e2e -f test/fixtures/fakeforge/Dockerfile ."
      "general-worker|${repo}/e2e-aimock-capture:e2e|docker build -t ${repo}/e2e-aimock-capture:e2e -f test/fixtures/aimockcapture/Dockerfile ."
      "general-worker|${repo}/e2e-aimock-authority:e2e|docker build -t ${repo}/e2e-aimock-authority:e2e -f test/fixtures/aimockauthority/Dockerfile ."
      "general-worker|${repo}/e2e-fake-entra:e2e|docker build -t ${repo}/e2e-fake-entra:e2e -f test/fixtures/fakeentra/Dockerfile ."
      "publisher|${publisher}"
      "acp-codex|${repo}/acp-codex-runtime:e2e|make docker-build-acp-codex-runtime ACP_CODEX_RUNTIME_IMG=${repo}/acp-codex-runtime:e2e"
      "acp-claude|${repo}/acp-claude-runtime:e2e|make docker-build-acp-claude-runtime ACP_CLAUDE_RUNTIME_IMG=${repo}/acp-claude-runtime:e2e"
      "acp-copilot-opencode|${repo}/acp-copilot-runtime:e2e|make docker-build-acp-copilot-runtime ACP_COPILOT_RUNTIME_IMG=${repo}/acp-copilot-runtime:e2e"
      "acp-copilot-opencode|${repo}/acp-opencode-runtime:e2e|make docker-build-acp-opencode-runtime ACP_OPENCODE_RUNTIME_IMG=${repo}/acp-opencode-runtime:e2e"
    )
    ;;
  *)
    echo "unknown E2E image suite: ${E2E_IMAGE_SUITE}" >&2
    exit 2
    ;;
esac

usage() {
  echo "usage: $0 plan | groups | build GROUP [ARCHIVE]" >&2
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
  local group="$1" archive="${2:-}" entry image command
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
  [[ -n "${archive}" ]] || return 0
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
    [[ $# -eq 2 || $# -eq 3 ]] || usage
    build_group "$2" "${3:-}"
    ;;
  *)
    usage
    ;;
esac
