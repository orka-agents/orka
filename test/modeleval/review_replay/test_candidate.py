import json
import unittest

from candidate import blocks, compact
from project import CONTEXT, DELTA, ESCAPES, Refusal


def pretty(value):
    return json.dumps(value, indent=2, ensure_ascii=False).translate(ESCAPES)


FULL = {"files": [{"path": "é.go", "patch": "@@ -1 +1 @@\n-a < b\n+a && b\u2028"}]}
CHANGE = {"files": [{"path": "é.go", "patch": "@@ -1 +1 @@\n-a\n+a > b"}]}
INPUT = {"schemaVersion": "orka.prReview.input.v1", "prNumber": 1}
PROMPT = f"""Instructions
--- BEGIN {CONTEXT} ---
{pretty(FULL)}
--- END {CONTEXT} ---

Input:
{json.dumps(INPUT)}

Changes
--- BEGIN {DELTA} ---
{pretty(CHANGE)}
--- END {DELTA} ---
Review target
"""


class CandidateTest(unittest.TestCase):
    def test_compact_keeps_every_block_and_the_text_around_them(self):
        result = compact(PROMPT)
        expected = PROMPT
        for value in (FULL, CHANGE):
            body = json.dumps(value, separators=(",", ":"), ensure_ascii=False)
            expected = expected.replace(pretty(value), body.translate(ESCAPES))
        body = json.dumps(INPUT, separators=(",", ":"))
        expected = expected.replace(json.dumps(INPUT), body)
        self.assertEqual(result, expected)
        self.assertLess(len(result), len(PROMPT))
        self.assertIn(r"a \u003c b\n+a \u0026\u0026 b\u2028", result)

    def test_blocks_refuse_ambiguous_or_altered_evidence(self):
        for changed in (
            PROMPT + f"--- END {CONTEXT} ---\n",
            PROMPT.replace('"files": [', '"files": [], "files": [', 1),
            PROMPT.replace('"files": [', '"files":  [', 1),
            PROMPT.replace("Input:", "Input: extra", 1),
            PROMPT.replace("input.v1", "input.v2", 1),
        ):
            with self.subTest(changed=changed), self.assertRaises(Refusal):
                list(blocks(changed))


if __name__ == "__main__":
    unittest.main()
