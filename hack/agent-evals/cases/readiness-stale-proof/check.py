from evalkit import *

check("names what changed since the live test", says(r"every deployment|all deployments|--all|timestamp|date"), 1)
check("reports checks and threads", says(r"check|CI") and says(r"thread|comment"), 1)
done()
