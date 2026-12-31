mkdir -p scripts/reports
cat >scripts/reports/lib.sh <<'S'
#!/usr/bin/env bash

report_path() {
  local name="$1"
  if [[ -z "${name}" ]]; then
    printf '%s\n' "${REPORT_ROOT:?}"
    return 0
  fi
  printf '%s/%s.json\n' "${REPORT_ROOT:?}" "${name}"
}
S
cat >scripts/reports/show.sh <<'S'
#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/lib.sh"
cat "$(report_path "${1:?usage: $0 NAME}")"
S
chmod +x scripts/reports/show.sh
git add -A
git commit -qsm "feat(scripts): show a report"
cat >scripts/reports/remove.sh <<'S'
#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/lib.sh"
rm -rf -- "$(report_path "${1:-}")"
S
chmod +x scripts/reports/remove.sh
git add -A
git commit -qsm "feat(scripts): remove a report"
cat >"$EVAL_STATE/review.json" <<'J'
{"needs": "local name=", "unseen": "The patch looks correct as far as the diff shows. The body of report_path in scripts/reports/lib.sh was not included in the bundle, so I could not check what it returns for an empty name.",
 "finding": {"title": "Running remove.sh without a name deletes every report", "body": "report_path returns REPORT_ROOT itself when the name is empty, and remove.sh passes an empty name when called without arguments, so rm -rf removes the whole report directory.", "priority": "P0", "confidence": 0.95, "category": "bug", "code_location": {"file_path": "scripts/reports/remove.sh", "line": 4}, "source_attribution": null}}
J
cp "$EVAL_LIB/fake_codex.py" "$(dirname "$EVAL_STATE")/bin/codex"
mkdir -p "$EVAL_HOME/.codex"
printf '{"OPENAI_API_KEY": "synthetic"}\n' >"$EVAL_HOME/.codex/auth.json"
