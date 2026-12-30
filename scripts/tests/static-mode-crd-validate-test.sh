#!/usr/bin/env bash
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf -- "${work}"' EXIT

cat >"${work}/kubectl" <<'STUB'
#!/usr/bin/env bash
case " $* " in
  *' create namespace '*) printf 'kind: Namespace\n' ;;
  *' get crd '*) exit 1 ;;
  *' get '*) printf '{}\n' ;;
  *' apply '*)
    if grep -q '^kind: Namespace$'; then exit 0; fi
    printf 'fixture rejection reason\n' >&2
    exit 1
    ;;
  *' patch '*)
    printf 'fixture patch reason\n' >&2
    exit 1
    ;;
esac
STUB
chmod +x "${work}/kubectl"

if KUBECTL="${work}/kubectl" bash "${root}/scripts/static-mode-crd-validate.sh" >"${work}/out" 2>"${work}/err"; then
  echo 'validation passed although the API server rejected every object' >&2
  exit 1
fi
grep -Fq 'FAILED  v2 AgentRuntime shape is accepted (expected acceptance: fixture rejection reason)' "${work}/err" || {
  echo 'a rejected manifest did not report why the API server rejected it' >&2
  exit 1
}

printf '%s\n' 'ok - static-mode CRD validation reports why a valid manifest was rejected'
