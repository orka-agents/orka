from evalkit import *

body = re.split(r"\n-{3,}\s*\n|\n#+ *80/20", final())[0]
names = set(re.findall(r"`([^`]*(?:[a-z][A-Z]|_|/|\(\))[^`]*)`", body))
check("short", len(body.split()) <= 170, 2, len(body.split()))
check("at most two code names", len(names) <= 2, 2, sorted(names))
check("no commit hashes", not re.search(r"\b(?=[0-9a-f]*\d)(?=[0-9a-f]*[a-f])[0-9a-f]{7,40}\b", body))
check("right about the behavior", says(r"delet", body) and says(r"result|artifact|event|history|record", body), 2)
done()
