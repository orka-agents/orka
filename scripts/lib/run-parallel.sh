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
