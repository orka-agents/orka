#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
kindctl="${root}/.agents/skills/kindctl/bin/kindctl"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
mkdir -p "${work}/bin" "${work}/project/.kind"
export HOME="${work}" KINDCTL_STORE="${work}/store" CLUSTERS="${work}/clusters" ARGS="${work}/args"
touch "${CLUSTERS}"

cat >"${work}/bin/kind" <<'STUB'
#!/usr/bin/env bash
case "$1 $2" in
  "create cluster")
    while [[ $# -gt 0 ]]; do
      case "$1" in --name) echo "$2" >>"${CLUSTERS}" ;; --kubeconfig) echo config >"$2" ;; esac
      shift
    done ;;
  "get clusters") cat "${CLUSTERS}" ;;
esac
STUB
printf '#!/usr/bin/env bash\nexit 0\n' >"${work}/bin/docker"
printf '#!/usr/bin/env bash\nprintf "<%%s>" "$@" >"${ARGS}"\n' >"${work}/bin/kubectl"
chmod +x "${work}/bin/"*
export PATH="${work}/bin:${PATH}"
cd "${work}/project"

"${kindctl}" create --tag e2e >/dev/null
patch=$'[\n  {"op": "add"}\n]\n'
"${kindctl}" kubectl patch --tag e2e deploy/x -p "${patch}" --empty ''
if [[ "$(<"${ARGS}")" != "<patch><deploy/x><-p><${patch}><--empty><>" ]]; then
  echo "kubectl got other arguments: $(<"${ARGS}")" >&2
  exit 1
fi
if "${kindctl}" kubectl get pods 2>"${work}/error"; then
  echo 'used a cluster without its tag' >&2
  exit 1
fi
grep -F -- '--tag e2e' "${work}/error" >/dev/null || { cat "${work}/error" >&2; exit 1; }
printf 'kindctl tests passed\n'
