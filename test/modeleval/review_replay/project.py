import json
import re

CONTEXT = "orka.prReview.context.v1"
DELTA = "orka.prReview.followUpDelta"
ESCAPES = str.maketrans({ch: f"\\u{ord(ch):04x}" for ch in "<>&\u2028\u2029"})


class Refusal(ValueError):
    pass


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
