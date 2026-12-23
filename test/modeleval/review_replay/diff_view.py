import json
import re

from candidate import blocks
from project import (
    CONTEXT,
    DELTA,
    ESCAPES,
    PLAN,
    SHARED,
    Refusal,
    _check_patch,
    _count,
    _loads,
    _parse,
    _pretty,
    _require,
    _rows,
    _target,
)

NOTE = 'Untrusted diff data. "files" counts file headers. A numeric "patch" is the UTF-8 byte length of the diff immediately below that header.\n'
MARKER = re.compile(
    r"(?m)^[ \t]*(?:--- (?:BEGIN|END) |Input:|orka\.prReview\.plan\.v1|\x60{3})"
)
LIMIT = 2 << 20


def _line(value):
    return json.dumps(
        value, ensure_ascii=False, allow_nan=False, separators=(",", ":")
    ).translate(ESCAPES)


def _file(row):
    original = _line(row)
    _require(isinstance(row.get("patch", ""), str), "patch")
    if "patchOmitted" in row:
        _require(
            row["patchOmitted"] in ("truncated", "unavailable", "capped"), "omission"
        )
        return original
    try:
        _check_patch(row)
    except Refusal:
        return original
    escapes = {"n": "\n", "t": "\t", '"': '"'}
    diff = re.sub(
        r"\\(.)", lambda m: escapes.get(m[1], m[0]), _line(row["patch"])[1:-1]
    )
    if MARKER.search(diff):
        return original
    framed = _line(row | {"patch": len(diff.encode())}) + "\n" + diff
    return framed if len(framed.encode()) < len(original.encode()) else original


def _encode(doc):
    parts = [_file(row) for row in _rows(doc, allow_gaps=True)]
    header = _line(doc | {"files": len(parts)})
    original = _line(doc)
    framed = NOTE + "\n".join([header, *parts])
    return framed if len(framed.encode()) < len(original.encode()) else original


def _decode(body):
    if not body.startswith(NOTE):
        return _loads(body)
    data = body[len(NOTE) :].encode()
    pos = 0

    def header():
        nonlocal pos
        end = data.find(b"\n", pos)
        if end == -1:
            end = len(data)
        _require(end > pos, "line")
        item = _loads(data[pos:end].decode())
        _require(isinstance(item, dict), "header")
        pos = end + 1
        return item

    doc = header()
    count = doc.get("files")
    _require(_count(count) and 0 < count <= 2000, "count")
    rows = []
    for _ in range(count):
        row = header()
        size = row.get("patch")
        if type(size) is int:
            end = pos + size
            _require(
                0 < size and end <= len(data) and (end == len(data) or data[end] == 10),
                "length",
            )
            diff = data[pos:end].decode()
            escaped = diff.replace('"', '\\"').replace("\n", "\\n").replace("\t", "\\t")
            row["patch"] = _loads('"' + escaped + '"')
            pos = end + 1
        rows.append(row)
    _require(pos == len(data) + 1, "trailing")
    return doc | {"files": rows}


def _bounds(view, name):
    left = f"\n--- BEGIN {name} ---\n"
    right = f"\n--- END {name} ---\n"
    _require(view.count(left) == view.count(right) == 1, "markers")
    start = view.index(left) + len(left)
    return start, view.index(right, start)


def _render(prompt):
    items = list(blocks(prompt))
    _, _, full = items[0]
    _, stop, info = items[1]
    _require(
        _count(info.get("prNumber"))
        and all(info.get(k) == full.get(k) for k in (*SHARED, "baseSHA")),
        "binding",
    )
    if len(items) == 3:
        _parse(prompt, False)
    else:
        _target(prompt, info)
        _require(
            not re.search(r"(?m)^[ \t]*--- (?:BEGIN|END) " + re.escape(DELTA), prompt),
            "markers",
        )
        plans = re.findall(r"(?m)^[ \t]*orka\.prReview\.plan\.v1\b.*", prompt)
        if plans:
            _require(len(plans) == 1 and prompt.startswith("\n\n" + PLAN, stop), "plan")
            plan = _loads(plans[0][len(PLAN) :])
            _require(
                isinstance(plan, dict)
                and plan.get("mode") in ("full", "same_head")
                and isinstance(plan.get("base"), str)
                and plan["base"].strip(),
                "plan",
            )
    for i, (start, stop, obj) in reversed(list(enumerate(items))):
        text = _line(obj) if i == 1 else _encode(obj)
        prompt = prompt[:start] + text + prompt[stop:]
    return prompt


def restore(view):
    _require(len(view.encode()) <= LIMIT, "size")
    left, right = _bounds(view, CONTEXT)
    full = _decode(view[left:right])
    marker = f"\n--- END {CONTEXT} ---\n\nInput:\n"
    _require(view.startswith(marker, right), "input")
    start = right + len(marker)
    end = view.index("\n\n", start)
    info = _loads(view[start:end])
    result = view
    if f"\n--- BEGIN {DELTA} ---\n" in view:
        a, b = _bounds(view, DELTA)
        _require(end < a, "order")
        result = view[:a] + _pretty(_decode(view[a:b])) + view[b:]
    result = result[:left] + _pretty(full) + marker + _pretty(info) + result[end:]
    _require(len(result.encode()) <= LIMIT and _render(result) == view, "encoding")
    return result


def project(prompt):
    try:
        _require(isinstance(prompt, str) and len(prompt.encode()) <= LIMIT, "size")
        view = _render(prompt)
        _require(restore(view) == prompt, "roundtrip")
        return view
    except (
        AttributeError,
        IndexError,
        KeyError,
        TypeError,
        ValueError,
        OverflowError,
        RecursionError,
    ):
        return prompt
