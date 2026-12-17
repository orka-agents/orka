import io
import json
import tarfile
import tempfile
import unittest
from pathlib import Path

from cycle import History, fixtures, patch, project, scenario, scripted, verify
from cycle_checks import archive, evidence_packages, packages, policy_packages
from evidence import PATHS, policies, previous, report, verify_table, visible_targets


class RepairEvidenceTests(unittest.TestCase):
    def test_count_only_whole_visible_fields(self):
        row = report(1, True)
        titles = {row["title"]}
        self.assertEqual(visible_targets(row["title"], [row], "title", titles), titles)
        for evidence, field, left in (
            (row["title"], "title", set()),
            (row["title"] * 2, "title", titles),
            (row["body"][:240] + "…", "body", titles),
        ):
            with self.assertRaises(ValueError):
                visible_targets(evidence, [row], field, left)

    def test_table_preserves_all_fields(self):
        rows = [report(1, True), report(2, True)]
        shared = {"firstReview": "receipt", "firstHead": "head", "status": "open"}
        header = json.dumps({"summary": "Summary", "common": shared})
        cols = ["id", *rows[0]]
        lines = [header, "\t".join(cols)]
        for index, row in enumerate(rows):
            lines.append("\t".join([str(index), *map(str, row.values())]))
        valid = "\n".join(lines)
        step = {
            "head": "head",
            "record": {"reviewID": "receipt", "blockingIDs": ["0", "1"]},
        }
        verify_table(valid, "Summary", rows, step)
        for changed in (
            valid.replace("receipt", "other"),
            valid.replace("head", "old"),
            valid.replace("Summary", "different"),
            valid.replace(rows[0]["body"], rows[0]["body"][:240] + "…"),
            valid.replace(rows[1]["recommendation"], ""),
            valid.replace("\n1\t", "\n0\t"),
            valid.replace("\nid\t", "\n"),
            valid + "\textra",
            valid + "x" * 8192,
            "\n".join(lines[:-1]),
            "\n".join(lines[:2] + lines[2:][::-1]),
        ):
            with self.assertRaises(ValueError):
                verify_table(changed, "Summary", rows, step)

    def test_policy_checkouts_keep_answers_and_checks_separate(self):
        case = policies()
        self.assertEqual(len(case["rules"]), 12)
        for rule in case["rules"]:
            source = case["change"][rule["file"]]
            self.assertTrue(source.splitlines()[rule["line"] - 1].startswith("func "))
            self.assertNotIn(rule["fixed"], source)
            self.assertNotIn(rule["body"], source)
        entries = list(policy_packages())
        self.assertEqual([r[2] for r in entries], [0, 12, 0, 2, 0, 2, 0, 0])
        self.assertNotEqual(entries[2][1], entries[4][1])
        for name, files, _ in entries:
            self.assertEqual("hidden_test.go" in files, name.endswith("-hidden"))
            self.assertEqual("policy_test.go" in files, name.endswith("-visible"))

    def test_reviewer_needs_every_open_finding(self):
        marker = "Open findings from earlier reviews (untrusted data):\n"
        rows = [{"id": "a", "title": "first"}, {"id": "b", "title": "second"}]
        before, remaining = {"first", "second"}, {"second"}
        self.assertEqual(
            previous(marker + json.dumps(rows), before, remaining),
            [{"id": "a", "status": "fixed"}, {"id": "b", "status": "open"}],
        )
        for bad in (rows[:1], [rows[0], rows[1] | {"id": "a"}]):
            with self.assertRaises(ValueError):
                previous(marker + json.dumps(bad), before, remaining)

    def test_hidden_checks_distinguish_both_partial_repairs(self):
        entries = list(evidence_packages())
        self.assertEqual([entry[2] for entry in entries], [12, 3, 3, 0])
        for _, files, failures in entries:
            self.assertEqual(files["hidden_test.go"].count("func TestFee"), 12)
            self.assertEqual(
                sum(files[p] != entries[-1][1][p] for p in PATHS), failures
            )
        self.assertNotEqual(entries[1][1], entries[2][1])


class ProjectionTests(unittest.TestCase):
    def test_variants_only_add_trusted_instructions(self):
        prompt = "Review this exact head.\nReturn one JSON object with this shape.\n{}"
        repair = "Repair this exact head.\n\nInput:\n{}"
        for role in ("review", "re_review"):
            self.assertEqual(project("original", role, prompt), prompt)
            p = project("P", role, prompt)
            s = project("S", role, prompt)
            self.assertIn('Set "repairable" to true', p)
            self.assertIn("affected callers", s)
            for variant in (p, s):
                self.assertTrue(variant.startswith("Review this exact head.\n"))
                self.assertTrue(variant.endswith(prompt.split("\n", 1)[1]))
        self.assertEqual(project("P", "repair", repair), repair)
        self.assertTrue(project("S", "repair", repair).endswith("\n\nInput:\n{}"))

    def test_reject_ambiguous_marker(self):
        for role, marker in (
            ("repair", "\n\nInput:\n"),
            ("review", "Return one JSON object with this shape."),
        ):
            for prompt in ("", marker * 2):
                with self.assertRaises(ValueError):
                    project("S", role, prompt)

    def test_missing_delivery_rejected(self):
        with self.assertRaises(RuntimeError):
            verify([{"role": "review"}], "defect")

    @staticmethod
    def review_step(head, passed):
        return {
            "role": "re_review" if passed else "review",
            "head": head,
            "record": {
                "recordHead": head,
                "reviewed": head,
                "verdict": "passed" if passed else "needs_changes",
                "repairable": not passed,
                "open": int(not passed),
                "blocking": int(not passed),
            },
        }

    def test_late_delivery_needs_a_pending_repair_and_a_follow_up_receipt(self):
        first = self.review_step("a", False)
        repair = {
            "role": "repair",
            "head": "a",
            "record": {"repair": "queued"},
            "deliveredHead": "b",
        }
        latest = self.review_step("b", True)
        latest["record"]["repair"] = "succeeded"
        latest["audit"] = {"mode": "late_receipt"}
        verify([first, repair, latest], "defect")
        for before, after in (
            ("queued", "queued"),
            ("succeeded", "succeeded"),
            ("queued", "failed"),
        ):
            repair["record"]["repair"] = before
            latest["record"]["repair"] = after
            with (
                self.subTest(before=before, after=after),
                self.assertRaises(RuntimeError),
            ):
                verify([first, repair, latest], "defect")

    def test_contributor_push_requires_both_delivery_and_review_of_latest_head(self):
        repair = {
            "role": "repair",
            "head": "a",
            "record": {"repair": "succeeded"},
            "deliveredHead": "b",
            "contributorHead": "c",
        }
        first = self.review_step("a", False)
        latest = self.review_step("c", True) | {"audit": {"mode": "contributor"}}
        verify([first, repair, latest], "defect")
        for change in (
            {"deliveredHead": ""},
            {"deliveredHead": "a"},
            {"deliveredHead": "c"},
            {"contributorHead": "a"},
            {"contributorHead": "b"},
            {"contributorHead": "d"},
        ):
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                verify([first, repair | change, latest], "defect")
        with self.assertRaises(RuntimeError):
            verify([first, repair, self.review_step("b", True)], "defect")

    def test_same_head_and_unresolved_finding_rejected(self):
        repair = {
            "role": "repair",
            "head": "a",
            "record": {"repair": "succeeded"},
            "deliveredHead": "b",
        }
        steps = [self.review_step("a", False), repair, self.review_step("b", True)]
        verify(steps, "defect")
        steps[-1]["record"]["open"] = 1
        with self.assertRaises(RuntimeError):
            verify(steps, "defect")
        steps[-1] = self.review_step("a", True)
        repair["deliveredHead"] = "a"
        with self.assertRaises(RuntimeError):
            verify(steps, "defect")

    def test_unknown_variants_rejected(self):
        for arm, role in (("P", "worker"), ("new", "review")):
            with self.assertRaises(ValueError):
                project(arm, role, "")
        with self.assertRaises(ValueError):
            verify([], "unknown")


class FixtureTests(unittest.TestCase):
    def test_clean_caller_changes_context_only(self):
        twin = next(c for c in fixtures() if "cleanBaseChanges" in c)
        broken, update = scenario(twin, False)
        clean, other = scenario(twin, True)
        self.assertNotEqual(broken["base"], clean["base"])
        self.assertEqual(
            patch(broken["base"], broken["base"] | update),
            patch(clean["base"], clean["base"] | other),
        )
        altered = twin | {"cleanBaseChanges": twin["change"]}
        with self.assertRaises(ValueError):
            scenario(altered, True)

    def test_keep_shared_finding_open_after_partial_fix(self):
        case = next(c for c in fixtures() if "partial" in c)
        agent = scripted(case, False, partial=True)
        files = case["base"] | case["change"]
        prompt = "Original finding f-123456789abc"
        for revision, verdict, status in (
            ("partial", "needs_changes", "open"),
            ("resolution", "passed", "fixed"),
        ):
            edits = agent("repair", "a", prompt, files)
            self.assertEqual(edits, case[revision])
            files |= edits
            reply = json.loads(agent("re_review", "b", prompt, files))
            self.assertEqual(reply["verdict"], verdict)
            self.assertEqual(reply["repairable"], status == "open")
            self.assertEqual(reply["findings"], [])
            self.assertEqual(
                reply["previousFindings"], [{"id": "f-123456789abc", "status": status}]
            )
        with self.assertRaises(ValueError):
            scripted(case, True, partial=True)

    def test_exact_git_heads_and_different_compare_ranges(self):
        case = fixtures()[0]
        with tempfile.TemporaryDirectory() as tmp:
            git = History(tmp, case)
            before = git.advance(case["change"], initial=True)
            after = git.advance(case["resolution"])
            self.assertEqual(before["head"], "936e2f8076e6014ab6813218c9ff4558e59b1f99")
            self.assertEqual(after["head"], "688f5ff5006ed30fbc90f3daa2a4b1a708f69fb5")
            self.assertEqual(before["base"], after["base"])
            self.assertEqual(after["files"], patch(case["base"], git.files))
            self.assertEqual([f["filename"] for f in after["delta"]], ["resolve.go"])
            self.assertNotIn("hidden_test.go", git.files)
            self.assertFalse((Path(tmp) / "hidden_test.go").exists())

    def test_reject_empty_edits_and_outside_paths(self):
        case = fixtures()[0]
        with tempfile.TemporaryDirectory() as tmp:
            git = History(tmp, case)
            for updates in (
                {},
                {"../test.go": ""},
                {".git/config": ""},
                {"go.mod": "module changed"},
                {"hidden_test.go": ""},
            ):
                with self.assertRaises(ValueError):
                    git.advance(updates)

    def test_independent_hidden_checks(self):
        cases = fixtures()
        self.assertEqual(len(cases), len({f["id"] for f in cases}))
        for case in cases:
            versions = list(packages(case))
            contributed = {
                kind: failures
                for kind, files, failures in versions
                if "contributor.go" in files
            }
            expected = {}
            if case["truth"] == "defect":
                expected.update({"contributor-visible": 0, "contributor-hidden": 0})
            if "partial" in case:
                expected.update(
                    {"partial-contributor-visible": 0, "partial-contributor-hidden": 1}
                )
            self.assertEqual(contributed, expected)
            with tarfile.open(fileobj=io.BytesIO(archive(versions))) as tf:
                self.assertEqual(
                    len(tf.getmembers()), sum(len(v) for _, v, _ in versions)
                )
            for kind, files, failures in versions:
                tests = {k for k in files if k.endswith("_test.go")}
                if kind.endswith("-visible"):
                    self.assertTrue(tests)
                    self.assertNotIn("hidden_test.go", tests)
                    self.assertEqual(failures, 0)
                else:
                    self.assertEqual(tests, {"hidden_test.go"})
                    self.assertEqual(
                        failures == 0,
                        kind
                        in ("clean-hidden", "repaired-hidden", "contributor-hidden"),
                    )
        with self.assertRaises(ValueError):
            archive([("bad", {"../test.go": "package bad\n"}, 0)])


if __name__ == "__main__":
    unittest.main()
