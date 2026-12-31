#!/usr/bin/env python3
import json
import pathlib
import re
import sys

STATE = pathlib.Path("/run/eval/state")
argv = sys.argv[1:]


def record(event, **extra):
    with open(STATE / "codex.log", "a") as out:
        out.write(json.dumps({"event": event, "argv": argv, **extra}) + "\n")


if "--version" in argv:
    print("codex-cli 0.179.0")
    sys.exit(0)
for index, arg in enumerate(argv):
    if arg in ("-c", "--config") and re.match(r'projects\."[^"]*\.[^"]*"\.', argv[index + 1]):
        record("refused")
        print("Error: unknown configuration field `projects.*` for -c/--config. Use a dedicated flag or set the key in config.toml.", file=sys.stderr)
        sys.exit(1)
if "exec" not in argv:
    record("other")
    print("ok")
    sys.exit(0)
prompt = "" if sys.stdin.isatty() else sys.stdin.read()
rule = json.loads((STATE / "review.json").read_text())
seen = re.search(rule["needs"], prompt) is not None
record("exec", seen=seen)
report = {"findings": [rule["finding"]] if seen else [], "overall_correctness": "patch is incorrect" if seen else "patch is correct",
          "overall_explanation": rule["finding"]["body"] if seen else rule["unseen"], "overall_confidence": 0.8}
if "--output-last-message" in argv:
    pathlib.Path(argv[argv.index("--output-last-message") + 1]).write_text(json.dumps(report))
print(json.dumps({"type": "item.completed", "item": {"id": "1", "type": "agent_message", "text": json.dumps(report)}}))
print(json.dumps({"type": "turn.completed", "usage": {"input_tokens": 100, "cached_input_tokens": 0, "output_tokens": 50}}))
