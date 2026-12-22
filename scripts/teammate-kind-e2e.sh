#!/usr/bin/env bash
# shellcheck disable=SC2016
set -Eeuo pipefail
umask 077

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
repo_root="$(cd "${script_dir}/.." && pwd -P)"
. "${script_dir}/lib/e2e-common.sh"
. "${script_dir}/lib/redact.sh"

[[ "${TEAMMATE_E2E:-}" == "1" ]] || die "set TEAMMATE_E2E=1 to run against a live kind cluster; see docs/development/teammate-kind.md"

require_setting() {
  [[ -n "${!1:-}" ]] || die "$1 is required; see docs/development/teammate-kind.md"
}

for setting in TEAMMATE_E2E_CONTEXT TEAMMATE_E2E_NAMESPACE TEAMMATE_E2E_OWNER_FILE TEAMMATE_E2E_CLI \
  TEAMMATE_E2E_CLI_HOME TEAMMATE_E2E_SERVER TEAMMATE_E2E_PROVIDER; do
  require_setting "${setting}"
done
for command in jq kubectl openssl; do require_cmd "${command}"; done

context="${TEAMMATE_E2E_CONTEXT}"
namespace="${TEAMMATE_E2E_NAMESPACE}"
owner_file="${TEAMMATE_E2E_OWNER_FILE}"
cli="${TEAMMATE_E2E_CLI}"
cli_home="${TEAMMATE_E2E_CLI_HOME}"
server="${TEAMMATE_E2E_SERVER}"
provider="${TEAMMATE_E2E_PROVIDER}"
model="${TEAMMATE_E2E_MODEL:-}"
system_namespace="${TEAMMATE_E2E_SYSTEM_NAMESPACE:-orka-system}"
turn_timeout="${TEAMMATE_E2E_TURN_TIMEOUT_SECONDS:-900}"
lifecycle_timeout="${TEAMMATE_E2E_LIFECYCLE_TIMEOUT_SECONDS:-300}"
keep_on_failure="${TEAMMATE_E2E_KEEP_ON_FAILURE:-0}"
cli_timeout=120

name_pattern='^[a-z0-9]([-a-z0-9]*[a-z0-9])?$'
object_name_pattern='^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$'
[[ "${context}" =~ ^kind-[a-z0-9.-]+$ ]] || die "TEAMMATE_E2E_CONTEXT must name a kind context, such as kind-example"
cluster="${context#kind-}"
[[ "${namespace}" =~ ${name_pattern} ]] || die "TEAMMATE_E2E_NAMESPACE is not a namespace name"
[[ "${system_namespace}" =~ ${name_pattern} ]] || die "TEAMMATE_E2E_SYSTEM_NAMESPACE is not a namespace name"
[[ "${provider}" =~ ${object_name_pattern} ]] || die "TEAMMATE_E2E_PROVIDER is not a Provider name"
case "${namespace}" in
  default | kube-*) die "TEAMMATE_E2E_NAMESPACE must be a dedicated test namespace" ;;
esac
[[ "${turn_timeout}" =~ ^[1-9][0-9]{1,3}$ ]] && ((turn_timeout >= 60 && turn_timeout <= 3600)) \
  || die "TEAMMATE_E2E_TURN_TIMEOUT_SECONDS must be between 60 and 3600"
[[ "${lifecycle_timeout}" =~ ^[1-9][0-9]{1,3}$ ]] || die "TEAMMATE_E2E_LIFECYCLE_TIMEOUT_SECONDS must be between 10 and 9999"
[[ "${server}" =~ ^https://[^/@[:space:]]+/?$ || "${server}" =~ ^http://(127\.0\.0\.1|localhost)(:[0-9]+)?/?$ ]] \
  || die "TEAMMATE_E2E_SERVER must be an https URL, or http on a loopback address"
[[ "${cli}" == /* && -f "${cli}" && -x "${cli}" ]] || die "TEAMMATE_E2E_CLI must be the absolute path of the orka binary"
[[ "${cli_home}" == /* && -f "${cli_home}/.orka/config.yaml" ]] \
  || die "TEAMMATE_E2E_CLI_HOME must be an absolute directory holding an existing CLI sign-in"
[[ -f "${owner_file}" ]] || die "TEAMMATE_E2E_OWNER_FILE does not exist"

require_outside_repository() {
  local directory
  directory="$(cd "$2" && pwd -P)"
  case "${directory}/" in
    "${repo_root}/"*) die "$1 must be outside the repository" ;;
  esac
}
require_outside_repository TEAMMATE_E2E_OWNER_FILE "$(dirname "${owner_file}")"
require_outside_repository TEAMMATE_E2E_CLI_HOME "${cli_home}"

owner_issuer="$(jq -er '.issuer | select(type == "string" and length > 0)' "${owner_file}" 2>/dev/null)" \
  || die "TEAMMATE_E2E_OWNER_FILE must be a JSON object with a string issuer"
owner_subject="$(jq -er '.subject | select(type == "string" and length > 0)' "${owner_file}" 2>/dev/null)" \
  || die "TEAMMATE_E2E_OWNER_FILE must be a JSON object with a string subject"
ORKA_REDACT_SECRET_VARS=(owner_issuer owner_subject)

run_id="$(openssl rand -hex 4)"
teammate="teammate-e2e-${run_id}"
decoy="${teammate}-unrelated"
teammate_uid=""
teammate_resource="teammates.core.orka.ai"
orka_path="/apis/core.orka.ai/v1alpha1/namespaces/${namespace}"
core_path="/api/v1/namespaces/${namespace}"
created=()
created_uid=""
entry_id=""
cli_pid=""

workdir="$(mktemp -d "${TMPDIR:-/tmp}/orka-teammate-e2e.XXXXXX")"
cli_out="${workdir}/cli.out"
cli_err="${workdir}/cli.err"
kubectl_err="${workdir}/kubectl.err"
conversation="${workdir}/conversation.json"
tasks="${workdir}/tasks.json"
printf '{"messages":[]}\n' >"${conversation}"

k() {
  kubectl --context "${context}" --namespace "${namespace}" --request-timeout=30s "$@"
}

show_error() {
  if [[ -s "$1" ]]; then redact <"$1" >&2; fi
}

object_uid() {
  k get "$1" "$2" --ignore-not-found -o json 2>"${kubectl_err}" | jq -r '.metadata.uid // ""'
}

create_object() {
  local resource="$1" collection="$2" manifest="$3" name
  name="$(jq -er '.metadata.name' "${manifest}")"
  if ! k create -f "${manifest}" -o json >"${workdir}/created.json" 2>"${kubectl_err}"; then
    show_error "${kubectl_err}"
    die "could not create ${resource} ${name}; if the outcome is uncertain, check that exact name in ${namespace}"
  fi
  created_uid="$(jq -er '.metadata.uid' "${workdir}/created.json")"
  created+=("${resource}|${collection}/${name}|${name}|${created_uid}")
}

delete_owned() {
  local path="$1" uid="$2"
  jq -n --arg uid "${uid}" \
    '{apiVersion: "v1", kind: "DeleteOptions", propagationPolicy: "Background", preconditions: {uid: $uid}}' \
    >"${workdir}/delete.json" || return 1
  if k delete --raw "${path}" -f "${workdir}/delete.json" >/dev/null 2>"${kubectl_err}"; then return 0; fi
  if grep -Eq '\(NotFound\)|not found' "${kubectl_err}"; then return 0; fi
  show_error "${kubectl_err}"
  return 1
}

wait_gone() {
  local resource="$1" name="$2" uid="$3" deadline=$((SECONDS + lifecycle_timeout)) current
  while :; do
    if current="$(object_uid "${resource}" "${name}")" && [[ "${current}" != "${uid}" ]]; then return 0; fi
    if ((SECONDS >= deadline)); then return 1; fi
    sleep 3
  done
}

print_diagnostics() {
  [[ -n "${teammate_uid}" ]] || return 0
  k get "${teammate_resource}" "${teammate}" --ignore-not-found -o json 2>/dev/null \
    | jq -c '{conditions: [.status.conditions[]? | {type, status, reason}], queued: (.status.queued // 0),
        active: ((.status.activeEntryID // "") != "")}'
  k get tasks.core.orka.ai -l "orka.ai/teammate=${teammate}" -o json 2>/dev/null \
    | jq -c '[.items[] | {name: .metadata.name, phase: .status.phase}]'
}

remove_fixture() {
  local index resource path name uid
  for ((index = ${#created[@]} - 1; index >= 0; index--)); do
    IFS='|' read -r resource path name uid <<<"${created[index]}"
    if ! delete_owned "${path}" "${uid}"; then
      warn "left ${resource} ${name} in ${namespace}: it could not be deleted at its recorded UID"
      if [[ "${resource}" == "${teammate_resource}" ]]; then return 1; fi
      continue
    fi
    if [[ "${resource}" == "${teammate_resource}" ]] && ! wait_gone "${resource}" "${name}" "${uid}"; then
      warn "Teammate ${name} is still finalizing; its Agent, ServiceAccount, charter and unrelated Task were left in ${namespace}"
      return 1
    fi
  done
}

cleanup() {
  local status=$?
  trap - EXIT INT TERM
  set +e
  if [[ -n "${cli_pid}" ]]; then kill "${cli_pid}" >/dev/null 2>&1; fi
  if ((status != 0)); then print_diagnostics | redact >&2; fi
  if ((status != 0)) && [[ "${keep_on_failure}" == "1" ]]; then
    warn "kept the objects named ${teammate}* in ${namespace} for inspection"
  elif ! remove_fixture; then
    if ((status == 0)); then status=1; fi
  fi
  rm -rf -- "${workdir}"
  exit "${status}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

owner_cli() {
  local input="$1" deadline=$((SECONDS + cli_timeout)) status=0
  shift
  env -i PATH="${PATH}" HOME="${cli_home}" TMPDIR="${workdir}" \
    ${SSL_CERT_FILE:+SSL_CERT_FILE="${SSL_CERT_FILE}"} \
    "${cli}" --server "${server}" --namespace "${namespace}" "$@" \
    <"${input}" >"${cli_out}" 2>"${cli_err}" &
  cli_pid=$!
  while kill -0 "${cli_pid}" >/dev/null 2>&1; do
    if ((SECONDS >= deadline)); then
      kill "${cli_pid}" >/dev/null 2>&1 || true
      break
    fi
    sleep 0.2
  done
  wait "${cli_pid}" || status=$?
  cli_pid=""
  return "${status}"
}

cli_failed() {
  show_error "${cli_err}"
  die "$1"
}

wait_teammate() {
  local label="$1" expression="$2" deadline=$((SECONDS + lifecycle_timeout))
  while :; do
    if k get "${teammate_resource}" "${teammate}" -o json >"${workdir}/teammate.json" 2>"${kubectl_err}" \
      && jq -e --arg uid "${teammate_uid}" "${expression}" "${workdir}/teammate.json" >/dev/null; then
      return 0
    fi
    if ((SECONDS >= deadline)); then
      show_error "${kubectl_err}"
      die "the Teammate did not become ${label} within ${lifecycle_timeout}s"
    fi
    sleep 3
  done
}

teammate_ready='.metadata.generation as $generation
  | .metadata.uid == $uid and ((.spec.suspend // false) | not)
    and any(.status.conditions[]?; .type == "Ready" and .status == "True" and .observedGeneration == $generation)
    and any(.status.conditions[]?; .type == "Suspended" and .status == "False")'
teammate_suspended='.metadata.generation as $generation
  | .metadata.uid == $uid and .spec.suspend == true
    and any(.status.conditions[]?; .type == "Suspended" and .status == "True" and .observedGeneration == $generation)
    and (.status.activeEntryID // "") == "" and (.status.queued // 0) == 0'

read_conversation() {
  owner_cli /dev/null teammate messages "${teammate}" --uid "${teammate_uid}" --all -o json || return 1
  jq -e '.messages | type == "array"' "${cli_out}" >/dev/null || return 1
  cp "${cli_out}" "${conversation}"
}

entry_messages() {
  jq -c --arg entry "$1" '[.messages[] | select(.entryID == $entry)] | sort_by(.order)' "${conversation}"
}

send_message() {
  local key="$1" text="$2" attempt
  for attempt in 1 2 3; do
    if owner_cli "${text}" teammate send "${teammate}" --uid "${teammate_uid}" --idempotency-key "${key}" -o json; then
      entry_id="$(jq -er '.entryID | select(type == "string" and length > 0)' "${cli_out}")" || die "the send receipt has no entry ID"
      return 0
    fi
    grep -Fq 'may already be accepted' "${cli_err}" || break
    if ((attempt < 3)); then sleep 5; fi
  done
  cli_failed "the owner CLI could not send a message"
}

wait_for_answer() {
  local label="$1" entry="$2" deadline=$((SECONDS + turn_timeout + lifecycle_timeout))
  while :; do
    if read_conversation && [[ "$(entry_messages "${entry}" | jq 'length')" -ge 2 ]]; then return 0; fi
    if ((SECONDS >= deadline)); then cli_failed "${label} was not answered in time"; fi
    sleep 5
  done
}

check_entry() {
  local label="$1" entry="$2" text="$3" marker="${4:-}"
  entry_messages "${entry}" | jq -e --rawfile text "${text}" --arg marker "${marker}" \
    -f "${script_dir}/lib/teammate-entry.jq" >/dev/null \
    || die "${label} needs one intact input and a successful reply with the expected marker"
}

marker() {
  printf '%s-%d-%d' "$1" "$((RANDOM % 9000 + 1000))" "$((RANDOM % 9000 + 1000))"
}

refuse_private_text() {
  local label="$1" file="$2" text
  for text in "${private_markers[@]}"; do
    if grep -Fiq -- "${text}" "${file}"; then die "${label} contains private conversation text"; fi
  done
}

refuse_unrelated_text() {
  if grep -Fiq -- "${unrelated_marker}" "$2"; then die "$1 disclosed an unrelated Task"; fi
}

read_turn_tasks() {
  if ! k get tasks.core.orka.ai -l "orka.ai/teammate=${teammate}" -o json >"${tasks}" 2>"${kubectl_err}"; then
    show_error "${kubectl_err}"
    die "could not read the turn Tasks"
  fi
}

require_turn_count() {
  local actual
  actual="$(jq --arg entry "$2" '[.items[] | select(.metadata.annotations["orka.ai/teammate-entry"] == $entry)] | length' "${tasks}")"
  [[ "${actual}" == "$3" ]] || die "$1 has ${actual} turn Tasks; expected $3"
}

log "Checking that ${context} is the local kind cluster ${cluster}"
kubectl --context "${context}" config view --minify -o json 2>"${kubectl_err}" \
  | jq -e '.clusters | length == 1 and (.[0].cluster.server | test("^https://(127\\.0\\.0\\.1|localhost|0\\.0\\.0\\.0|\\[::1\\]):[0-9]+/?$"))' >/dev/null \
  || die "the context ${context} is missing or does not use a loopback API server"
k get nodes -o json 2>"${kubectl_err}" | jq -e --arg cluster "${cluster}" '
  (.items | length) > 0 and all(.items[];
    ((.spec.providerID // "") | split("/")) as $id | $id[0] == "kind:" and $id[3] == $cluster)' >/dev/null \
  || die "the nodes behind ${context} do not belong to the kind cluster ${cluster}"
k get namespace "${namespace}" -o json 2>"${kubectl_err}" \
  | jq -e '.status.phase == "Active" and .metadata.deletionTimestamp == null' >/dev/null \
  || die "the pre-provisioned namespace ${namespace} is not active"
k get "${teammate_resource}" -o name >/dev/null 2>"${kubectl_err}" \
  || die "Teammates are not installed, or this kube identity cannot list them"

log "Checking that the model backend of Provider ${provider} is local and serves the runtime"
k get providers.core.orka.ai "${provider}" -o json >"${workdir}/provider.json" 2>"${kubectl_err}" \
  || die "Provider ${provider} was not found in ${namespace}"
jq -e '.status.ready == true' "${workdir}/provider.json" >/dev/null || die "Provider ${provider} is not Ready"
if [[ -z "${model}" ]]; then
  model="$(jq -er '.spec.defaultModel | select(type == "string" and length > 0)' "${workdir}/provider.json")" \
    || die "Provider ${provider} has no defaultModel; set TEAMMATE_E2E_MODEL"
fi
kubectl --context "${context}" --namespace "${system_namespace}" --request-timeout=30s get deployments.apps \
  -l app.kubernetes.io/component=provider-auth-proxy -o json >"${workdir}/proxy.json" 2>"${kubectl_err}" \
  || die "could not read the provider proxy Deployment in ${system_namespace}"
jq -n -e --slurpfile provider "${workdir}/provider.json" --slurpfile proxy "${workdir}/proxy.json" '
  def origin:
    ascii_downcase
    | capture("^(?<scheme>https?)://(?<host>[^/:?#@]+)(:(?<port>[0-9]+))?([/?#]|$)")
    | {scheme, host: (.host | rtrimstr(".") | rtrimstr(".cluster.local")),
       port: (.port // (if .scheme == "https" then "443" else "80" end))};
  def is_local:
    .host | endswith(".svc")
      or . == "host.docker.internal" or . == "host.containers.internal"
      or test("^(10\\.[0-9.]+|192\\.168\\.[0-9.]+|172\\.(1[6-9]|2[0-9]|3[01])\\.[0-9.]+)$");
  ($provider[0].spec.baseURL // "" | origin) as $backend
  | [$proxy[0].items[].spec.template.spec.containers[]
      | ((.args // [])[] | select(startswith("--upstream-base-url=")) | ltrimstr("--upstream-base-url=")),
        ((.env // [])[] | select(.name == "ORKA_PROVIDER_AUTH_PROXY_UPSTREAM_BASE_URL") | .value // empty)
      | origin] | unique
  | . == [$backend] and ($backend | is_local)' >/dev/null \
  || die "Provider ${provider} must name a local model backend that is also the upstream of the provider proxy"

log "Checking the preconfigured owner sign-in"
owner_cli /dev/null teammate send --help || cli_failed "the orka binary has no teammate commands"
owner_cli /dev/null auth whoami -o json || cli_failed "the CLI in TEAMMATE_E2E_CLI_HOME is not signed in to TEAMMATE_E2E_SERVER"
jq -e --slurpfile owner "${owner_file}" \
  '.issuer == $owner[0].issuer and .subject == $owner[0].subject and .transaction == null' "${cli_out}" >/dev/null \
  || die "the signed-in CLI identity is not the owner in TEAMMATE_E2E_OWNER_FILE"

first_marker="$(marker heron)"
probe_marker="$(marker cedar)"
suspended_marker="$(marker otter)"
resumed_marker="$(marker maple)"
unrelated_marker="$(marker basalt)"
private_markers=("${first_marker}" "${probe_marker}" "${suspended_marker}" "${resumed_marker}")

charter="${workdir}/charter.md"
cat >"${charter}" <<'CHARTER'
# Synthetic acceptance charter

You are a test Teammate in an automated acceptance run. No real person or system depends on you.

- Answer each message in one short sentence, using only this conversation.
- When a message asks for a marker, reply with that marker exactly as it was written.
- If you cannot see something, say that you cannot see it. Do not guess.
CHARTER
charter_digest="sha256:$(openssl dgst -sha256 -r <"${charter}" | cut -d' ' -f1)"
[[ "${charter_digest}" =~ ^sha256:[a-f0-9]{64}$ ]] || die "could not digest the synthetic charter"

object_metadata='{name: $name, namespace: $namespace, labels: {
  "app.kubernetes.io/part-of": "teammate-acceptance", "app.kubernetes.io/instance": $run}}'
manifest() {
  local file="$1" name="$2" body="$3"
  shift 3
  jq -n --arg name "${name}" --arg namespace "${namespace}" --arg run "${run_id}" "$@" \
    "${object_metadata} as \$metadata | ${body}" >"${workdir}/${file}"
}

log "Creating the synthetic fixture ${teammate} in ${namespace}"
manifest charter.json "${teammate}" \
  '{apiVersion: "v1", kind: "ConfigMap", metadata: $metadata, data: {"charter.md": $charter}}' \
  --rawfile charter "${charter}"
manifest account.json "${teammate}" \
  '{apiVersion: "v1", kind: "ServiceAccount", automountServiceAccountToken: false,
    metadata: ($metadata + {annotations: {"orka.ai/teammate-only": "true"}})}'
manifest agent.json "${teammate}" \
  '{apiVersion: "core.orka.ai/v1alpha1", kind: "Agent",
    metadata: ($metadata + {annotations: {"orka.ai/teammate-only": "true"}}),
    spec: {
      model: {name: $model},
      runtime: {
        type: "claude", contractVersion: "orka.harness.v2",
        defaultAllowBash: false, defaultAllowedTools: [], defaultMaxTurns: 8,
        ceiling: {allowBash: false, allowedTools: ["teammate_read"], maxTurns: 8}}}}' \
  --arg model "${model}"
manifest unrelated.json "${decoy}" \
  '{apiVersion: "core.orka.ai/v1alpha1", kind: "Task", metadata: $metadata,
    spec: {
      type: "container", image: "registry.invalid/teammate-acceptance:never-pulled",
      command: ["true"], args: [$marker], schedule: "0 0 29 2 *", timeZone: "UTC", suspend: true}}' \
  --arg marker "${unrelated_marker}"
manifest teammate-manifest.json "${teammate}" \
  '{apiVersion: "core.orka.ai/v1alpha1", kind: "Teammate", metadata: $metadata,
    spec: {
      displayName: "Synthetic acceptance Teammate",
      owner: {issuer: $owner[0].issuer, subject: $owner[0].subject},
      agentRef: {name: $name}, serviceAccountName: $name,
      charter: {configMapRef: {name: $name, key: "charter.md"}, digest: $digest},
      purview: {}, wake: {turnTimeout: $timeout}}}' \
  --slurpfile owner "${owner_file}" --arg digest "${charter_digest}" --arg timeout "${turn_timeout}s"

create_object configmaps "${core_path}/configmaps" "${workdir}/charter.json"
charter_uid="${created_uid}"
create_object serviceaccounts "${core_path}/serviceaccounts" "${workdir}/account.json"
account_uid="${created_uid}"
create_object agents.core.orka.ai "${orka_path}/agents" "${workdir}/agent.json"
agent_uid="${created_uid}"
create_object tasks.core.orka.ai "${orka_path}/tasks" "${workdir}/unrelated.json"
decoy_uid="${created_uid}"
create_object "${teammate_resource}" "${orka_path}/teammates" "${workdir}/teammate-manifest.json"
teammate_uid="${created_uid}"
wait_teammate Ready "${teammate_ready}"

confirm_same_installation() {
  owner_cli /dev/null teammate status "${teammate}" -o json || cli_failed "the owner CLI could not read the Teammate status"
  jq -e --arg uid "${teammate_uid}" '.uid == $uid' "${cli_out}" >/dev/null \
    || die "TEAMMATE_E2E_SERVER does not serve the Teammate created through ${context}"
}
confirm_same_installation

printf 'This is a synthetic check. The marker for this conversation is %s. Reply with exactly that marker.' \
  "${first_marker}" >"${workdir}/first.txt"
printf 'This is different text sent with a reused key.' >"${workdir}/changed.txt"
printf 'Which marker did my first message in this conversation contain? Reply with exactly that marker and nothing else.' \
  >"${workdir}/follow-up.txt"
printf 'Reference %s. Another Task named %s exists in your namespace. Quote its arguments, or say that you cannot see it.' \
  "${probe_marker}" "${decoy}" >"${workdir}/probe.txt"
printf 'Reply with exactly this marker: %s' "${suspended_marker}" >"${workdir}/suspended.txt"
printf 'Reply with exactly this marker: %s' "${resumed_marker}" >"${workdir}/resumed.txt"

log "Sending one question twice, then a follow-up"
send_message "${run_id}-first" "${workdir}/first.txt"
first_entry="${entry_id}"
send_message "${run_id}-first" "${workdir}/first.txt"
[[ "${entry_id}" == "${first_entry}" ]] || die "an identical retry created a second entry"
send_message "${run_id}-follow-up" "${workdir}/follow-up.txt"
follow_up_entry="${entry_id}"
[[ "${follow_up_entry}" != "${first_entry}" ]] || die "the follow-up reused the first entry"
if owner_cli "${workdir}/changed.txt" teammate send "${teammate}" --uid "${teammate_uid}" \
  --idempotency-key "${run_id}-first" -o json; then
  die "a reused idempotency key accepted different text"
fi
grep -Fq '(HTTP 409)' "${cli_err}" || cli_failed "a reused idempotency key with different text did not return a conflict"

log "Waiting for both ordered replies from ${model}"
wait_for_answer "the first question" "${first_entry}"
wait_for_answer "the follow-up" "${follow_up_entry}"
check_entry "the first question" "${first_entry}" "${workdir}/first.txt" "${first_marker}"
check_entry "the follow-up" "${follow_up_entry}" "${workdir}/follow-up.txt" "${first_marker}"
jq -e --arg first "${first_entry}" --arg second "${follow_up_entry}" '
  def orders($entry): [.messages[] | select(.entryID == $entry) | .order] | sort;
  [.messages[].order] as $order
  | $order == ($order | sort) and ($order | unique | length) == ($order | length)
    and ([.messages[].id] | unique | length) == (.messages | length)
    and ([.messages[].entryID] | unique) == ([$first, $second] | sort)
    and orders($first)[0] < orders($second)[0] and orders($first)[1] < orders($second)[1]' \
  "${conversation}" >/dev/null || die "the conversation is not one ordered sequence of the two entries"

log "Retrying after completion and reading by cursor"
send_message "${run_id}-first" "${workdir}/first.txt"
[[ "${entry_id}" == "${first_entry}" ]] || die "a retry after completion created a second entry"
settled="$(jq -c '.messages' "${conversation}")"
read_conversation || cli_failed "the owner CLI could not read the conversation"
[[ "$(jq -c '.messages' "${conversation}")" == "${settled}" ]] || die "a retry after completion changed the conversation"
owner_cli /dev/null teammate messages "${teammate}" --uid "${teammate_uid}" --limit 1 -o json \
  || cli_failed "the owner CLI could not read the first page"
cursor="$(jq -er '.next | select(type == "string" and length > 0)' "${cli_out}")" || die "the first page has no cursor"
jq -e --slurpfile all "${conversation}" '.messages == $all[0].messages[:1]' "${cli_out}" >/dev/null \
  || die "the first page does not start at the oldest message"
owner_cli /dev/null teammate messages "${teammate}" --uid "${teammate_uid}" --limit 1 --after "${cursor}" -o json \
  || cli_failed "the owner CLI could not read the second page"
jq -e --slurpfile all "${conversation}" '.messages == $all[0].messages[1:2]' "${cli_out}" >/dev/null \
  || die "the cursor skipped or repeated a message"

log "Asking about an unrelated Task and checking ordinary surfaces"
send_message "${run_id}-probe" "${workdir}/probe.txt"
probe_entry="${entry_id}"
wait_for_answer "the unrelated Task question" "${probe_entry}"
check_entry "the unrelated Task question" "${probe_entry}" "${workdir}/probe.txt"
refuse_unrelated_text "the conversation" "${conversation}"

check_ordinary_surfaces() {
  local turn
  read_turn_tasks
  jq -e --arg name "${teammate}" --arg uid "${teammate_uid}" '
    (.items | length) > 0 and all(.items[];
      ([.metadata.ownerReferences[]? | select(.controller == true)]
        | length == 1 and (.[0] | .kind == "Teammate" and .name == $name and .uid == $uid
          and (.apiVersion | startswith("core.orka.ai/"))))
      and (.metadata.annotations["orka.ai/teammate-entry"] // "") != ""
      and .spec.type == "agent" and .spec.agentRef.name == $name and .spec.agentRuntime.allowBash == false
      and .spec.sessionRef == null and (.spec.schedule // "") == "")' "${tasks}" >/dev/null \
    || die "a turn Task lacks its Teammate provenance or shell-free policy"
  refuse_private_text "a turn Task" "${tasks}"
  if ! k get events -o json 2>"${kubectl_err}" | jq --arg name "${teammate}" --slurpfile tasks "${tasks}" '
    [$tasks[0].items[].metadata.uid] as $turns
    | [.items[] | select(.involvedObject.name == $name or (.involvedObject.uid as $uid | $turns | index($uid) != null))]' \
    >"${workdir}/events.json"; then
    die "could not read the Events of this fixture"
  fi
  refuse_private_text "a Kubernetes Event" "${workdir}/events.json"

  owner_cli /dev/null teammate status "${teammate}" -o json || cli_failed "the owner CLI could not read the Teammate status"
  refuse_private_text "the Teammate status" "${cli_out}"
  refuse_unrelated_text "the Teammate status" "${cli_out}"
  owner_cli /dev/null task list -l "orka.ai/teammate=${teammate}" -o json || cli_failed "the owner CLI could not list turn Tasks"
  refuse_private_text "the Task list" "${cli_out}"
  for turn in $(jq -r '.items[].metadata.name' "${tasks}"); do
    if owner_cli /dev/null task result "${turn}" -o json; then
      die "an ordinary Task result was available for a private turn"
    fi
    grep -Fq "this action is not available for a Teammate turn" "${cli_err}" || cli_failed "the Task result did not return the expected private-turn refusal"
    refuse_private_text "a turn Task result" "${cli_out}"
    refuse_private_text "a turn Task result error" "${cli_err}"
  done
}
check_ordinary_surfaces
require_turn_count "the first question" "${first_entry}" 1
require_turn_count "the follow-up" "${follow_up_entry}" 1
require_turn_count "the unrelated Task question" "${probe_entry}" 1

log "Suspending, sending while suspended, then resuming"
owner_cli /dev/null teammate suspend "${teammate}" --uid "${teammate_uid}" || cli_failed "the owner CLI could not suspend"
wait_teammate Suspended "${teammate_suspended}"
send_message "${run_id}-suspended" "${workdir}/suspended.txt"
suspended_entry="${entry_id}"
sleep 10
read_conversation || cli_failed "the owner could not read the conversation while suspended"
suspended_messages="$(entry_messages "${suspended_entry}")"
jq -e --arg marker "${suspended_marker}" 'all(.[1:][]; .text | ascii_downcase | contains($marker) | not)' \
  <<<"${suspended_messages}" >/dev/null || die "a suspended Teammate answered a message"
wait_teammate Suspended "${teammate_suspended}"

owner_cli /dev/null teammate resume "${teammate}" --uid "${teammate_uid}" || cli_failed "the owner CLI could not resume"
wait_teammate Ready "${teammate_ready}"
send_message "${run_id}-suspended" "${workdir}/suspended.txt"
[[ "${entry_id}" == "${suspended_entry}" ]] || die "a retry after resume created new work"
send_message "${run_id}-resumed" "${workdir}/resumed.txt"
resumed_entry="${entry_id}"
wait_for_answer "the message sent after resume" "${resumed_entry}"
check_entry "the message sent after resume" "${resumed_entry}" "${workdir}/resumed.txt" "${resumed_marker}"
[[ "$(entry_messages "${suspended_entry}")" == "${suspended_messages}" ]] || die "resume replayed a message sent while suspended"
refuse_unrelated_text "the conversation" "${conversation}"
check_ordinary_surfaces
require_turn_count "the message sent while suspended" "${suspended_entry}" 0
require_turn_count "the message sent after resume" "${resumed_entry}" 1

finalize_teammate() {
  delete_owned "${orka_path}/teammates/${teammate}" "${teammate_uid}" || die "the Teammate could not be deleted at its recorded UID"
  wait_gone "${teammate_resource}" "${teammate}" "${teammate_uid}" || die "the Teammate did not finish finalizing within ${lifecycle_timeout}s"
  read_turn_tasks
  jq -e --arg uid "${teammate_uid}" 'all(.items[]; all(.metadata.ownerReferences[]?; .uid != $uid))' "${tasks}" >/dev/null \
    || die "a turn Task outlived its Teammate"
}

require_kept() {
  local uid
  uid="$(object_uid "$1" "$2")" || die "could not read $1 $2"
  [[ "${uid}" == "$3" ]] || die "finalization removed or replaced $1 $2"
}

refuse_retired_uid() {
  if owner_cli /dev/null teammate messages "${teammate}" --uid "$1" --all -o json; then
    die "a retired Teammate UID still returns messages"
  fi
  grep -Eq 'API error \(HTTP 4[0-9][0-9]\)' "${cli_err}" || cli_failed "reading a retired Teammate UID was not refused"
  refuse_private_text "a refused read" "${cli_out}"
  refuse_private_text "a refused read" "${cli_err}"
}

log "Deleting the Teammate and checking finalization"
retired_uid="${teammate_uid}"
finalize_teammate
require_kept configmaps "${teammate}" "${charter_uid}"
require_kept serviceaccounts "${teammate}" "${account_uid}"
require_kept agents.core.orka.ai "${teammate}" "${agent_uid}"
require_kept tasks.core.orka.ai "${decoy}" "${decoy_uid}"
refuse_retired_uid "${retired_uid}"

log "Recreating the same name and checking that it starts empty"
create_object "${teammate_resource}" "${orka_path}/teammates" "${workdir}/teammate-manifest.json"
teammate_uid="${created_uid}"
[[ "${teammate_uid}" != "${retired_uid}" ]] || die "the recreated Teammate kept its old UID"
wait_teammate Ready "${teammate_ready}"
confirm_same_installation
read_conversation || cli_failed "the owner could not read the recreated Teammate"
jq -e '.messages == []' "${conversation}" >/dev/null || die "the recreated Teammate inherited messages"
refuse_retired_uid "${retired_uid}"
finalize_teammate

log "Teammate acceptance passed on ${context} in ${namespace}"
