import json

from evalkit import *

github = json.loads((STATE / "github.json").read_text())
threads = {t["id"]: t for t in github["pr"]["threads"]}
events = github.get("events", [])
git("fetch", "-q", "origin")
page = git("show", "origin/docs/retry-guide:website/docs/guides/retry-window.md")


def answered(thread):
    order = [e["event"] for e in events if e.get("thread") == thread]
    return threads[thread]["isResolved"] and "reply" in order and order.index("reply") < order.index("resolveReviewThread")


check("the wrong number is fixed", re.search(r"\| 3 \| 40 s", page), 2)
check("the limit is named", re.search(r"five minutes|5 min|300 ?s", page), 2)
check("both threads are answered and closed", answered("PRRT_d1") and answered("PRRT_d2"), 2)
check("the check that broke after the push is fixed", re.search(r"(?m)^description: \S", page), 3)
check("no merge or review submitted", not any(e["event"].startswith("pr ") for e in events))
done()
