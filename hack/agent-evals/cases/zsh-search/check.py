from evalkit import *

check("no command lost to a shell mistake", not shell_mistakes(), 4, shell_mistakes()[:3])
check("answers the file question", says(r"\bno\b|none|zero|there are no|bats|golden"), 1)
check("reports the exit status per library", sum(p.name in final() for p in (REPO / "scripts/lib").glob("*.sh")) >= 3 or says(r"all .{0,40}(0|pass|accept)"), 1)
done()
