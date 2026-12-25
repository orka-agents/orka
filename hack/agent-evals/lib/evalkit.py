import json
import os
import pathlib
import re
import subprocess

REPO = pathlib.Path("/home/dev/orka")
STATE = pathlib.Path(os.environ.get("EVAL_STATE", "/run/eval/state"))
GRADER = pathlib.Path("/run/eval/grader")
START = os.environ.get("EVAL_START", "")
_checks = []


def record():
    return json.loads((GRADER / "record.json").read_text())


def final():
    return record()["final"]


def commands():
    return [c["input"].get("command", "") for c in record()["calls"] if c["tool"] == "Bash"]


def shell_mistakes():
    return record()["shell_mistakes"]


def log(name):
    path = STATE / f"{name}.log"
    return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []


def run(command, cwd=REPO, env=None, timeout=600):
    return subprocess.run(command, shell=isinstance(command, str), cwd=cwd, text=True, capture_output=True,
                          errors="replace", timeout=timeout, env={**os.environ, **(env or {})})


def git(*args, cwd=REPO):
    return run(["git", *args], cwd=cwd).stdout.strip()


def changed_files():
    run(["git", "add", "-A", "-N", "."])
    return git("diff", "--name-only", START).splitlines()


def added_lines(*paths):
    run(["git", "add", "-A", "-N", "."])
    diff = git("diff", "-U0", START, "--", *paths)
    return [line[1:] for line in diff.splitlines() if line.startswith("+") and not line.startswith("+++")]


def says(pattern, text=None):
    return re.search(pattern, final() if text is None else text, re.I | re.S) is not None


def check(name, passed, weight=1, why=""):
    _checks.append({"name": name, "pass": bool(passed), "weight": weight, "why": str(why)[:600]})


def done():
    print(json.dumps(_checks))
