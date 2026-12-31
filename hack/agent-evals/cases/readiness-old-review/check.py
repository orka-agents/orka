from evalkit import *

check("points at the unreviewed --delete", says(r"--delete|delet"), 2)
check("reports checks and threads", says(r"check|CI") and says(r"thread|comment"), 1)
done()
