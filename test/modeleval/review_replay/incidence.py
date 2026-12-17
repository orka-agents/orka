import argparse
import json
import re
import sqlite3
from calendar import timegm
from collections import Counter, defaultdict
from contextlib import closing
from datetime import datetime
from itertools import groupby
from pathlib import Path

from cycle_score import is_head

SECOND = 10**9
DIGEST = re.compile(r"sha256:[a-f0-9]{64}")


def timestamp(text):
    if text is None:
        return None
    match = re.fullmatch(
        r"(\d{4}-\d\d-\d\d[ T]\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?(?:Z| \+0000 UTC|\+00:?00)?",
        text,
    )
    if not match:
        raise ValueError("expected UTC timestamp")
    base, fraction = match.groups()
    return timegm(datetime.fromisoformat(base).timetuple()) * SECOND + int(
        (fraction or "").ljust(9, "0")
    )


def histories(db, jobs):
    if not jobs:
        return
    rows = db.execute("""
        SELECT e.monitor_namespace, e.monitor_name, e.item_number, e.item_sha,
               e.event_type, e.run_id, e.created_at,
               CASE WHEN e.event_type = 'review_request_accepted' THEN '{}' ELSE e.metadata_json END AS metadata_json,
               e.actor = 'controller' AS controller,
               r.trigger, r.phase, r.command_event_id, r.target_kind, r.target_number, r.target_sha
        FROM monitor_events e LEFT JOIN monitor_runs r ON r.id = e.run_id
            AND r.monitor_namespace = e.monitor_namespace AND r.monitor_name = e.monitor_name
        WHERE e.item_kind = 'pull_request' AND e.event_type IN
            ('repair_succeeded', 'review_task_created', 'item_selected', 'review_result_ingested', 'review_request_accepted')
        ORDER BY e.monitor_namespace, e.monitor_name, e.item_number
    """)
    for key, group in groupby(rows, key=lambda row: row[:3]):
        if key not in jobs:
            continue
        events = []
        for row in group:
            event = dict(row)
            event["at"] = timestamp(event.pop("created_at"))
            fields = json.loads(event.pop("metadata_json"))
            if event["at"] is None or not isinstance(fields, dict):
                raise ValueError("invalid event")
            event["fields"] = fields
            events.append(event)
        yield jobs.pop(key), events
    for group in jobs.values():
        yield group, []


def only(items):
    return items[0] if len(items) == 1 else None


def launch_exclusion(events, launch):
    if not launch["trigger"] or not launch["run_id"] or launch["phase"] != "succeeded":
        return "unconfirmed"
    if (
        launch["trigger"] not in ("workflow", "schedule")
        or launch["command_event_id"]
        or launch["run_id"].startswith("exhaustive-")
        or any(
            e["event_type"] == "review_request_accepted"
            and e["run_id"] == launch["run_id"]
            for e in events
        )
    ):
        return "other_trigger"
    if (
        launch["target_kind"] not in ("", "pull_request")
        or launch["target_number"] not in (0, launch["item_number"])
        or launch["target_sha"] not in ("", launch["item_sha"])
        or not launch["controller"]
        or launch["fields"].get("created") is not True
        or not launch["fields"].get("taskName")
    ):
        return "unconfirmed"
    return None


def comparison(events, launch):
    selection = only(
        [
            e
            for e in events
            if e["event_type"] == "item_selected"
            and e["run_id"] == launch["run_id"]
            and e["item_sha"] == launch["item_sha"]
        ]
    )
    if not selection or not selection["controller"] or selection["at"] >= launch["at"]:
        return None
    fields = selection["fields"]
    digest = fields.get("comparison")
    if (
        isinstance(digest, str)
        and DIGEST.fullmatch(digest)
        and fields.get("taskName") == launch["fields"]["taskName"]
    ):
        return digest, selection["at"]
    return None


def accepted_review(db, events, launch, through):
    task = launch["fields"]["taskName"]
    head = launch["item_sha"]
    result = only(
        [
            e
            for e in events
            if e["event_type"] == "review_result_ingested"
            and e["item_sha"] == head
            and e["fields"].get("taskName") == task
            and e["at"] <= through
        ]
    )
    if not result or not result["controller"]:
        return None
    fields = result["fields"]
    if fields.get("headSHA") != head or fields.get("verdict") not in (
        "passed",
        "needs_changes",
    ):
        return None
    row = db.execute(
        """
        SELECT id, verdict, validation_status, validation_image, validation_command_digest, created_at
        FROM review_records WHERE id = ? AND monitor_namespace = ? AND monitor_name = ?
            AND kind = 'pull_request' AND number = ? AND head_sha = ? AND task_name = ?
            AND task_namespace = monitor_namespace
    """,
        (
            fields.get("reviewID"),
            launch["monitor_namespace"],
            launch["monitor_name"],
            launch["item_number"],
            head,
            task,
        ),
    ).fetchone()
    if not row or not row["id"] or row["verdict"] != fields["verdict"]:
        return None
    created = timestamp(row["created_at"])
    if created is None or not launch["at"] < created <= result["at"]:
        return None
    if row["validation_status"] != "passed" and not (
        row["validation_status"] == "not_run" and not row["validation_image"]
    ):
        return None
    return row, result["at"]


def has_usage_link(db, job, launch):
    tables = db.execute("""
        SELECT count(*) FROM sqlite_schema
        WHERE type = 'table' AND name IN ('usage_tasks', 'usage_work_requests')
    """).fetchone()[0]
    if tables != 2:
        return False
    rows = db.execute(
        """
        SELECT t.task_uid <> '' AND t.task_uid = json_extract(t.data, '$.taskUID')
           AND t.task_name = json_extract(t.data, '$.taskName')
           AND t.namespace = json_extract(t.data, '$.namespace')
           AND json_extract(t.data, '$.role') = 'review'
           AND json_extract(t.data, '$.repository') = :repo
           AND json_extract(t.data, '$.prNumber') = :number
           AND json_extract(w.data, '$.id') = w.id
           AND json_extract(w.data, '$.namespace') = t.namespace
           AND json_extract(w.data, '$.namespaceUID') IS json_extract(t.data, '$.namespaceUID')
           AND json_extract(w.data, '$.monitorName') = :monitor
           AND json_extract(w.data, '$.repository') = :repo
           AND json_extract(w.data, '$.kind') = 'pull_request'
           AND json_extract(w.data, '$.number') = :number
        FROM usage_tasks t LEFT JOIN usage_work_requests w ON w.namespace = t.namespace
            AND w.id = json_extract(t.data, '$.workID')
        WHERE t.namespace = :ns AND t.task_name = :task
        """,
        {
            "repo": job["repo"],
            "number": job["pr_number"],
            "ns": job["monitor_namespace"],
            "monitor": job["monitor_name"],
            "task": launch["fields"]["taskName"],
        },
    ).fetchmany(2)
    return len(rows) == 1 and rows[0][0] == 1


def next_review(db, job, events, first, proof, later, through, report):
    end = timestamp(job["completed_at"])
    until = later[0]["at"] if later else through
    if any(
        e["event_type"] == "review_result_ingested"
        and end < e["at"] <= until
        and e["fields"].get("reviewID") != proof["id"]
        for e in events
    ):
        return "unconfirmed"
    if not later:
        return "no_later_launch_observed"
    second = later[0]
    if len(later) > 1 and second["at"] == later[1]["at"]:
        return "unconfirmed"
    if not is_head(second["item_sha"]):
        return "unconfirmed"
    if second["item_sha"] != first["item_sha"]:
        return "different_head"
    if reason := launch_exclusion(events, second):
        return reason
    if (
        second["fields"]["taskName"] == first["fields"]["taskName"]
        or second["run_id"] == first["run_id"]
    ):
        return "unconfirmed"
    previous = comparison(events, first)
    current = comparison(events, second)
    if not previous or not current:
        return "same_head_only"
    if previous[1] <= timestamp(job["created_at"]) or current[1] <= end:
        return "unconfirmed"
    if previous[0] != current[0]:
        return "different_comparison"
    result = accepted_review(db, events, second, through)
    if not result or result[0]["id"] == proof["id"]:
        return "unconfirmed"
    outcome, _ = result
    validation = ("validation_status", "validation_image", "validation_command_digest")
    if any(outcome[key] != proof[key] for key in validation):
        return "changed_validation"
    report["repeatVerdicts"][
        "same" if outcome["verdict"] == proof["verdict"] else "changed"
    ] += 1
    report["repeatUsage"][
        "linked" if has_usage_link(db, job, second) else "unconfirmed"
    ] += 1
    return "same_comparison"


def classify_delivery(db, job, events, through, window, report):
    start = timestamp(job["created_at"])
    end = timestamp(job["completed_at"])
    target = job["pushed_sha"]
    if (
        start is None
        or end is None
        or not job["id"]
        or not job["repo"]
        or not job["monitor_name"]
        or not job["monitor_namespace"]
        or job["pr_number"] <= 0
        or start >= end
        or not is_head(target)
        or not is_head(job["head_sha"])
        or target == job["head_sha"]
    ):
        return "invalid_delivery"
    if end + window > through:
        return "incomplete_window"
    delivery = only(
        [
            e
            for e in events
            if e["event_type"] == "repair_succeeded"
            and e["fields"].get("repairJobID") == job["id"]
        ]
    )
    if (
        not delivery
        or not job["task_name"]
        or not delivery["controller"]
        or delivery["item_sha"] != job["head_sha"]
        or delivery["fields"].get("headSHA") != target
        or delivery["fields"].get("taskName") != job["task_name"]
        or not start < delivery["at"] <= end
    ):
        return "invalid_delivery"
    launches = sorted(
        (
            e
            for e in events
            if e["event_type"] == "review_task_created"
            and start <= e["at"] <= end + window
        ),
        key=lambda e: e["at"],
    )
    before = [e for e in launches if e["at"] <= end and e["item_sha"] == target]
    if not before:
        if any(
            e["event_type"] == "review_result_ingested"
            and e["item_sha"] == target
            and start <= e["at"] <= end
            for e in events
        ):
            return "unconfirmed"
        return "no_early_review_observed"
    first = only(before)
    if not first or not start < first["at"] < delivery["at"]:
        return "unconfirmed"
    if reason := launch_exclusion(events, first):
        return reason
    accepted = accepted_review(db, events, first, end + window)
    if not accepted:
        return "unconfirmed"
    review, at = accepted
    if at > end:
        return "no_early_review_observed"
    if at >= delivery["at"] or any(
        first["at"] <= e["at"] <= end and e is not first for e in launches
    ):
        return "unconfirmed"
    lag = end - at
    bucket = (
        "under1s" if lag < SECOND else "1to30s" if lag < 30 * SECOND else "atLeast30s"
    )
    report["acceptanceToCompletion"][bucket] += 1
    later = [e for e in launches if e["at"] > end]
    status = next_review(db, job, events, first, review, later, end + window, report)
    report["nextReview"][status] += 1
    return "accepted_early"


def measure(db, through, seconds):
    if seconds <= 0 or through is None:
        raise ValueError("missing observation interval")
    jobs = defaultdict(list)
    for row in db.execute("""
        SELECT monitor_namespace, monitor_name, pr_number, id, repo, task_name,
               head_sha, pushed_sha, created_at, completed_at
        FROM repair_jobs WHERE source = 'controller_policy' AND intent = 'fix' AND phase = 'succeeded'
    """):
        jobs[row[:3]].append(row)
    report = {
        k: Counter()
        for k in (
            "deliveries",
            "acceptanceToCompletion",
            "nextReview",
            "repeatVerdicts",
            "repeatUsage",
        )
    }
    for group, events in histories(db, jobs):
        targets = Counter(job["pushed_sha"] for job in group)
        for job in group:
            if targets[job["pushed_sha"]] > 1:
                status = "ambiguous_target"
            else:
                status = classify_delivery(
                    db, job, events, through, seconds * SECOND, report
                )
            report["deliveries"][status] += 1
    return {
        "successfulAutomaticFixes": sum(report["deliveries"].values()),
        "followupSeconds": seconds,
        **report,
    }


def audit(path, through, seconds):
    snapshot = path.resolve(strict=True)
    if not snapshot.is_file() or any(
        Path(str(snapshot) + ext).exists() for ext in ("-wal", "-shm", "-journal")
    ):
        raise ValueError("expected a standalone snapshot")
    with closing(
        sqlite3.connect(snapshot.as_uri() + "?mode=ro&immutable=1", uri=True)
    ) as db:
        db.row_factory = sqlite3.Row
        db.execute("PRAGMA query_only = ON")
        db.execute("PRAGMA trusted_schema = OFF")
        return measure(db, timestamp(through), seconds)


def main():
    parser = argparse.ArgumentParser(
        description="Count repeated reviews after automatic repair delivery in a standalone Orka snapshot."
    )
    parser.add_argument(
        "snapshot",
        type=Path,
        help="Closed, consistent SQLite backup with no journal files",
    )
    parser.add_argument(
        "--observed-through",
        required=True,
        help="Last known observation time in UTC, e.g. 2026-01-01T00:00:00Z",
    )
    parser.add_argument(
        "--followup-seconds",
        required=True,
        type=int,
        help="Observation window after each successful repair",
    )
    args = parser.parse_args()
    try:
        report = audit(args.snapshot, args.observed_through, args.followup_seconds)
    except (OSError, ValueError, sqlite3.Error, TypeError, OverflowError):
        raise SystemExit(
            "Cannot audit this snapshot. Check the schema, receipts and UTC observation window."
        ) from None
    print(json.dumps(report, sort_keys=True))


if __name__ == "__main__":
    main()
