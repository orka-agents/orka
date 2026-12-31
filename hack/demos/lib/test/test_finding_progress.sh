#!/usr/bin/env bash

set -Eeuo pipefail

. "$(dirname "${BASH_SOURCE[0]}")/_test_helpers.sh"
DEMO_WORKDIR="$(mktemp -d)"
. "${_demo_lib_dir}/common.sh"
demo_register_cleanup_dir "${DEMO_WORKDIR}"
DEMO_SECURITY_SCAN_NAME=example
DEMO_RECORD_PROFILE=presenter
DEMO_WAIT_QUIET=0
orka_api() {
  if [[ -f "${DEMO_WORKDIR}/ready" ]]; then
    printf '%s' '{"items":[{"id":"item-1","severity":"low"},{"id":"item-2","severity":"high"}]}'
  else
    printf '%s' '{"items":[]}'
  fi
}
sleep() { touch "${DEMO_WORKDIR}/ready"; }
progress() { printf 'progress: %s %s\n' "$1" "$2"; }
DEMO_WAIT_STATUS_HOOK=progress
id="$(wait_for_first_security_finding 5 2>"${DEMO_WORKDIR}/progress")"
assert_eq "${id}" item-2
assert_contains "$(cat "${DEMO_WORKDIR}/progress")" 'progress: example '
rm "${DEMO_WORKDIR}/ready"
DEMO_WAIT_QUIET=1
id="$(wait_for_first_security_finding 5 2>"${DEMO_WORKDIR}/progress")"
assert_eq "${id}" item-2
assert_eq "$(cat "${DEMO_WORKDIR}/progress")" ''
