import argparse
import json
import subprocess
import tempfile
from collections import Counter
from pathlib import Path

from cycle import build_cycle, fixtures, replay, scripted, verify, verify_launches
from evidence import comparisons
from evidence_limits import limits
from renderer import ROOT


def launch_faults(stage):
    return (f"{stage}_usage", f"{stage}_usage_ack", f"{stage}_receipt")


COMMON = (
    "steady",
    "review",
    "ack",
    "result",
    "overlap",
    "ci_command",
    "omitted",
    *launch_faults("review"),
)
REPAIR = (
    "repair",
    "push",
    "delivered",
    "re_review",
    "lag",
    "delivery_poll",
    "late_receipt",
    "repair_identity",
    *launch_faults("repair"),
    *launch_faults("re_review"),
)
CHAIN = ("earlier_push", "earlier_pass")
OVERLAPS = ("overlap", "late_receipt", "ci_command")
DELAYED = ("lag", "delivery_poll", "contributor", *CHAIN)


def scenarios():
    for case in fixtures():
        for clean, partial in ((True, False), (False, False), (False, True)):
            if partial and "partial" not in case:
                continue
            truth = "clean" if clean else case["truth"]
            modes = COMMON + REPAIR + ("contributor",) if truth == "defect" else COMMON
            if partial:
                modes += CHAIN
            for mode in modes:
                yield case, truth, partial, mode


def controller_tests(binary):
    tests = (
        "ReviewDispatchSurvivesQueuedItemWriteFailure",
        "ReviewDispatchBindsTheComparison",
        "ReviewDispatchNeedsComparisonEvidence",
        "ReviewDispatchRespectsHeadAndOwnership",
        "ReviewDispatchRecoversOnlyTheRecordedTask",
        "ReviewDispatchRequiresDurableSelection",
        "ReviewDispatchRetriesWithoutCreationReceipt",
        "DispatchRecoversAcrossCarryForward",
        "DispatchRejectsUnverifiedTaskBeforeCarry",
        "ReviewRequestersKeepTheRequestWhenTheItemWriteFails",
        "InventoryKeepsPendingReviewAcrossTemporarySkip",
        "InventoryConfirmsMissingReviewBeforeReplacing",
        "TemporarySkipDoesNotSuppressReplacement",
        "FailedReviewTaskBacksOffNextInventory",
        "RepairRestartReusesTaskAndPushRecord",
        "RepairUsageRecovery",
        "ChecksTheRepairBranchBeforeDeferring",
        "BoundsWaitAfterRepairPush",
        "LateRepairRequiresCurrentReview",
        "LateRepairRequiresMatchingLaunch",
        "CIBlockedReviewKeepsOnlyTheVerifiedTask",
        "GreenCommandStartsFreshReview",
        "ReviewStopSurvivesCancellation",
        "StoppedReviewCleansValidationWithoutApplyingResult",
        "WorkflowPollCooldownTracksPullRequestInventory",
        "ConfirmsOnlyContinuousRepairPushes",
        "PreservesCurrentReviewOnOlderPoll",
        "LimitsConflictingHeadChecks",
        "SkipsTimestampOnlyPullRequestWrites",
        "KeepsReviewOfOmittedOpenPR",
        "LimitsOmittedPullRequestLookups",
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
                scripted(
                    case, truth == "clean", partial, contributor=mode == "contributor"
                ),
                audit=mode,
            )
            verify(steps, truth, partial)
            verify_launches(steps, mode)
        except Exception as exc:
            kind = "partial" if partial else truth
            raise RuntimeError(f"failed {case['id']} {kind} {mode}") from exc
        totals.update(step["role"] for step in steps)
        totals["cycles"] += 1
        totals["faults"] += int(mode not in ("steady", "omitted", *OVERLAPS, *DELAYED))
        totals["delayed_heads"] += int(mode in DELAYED)
        totals["overlaps"] += int(mode in OVERLAPS)
        totals["omissions"] += int(mode == "omitted")
        totals["tasks"] += len(steps[-1]["audit"]["launches"])
        totals["attributed"] += steps[-1]["audit"]["attributed"]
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
        pairs = list(comparisons(binary))
        policy = next(pair for pair in pairs if pair["family"] == "policies")
        checks = limits(binary, policy["projected"]["repairs"][0]["runes"])
        print(
            json.dumps(
                {
                    "controller_tests": checked,
                    **totals,
                    "evidence_pairs": len(pairs),
                    "evidence_limits": checks,
                },
                sort_keys=True,
            )
        )


if __name__ == "__main__":
    main()
