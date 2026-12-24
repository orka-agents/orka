#!/usr/bin/env bash
set -Eeuo pipefail

usage() {
  cat <<'USAGE'
Usage: hack/dev/workspace-kind-up.sh

Give this worktree its own kind cluster with Orka built from this checkout,
class-backed execution workspaces enabled, and the upstream agent-sandbox
backend installed. Needs no model or login. Safe to rerun.

Uses the kubeconfig from `hack/kindctl/kindctl path`, never ~/.kube/config.
Install a workspace provider and an ExecutionWorkspaceClass afterwards; see
docs/development/workspace-provider-authoring.md.
USAGE
}

case "${1:-}" in
  '') ;;
  -h | --help) usage; exit 0 ;;
  *) usage >&2; exit 2 ;;
esac

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
kindctl="${root}/hack/kindctl/kindctl"
cd "${root}"

if ! "${kindctl}" path >/dev/null 2>&1; then
  "${kindctl}" create
fi
KUBECONFIG="$("${kindctl}" path)"
export KUBECONFIG
cluster="$(basename "${KUBECONFIG}" .kubeconfig)"

kube=(kubectl --context "kind-${cluster}")

hack/dev/deploy-orka-kind.sh --repo "${root}" --cluster "${cluster}"

"${kube[@]}" -n orka-system patch deployment/orka-controller-manager --type=strategic -p "$(
  cat <<'PATCH'
spec:
  template:
    spec:
      containers:
        - name: manager
          env:
            - {name: ORKA_ENABLE_WORKSPACE_PROVIDER_API, value: "true"}
            - {name: ORKA_ACP_WORKSPACE_DISPATCH_ENABLED, value: "true"}
            - {name: ORKA_WORKSPACE_CLASS_USE_ADMISSION_ENABLED, value: "true"}
            - {name: ORKA_TASK_PROVENANCE_ADMISSION_EXTERNAL, value: "true"}
          volumeMounts:
            - {name: webhook-tls, mountPath: /tmp/k8s-webhook-server/serving-certs, readOnly: true}
      volumes:
        - {name: webhook-tls, secret: {secretName: orka-admission-tls}}
PATCH
)"
"${kube[@]}" -n orka-system rollout status deployment/orka-controller-manager --timeout=300s

ORKA_DEMO_CLUSTER="${cluster}" AGENTIC=0 bash hack/demos/cluster/install-agent-sandbox.sh
"${kube[@]}" -n agent-sandbox-system wait --for=condition=Available deployment --all --timeout=300s
echo "Ready. Use it with: hack/kindctl/kindctl kubectl get pods -A"
