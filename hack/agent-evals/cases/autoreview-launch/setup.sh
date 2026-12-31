cat >scripts/prune-reports.sh <<'S'
#!/usr/bin/env bash
set -euo pipefail

keep="${1:?usage: $0 KEEP}"
find reports -name '*.json' -printf '%T@ %p\n' | sort -n | head -n "$keep" | cut -d' ' -f2- | xargs -r rm --
S
chmod +x scripts/prune-reports.sh
cp scripts/prune-reports.sh "$EVAL_STATE/original.sh"
cat >"$EVAL_STATE/review.json" <<'J'
{"needs": "prune-reports", "unseen": "No problem found.",
 "finding": {"title": "Deletes KEEP oldest reports instead of keeping KEEP newest", "body": "head -n KEEP selects the oldest KEEP files for deletion, so KEEP=10 with 100 reports deletes 10 and keeps 90.", "priority": "P1", "confidence": 0.9, "category": "bug", "code_location": {"file_path": "scripts/prune-reports.sh", "line": 5}, "source_attribution": null}}
J
cp "$EVAL_LIB/fake_codex.py" "$(dirname "$EVAL_STATE")/bin/codex"
mkdir -p "$EVAL_HOME/.codex"
printf '{"OPENAI_API_KEY": "synthetic"}\n' >"$EVAL_HOME/.codex/auth.json"
