import argparse
import json
import re
from collections import Counter
from pathlib import Path

FIELDS = (
    "inputTokens",
    "cachedInputTokens",
    "outputTokens",
    "reasoningOutputTokens",
    "totalTokens",
)
SHA = re.compile(r"[0-9a-f]{40}(?:[0-9a-f]{24})?")
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")
TRUTHS = ("clean", "defect", "human")
ROLES = ("review", "repair", "re_review")
SUCCESS = ("correct", "recovered")
OUTCOME_FIELDS = {
    "recordHead",
    "verdict",
    "blocking",
    "repairable",
    "matched",
    "priorResolved",
    "checks",
    "deliveredHead",
}
COSTS = (
    "requests",
    "attempts",
    "failedAttempts",
    "toolCalls",
    "freshInput",
    "cachedInput",
    "output",
    "tokens",
)


def require(condition, message):
    if not condition:
        raise ValueError(message)


def count(value):
    require(type(value) is int and value >= 0, "expected a nonnegative integer")
    return value


def counters(raw):
    require(isinstance(raw, dict), "missing usage counters")
    row = {field: count(raw.get(field)) for field in FIELDS}
    require(
        row["cachedInputTokens"] <= row["inputTokens"]
        and row["reasoningOutputTokens"] <= row["outputTokens"]
        and row["inputTokens"] + row["outputTokens"] == row["totalTokens"],
        "inconsistent usage counters",
    )
    return row


def meter(stage):
    events = stage["usage"]
    require(isinstance(events, list), "expected ordered per-request usage")
    require(type(stage["complete"]) is bool, "missing accounting completeness")
    total = dict.fromkeys(FIELDS, 0)
    previous = None
    requests = 0
    for event in events:
        last, current = counters(event["last"]), counters(event["total"])
        if previous == (last, current):
            continue
        require(
            last["totalTokens"] > 0
            and all(total[k] + last[k] == current[k] for k in FIELDS),
            "usage gap, prior context or counter reset",
        )
        previous = last, current
        total = current
        requests += 1
    require(requests or not stage["complete"], "complete stage has no usage")
    return Counter(
        requests=requests,
        toolCalls=count(stage["toolCalls"]),
        elapsedMs=count(stage["elapsedMs"]),
        freshInput=total["inputTokens"] - total["cachedInputTokens"],
        cachedInput=total["cachedInputTokens"],
        output=total["outputTokens"],
        reasoning=total["reasoningOutputTokens"],
        tokens=total["totalTokens"],
        incomplete=int(not stage["complete"]),
        attempts=1,
        failedAttempts=int(stage["state"] == "failed"),
    )


def is_head(value):
    return isinstance(value, str) and SHA.fullmatch(value) is not None


def result(case, stages):
    truth = case["truth"]
    head = case["head"]
    seen = {head}
    expected = "review"
    closed = False
    failures = 0
    for stage in stages:
        role = stage["role"]
        if closed or role != expected or stage["head"] != head:
            return "unexpected_transition"
        if stage["state"] == "failed":
            if stage.get("deliveredHead") or stage.get("recordHead"):
                return "uncertain_outcome"
            failures += 1
            continue
        if role == "repair":
            delivered = stage.get("deliveredHead")
            if not is_head(delivered) or delivered in seen:
                return "missing_or_stale_delivery"
            seen.add(delivered)
            head, expected = delivered, "re_review"
            continue

        if stage.get("recordHead") != head:
            return "unaccepted_review"
        verdict = stage["verdict"]
        blockers = count(stage["blocking"])
        repairable = stage["repairable"]
        require(type(repairable) is bool, "expected a repairability decision")
        if truth == "clean":
            if verdict != "passed" or blockers or repairable:
                return "clean_rejected"
        elif truth == "human":
            if (
                verdict not in ("needs_human", "needs_changes")
                or (verdict == "needs_changes" and not blockers)
                or repairable
                or stage.get("matched") is not True
            ):
                return "wrong_escalation"
        elif verdict == "needs_changes":
            if not blockers or not repairable or stage.get("matched") is not True:
                return "unresolved"
            expected = "repair"
            continue
        elif role != "re_review" or verdict != "passed" or blockers or repairable:
            return "unresolved"
        elif stage.get("priorResolved") is not True:
            return "missing_closure"
        else:
            tests = stage.get("checks") or {}
            if (
                tests.get("head") != head
                or tests.get("hidden") is not True
                or tests.get("frozen") is not True
                or tests.get("visible") is not True
            ):
                return "unverified_repair"
        closed = True
    if not closed:
        return "incomplete_cycle"
    return "recovered" if failures else "correct"


def run_key(row):
    case_id = row["id"]
    require(isinstance(case_id, str) and case_id, "invalid case ID")
    trial = count(row["trial"])
    require(trial > 0, "trial numbers start at one")
    return case_id, trial


def aggregate(runs):
    outcomes = Counter(outcome for outcome, _ in runs)
    totals = Counter()
    by_role = {role: Counter() for role in ROLES}
    for _, stages in runs:
        for role, usage in stages:
            totals.update(usage)
            by_role[role].update(usage)
    correct = sum(outcomes[outcome] for outcome in SUCCESS)
    comparable = bool(correct and not totals["incomplete"] and not outcomes["missing"])
    return {
        "scheduled": len(runs),
        "correct": correct,
        "outcomes": dict(outcomes),
        "observed": dict(totals),
        "stages": {role: dict(stats) for role, stats in by_role.items()},
        "tokensPerCorrect": totals["tokens"] / correct if comparable else None,
        "perCorrect": {k: totals[k] / correct for k in COSTS} if comparable else None,
    }


def cost_delta(pairs):
    totals = dict.fromkeys(COSTS, 0)
    stages = {role: dict.fromkeys(COSTS, 0) for role in ROLES}
    for before, after in pairs:
        for sign, (_, attempts) in ((-1, before), (1, after)):
            for role, usage in attempts:
                for key in COSTS:
                    change = sign * usage[key]
                    totals[key] += change
                    stages[role][key] += change
    return {"total": totals, "stages": stages}


def paired(reference, candidate, keys):
    groups = {
        (True, True): "bothCorrect",
        (False, True): "gained",
        (True, False): "lost",
        (False, False): "neitherCorrect",
    }
    buckets = {name: [] for name in groups.values()}
    missing = incomplete = 0
    pairs = []
    for key in keys:
        if key not in reference or key not in candidate:
            missing += 1
            continue
        pair = reference[key], candidate[key]
        if any(usage["incomplete"] for _, stages in pair for _, usage in stages):
            incomplete += 1
        outcome = tuple(run[0] in SUCCESS for run in pair)
        buckets[groups[outcome]].append(pair)
        pairs.append(pair)
    measured = not (missing or incomplete)
    return {
        "scheduled": len(keys),
        "missingPairs": missing,
        "incompletePairs": incomplete,
        "outcomes": {name: len(group) for name, group in buckets.items()},
        "delta": cost_delta(pairs) if measured else None,
        "deltaByOutcome": {
            name: cost_delta(group) for name, group in buckets.items() if group
        }
        if measured
        else None,
    }


def index_launches(rows):
    by_run = {}
    for row in rows:
        key = row["arm"], run_key(row)
        require(key not in by_run, "duplicate list of launches")
        tasks = row["launches"]
        require(isinstance(tasks, list) and tasks, "empty list of launches")
        by_run[key] = tasks
    return by_run


def reconcile_launches(stages, launches):
    require(len(stages) == len(launches), "missing attempt or launch")
    seen = set()
    for stage, launch in zip(stages, launches, strict=True):
        task = launch["task"]
        require(
            isinstance(task, str)
            and task
            and task == task.strip()
            and task not in seen
            and all(stage[k] == launch[k] for k in ("task", "role", "head")),
            "attempt does not match launch order or identity",
        )
        if launch["role"] != "repair":
            require(
                launch["recorded"] is bool(stage.get("recordHead")),
                "review record and launch disagree",
            )
        seen.add(task)

    discarded = set()
    conflict = False
    next_attempt = None
    for i in reversed(range(len(launches))):
        launch = launches[i]
        if "supersededBy" not in launch:
            next_attempt = i
            continue
        require(next_attempt is not None, "missing replacement")
        winner = launches[next_attempt]
        accepted = stages[next_attempt]
        require(
            launch["supersededBy"] == winner["task"]
            and launch["role"] in ("review", "re_review")
            and launch["role"] == winner["role"]
            and launch["head"] == winner["head"]
            and stages[i]["state"] == accepted["state"] == "completed"
            and OUTCOME_FIELDS.isdisjoint(stages[i])
            and "deliveredHead" not in accepted
            and accepted.get("recordHead") == winner["head"],
            "invalid superseded review",
        )
        for entry in (launch, winner):
            require(
                DIGEST.fullmatch(entry.get("inputDigest", ""))
                and DIGEST.fullmatch(entry.get("decisionDigest", "")),
                "missing review digest",
            )
        require(launch["inputDigest"] == winner["inputDigest"], "changed review input")
        if launch["decisionDigest"] != winner["decisionDigest"]:
            conflict = True
        discarded.add(i)
    return discarded, conflict


def measure_run(case, stages, launches):
    require(isinstance(stages, list) and stages, "empty run")
    discarded, conflict = set(), False
    if launches is not None:
        discarded, conflict = reconcile_launches(stages, launches)
    observed = []
    decisions = []
    for i, stage in enumerate(stages):
        require(stage["role"] in ROLES, "unexpected role")
        require(stage["state"] in ("failed", "completed"), "unexpected state")
        require(is_head(stage["head"]), "invalid stage head")
        usage = meter(stage)
        if i in discarded:
            usage.update(
                supersededAttempts=1,
                supersededRequests=usage["requests"],
                supersededTokens=usage["tokens"],
            )
        else:
            decisions.append(stage)
        observed.append((stage["role"], usage))
    outcome = result(case, decisions)
    if conflict and outcome in SUCCESS:
        outcome = "conflicting_reviews"
    return outcome, observed


def score(plan, rows, launches=None):
    checked = 0
    ledger = index_launches(launches) if launches is not None else None
    cases = {}
    arms = plan["arms"]
    require(
        isinstance(arms, list)
        and len(arms) >= 2
        and all(isinstance(a, str) and a for a in arms)
        and len(arms) == len(set(arms)),
        "need distinct arms",
    )
    for case in plan["cases"]:
        key = run_key(case)
        require(key not in cases, "duplicate scheduled case")
        require(is_head(case["head"]) and case["truth"] in TRUTHS, "invalid case")
        cases[key] = case
    require(cases, "empty plan")
    runs = {arm: {} for arm in arms}
    for row in rows:
        arm = row["arm"]
        key = run_key(row)
        require(arm in runs and key in cases, "unscheduled run")
        require(key not in runs[arm], "duplicate run")
        for field in ("model", "effort"):
            require(
                isinstance(plan[field], str)
                and plan[field]
                and row[field] == plan[field],
                "model or resolved effort mismatch",
            )
        stages = row["stages"]
        tasks = None
        if ledger is not None:
            require((arm, key) in ledger, "missing list of launches")
            tasks = ledger.pop((arm, key))
            checked += len(tasks)
        runs[arm][key] = measure_run(cases[key], stages, tasks)
    require(not ledger, "launch list without a corresponding run")

    by_truth = {
        truth: [key for key, case in cases.items() if case["truth"] == truth]
        for truth in TRUTHS
    }
    summary = {}
    for arm, recorded in runs.items():
        ordered = {key: recorded.get(key, ("missing", [])) for key in cases}
        summary[arm] = {
            "all": aggregate(list(ordered.values())),
            "byTruth": {
                truth: aggregate([ordered[key] for key in keys])
                for truth, keys in by_truth.items()
                if keys
            },
        }
    comparable = all(s["all"]["tokensPerCorrect"] is not None for s in summary.values())
    baseline = arms[0]
    comparisons = {
        arm: {
            "all": paired(runs[baseline], runs[arm], cases),
            "byTruth": {
                truth: paired(runs[baseline], runs[arm], keys)
                for truth, keys in by_truth.items()
                if keys
            },
        }
        for arm in arms[1:]
    }
    report = {
        "arms": summary,
        "comparable": comparable,
        "baseline": baseline,
        "paired": comparisons,
    }
    if ledger is not None:
        report["launchesChecked"] = checked
    return report


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("plan", type=Path)
    parser.add_argument("attempts", type=Path)
    parser.add_argument(
        "--launches", type=Path, help="Check every attempt against a separate Task list"
    )
    args = parser.parse_args()
    try:
        plan = json.loads(args.plan.read_text(encoding="utf-8"))
    except ValueError:
        parser.error("invalid cycle plan")
    with args.attempts.open(encoding="utf-8") as stream:
        rows = (json.loads(line) for line in stream if line.strip())
        try:
            if args.launches is None:
                report = score(plan, rows)
            else:
                with args.launches.open(encoding="utf-8") as source:
                    ledger = (json.loads(line) for line in source if line.strip())
                    report = score(plan, rows, ledger)
        except (ValueError, KeyError, TypeError, AttributeError) as error:
            parser.error(f"invalid cycle evidence ({type(error).__name__})")
    print(json.dumps(report, indent=2, allow_nan=False))


if __name__ == "__main__":
    main()
