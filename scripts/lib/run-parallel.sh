#!/usr/bin/env bash

run_parallel() {
  local job pid status=0
  local pids=()
  for job in "$@"; do
    "${job}" &
    pids+=("$!")
  done
  for pid in "${pids[@]}"; do
    wait "${pid}" || status=1
  done
  return "${status}"
}

stop_process_tree() {
  local pid="$1" child
  local children=()
  mapfile -t children < <(pgrep -P "${pid}")
  kill "${pid}" 2>/dev/null || true
  for child in "${children[@]}"; do
    stop_process_tree "${child}"
  done
}

stop_parallel() {
  [[ -n "${1:-}" ]] || return 0
  if kill -0 "$1" 2>/dev/null; then
    stop_process_tree "$1"
  fi
  wait "$1" 2>/dev/null || true
}
