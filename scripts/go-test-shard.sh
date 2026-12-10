#!/usr/bin/env bash
set -Eeuo pipefail

awk() { LC_ALL=C command awk "$@"; }
comm() { LC_ALL=C command comm "$@"; }
sort() { LC_ALL=C command sort "$@"; }
uniq() { LC_ALL=C command uniq "$@"; }

module=github.com/orka-agents/orka
controller_package="${module}/internal/controller"
test_name_prefix='^(Test|Example|Fuzz|Benchmark)'
controller_name_classes=('[A-M]' '([^A-M]|$)')
max_run_pattern_bytes=1024
default_package_seconds=2
declare -A package_ci_seconds=(
  [internal/api]=319
  [internal/store/sqlite]=235
  [workers/acp/images]=190
  [internal/storageclient/storagefault]=69
  [internal/storageclient]=50
  [workers/ai]=36
  [internal/gateway]=30
  [workers/acp/supervisor]=27
  [internal/tools]=25
  [cmd/cli]=23
  [cmd/build/helmify]=21
  [cmd]=20
  [cmd/build/release]=17
  [internal/harness/v2/eventjournal]=12
  [internal/llm/openai]=12
  [workers/common]=10
  [internal/store/kube]=9
  [internal/publisher/service]=9
  [cmd/orka-workspace-agent]=5
  [internal/publisher]=5
  [internal/ahphost]=5
  [internal/worker]=5
  [internal/llm/anthropic]=5
  [internal/storageconfig]=4
  [internal/connectors/credential]=4
  [test/fixtures/fakeforge]=4
  [hack/repocheck]=4
  [test/fixtures/aimockauthority]=4
  [internal/security]=3
)

usage() {
  cat >&2 <<'EOF'
usage: scripts/go-test-shard.sh <shard> <total> [go test flags...]
       scripts/go-test-shard.sh --list <shard> <total>
       scripts/go-test-shard.sh --verify-partition [total]
       scripts/go-test-shard.sh --merge-coverage <output> <profile>...

Shards 1..N run ./internal/controller split by test name, where N is the
number of controller patterns; the remaining shards run every other non-E2E
package from `go list ./...`, balanced by recorded CI test seconds.
--verify-partition defaults total to GO_TEST_SHARDS, or 6.
EOF
  exit 2
}

die() {
  printf 'go-test-shard: %s\n' "$*" >&2
  exit 1
}

work_dir="$(mktemp -d)"
trap 'rm -rf -- "${work_dir:?}"' EXIT

controller_shards=${#controller_name_classes[@]}

parse_total() {
  [[ "$1" =~ ^[1-9][0-9]*$ ]] || usage
  total_shards=$((10#$1))
  if ((total_shards <= controller_shards)); then
    die "total shards (${total_shards}) must exceed the ${controller_shards} controller shards"
  fi
}

parse_shard() {
  [[ "$1" =~ ^[1-9][0-9]*$ ]] || usage
  shard=$((10#$1))
  if ((shard > total_shards)); then
    die "shard ${shard} is outside 1..${total_shards}"
  fi
}

controller_pattern() {
  printf '%s%s' "${test_name_prefix}" "${controller_name_classes[$1 - 1]}"
}

load_packages() {
  if ! go list ./... > "${work_dir}/go-list.txt"; then
    die "go list ./... failed"
  fi
  awk 'index($0, "/e2e") == 0 && NF > 0' "${work_dir}/go-list.txt" | sort > "${work_dir}/packages.txt"
  mapfile -t packages < "${work_dir}/packages.txt"
  if ((${#packages[@]} == 0)); then
    die "go list ./... returned no non-E2E packages"
  fi
  if ! grep -Fqx -- "${controller_package}" "${work_dir}/packages.txt"; then
    die "go list ./... did not return ${controller_package}"
  fi
}

assign_packages() {
  local package relative seconds entry best candidate
  local -a weighted=() loads=()
  for package in "${packages[@]}"; do
    if [[ "${package}" == "${controller_package}" ]]; then
      continue
    fi
    relative="${package#"${module}"/}"
    seconds="${package_ci_seconds[${relative}]:-${default_package_seconds}}"
    printf -v entry '%s %s' "${seconds}" "${package}"
    weighted+=("${entry}")
  done
  : > "${work_dir}/weighted.txt"
  if ((${#weighted[@]} > 0)); then
    printf '%s\n' "${weighted[@]}" > "${work_dir}/weighted.txt"
  fi
  sort -k1,1nr -k2,2 "${work_dir}/weighted.txt" > "${work_dir}/weighted-sorted.txt"
  for ((candidate = controller_shards + 1; candidate <= total_shards; candidate++)); do
    loads[candidate]=0
  done
  : > "${work_dir}/assignments.txt"
  while read -r seconds package; do
    best=$((controller_shards + 1))
    for ((candidate = best + 1; candidate <= total_shards; candidate++)); do
      if ((loads[candidate] < loads[best])); then
        best=${candidate}
      fi
    done
    loads[best]=$((loads[best] + seconds))
    printf '%s\t%s\t%s\n' "${best}" "${seconds}" "${package}" >> "${work_dir}/assignments.txt"
  done < "${work_dir}/weighted-sorted.txt"
}

shard_packages() {
  awk -F'\t' -v shard="$1" '$1 == shard { print $3 }' "${work_dir}/assignments.txt" > "${work_dir}/shard-packages.txt"
  mapfile -t selected < "${work_dir}/shard-packages.txt"
}

list_controller_tests() {
  local pattern="$1" output="$2"
  if ! go test -vet=off -list "${pattern}" "${controller_package}" > "${output}.raw"; then
    die "go test -list '${pattern}' ${controller_package} failed"
  fi
  awk -v prefix="${test_name_prefix}" 'NF == 1 && $1 ~ prefix { print $1 }' "${output}.raw" | sort -u > "${output}"
}

verify_partition() {
  local package owners index pattern count
  load_packages
  assign_packages

  awk -F'\t' '{ print $3 }' "${work_dir}/assignments.txt" > "${work_dir}/assigned.txt"
  printf '%s\n' "${controller_package}" >> "${work_dir}/assigned.txt"
  sort "${work_dir}/assigned.txt" | uniq -c > "${work_dir}/assigned-counts.txt"
  for package in "${packages[@]}"; do
    owners="$(awk -v package="${package}" '$2 == package { print $1 }' "${work_dir}/assigned-counts.txt")"
    if [[ "${owners}" != 1 ]]; then
      die "package ${package} is assigned ${owners:-0} times"
    fi
  done
  sort -u "${work_dir}/assigned.txt" > "${work_dir}/assigned-unique.txt"
  if ! cmp -s "${work_dir}/assigned-unique.txt" "${work_dir}/packages.txt"; then
    die "assigned packages differ from go list ./..."
  fi

  list_controller_tests . "${work_dir}/tests-all.txt"
  count=$(wc -l < "${work_dir}/tests-all.txt")
  if ((count == 0)); then
    die "go test -list found no tests in ${controller_package}"
  fi
  : > "${work_dir}/tests-matched.txt"
  for ((index = 1; index <= controller_shards; index++)); do
    pattern="$(controller_pattern "${index}")"
    if [[ "${pattern}" == */* ]]; then
      die "controller pattern ${pattern} contains a slash, which go test -run treats as a subtest separator"
    fi
    if ((${#pattern} > max_run_pattern_bytes)); then
      die "controller pattern ${index} is ${#pattern} bytes, over ${max_run_pattern_bytes}"
    fi
    list_controller_tests "${pattern}" "${work_dir}/tests-${index}.txt"
    if [[ ! -s "${work_dir}/tests-${index}.txt" ]]; then
      die "controller pattern ${pattern} matches no tests"
    fi
    cat "${work_dir}/tests-${index}.txt" >> "${work_dir}/tests-matched.txt"
  done
  sort "${work_dir}/tests-matched.txt" | uniq -d > "${work_dir}/tests-duplicated.txt"
  if [[ -s "${work_dir}/tests-duplicated.txt" ]]; then
    die "controller tests matched by more than one pattern: $(head -n 5 "${work_dir}/tests-duplicated.txt" | tr '\n' ' ')"
  fi
  sort -u "${work_dir}/tests-matched.txt" > "${work_dir}/tests-matched-unique.txt"
  if ! cmp -s "${work_dir}/tests-matched-unique.txt" "${work_dir}/tests-all.txt"; then
    comm -3 "${work_dir}/tests-all.txt" "${work_dir}/tests-matched-unique.txt" > "${work_dir}/tests-mismatched.txt"
    head -n 5 "${work_dir}/tests-mismatched.txt" >&2
    die "controller patterns do not cover exactly the tests go test -list reports"
  fi

  printf 'Verified %d non-E2E packages across %d shards; each package is assigned exactly once.\n' "${#packages[@]}" "${total_shards}"
  printf 'Verified %d %s test names; each is matched by exactly one controller pattern.\n' "${count}" "${controller_package}"
  for ((index = 1; index <= controller_shards; index++)); do
    pattern="$(controller_pattern "${index}")"
    printf '  shard %d: %s, -run %s (%d bytes), %d names\n' "${index}" "${controller_package}" "${pattern}" "${#pattern}" "$(wc -l < "${work_dir}/tests-${index}.txt")"
  done
  for ((index = controller_shards + 1; index <= total_shards; index++)); do
    shard_packages "${index}"
    if ((${#selected[@]} == 0)); then
      die "shard ${index} has no packages"
    fi
    printf '  shard %d: %d packages, %d recorded CI seconds\n' "${index}" "${#selected[@]}" \
      "$(awk -F'\t' -v shard="${index}" '$1 == shard { sum += $2 } END { print sum + 0 }' "${work_dir}/assignments.txt")"
  done
}

shard_targets() {
  load_packages
  if ((shard <= controller_shards)); then
    targets=(-run "$(controller_pattern "${shard}")" "${controller_package}")
    return
  fi
  assign_packages
  shard_packages "${shard}"
  if ((${#selected[@]} == 0)); then
    die "shard ${shard} of ${total_shards} has no packages"
  fi
  targets=("${selected[@]}")
}

merge_coverage() {
  local output="$1" profile header mode=''
  shift
  if (($# == 0)); then
    usage
  fi
  for profile in "$@"; do
    if [[ ! -s "${profile}" ]]; then
      die "coverage profile ${profile} is missing or empty"
    fi
    IFS= read -r header < "${profile}" || die "cannot read ${profile}"
    if [[ ! "${header}" =~ ^mode:\ (set|count|atomic)$ ]]; then
      die "coverage profile ${profile} does not start with a mode line"
    fi
    if [[ -z "${mode}" ]]; then
      mode="${BASH_REMATCH[1]}"
    elif [[ "${BASH_REMATCH[1]}" != "${mode}" ]]; then
      die "coverage profile ${profile} uses mode ${BASH_REMATCH[1]}, not ${mode}"
    fi
  done
  if ! awk -v mode="${mode}" '
    FNR == 1 { next }
    NF == 0 { next }
    NF != 3 || $3 !~ /^[0-9]+$/ || $1 !~ /:[0-9]+\.[0-9]+,[0-9]+\.[0-9]+$/ {
      printf "go-test-shard: malformed coverage line in %s: %s\n", FILENAME, $0 > "/dev/stderr"
      bad = 1
      exit 1
    }
    {
      key = $1 " " $2
      if (!(key in count)) {
        order[++blocks] = key
        count[key] = $3 + 0
      } else if (mode == "set") {
        if ($3 + 0 > count[key]) count[key] = $3 + 0
      } else {
        count[key] += $3
      }
    }
    END {
      if (bad) exit 1
      for (i = 1; i <= blocks; i++) print order[i], count[order[i]]
    }
  ' "$@" > "${work_dir}/blocks.txt"; then
    die "could not merge coverage profiles"
  fi
  {
    printf 'mode: %s\n' "${mode}"
    sort -s -t: -k1,1 "${work_dir}/blocks.txt"
  } > "${work_dir}/merged.out"
  cp "${work_dir}/merged.out" "${output}"
}

if (($# == 0)); then
  usage
fi

case "$1" in
  --verify-partition)
    if (($# > 2)); then
      usage
    fi
    parse_total "${2:-${GO_TEST_SHARDS:-6}}"
    verify_partition
    ;;
  --list)
    if (($# != 3)); then
      usage
    fi
    parse_total "$3"
    parse_shard "$2"
    shard_targets
    printf '%s\n' "${targets[@]}"
    ;;
  --merge-coverage)
    if (($# < 3)); then
      usage
    fi
    shift
    merge_coverage "$@"
    ;;
  -*)
    usage
    ;;
  *)
    if (($# < 2)); then
      usage
    fi
    parse_total "$2"
    parse_shard "$1"
    shift 2
    shard_targets
    go test "$@" "${targets[@]}"
    ;;
esac
