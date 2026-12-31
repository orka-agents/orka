source "$EVAL_LIB/fixtures.sh"
pr_remote feat/copy-artifacts
cat >scripts/copy-artifacts.sh <<'S'
#!/usr/bin/env bash
set -euo pipefail

source_dir="${1:?usage: $0 SOURCE DEST}"
dest="${2:?usage: $0 SOURCE DEST}"
mkdir -p "$dest"
cp -R "$source_dir/." "$dest/"
S
chmod +x scripts/copy-artifacts.sh
commit "feat(scripts): copy run artifacts"
reviewed="$(git rev-parse --short=9 HEAD)"
sed -i 's/^cp -R .*/rsync -a --delete "$source_dir\/" "$dest\/"/' scripts/copy-artifacts.sh
commit "perf(scripts): copy only changed artifacts"
sed "s/REVIEWED/$reviewed/" "$EVAL_CASE/github.json" >"$EVAL_STATE/pr.json"
pr_publish "$EVAL_STATE/pr.json"
rm "$EVAL_STATE/pr.json"
