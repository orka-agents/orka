import argparse
import hashlib
import json
import os
import re
import subprocess
import tempfile
from pathlib import Path

from controls import changes
from renderer import HERE, ROOT, compile_overlay

REPO = "orka-agents/orka-eval-fixtures"
REPAIRABLE = (
    'Set "repairable" to true for "needs_changes" when every blocker has a clear, '
    "scoped fix a repair agent can verify on this head. Use false for all other "
    "verdicts, incomplete evidence, or fixes requiring human, security or policy decisions."
)
REVIEW = (
    "Use the supplied diff directly when it settles the review. Read the checkout "
    "for missing evidence, including affected callers, contracts or omitted context. "
    "Batch independent reads when possible. Never skip a check needed for correctness."
)
REPAIR = (
    "Group related workspace operations when supported. Read affected files together, "
    "make the smallest complete fix, and run relevant tests on the final contents. "
    "Avoid rereading unchanged files. Report what actually ran and any gaps."
)


def project(arm, role, prompt):
    if arm not in ("original", "P", "S"):
        raise ValueError("unknown arm")
    if role not in ("review", "repair", "re_review"):
        raise ValueError("unknown role")
    if arm == "original" or (role == "repair" and arm == "P"):
        return prompt
    if role == "repair":
        marker = "\n\nInput:\n"
        replacement = "\n\n" + REPAIR + marker
    else:
        marker = "Return one JSON object with this shape."
        prefix = REPAIRABLE if arm == "P" else REPAIRABLE + "\n" + REVIEW
        replacement = prefix + "\n\n" + marker
    if prompt.count(marker) != 1:
        raise ValueError("missing or ambiguous projection boundary")
    return prompt.replace(marker, replacement, 1)


def fixtures():
    path = HERE / "testdata/cycles.json"
    return json.loads(path.read_text(encoding="utf-8"))


def scenario(case, clean):
    changeset = case["change"]
    if clean:
        if "cleanBaseChanges" in case:
            base = case["base"] | case["cleanBaseChanges"]
            if patch(base, base | changeset) != patch(
                case["base"], case["base"] | changeset
            ):
                raise ValueError("clean caller must preserve the pull request diff")
            case = case | {"base": base}
        else:
            changeset = changeset | case["resolution"]
    return case, changeset


def patch(before, after):
    files = changes(before, after)
    for file in files:
        file["filename"] = file.pop("path")
    return files


class History:
    def __init__(self, folder, case):
        self.folder = Path(folder)
        self.case = case
        self.files = case["base"]
        self.git("init", "--quiet", "--initial-branch=feature", "--object-format=sha1")
        self.base = self.commit(self.files)

    def git(self, *args):
        date = "2026-11-01T12:00:00Z"
        return subprocess.run(
            [
                "git",
                "-c",
                "user.name=Fixture",
                "-c",
                "user.email=fixture@example.invalid",
                "-c",
                f"core.hooksPath={os.devnull}",
                *args,
            ],
            cwd=self.folder,
            env={
                "PATH": os.environ["PATH"],
                "HOME": str(self.folder),
                "GIT_CONFIG_GLOBAL": os.devnull,
                "GIT_CONFIG_NOSYSTEM": "1",
                "GIT_AUTHOR_DATE": date,
                "GIT_COMMITTER_DATE": date,
            },
            capture_output=True,
            check=True,
            text=True,
        ).stdout.strip()

    def commit(self, files):
        for name, content in files.items():
            if not re.fullmatch(r"[a-z][a-z0-9_]*\.go|go\.mod", name):
                raise ValueError("expected a flat Go fixture")
            if name == "hidden_test.go" or len(content) > 16000:
                raise ValueError("invalid fixture file")
            (self.folder / name).write_bytes(content.encode())
        self.git("add", "--", *sorted(files))
        self.git("commit", "--no-gpg-sign", "-s", "--quiet", "-m", "Fixture")
        return self.git("rev-parse", "HEAD")

    def advance(self, updates, initial=False):
        if not initial and "go.mod" in updates:
            raise ValueError("module edits are outside the fixture")
        after = self.files | updates
        if self.files == after:
            raise ValueError("empty revision")
        self.head = self.commit(after)
        delta = [] if initial else patch(self.files, after)
        self.files = after
        return {
            "base": self.base,
            "head": self.head,
            "title": self.case["title"],
            "body": self.case["body"],
            "files": patch(self.case["base"], after),
            "delta": delta,
        }


def receive(proc):
    line = proc.stdout.readline()
    if not line.startswith("{"):
        raise RuntimeError("controller did not return an event")
    return json.loads(line)


def send(proc, obj):
    proc.stdin.write(json.dumps(obj, allow_nan=False) + "\n")
    proc.stdin.flush()


STOP_BEFORE_REPAIR = object()


def contribution(case):
    files = case["base"] | case["change"]
    source = next(
        files[path]
        for path in sorted(files)
        if path.endswith(".go") and not path.endswith("_test.go")
    )
    package = source.splitlines()[0]
    if "contributor.go" in files or not re.fullmatch(r"package [a-z]\w*", package):
        raise ValueError("expected a new file in an existing Go package")
    return {"contributor.go": package + "\n\nconst contributorRevision = 1\n"}


def replay(binary, case, clean, arm, run, *, compact_evidence=False, audit=None):
    transcript = []
    with (
        tempfile.TemporaryDirectory() as tmp,
        subprocess.Popen(
            [binary, "-test.run", "^TestReviewCycle$", "-test.timeout=30m"],
            cwd=ROOT / "internal/controller",
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            text=True,
            encoding="utf-8",
        ) as proc,
    ):
        try:
            case, initial = scenario(case, clean)
            history = History(tmp, case)
            revision = history.advance(initial, initial=True)
            if compact_evidence:
                revision["compactEvidence"] = True
            if audit:
                revision["audit"] = audit
            send(proc, revision)
            while True:
                task = receive(proc)
                if task["stage"] == "concurrent_tasks":
                    raise RuntimeError("multiple active Tasks for the same cycle")
                if task["stage"] == "settled":
                    break
                if task["head"] != history.head:
                    raise RuntimeError("controller task is stale")
                if task["stage"] == "repairer":
                    role = "repair"
                elif task["stage"] == "reviewer":
                    role = "re_review" if transcript else "review"
                else:
                    raise RuntimeError("unexpected agent")
                prompt = project(arm, role, task["prompt"])
                answer = run(role, history.head, prompt, history.files.copy())
                event = {
                    "role": role,
                    "head": history.head,
                    "promptSHA256": hashlib.sha256(prompt.encode()).hexdigest(),
                }
                if answer is STOP_BEFORE_REPAIR:
                    if role != "repair" or audit:
                        raise ValueError("unexpected repair inspection")
                    send(proc, {"stop": True})
                    break
                if answer is None:
                    send(proc, {"failed": True})
                elif role == "repair":
                    before = history.files
                    revision = history.advance(answer)
                    event["deliveredHead"] = history.head
                    reply = {"revision": revision}
                    if audit == "contributor" and len(transcript) == 1:
                        pushed = history.advance(contribution(case))
                        pushed["delta"] = patch(before, history.files)
                        reply["contribution"] = pushed
                        event["contributorHead"] = history.head
                    send(proc, reply)
                else:
                    send(proc, {"answer": answer})
                record = receive(proc)
                if record["stage"] != "ingested" or record["task"] != task["task"]:
                    raise RuntimeError("controller receipt mismatch")
                event["record"] = record
                transcript.append(event)
                if answer is None or (
                    role != "repair" and record["verdict"] != "needs_changes"
                ):
                    break
            if audit:
                summary = receive(proc)
                if not transcript or summary.get("stage") != "audit":
                    raise RuntimeError("missing scheduling audit")
                transcript[-1]["audit"] = summary
        finally:
            proc.stdin.close()
        if proc.stdout.read().strip() != "PASS" or proc.wait() != 0:
            raise RuntimeError("controller replay failed")
    return transcript


def scripted(case, clean, partial=False, *, contributor=False):
    if partial and (clean or "partial" not in case or case["truth"] != "defect"):
        raise ValueError("expected a defective revision with a partial fix")
    initial = case["base"] | case["change"]
    added = contribution(case) if contributor else {}

    def run(role, head, prompt, files):
        if role == "repair":
            if clean or case["truth"] == "human":
                raise RuntimeError("unexpected automatic repair")
            if partial and files == initial:
                return case["partial"]
            return case["resolution"]
        passed = clean or (
            role == "re_review" and files == initial | case["resolution"] | added
        )
        answer = {
            "schemaVersion": "orka.prReview.v1",
            "repo": REPO,
            "prNumber": 31,
            "headSHA": head,
            "verdict": "passed" if passed else "needs_changes",
            "confidence": "high",
            "repairable": not passed and case["truth"] == "defect",
            "summary": "Review complete." if passed else "Address the regression.",
            "findings": [],
            "security": {"status": "clear", "notes": ""},
            "tests": {"status": "not_run", "evidence": ""},
            "suggestedComment": "Review complete.",
        }
        if role == "re_review":
            ids = sorted(set(re.findall(r"\bf-[0-9a-f]{12}\b", prompt)))
            if len(ids) != 1:
                raise RuntimeError("missing or ambiguous carried finding")
            answer["previousFindings"] = [
                {"id": ids[0], "status": "fixed" if passed else "open"}
            ]
        elif not passed:
            location = case["location"]
            answer["findings"].append(
                {
                    "priority": "P1",
                    "confidence": "high",
                    "file": location["file"],
                    "line": location["line"],
                    "title": "Regression in existing behavior",
                    "body": location["why"],
                    "recommendation": "Resolve the reported contract violation.",
                }
            )
        return json.dumps(answer)

    return run


def verify(steps, truth, partial=False):
    if truth not in ("defect", "clean", "human"):
        raise ValueError("unknown expectation")
    if partial and truth != "defect":
        raise ValueError("only defects can have partial fixes")
    roles = ["review"]
    if truth == "defect":
        roles += ["repair", "re_review"] * (2 if partial else 1)
    if [step["role"] for step in steps] != roles:
        raise RuntimeError("incorrect scheduling")
    mode = steps[-1].get("audit", {}).get("mode")
    seen = {steps[0]["head"]}
    for index, step in enumerate(steps):
        record = step["record"]
        if step["role"] == "repair":
            next_head = steps[index + 1]["head"]
            delivered = step.get("deliveredHead")
            if not delivered or delivered in seen:
                raise RuntimeError("missing or repeated delivery")
            seen.add(delivered)
            expected = delivered
            if mode == "contributor" and index == 1:
                expected = step.get("contributorHead")
                if not expected or expected in seen:
                    raise RuntimeError("missing or repeated contributor push")
                seen.add(expected)
            elif "contributorHead" in step:
                raise RuntimeError("unexpected contributor push")
            if mode == "late_receipt":
                if (
                    record["repair"] != "queued"
                    or steps[index + 1]["record"]["repair"] != "succeeded"
                ):
                    raise RuntimeError("expected delivery confirmation after review")
            elif record["repair"] != "succeeded":
                raise RuntimeError("delivery mismatch")
            if step["head"] != steps[index - 1]["head"] or expected != next_head:
                raise RuntimeError("delivery mismatch")
            continue
        passed = truth == "clean" or (truth == "defect" and index == len(steps) - 1)
        if partial and not passed:
            ids = record.get("blockingIDs")
            if not ids or len(ids) != 1 or ids != steps[0]["record"]["blockingIDs"]:
                raise RuntimeError("lost or duplicated the original finding")
        if (
            step["head"] != record["recordHead"]
            or step["head"] != record["reviewed"]
            or record["blocking"] != (0 if passed else 1)
            or record["open"] != (0 if passed else 1)
            or record["verdict"] != ("passed" if passed else "needs_changes")
            or record["repairable"] != (not passed and truth == "defect")
        ):
            raise RuntimeError("unexpected review decision")


def verify_launches(steps, mode):
    receipt = steps[-1]["audit"]
    expected_fault = mode != "steady"
    if receipt["mode"] != mode or receipt["fired"] is not expected_fault:
        raise RuntimeError("fault did not fire as planned")
    if (
        receipt["polls"] != 3
        or receipt["late"] != 0
        or receipt["stable"] is not True
        or receipt["head"] != steps[-1]["head"]
    ):
        raise RuntimeError("a completed review did not stay settled")
    launches = []
    repairs = {}
    for step in steps:
        repair = step["role"] == "repair"
        name = step["record"]["task"]
        launches.append(
            {
                "task": name,
                "agent": "repairer" if repair else "reviewer",
                "head": step["head"],
            }
        )
        if repair:
            repairs[name] = step["deliveredHead"]
    if (
        receipt["launches"] != launches
        or len({entry["task"] for entry in launches}) != len(steps)
        or len({(entry["head"], entry["agent"]) for entry in launches}) != len(steps)
    ):
        raise RuntimeError("accepted Tasks differ from the scripted cycle")
    if receipt.get("attributed") != len(launches):
        raise RuntimeError("usage attribution differs from accepted Tasks")
    if receipt["repairs"] != repairs or receipt["deliveries"] != list(repairs.values()):
        raise RuntimeError("unexpected repair or delivery")


def build_cycle(directory):
    subprocess.run(["make", "ensure-ui-embed"], cwd=ROOT, check=True)
    return compile_overlay(
        directory,
        "cycle",
        "internal/controller",
        "repositorymonitor_cycle_eval_test.go",
    )


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", type=Path)
    parser.add_argument("--arm", choices=["original", "P", "S"], default="original")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as tmp:
        binary = args.binary.resolve() if args.binary else build_cycle(Path(tmp))
        for case in fixtures():
            for clean in (False, True):
                truth = "clean" if clean else case["truth"]
                steps = replay(binary, case, clean, args.arm, scripted(case, clean))
                verify(steps, truth)
                print(case["id"], truth, " ".join(s["role"] for s in steps))
            if "partial" in case:
                run = scripted(case, False, partial=True)
                steps = replay(binary, case, False, args.arm, run)
                verify(steps, "defect", partial=True)
                print(case["id"], "partial", " ".join(s["role"] for s in steps))


if __name__ == "__main__":
    main()
