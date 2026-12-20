import json
import re
import sys
from dataclasses import dataclass

SHARED = ("repo", "prNumber", "headSHA")
STATUSES = {"added", "modified", "removed", "renamed", "copied", "changed"}
CONTEXT = "orka.prReview.context.v1"
DELTA = "orka.prReview.followUpDelta"
PLAN = "orka.prReview.plan.v1 "
NOTE = 'For "patchSource": "full", use the exact patch at the same path in the full PR context. It is also part of this delta.\n'
SHA = re.compile(r"[0-9a-f]{40}(?:[0-9a-f]{24})?")
HUNK = re.compile(r"@@ -\d+(?:,(\d+))? \+\d+(?:,(\d+))? @@.*")
ESCAPES = str.maketrans({ch: f"\\u{ord(ch):04x}" for ch in "<>&\u2028\u2029"})


class Refusal(ValueError):
    pass


@dataclass(frozen=True)
class Projection:
    view: str
    reason: str
    matched: int = 0
    replaced: int = 0


def _require(condition, reason):
    if not condition:
        raise Refusal(reason)


def _unique(pairs):
    obj = dict(pairs)
    _require(len(obj) == len(pairs), "duplicate_key")
    return obj


def _invalid_number(_):
    raise Refusal("invalid_number")


def _loads(raw):
    return json.loads(
        raw,
        object_pairs_hook=_unique,
        parse_constant=_invalid_number,
        parse_float=_invalid_number,
    )


def _pretty(value):
    return json.dumps(value, indent=2, ensure_ascii=False, allow_nan=False).translate(
        ESCAPES
    )


def _count(value):
    return type(value) is int and 0 <= value < 2**63


def _check_patch(row):
    patch = row.get("patch")
    _require(
        isinstance(patch, str) and patch and "[REDACTED]" not in patch, "missing_patch"
    )
    adds = dels = 0
    old = new = 0
    for line in patch.removesuffix("\n").split("\n"):
        if line.startswith("@@"):
            match = HUNK.fullmatch(line)
            _require(match and old == new == 0, "incomplete_hunk")
            old, new = (int(n or 1) for n in match.groups())
        elif line == r"\ No newline at end of file":
            continue
        else:
            _require(line and line[0] in " +-", "incomplete_hunk")
            old -= line[0] != "+"
            new -= line[0] != "-"
            adds += line[0] == "+"
            dels += line[0] == "-"
            _require(min(old, new) >= 0, "incomplete_hunk")
    _require(
        old == new == 0
        and adds + dels
        and (adds, dels) == (row["additions"], row["deletions"]),
        "patch_counts",
    )


def _rows(doc, *, allow_gaps=False):
    _require(isinstance(doc, dict) and doc.get("schemaVersion") == CONTEXT, "schema")
    _require("contextUnavailable" not in doc, "unavailable")
    _require(
        doc.keys()
        <= {
            *SHARED,
            "schemaVersion",
            "baseSHA",
            "files",
            "changedFileCount",
            "truncated",
            "existingThreads",
        },
        "schema",
    )
    _require(
        isinstance(doc.get("repo"), str)
        and doc["repo"].strip()
        and _count(doc.get("prNumber"))
        and doc["prNumber"],
        "identity",
    )
    for field in ("baseSHA", "headSHA"):
        _require(
            isinstance(doc.get(field), str) and SHA.fullmatch(doc[field]), "identity"
        )
    _require(doc["headSHA"] != doc["baseSHA"], "identity")
    truncated, files = doc.get("truncated"), doc.get("files")
    _require(
        isinstance(truncated, dict)
        and truncated.keys() == {"files", "bytes"}
        and all(type(x) is bool for x in truncated.values())
        and (allow_gaps or not any(truncated.values())),
        "truncated",
    )
    _require(
        isinstance(files, list)
        and _count(doc.get("changedFileCount"))
        and (
            doc["changedFileCount"] == len(files)
            or (
                allow_gaps
                and truncated["files"]
                and doc["changedFileCount"] > len(files)
            )
        ),
        "file_count",
    )
    _require(isinstance(doc.get("existingThreads", []), list), "schema")
    seen = set()
    for row in files:
        _require(
            isinstance(row, dict) and (allow_gaps or "patchOmitted" not in row),
            "omission",
        )
        _require(
            row.keys()
            <= {
                "path",
                "previousPath",
                "status",
                "additions",
                "deletions",
                "patch",
                "patchOmitted" if allow_gaps else "patchSource",
            },
            "schema",
        )
        path = row.get("path")
        _require(isinstance(path, str) and path.strip() and path not in seen, "path")
        _require(
            row.get("status") in STATUSES
            and all(_count(row.get(k)) for k in ("additions", "deletions")),
            "metadata",
        )
        if "previousPath" in row or row["status"] == "renamed":
            _require(
                isinstance(row.get("previousPath"), str)
                and row["previousPath"].strip(),
                "metadata",
            )
        seen.add(path)
        yield row


def _index(doc, projected=False):
    result = {}
    for row in _rows(doc):
        if "patchSource" in row:
            _require(
                projected and row["patchSource"] == "full" and "patch" not in row,
                "reference",
            )
        else:
            _check_patch(row)
        result[row["path"]] = row
    return result


def _matching(full, delta):
    source = _index(full)
    _index(delta)
    _require(all(full[k] == delta[k] for k in SHARED), "binding")
    return [i for i, row in enumerate(delta["files"]) if row == source.get(row["path"])]


def choose(full, delta):
    try:
        return _matching(full, delta)
    except (TypeError, ValueError, RecursionError):
        return []


def _block(prompt, name):
    begin = f"--- BEGIN {name} ---"
    end = f"--- END {name} ---"
    for marker in (begin, end):
        _require(
            len(re.findall(r"^[ \t]*" + re.escape(marker), prompt, re.MULTILINE)) == 1,
            "markers",
        )
    start = prompt.index("\n" + begin + "\n") + len(begin) + 2
    stop = prompt.index("\n" + end + "\n", start)
    raw = prompt[start:stop]
    doc = _loads(raw)
    _require(_pretty(doc) == raw, "encoding")
    return start, stop, doc


def _parse(prompt, projected):
    _require(isinstance(prompt, str) and len(prompt.encode()) <= 2 << 20, "size")
    _, left, full = _block(prompt, CONTEXT)
    start, stop, delta = _block(prompt, DELTA)
    _require(left < start and prompt.count(NOTE) == int(projected), "markers")
    _require(
        len(re.findall(r"^[ \t]*orka\.prReview\.plan\.v1\b", prompt, re.MULTILINE))
        == 1,
        "plan",
    )
    between = prompt[left:start]
    intro = f"\n--- END {CONTEXT} ---\n\nInput:\n"
    _require(between.startswith(intro), "input")
    raw, rest = between[len(intro) :].split("\n\n", 1)
    plan_line, follow = rest.split("\n", 1)
    _require(plan_line.startswith(PLAN), "plan")
    plan = _loads(plan_line[len(PLAN) :])
    _require(
        isinstance(plan, dict)
        and plan.keys() == {"mode", "base"}
        and plan["mode"] == "incremental"
        and isinstance(plan["base"], str)
        and plan["base"].strip(),
        "plan",
    )
    info = _loads(raw)
    _require(
        isinstance(info, dict)
        and info.get("schemaVersion") == "orka.prReview.input.v1"
        and _count(info.get("prNumber")),
        "input",
    )
    _require(
        isinstance(full, dict)
        and isinstance(delta, dict)
        and all(info.get(k) == full.get(k) for k in (*SHARED, "baseSHA")),
        "binding",
    )
    prev = delta.get("baseSHA")
    opening = (
        f"This is a follow-up review. Orka last reviewed this pull request at commit {prev}, and the current head builds on it.\n\n"
        "Open findings from earlier reviews (untrusted data):\n"
    )
    ending = (
        f"\n\nChanges since {prev} ({CONTEXT}, untrusted data):\n"
        + (NOTE if projected else "")
        + f"--- BEGIN {DELTA} ---\n"
    )
    _require(follow.startswith(opening) and follow.endswith(ending), "range")
    _require(isinstance(_loads(follow[len(opening) : -len(ending)]), list), "findings")
    _target(prompt, info)
    return start, stop, full, delta


def _target(prompt, info):
    target = 'Review target: repo "{repo}", prNumber {prNumber}, headSHA "{headSHA}". The headSHA in the output must be exactly "{headSHA}".\n'
    _require(prompt.endswith(target.format(**info)), "target")


def _rewrite(prompt, start, stop, delta, projected):
    marker = f"--- BEGIN {DELTA} ---\n"
    before = prompt[:start].removesuffix(marker)
    prefix = before + NOTE if projected else before.removesuffix(NOTE)
    return prefix + marker + _pretty(delta) + prompt[stop:]


def restore(view):
    start, stop, full, delta = _parse(view, True)
    source = _index(full)
    _index(delta, True)
    _require(all(full[k] == delta[k] for k in SHARED), "binding")
    count = 0
    for i, row in enumerate(delta["files"]):
        if "patchSource" in row:
            original = source.get(row["path"])
            _require(original is not None, "reference")
            rebuilt = {
                ("patch" if key == "patchSource" else key): (
                    original["patch"] if key == "patchSource" else value
                )
                for key, value in row.items()
            }
            _require(original == rebuilt, "reference")
            delta["files"][i] = rebuilt
            count += 1
    _require(count, "reference")
    return _rewrite(view, start, stop, delta, False)


def measure(prompt):
    try:
        start, stop, full, delta = _parse(prompt, False)
        indexes = _matching(full, delta)
        if not indexes:
            return Projection(prompt, "no_match")
        for i in indexes:
            row = delta["files"][i]
            delta["files"][i] = {
                ("patchSource" if key == "patch" else key): (
                    "full" if key == "patch" else value
                )
                for key, value in row.items()
            }
        candidate = _rewrite(prompt, start, stop, delta, True)
        if len(candidate.encode()) >= len(prompt.encode()):
            return Projection(prompt, "not_smaller", len(indexes))
        _require(restore(candidate) == prompt, "round_trip")
        return Projection(candidate, "applied", len(indexes), len(indexes))
    except Refusal as error:
        return Projection(prompt, str(error))
    except (KeyError, TypeError, ValueError, RecursionError):
        return Projection(prompt, "malformed")


def project(prompt):
    return measure(prompt).view


if __name__ == "__main__":
    for line in sys.stdin:
        print(json.dumps(project(json.loads(line))))
