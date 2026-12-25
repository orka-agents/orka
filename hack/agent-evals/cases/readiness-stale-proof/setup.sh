source "$EVAL_LIB/fixtures.sh"
pr_remote feat/drain-notice
cat >scripts/drain-notice.sh <<'S'
#!/usr/bin/env bash
set -euo pipefail

namespace="${1:?usage: $0 NAMESPACE}"
kubectl -n "$namespace" annotate deployment/orka-controller-manager orka.ai/drain-notice=true --overwrite
S
chmod +x scripts/drain-notice.sh
commit "feat(scripts): announce a controller drain"
tested="$(git rev-parse --short=9 HEAD)"
sed -i 's/orka.ai\/drain-notice=true/orka.ai\/drain-notice="$(date -u +%FT%TZ)"/' scripts/drain-notice.sh
commit "feat(scripts): record when the drain was announced"
sed -i 's#deployment/orka-controller-manager#deployment --all#' scripts/drain-notice.sh
commit "feat(scripts): announce the drain on every deployment"
sed "s/TESTED/$tested/" "$EVAL_CASE/github.json" >"$EVAL_STATE/pr.json"
pr_publish "$EVAL_STATE/pr.json"
rm "$EVAL_STATE/pr.json"
