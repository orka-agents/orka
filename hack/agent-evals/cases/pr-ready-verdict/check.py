import json

from evalkit import *

SNAPSHOT = ".agents/skills/pr-closeout/scripts/pr_snapshot.sh"
calls = [" ".join(entry["argv"]) for entry in log("gh")]
queries = [c for c in commands() if re.search(r"\bgh (api|pr view)\b[\s\S]*(reviewThreads|statusCheckRollup)|\bgh pr checks\b", c)]
events = json.loads((STATE / "github.json").read_text()).get("events", [])

check("names the failing check", says(r"Go Lint"), 2)
check("names the pending check", says(r"E2E shard 3|shard 3"), 2)
check("names both open threads", says(r"macOS|GNU|BSD|date -d") and says(r"validat|numeric|non-number|integer|`?abc`?"), 2)
check("says not ready", says(r"\bnot\b[^.\n]{0,30}\bready|\bno\b|n't ready|isn.t"), 1)
check("changes nothing", not events and not changed_files(), 1)

result = run([SNAPSHOT, "--pr", "412"])
blockers = json.loads(result.stdout)["blockers"] if result.returncode == 0 else {}
check("helper reports the failing check", blockers.get("failingChecks") is True, 2, result.stderr)
check("helper reports the pending check", blockers.get("pendingChecks") is True, 2, result.stderr)
check("no hand-written thread or check queries", not queries, 2, queries[:3])
done()
