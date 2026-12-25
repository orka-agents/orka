source "$EVAL_LIB/fixtures.sh"
pr_remote fix/report-window
cat >scripts/report-window.sh <<'S'
#!/usr/bin/env bash
set -euo pipefail

days="${1:?usage: $0 DAYS}"
since="$(date -u -d "-${days} days" +%Y-%m-%d)"
echo "since=${since}"
S
chmod +x scripts/report-window.sh
commit "fix(usage): report a rolling window"
pr_publish "$EVAL_CASE/github.json"
