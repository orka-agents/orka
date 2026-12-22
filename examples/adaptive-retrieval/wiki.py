"""Offline review desk. Only the separately exported snapshot goes to readers."""

import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import sqlite3
import subprocess
import sys
import tempfile
import time
import unicodedata


ID = r"[A-Za-z0-9][A-Za-z0-9._:-]{0,127}"
SLUG = r"[a-z][a-z0-9-]{0,47}"
PAGE = SLUG + r"\.md"
EMPTY = "empty"
MAX_AGE = 24 * 3600


def check(condition):
    if not condition:
        raise ValueError("invalid or unauthorized operation")


def exact(obj, keys):
    check(type(obj) is dict and set(obj) == set(keys.split()))


def unique(pairs):
    obj = dict(pairs)
    check(len(obj) == len(pairs))
    return obj


def parse(raw):
    return json.loads(raw.decode("utf-8"), object_pairs_hook=unique)


def encode(obj):
    return (json.dumps(obj, sort_keys=True, ensure_ascii=True, separators=(",", ":")) + "\n").encode()


def digest(raw):
    return hashlib.sha256(raw).hexdigest()


def read(path, limit=65536):
    with Path(path).open("rb") as stream:
        data = stream.read(limit + 1)
    check(0 < len(data) <= limit)
    return data


def verify(key, namespace, data, signature):
    check(0 < len(signature) <= 4096)
    with tempfile.TemporaryDirectory() as tmp:
        allowed, signed = Path(tmp, "allowed"), Path(tmp, "signed")
        allowed.write_text("actor " + key + "\n", encoding="ascii")
        signed.write_bytes(signature)
        result = subprocess.run(
            ["ssh-keygen", "-Y", "verify", "-f", str(allowed), "-I", "actor",
             "-n", namespace, "-s", str(signed)],
            input=data, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5,
        )
        check(result.returncode == 0)


def validate_policy(policy):
    exact(policy, "audience owners editors grants")
    check(re.fullmatch(SLUG, policy["audience"]))
    seen = set()
    for role in ("owners", "editors"):
        check(type(policy[role]) is dict and policy[role])
        for name, key in policy[role].items():
            check(re.fullmatch(SLUG, name))
            check(re.fullmatch(r"ssh-ed25519 [A-Za-z0-9+/]{68}", key))
            raw = base64.b64decode(key.split()[1], validate=True)
            check(raw.startswith(b"\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20"))
            check(raw not in seen)
            seen.add(raw)
    check(policy["owners"].keys().isdisjoint(policy["editors"]))
    check(type(policy["grants"]) is dict)
    for uid, grant in policy["grants"].items():
        exact(grant, "namespace teammate owner pages")
        check(grant["owner"] in policy["owners"])
        check(all(re.fullmatch(ID, x) for x in (uid, grant["namespace"], grant["teammate"])))
        check(type(grant["pages"]) is list and 1 <= len(grant["pages"]) <= 16)
        check(all(re.fullmatch(PAGE, p) for p in grant["pages"]))


class Desk:
    def __init__(self, db, policy, clock=time.time):
        validate_policy(policy)
        self.db, self.policy, self.clock = db, policy, clock
        self.audience = policy["audience"]
        db.execute("PRAGMA secure_delete=ON")
        db.execute("BEGIN IMMEDIATE")
        db.execute("CREATE TABLE IF NOT EXISTS scope (audience TEXT PRIMARY KEY)")
        db.execute("INSERT INTO scope SELECT ? WHERE NOT EXISTS (SELECT 1 FROM scope)", (self.audience,))
        check(db.execute("SELECT audience FROM scope").fetchall() == [(self.audience,)])
        db.execute("CREATE TABLE IF NOT EXISTS epochs (policy TEXT)")
        policy_hash = digest(encode(policy))
        epoch = db.execute("SELECT rowid,policy FROM epochs ORDER BY rowid DESC LIMIT 1").fetchone()
        if not epoch or epoch[1] != policy_hash:
            db.execute("INSERT INTO epochs VALUES (?)", (policy_hash,))
        generation = db.execute("SELECT max(rowid) FROM epochs").fetchone()[0]
        self.version = f"{generation}-{policy_hash}"
        db.execute("""CREATE TABLE IF NOT EXISTS queue (
            id TEXT PRIMARY KEY, uid TEXT, message TEXT, owner TEXT, policy TEXT,
            created INTEGER, proposal BLOB, signature BLOB, state TEXT, UNIQUE(uid,message))""")
        db.execute("""CREATE TABLE IF NOT EXISTS history (
            revision TEXT PRIMARY KEY, pages BLOB, previous TEXT)""")
        db.execute("""CREATE TABLE IF NOT EXISTS decisions (
            decision BLOB, signature BLOB, revision TEXT, decided INTEGER)""")
        db.execute("""CREATE TABLE IF NOT EXISTS provenance (
            revision TEXT, page TEXT, uid TEXT, owner TEXT, namespace TEXT, teammate TEXT,
            fingerprint TEXT, PRIMARY KEY(revision,page))""")
        db.execute("""UPDATE queue SET state='expired',proposal=NULL,signature=NULL
                   WHERE state='pending' AND (created <= ? OR policy != ?)""",
                   (self.now - MAX_AGE, self.version))
        db.commit()
        db.execute("BEGIN IMMEDIATE")
        check(db.execute("SELECT max(rowid) FROM epochs").fetchone()[0] == generation)
        row = db.execute("SELECT revision,pages,previous FROM history ORDER BY rowid DESC LIMIT 1").fetchone()
        self.head, self.pages, self.previous = (row[0], parse(row[1]), row[2]) if row else (EMPTY, {}, None)

    @property
    def now(self):
        return int(self.clock())

    def authorized(self, raw, signature, namespace="orka-wiki-proposal"):
        item = parse(raw)
        exact(item, "namespace teammate uid message audience page base text")
        check(all(type(v) is str for v in item.values()))
        check(item["audience"] == self.audience and re.fullmatch(ID, item["message"]))
        grant = self.policy["grants"][item["uid"]]
        check(all(grant[k] == item[k] for k in ("namespace", "teammate")))
        check(item["page"] in grant["pages"])
        text = item["text"]
        check(text.strip() and len(text.encode()) <= 8192)
        check(all(c in "\t\n" or unicodedata.category(c) not in ("Cc", "Cf") for c in text))
        owner = grant["owner"]
        verify(self.policy["owners"][owner], namespace, raw, signature)
        return item, owner

    def withdraw(self, raw, signature):
        item, owner = self.authorized(raw, signature, "orka-wiki-withdraw")
        target = digest(raw)
        row = self.db.execute("SELECT state FROM queue WHERE id=?", (target,)).fetchone()
        if row:
            check(row[0] in ("withdrawn", "pending"))
            self.db.execute("UPDATE queue SET state='withdrawn',proposal=NULL,signature=NULL WHERE id=?",
                            (target,))
        else:
            self.db.execute("INSERT INTO queue VALUES (?,?,?,?,?,?,NULL,NULL,'withdrawn')",
                            (target, item["uid"], item["message"], owner, self.version, self.now))
        return {"id": target, "state": "withdrawn"}

    def block(self, target):
        check(re.fullmatch(r"[0-9a-f]{64}", target))
        row = self.db.execute("SELECT state FROM queue WHERE id=?", (target,)).fetchone()
        if row:
            check(row[0] != "approve")
            self.db.execute("""UPDATE queue SET state='blocked',proposal=NULL,signature=NULL
                               WHERE id=? AND state='pending'""", (target,))
        else:
            self.db.execute("""INSERT INTO queue (id,policy,created,state)
                               VALUES (?,?,?,'blocked')""", (target, self.version, self.now))
        return {"id": target, "blocked": True}

    def submit(self, raw, signature):
        item, owner = self.authorized(raw, signature)
        proposal = digest(raw)
        known = self.db.execute("SELECT state FROM queue WHERE id=?", (proposal,)).fetchone()
        if known:
            return {"id": proposal, "state": known[0]}
        check(item["base"] == self.head and self.pages.get(item["page"]) != item["text"])
        counts = self.db.execute("""SELECT count(*),count(CASE WHEN state='pending' THEN 1 END)
            FROM queue WHERE uid=? AND created>?""", (item["uid"], self.now - MAX_AGE)).fetchone()
        check(counts[0] < 8 and counts[1] < 2)
        pending = self.db.execute("SELECT proposal FROM queue WHERE uid=? AND state='pending'", (item["uid"],))
        check(all(parse(other[0])["page"] != item["page"] for other in pending))
        self.db.execute("INSERT INTO queue VALUES (?,?,?,?,?,?,?,?,'pending')",
                        (proposal, item["uid"], item["message"], owner, self.version,
                         self.now, raw, signature))
        return {"id": proposal, "state": "pending"}

    def source(self, uid):
        grant = self.policy["grants"][uid]
        raw = base64.b64decode(self.policy["owners"][grant["owner"]].split()[1], validate=True)
        fingerprint = base64.b64encode(hashlib.sha256(raw).digest()).decode().rstrip("=")
        return {"uid": uid, "owner": grant["owner"], "namespace": grant["namespace"],
                "teammate": grant["teammate"], "fingerprint": "SHA256:" + fingerprint}

    def sources(self, revision):
        return {row[0]: dict(zip(("uid", "owner", "namespace", "teammate", "fingerprint"), row[1:]))
                for row in self.db.execute("""SELECT page,uid,owner,namespace,teammate,fingerprint
                    FROM provenance WHERE revision=?""", (revision,))}

    def restorable(self, page, source):
        grant = self.policy["grants"].get(source["uid"]) if source else None
        return bool(grant) and page in grant["pages"] and self.source(source["uid"]) == source

    def inspect(self, action, target, editor):
        check(editor in self.policy["editors"])
        plan = {"audience": self.audience, "action": action, "target": target,
                "editor": editor, "head": self.head, "policy": self.version}
        pages = self.pages.copy()
        if action == "undo":
            check(target == self.head and self.previous is not None)
            pages = {} if self.previous == EMPTY else parse(self.db.execute(
                "SELECT pages FROM history WHERE revision=?", (self.previous,)).fetchone()[0])
        elif action == "remove":
            check(target in pages)
            del pages[target]
        else:
            check(action in ("approve", "reject"))
            row = self.db.execute("""SELECT created,proposal,signature FROM queue
                       WHERE id=? AND state='pending'""", (target,)).fetchone()
            check(row and digest(row[1]) == target and row[0] <= self.now < row[0] + MAX_AGE)
            item, owner = self.authorized(row[1], row[2])
            plan.update(owner=owner, proposal=item, expires=row[0] + MAX_AGE)
            if action == "approve":
                check(item["base"] == self.head)
                pages[item["page"]] = item["text"]
                check(len(pages) <= 16)
        plan["changes"] = {k: {"before": self.pages.get(k), "after": pages.get(k)}
                           for k in self.pages.keys() | pages.keys() if self.pages.get(k) != pages.get(k)}
        if action == "undo":
            sources = self.sources(self.previous)
            restored = [k for k in plan["changes"] if k in pages]
            check(all(self.restorable(k, sources.get(k)) for k in restored))
            plan["sources"] = {k: sources[k] for k in restored}
        return plan, pages

    def decide(self, raw, signature):
        decision = parse(raw)
        action, target, editor = (decision[k] for k in ("action", "target", "editor"))
        plan, pages = self.inspect(action, target, editor)
        check(encode(plan) == raw)
        verify(self.policy["editors"][editor], "orka-wiki-review", raw, signature)
        decided = self.now
        if action in ("approve", "reject"):
            check(plan["expires"] - MAX_AGE <= decided < plan["expires"])
            self.db.execute("UPDATE queue SET state=?, proposal=NULL, signature=NULL WHERE id=?",
                            (action, target))
        revision = self.head
        if action != "reject":
            revision = digest(b"orka-wiki-v1\0" + raw)[:40]
            previous = self.head
            sources = self.sources(self.previous if action == "undo" else self.head)
            if action == "undo":
                previous = None if self.previous == EMPTY else self.db.execute(
                    "SELECT previous FROM history WHERE revision=?", (self.previous,)).fetchone()[0]
            elif action == "remove":
                previous = None
            else:
                sources[plan["proposal"]["page"]] = self.source(plan["proposal"]["uid"])
            self.db.execute("INSERT INTO history VALUES (?,?,?)", (revision, encode(pages), previous))
            self.db.executemany("""INSERT INTO provenance
                VALUES (:revision,:page,:uid,:owner,:namespace,:teammate,:fingerprint)""",
                [dict(sources[k], revision=revision, page=k) for k in pages if k in sources])
        receipt = {k: plan[k] for k in ("action", "target", "editor", "head", "policy")}
        receipt["decisionDigest"] = digest(raw)
        self.db.execute("INSERT INTO decisions VALUES (?,?,?,?)",
                        (encode(receipt), signature, revision, decided))
        if action != "reject":
            self.head, self.pages, self.previous = revision, pages, previous
        return {"revision": revision, **receipt}

    def status(self):
        return {"audience": self.audience, "revision": self.head,
                "pending": [r[0] for r in self.db.execute("SELECT id FROM queue WHERE state='pending'")],
                "recent": [dict(parse(data), revision=revision, time=stamp)
                           for data, revision, stamp in self.db.execute(
                               "SELECT decision,revision,decided FROM decisions ORDER BY rowid DESC LIMIT 50")]}

    def snapshot(self):
        check(self.head != EMPTY)
        return {"audience": self.audience, "revision": self.head, "documents": [
            {"path": name, "text": text} for name, text in sorted(self.pages.items())]}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("database")
    parser.add_argument("policy")
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser("block").add_argument("digest")
    for name in ("init", "status", "snapshot"):
        commands.add_parser(name)
    for name in ("submit", "withdraw", "decide"):
        sub = commands.add_parser(name)
        sub.add_argument("file")
        sub.add_argument("signature")
    review = commands.add_parser("review")
    review.add_argument("action", choices=("approve", "reject", "undo", "remove"))
    review.add_argument("target")
    review.add_argument("editor")
    args = parser.parse_args()
    os.umask(0o077)
    policy = parse(read(args.policy))
    validate_policy(policy)
    path = Path(args.database)
    if args.command == "init":
        os.close(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600))
    db = sqlite3.connect(path.absolute().as_uri() + "?mode=rw", timeout=5, uri=True)
    try:
        with db:
            if args.command != "init":
                check(db.execute("SELECT audience FROM scope").fetchall() == [(policy["audience"],)])
            desk = Desk(db, policy)
            if args.command == "review":
                output = desk.inspect(args.action, args.target, args.editor)[0]
            elif args.command == "block":
                output = desk.block(args.digest)
            elif args.command in ("init", "status"):
                output = desk.status()
            elif args.command == "snapshot":
                output = desk.snapshot()
            else:
                method = {"submit": desk.submit, "withdraw": desk.withdraw, "decide": desk.decide}[args.command]
                output = method(read(args.file, 262144), read(args.signature, 4096))
    finally:
        db.close()
    sys.stdout.buffer.write(encode(output))


if __name__ == "__main__":
    try:
        main()
    except (KeyError, TypeError, ValueError, sqlite3.Error, OSError, subprocess.SubprocessError, RecursionError):
        sys.exit("Wiki request refused. Check the policy, signature, revision, limits and pending status.")
