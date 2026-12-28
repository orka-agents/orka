#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
cd "$root"
fixture="$root/scripts/fixtures/human-approval-v2"
part="${HUMAN_APPROVAL_E2E_PART:-all}"
kindctl="$root/.agents/skills/kindctl/bin/kindctl"
run_id="approval-$(date +%s)-$$"
work="$root/bin/human-approval-v2-e2e/$run_id"
mkdir -p "$work/evidence" "$work/private"
chmod 700 "$work/private"
cluster=""
cluster_created=0
registry_created=0
builder_created=0
# shellcheck source=lib/kind-local-registry.sh
source "$root/scripts/lib/kind-local-registry.sh"
# shellcheck source=lib/deployment-rollout.sh
source "$root/scripts/lib/deployment-rollout.sh"

cleanup() {
  local status=$?
  trap - EXIT
  set +e
  if [[ -n "${images_pid:-}" ]]; then kill "$images_pid" 2>/dev/null; fi
  wait
  if [[ "$builder_created" == 1 ]]; then
    docker buildx rm --timeout 120s "$run_id" >/dev/null || status=1
  fi
  if [[ "$cluster_created" == 1 ]]; then
    if [[ -n "$cluster" ]]; then
      kubectl --context "kind-$cluster" -n orka-system get pods -o wide >"$work/evidence/pods.txt" 2>/dev/null
    fi
    "$kindctl" delete --tag "$run_id" || status=1
  fi
  if [[ "$registry_created" == 1 ]]; then
    orka_kind_registry_stop "$cluster" "$run_id" || status=1
  fi
  rm -rf -- "$work/private"
  printf 'Human approval E2E evidence: %s\n' "$work/evidence"
  exit "$status"
}
trap cleanup EXIT

images_pid=""
if [[ "${E2E_IMAGE_SUITE:-}" == approval ]]; then
  bash scripts/e2e-fetch-images.sh "${RUNNER_TEMP}/e2e-images" &
  images_pid=$!
  unset GH_TOKEN
fi

agentkit_revision=490bb6d6c968d0240f3034318e05f9561baf4334
foundry_revision=9f994c305989ffa63835b9f97dccd6c45426bdcc
checkout_source() {
  local name="$1" url="$2" revision="$3"
  git init -q "$work/$name"
  git -C "$work/$name" fetch --quiet --depth=1 "$url" "$revision"
  git -C "$work/$name" checkout --quiet --detach FETCH_HEAD
  [[ "$(git -C "$work/$name" rev-parse HEAD)" == "$revision" ]]
}
checkout_source agentkit https://github.com/sozercan/agentkit.git "$agentkit_revision" &
agentkit_checkout_pid=$!
checkout_source foundry https://github.com/orka-agents/agent-runtime-foundry.git "$foundry_revision" &
foundry_checkout_pid=$!

architecture="$(docker info --format '{{.Architecture}}')"
case "$architecture" in
  x86_64|amd64) architecture=amd64 ;;
  aarch64|arm64) architecture=arm64 ;;
  *) echo "unsupported Docker architecture: $architecture" >&2; exit 1 ;;
esac

cluster_created=1
"$kindctl" create --tag "$run_id" &
kind_create_pid=$!

wait "$agentkit_checkout_pid"
python3 -m venv "$work/venv"
python="$work/venv/bin/python"
"$python" -m pip --quiet install "$work/agentkit/runtimes/common"
"$python" -B -m unittest discover -s examples/human-approval-v2 -p 'test_*.py' -v &
example_test_pid=$!
"$python" -B -m unittest discover -s "$fixture" -p 'test_*.py' -v &
fixture_test_pid=$!
"$python" "$fixture/prepare.py" --agentkit "$work/agentkit" --output "$work/context"

wait "$foundry_checkout_pid"
(
  cd "$work/foundry"
  CGO_ENABLED=0 GOOS=linux GOARCH="$architecture" go build -trimpath \
    -o "$work/context/agent-runtime-foundry" ./cmd/agent-runtime-foundry
) &
foundry_build_pid=$!

wait "$example_test_pid"
wait "$fixture_test_pid"
wait "$foundry_build_pid"
wait "$kind_create_pid"
export KUBECONFIG
KUBECONFIG="$("$kindctl" path --tag "$run_id")"
context="$(kubectl --kubeconfig "$KUBECONFIG" config current-context)"
cluster="${context#kind-}"
registry_created=1
orka_kind_registry_start "$cluster" "$run_id"
make install &
install_pid=$!
cat >"$work/buildkitd.toml" <<EOF
[registry."$ORKA_KIND_REGISTRY_ADDR"]
  mirrors = ["$ORKA_KIND_REGISTRY_NAME:5000"]
  http = true
[registry."$ORKA_KIND_REGISTRY_NAME:5000"]
  http = true
EOF
builder_created=1
docker buildx create --name "$run_id" --driver docker-container \
  --driver-opt network=kind --driver-opt default-load=true \
  --buildkitd-config "$work/buildkitd.toml" >/dev/null
export BUILDX_BUILDER="$run_id"
seed_pid=""
if [[ -n "${E2E_IMAGE_GO_CACHE:-}" ]]; then
  bash scripts/image-go-cache.sh seed "$E2E_IMAGE_GO_CACHE" &
  seed_pid=$!
fi

build_with_cache() {
  local scope="$1"
  shift
  local cache_args=()
  if [[ -n "${E2E_BUILDX_CACHE_SRC:-}" && -f "${E2E_BUILDX_CACHE_SRC}/${scope}/index.json" ]]; then
    cache_args+=(--cache-from "type=local,src=${E2E_BUILDX_CACHE_SRC}/${scope}")
  fi
  if [[ -n "${E2E_BUILDX_CACHE_DEST:-}" ]]; then
    mkdir -p "${E2E_BUILDX_CACHE_DEST}/${scope}"
    cache_args+=(--cache-to "type=local,dest=${E2E_BUILDX_CACHE_DEST}/${scope},mode=min,compression=zstd")
  fi
  docker buildx build --load "${cache_args[@]}" "$@"
}

printf '{}\n' >"$work/images.json"
base_pids=()
for image in agentkit-base agentkit-hosted foundry-base fixture; do
  (
    build_with_cache "human-approval-$image" \
      --platform "linux/$architecture" -f "$work/context/Dockerfile.$image" \
      -t "orka-approval-$image:$run_id" "$work/context"
    orka_kind_registry_push "orka-approval-$image:$run_id" "orka/approval-$image" >"$work/ref-$image.txt"
  ) &
  base_pids+=($!)
done
wait "$install_pid"
if [[ -z "$images_pid" ]]; then
  (
    build_with_cache "ghcr.io-orka-agents-orka-latest" \
      --platform "linux/$architecture" -f Dockerfile \
      -t "orka-approval-controller:$run_id" .
    orka_kind_registry_push "orka-approval-controller:$run_id" orka/approval-controller >"$work/ref-controller.txt"
  ) &
  controller_pid=$!
  (
    build_with_cache "ghcr.io-orka-agents-orka-workspace-publisher-e2e" \
      --platform "linux/$architecture" -f workers/publisher/Dockerfile \
      -t "orka-approval-publisher:$run_id" .
    orka_kind_registry_push "orka-approval-publisher:$run_id" orka/approval-publisher >"$work/ref-publisher.txt"
  ) &
  publisher_pid=$!
fi

for pid in "${base_pids[@]}"; do
  wait "$pid"
done
for image in agentkit-base agentkit-hosted foundry-base fixture; do
  ref="$(<"$work/ref-$image.txt")"
  jq --arg name "$image" --arg ref "$ref" '. + {($name): {image: $ref}}' \
    "$work/images.json" >"$work/images.next.json"
  mv "$work/images.next.json" "$work/images.json"
done

if [[ -n "$seed_pid" ]]; then
  wait "$seed_pid" || echo "could not seed the image Go build cache; the supervisors compile from scratch" >&2
fi
printf '{}\n' >"$work/composed-images.json"
composed_pids=()
for provider in agentkit foundry; do
  (
    source_image="$(jq -r --arg name "$provider-base" '.[$name].image' "$work/images.json")"
    upper="$(printf '%s' "$provider" | tr '[:lower:]' '[:upper:]')"
    build_with_cache "human-approval-$provider" \
      --platform "linux/$architecture" \
      --build-arg "${upper}_RUNTIME_IMAGE=$source_image" \
      --build-arg "${upper}_ADAPTER_DIGEST=${source_image##*@}" \
      -f "workers/acp/images/$provider/Dockerfile" -t "orka-approval-$provider:$run_id" .
    orka_kind_registry_push "orka-approval-$provider:$run_id" "orka/approval-$provider" >"$work/ref-$provider.txt"
    config="$work/context/foundry.json"
    [[ "$provider" != agentkit ]] || config="$work/context/agent-direct.yaml"
    go run ./examples/human-approval-v2/profile --provider "$provider" \
      --adapter-digest "${source_image##*@}" --config "$config" >"$work/$provider-profile.json"
  ) &
  composed_pids+=($!)
done
if [[ -n "$images_pid" ]]; then
  wait "$images_pid"
  orka_kind_registry_push ghcr.io/orka-agents/orka:latest orka/approval-controller >"$work/ref-controller.txt" &
  controller_pid=$!
  orka_kind_registry_push ghcr.io/orka-agents/orka/workspace-publisher:e2e orka/approval-publisher >"$work/ref-publisher.txt" &
  publisher_pid=$!
fi
wait "$controller_pid"
wait "$publisher_pid"
controller="$(<"$work/ref-controller.txt")"
publisher="$(<"$work/ref-publisher.txt")"
"$python" "$fixture/e2e.py" secrets --work "$work" --context "$context" --cluster "$cluster"
kubectl --context "$context" create namespace vekil-system
# shellcheck source=lib/e2e-admission-tls.sh
source "$root/scripts/lib/e2e-admission-tls.sh"
orka_e2e_bootstrap_admission_tls
unused="example.invalid/unused@sha256:$(printf '0%.0s' {1..64})"
make deploy IMG="$controller" WORKSPACE_PUBLISHER_IMG="$publisher" \
  ACP_CODEX_RUNTIME_IMG="$unused" ACP_CLAUDE_RUNTIME_IMG="$unused" \
  ACP_COPILOT_RUNTIME_IMG="$unused" ACP_OPENCODE_RUNTIME_IMG="$unused"
kubectl --context "$context" -n orka-system set env deployment/orka-controller-manager \
  ORKA_CONNECTORS_ALLOW_PRIVATE_ENDPOINTS=i-understand-tokens-may-leave-the-cluster \
  ORKA_CONNECTOR_CALLBACK_BASE_URL=http://localhost:18080
rollout_timeout="$(deployment_rollout_timeout kubectl --context "$context" -n orka-system orka-controller-manager)"
kubectl --context "$context" -n orka-system rollout status deployment/orka-controller-manager --timeout="$rollout_timeout"
for pid in "${composed_pids[@]}"; do
  wait "$pid"
done
for provider in agentkit foundry; do
  ref="$(<"$work/ref-$provider.txt")"
  jq --arg name "$provider" --arg ref "$ref" '. + {($name): $ref}' \
    "$work/composed-images.json" >"$work/composed-images.next.json"
  mv "$work/composed-images.next.json" "$work/composed-images.json"
done
docker buildx rm --timeout 120s "$run_id" >/dev/null &
builder_remove_pid=$!

jq -n --arg head "$(git rev-parse HEAD)" --arg agentkit "$agentkit_revision" \
  --arg foundry "$foundry_revision" --arg controller "$controller" --arg publisher "$publisher" \
  --slurpfile images "$work/images.json" --slurpfile composed "$work/composed-images.json" \
  '{head:$head,agentkit:$agentkit,foundry:$foundry,controller:$controller,publisher:$publisher,
    images:$images[0],supervisors:$composed[0],transport:"local-fixture"}' >"$work/evidence/build.json"
"$python" "$fixture/e2e.py" run --work "$work" --context "$context" --cluster "$cluster" --part "$part"
wait "$builder_remove_pid"
builder_created=0
jq -e '.passed == true and .taskCount == .normallyDeletedTasks and
  (.agentRuntimesDeleted | length) == 2 and .retainedBootAuthorityCount == 0' \
  "$work/evidence/cleanup.json" >/dev/null
