import json

from cycle import STOP_BEFORE_REPAIR, replay
from evidence import decision, findings, policies, verify_table


def inspect(binary, case, rows, summary, compact):
    observed = []

    def run(role, head, prompt, files):
        if role == "review":
            return json.dumps(decision(head, rows, summary))
        if role != "repair":
            raise ValueError("expected a repair prompt")
        observed.append(prompt)
        return STOP_BEFORE_REPAIR

    steps = replay(binary, case, False, "original", run, compact_evidence=compact)
    if len(steps) != 1 or steps[0]["record"]["blocking"] != len(rows):
        raise ValueError("the controller did not accept every blocker")
    (prompt,) = observed
    payload = json.loads(prompt.split("\n\nInput:\n", 1)[1])
    return steps[0], prompt, payload


def limits(binary, projected_size):
    case = policies()
    rows = findings(case["rules"])
    summary = case["summary"]
    late = rows[0] | {
        "body": "Use the trial rate. "
        + "The draft rate sheet is still under review. " * 9
        + "Correction after the final vote. Keep the old threshold and change only the fee.",
        "recommendation": "Apply the final decision in the body.",
    }
    unicode_row = rows[1] | {
        "title": "会計 و تقريب",
        "body": "日" * 239 + 'e\u0301\n"検算"\t🍋\\' + rows[1]["body"],
    }
    long_row = rows[0] | {
        "body": "A later correction supersedes the initial rule. " * 200
    }
    marker = "ExampleOnly" * 4
    header = " ".join(("Authorization:", "Bearer", marker))
    sensitive = rows[0] | {"body": "x " * 118 + header}
    oversized = [
        rows[i % len(rows)] | {"priority": "P1", "title": f"Rule {i:02d}"}
        for i in range(44)
    ] + [rows[-1]]
    exact = summary + "日" * (8192 - projected_size)
    cases = (
        ("correction", [late, *rows[1:]], summary, True),
        ("unicode", [rows[0], unicode_row, *rows[2:]], summary, True),
        ("limit", rows, exact, True),
        ("past_limit", rows, exact + "日", False),
        ("long_summary", rows, summary * 60, False),
        ("long_body", [long_row], summary, False),
        ("redacted", [sensitive, *rows[1:]], summary, False),
        ("priority_last", oversized, summary, False),
        ("priority_first", oversized[::-1], summary, False),
    )
    results = {}
    for name, active, text, fits in cases:
        baseline, before, old = inspect(binary, case, active, text, False)
        step, after, new = inspect(binary, case, active, text, True)
        if baseline != step or ("reviewEvidenceFormat" in new) != fits:
            raise ValueError(f"unexpected evidence choice in {name}")
        if fits:
            verify_table(new["reviewEvidence"], text, active, step)
            if name == "limit" and len(new["reviewEvidence"]) != 8192:
                raise ValueError("incorrect evidence boundary")
        elif before != after:
            raise ValueError(f"changed the fallback prompt in {name}")
        if name == "redacted" and (
            marker[:7] in after or "[REDACTED]" not in old["reviewEvidence"]
        ):
            raise ValueError("expected the original redaction")
        results[name] = "complete" if fits else "unchanged"
    return results
