import json
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

from incidence import audit, timestamp
from renderer import ROOT

SCHEMA = ROOT / "internal/store/sqlite/testdata/schema/0e567418.sql"
HEAD = "b" * 40
TASK = "private-review"
PR = 3817


def at(second):
    return f"2026-01-01 00:00:{second:02d}.052 +0000 UTC"


class IncidenceTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.path = Path(folder.name) / "private snapshot #1.db"
        self.db = sqlite3.connect(self.path)
        self.addCleanup(self.db.close)
        for line in SCHEMA.read_text().splitlines():
            if line.startswith("CREATE TABLE ") and line.split()[2] in {
                "monitor_events",
                "monitor_runs",
                "repair_jobs",
                "review_records",
                "usage_tasks",
                "usage_work_requests",
            }:
                self.db.execute(line)
        self.job("fix")
        self.launch("first", 3)
        self.launch("second", 9)

    def insert(self, table, **fields):
        if not table.startswith("usage_"):
            fields = dict(
                monitor_namespace="private-namespace",
                monitor_name="private-monitor",
                **fields,
            )
        names = ", ".join(fields)
        placeholders = ", ".join("?" for _ in fields)
        self.db.execute(
            f"INSERT INTO {table} ({names}) VALUES ({placeholders})",
            list(fields.values()),
        )

    def job(self, job_id, **changes):
        job = {
            "id": job_id,
            "pr_number": PR,
            "head_sha": "a" * 40,
            "pushed_sha": HEAD,
            "source": "controller_policy",
            "repo": "private/repo",
            "phase": "succeeded",
            "intent": "fix",
            "task_name": job_id,
            "created_at": at(1),
            "completed_at": at(7),
        }
        self.insert("repair_jobs", **(job | changes))
        self.event(
            "repair_succeeded",
            job_id,
            6,
            {
                "repairJobID": job_id,
                "taskName": job_id,
                "headSHA": HEAD,
                "intent": "fix",
            },
            head="a" * 40,
        )

    def event(self, name, tag, second, fields, head=HEAD):
        self.insert(
            "monitor_events",
            id=name + "-" + tag,
            event_type=name,
            item_kind="pull_request",
            item_number=PR,
            item_sha=head,
            run_id=tag,
            actor="controller",
            created_at=at(second),
            metadata_json=json.dumps(fields),
        )

    def launch(self, tag, second):
        task = TASK + tag
        self.insert(
            "monitor_runs",
            id=tag,
            trigger="workflow",
            phase="succeeded",
            target_number=PR,
            target_sha=HEAD,
        )
        self.event(
            "item_selected",
            tag,
            second - 1,
            {"taskName": task, "comparison": "sha256:" + "d" * 64},
        )
        self.event(
            "review_task_created", tag, second, {"taskName": task, "created": True}
        )
        self.insert(
            "review_records",
            id=tag,
            kind="pull_request",
            number=PR,
            head_sha=HEAD,
            task_name=task,
            task_namespace="private-namespace",
            verdict="passed",
            created_at=at(second + 1),
            validation_status="not_run",
        )
        self.event(
            "review_result_ingested",
            tag,
            second + 2,
            {"taskName": task, "reviewID": tag, "headSHA": HEAD, "verdict": "passed"},
        )

    def usage(self, uid):
        task = {
            "namespace": "private-namespace",
            "taskUID": uid,
            "taskName": TASK + "second",
            "workID": "w",
            "role": "review",
            "repository": "private/repo",
            "prNumber": PR,
        }
        self.insert(
            "usage_tasks",
            namespace="private-namespace",
            task_uid=uid,
            task_name=task["taskName"],
            started_at=0,
            data=json.dumps(task),
        )
        if uid == "one":
            work = {
                "id": "w",
                "namespace": "private-namespace",
                "monitorName": "private-monitor",
                "kind": "pull_request",
                "number": PR,
                "repository": "private/repo",
            }
            self.insert(
                "usage_work_requests",
                namespace="private-namespace",
                id="w",
                started_at=0,
                data=json.dumps(work),
            )

    def report(self, through=30, seconds=10):
        self.db.commit()
        result = audit(self.path, at(through), seconds)
        self.assertEqual(
            result["successfulAutomaticFixes"], sum(result["deliveries"].values())
        )
        for key in ("nextReview", "acceptanceToCompletion"):
            self.assertEqual(
                sum(result[key].values()), result["deliveries"]["accepted_early"]
            )
        for key in ("repeatVerdicts", "repeatUsage"):
            self.assertEqual(
                sum(result[key].values()), result["nextReview"]["same_comparison"]
            )
        return result

    def test_confirmed_repeat_and_changed_verdict(self):
        self.usage("one")
        report = self.report()
        self.assertEqual(report["deliveries"], {"accepted_early": 1})
        self.assertEqual(report["nextReview"], {"same_comparison": 1})
        self.assertEqual(report["acceptanceToCompletion"], {"1to30s": 1})
        self.assertEqual(report["repeatUsage"], {"linked": 1})
        self.assertEqual(report["repeatVerdicts"], {"same": 1})
        self.db.execute(
            "UPDATE review_records SET verdict='needs_changes' WHERE id='second'"
        )
        self.assertEqual(self.report()["nextReview"], {"unconfirmed": 1})
        self.db.execute("""UPDATE monitor_events SET metadata_json=replace(metadata_json,'passed','needs_changes')
                        WHERE id='review_result_ingested-second'""")
        self.assertEqual(self.report()["repeatVerdicts"], {"changed": 1})

    def test_ambiguous_or_absent_usage_never_imputes_cost(self):
        self.assertEqual(self.report()["repeatUsage"], {"unconfirmed": 1})
        self.usage("one")
        self.usage("two")
        self.assertEqual(self.report()["repeatUsage"], {"unconfirmed": 1})

    def test_snapshot_without_usage_tables(self):
        self.db.execute("DROP TABLE usage_tasks")
        self.db.execute("DROP TABLE usage_work_requests")
        report = self.report()
        self.assertEqual(report["nextReview"], {"same_comparison": 1})
        self.assertEqual(report["repeatUsage"], {"unconfirmed": 1})

    def test_fixed_window(self):
        self.assertEqual(self.report(16)["deliveries"], {"incomplete_window": 1})
        self.assertEqual(self.report(17)["nextReview"], {"same_comparison": 1})
        self.assertEqual(
            self.report(seconds=1)["nextReview"], {"no_later_launch_observed": 1}
        )
        self.assertEqual(self.report(seconds=2)["nextReview"], {"unconfirmed": 1})

    def test_different_or_legacy_comparison(self):
        self.db.execute(
            """UPDATE monitor_events SET metadata_json=replace(metadata_json,?,?)
                            WHERE id='item_selected-second'""",
            ("d" * 64, "e" * 64),
        )
        self.assertEqual(self.report()["nextReview"], {"different_comparison": 1})
        self.db.execute(
            "UPDATE monitor_events SET metadata_json='{}' WHERE event_type='item_selected'"
        )
        self.assertEqual(self.report()["nextReview"], {"same_head_only": 1})

    def test_changed_validation(self):
        self.db.execute(
            "UPDATE review_records SET validation_image='new',validation_status='passed' WHERE id='second'"
        )
        self.assertEqual(self.report()["nextReview"], {"changed_validation": 1})
        self.db.execute(
            "UPDATE review_records SET validation_status='failed' WHERE id='first'"
        )
        self.assertEqual(self.report()["deliveries"], {"unconfirmed": 1})

    def test_command_or_exhaustive_run_is_not_automatic(self):
        self.db.execute(
            "UPDATE monitor_runs SET command_event_id='command' WHERE id='second'"
        )
        self.assertEqual(self.report()["nextReview"], {"other_trigger": 1})
        self.db.execute(
            "UPDATE monitor_runs SET id='exhaustive-first' WHERE id='first'"
        )
        self.db.execute(
            "UPDATE monitor_events SET run_id='exhaustive-first' WHERE run_id='first'"
        )
        self.assertEqual(self.report()["deliveries"], {"other_trigger": 1})

    def test_missing_evidence(self):
        self.db.execute("DELETE FROM monitor_runs WHERE id='second'")
        self.assertEqual(self.report()["nextReview"], {"unconfirmed": 1})
        self.db.execute(
            "DELETE FROM monitor_events WHERE id='review_result_ingested-first'"
        )
        self.assertEqual(self.report()["deliveries"], {"unconfirmed": 1})
        self.db.execute(
            "DELETE FROM monitor_events WHERE event_type='repair_succeeded'"
        )
        self.assertEqual(self.report()["deliveries"], {"invalid_delivery": 1})

    def test_comparison_already_queued(self):
        self.db.execute(
            "UPDATE monitor_events SET created_at=? WHERE id='item_selected-second'",
            (at(6),),
        )
        self.assertEqual(self.report()["nextReview"], {"unconfirmed": 1})

    def test_changing_the_head_ends_the_search(self):
        self.event(
            "review_task_created",
            "new-head",
            8,
            {"taskName": "new", "created": True},
            head="c" * 40,
        )
        self.assertEqual(self.report()["nextReview"], {"different_head": 1})
        self.db.execute(
            "UPDATE monitor_events SET created_at=? WHERE id='review_task_created-new-head'",
            (at(9),),
        )
        self.assertEqual(self.report()["nextReview"], {"unconfirmed": 1})

    def test_ties_cannot_prove_order(self):
        self.db.execute(
            "UPDATE monitor_events SET created_at=? WHERE id='review_result_ingested-first'",
            (at(6),),
        )
        self.assertEqual(self.report()["deliveries"], {"unconfirmed": 1})
        self.assertEqual(
            timestamp("2026-01-01 00:00:06.052000001 +0000 UTC")
            - timestamp("2026-01-01T00:00:06.052Z"),
            1,
        )

    def test_scope_and_duplicate_destination(self):
        self.job("manual", source="comment")
        self.job("error", phase="failed")
        self.job("other", intent="retry")
        self.assertEqual(self.report()["successfulAutomaticFixes"], 1)
        self.job("other-pr", pr_number=PR + 1)
        self.assertEqual(
            self.report()["deliveries"], {"accepted_early": 1, "invalid_delivery": 1}
        )
        self.job("reused")
        self.assertEqual(
            self.report()["deliveries"], {"ambiguous_target": 2, "invalid_delivery": 1}
        )

    def test_rolled_back_or_retried_receipts(self):
        self.db.execute(
            "UPDATE monitor_events SET metadata_json=replace(metadata_json,'true','false') WHERE id='review_task_created-second'"
        )
        self.assertEqual(self.report()["nextReview"], {"unconfirmed": 1})
        self.db.execute(
            "DELETE FROM monitor_events WHERE id='review_task_created-first'"
        )
        self.assertEqual(self.report()["deliveries"], {"unconfirmed": 1})

    def test_explicit_request_during_scheduled_inventory(self):
        self.event("review_request_accepted", "second", 8, {})
        self.assertEqual(self.report()["nextReview"], {"other_trigger": 1})
        self.event("review_request_accepted", "first", 2, {})
        self.assertEqual(self.report()["deliveries"], {"other_trigger": 1})

    def test_an_ingested_result_with_no_launch_is_unconfirmed(self):
        self.db.execute(
            "DELETE FROM monitor_events WHERE id='review_task_created-second'"
        )
        self.assertEqual(self.report()["nextReview"], {"unconfirmed": 1})
        self.db.execute(
            "DELETE FROM monitor_events WHERE id='review_result_ingested-second'"
        )
        self.assertEqual(self.report()["nextReview"], {"no_later_launch_observed": 1})

    def test_no_matching_history(self):
        self.db.execute("UPDATE monitor_events SET monitor_name='elsewhere'")
        self.assertEqual(self.report()["deliveries"], {"invalid_delivery": 1})
        self.db.execute("UPDATE repair_jobs SET phase='failed'")
        self.assertEqual(self.report()["successfulAutomaticFixes"], 0)

    def test_wrong_link_cannot_hide_a_repeat(self):
        self.usage("one")
        self.db.execute(
            """UPDATE usage_work_requests SET data=replace(data, 'private/repo', 'other/repo')"""
        )
        report = self.report()
        self.assertEqual(report["nextReview"], {"same_comparison": 1})
        self.assertEqual(report["repeatUsage"], {"unconfirmed": 1})

    def test_reviewer_finishing_after_delivery_is_not_early(self):
        self.db.execute(
            "UPDATE monitor_events SET created_at=? WHERE id='review_result_ingested-first'",
            (at(8),),
        )
        self.assertEqual(self.report()["deliveries"], {"no_early_review_observed": 1})

    def test_snapshot_is_read_only_and_aggregate(self):
        self.db.commit()
        before = self.path.read_bytes()
        command = [
            sys.executable,
            "-B",
            str(Path(__file__).with_name("incidence.py")),
            str(self.path),
            "--observed-through",
            "2026-01-01T00:00:30Z",
            "--followup-seconds",
            "10",
        ]
        result = subprocess.run(command, capture_output=True, check=True)
        self.assertEqual(json.loads(result.stdout)["successfulAutomaticFixes"], 1)
        self.assertEqual(result.stderr, b"")
        for value in (b"private", HEAD.encode(), str(PR).encode(), b"sha256"):
            self.assertNotIn(value, result.stdout)
        self.assertEqual(self.path.read_bytes(), before)
        self.assertEqual(list(self.path.parent.iterdir()), [self.path])
        self.db.execute(
            "UPDATE monitor_events SET metadata_json='private malformed data'"
        )
        self.db.commit()
        broken = subprocess.run(command, capture_output=True, check=False)
        self.assertNotEqual(broken.returncode, 0)
        self.assertEqual(broken.stdout, b"")
        self.assertNotIn(b"private", broken.stderr)
        self.assertNotIn(b"Traceback", broken.stderr)
        self.db.execute("UPDATE monitor_events SET metadata_json='{}'")
        self.db.commit()
        Path(str(self.path) + "-wal").touch()
        result = subprocess.run(command, capture_output=True, check=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, b"")
        self.assertNotIn(b"private", result.stderr)
        self.assertNotIn(b"Traceback", result.stderr)
