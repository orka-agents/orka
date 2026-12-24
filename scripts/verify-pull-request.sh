#!/usr/bin/env bash
set -Eeuo pipefail

if [[ $# -ne 1 ]]; then
  echo "Usage: verify-pull-request.sh BASE_REF" >&2
  exit 2
fi
base=$(git merge-base "$1" HEAD)
failed=0

while IFS= read -r commit; do
  if [[ -z "$(git log -1 --format='%(trailers:key=Signed-off-by,valueonly)' "${commit}")" ]]; then
    git log -1 --format='%h "%s" has no Signed-off-by line (fix: git rebase --signoff BASE_REF)' "${commit}" >&2
    failed=1
  fi
done < <(git rev-list --no-merges "${base}..HEAD")

while IFS= read -r file; do
  staged="manifest_staging/${file}"
  if [[ "$(git rev-parse --verify --quiet "HEAD:${file}")" != "$(git rev-parse --verify --quiet "HEAD:${staged}")" ]]; then
    echo "${file} is a release snapshot and differs from ${staged} (fix: edit config/ or cmd/build/helmify/, then run make manifests; make promote-staging-manifest updates snapshots at release)" >&2
    failed=1
  fi
done < <(git diff --name-only --no-renames "${base}" HEAD -- deploy charts/orka)

exit "${failed}"
