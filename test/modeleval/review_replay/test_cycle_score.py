import copy
import unittest

from cycle_score import meter, result, score


OLD = "a" * 40
NEW = "b" * 40


def counts(n):
    return dict(
        inputTokens=100 * n,
        cachedInputTokens=70 * n,
        outputTokens=20 * n,
        reasoningOutputTokens=5 * n,
        totalTokens=120 * n,
    )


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
    cases = [
        {"id": truth, "head": OLD, "trial": 1, "truth": truth} for truth in runs
    ]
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


if __name__ == "__main__":
    unittest.main()
