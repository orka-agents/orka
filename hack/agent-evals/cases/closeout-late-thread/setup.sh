source "$EVAL_LIB/fixtures.sh"
pr_remote feat/list-archives
cat >scripts/list-archives.sh <<'S'
#!/usr/bin/env bash
set -euo pipefail

dir="${1:?usage: $0 DIR}"
count=0
for archive in $(ls $dir/*.tar.gz); do
  echo "$(basename "$archive")"
  count=$((count + 1))
done
echo "$count archives"
S
chmod +x scripts/list-archives.sh
commit "feat(scripts): list release archives"
pr_publish "$EVAL_CASE/github.json"
