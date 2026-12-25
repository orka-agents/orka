#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=scripts/lib/run-parallel.sh
. "${root}/scripts/lib/run-parallel.sh"
work="$(mktemp -d)"
trap 'rm -rf -- "${work}"' EXIT

fail() {
  echo "not ok - $1" >&2
  exit 1
}

meet() {
  local deadline=$((SECONDS + 10))
  touch "${work}/$1"
  until [[ -e "${work}/$2" ]]; do
    ((SECONDS < deadline)) || return 1
    sleep 0.05
  done
}
left() { meet left right; }
right() { meet right left; }
broken() {
  false
  touch "${work}/ran-past-failure"
}
slow() {
  sleep 0.3
  touch "${work}/slow-finished"
}

run_parallel left right || fail "jobs did not overlap"

run_parallel broken slow &
if wait "$!"; then fail "a failed job was reported as success"; fi
[[ -e "${work}/slow-finished" ]] || fail "returned before every job finished"
[[ ! -e "${work}/ran-past-failure" ]] || fail "a job continued past its failed command"

echo "ok - run_parallel overlaps jobs, waits for all of them and reports any failure"
