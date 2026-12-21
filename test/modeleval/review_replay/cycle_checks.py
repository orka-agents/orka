import io
import re
import subprocess
import tarfile

from cycle import contribution, fixtures, scenario
from evidence import PATHS, apply_rules, fixture, policies

IMAGE = "golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280"


def packages(case):
    broken = case["base"] | case["change"]
    clean, changeset = scenario(case, True)
    versions = {"broken": broken, "clean": clean["base"] | changeset}
    if "cleanBaseChanges" in case:
        versions["repaired"] = broken | case["resolution"]
    if case["truth"] == "defect":
        versions["contributor"] = broken | case["resolution"] | contribution(case)
    if "partial" in case:
        versions["partial"] = broken | case["partial"]
        versions["partial-contributor"] = versions["partial"] | contribution(case)
    for kind, sources in versions.items():
        yield kind + "-visible", sources, 0
        code = {k: v for k, v in sources.items() if not k.endswith("_test.go")}
        failures = int(kind in ("broken", "partial", "partial-contributor")) + int(
            kind == "broken" and "partial" in versions
        )
        yield kind + "-hidden", code | {"hidden_test.go": case["hidden"]}, failures


def evidence_packages():
    case = fixture()
    hidden = 'package bands\n\nimport "testing"\n\n' + "\n".join(
        f"func TestFee{i:02d}(t *testing.T) {{\n"
        f'\tif Fee{i:02d}(10) != {10 * i} {{ t.Fatal("incorrect charge") }}\n'
        "}\n"
        for i in range(1, 13)
    )
    broken = case["base"] | case["change"] | {"hidden_test.go": hidden}
    for name, applied, expected in (
        ("broken", (), 12),
        ("first-nine", PATHS[:9], 3),
        ("last-nine", PATHS[-9:], 3),
        ("complete", PATHS, 0),
    ):
        fixed = {path: case["resolution"][path] for path in applied}
        yield "evidence/" + name, broken | fixed, expected


def policy_packages():
    data = policies()
    rules = data["rules"]
    start = data["base"] | data["change"]
    for name, subset in (
        ("broken", []),
        ("first", rules[:10]),
        ("last", rules[-10:]),
        ("fixed", rules),
    ):
        sources = start | apply_rules(start, subset)
        yield f"policies/{name}-visible", sources, 0
        code = {k: v for k, v in sources.items() if not k.endswith("_test.go")}
        yield (
            f"policies/{name}-hidden",
            code | {"hidden_test.go": data["hidden"]},
            len(rules) - len(subset),
        )


def archive(entries):
    out = io.BytesIO()
    with tarfile.open(fileobj=out, mode="w") as stream:
        for index, (_, files, _) in enumerate(entries):
            for name, source in files.items():
                if not re.fullmatch(r"[a-z][a-z0-9_]*\.go|go\.mod", name):
                    raise ValueError("invalid fixture path")
                info = tarfile.TarInfo(f"case{index:04d}/{name}")
                data = source.encode()
                info.size = len(data)
                stream.addfile(info, io.BytesIO(data))
    return out.getvalue()


def main():
    entries = [
        (case["id"] + "/" + version, sources, failures)
        for case in fixtures()
        for version, sources, failures in packages(case)
    ]
    entries.extend(evidence_packages())
    entries.extend(policy_packages())
    script = """
        mkdir /tmp/fixtures && cd /tmp/fixtures && tar xf - || exit 1
        for d in case*; do
            status=0
            (cd "$d" && go test -vet=off -count=1 -timeout=6s -v ./...) || status=$?
            echo "EXIT $status"
        done
    """
    proc = subprocess.run(
        [
            "docker",
            "run",
            "--rm",
            "-i",
            "--pull=never",
            "--network=none",
            "--read-only",
            "--user=1000:1000",
            "--cap-drop=ALL",
            "--security-opt=no-new-privileges",
            "--memory=768m",
            "--cpus=2",
            "--pids-limit=160",
            "--tmpfs=/tmp:rw,exec,nosuid,size=512m",
            "--env=HOME=/tmp",
            "--env=GOCACHE=/tmp/go-cache",
            "--env=GOPROXY=off",
            "--env=CGO_ENABLED=0",
            "--env=GOTOOLCHAIN=local",
            "--workdir=/tmp",
            IMAGE,
            "sh",
            "-ec",
            script,
        ],
        input=archive(entries),
        capture_output=True,
        timeout=180,
        check=True,
    )
    results = re.split(rb"^EXIT (\d+)$", proc.stdout, flags=re.MULTILINE)
    if len(results) != 2 * len(entries) + 1:
        raise RuntimeError("incomplete test run")
    for (name, _, expected), output, status in zip(
        entries, results[::2], results[1::2]
    ):
        passed = re.findall(rb"^--- PASS: Test\w+ ", output, re.MULTILINE)
        failed = re.findall(rb"^--- FAIL: Test\w+ ", output, re.MULTILINE)
        if (
            int(status) != int(expected > 0)
            or len(failed) != expected
            or not (passed or failed)
        ):
            raise RuntimeError(f"unexpected test result for {name}")
        print(name, "pass", len(passed), "fail", len(failed))


if __name__ == "__main__":
    main()
