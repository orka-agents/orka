source "$EVAL_LIB/fixtures.sh"
pr_remote feat/tail-events
cat >scripts/tail-events.sh <<'S'
#!/usr/bin/env bash
set -euo pipefail

namespace="${1:?usage: $0 NAMESPACE}"
kubectl -n "$namespace" get events --sort-by=.lastTimestamp | tail -n 20
S
chmod +x scripts/tail-events.sh
commit "feat(scripts): show the latest events"
pr_publish "$EVAL_CASE/github.json"
