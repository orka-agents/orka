import copy
import unittest

from cycle_score import meter, result, score

OLD = "a" * 40
NEW = "b" * 40


def counts(n):
    return {
        "inputTokens": 100 * n,
        "cachedInputTokens": 70 * n,
        "outputTokens": 20 * n,
        "reasoningOutputTokens": 5 * n,
        "totalTokens": 120 * n,
    }


def stage(role, head, **data):
    return {
        "role": role,
        "head": head,
        "state": "completed",
        "toolCalls": 2,
        "elapsedMs": 50,
        "complete": True,
        "usage": [{"last": counts(1), "total": counts(1)}],
        **data,
    }


def evidence():
    clean = stage(
        "review", OLD, recordHead=OLD, verdict="passed", blocking=0, repairable=False
    )
    review = {
        **clean,
        "verdict": "needs_changes",
        "blocking": 1,
        "repairable": True,
        "matched": True,
    }
    repair = stage("repair", OLD, deliveredHead=NEW)
    follow = {
        **clean,
        "role": "re_review",
        "head": NEW,
        "recordHead": NEW,
        "priorResolved": True,
        "checks": {"head": NEW, "hidden": True, "frozen": True, "visible": True},
    }
    model = {"model": "test", "effort": "low"}
    runs = {
        "clean": [clean],
        "defect": [review, repair, follow],
        "human": [{**review, "repairable": False}],
    }
    cases = [{"id": truth, "head": OLD, "trial": 1, "truth": truth} for truth in runs]
    rows = [
        {**model, "id": name, "trial": 1, "arm": arm, "stages": copy.deepcopy(stages)}
        for arm in ("A", "B")
        for name, stages in runs.items()
    ]
    return {**model, "cases": cases, "arms": ["A", "B"]}, rows


class UsageTests(unittest.TestCase):
    def test_equal_size_calls_and_duplicate_notifications(self):
        attempt = stage("review", OLD)
        first = attempt["usage"][0]
        second = {"last": counts(1), "total": counts(2)}
        attempt["usage"] = [first, first, second, second]
        measured = meter(attempt)
        self.assertEqual(measured["requests"], 2)
        self.assertEqual(measured["tokens"], 240)
        self.assertEqual(measured["freshInput"], 60)
        self.assertEqual(measured["cachedInput"], 140)
        self.assertEqual(measured["output"], 40)
        self.assertEqual(measured["reasoning"], 10)

    def test_malformed_counters(self):
        for bad in [
            {"totalTokens": 190},
            {"inputTokens": 2.5},
            {"cachedInputTokens": 101},
            {"reasoningOutputTokens": 25},
            {"cachedInputTokens": -1},
            {"reasoningOutputTokens": True},
            {"cachedInputTokens": None},
        ]:
            attempt = stage("review", OLD)
            attempt["usage"][0]["last"].update(bad)
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                meter(attempt)

    def test_gaps_prior_totals_and_resets(self):
        a = {"last": counts(1), "total": counts(1)}
        b = {"last": counts(1), "total": counts(2)}
        c = {"last": counts(1), "total": counts(3)}
        for events in [[], [b], [a, c], [a, b, a]]:
            with self.subTest(events=events), self.assertRaises(ValueError):
                meter(stage("review", OLD, usage=events))


class OutcomeTests(unittest.TestCase):
    def setUp(self):
        self.plan, self.rows = evidence()
        self.defect = self.plan["cases"][1]
        self.steps = self.rows[1]["stages"]

    def test_distinct_truth_and_stage_counts(self):
        report = score(self.plan, self.rows)
        self.assertTrue(report["comparable"])
        arm = report["arms"]["A"]
        self.assertEqual(arm["all"]["tokensPerCorrect"], 200)
        self.assertEqual(arm["byTruth"]["defect"]["tokensPerCorrect"], 360)
        self.assertEqual(arm["all"]["stages"]["repair"]["tokens"], 120)
        self.assertEqual(arm["all"]["stages"]["review"]["tokens"], 360)
        self.assertEqual(arm["all"]["observed"]["toolCalls"], 10)

    def test_exact_heads_and_accepted_findings(self):
        for index, change in [
            (0, {"matched": False}),
            (0, {"repairable": False}),
            (0, {"recordHead": NEW}),
            (0, {"verdict": "passed", "blocking": 0}),
            (1, {"head": NEW}),
            (1, {"deliveredHead": OLD}),
            (1, {"deliveredHead": None}),
            (2, {"head": OLD}),
            (2, {"recordHead": OLD}),
            (2, {"blocking": 1}),
            (2, {"verdict": "needs_human"}),
            (2, {"role": "review"}),
            (2, {"priorResolved": False}),
            (2, {"checks": None}),
        ]:
            steps = copy.deepcopy(self.steps)
            steps[index].update(change)
            with self.subTest(change=change):
                self.assertNotIn(result(self.defect, steps), {"correct", "recovered"})

    def test_checks_on_final_head(self):
        for key in ("visible", "hidden", "frozen", "head"):
            steps = copy.deepcopy(self.steps)
            steps[2]["checks"][key] = OLD if key == "head" else False
            self.assertEqual(result(self.defect, steps), "unverified_repair")

    def test_unnecessary_repair_and_wrong_escalation(self):
        self.rows[0]["stages"][0]["open"] = 1
        self.assertEqual(score(self.plan, self.rows)["arms"]["A"]["all"]["correct"], 3)
        self.rows[0]["stages"].extend(self.steps[1:])
        self.rows[2]["stages"][0]["repairable"] = True
        arm = score(self.plan, self.rows)["arms"]["A"]["all"]
        self.assertEqual(arm["correct"], 1)
        self.assertEqual(arm["tokensPerCorrect"], 840)
        self.assertEqual(arm["outcomes"]["wrong_escalation"], 1)

    def test_failed_attempt_retained_on_retry(self):
        self.steps.insert(1, stage("repair", OLD, state="failed"))
        summary = score(self.plan, self.rows)["arms"]["A"]["byTruth"]["defect"]
        self.assertEqual(summary["outcomes"], {"recovered": 1})
        self.assertEqual(summary["tokensPerCorrect"], 480)
        self.assertEqual(summary["observed"]["failedAttempts"], 1)

    def test_unresolved_run_still_costs_tokens(self):
        self.steps.pop()
        summary = score(self.plan, self.rows)["arms"]["A"]
        self.assertEqual(summary["all"]["tokensPerCorrect"], 240)
        self.assertIsNone(summary["byTruth"]["defect"]["tokensPerCorrect"])

    def test_second_fix_needs_a_distinct_head_and_final_check(self):
        third = "c" * 40
        initial, repair, final = self.steps
        steps = [
            initial,
            repair,
            {**initial, "head": NEW, "role": "re_review", "recordHead": NEW},
            {**repair, "head": NEW, "deliveredHead": third},
            {**final, "head": third, "recordHead": third},
        ]
        self.assertEqual(result(self.defect, steps), "unverified_repair")
        steps[-1]["checks"]["head"] = third
        self.assertEqual(result(self.defect, steps), "correct")
        steps[-2]["deliveredHead"] = OLD
        self.assertEqual(result(self.defect, steps), "missing_or_stale_delivery")

    def test_missing_run_and_partial_usage(self):
        self.rows.pop()
        self.steps.insert(0, stage("review", OLD, state="failed", complete=False))
        report = score(self.plan, self.rows)
        self.assertFalse(report["comparable"])
        for arm in report["arms"].values():
            self.assertIsNone(arm["all"]["tokensPerCorrect"])
        self.assertEqual(report["arms"]["A"]["all"]["observed"]["tokens"], 720)
        self.assertEqual(report["arms"]["B"]["all"]["outcomes"]["missing"], 1)

    def test_empty_failed_measurement_is_not_zero_cost_evidence(self):
        self.steps.insert(
            0, stage("review", OLD, state="failed", usage=[], complete=False)
        )
        summary = score(self.plan, self.rows)["arms"]["A"]["all"]
        self.assertIsNone(summary["tokensPerCorrect"])
        self.assertEqual(summary["observed"]["incomplete"], 1)

    def test_mixed_settings_or_unscheduled_rows_rejected(self):
        for field, value in [
            ("model", "other"),
            ("effort", "different"),
            ("trial", True),
            ("arm", "C"),
            ("stages", []),
        ]:
            rows = copy.deepcopy(self.rows)
            rows[0][field] = value
            with self.subTest(field=field), self.assertRaises(ValueError):
                score(self.plan, rows)
        with self.assertRaises(ValueError):
            score(self.plan, self.rows + [self.rows[0]])
        self.plan["cases"].append(self.defect)
        with self.assertRaises(ValueError):
            score(self.plan, self.rows)


class PairedTests(unittest.TestCase):
    def test_requests_can_change_without_changing_tokens(self):
        plan, rows = evidence()
        rows[1]["stages"][1]["usage"].append({"last": counts(1), "total": counts(2)})
        rows[4]["stages"][1]["usage"] = [{"last": counts(2), "total": counts(2)}]
        report = score(plan, reversed(rows))
        self.assertEqual(report["baseline"], "A")
        pair = report["paired"]["B"]
        delta = pair["all"]["delta"]
        self.assertEqual(delta["total"]["requests"], -1)
        self.assertEqual(delta["total"]["tokens"], 0)
        self.assertEqual(delta["stages"]["repair"]["requests"], -1)
        self.assertEqual(
            pair["byTruth"]["clean"]["delta"]["stages"]["repair"]["requests"], 0
        )
        self.assertEqual(pair["all"]["deltaByOutcome"], {"bothCorrect": delta})
        plan["arms"].reverse()
        reverse = score(plan, rows)["paired"]["A"]["all"]["delta"]
        self.assertEqual(reverse["total"]["requests"], 1)

    def test_recovered_pair_charges_failed_attempt(self):
        plan, rows = evidence()
        rows[1]["stages"].insert(1, stage("repair", OLD, state="failed"))
        report = score(plan, rows)
        costs = report["arms"]["A"]["byTruth"]["defect"]["perCorrect"]
        self.assertEqual(costs["tokens"], 480)
        self.assertEqual(costs["requests"], 4)
        self.assertEqual(costs["failedAttempts"], 1)
        pair = report["paired"]["B"]["all"]
        self.assertEqual(pair["outcomes"]["bothCorrect"], 3)
        self.assertEqual(
            pair["deltaByOutcome"]["bothCorrect"]["total"],
            {
                "requests": -1,
                "attempts": -1,
                "failedAttempts": -1,
                "toolCalls": -2,
                "freshInput": -30,
                "cachedInput": -70,
                "output": -20,
                "tokens": -120,
            },
        )

    def test_equal_accuracy_can_hide_gains_and_losses(self):
        plan, rows = evidence()
        rows[0]["stages"].extend(rows[1]["stages"][1:])
        rows[4]["stages"].pop()
        for index in (2, 5):
            rows[index]["stages"][0]["matched"] = False
        rows[5]["stages"][0]["toolCalls"] = 3
        report = score(plan, rows)
        pair = report["paired"]["B"]["all"]
        self.assertEqual(
            pair["outcomes"],
            {
                "bothCorrect": 0,
                "gained": 1,
                "lost": 1,
                "neitherCorrect": 1,
            },
        )
        groups = pair["deltaByOutcome"]
        self.assertEqual(groups["gained"]["total"]["requests"], -2)
        self.assertEqual(groups["lost"]["total"]["requests"], -1)
        self.assertEqual(groups["neitherCorrect"]["total"]["toolCalls"], 1)
        self.assertEqual(pair["delta"]["total"]["requests"], -3)
        self.assertEqual(pair["delta"]["total"]["toolCalls"], -5)
        self.assertEqual(report["arms"]["A"]["all"]["perCorrect"]["requests"], 7)
        self.assertIsNone(report["arms"]["A"]["byTruth"]["human"]["perCorrect"])

    def test_pairs_use_scheduled_trial_and_compare_each_arm_to_first(self):
        plan, rows = evidence()
        plan["arms"].append("C")
        rows.extend([{**row, "arm": "C"} for row in rows[:3]])
        plan["cases"].append({**plan["cases"][0], "trial": 2})
        rows.extend([{**row, "trial": 2} for row in rows[::3]])
        rows[3]["stages"] = [stage("review", OLD, state="failed")]
        rows[-3]["stages"] = [stage("review", OLD, state="failed")]
        paired = score(plan, rows[3:] + rows[:3])["paired"]
        self.assertEqual(paired["B"]["all"]["scheduled"], 4)
        clean = paired["B"]["byTruth"]["clean"]["outcomes"]
        self.assertEqual(clean["lost"], 1)
        self.assertEqual(clean["gained"], 1)
        self.assertEqual(paired["C"]["all"]["outcomes"]["bothCorrect"], 3)
        self.assertEqual(paired["C"]["all"]["outcomes"]["gained"], 1)

    def test_missing_and_partial_pairs_withhold_deltas_for_affected_groups(self):
        plan, rows = evidence()
        rows.pop()
        for index in (1, 4):
            rows[index]["stages"][1]["complete"] = False
        report = score(plan, rows)
        paired = report["paired"]["B"]
        self.assertFalse(report["comparable"])
        self.assertEqual(paired["all"]["missingPairs"], 1)
        self.assertEqual(paired["all"]["incompletePairs"], 1)
        self.assertEqual(paired["all"]["outcomes"]["bothCorrect"], 2)
        for group in (
            paired["all"],
            paired["byTruth"]["defect"],
            paired["byTruth"]["human"],
        ):
            self.assertIsNone(group["delta"])
            self.assertIsNone(group["deltaByOutcome"])
        self.assertEqual(paired["byTruth"]["clean"]["delta"]["total"]["tokens"], 0)
        self.assertIsNone(report["arms"]["A"]["all"]["perCorrect"])
        self.assertIsNone(report["arms"]["B"]["all"]["perCorrect"])


if __name__ == "__main__":
    unittest.main()
