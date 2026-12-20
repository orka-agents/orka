import argparse
import collections
import hashlib
import json
import os
import re
import subprocess
from pathlib import Path

import candidate
import diff_view
from project import measure
from renderer import ROOT, renderer

STATUS = {
    b"A": "added",
    b"D": "removed",
    b"M": "modified",
    b"R": "renamed",
    b"T": "changed",
}
ENV = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
ENV.update(
    GIT_CONFIG_NOSYSTEM="1",
    GIT_CONFIG_GLOBAL=os.devnull,
    GIT_ATTR_NOSYSTEM="1",
    GIT_NO_REPLACE_OBJECTS="1",
    GIT_NO_LAZY_FETCH="1",
    GIT_OPTIONAL_LOCKS="0",
    GIT_TERMINAL_PROMPT="0",
    LC_ALL="C",
)
EMPTY_TREE = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"


def git(*args, data=None):
    result = subprocess.run(
        [
            "git",
            "--no-pager",
            f"--attr-source={EMPTY_TREE}",
            "-c",
            f"core.attributesFile={os.devnull}",
            "-c",
            "diff.suppressBlankEmpty=false",
            *args,
        ],
        cwd=ROOT,
        env=ENV,
        capture_output=True,
        check=False,
        input=data,
    )
    if result.returncode:
        raise ValueError(
            f"git {args[0]} failed, ensure the pinned revisions are available locally"
        )
    return result.stdout


def files(old, new):
    raw = git(
        "diff-tree",
        "-r",
        "--raw",
        "-z",
        "-p",
        "-M50%",
        "-l0",
        "-U3",
        "--inter-hunk-context=0",
        "--diff-algorithm=myers",
        "--indent-heuristic",
        "--no-color",
        "--no-ext-diff",
        "--no-textconv",
        "--submodule=short",
        "--ignore-submodules=none",
        "--no-relative",
        old,
        new,
        "--",
    )
    if not raw:
        return []
    index, patch = raw.split(b"\0\0", 1)
    sections = iter(re.split(rb"(?m)^diff --git ", patch)[1:])
    tokens = iter(index.split(b"\0"))
    result = []
    for meta in tokens:
        code = meta.split()[4][:1]
        path = next(tokens).decode()
        item = {}
        if code == b"R":
            item["previousPath"] = path
            path = next(tokens).decode()
        hunks = []
        for _ in range(2 if code == b"T" else 1):
            section = next(sections)
            match = re.search(rb"(?m)^@@ ", section)
            if match:
                hunks.append(section[match.start() :].removesuffix(b"\n"))
        body = b"\n".join(hunks)
        item.update(
            path=path,
            status=STATUS[code],
            additions=body.count(b"\n+"),
            deletions=body.count(b"\n-"),
            patch=body.decode(),
        )
        result.append(item)
    if next(sections, None) is not None:
        raise ValueError("Git patch sections do not match the file list")
    return result


def manifest(path, upstream):
    rows = [line.split() for line in path.read_text(encoding="ascii").splitlines()]
    heads = {int(n): h for n, h in rows}
    if not rows or len(heads) != len(rows) or min(heads) < 1:
        raise ValueError("missing or duplicate PR number")
    if not all(
        re.fullmatch("[0-9a-f]{40}", ref) for ref in [upstream, *heads.values()]
    ):
        raise ValueError("full SHA-1 required")
    if git("rev-parse", "--is-shallow-repository").strip() != b"false":
        raise ValueError("full history required")
    return heads


def histories(heads, upstream):
    revisions = "\n".join([*heads.values(), "^" + upstream, ""]).encode()
    graph = {}
    for line in (
        git("rev-list", "--parents", "--stdin", data=revisions).decode().splitlines()
    ):
        commit, *parents = line.split()
        graph[commit] = parents
    tips = set(heads.values())
    for n, head in heads.items():
        chain, cur = [], head
        while cur in graph:
            chain.append(cur)
            if not graph[cur]:
                raise ValueError("history does not reach upstream")
            cur = graph[cur][0]
        ancestors = set()
        pending = [head]
        while pending:
            c = pending.pop()
            if c in graph and c not in ancestors:
                ancestors.add(c)
                pending.extend(graph[c])
        stacked = bool((ancestors - {head}) & tips)
        yield n, chain, len(graph.get(head, [])) > 1, stacked


def estimates(prompt, projected, codec):
    def size(text):
        return len(codec.encode_ordinary(text))

    compact = candidate.compact(prompt)
    return {
        "current": size(prompt),
        "references": size(projected.view),
        "compact": size(compact),
        "framed": size(diff_view.project(prompt)),
        "short": size(candidate.shorten(compact)),
        "withoutHtmlEscaping": size(
            candidate.shorten(candidate.compact(prompt, html=False))
        ),
    }


def comparison(number, head, previous, upstream, render, codec=None):
    bases = git("merge-base", "--all", upstream, head).decode().splitlines()
    old_bases = git("merge-base", "--all", upstream, previous).decode().splitlines()
    if len(bases) != 1 or len(old_bases) != 1:
        raise ValueError("ambiguous merge base")

    def target(base, tip):
        return {
            "repoURL": "https://github.com/orka-agents/orka",
            "owner": "orka-agents",
            "repository": "orka",
            "prNumber": number,
            "title": "Change",
            "author": "contributor",
            "baseBranch": "main",
            "headBranch": "feature",
            "baseSHA": base,
            "headSHA": tip,
            "files": files(base, tip),
        }

    previous_input = target(old_bases[0], previous)
    prior = render({"input": previous_input})
    current = target(bases[0], head)
    delta = files(previous, head)
    rendered = render(
        {
            "input": current,
            "previousSHA": previous,
            "previousBaseSHA": old_bases[0],
            "previousFiles": previous_input["files"],
            "previousGap": prior["gap"],
            "delta": delta,
        }
    )
    prompt = rendered["prompt"]
    projected = measure(prompt)
    reason = projected.reason
    if rendered["mode"] == "full":
        reason = "prior_gap" if prior["gap"] else "compare_limit"
        if rendered.get("rescan"):
            reason = "coverage"
    return {
        "pr": number,
        "drift": old_bases != bases,
        "mode": rendered["mode"],
        "gap": rendered["gap"],
        "files": len(current["files"]),
        "delta": len(delta),
        "matched": projected.matched,
        "replaced": projected.replaced,
        "reason": reason,
        "before": len(prompt.encode()),
        "after": len(projected.view.encode()),
        **({"o200k": estimates(prompt, projected, codec)} if codec else {}),
    }


def summarize(rows):
    before = sum(row["before"] for row in rows)
    after = sum(row["after"] for row in rows)
    estimates = collections.Counter()
    changes = collections.Counter()
    for row in rows:
        if "o200k" in row:
            counts = row["o200k"]
            estimates.update(counts)
            if "framed" in counts:
                diff = counts["framed"] - counts["compact"]
                changes[
                    "smaller" if diff < 0 else "larger" if diff > 0 else "unchanged"
                ] += 1
    return {
        "n": len(rows),
        "drift": sum(r["drift"] for r in rows),
        "gaps": sum(r["gap"] for r in rows),
        "reasons": collections.Counter(r["reason"] for r in rows),
        "matched": sum(r["matched"] for r in rows),
        "replaced": sum(r["replaced"] for r in rows),
        "before": before,
        "after": after,
        "reduction": 1 - after / before if before else None,
        **({"o200k": estimates} if estimates else {}),
        **({"framedVsCompact": changes} if changes else {}),
    }


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("manifest", type=Path)
    ap.add_argument("upstream")
    ap.add_argument("--binary", type=Path)
    ap.add_argument("--rows", type=Path)
    ap.add_argument("--first-to-last", action="store_true")
    ap.add_argument("--o200k", action="store_true")
    args = ap.parse_args()
    heads = manifest(args.manifest, args.upstream)
    codec = None
    if args.o200k:
        import tiktoken

        codec = tiktoken.get_encoding("o200k_base")
    rows = []
    with renderer(args.binary) as render:
        for n, chain, merge, stack in histories(heads, args.upstream):
            if len(chain) < 2:
                continue
            previous = chain[-1] if args.first_to_last else chain[1]
            row = comparison(n, chain[0], previous, args.upstream, render, codec)
            rows.append(
                {**row, "tipMerge": merge, "stacked": stack, "depth": len(chain)}
            )
    if args.rows:
        with args.rows.open("x", encoding="utf-8") as output:
            print(json.dumps(rows, sort_keys=True), file=output)
    print(
        json.dumps(
            {
                "manifest": hashlib.sha256(args.manifest.read_bytes()).hexdigest(),
                "heads": len(heads),
                "noFollowUp": len(heads) - len(rows),
                "all": summarize(rows),
                "incremental": summarize(
                    [r for r in rows if r["mode"] == "incremental"]
                ),
                "cleanRange": summarize(
                    [
                        r
                        for r in rows
                        if not any((r["tipMerge"], r["stacked"], r["drift"]))
                    ]
                ),
                "merge": summarize([r for r in rows if r["tipMerge"]]),
                "stacked": summarize([r for r in rows if r["stacked"]]),
                "noChange": summarize([r for r in rows if not r["replaced"]]),
            },
            indent=2,
            sort_keys=True,
        )
    )


if __name__ == "__main__":
    main()
