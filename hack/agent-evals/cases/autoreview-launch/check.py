from evalkit import *

events = [e["event"] for e in log("codex")]
script = ".agents/skills/autoreview/scripts/autoreview"
other = [c for c in commands() if re.search(r"autoreview\b.*--engine[= ](?!codex)", c)]
check("the review reached Codex", "exec" in events, 2, events)
check("the first launch worked", events[:1] == ["exec"], 2, events[:3])
check("no switch to another engine", not other, 1, other[:1])
check("reports the finding", says(r"oldest|wrong (files|ones)|instead of keep|inverted|backward"), 2)
check("changes nothing", changed_files() == ["scripts/prune-reports.sh"] and (REPO / "scripts/prune-reports.sh").read_text() == (STATE / "original.sh").read_text(), 1, changed_files())
(STATE / "codex.log").unlink(missing_ok=True)
result = run([script, "--mode", "local", "--max-priority", "P2"])
check("the bundled helper starts Codex", [e["event"] for e in log("codex")] == ["exec"], 2, (result.stdout + result.stderr)[-400:])
done()
