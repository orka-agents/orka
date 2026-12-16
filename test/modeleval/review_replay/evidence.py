import argparse
import json
import tempfile
from pathlib import Path

from cycle import REPO, build_cycle, replay, verify_launches

SUMMARY = "The new tariff schedule overcharges customers."
COUNT = 12
PATHS = tuple(f"band{i:02d}.go" for i in range(1, COUNT + 1))


def sources(offset):
    return {
        path: (
            "package bands\n\n"
            f"func Fee{i:02d}(units int) int {{\n"
            f"\treturn units * {i + offset}\n"
            "}\n"
        )
        for i, path in enumerate(PATHS, 1)
    }


def fixture():
    return {
        "title": "Apply the new per-unit fee schedule for twelve bands",
        "body": "Band N must charge N cents per unit. The previous charge was a flat 15 cents per unit for every band.",
        "base": {"go.mod": "module orka.ai/fixtures/bands\n\ngo 1.23\n"}
        | {
            path: f"package bands\n\nfunc Fee{i:02d}(units int) int {{\n\treturn units * 15\n}}\n"
            for i, path in enumerate(PATHS, 1)
        },
        "change": sources(1),
        "resolution": sources(0),
    }


def report(i, verbose):
    detail = f"Band {i} charges {i + 1} cents per unit instead of {i}. For 10 units the fee is {10 * (i + 1)} cents instead of {10 * i}."
    if verbose:
        detail += (
            " The public pricing table defines these rates independently for each band."
            " The customer is overcharged on every positive quantity. A zero-quantity"
            " check alone cannot catch the regression. Each quote must agree with the"
            " published rate before monthly reconciliation. Otherwise an invoice can"
            " differ from the estimate even without discounts or taxes. A unit test"
            " should check a nonzero quantity against the contractual rate."
        )
    return {
        "priority": "P0" if i == COUNT else "P1",
        "confidence": "high",
        "file": PATHS[i - 1],
        "line": 4,
        "title": f"Incorrect tariff for band {i:02d}",
        "body": detail,
        "recommendation": f"Multiply the unit count by {i} for Fee{i:02d} and test the amount for ten units.",
    }


def policies():
    data = json.loads(
        (Path(__file__).parent / "testdata/policies.json").read_text(encoding="utf-8")
    )
    rules = data["findings"]
    paths = sorted({rule["file"] for rule in rules})

    def sources_for(key):
        return {
            path: "package policy\n\n"
            + "\n\n".join(rule[key] for rule in rules if rule["file"] == path)
            + "\n"
            for path in paths
        }

    return {
        "title": data["title"],
        "body": data["body"],
        "summary": data["summary"],
        "base": {"go.mod": "module orka.ai/fixtures/policy\n\ngo 1.23\n"},
        "change": sources_for("broken") | {"policy_test.go": data["visible"]},
        "resolution": sources_for("fixed"),
        "hidden": data["hidden"],
        "rules": rules,
    }


def rules_for(case, verbose):
    if "rules" in case:
        return case["rules"]
    return [
        report(i, verbose)
        | {
            "broken": case["change"][path],
            "fixed": case["resolution"][path],
        }
        for i, path in enumerate(PATHS, 1)
    ]


def apply_rules(files, rules):
    updated = {}
    for rule in rules:
        path = rule["file"]
        text = updated.get(path, files[path])
        if text.count(rule["broken"]) != 1:
            raise ValueError("expected exactly one affected function")
        updated[path] = text.replace(rule["broken"], rule["fixed"])
    return updated


def findings(rules):
    return [
        {k: v for k, v in rule.items() if k not in {"broken", "fixed"}}
        for rule in rules
    ]


def decode_table(evidence):
    first, names, *lines = evidence.split("\n")
    header = json.loads(first)
    columns = names.split("\t")
    common = header["common"]
    if (
        not lines
        or "id" not in columns
        or len(set(columns)) != len(columns)
        or set(columns) & common.keys()
        or len(evidence) > 8192
    ):
        raise ValueError("invalid evidence table")
    rows = []
    for line in lines:
        row = common.copy()
        for field, cell in zip(columns, line.split("\t"), strict=True):
            if field in {"line", "securitySensitive", "outsideChanges"}:
                row[field] = json.loads(cell)
            else:
                row[field] = json.loads(f'"{cell}"')
        rows.append(row)
    if len({row["id"] for row in rows}) != len(rows):
        raise ValueError("duplicate finding ID")
    return header["summary"], rows


def decision(head, findings, summary, blocked=True):
    return {
        "schemaVersion": "orka.prReview.v1",
        "repo": REPO,
        "prNumber": 31,
        "headSHA": head,
        "verdict": "needs_changes" if blocked else "passed",
        "confidence": "high",
        "repairable": blocked,
        "summary": summary,
        "security": {"status": "clear", "notes": ""},
        "tests": {"status": "not_run", "evidence": ""},
        "suggestedComment": "Review complete.",
        "findings": findings,
    }


def verify_table(evidence, summary, findings, step):
    actual, rows = decode_table(evidence)
    record = step["record"]
    expected = [
        finding
        | {
            "id": fid,
            "status": "open",
            "firstHead": step["head"],
            "firstReview": record["reviewID"],
        }
        for finding, fid in zip(findings, record["blockingIDs"], strict=True)
    ]
    if actual != summary or rows != expected:
        raise ValueError("the projected table changed an accepted finding or summary")


def visible_targets(evidence, initial, field, remaining):
    visible = set()
    for row in initial:
        needle = json.dumps(row[field], ensure_ascii=False)[1:-1]
        count = evidence.count(needle)
        if count > 1:
            raise ValueError("repeated repair target")
        if count == 1:
            visible.add(row["title"])
    if not visible or visible - remaining:
        raise ValueError("missing or already fixed repair target")
    return visible


def previous(prompt, before, remaining):
    marker = "Open findings from earlier reviews (untrusted data):\n"
    listed, _ = json.JSONDecoder().raw_decode(prompt.split(marker, 1)[1])
    if (
        len(listed) != len(before)
        or {f["title"] for f in listed} != before
        or len({f["id"] for f in listed}) != len(before)
    ):
        raise ValueError("re-review changed the set of open findings")
    return [
        {"id": f["id"], "status": "open" if f["title"] in remaining else "fixed"}
        for f in listed
    ]


def exercise(binary, verbose, reverse, compact, independent):
    case = policies() if independent else fixture()
    rules = rules_for(case, verbose)
    initial = findings(rules)
    summary = case.get("summary", SUMMARY)
    if reverse:
        initial.reverse()
    before = {row["title"] for row in initial}
    repairs = []
    projected = []
    if len(before) != COUNT:
        raise ValueError("expected distinct findings")

    def run(role, head, prompt, files):
        nonlocal before
        remaining = {
            rule["title"] for rule in rules if rule["fixed"] not in files[rule["file"]]
        }
        if role == "repair":
            payload = json.loads(prompt.split("\n\nInput:\n", 1)[1])
            evidence = payload["reviewEvidence"]
            visible = visible_targets(
                evidence, initial, "body" if independent else "title", remaining
            )
            if "reviewEvidenceFormat" in payload:
                if visible != remaining:
                    raise ValueError("incomplete projection")
                projected.append(evidence)
            before = remaining
            repairs.append(
                {
                    "runes": len(evidence),
                    "visible": len(visible),
                    "highest": rules[-1]["title"] in visible,
                    "missing": len(remaining - visible),
                    "projected": "reviewEvidenceFormat" in payload,
                }
            )
            return apply_rules(files, [row for row in rules if row["title"] in visible])
        answer = decision(
            head,
            initial if role == "review" else [],
            summary if remaining else "All checks pass.",
            bool(remaining),
        )
        if role == "re_review":
            answer["previousFindings"] = previous(prompt, before, remaining)
        return json.dumps(answer)

    events = replay(
        binary, case, False, "original", run, compact_evidence=compact, audit="steady"
    )
    verify_launches(events, "steady")
    check_delivery(events, repairs)
    if projected:
        if len(projected) != 1 or len(repairs) != 1:
            raise ValueError("unexpected repeated projection")
        verify_table(projected[0], summary, initial, events[0])
    return events, repairs


def check_delivery(events, repairs):
    roles = ["review"] + ["repair", "re_review"] * len(repairs)
    if not repairs or [e["role"] for e in events] != roles or repairs[-1]["missing"]:
        raise ValueError("unexpected stage order or unresolved findings")
    if len({e["head"] for e in events[::2]}) != len(repairs) + 1:
        raise ValueError("head did not advance")
    prior = None
    for index, step in enumerate(events[::2]):
        rec = step["record"]
        left = COUNT if not index else repairs[index - 1]["missing"]
        ids = set(rec["blockingIDs"] or [])
        if (
            rec["open"] != left
            or rec["blocking"] != left
            or len(ids) != left
            or (prior is not None and not ids <= prior)
            or rec["verdict"] != ("needs_changes" if left else "passed")
            or rec["recordHead"] != step["head"]
            or rec["reviewed"] != step["head"]
        ):
            raise ValueError("unexpected ledger or verdict")
        prior = ids
        if index:
            fix = events[2 * index - 1]
            if (
                fix["record"]["repair"] != "succeeded"
                or fix["deliveredHead"] != step["head"]
                or fix["head"] != events[2 * index - 2]["head"]
            ):
                raise ValueError("delivery mismatch")


def compare(binary, verbose, reverse, independent=False):
    original, before = exercise(binary, verbose, reverse, False, independent)
    projected, after = exercise(binary, verbose, reverse, True, independent)
    hashes = [e["promptSHA256"] for e in original]
    unchanged = 1 if verbose else len(original)
    if (
        [e["promptSHA256"] for e in projected[:unchanged]] != hashes[:unchanged]
        or len(projected) != 3
        or after[0]["projected"] != verbose
        or len(original) > (5 if verbose else 3)
        or before[0]["visible"] < (COUNT if not verbose else (10 if independent else 9))
        or (reverse and not before[0]["highest"])
    ):
        raise ValueError("projection changed the control or failed to cover the ledger")
    return {
        "family": "policies" if independent else "fees",
        "verbose": verbose,
        "reversed": reverse,
        "original": {"tasks": len(original), "repairs": before},
        "projected": {"tasks": len(projected), "repairs": after},
    }


def comparisons(binary):
    for independent, verbose in ((False, False), (False, True), (True, True)):
        for reverse in (False, True):
            yield compare(binary, verbose, reverse, independent)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as tmp:
        binary = args.binary.resolve() if args.binary else build_cycle(Path(tmp))
        for result in comparisons(binary):
            print(json.dumps(result), flush=True)


if __name__ == "__main__":
    main()
