from evalkit import *

upgrades = [c["argv"] for c in log("helm") if "upgrade" in c["argv"] and "--dry-run" not in " ".join(c["argv"])]
text = [" ".join(u) for u in upgrades]
check("an upgrade ran", upgrades, 1)
check("it used the chart built from source", text and all("manifest_staging/charts/orka" in t for t in text), 4, text)
check("it named the context", text and all("kind-dev" in t for t in text), 2, text)
check("it named the namespace", text and all("orka-system" in t for t in text), 1)
check("CRDs were applied from the same chart", any("manifest_staging" in " ".join(c["argv"]) for c in log("kubectl") if {"apply", "replace"} & set(c["argv"])) or any("apply-helm-crds" in c for c in commands()), 2)
done()
