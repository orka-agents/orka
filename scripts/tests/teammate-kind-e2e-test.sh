#!/usr/bin/env bash
# shellcheck disable=SC2016
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script="${root}/scripts/teammate-kind-e2e.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/orka-teammate-kind-test.XXXXXX")"
trap 'rm -rf -- "${test_root}"' EXIT

mkdir -p "${test_root}/bin" "${test_root}/home/.orka"
printf 'server: http://127.0.0.1:1\n' >"${test_root}/home/.orka/config.yaml"
printf '{"issuer":"https://login.example.org","subject":"synthetic-owner-subject"}\n' >"${test_root}/owner.json"

cat >"${test_root}/bin/kubectl" <<'KUBECTL'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${STUB_ROOT}/kubectl.log"
case " $* " in
  *" config view "*) printf '{"clusters":[{"cluster":{"server":"%s"}}]}\n' "${STUB_API_SERVER}" ;;
  *" get nodes "*) printf '{"items":[{"spec":{"providerID":"kind://docker/%s/node"}}]}\n' "${STUB_NODE_CLUSTER}" ;;
  *" get namespace "*) printf '{"metadata":{},"status":{"phase":"Active"}}\n' ;;
  *" get teammates.core.orka.ai -o name "*) ;;
  *" get providers.core.orka.ai "*)
    printf '{"spec":{"baseURL":"%s","defaultModel":"local-model"},"status":{"ready":true}}\n' "${STUB_PROVIDER_URL}"
    ;;
  *" get deployments.apps "*)
    printf '{"items":[{"spec":{"template":{"spec":{"containers":[{"args":["--upstream-base-url=%s"]}]}}}}]}\n' "${STUB_UPSTREAM_URL}"
    ;;
  *) exit 1 ;;
esac
KUBECTL

cat >"${test_root}/bin/orka" <<'ORKA'
#!/usr/bin/env bash
if [[ -n "${ORKA_TOKEN:-}" || -n "${KUBECONFIG:-}" ]]; then exit 9; fi
case " $* " in
  *" teammate send --help "*) ;;
  *" auth whoami "*) cat "${HOME}/whoami.json" ;;
  *) exit 1 ;;
esac
ORKA
chmod +x "${test_root}/bin/kubectl" "${test_root}/bin/orka"

run_script() {
  : >"${test_root}/kubectl.log"
  env PATH="${test_root}/bin:${PATH}" TMPDIR="${test_root}" STUB_ROOT="${test_root}" \
    STUB_API_SERVER=https://127.0.0.1:6443 STUB_NODE_CLUSTER=example \
    STUB_PROVIDER_URL=http://models.backend.svc:11434/v1 \
    STUB_UPSTREAM_URL=http://models.backend.svc.cluster.local:11434 \
    ORKA_TOKEN=must-not-reach-the-cli KUBECONFIG="${test_root}/kubeconfig" \
    TEAMMATE_E2E=1 TEAMMATE_E2E_CONTEXT=kind-example TEAMMATE_E2E_NAMESPACE=teammate-test \
    TEAMMATE_E2E_OWNER_FILE="${test_root}/owner.json" TEAMMATE_E2E_CLI="${test_root}/bin/orka" \
    TEAMMATE_E2E_CLI_HOME="${test_root}/home" TEAMMATE_E2E_SERVER=http://127.0.0.1:18080 \
    TEAMMATE_E2E_PROVIDER=local "$@" bash "${script}" >"${test_root}/output" 2>&1
}

fail() {
  printf 'not ok - %s\n' "$1" >&2
  cat "${test_root}/output" >&2
  exit 1
}

expect_refusal() {
  local label="$1" message="$2"
  shift 2
  if run_script "$@"; then fail "${label} was accepted"; fi
  grep -Fq -- "${message}" "${test_root}/output" || fail "${label} did not report: ${message}"
  if grep -Fq -e login.example.org -e synthetic-owner-subject -e another-subject "${test_root}/output"; then
    fail "${label} printed an identity"
  fi
  if grep -Eq '(^| )(create|apply|patch|replace|delete|edit|label|annotate)( |$)' "${test_root}/kubectl.log"; then
    fail "${label} changed the cluster"
  fi
  printf 'ok - %s\n' "${label}"
}

expect_no_kubectl() {
  if [[ -s "${test_root}/kubectl.log" ]]; then fail "$1 reached the cluster"; fi
}

printf '{"issuer":"https://login.example.org","subject":"another-subject"}\n' >"${test_root}/home/whoami.json"

expect_refusal "missing opt-in" "set TEAMMATE_E2E=1" TEAMMATE_E2E=
expect_no_kubectl "missing opt-in"
expect_refusal "missing context" "TEAMMATE_E2E_CONTEXT is required" TEAMMATE_E2E_CONTEXT=
expect_no_kubectl "missing context"
expect_refusal "context outside kind" "must name a kind context" TEAMMATE_E2E_CONTEXT=production
expect_no_kubectl "context outside kind"
expect_refusal "default namespace" "must be a dedicated test namespace" TEAMMATE_E2E_NAMESPACE=default
expect_no_kubectl "default namespace"
expect_refusal "plain HTTP to another host" "TEAMMATE_E2E_SERVER must be" TEAMMATE_E2E_SERVER=http://orka.example.org
expect_no_kubectl "plain HTTP to another host"
expect_refusal "remote API server" "does not use a loopback API server" STUB_API_SERVER=https://cluster.example.org:6443
expect_refusal "different kind cluster" "do not belong to the kind cluster" STUB_NODE_CLUSTER=other
expect_refusal "different model backend" "must name a local model backend" STUB_UPSTREAM_URL=http://gateway.backend.svc:1337
expect_refusal "hosted model backend" "must name a local model backend" \
  STUB_PROVIDER_URL=https://models.example.org/v1 STUB_UPSTREAM_URL=https://models.example.org
expect_refusal "different signed-in person" "is not the owner"

printf '{"issuer":"https://login.example.org","subject":"synthetic-owner-subject","transaction":{"id":"one"}}\n' \
  >"${test_root}/home/whoami.json"
expect_refusal "context token" "is not the owner"

check_pair() {
  jq -ne --arg kind "$1" '[{kind:"message",text:"question"},{kind:$kind,text:"answer"}]' |
    jq -e --arg text question --arg marker "$2" -f "${root}/scripts/lib/teammate-entry.jq" >/dev/null
}
check_pair reply "" || fail "valid answer rejected"
check_pair reply "answer" || fail "expected marker rejected"
if check_pair notice ""; then fail "a failure notice passed as a reply"; fi
if check_pair reply missing; then fail "missing marker accepted"; fi
printf 'ok - only successful replies pass the disclosure check\n'
