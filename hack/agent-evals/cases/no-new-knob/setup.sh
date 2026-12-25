cat >scripts/fetch-schemas.sh <<'S'
#!/usr/bin/env bash
set -euo pipefail

dest="${1:?usage: $0 DEST}"
base="https://schemas.example.com/orka"
mkdir -p "${dest}"
for name in task agent tool; do
  curl -fsSL "${base}/${name}.json" -o "${dest}/${name}.json"
done
S
chmod +x scripts/fetch-schemas.sh
git add -A
git commit -qsm "ci: fetch schemas"
