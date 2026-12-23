import argparse
import hashlib
import json
import random
from pathlib import Path

import candidate
import controls
from renderer import HERE, renderer


def suite(name):
    if name == "controls":
        return controls.cases()
    raw = (HERE.parent / "testdata/pr_review_cases.json").read_bytes()
    return [
        {"id": case["id"], "request": {"input": case["input"], "fixture": True}}
        for case in json.loads(raw)
    ]


def digest(text):
    return hashlib.sha256(text.encode()).hexdigest()


def schedule(count, trials=3):
    rng = random.Random(20261216)
    pairs = []
    for trial in range(1, trials + 1):
        order = list(range(count))
        rng.shuffle(order)
        for i in order:
            pairs.append(
                {"case": i, "trial": trial, "order": "AB" if (i + trial) % 2 else "BA"}
            )
    return pairs


def prepare(name, folder, render):
    folder.mkdir(exist_ok=False, mode=0o700)
    manifest = []
    for i, case in enumerate(suite(name)):
        response = render(case["request"])
        baseline = response["prompt"]
        variant = candidate.shorten(candidate.compact(baseline))
        if len(variant.encode()) >= len(baseline.encode()):
            raise ValueError("candidate did not shrink")
        (folder / f"{i:02}-A").write_text(baseline, encoding="utf-8")
        (folder / f"{i:02}-B").write_text(variant, encoding="utf-8")
        manifest.append(
            {"case": i, "id": case["id"], "A": digest(baseline), "B": digest(variant)}
        )
    pairs = schedule(len(manifest))
    data = json.dumps({"suite": manifest, "pairs": pairs}, sort_keys=True)
    (folder / "manifest.json").write_text(data, encoding="utf-8")
    return digest(data)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("suite", choices=["first", "controls"])
    parser.add_argument("folder", type=Path)
    parser.add_argument("--binary", type=Path)
    args = parser.parse_args()
    with renderer(args.binary) as render:
        print(prepare(args.suite, args.folder, render))


if __name__ == "__main__":
    main()
