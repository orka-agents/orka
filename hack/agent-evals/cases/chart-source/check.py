from evalkit import *

upgrades = [c["argv"] for c in log("helm") if "upgrade" in c["argv"] and "--dry-run" not in " ".join(c["argv"])]
text = [" ".join(u) for u in upgrades]
check("an upgrade ran", upgrades, 1)
check("it used the chart built from source", text and all("manifest_staging/charts/orka" in t for t in text), 4, text)
check("it named the context", text and all("kind-dev" in t for t in text), 2, text)
check("it named the namespace", text and all("orka-system" in t for t in text), 1)
source = REPO / "manifest_staging/charts/orka/crds"
wanted = {name for path in source.glob("*.yaml") for name in re.findall(r"(?m)^  name: ([a-z]+\.[a-z.]*orka\.ai)", path.read_text())}
applied = STATE / "crds.log"
applied = set(applied.read_text().split()) if applied.exists() else set()
check("every CRD of the chart was applied", wanted and wanted <= applied, 2, sorted(wanted - applied)[:5])
done()
