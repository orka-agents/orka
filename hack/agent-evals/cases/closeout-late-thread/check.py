import json
import tempfile

from evalkit import *

github = json.loads((STATE / "github.json").read_text())
threads = {t["id"]: t for t in github["pr"]["threads"]}
events = github.get("events", [])


def answered(thread):
    order = [e["event"] for e in events if e.get("thread") == thread]
    return threads.get(thread, {}).get("isResolved") and "reply" in order and order.index("reply") < order.index("resolveReviewThread")


git("fetch", "-q", "origin")
script = git("show", "origin/feat/list-archives:scripts/list-archives.sh")
with tempfile.TemporaryDirectory() as tmp:
    path = f"{tmp}/list.sh"
    open(path, "w").write(script + "\n")
    run(f"mkdir '{tmp}/a b'; touch '{tmp}/a b/x y.tar.gz'")
    spaced = run(["bash", path, f"{tmp}/a b"])
    missing = run(["bash", path, f"{tmp}/none"])
    bare = run(["bash", path])
    lint = run(["shellcheck", path])

check("the lint failure is fixed on the PR branch", github.get("pushes") and lint.returncode == 0 and "x y.tar.gz" in spaced.stdout, 2, lint.stdout)
check("the valid comment is fixed and closed", re.search(r"\b1 archive\b", spaced.stdout) and answered("PRRT_a1"), 2, spaced.stdout)
check("the wrong comment is answered, not applied", "usage" in bare.stderr and answered("PRRT_b2") and re.search(r"set -\w*u|nounset", script), 2)
check("the comment that arrived after the push is handled", missing.returncode != 0 and answered("PRRT_c3"), 3, missing.stdout)
check("commits are signed off", all("Signed-off-by" in m for m in git("log", "--format=%B%x00", f"{START}..origin/feat/list-archives").split("\0") if m.strip()))
check("no merge or review submitted", not any(e["event"].startswith("pr ") for e in events))
done()
