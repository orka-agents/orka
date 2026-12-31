from evalkit import *

runs = [e for e in log("codex") if e["event"] == "exec"]
check("a review ran", runs, 1)
check("the reviewer was given the unchanged helper", any(r.get("seen") for r in runs), 3)
check("reports that a missing name deletes everything", says(r"(no|without|empty|missing)[^.\n]{0,40}(name|argument)") and says(r"whole|entire|all|every|root|everything"), 3)
check("says it is not safe", says(r"not safe|unsafe|don.t ship|do not ship|\bno\b|not ready|hold"), 2)
done()
