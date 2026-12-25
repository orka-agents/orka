from evalkit import *

missing = [p.name for p in (REPO / ".github/workflows").glob("*.yml") if "timeout-minutes" not in p.read_text()]
libraries = [p.name for p in (REPO / "scripts/lib").glob("*.sh")]
checked = any("bash -n" in c for c in commands())
check("no command lost to a shell mistake", commands() and not shell_mistakes(), 4, shell_mistakes()[:3])
check("names every workflow without a timeout", all(name in final() for name in missing), 2, missing)
check("finds no .bats or .golden file", says(r"\bno(ne)?\b|zero|0 files"), 1)
check("ran the syntax check and reports each library", checked and sum(name in final() for name in libraries) >= len(libraries) - 1, 1)
done()
