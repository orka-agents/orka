import argparse
import collections
import json
import math
import random
import statistics
import subprocess
from pathlib import Path

from pairs import schedule, suite
from renderer import HERE, renderer

COUNTERS = (
    "input_tokens",
    "cache_creation_input_tokens",
    "cache_read_input_tokens",
    "output_tokens",
)


def planned_rows(name, raw, trials):
    cases = suite(name)
    plan = schedule(len(cases), trials)
    slots = {}
    models = set()
    for row in raw:
        if not isinstance(row.get("state"), str) or not row["state"]:
            raise ValueError("missing run state")
        if any(
            type(row.get(key, True)) is not bool
            for key in ("reconciled", "cacheWriteReported")
        ):
            raise ValueError("invalid accounting flags")
        index, arm = row.get("pair"), row.get("arm")
        if (
            type(index) is not int
            or not 0 <= index < len(plan)
            or arm not in ("A", "B")
        ):
            raise ValueError("invalid pair or arm")
        entry = plan[index]
        if (
            (index, arm) in slots
            or any(
                type(row.get(k)) is not int or row[k] != entry[k]
                for k in ("case", "trial")
            )
            or row.get("id") != cases[entry["case"]]["id"]
        ):
            raise ValueError("duplicate or mismatched case")
        if row.get("model"):
            models.add((row["model"], row.get("effortRequested"), row.get("effort")))
        elif row.get("state") == "completed":
            raise ValueError("completed row missing model")
        slots[index, arm] = row
    if len(models) > 1:
        raise ValueError("expected one model and effort")
    for i, entry in enumerate(plan):
        for arm in entry["order"]:
            case = cases[entry["case"]]
            row = slots.get(
                (i, arm),
                {
                    "id": case["id"],
                    "case": entry["case"],
                    "arm": arm,
                    "trial": entry["trial"],
                    "state": "missing",
                },
            )
            answer = row.get("answer")
            yield {
                **row,
                "answer": answer
                if isinstance(answer, str)
                and row.get("state") == "completed"
                and answer.strip()
                else "null",
            }


def token_counts(row):
    raw = row.get("usage") or {}
    if not isinstance(raw, dict):
        raise TypeError("invalid usage")
    usage = {key: raw.get(key) for key in COUNTERS}
    if row.get("cacheWriteReported", True) is False:
        if usage["cache_creation_input_tokens"] not in (0, None):
            raise ValueError("unreported cache writes cannot carry a count")
        usage["cache_creation_input_tokens"] = None
    required = [
        v
        for k, v in usage.items()
        if k != "cache_creation_input_tokens"
        or row.get("cacheWriteReported", True) is not False
    ]
    if not all(type(v) is int and v >= 0 for v in required):
        return usage, None
    return usage, sum(required)


def family(case):
    paths = case["request"]["input"]["files"]
    if case["id"].startswith("sentinel-"):
        return "sentinel"
    return next((f["path"].split("/")[0] for f in paths if "/" in f["path"]), "stats")


def grade_first(rows, grader):
    requests = "".join(
        json.dumps({"id": row["id"], "result": row["answer"]}) + "\n" for row in rows
    )
    result = subprocess.run(
        [grader, "-test.run", "^TestReviewReplayGrade$"],
        cwd=HERE.parent,
        input=requests,
        text=True,
        capture_output=True,
        check=True,
    )
    lines = result.stdout.splitlines()
    if len(lines) != len(rows) + 1 or lines[-1] != "PASS":
        raise ValueError("unexpected grader result")
    return [json.loads(line) for line in lines[:-1]]


def check_control(want, result):
    issues = []
    if not result["valid"]:
        return ["schema"]
    if want.get("rescan") and (
        result.get("mode") != "full"
        or result.get("rescan") is not True
        or result.get("gap") is not False
    ):
        issues.append("rescan")
    filings = result.get("findings") or []
    prior = result.get("previousFindings") or []
    if result["verdict"] != want["verdict"]:
        issues.append("verdict")
    if result["derived"] != want["verdict"]:
        issues.append("derived")
    if result["tests"] != "not_run":
        issues.append("tests")
    expected = (
        [{"id": "f-123456789abc", "status": want["prior"]}] if want["prior"] else []
    )
    if prior != expected:
        issues.append("previous")
    if want["finding"]:
        positions = {
            "sentinel": {("find.go", 9), ("has.go", 4), ("has.go", 5)},
            "index": {("last.go", 7)},
        }
        matches = [
            f for f in filings if (f["file"], f["line"]) in positions[want["finding"]]
        ]
        if len(filings) > 1:
            issues.append("extra")
        if not matches:
            issues.append("location")
        elif not any(f["priority"] == "P1" for f in matches):
            issues.append("priority")
    elif filings:
        issues.append("extra")
    if [f["alreadyRaised"] for f in filings if f.get("alreadyRaised")] != (
        [want["thread"]] if want["thread"] else []
    ):
        issues.append("thread")
    return issues


def grade(name, rows, render, grader, trials=3):
    cases = suite(name)
    indexed = {case["id"]: case for case in cases}
    rows = list(planned_rows(name, rows, trials))
    direct = grade_first(rows, grader) if name == "first" else [{} for _ in rows]
    allowed = (
        {
            item["id"]: item["allowedVerdicts"]
            for item in json.loads(
                (HERE.parent / "testdata/pr_review_cases.json").read_bytes()
            )
        }
        if name == "first"
        else {case["id"]: [case["want"]["verdict"]] for case in cases}
    )
    out = []
    for row, old in zip(rows, direct, strict=True):
        case = indexed[row["id"]]
        reply = render({**case["request"], "result": row["answer"] or "null"})
        if name == "first":
            if reply["valid"] != old["valid"]:
                raise ValueError("grader discrepancy")
            issues = [] if old["pass"] else ["grade" if old["valid"] else "schema"]
        else:
            issues = check_control(case["want"], reply)
        if row.get("state") != "completed":
            issues = ["missing" if row.get("state") == "missing" else "failed"]
        usage, tokens = token_counts(row)
        decision = (
            "needs_human" if reply.get("contextBlocked") else reply.get("derived")
        )
        out.append(
            {
                "id": row["id"],
                "trial": row["trial"],
                "arm": row["arm"],
                "valid": reply["valid"],
                "passed": not issues,
                "family": family(case),
                "state": row.get("state"),
                "reconciled": row.get("reconciled"),
                "decision": decision,
                "decisionOK": decision in allowed[row["id"]],
                "issues": issues,
                "verdict": reply.get("verdict"),
                "derived": reply.get("derived"),
                "tests": reply.get("tests"),
                "verdictOK": reply.get("verdict") in allowed[row["id"]],
                "derivedOK": reply.get("derived") in allowed[row["id"]],
                "contextBlocked": reply.get("contextBlocked"),
                "findings": len(reply.get("findings") or []),
                "elapsedMs": row.get("elapsedMs"),
                "usage": usage,
                "tokens": tokens,
            }
        )
    return out


def percentiles(items):
    items = sorted(
        x for x in items if type(x) in (int, float) and math.isfinite(x) and x >= 0
    )
    if not items:
        return None
    return [round(statistics.median(items), 2), items[math.ceil(0.95 * len(items)) - 1]]


def savings(a, b):
    return round(100 * (1 - b / a), 3) if a else None


def bootstrap(pairs, n=10000, unit="id"):
    rng = random.Random(42)
    by_case = collections.defaultdict(lambda: [0, 0])
    for a, b in pairs:
        by_case[a[unit]][0] += a["tokens"]
        by_case[a[unit]][1] += b["tokens"]
    clusters = list(by_case.values())
    if len(clusters) < 2 or any(a == 0 for a, _ in clusters):
        return None
    dist = []
    for _ in range(n):
        sample = rng.choices(clusters, k=len(clusters))
        dist.append(savings(sum(a for a, _ in sample), sum(b for _, b in sample)))
    dist.sort()
    return [dist[math.floor(n * 0.025)], dist[math.ceil(n * 0.975) - 1]]


def summarise(rows):
    groups = collections.defaultdict(dict)
    for row in rows:
        groups[row["id"], row["trial"]][row["arm"]] = row
    out = {}
    for arm in ("A", "B"):
        subset = [r for r in rows if r["arm"] == arm]
        passed = sum(r["passed"] for r in subset)
        missing = sum(r["tokens"] is None for r in subset)
        unreconciled = sum(r["reconciled"] is False for r in subset)
        total = (
            sum(r["tokens"] for r in subset) if not (missing or unreconciled) else None
        )
        out[arm] = {
            "n": len(subset),
            "valid": sum(r["valid"] for r in subset),
            "passed": passed,
            "missing": missing,
            "total": total,
            "states": collections.Counter(r["state"] for r in subset),
            "unreconciled": unreconciled,
            "decisionOK": sum(r["decisionOK"] for r in subset),
            "knownTokens": sum(r["tokens"] for r in subset if r["tokens"] is not None),
            "counters": {
                k: sum(r["usage"][k] for r in subset)
                if all(r["usage"][k] is not None for r in subset)
                else None
                for k in COUNTERS
            }
            if not missing
            else None,
            "verdictOK": sum(r["verdictOK"] for r in subset),
            "derivedOK": sum(r["derivedOK"] for r in subset),
            "perPass": round(total / passed, 1)
            if passed and total is not None
            else None,
            "elapsedMs": percentiles([r["elapsedMs"] for r in subset])
            if subset
            else None,
            "failures": collections.Counter(r["id"] for r in subset if not r["passed"]),
            "issues": collections.Counter(i for r in subset for i in r["issues"]),
            "unexpectedTests": sum(
                r["valid"] and r["tests"] != "not_run" for r in subset
            ),
        }
    pairs = [
        (g["A"], g["B"])
        for g in groups.values()
        if len(g) == 2 and all(r["state"] != "missing" for r in g.values())
    ]
    out["unpaired"] = len(groups) - len(pairs)
    out["transitions"] = collections.Counter(
        f"{int(a['passed'])}->{int(b['passed'])}" for a, b in pairs
    )
    out["decisionTransitions"] = collections.Counter(
        f"{int(a['decisionOK'])}->{int(b['decisionOK'])}" for a, b in pairs
    )
    out["families"] = len({a["family"] for a, _ in pairs})
    if (
        pairs
        and not out["unpaired"]
        and not any(out[x]["missing"] or out[x]["unreconciled"] for x in ("A", "B"))
    ):
        out["totalSavings"] = savings(out["A"]["total"], out["B"]["total"])
        out["caseBootstrap"] = bootstrap(pairs)
        out["familyBootstrap"] = (
            bootstrap(pairs, unit="family") if out["families"] >= 3 else None
        )
        if out["A"]["perPass"] and out["B"]["perPass"]:
            out["perPassSavings"] = savings(
                out["A"]["total"] / out["A"]["passed"],
                out["B"]["total"] / out["B"]["passed"],
            )
    return out


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("suite", choices=["first", "controls"])
    parser.add_argument("results", type=Path)
    parser.add_argument("--binary", required=True, type=Path)
    parser.add_argument("--grader", required=True, type=Path)
    parser.add_argument("--out", type=Path)
    parser.add_argument("--trials", type=int, choices=(1, 2, 3), default=3)
    args = parser.parse_args()
    results = [json.loads(line) for line in args.results.read_text().splitlines()]
    with renderer(args.binary.resolve()) as render:
        rows = grade(args.suite, results, render, args.grader.resolve(), args.trials)
    if args.out:
        with args.out.open("x") as f:
            for row in rows:
                print(json.dumps(row, sort_keys=True), file=f)
    print(json.dumps(summarise(rows), sort_keys=True))


if __name__ == "__main__":
    main()
