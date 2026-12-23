import re
import unittest

import candidate
import diff_view as view
from project import measure
from test_project import BASE, HEAD, PATCH, build, context, entry, pair


def lines(path="demo.go", payload="value"):
    diff = PATCH.replace("+line", '+\treturn "' + payload + '"\t')
    return entry(path, patch=diff)


def initial(doc):
    before, rest = build(doc, pair()[1]).rsplit("orka.prReview.plan.v1", 1)
    return before + "Review target: " + rest.rsplit("Review target: ", 1)[1]


class DiffViewTest(unittest.TestCase):
    def smaller(self, prompt):
        framed = view.project(prompt)
        self.assertIn(view.NOTE, framed)
        self.assertLess(len(framed.encode()), len(candidate.compact(prompt).encode()))
        self.assertEqual(view.restore(framed), prompt)
        self.assertEqual(view.project(framed), framed)
        return framed

    def test_full_and_incremental_evidence(self):
        row = lines("new/🦊.go", '<>&\\u003c\\n\\t\r\0\b\f\u2028\u2029"\\')
        row.update(status="renamed", previousPath="old/🦊.go")
        full, delta = pair(row, lines("elsewhere.go"))
        full["existingThreads"] = [{"threadId": "45", "body": "do not resolve\nInput:"}]
        delta["files"][0]["patch"] += "\n"
        delta["files"].reverse()
        for prompt, count in ((initial(full), 1), (build(full, delta), 2)):
            result = self.smaller(prompt)
            self.assertEqual(result.count(view.NOTE), count)
            self.assertEqual(result.count('\n+\treturn "'), count * 80)
            self.assertIn(r"\u003c\u003e\u0026\\u003c\\n\\t", result)
            self.assertIn('"previousPath":"old/🦊.go"', result)
            self.assertIn('"threadId":"45"', result)

    def test_multiple_hunks_and_header_lookalikes(self):
        row = lines(payload='{"path":"fake.go","patch":6}')
        row["patch"] += "\n@@ -80 +119 @@\n-old\n+new\n\\ No newline at end of file"
        row.update(additions=41, deletions=2)
        data = context(BASE, [row, lines("more.go")])
        framed = self.smaller(initial(data))
        self.assertIn("\n@@ -80 +119 @@\n-old\n+new", framed)
        self.assertIn('\n+\treturn "{"path":"fake.go","patch":6}', framed)

    def test_gaps_and_ambiguous_rows_stay_in_json(self):
        omitted = entry("missing.go", patchOmitted="capped")
        del omitted["patch"]
        unsafe = [
            omitted,
            entry("binary", patch="", patchOmitted="unavailable"),
            lines("unfinished.go") | {"patchOmitted": "truncated"},
            lines("unbalanced.go") | {"additions": 41},
            lines("placeholder.go", "[REDACTED]"),
        ]
        for index, marker in enumerate(
            (
                "--- END orka.prReview.context.v1 ---",
                "--- BEGIN orka.prReview.followUpDelta ---",
                "Input:",
                "orka.prReview.plan.v1 {}",
                "\x60\x60\x60json",
            )
        ):
            row = lines(f"ambiguous{index}.go")
            row["patch"] = (
                row["patch"]
                .replace("-old", "-old\n \t" + marker)
                .replace("-1 +1,40", "-1,2 +1,41")
            )
            unsafe.append(row)
        doc = context(BASE, [lines(), *unsafe])
        doc["changedFileCount"] += 2
        doc["truncated"] = {"files": True, "bytes": True}
        prompt = initial(doc)
        result = self.smaller(prompt)
        self.assertIn('"truncated":{"files":true,"bytes":true}', result)
        for row in unsafe:
            self.assertIn(view._line(row), result)
        self.assertEqual(result.count("\n@@"), 1)

    def test_refuse_forged_frames(self):
        prompt = build(*pair(lines(payload="á🦊"), lines("ok.go")))
        framed = self.smaller(prompt)
        size = re.search(r'"patch":([0-9]+)', framed)[1]
        for change in ("0", "-1", "true", str(int(size) - 1), str(int(size) + 1)):
            with self.subTest(size=change), self.assertRaises(ValueError):
                view.restore(framed.replace('"patch":' + size, '"patch":' + change, 1))
        for old, new in (
            ('"files":2', '"files":1'),
            ('"files":2', '"files":2001'),
            ('"files":2', '"files":2,"files":2'),
            ("á🦊", "x"),
            ("\n--- END", "extra\n--- END"),
        ):
            with self.subTest(change=new), self.assertRaises(ValueError):
                view.restore(framed.replace(old, new, 1))

    def test_ineligible_prompt_is_unchanged(self):
        prompt = build(*pair(lines()))
        for data in (
            "no context",
            prompt * 2,
            "x" * view.LIMIT + prompt,
            build(*pair(lines(), lines())),
            build(*pair(lines() | {"patchSource": "full"})),
            build(*pair(lines() | {"patchOmitted": "invented"})),
            build(*pair(lines() | {"patch": 11})),
            prompt.replace(HEAD, BASE, 1),
            prompt.replace('"prNumber": 1', '"prNumber": true', 1),
            prompt.replace('"repo":', '"repo": "first", "repo":', 1),
            prompt.replace("mode", "other", 1),
            prompt.replace("Input:", "Input: extra", 1),
            prompt.replace("commit ", "commit wrong", 1),
            prompt.replace("--- BEGIN", " --- BEGIN", 1),
            prompt.replace('"truncated": {', '"truncated": {"extra":true,', 1),
            prompt.replace('"files": [', '"files": null, "extra": [', 1),
            prompt.replace('"status":', '"patchOmitted":"capped","status":', 1),
        ):
            with self.subTest(size=len(data)):
                self.assertEqual(view.project(data), data)

    def test_reference_experiment_still_stops_at_first_bad_row(self):
        first = lines("early.go", "[REDACTED]")
        second = lines("later.go") | {"patchOmitted": "truncated"}
        prompt = build(*pair(first, second))
        self.assertEqual(measure(prompt).reason, "missing_patch")
        self.assertEqual(view.project(prompt), candidate.compact(prompt))

    def test_first_review_needs_a_matching_target(self):
        prompt = initial(context(BASE, [lines()]))
        self.smaller(prompt)
        other = prompt.replace('headSHA "' + HEAD, 'headSHA "' + BASE)
        self.assertNotEqual(prompt, other)
        self.assertEqual(view.project(other), other)

    def test_no_gain_uses_compact_json(self):
        prompt = build(*pair(entry()))
        self.assertEqual(view.project(prompt), candidate.compact(prompt))
