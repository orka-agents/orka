#!/usr/bin/env bash
set -Eeuo pipefail

if [[ "${BASH_VERSINFO[0]}" -lt 4 ]]; then
  echo "error: storage-adapter-e2e.sh requires bash >= 4; found ${BASH_VERSION}" >&2
  exit 1
fi

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${repo_root}"
# shellcheck source=scripts/lib/e2e-common.sh
. scripts/lib/e2e-common.sh
# shellcheck source=scripts/lib/e2e-cleanup.sh
. scripts/lib/e2e-cleanup.sh
# shellcheck source=scripts/lib/image-reference.sh
. scripts/lib/image-reference.sh
# shellcheck source=scripts/lib/run-parallel.sh
. scripts/lib/run-parallel.sh

log() { printf '==> [%4ds] %s\n' "${SECONDS}" "$*" >&2; }

run_tag="$(printf '%s' "${GITHUB_RUN_ID:-local}-${GITHUB_RUN_ATTEMPT:-0}-$$" | tr -c 'a-z0-9-' '-')"
kind_tag="${STORAGE_E2E_KIND_TAG:-storage-adapter-${run_tag}}"
kindctl="${STORAGE_E2E_KINDCTL_BIN:-${repo_root}/.agents/skills/kindctl/bin/kindctl}"
keep_cluster="${STORAGE_E2E_KEEP_CLUSTER:-0}"
report_dir="${STORAGE_E2E_CLEANUP_REPORT_DIR:-}"
namespace=orka-system
release=orka
controller=orka-controller
controller_sa="system:serviceaccount:${namespace}:${release}"
adapter=storage-adapter
audience="orka.ai/storage/${adapter}"
runtime=storage-e2e-runtime
agent=storage-e2e-agent
image_tag="e2e-${run_tag}"
orka_image="${ORKA_IMAGE:-orka-storage-e2e/controller:${image_tag}}"
adapter_image="${ADAPTER_IMAGE:-orka-storage-e2e/storage-adapter-fixture:${image_tag}}"
adapter_manifest="${ADAPTER_MANIFEST:-${repo_root}/test/fixtures/storageadapter/manifest.yaml}"
runtime_image="orka-storage-e2e/harness-v2-fixture:${image_tag}"
in_tree_adapter=false
[[ -n "${ADAPTER_IMAGE:-}" || -n "${ADAPTER_MANIFEST:-}" ]] || in_tree_adapter=true

work_dir="$(mktemp -d "${TMPDIR:-/tmp}/storage-adapter-e2e.XXXXXX")"
cluster_created=false
images_pid=""
kubeconfig_scoped=false
cluster_name=""
declare -A port_forwards=()
declare -a timings=()

stop_port_forward() {
  local pid="${port_forwards[$1]:-}"
  [[ -z "${pid}" ]] || { kill "${pid}" 2>/dev/null || true; wait "${pid}" 2>/dev/null || true; }
  unset "port_forwards[$1]"
}

diagnostics() {
  warn "storage adapter E2E failed; cluster state follows"
  kubectl get pods -A -o wide >&2 || true
  kubectl -n "${namespace}" get tasks,agentruntimes,controllerepochs -o wide >&2 || true
  kubectl -n "${namespace}" get controllerepochs -o jsonpath='{range .items[*]}{.status}{"\n"}{end}' >&2 || true
  kubectl -n "${namespace}" logs "deployment/${controller}" --tail=200 >&2 || true
  kubectl -n "${namespace}" logs "deployment/${adapter}" --tail=100 >&2 || true
}

finish() {
  local status=$?
  trap - EXIT
  stop_parallel "${images_pid}"
  [[ "${status}" -eq 0 ]] || [[ "${kubeconfig_scoped}" != true ]] || diagnostics
  local name
  for name in "${!port_forwards[@]}"; do stop_port_forward "${name}"; done
  if [[ "${cluster_created}" == true && "${keep_cluster}" != 1 ]]; then
    log "deleting kind cluster ${cluster_name}"
    "${kindctl}" delete --tag "${kind_tag}" || status=1
    if [[ -n "${report_dir}" ]] && ! e2e_cleanup_kind "${cluster_name}" "${report_dir}"; then
      warn "kind teardown was not proved"
      status=1
    fi
  elif [[ "${cluster_created}" == true ]]; then
    log "kept cluster: export KUBECONFIG=$("${kindctl}" path --tag "${kind_tag}")"
  fi
  rm -rf -- "${work_dir}"
  if [[ "${status}" -eq 0 ]]; then
    printf '%s\n' "${timings[@]}" >&2
    log "storage adapter E2E passed in ${SECONDS}s"
  fi
  exit "${status}"
}
trap finish EXIT

step() {
  [[ -z "${current_step}" ]] ||
    timings+=("$(printf '  %-58s %5ds' "${current_step}" "$((SECONDS - step_started))")")
  current_step="$1"
  step_started="${SECONDS}"
  log "$1"
}
current_step=""
step_started=0

until_true() {
  local deadline=$((SECONDS + $1)) description="$2"
  shift 2
  until "$@"; do
    ((SECONDS < deadline)) || { warn "timed out waiting for ${description}"; return 1; }
    sleep 2
  done
}

start_port_forward() {
  local name="$1" target="$2" port="$3" log_file="${work_dir}/port-forward-$1.log"
  stop_port_forward "${name}"
  kubectl -n "${namespace}" port-forward "${target}" ":${port}" >"${log_file}" 2>&1 &
  port_forwards[${name}]=$!
  PORT_FORWARD_PORT=""
  local deadline=$((SECONDS + 30))
  until [[ -n "${PORT_FORWARD_PORT}" ]]; do
    PORT_FORWARD_PORT="$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) .*/\1/p' "${log_file}" | head -n1)"
    ((SECONDS < deadline)) || die "port-forward to ${target} did not start: $(cat "${log_file}")"
    [[ -n "${PORT_FORWARD_PORT}" ]] || sleep 1
  done
}

start_api() {
  start_port_forward api "deployment/${controller}" 8080
  api_port="${PORT_FORWARD_PORT}"
  until_true 60 "the controller API" curl -fsS -o /dev/null "http://127.0.0.1:${api_port}/healthz"
}

api() {
  local -a args=(-sS -o "${work_dir}/api-body" -D "${work_dir}/api-headers" -w '%{http_code}'
    -X "$1" -H "@${work_dir}/api-auth")
  [[ $# -lt 3 ]] || args+=(-H 'Content-Type: application/json' --data-binary "$3")
  API_STATUS="$(curl "${args[@]}" "http://127.0.0.1:${api_port}$2")" || API_STATUS=000
}

api_ok() {
  api "$@"
  [[ "${API_STATUS}" == 200 || "${API_STATUS}" == 201 ]] ||
    die "$1 $2 answered ${API_STATUS}: $(head -c 500 "${work_dir}/api-body")"
}

task_phase() { kubectl -n "${namespace}" get task "$1" -o jsonpath='{.status.phase}'; }

wait_task_succeeded() {
  local task="$1" deadline=$((SECONDS + ${2:-300})) phase
  while :; do
    phase="$(task_phase "${task}")"
    case "${phase}" in
      Succeeded) return 0 ;;
      Failed | Cancelled) die "Task ${task} ended ${phase}" ;;
    esac
    ((SECONDS < deadline)) || die "Task ${task} did not succeed (phase ${phase:-none})"
    sleep 2
  done
}

apply_task() {
  jq -n --arg name "$1" --arg ns "${namespace}" --arg agent "${agent}" --arg prompt "$2" \
    --argjson session "${3:-null}" '{apiVersion:"core.orka.ai/v1alpha1",kind:"Task",
      metadata:{name:$name,namespace:$ns},
      spec:({type:"agent",agentRef:{name:$agent},agentRuntime:{allowedTools:[]},prompt:$prompt,
        workspace:{intent:"read"}} + (if $session == null then {} else {sessionRef:$session} end))}' |
    kubectl apply -f - >/dev/null
}

controller_epoch() {
  kubectl -n "${namespace}" get controllerepochs \
    -o jsonpath='{.items[?(@.spec.name=="orka-controller")].status.epoch}'
}

render_adapter_manifest() {
  sed -e "s|@NAME@|${adapter}|g" -e "s|@NAMESPACE@|${namespace}|g" -e "s|@IMAGE@|${adapter_image}|g" \
    -e "s|@AUDIENCE@|${audience}|g" -e "s|@CONTROLLER_SERVICE_ACCOUNT@|${controller_sa}|g" \
    -e "s|@DATABASE@|$1|g" "${adapter_manifest}"
}

deploy_runtime() {
  local endpoint="http://${runtime}.${namespace}.svc.cluster.local:8080"
  runtime_epoch="$(controller_epoch)"
  [[ "${runtime_epoch}" =~ ^[1-9][0-9]*$ ]] || die "controller epoch is ${runtime_epoch:-missing}"
  cat >"${work_dir}/runtime.yaml" <<EOF
apiVersion: v1
kind: Secret
metadata:
  name: ${runtime}-auth
  namespace: ${namespace}
  labels: {orka.ai/agent-runtime-auth: "true", orka.ai/agent-runtime-name: ${runtime}}
  annotations: {orka.ai/agent-runtime-endpoint: "${endpoint}"}
stringData:
  controller-token: storage-e2e-controller-token-0000000001
  capability-secret: storage-e2e-capability-secret-00000001
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: ${runtime}, namespace: ${namespace}}
spec:
  replicas: 1
  strategy: {type: Recreate}
  selector: {matchLabels: {app.kubernetes.io/name: ${runtime}}}
  template:
    metadata: {labels: {app.kubernetes.io/name: ${runtime}}}
    spec:
      automountServiceAccountToken: false
      securityContext: {runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532, seccompProfile: {type: RuntimeDefault}}
      containers:
        - name: runtime
          image: ${runtime_image}
          imagePullPolicy: IfNotPresent
          env:
            - {name: ORKA_E2E_RUNTIME_NAME, value: ${runtime}}
            - {name: ORKA_E2E_CONTROLLER_EPOCH, value: "${runtime_epoch}"}
            - {name: ORKA_E2E_CONTROLLER_TOKEN, valueFrom: {secretKeyRef: {name: ${runtime}-auth, key: controller-token}}}
            - {name: ORKA_E2E_CAPABILITY_SECRET, valueFrom: {secretKeyRef: {name: ${runtime}-auth, key: capability-secret}}}
          ports: [{name: http, containerPort: 8080}]
          readinessProbe: {httpGet: {path: /v2/health, port: http}, periodSeconds: 2}
          securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: ["ALL"]}}
---
apiVersion: v1
kind: Service
metadata: {name: ${runtime}, namespace: ${namespace}}
spec:
  selector: {app.kubernetes.io/name: ${runtime}}
  ports: [{name: http, port: 8080, targetPort: http}]
EOF
  kubectl apply -f "${work_dir}/runtime.yaml" >/dev/null
  kubectl -n "${namespace}" rollout status "deployment/${runtime}" --timeout=3m >/dev/null
  "${work_dir}/e2ehelper" agent-runtime --name "${runtime}" --namespace "${namespace}" \
    --endpoint "${endpoint}" --auth-secret "${runtime}-auth" | kubectl apply -f - >/dev/null
  kubectl -n "${namespace}" annotate agentruntime "${runtime}" --overwrite \
    "storage-e2e.orka.ai/epoch=${runtime_epoch}" >/dev/null
  until_true 180 "AgentRuntime ${runtime} to pass conformance at epoch ${runtime_epoch}" runtime_ready
}

runtime_ready() {
  [[ "$(kubectl -n "${namespace}" get agentruntime "${runtime}" -o jsonpath='{.status.ready}/{.status.conditions[?(@.type=="Ready")].reason}/{.status.observedCapabilities.controllerEpoch}')" == "true/ConformancePassed/${runtime_epoch}" ]]
}

for command in curl docker go helm jq kind kubectl make openssl; do require_cmd "${command}"; done
[[ -x "${kindctl}" ]] || die "kindctl is not executable: ${kindctl}"
[[ -f "${adapter_manifest}" ]] || die "adapter manifest not found: ${adapter_manifest}"

build_helper() { go build -o "${work_dir}/e2ehelper" ./test/fixtures/storageadapter/e2ehelper; }
build_orka_image() { [[ -n "${ORKA_IMAGE:-}" ]] || make docker-build IMG="${orka_image}"; }
build_adapter_image() {
  [[ -n "${ADAPTER_IMAGE:-}" ]] ||
    docker build -q -t "${adapter_image}" -f test/fixtures/storageadapter/Dockerfile . >/dev/null
}
build_runtime_image() { docker build -q -t "${runtime_image}" -f cmd/orka-harness-v2-e2e-fixture/Dockerfile . >/dev/null; }

step "creating kind cluster (kindctl tag ${kind_tag}) while the images build"
run_parallel build_helper build_orka_image build_adapter_image build_runtime_image &
images_pid=$!
"${kindctl}" create --tag "${kind_tag}"
cluster_created=true
KUBECONFIG="$("${kindctl}" path --tag "${kind_tag}")"
export KUBECONFIG
scoped_context="$(kubectl config current-context)"
[[ "${scoped_context}" == kind-* ]] || die "scoped context is not a kind context: ${scoped_context}"
kubeconfig_scoped=true
cluster_name="${scoped_context#kind-}"
step "waiting for the images and the E2E helper"
wait "${images_pid}" || die "building the images or the E2E helper failed"
images_pid=""
for image in "${orka_image}" "${adapter_image}" "${runtime_image}"; do
  if docker image inspect "${image}" >/dev/null 2>&1; then "${kindctl}" load --tag "${kind_tag}" "${image}"; fi
done

step "deploying the storage adapter with a test CA"
bash scripts/lib/ensure-static-mode-namespace.sh kubectl "${namespace}" harness-v2
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=storage-e2e-ca" \
  -keyout "${work_dir}/ca.key" -out "${work_dir}/ca.crt" 2>/dev/null
issue_cert() {
  local name="$1" sans
  shift
  sans="$(printf 'DNS:%s,' "$@")"
  openssl req -newkey rsa:2048 -nodes -subj "/CN=$1" -keyout "${work_dir}/${name}.key" \
    -out "${work_dir}/${name}.csr" 2>/dev/null
  openssl x509 -req -in "${work_dir}/${name}.csr" -CA "${work_dir}/ca.crt" -CAkey "${work_dir}/ca.key" \
    -CAcreateserial -days 1 -extfile <(printf 'subjectAltName=%s\nextendedKeyUsage=serverAuth\n' "${sans%,}") \
    -out "${work_dir}/${name}.crt" 2>/dev/null
}
issue_cert "${adapter}" "${adapter}.${namespace}.svc" "${adapter}.${namespace}.svc.cluster.local"
kubectl -n "${namespace}" create secret generic "${adapter}-tls" --from-file=tls.crt="${work_dir}/${adapter}.crt" \
  --from-file=tls.key="${work_dir}/${adapter}.key" --from-file=ca.crt="${work_dir}/ca.crt" >/dev/null
kubectl -n "${namespace}" create secret generic "${adapter}-ca" --from-file=ca.crt="${work_dir}/ca.crt" >/dev/null
render_adapter_manifest orka.db | kubectl apply -f - >/dev/null

step "installing Orka with its storage bound to the adapter"
split_image_reference "${orka_image}"
jq -n --arg ns "${namespace}" --arg repo "${image_repository}" --arg tag "${image_tag_value}" \
  --arg digest "${image_digest}" --arg adapter "${adapter}" '{
  controller: {watchNamespace: $ns,
    image: {repository: $repo, tag: $tag, digest: $digest, pullPolicy: "IfNotPresent"},
    # No built-in ACP runtime runs here, so none is resolved at startup.
    acpRuntime: {codexImage: "", claudeImage: "", copilotImage: "", opencodeImage: ""}},
  storage: {
    bindings: {state: $adapter, artifacts: $adapter},
    adapters: {($adapter): {serviceRef: {name: $adapter, port: 8443},
      tls: {caSecretRef: {name: ($adapter + "-ca"), key: "ca.crt"}},
      clientAuth: {serviceAccountToken: {}}}},
    # Memory, security, AHP, auth sessions and connectors are not on the
    # wire yet; AHP, GitHub sign-in and connectors are off by default.
    experimental: {allowPartialWire: true}}}' >"${work_dir}/values.json"
helm install "${release}" manifest_staging/charts/orka -n "${namespace}" --values "${work_dir}/values.json" >/dev/null
kubectl -n "${namespace}" rollout status "deployment/${controller}" --timeout=10m
kubectl -n "${namespace}" logs "deployment/${controller}" >"${work_dir}/controller-start.log"
grep -q 'storage-allow-partial-wire is set' "${work_dir}/controller-start.log" ||
  die "the controller did not start on the partial wire"
kubectl -n "${namespace}" create token orka-client --duration=2h |
  sed 's/^/Authorization: Bearer /' >"${work_dir}/api-auth"
start_api

step "registering the deterministic runtime"
deploy_runtime
jq -n --arg ns "${namespace}" --arg agent "${agent}" --arg runtime "${runtime}" \
  '{apiVersion:"core.orka.ai/v1alpha1",kind:"Agent",metadata:{name:$agent,namespace:$ns},
    spec:{runtime:{runtimeRef:{name:$runtime}}}}' | kubectl apply -f - >/dev/null

step "running a model-free Task and reading it through the API"
apply_task storage-e2e-task "Return the deterministic result."
wait_task_succeeded storage-e2e-task
api_ok GET "/api/v1/tasks/storage-e2e-task?namespace=${namespace}"
api_ok GET "/api/v1/tasks/storage-e2e-task/result?namespace=${namespace}"
jq -e '.result | contains("deterministic external runtime result")' "${work_dir}/api-body" >/dev/null ||
  die "unexpected Task result: $(cat "${work_dir}/api-body")"
cp "${work_dir}/api-body" "${work_dir}/task-result.json"
api_ok GET "/api/v1/tasks/storage-e2e-task/events?namespace=${namespace}"
jq -e '.events | length > 0' "${work_dir}/api-body" >/dev/null || die "the Task has no execution events"
jq -c '[.events[].seq]' "${work_dir}/api-body" >"${work_dir}/task-events.json"
api_ok GET "/api/v1/tasks/storage-e2e-task/artifacts?namespace=${namespace}"
jq -e '.artifacts | type == "array"' "${work_dir}/api-body" >/dev/null || die "unexpected artifact list"

step "running two Session turns"
apply_task storage-e2e-turn-1 "First turn." '{"name":"storage-e2e-session","create":true,"append":true}'
wait_task_succeeded storage-e2e-turn-1
apply_task storage-e2e-turn-2 "Second turn." '{"name":"storage-e2e-session","create":false,"append":true}'
wait_task_succeeded storage-e2e-turn-2
api_ok GET "/api/v1/sessions/storage-e2e-session?namespace=${namespace}"
jq -e '.messageCount >= 4' "${work_dir}/api-body" >/dev/null ||
  die "the Session did not record both turns: $(jq -c '{messageCount,activeTask}' "${work_dir}/api-body")"
jq -c '{messageCount, transcript}' "${work_dir}/api-body" >"${work_dir}/session.json"
api_ok GET "/api/v1/sessions/storage-e2e-session/events?namespace=${namespace}"

step "refusing a token issued for another audience"
start_port_forward adapter "service/${adapter}" 8443
probe() {
  kubectl -n "${namespace}" create token "${release}" --audience="$1" --duration=10m >"${work_dir}/probe-token"
  "${work_dir}/e2ehelper" probe --address "127.0.0.1:${PORT_FORWARD_PORT}" \
    --server-name "${adapter}.${namespace}.svc" --ca "${work_dir}/ca.crt" --token-file "${work_dir}/probe-token"
}
outcome="$(probe "orka.ai/storage/another-adapter")"
[[ "${outcome}" == "refused AdapterAuthRefused" ]] || die "wrong-audience token: ${outcome}"
outcome="$(probe "${audience}")"
[[ "${outcome}" == accepted* ]] || die "right-audience token: ${outcome}"
stop_port_forward adapter

step "restarting the controller and reading everything again"
kubectl -n "${namespace}" rollout restart "deployment/${controller}" >/dev/null
kubectl -n "${namespace}" rollout status "deployment/${controller}" --timeout=10m
start_api
api_ok GET "/api/v1/tasks/storage-e2e-task/result?namespace=${namespace}"
cmp -s "${work_dir}/api-body" "${work_dir}/task-result.json" || die "the Task result changed across the restart"
api_ok GET "/api/v1/tasks/storage-e2e-task/events?namespace=${namespace}"
[[ "$(jq -c '[.events[].seq]' "${work_dir}/api-body")" == "$(cat "${work_dir}/task-events.json")" ]] ||
  die "the Task events changed across the restart"
api_ok GET "/api/v1/sessions/storage-e2e-session?namespace=${namespace}"
[[ "$(jq -c '{messageCount, transcript}' "${work_dir}/api-body")" == "$(cat "${work_dir}/session.json")" ]] ||
  die "the Session changed across the restart"
deploy_runtime

step "taking the adapter away: 503 with Retry-After, Tasks wait"
kubectl -n "${namespace}" scale "deployment/${adapter}" --replicas=0 >/dev/null
adapter_gone() { [[ -z "$(kubectl -n "${namespace}" get pods -l "app.kubernetes.io/name=${adapter}" -o name)" ]]; }
until_true 120 "the adapter Pods to stop" adapter_gone
unavailable() {
  api GET "/api/v1/tasks/storage-e2e-task?namespace=${namespace}"
  [[ "${API_STATUS}" == 503 ]] && grep -qi '^retry-after: [0-9]' "${work_dir}/api-headers"
}
until_true 60 "the API to answer 503 with Retry-After" unavailable
apply_task storage-e2e-outage "Run once storage is back."
waited_until=$((SECONDS + 45))
while ((SECONDS < waited_until)); do
  phase="$(task_phase storage-e2e-outage)"
  [[ -z "${phase}" || "${phase}" == Pending ]] || die "Task storage-e2e-outage reached ${phase} without storage"
  sleep 3
done
kubectl -n "${namespace}" scale "deployment/${adapter}" --replicas=1 >/dev/null
kubectl -n "${namespace}" rollout status "deployment/${adapter}" --timeout=3m
wait_task_succeeded storage-e2e-outage 600
api_ok GET "/api/v1/tasks/storage-e2e-outage/result?namespace=${namespace}"

if [[ "${in_tree_adapter}" == true ]]; then
  step "swapping the adapter's dataset: the installation holds"
  render_adapter_manifest swapped.db | kubectl apply -f - >/dev/null
  kubectl -n "${namespace}" rollout status "deployment/${adapter}" --timeout=3m
  dataset_changed() {
    [[ "$(kubectl -n "${namespace}" get controllerepochs \
      -o jsonpath='{.items[?(@.spec.name=="orka-controller")].status.storageRecovery.reason}')" == DatasetChanged ]]
  }
  until_true 300 "a DatasetChanged storage recovery hold" dataset_changed
fi
step "done"
