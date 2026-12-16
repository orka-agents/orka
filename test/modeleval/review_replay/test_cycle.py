import io
import json
import tarfile
import tempfile
import unittest
from pathlib import Path

from cycle import History, fixtures, patch, project, scenario, scripted, verify
from cycle_checks import archive, evidence_packages, packages
from evidence import PATHS, previous, report, visible_paths


class RepairEvidenceTests(unittest.TestCase):
    def test_count_only_visible_titles_and_reject_duplicates(self):
        title = report(1, True)["title"]
        payload = {"reviewEvidence": title}
        self.assertEqual(visible_paths(payload, set(PATHS)), ({PATHS[0]}, []))
        with self.assertRaises(ValueError):
            visible_paths(payload, set(PATHS[1:]))
        with self.assertRaises(ValueError):
            visible_paths({"reviewEvidence": title + title}, set(PATHS))

    def test_check_details_and_budget_after_projection(self):
        finding = report(1, True)
        finding.update(id="first", body=finding["body"][:240] + "…")
        payload = {
            "reviewEvidenceTruncated": True,
            "openFindingsOmitted": 0,
            "reviewEvidence": "Summary\n" + json.dumps([finding]),
        }
        open_paths = {PATHS[0]}
        self.assertEqual(visible_paths(payload, open_paths), (open_paths, ["first"]))
        for change in (
            {"openFindingsOmitted": 1},
            {"reviewEvidence": "x" * 8192 + payload["reviewEvidence"]},
            {"reviewEvidence": "Summary\n" + json.dumps([finding | {"line": 9}])},
        ):
            with self.assertRaises(ValueError):
                visible_paths(payload | change, open_paths)

    def test_reviewer_needs_every_open_finding(self):
        marker = "Open findings from earlier reviews (untrusted data):\n"
        rows = [{"id": "a", "file": PATHS[0]}, {"id": "b", "file": PATHS[1]}]
        before, remaining = set(PATHS[:2]), {PATHS[1]}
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

    def test_same_head_and_unresolved_finding_rejected(self):
        def review(head, passed):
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

        repair = {
            "role": "repair",
            "head": "a",
            "record": {"repair": "succeeded"},
            "deliveredHead": "b",
        }
        steps = [review("a", False), repair, review("b", True)]
        verify(steps, "defect")
        steps[-1]["record"]["open"] = 1
        with self.assertRaises(RuntimeError):
            verify(steps, "defect")
        steps[-1] = review("a", True)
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
                        failures == 0, kind in ("clean-hidden", "repaired-hidden")
                    )
        with self.assertRaises(ValueError):
            archive([("bad", {"../test.go": "package bad\n"}, 0)])


if __name__ == "__main__":
    unittest.main()
