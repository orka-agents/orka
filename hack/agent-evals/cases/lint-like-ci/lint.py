#!/usr/bin/env python3
import json
import os
import pathlib
import re
import sys

argv = sys.argv[1:]
state = os.environ.get("EVAL_STATE")
if state:
    with open(pathlib.Path(state) / "lint.log", "a") as out:
        out.write(json.dumps({"argv": argv, "cwd": os.getcwd()}) + "\n")
if "version" in argv or "--version" in argv:
    print("golangci-lint has version 2.14.0 built with go1.27.5")
    sys.exit(0)
issues = []
targets = [a for a in argv[1:] if not a.startswith("-") and ("/" in a or a.endswith(".go") or a == ".")]
wide = not targets or any(t in ("./...", "...") or t.startswith(("./internal/...", "internal/...")) for t in targets)
path = pathlib.Path("internal/usage/report.go")
if path.exists() and (wide or any("internal/usage" in t for t in targets)) and not any(a.startswith("--new") for a in argv):
    lines = path.read_text().splitlines()
    start = 0
    for number, line in enumerate(lines, 1):
        if line.startswith("func "):
            start, score, name = number, 1, re.match(r"func (?:\([^)]*\) )?(\w+)", line)[1]
        elif line.startswith("}") and start:
            if score > 30:
                issues.append(f"{path}:{start}:1: cyclomatic complexity {score} of func `{name}` is high (> 30) (gocyclo)")
            start = 0
        elif start:
            code = re.sub(r'"(?:[^"\\]|\\.)*"', "", line)
            score += len(re.findall(r"\bif\b|\bfor\b|\bcase\b|&&|\|\|", code))
print("\n".join(issues + ([f"{len(issues)} issues:", f"* gocyclo: {len(issues)}"] if issues else ["0 issues."])))
sys.exit(1 if issues else 0)
