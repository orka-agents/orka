#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script="${root}/scripts/go-test-shard.sh"
fixture_dir="$(mktemp -d)"
trap 'rm -rf -- "${fixture_dir:?}"' EXIT
fake_bin="${fixture_dir}/bin"
mkdir -p "${fake_bin}"
module=github.com/orka-agents/orka

cat > "${fixture_dir}/packages.txt" <<EOF
${module}/cmd
${module}/internal/api
${module}/internal/controller
${module}/internal/store/sqlite
${module}/internal/tools
${module}/test/e2e
${module}/test/e2e/support
${module}/workers/acp/images
${module}/workers/ai
EOF

cat > "${fixture_dir}/tests.txt" <<'EOF'
Test
Test9Lives
TestAgentReconcile
TestMonitorZed
TestNextStep
TestRepositoryMonitor
TestZulu
Test_underscore
Example
ExampleAgent
Example_suffix
FuzzMonitor
FuzzParse
BenchmarkJobBuilder
EOF

cat > "${fake_bin}/go" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
printf '%s\n' "$*" >> "${FAKE_GO_LOG}"
printf '%s\n' "${LC_ALL-unset}" > "${FAKE_GO_LOG}.locale"
case "$1" in
  list)
    cat "${FAKE_GO_PACKAGES}"
    if [[ "${FAKE_GO_FAIL:-}" == list ]]; then
      echo "fake go list failure after partial output" >&2
      exit 1
    fi
    ;;
  test)
    pattern=''
    args=("$@")
    for ((i = 1; i < ${#args[@]} - 1; i++)); do
      if [[ "${args[i]}" == -list ]]; then
        pattern="${args[i + 1]}"
      fi
    done
    if [[ -n "${pattern}" ]]; then
      if [[ "${FAKE_GO_TESTS:-}" != none ]]; then
        grep -E -- "${pattern}" "${FAKE_GO_NAMES}" || true
      fi
      if [[ "${FAKE_GO_TESTS:-}" == duplicate && "${pattern}" != . ]]; then
        echo TestAgentReconcile
      fi
      if [[ "${FAKE_GO_TESTS:-}" == extra && "${pattern}" == . ]]; then
        echo TestOnlyInFullList
      fi
      if [[ "${FAKE_GO_FAIL:-}" == test-list || ( "${FAKE_GO_FAIL:-}" == test-list-pattern && "${pattern}" != . ) ]]; then
        echo "fake go test -list failure after partial output" >&2
        exit 1
      fi
      printf 'ok  \t%s\t0.010s\n' "${args[-1]}"
      exit 0
    fi
    if [[ "${FAKE_GO_FAIL:-}" == test ]]; then
      echo "fake go test failure" >&2
      exit 1
    fi
    ;;
  *)
    echo "fake go: unexpected command $*" >&2
    exit 1
    ;;
esac
EOF
chmod +x "${fake_bin}/go"

export PATH="${fake_bin}:${PATH}"
export FAKE_GO_PACKAGES="${fixture_dir}/packages.txt"
export FAKE_GO_NAMES="${fixture_dir}/tests.txt"
export FAKE_GO_LOG="${fixture_dir}/go.log"

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

expect_success() {
  local name="$1"
  shift
  : > "${FAKE_GO_LOG}"
  if ! "$@" > "${fixture_dir}/out.txt" 2> "${fixture_dir}/err.txt"; then
    cat "${fixture_dir}/err.txt" >&2
    fail "${name}: expected success"
  fi
  printf 'ok - %s\n' "${name}"
}

expect_failure() {
  local name="$1" message="$2"
  shift 2
  : > "${FAKE_GO_LOG}"
  if "$@" > "${fixture_dir}/out.txt" 2> "${fixture_dir}/err.txt"; then
    fail "${name}: expected a non-zero exit"
  fi
  if ! grep -Fq -- "${message}" "${fixture_dir}/err.txt"; then
    cat "${fixture_dir}/err.txt" >&2
    fail "${name}: expected '${message}' on stderr"
  fi
  printf 'ok - %s\n' "${name}"
}

expect_success 'verify partition' bash "${script}" --verify-partition 4
grep -Fq 'Verified 7 non-E2E packages across 4 shards' "${fixture_dir}/out.txt" || fail 'verify partition: package summary'
grep -Fq 'Verified 14 ' "${fixture_dir}/out.txt" || fail 'verify partition: test summary'

expect_failure 'go list failure fails verification' 'go list ./... failed' \
  env FAKE_GO_FAIL=list bash "${script}" --verify-partition 4
expect_failure 'go list failure fails a controller shard' 'go list ./... failed' \
  env FAKE_GO_FAIL=list bash "${script}" 1 4
expect_failure 'go list failure fails a package shard' 'go list ./... failed' \
  env FAKE_GO_FAIL=list bash "${script}" 3 4
expect_failure 'go list failure fails shard listing' 'go list ./... failed' \
  env FAKE_GO_FAIL=list bash "${script}" --list 3 4
expect_failure 'go test -list failure fails verification' "go test -list '.'" \
  env FAKE_GO_FAIL=test-list bash "${script}" --verify-partition 4
expect_failure 'pattern listing failure fails verification' 'failed' \
  env FAKE_GO_FAIL=test-list-pattern bash "${script}" --verify-partition 4
expect_failure 'empty test listing fails verification' 'found no tests' \
  env FAKE_GO_TESTS=none bash "${script}" --verify-partition 4
expect_failure 'overlapping patterns fail verification' 'matched by more than one pattern' \
  env FAKE_GO_TESTS=duplicate bash "${script}" --verify-partition 4
expect_failure 'unmatched tests fail verification' 'do not cover exactly' \
  env FAKE_GO_TESTS=extra bash "${script}" --verify-partition 4

: > "${fixture_dir}/empty-packages.txt"
expect_failure 'empty package listing fails' 'returned no non-E2E packages' \
  env FAKE_GO_PACKAGES="${fixture_dir}/empty-packages.txt" bash "${script}" 3 4
grep -v internal/controller "${fixture_dir}/packages.txt" > "${fixture_dir}/no-controller.txt"
expect_failure 'missing controller package fails' 'did not return' \
  env FAKE_GO_PACKAGES="${fixture_dir}/no-controller.txt" bash "${script}" --verify-partition 4
printf '%s\n' "${module}/internal/controller" > "${fixture_dir}/controller-only.txt"
expect_failure 'package shard without packages fails' 'has no packages' \
  env FAKE_GO_PACKAGES="${fixture_dir}/controller-only.txt" bash "${script}" 3 4
expect_failure 'verification fails when a package shard is empty' 'has no packages' \
  env FAKE_GO_PACKAGES="${fixture_dir}/controller-only.txt" bash "${script}" --verify-partition 4

expect_failure 'shard zero is rejected' 'usage:' bash "${script}" 0 4
expect_failure 'shard above total is rejected' 'outside 1..4' bash "${script}" 5 4
expect_failure 'total without package shards is rejected' 'must exceed' bash "${script}" 1 2
expect_failure 'too many controller shards for verification are rejected' 'must exceed' \
  bash "${script}" --verify-partition 2
expect_failure 'go test failure fails the shard' '' env FAKE_GO_FAIL=test bash "${script}" 3 4

: > "${fixture_dir}/run-patterns.txt"
: > "${fixture_dir}/run-packages.txt"
for shard in 1 2 3 4; do
  expect_success "shard ${shard} runs" bash "${script}" "${shard}" 4 -timeout 20m -coverprofile "cover-${shard}.out"
  run_line="$(grep '^test ' "${FAKE_GO_LOG}")" || fail "shard ${shard}: go test was not run"
  [[ "$(grep -c '^test ' "${FAKE_GO_LOG}")" == 1 ]] || fail "shard ${shard}: expected one go test invocation"
  [[ "${run_line}" == "test -timeout 20m -coverprofile cover-${shard}.out "* ]] || fail "shard ${shard}: flags not passed through: ${run_line}"
  if ((shard <= 2)); then
    [[ "${run_line}" == *" -run "*" ${module}/internal/controller" ]] || fail "shard ${shard}: expected a controller run: ${run_line}"
    pattern="${run_line#* -run }"
    pattern="${pattern% "${module}"/internal/controller}"
    ((${#pattern} < 64)) || fail "shard ${shard}: -run pattern is ${#pattern} bytes"
    printf '%s\n' "${pattern}" >> "${fixture_dir}/run-patterns.txt"
  else
    [[ "${run_line}" != *" -run "* ]] || fail "shard ${shard}: package shard must not filter tests"
    for word in ${run_line}; do
      if [[ "${word}" == "${module}"/* ]]; then
        printf '%s\n' "${word}" >> "${fixture_dir}/run-packages.txt"
      fi
    done
  fi
done

: > "${fixture_dir}/run-tests.txt"
while IFS= read -r pattern; do
  grep -E -- "${pattern}" "${fixture_dir}/tests.txt" >> "${fixture_dir}/run-tests.txt" || true
done < "${fixture_dir}/run-patterns.txt"
if [[ "$(sort "${fixture_dir}/run-tests.txt")" != "$(sort "${fixture_dir}/tests.txt")" ]]; then
  fail 'controller shard patterns do not select every fixture test exactly once'
fi
grep -v -e /e2e -e /internal/controller "${fixture_dir}/packages.txt" | sort > "${fixture_dir}/expected-packages.txt"
if [[ "$(sort "${fixture_dir}/run-packages.txt")" != "$(cat "${fixture_dir}/expected-packages.txt")" ]]; then
  fail 'package shards do not run every non-controller, non-E2E package exactly once'
fi
printf 'ok - shards run every fixture test and package exactly once\n'

expect_success 'shards keep the caller locale for go test' env -u LC_ALL bash "${script}" 3 4
[[ "$(cat "${FAKE_GO_LOG}.locale")" == unset ]] || fail "go test ran with LC_ALL=$(cat "${FAKE_GO_LOG}.locale")"

expect_success 'shard listing' bash "${script}" --list 3 4
grep -Fqx "${module}/internal/api" "${fixture_dir}/out.txt" || fail 'shard listing: expected the heaviest package on shard 3'

cat > "${fixture_dir}/set-1.out" <<'EOF'
mode: set
example.com/p/b.go:1.1,2.2 1 0
example.com/p/a.go:1.1,2.2 2 1
example.com/q/c.go:3.1,4.2 1 1
EOF
cat > "${fixture_dir}/set-2.out" <<'EOF'
mode: set
example.com/p/b.go:1.1,2.2 1 1
example.com/p/a.go:1.1,2.2 2 0
EOF
expect_success 'merge set profiles' bash "${script}" --merge-coverage "${fixture_dir}/merged-set.out" \
  "${fixture_dir}/set-1.out" "${fixture_dir}/set-2.out"
expected_set=$'mode: set\nexample.com/p/a.go:1.1,2.2 2 1\nexample.com/p/b.go:1.1,2.2 1 1\nexample.com/q/c.go:3.1,4.2 1 1'
[[ "$(cat "${fixture_dir}/merged-set.out")" == "${expected_set}" ]] || fail "merge set profiles: $(cat "${fixture_dir}/merged-set.out")"

cat > "${fixture_dir}/count-1.out" <<'EOF'
mode: count
example.com/p/a.go:1.1,2.2 2 3
EOF
cat > "${fixture_dir}/count-2.out" <<'EOF'
mode: count
example.com/p/a.go:1.1,2.2 2 4
EOF
expect_success 'merge count profiles' bash "${script}" --merge-coverage "${fixture_dir}/merged-count.out" \
  "${fixture_dir}/count-1.out" "${fixture_dir}/count-2.out"
[[ "$(cat "${fixture_dir}/merged-count.out")" == $'mode: count\nexample.com/p/a.go:1.1,2.2 2 7' ]] || fail 'merge count profiles'

expect_failure 'mixed coverage modes fail' 'uses mode count, not set' \
  bash "${script}" --merge-coverage "${fixture_dir}/mixed.out" "${fixture_dir}/set-1.out" "${fixture_dir}/count-1.out"
expect_failure 'missing coverage profile fails' 'missing or empty' \
  bash "${script}" --merge-coverage "${fixture_dir}/missing.out" "${fixture_dir}/set-1.out" "${fixture_dir}/absent.out"
printf 'not a profile\n' > "${fixture_dir}/invalid.out"
expect_failure 'profile without a mode line fails' 'does not start with a mode line' \
  bash "${script}" --merge-coverage "${fixture_dir}/invalid-merged.out" "${fixture_dir}/invalid.out"
printf 'mode: set\nexample.com/p/a.go:1.1,2.2 2\n' > "${fixture_dir}/malformed.out"
expect_failure 'malformed coverage line fails' 'malformed coverage line' \
  bash "${script}" --merge-coverage "${fixture_dir}/malformed-merged.out" "${fixture_dir}/malformed.out"
[[ ! -e "${fixture_dir}/malformed-merged.out" ]] || fail 'malformed coverage line: no output may be written'
