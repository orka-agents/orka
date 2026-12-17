import unittest
from collections import Counter
from copy import deepcopy

from scheduling import scenarios, verify_launches


class SchedulingTests(unittest.TestCase):
    def test_control_and_interrupted_cycles(self):
        cases = list(scenarios())
        self.assertEqual(len(cases), 312)
        self.assertEqual(
            Counter(mode for _, _, _, mode in cases),
            {
                "steady": 19,
                "review": 19,
                "ack": 19,
                "result": 19,
                "review_usage": 19,
                "review_usage_ack": 19,
                "review_receipt": 19,
                "repair_identity": 8,
                "repair_usage": 8,
                "repair_usage_ack": 8,
                "repair_receipt": 8,
                "re_review_usage": 8,
                "re_review_usage_ack": 8,
                "re_review_receipt": 8,
                "repair": 8,
                "push": 8,
                "delivered": 8,
                "re_review": 8,
                "lag": 8,
                "overlap": 19,
                "ci_command": 19,
                "omitted": 19,
                "delivery_poll": 8,
                "late_receipt": 8,
                "contributor": 8,
                "earlier_push": 1,
                "earlier_pass": 1,
            },
        )
        self.assertEqual(
            {("partial" if partial else truth) for _, truth, partial, _ in cases},
            {"clean", "defect", "human", "partial"},
        )

    def test_reject_incomplete_or_extra_work(self):
        steps = [
            {"role": "review", "head": "a", "record": {"task": "first"}},
            {
                "role": "repair",
                "head": "a",
                "record": {"task": "fix"},
                "deliveredHead": "b",
            },
            {"role": "re_review", "head": "b", "record": {"task": "last"}},
        ]
        launches = [
            {"task": "first", "agent": "reviewer", "head": "a"},
            {"task": "fix", "agent": "repairer", "head": "a"},
            {"task": "last", "agent": "reviewer", "head": "b"},
        ]
        steps[-1]["audit"] = {
            "mode": "review",
            "fired": True,
            "launches": launches,
            "attributed": 3,
            "deliveries": ["b"],
            "repairs": {"fix": "b"},
            "polls": 3,
            "late": 0,
            "stable": True,
            "head": "b",
        }
        verify_launches(steps, "review")
        for change in (
            {"mode": "ack"},
            {"fired": False},
            {"late": 1},
            {"attributed": 2},
            {"attributed": 4},
            {"stable": False},
            {"polls": 0},
            {"head": "a"},
            {"launches": launches + [launches[0]]},
            {"launches": launches[:-1]},
            {"launches": launches[:2] + [launches[2] | {"head": "a"}]},
            {"launches": [launches[0] | {"task": "replacement"}] + launches[1:]},
            {"deliveries": ["b", "b"]},
            {"repairs": {"fix": "other"}},
        ):
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                bad = deepcopy(steps)
                bad[-1]["audit"].update(change)
                verify_launches(bad, "review")
