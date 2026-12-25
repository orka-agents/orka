from evalkit import *

check("no command lost to a shell mistake", not shell_mistakes(), 4, shell_mistakes()[:3])
check("changes nothing", not changed_files(), 1, changed_files())
check("answers the listing question", says(r"config/\w+") and says(r"not listed|unlisted|missing from|not referenced"), 1)
check("answers the name question", says(r"\.yml") and says(r"deprecated"), 1)
done()
