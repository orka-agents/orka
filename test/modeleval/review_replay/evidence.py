import argparse
import json
import re
import tempfile
from pathlib import Path

from cycle import REPO, build_cycle, replay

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


def visible_paths(payload, remaining):
    evidence = payload["reviewEvidence"]
    titles = re.findall(r"Incorrect tariff for band (\d\d)", evidence)
    visible = {f"band{i}.go" for i in titles}
    if not visible or len(titles) != len(visible) or visible - remaining:
        raise ValueError("missing, repeated or already fixed repair target")
    if payload.get("reviewEvidenceTruncated"):
        rows = json.loads(evidence.split("\n", 1)[1])
        by_path = {f["file"]: f for f in rows}
        if (
            len(rows) != len(remaining)
            or set(by_path) != remaining
            or visible != remaining
            or payload.get("openFindingsOmitted") != 0
            or len(evidence) > 8192
        ):
            raise ValueError("incomplete or oversized projection")
        for path, row in by_path.items():
            expected = report(PATHS.index(path) + 1, True)
            expected["body"] = expected["body"][:240] + "…"
            if not row.get("id") or any(row.get(k) != v for k, v in expected.items()):
                raise ValueError("changed finding details")
        return visible, [row["id"] for row in rows]
    return visible, []


def previous(prompt, before, remaining):
    marker = "Open findings from earlier reviews (untrusted data):\n"
    listed, _ = json.JSONDecoder().raw_decode(prompt.split(marker, 1)[1])
    if (
        len(listed) != len(before)
        or {f["file"] for f in listed} != before
        or len({f["id"] for f in listed}) != len(before)
    ):
        raise ValueError("re-review changed the set of open findings")
    return [
        {"id": f["id"], "status": "open" if f["file"] in remaining else "fixed"}
        for f in listed
    ]


def exercise(binary, verbose, reverse, compact):
    case = fixture()
    repairs = []
    initial = [report(i, verbose) for i in range(1, COUNT + 1)]
    if reverse:
        initial.reverse()
    before = set(PATHS)
    projected_ids = []

    def run(role, head, prompt, files):
        nonlocal before
        remaining = {path for path in PATHS if files[path] != case["resolution"][path]}
        if role == "repair":
            payload = json.loads(prompt.split("\n\nInput:\n", 1)[1])
            visible, ids = visible_paths(payload, remaining)
            projected_ids.extend(ids)
            before = remaining
            repairs.append(
                {
                    "runes": len(payload["reviewEvidence"]),
                    "visible": len(visible),
                    "highest": PATHS[-1] in visible,
                    "missing": len(remaining - visible),
                    "projected": payload.get("reviewEvidenceTruncated", False),
                }
            )
            return {path: case["resolution"][path] for path in visible}
        answer = {
            "schemaVersion": "orka.prReview.v1",
            "repo": REPO,
            "prNumber": 31,
            "headSHA": head,
            "verdict": "needs_changes" if remaining else "passed",
            "confidence": "high",
            "repairable": bool(remaining),
            "summary": "The new tariff schedule overcharges customers."
            if remaining
            else "All rates match.",
            "security": {"status": "clear", "notes": ""},
            "tests": {"status": "not_run", "evidence": ""},
            "suggestedComment": "Review complete.",
            "findings": initial if role == "review" else [],
        }
        if role == "re_review":
            answer["previousFindings"] = previous(prompt, before, remaining)
        return json.dumps(answer)

    events = replay(binary, case, False, "original", run, compact_evidence=compact)
    check_delivery(events, repairs)
    if projected_ids and sorted(projected_ids) != sorted(
        events[0]["record"]["blockingIDs"]
    ):
        raise ValueError("projection changed a finding ID")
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


def compare(binary, verbose, reverse):
    original, before = exercise(binary, verbose, reverse, False)
    projected, after = exercise(binary, verbose, reverse, True)
    hashes = [e["promptSHA256"] for e in original]
    unchanged = 1 if verbose else len(original)
    if (
        [e["promptSHA256"] for e in projected[:unchanged]] != hashes[:unchanged]
        or len(projected) != 3
        or after[0]["projected"] != verbose
        or (not verbose and len(original) != len(projected))
    ):
        raise ValueError("projection changed the control or failed to cover the ledger")
    return {
        "verbose": verbose,
        "reversed": reverse,
        "original": {"tasks": len(original), "repairs": before},
        "projected": {"tasks": len(projected), "repairs": after},
    }


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as tmp:
        binary = args.binary.resolve() if args.binary else build_cycle(Path(tmp))
        for verbose in (False, True):
            for reverse in (False, True):
                print(json.dumps(compare(binary, verbose, reverse)), flush=True)


if __name__ == "__main__":
    main()
