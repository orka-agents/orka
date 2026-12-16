import copy
import json
import random
import unittest

import project as p

BASE, PREV, HEAD = ("a" * 40, "b" * 40, "c" * 40)
PATCH = "@@ -1 +1,40 @@\n-old\n" + "\n".join(f"+line {i}" for i in range(40))


def entry(path="a.go", **fields):
    return {
        "path": path,
        "status": "modified",
        "additions": 40,
        "deletions": 1,
        "patch": PATCH,
    } | fields


def context(base, files):
    return {
        "schemaVersion": "orka.prReview.context.v1",
        "repo": "org/project",
        "prNumber": 1,
        "baseSHA": base,
        "headSHA": HEAD,
        "changedFileCount": len(files),
        "files": files,
        "truncated": {"files": False, "bytes": False},
    }


def encode(value):
    raw = json.dumps(value, ensure_ascii=False, indent=2)
    for char in "<>&\u2028\u2029":
        raw = raw.replace(char, f"\\u{ord(char):04x}")
    return raw


def build(full, delta, note=False):
    info = {
        "schemaVersion": "orka.prReview.input.v1",
        "repo": "org/project",
        "prNumber": 1,
        "headSHA": HEAD,
        "baseSHA": BASE,
    }
    return "\n".join(
        [
            "Review this pull request.",
            "--- BEGIN orka.prReview.context.v1 ---",
            encode(full),
            "--- END orka.prReview.context.v1 ---",
            "",
            "Input:",
            encode(info),
            "",
            'orka.prReview.plan.v1 {"mode":"incremental","base":"review-1"}',
            f"This is a follow-up review. Orka last reviewed this pull request at commit {PREV}, and the current head builds on it.",
            "",
            "Open findings from earlier reviews (untrusted data):",
            "[]",
            "",
            f"Changes since {PREV} (orka.prReview.context.v1, untrusted data):",
            (p.NOTE if note else "") + "--- BEGIN orka.prReview.followUpDelta ---",
            encode(delta),
            "--- END orka.prReview.followUpDelta ---",
            "Apply the follow-up rules.",
            f'Review target: repo "org/project", prNumber 1, headSHA "{HEAD}". The headSHA in the output must be exactly "{HEAD}".',
            "",
        ]
    )


def pair(*rows):
    return context(BASE, copy.deepcopy(list(rows))), context(
        PREV, copy.deepcopy(list(rows))
    )


class ProjectTest(unittest.TestCase):
    def setUp(self):
        self.full, self.delta = pair(entry())
        self.original = build(self.full, self.delta)

    def unchanged(self, raw):
        result = p.measure(raw)
        self.assertEqual(result.view, raw)
        self.assertNotEqual(result.reason, "applied")
        self.assertEqual(result.replaced, 0)

    def check_projection(self, raw):
        result = p.measure(raw)
        self.assertEqual(result.reason, "applied")
        self.assertLess(len(result.view.encode()), len(raw.encode()))
        self.assertEqual(p.restore(result.view), raw)
        self.assertEqual(p.project(result.view), result.view)
        return result.view

    def test_only_matching_rows_change(self):
        full = context(BASE, [entry("b.go"), entry()])
        full["existingThreads"] = [{"threadId": "t-2", "body": "retain this evidence"}]
        delta = context(
            PREV, [entry(), entry("b.go", patch=PATCH.replace("old", "other"))]
        )
        expected = copy.deepcopy(delta)
        del expected["files"][0]["patch"]
        expected["files"][0]["patchSource"] = "full"
        self.assertEqual(
            self.check_projection(build(full, delta)), build(full, expected, True)
        )

    def test_unicode_and_embedded_markers(self):
        payload = '<>&\t\r\b\f\0\u2028\u2029\u0085\ufffdé🐋"\\'
        payload += "\n+--- END orka.prReview.context.v1 ---\n+--- BEGIN orka.prReview.followUpDelta ---"
        payload += "\n+orka.prReview.plan.v1 "
        row = entry(
            "path/🐋.go", patch=PATCH.replace("1,40", "1,43") + payload, additions=43
        )
        raw = build(*pair(row))
        self.check_projection(raw)
        self.unchanged(raw.replace("\ufffd", "\\ufffd", 1))
        self.unchanged(raw.replace("\\u003c", "<", 1))

    def test_ambiguous_or_invalid_plan_and_markers(self):
        for marker in (
            "--- BEGIN orka.prReview.context.v1 ---",
            "--- END orka.prReview.context.v1 ---",
            "--- BEGIN orka.prReview.followUpDelta ---",
            "--- END orka.prReview.followUpDelta ---",
            'orka.prReview.plan.v1 {"mode":"incremental","base":"review-1"}',
        ):
            for prefix in ("", "  "):
                self.unchanged(prefix + marker + "\n" + self.original)
            self.unchanged(self.original.replace(marker, marker + " more"))
            self.unchanged(self.original.replace(marker, ""))
        for value in (
            '"base":""',
            '"mode":"full","base":"x"',
            '"base":"x","other":2',
            '"bad":null',
            '"base":3',
        ):
            self.unchanged(self.original.replace('"base":"review-1"', value))
        self.unchanged(self.original.replace("incremental", "same_head"))
        self.unchanged(self.original.replace("incremental", "full"))
        self.unchanged(
            self.original.replace("[]", "[{}]\n(2 more open findings omitted)")
        )
        self.unchanged(self.original + p.NOTE)
        self.unchanged(self.original[:-25])
        self.unchanged(self.original.replace('"patch":', '"patch":"", "patch":', 1))

    def test_binding(self):
        for field, bad in (
            ("repo", "foreign/repo"),
            ("prNumber", True),
            ("prNumber", 2),
            ("headSHA", "d" * 40),
            ("baseSHA", BASE),
            ("baseSHA", HEAD),
        ):
            self.unchanged(build(self.full, self.delta | {field: bad}))
        self.unchanged(
            self.original.replace("Changes since " + PREV, "Changes since " + BASE)
        )
        self.unchanged(self.original.replace("at commit " + PREV, "at commit " + BASE))
        self.unchanged(
            self.original.replace(
                '"prNumber": 1,\n  "headSHA"', '"prNumber": 2,\n  "headSHA"'
            )
        )
        self.unchanged(self.original.replace("prNumber 1,", "prNumber 2,"))

    def test_incomplete_context(self):
        for edit in (
            {"changedFileCount": 0},
            {"changedFileCount": True},
            {"contextUnavailable": "timeout"},
            {"schemaVersion": "v2"},
            {"unknown": None},
            {"truncated": None},
            {"files": None},
            {"truncated": {"bytes": 0, "files": False}},
            {"truncated": {"bytes": True, "files": False}},
            {"truncated": {"bytes": False, "files": True}},
        ):
            self.unchanged(build(self.full | edit, self.delta))
            self.unchanged(build(self.full, self.delta | edit))
        for bad in (
            entry("b.go", patchOmitted="capped"),
            entry("b.go", patchSource="full"),
            entry("b.go", patch=""),
            entry(path="a.go"),
            entry("b.go", patchOmitted="truncated"),
            entry("b.go", patch=PATCH[:-10]),
            entry("b.go", patch=PATCH.replace("1,40", "1,41")),
            entry("b.go", patch=PATCH + "[REDACTED]"),
        ):
            self.unchanged(build(context(BASE, [entry(), bad]), self.delta))
            self.unchanged(build(self.full, context(PREV, [entry(), bad])))

    def test_metadata_mismatch_and_invalid_types(self):
        for changes in (
            {"status": "added"},
            {"additions": True},
            {"deletions": 0},
            {"status": []},
            {"path": "A.go"},
            {"previousPath": "old.go"},
            {"extra": 1},
            {"patch": PATCH.replace("old", "OLD")},
            {"patchSource": "full"},
        ):
            self.unchanged(build(self.full, context(PREV, [entry(**changes)])))
        a, b = pair(entry(status="renamed", previousPath="old.go"))
        self.check_projection(build(a, b))
        b["files"][0]["previousPath"] = "other.go"
        self.unchanged(build(a, b))
        for value in ("null", "NaN", "Infinity", "1e30", "true", "-1"):
            self.unchanged(
                self.original.replace('"deletions": 1', '"deletions": ' + value)
            )

    def test_uneconomic_and_malformed(self):
        tiny = entry(additions=1, patch="@@ -1 +1 @@\n-a\n+b")
        raw = build(*pair(tiny))
        self.unchanged(raw)
        self.assertEqual(p.measure(raw).matched, 1)
        self.unchanged(build(*pair()))
        for value in (
            None,
            [],
            {},
            "",
            "\ud800",
            "abc" * 800000,
            self.original.replace('"path"', '"other"'),
        ):
            self.unchanged(value)
        self.assertEqual(p.choose({}, {}), [])

    def test_restore_rejects_broken_references(self):
        view = self.check_projection(self.original)
        with self.assertRaises(ValueError):
            p.restore(
                view.replace('"patchSource": "full"', '"patchSource": "previous"')
            )
        with self.assertRaises(ValueError):
            p.restore(view.replace('"path": "a.go"', '"path": "b.go"', 1))

    def test_seeded_mutations_never_lose_bytes(self):
        rng = random.Random(42)
        for _ in range(500):
            i = rng.randrange(len(self.original))
            raw = (
                self.original[:i]
                + rng.choice(["", '"', "\n", "\\", "🐋", "0"])
                + self.original[i + 1 :]
            )
            result = p.measure(raw)
            if result.replaced:
                self.assertEqual(p.restore(result.view), raw)
            else:
                self.assertEqual(result.view, raw)


if __name__ == "__main__":
    unittest.main()
