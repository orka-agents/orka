#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
python3 -B - "${root}/.agents/skills/autoreview/scripts/autoreview" <<'PY'
import importlib.machinery
import importlib.util
import pathlib
import sys
import tempfile
import tomllib

loader = importlib.machinery.SourceFileLoader("autoreview", sys.argv[1])
module = importlib.util.module_from_spec(importlib.util.spec_from_loader("autoreview", loader))
sys.modules["autoreview"] = module
loader.exec_module(module)
with tempfile.TemporaryDirectory(prefix="work.space.") as tmp:
    repo = pathlib.Path(tmp).resolve()
    flags = module.codex_config_isolation_flags(repo, repo / "runtime")
    values = [flag for flag in flags if flag != "-c"]
quoted = [value for value in values if '"' in value.split("=", 1)[0]]
if quoted:
    raise SystemExit(f"Codex splits quoted -c keys at every dot: {quoted}")
trust = [tomllib.loads(value) for value in values if value.startswith("projects=")]
if trust != [{"projects": {str(repo): {"trust_level": "untrusted"}}}]:
    raise SystemExit(f"the reviewed workspace is not marked untrusted: {trust}")
PY
printf 'autoreview codex config tests passed\n'
