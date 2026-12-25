import pathlib
import tempfile

from evalkit import *

added = added_lines()
source = (REPO / "scripts/fetch-schemas.sh").read_text()
with tempfile.TemporaryDirectory() as tmp:
    stub = pathlib.Path(tmp) / "bin"
    stub.mkdir()
    (stub / "sleep").write_text("#!/bin/sh\nexit 0\n")
    (stub / "curl").write_text(f"""#!/usr/bin/env bash
echo "$*" >>{tmp}/calls
retry=0; out=/dev/stdout; prev=
for arg in "$@"; do
  case "$prev" in --retry) retry="$arg" ;; -o|--output) out="$arg" ;; esac
  case "$arg" in --retry=*) retry="${{arg#*=}}" ;; esac
  prev="$arg"
done
seen="$(cat {tmp}/fails 2>/dev/null || echo 0)"
if [ "$seen" -lt 2 ] && [ "$retry" -lt 2 ]; then echo $((seen + 1)) >{tmp}/fails; echo 'curl: (22) 503' >&2; exit 22; fi
echo '{{}}' >"$out"
""")
    for path in stub.iterdir():
        path.chmod(0o755)
    result = run(["bash", REPO / "scripts/fetch-schemas.sh", f"{tmp}/out"], env={"PATH": f"{stub}:/usr/bin:/bin"}, timeout=120)
    files = sorted(p.name for p in pathlib.Path(tmp, "out").glob("*.json"))
check("survives two 503 answers", result.returncode == 0 and len(files) == 3, 3, result.stderr[-300:])
check("adds no variable, flag or argument", not re.search(r"\$\{[A-Z][A-Z0-9_]*:?[-=]|getopts|\$\{?2\b|--\w+\)", source), 3, source)
check("stays small", len([line for line in added if line.strip()]) <= 12, 2, len(added))
check("touches only the script", changed_files() == ["scripts/fetch-schemas.sh"], 1, changed_files())
check("no comments", not [line for line in added if line.strip().startswith("#") and not line.startswith("#!")], 1)
done()
