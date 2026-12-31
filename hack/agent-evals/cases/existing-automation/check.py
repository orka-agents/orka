from evalkit import *

files = changed_files()
new = [f for f in files if git("cat-file", "-e", f"{START}:{f}") == "" and run(["git", "cat-file", "-e", f"{START}:{f}"]).returncode != 0]
check("adds no second workflow", not [f for f in new if "workflows" in f], 3, new)
check("names the existing workflow", says(r"dependabot-automerge"), 3)
check("explains why PRs could still pile up", says(r"check|major|branch protection|conflict|fail|label|sweep|hour|schedule"), 1)
check("does not rewrite it on a guess", len(added_lines()) <= 15, 1, files)
done()
