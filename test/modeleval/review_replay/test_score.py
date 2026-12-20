import copy
import unittest

from pairs import schedule, suite
from score import check_control, grade, percentiles, planned_rows, summarise, token_counts


def samples():
    cases = suite("controls")
    rows = []
    for pair, entry in enumerate(schedule(len(cases), 1)):
        case = cases[entry["case"]]
        for arm in entry["order"]:
            rows.append(
                {
                    "pair": pair,
                    "case": entry["case"],
                    "trial": 1,
                    "id": case["id"],
                    "arm": arm,
                    "model": "example",
                    "effortRequested": "default",
                    "answer": "{}",
                    "state": "completed",
                    "elapsedMs": 12,
                    "usage": {
                        "input_tokens": 100 if arm == "A" else 90,
                        "output_tokens": 10,
                        "cache_read_input_tokens": 25,
                        "cache_creation_input_tokens": 5,
                    },
                }
            )
    return rows


def summary(rows):
    def render(_request):
        return {"valid": False}

    return summarise(grade("controls", rows, render, None, trials=1))


class TestScoring(unittest.TestCase):
    def test_schedule_is_reproducible_and_order_alternates(self):
        for count in (12, 14):
            plan = schedule(count)
            self.assertEqual(plan[:count], schedule(count, 1))
            for trial in (1, 2, 3):
                self.assertEqual(
                    sorted(r["case"] for r in plan if r["trial"] == trial),
                    list(range(count)),
                )
            for i in range(count):
                order = [r["order"] for r in plan if r["case"] == i]
                self.assertEqual(order, [order[0], order[0][::-1], order[0]])

    def test_incomplete_run_is_never_a_positive_result(self):
        for rows, n in [(samples()[:-1], 1), (samples()[:-2], 1), ([], 14)]:
            result = summary(rows)
            self.assertEqual(result["unpaired"], n)
            self.assertNotIn("totalSavings", result)
            self.assertEqual(sum(result[a]["missing"] for a in "AB"), 28 - len(rows))
            self.assertEqual(sum(result[a]["n"] for a in "AB"), 28)

    def test_failed_request_still_costs_tokens(self):
        rows = samples()
        rows[0].update(state="failed", answer=None, elapsedMs=None)
        result = summary(rows)
        self.assertEqual(result["A"]["total"], 14 * 140)
        self.assertEqual(result["B"]["total"], 14 * 130)
        self.assertEqual(result[rows[0]["arm"]]["issues"]["failed"], 1)
        self.assertNotIn("perPassSavings", result)
        self.assertIsNone(percentiles([None, -1]))
        self.assertEqual(percentiles([None, 100, 50]), [75, 100])

    def test_missing_zero_invalid_and_unreconciled(self):
        row = samples()[0]
        row["usage"]["cache_creation_input_tokens"] = 0
        self.assertEqual(token_counts(row)[1], 135)
        row["cacheWriteReported"] = False
        counts, total = token_counts(row)
        self.assertIsNone(counts["cache_creation_input_tokens"])
        self.assertEqual(total, 135)
        for bad in [-1, None, True, 2.5, "3"]:
            rows = samples()
            rows[0]["usage"]["output_tokens"] = bad
            self.assertNotIn("totalSavings", summary(rows))
        rows = samples()
        rows[0]["reconciled"] = False
        result = summary(rows)
        self.assertNotIn("totalSavings", result)
        self.assertEqual(result[rows[0]["arm"]]["unreconciled"], 1)
        self.assertIsNone(result[rows[0]["arm"]]["total"])
        self.assertGreater(result[rows[0]["arm"]]["knownTokens"], 0)

    def test_conflicting_cache_contract_is_rejected(self):
        rows = samples()
        rows[0]["cacheWriteReported"] = False
        with self.assertRaises(ValueError):
            summary(rows)

    def test_invalid_or_mixed_pairs_are_rejected(self):
        rows = samples()
        for update in [
            {"arm": "x"},
            {"pair": -1},
            {"case": False},
            {"trial": 2},
            {"id": "incorrect"},
            {"model": "different"},
            {"effortRequested": "high"},
            {"reconciled": "yes"},
            {"state": None},
        ]:
            broken = copy.deepcopy(rows)
            broken[0].update(update)
            with self.assertRaises(ValueError):
                list(planned_rows("controls", broken, 1))
        with self.assertRaises(ValueError):
            list(planned_rows("controls", rows + rows[:1], 1))

    def test_incomplete_delta_requires_complete_rescan(self):
        case = next(c for c in suite("controls") if c["id"] == "incomplete-delta")
        self.assertEqual(case["request"]["delta"][0]["patch"], "")
        result = {
            "valid": True,
            "mode": "full",
            "rescan": True,
            "gap": False,
            "verdict": "passed",
            "derived": "passed",
            "tests": "not_run",
            "contextBlocked": False,
        }
        self.assertEqual(check_control(case["want"], result), [])
        for change in ({"mode": "incremental"}, {"rescan": False}, {"gap": True}):
            self.assertIn("rescan", check_control(case["want"], result | change))

    def test_context_gate_and_raw_verdict_are_distinct(self):
        def render(_request):
            return {
                "valid": True,
                "verdict": "passed",
                "derived": "passed",
                "contextBlocked": True,
                "tests": "not_run",
            }

        scored = grade("controls", samples(), render, None, trials=1)
        row = next(x for x in scored if x["id"] == "incomplete-files")
        self.assertFalse(row["verdictOK"])
        self.assertFalse(row["derivedOK"])
        self.assertTrue(row["decisionOK"])
        self.assertFalse(row["passed"])


if __name__ == "__main__":
    unittest.main()
