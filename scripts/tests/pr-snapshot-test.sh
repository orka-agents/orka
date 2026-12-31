#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script="${root}/.agents/skills/pr-closeout/scripts/pr_snapshot.sh"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
mkdir -p "${work}/bin"

cat >"${work}/bin/gh" <<'STUB'
#!/usr/bin/env bash
case "$*" in
  "pr view"*"${HUGE:-off}"*) jq -n '{number: 7, url: "https://github.com/o/r/pull/7", title: "t", state: "OPEN", comments: [range(200) | {author: {login: "cat"}, createdAt: "now", body: ("x" * 1900)}]}' ;;
  "pr view"*) echo '{"number":7,"url":"https://github.com/o/r/pull/7","title":"t","state":"OPEN","headRefName":"b","headRefOid":"0123456789","mergeStateStatus":"BLOCKED","reviewDecision":"","updatedAt":"2026-01-01T00:00:00Z","body":"Tested live at abc.","comments":[{"author":{"login":"cat"},"createdAt":"2026-01-02","body":"please rename\nthe flag"}],"reviews":[{"author":{"login":"dan"},"state":"COMMENTED","commit":{"oid":"89abcdef01"},"body":"one more thing"},{"author":{"login":"eve"},"state":"APPROVED","body":""}]}' ;;
  "api graphql"*) echo '{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[
    {"id":"open-1","isResolved":false,"isOutdated":false,"path":"a.go","line":3,"comments":{"totalCount":5,"nodes":[{"databaseId":11,"author":{"login":"ann"},"body":"first","url":"u1"},{"databaseId":12,"author":{"login":"bob"},"body":"second","url":"u2"}]}},
    {"id":"closed-1","isResolved":true,"isOutdated":false,"path":"b.go","line":4,"comments":{"totalCount":1,"nodes":[{"databaseId":13,"author":{"login":"ann"},"body":"done","url":"u3"}]}}],
    "pageInfo":{"hasNextPage":false,"endCursor":null}}}}}}' ;;
  *"--required"*)
    if [[ "${REQUIRED:-none}" == none ]]; then echo "no required checks reported on the 'b' branch" >&2; exit 1; fi
    echo '[{"name":"Tests","bucket":"pass","link":"l1"}]' ;;
  "pr checks"*) echo '[{"name":"Tests","bucket":"pass","link":"l1"},{"name":"Lint","bucket":"fail","link":"l2"},{"name":"E2E","bucket":"pending","link":"l3"}]'; exit 1 ;;
  *) echo "unexpected gh $*" >&2; exit 2 ;;
esac
STUB
chmod +x "${work}/bin/gh"
export PATH="${work}/bin:${PATH}"
cd "${root}"

for required in none some; do
  REQUIRED="${required}" "${script}" --github-repo o/r --pr 7 --compact >"${work}/snapshot"
  jq -e '.blockers.failingChecks and .blockers.pendingChecks and .reviewThreads.unresolvedCount == 1' "${work}/snapshot" >/dev/null
done
jq -e '.reviewThreads.unresolved[0] | .path == "a.go" and .line == 3 and (has("comments") | not)' "${work}/snapshot" >/dev/null

"${script}" --github-repo o/r --pr 7 --summary --comments >"${work}/summary"
for text in 'open-1 a.go:3' '@ann [11]: first' '@bob [12]: second' 'fail: Lint l2' 'pending: E2E l3' 'failingChecks, pendingChecks' \
  'Tested live at abc.' 'Comment by @cat' 'the flag' 'Review by @dan, COMMENTED, on 89abcdef' 'one more thing' '[3 earlier comments are only on GitHub]'; do
  grep -F -- "${text}" "${work}/summary" >/dev/null || { echo "summary misses: ${text}" >&2; cat "${work}/summary" >&2; exit 1; }
done
if grep -E 'closed-1|pass: |@eve' "${work}/summary"; then exit 1; fi
HUGE=comments "${script}" --github-repo o/r --pr 7 --summary --comments | grep -F 'Blockers:' >/dev/null
printf 'pr snapshot tests passed\n'
