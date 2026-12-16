import argparse
import json
import subprocess
import tempfile
from collections import Counter
from pathlib import Path

from cycle import build_cycle, fixtures, replay, scripted, verify
from renderer import ROOT

COMMON = ("steady", "review", "ack", "result")
REPAIR = ("repair", "push", "delivered", "re_review", "lag")


def scenarios():
    for case in fixtures():
        for clean, partial in ((True, False), (False, False), (False, True)):
            if partial and "partial" not in case:
                continue
            truth = "clean" if clean else case["truth"]
            modes = COMMON + REPAIR if truth == "defect" else COMMON
            for mode in modes:
                yield case, truth, partial, mode


def verify_launches(steps, mode):
    receipt = steps[-1]["audit"]
    expected_fault = mode != "steady"
    if receipt["mode"] != mode or receipt["fired"] is not expected_fault:
        raise RuntimeError("fault did not fire as planned")
    if (
        receipt["polls"] != 3
        or receipt["late"] != 0
        or receipt["stable"] is not True
        or receipt["head"] != steps[-1]["head"]
    ):
        raise RuntimeError("a completed review did not stay settled")
    launches = []
    repairs = {}
    for step in steps:
        repair = step["role"] == "repair"
        name = step["record"]["task"]
        launches.append(
            {
                "task": name,
                "agent": "repairer" if repair else "reviewer",
                "head": step["head"],
            }
        )
        if repair:
            repairs[name] = step["deliveredHead"]
    if (
        receipt["launches"] != launches
        or len({entry["task"] for entry in launches}) != len(steps)
        or len({(entry["head"], entry["agent"]) for entry in launches}) != len(steps)
    ):
        raise RuntimeError("accepted Tasks differ from the scripted cycle")
    if receipt["repairs"] != repairs or receipt["deliveries"] != list(repairs.values()):
        raise RuntimeError("unexpected repair or delivery")


def controller_tests(binary):
    tests = (
        "ReviewDispatchSurvivesQueuedItemWriteFailure",
        "ReviewDispatchRespectsHeadAndOwnership",
        "ReviewDispatchRecoversOnlyTheRecordedTask",
        "ReviewDispatchRequiresDurableSelection",
        "ReviewDispatchRetriesWithoutCreationReceipt",
        "ReviewRequestersKeepTheRequestWhenTheItemWriteFails",
        "InventoryKeepsPendingReviewAcrossTemporarySkip",
        "InventoryConfirmsMissingReviewBeforeReplacing",
        "TemporarySkipDoesNotSuppressReplacement",
        "FailedReviewTaskBacksOffNextInventory",
        "RepairRestartReusesTaskAndPushRecord",
        "ChecksTheRepairBranchBeforeDeferring",
        "ExhaustiveReviewPasses",
        "ReviewTaskAdoptionRejectsFabricatedContext",
        "ReviewTaskAdoptionFailsClosedWhenContextCannotBeReproduced",
        "ReviewTaskFinalizesItsBindingAfterARecordingFailure",
    )
    pattern = "^TestRepositoryMonitor(" + "|".join(tests) + ")$"
    directory = ROOT / "internal/controller"
    names = subprocess.check_output(
        [binary, "-test.list", pattern], cwd=directory, text=True
    ).splitlines()
    if set(names) != {"TestRepositoryMonitor" + name for name in tests}:
        raise RuntimeError("incomplete RepositoryMonitor regression suite")
    subprocess.run(
        [binary, "-test.run", pattern, "-test.timeout=3m"], cwd=directory, check=True
    )
    return len(tests)


def evaluate(binary):
    totals = Counter()
    for case, truth, partial, mode in scenarios():
        try:
            steps = replay(
                binary,
                case,
                truth == "clean",
                "original",
                scripted(case, truth == "clean", partial),
                audit=mode,
            )
            verify(steps, truth, partial)
            verify_launches(steps, mode)
        except Exception as exc:
            kind = "partial" if partial else truth
            raise RuntimeError(f"failed {case['id']} {kind} {mode}") from exc
        totals.update(step["role"] for step in steps)
        totals["cycles"] += 1
        totals["faults"] += int(mode not in ("steady", "lag"))
        totals["delayed_heads"] += int(mode == "lag")
        totals["tasks"] += len(steps[-1]["audit"]["launches"])
        totals["post_completion_polls"] += steps[-1]["audit"]["polls"]
    return totals


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as tmp:
        binary = args.binary.resolve() if args.binary else build_cycle(Path(tmp))
        checked = controller_tests(binary)
        totals = evaluate(binary)
        print(json.dumps({"controller_tests": checked, **totals}, sort_keys=True))


if __name__ == "__main__":
    main()
