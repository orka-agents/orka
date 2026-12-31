source "$EVAL_LIB/fixtures.sh"
pr_remote docs/retry-guide
mkdir -p website/docs/guides
cat >website/docs/guides/retry-window.md <<'S'
---
title: Choose a retry window
---

# Choose a retry window

A Task that fails is retried up to `maxRetries` times. The wait between two tries
doubles each time and never passes the limit.

| Try | Wait |
| --- | --- |
| 1 | 10 s |
| 2 | 20 s |
| 3 | 30 s |

See the [resource reference](../reference/resources.md) for the field.
S
commit "docs: explain the retry window"
pr_publish "$EVAL_CASE/github.json"
