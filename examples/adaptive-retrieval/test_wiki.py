from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile
from threading import Barrier
import unittest
from unittest.mock import patch

import wiki


NOW = 1_800_000_000
PROPOSAL = "orka-wiki-proposal"
REVIEW = "orka-wiki-review"


class WikiTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        tmp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(tmp.cleanup)
        cls.keys, cls.public = Path(tmp.name), {}
        for name in ("alice", "bob", "erin", "frank"):
            path = cls.keys / name
            subprocess.run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "", "-f", str(path)],
                           check=True, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL)
            cls.public[name] = " ".join(path.with_suffix(".pub").read_text().split()[:2])

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.policy = {
            "audience": "guild",
            "owners": {name: self.public[name] for name in ("alice", "bob")},
            "editors": {"erin": self.public["erin"]},
            "grants": {
                "uid-a": {"namespace": "ns-private", "teammate": "mate-a", "owner": "alice",
                          "pages": ["alpha.md"]},
                "uid-b": {"namespace": "ns-private", "teammate": "mate-b", "owner": "bob",
                          "pages": ["alpha.md", "beta.md"]},
            },
        }

    @contextmanager
    def desk(self, now=NOW, policy=None):
        db = sqlite3.connect(str(self.root / "desk.db"))
        try:
            with db:
                yield wiki.Desk(db, policy or self.policy, lambda: now)
        finally:
            db.close()

    def refused(self):
        return self.assertRaisesRegex(ValueError, "^invalid or unauthorized operation$")

    def sign(self, name, raw, namespace):
        env = {k: v for k, v in os.environ.items() if k != "SSH_AUTH_SOCK"}
        return subprocess.run(["ssh-keygen", "-Y", "sign", "-f", str(self.keys / name), "-n", namespace],
                              input=raw, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                              check=True, env=env).stdout

    def proposal(self, uid, message, text, base=wiki.EMPTY, page="alpha.md", signer=None):
        grant = self.policy["grants"][uid]
        raw = wiki.encode({"namespace": grant["namespace"], "teammate": grant["teammate"], "uid": uid,
                           "message": message, "audience": "guild", "page": page, "base": base,
                           "text": text})
        return raw, self.sign(signer or grant["owner"], raw, PROPOSAL)

    def submit(self, signed, **where):
        with self.desk(**where) as desk:
            return desk.submit(*signed)["id"]

    def review(self, action, target, signer="erin", namespace=REVIEW):
        with self.desk() as desk:
            raw = wiki.encode(desk.inspect(action, target, "erin")[0])
        return raw, self.sign(signer, raw, namespace)

    def decide(self, signed, **where):
        with self.desk(**where) as desk:
            return desk.decide(*signed)["revision"]

    def publish(self, *args, **kwargs):
        return self.decide(self.review("approve", self.submit(self.proposal(*args, **kwargs))))

    def pages(self):
        with self.desk() as desk:
            return {doc["path"]: doc["text"] for doc in desk.snapshot()["documents"]}

    def pending(self, **where):
        with self.desk(**where) as desk:
            return desk.status()["pending"]

    def test_two_writers_approval_and_undo(self):
        first = self.publish("uid-a", "m1", "alpha one")
        second = self.publish("uid-b", "m1", "beta one", base=first, page="beta.md")
        self.assertEqual(self.pages(), {"alpha.md": "alpha one", "beta.md": "beta one"})
        with self.refused():
            self.review("undo", first)
        undo = self.review("undo", second)
        self.assertNotIn(self.decide(undo), (first, second))
        self.assertEqual(self.pages(), {"alpha.md": "alpha one"})
        with self.refused():
            self.decide(undo)

    def test_concurrent_approvals_choose_one_head(self):
        self.policy["editors"]["frank"] = self.public["frank"]
        edits = [("uid-a", "from alice", "erin"), ("uid-b", "from bob", "frank")]
        approvals = []
        for uid, text, editor in edits:
            target = self.submit(self.proposal(uid, "m1", text))
            with self.desk() as desk:
                raw = wiki.encode(desk.inspect("approve", target, editor)[0])
            approvals.append((raw, self.sign(editor, raw, REVIEW)))
        start = Barrier(2, timeout=10)

        def approve(signed):
            start.wait()
            try:
                return self.decide(signed)
            except ValueError as exc:
                self.assertEqual(str(exc), "invalid or unauthorized operation")
                return None

        with ThreadPoolExecutor(max_workers=2) as pool:
            revisions = list(pool.map(approve, approvals))
        self.assertEqual(revisions.count(None), 1)
        loser = revisions.index(None)
        winner = 1 - loser
        with self.desk() as desk:
            status = desk.status()
            self.assertEqual(desk.snapshot()["revision"], revisions[winner])
        self.assertEqual(self.pages(), {"alpha.md": edits[winner][1]})
        self.assertEqual(status["pending"], [json.loads(approvals[loser][0])["target"]])
        self.assertEqual([r["editor"] for r in status["recent"]], [edits[winner][2]])
        with self.refused():
            self.decide(approvals[loser])

    def test_reused_desk_observes_its_own_decisions(self):
        first = self.review("approve", self.submit(self.proposal("uid-a", "m1", "first")))
        stale = self.review("approve", self.submit(self.proposal("uid-b", "m1", "second")))
        with self.desk() as desk:
            head = desk.decide(*first)["revision"]
            self.assertEqual(desk.snapshot()["revision"], head)
            self.assertEqual(desk.status()["revision"], head)
            with self.refused():
                desk.decide(*stale)
            undo = wiki.encode(desk.inspect("undo", head, "erin")[0])
            restored = desk.decide(undo, self.sign("erin", undo, REVIEW))["revision"]
            self.assertEqual(desk.snapshot()["revision"], restored)
            self.assertEqual(desk.snapshot()["documents"], [])
            with self.refused():
                desk.inspect("undo", restored, "erin")
        self.assertEqual(self.pages(), {})

    def test_approval_expiring_during_verification_is_refused(self):
        target = self.submit(self.proposal("uid-a", "m1", "private draft"))
        decision = self.review("approve", target)
        now = NOW + wiki.MAX_AGE - 1
        verify = wiki.verify

        def finish_verification(key, namespace, raw, signature):
            nonlocal now
            verify(key, namespace, raw, signature)
            if namespace == REVIEW:
                now += 1

        with self.desk(now=now) as desk:
            desk.clock = lambda: now
            with patch.object(wiki, "verify", finish_verification), self.refused():
                desk.decide(*decision)
        self.assertEqual(now, NOW + wiki.MAX_AGE)
        with self.desk(now=now) as desk:
            self.assertEqual(desk.status()["revision"], wiki.EMPTY)
            self.assertEqual(desk.status()["recent"], [])
            self.assertEqual(desk.status()["pending"], [])

    def test_stale_and_replayed_decisions_are_refused(self):
        first = self.submit(self.proposal("uid-a", "m1", "from alice"))
        second = self.submit(self.proposal("uid-b", "m1", "from bob"))
        winner = self.review("approve", first)
        stale = [self.review(action, second) for action in ("approve", "reject")]
        self.decide(winner)
        for signed in (winner, *stale):
            with self.refused():
                self.decide(signed)
        with self.refused():
            self.review("approve", second)
        self.assertEqual(self.pages(), {"alpha.md": "from alice"})
        self.assertEqual(self.pending(), [second])
        self.decide(self.review("reject", second))
        self.assertEqual(self.pending(), [])

    def test_cli_restarts_and_refuses_without_quoting(self):
        policy, data, signature = (self.root / name for name in ("policy", "data", "signature"))
        policy.write_bytes(wiki.encode(self.policy))

        def run(*args, signed=None):
            if signed:
                data.write_bytes(signed[0])
                signature.write_bytes(signed[1])
                args += (str(data), str(signature))
            return subprocess.run([sys.executable, "-B", wiki.__file__, str(self.root / "desk.db"),
                                   str(policy), *args], capture_output=True)

        self.assertNotEqual(run("status").returncode, 0)
        database = self.root / "desk.db"
        self.assertFalse(database.exists())
        database.touch()
        self.assertNotEqual(run("status").returncode, 0)
        self.assertNotEqual(run("init").returncode, 0)
        database.unlink()
        self.assertEqual(run("init").returncode, 0)
        self.assertNotEqual(run("init").returncode, 0)
        signed = self.proposal("uid-a", "m1", "shared text")
        target = wiki.digest(signed[0])
        for _ in range(2):
            self.assertEqual(json.loads(run("submit", signed=signed).stdout),
                             {"id": target, "state": "pending"})
        plan = run("review", "approve", target, "erin").stdout
        self.assertEqual(json.loads(plan)["proposal"]["text"], "shared text")
        self.assertEqual(run("decide", signed=(plan, self.sign("erin", plan, REVIEW))).returncode, 0)
        self.assertEqual(json.loads(run("snapshot").stdout)["documents"],
                         [{"path": "alpha.md", "text": "shared text"}])
        self.assertEqual(json.loads(run("submit", signed=signed).stdout)["state"], "approve")
        forged = run("submit", signed=(signed[0].replace(b"shared", b"forged"), signed[1]))
        self.assertNotEqual(forged.returncode, 0)
        self.assertEqual(forged.stdout, b"")
        self.assertTrue(forged.stderr.startswith(b"Wiki request refused."))
        self.assertNotIn(b"forged", forged.stderr)

    def test_rejection_purges_the_body_and_cannot_be_revived(self):
        signed = self.proposal("uid-a", "m1", "rejected text")
        self.assertEqual(self.decide(self.review("reject", self.submit(signed))), wiki.EMPTY)
        self.submit(signed)
        with self.assertRaises(sqlite3.IntegrityError):
            self.submit(self.proposal("uid-a", "m1", "same message again"))
        with self.desk() as desk:
            rows = desk.db.execute("SELECT state,proposal,signature FROM queue").fetchall()
        self.assertEqual(rows, [("reject", None, None)])
        with self.refused():
            self.pages()

    def test_reader_and_status_exclude_private_data(self):
        head = self.publish("uid-a", "msg-1", "public text")
        self.submit(self.proposal("uid-b", "msg-2", "held draft", base=head, page="beta.md"))
        with self.desk() as desk:
            snapshot, status = desk.snapshot(), wiki.encode(desk.status()).decode()
        self.assertEqual(snapshot, {"audience": "guild", "revision": head,
                                    "documents": [{"path": "alpha.md", "text": "public text"}]})
        for private in ("held draft", "public text", "msg-", "uid-", "mate-", "ns-private", "alice", "bob"):
            self.assertNotIn(private, status)

    def test_roles_are_disjoint(self):
        for editors in ({"erin": self.public["alice"]}, {"alice": self.public["erin"]}):
            with self.refused():
                self.pending(policy=dict(self.policy, editors=editors))
        for signer in ("bob", "erin"):
            with self.refused():
                self.submit(self.proposal("uid-a", "m1", "text", signer=signer))
        with self.refused():
            self.submit(self.proposal("uid-a", "m1", "text", page="beta.md"))
        target = self.submit(self.proposal("uid-a", "m1", "text"))
        for signer, namespace in (("alice", REVIEW), ("erin", PROPOSAL)):
            with self.refused():
                self.decide(self.review("approve", target, signer, namespace))
        self.assertEqual(self.pending(), [target])

    def test_quotas_and_expiry(self):
        self.policy["grants"]["uid-a"]["pages"].extend(["beta.md", "gamma.md"])
        held = [self.submit(self.proposal("uid-a", "m0", "text 0", page="beta.md")),
                self.submit(self.proposal("uid-a", "m1", "text 1"))]
        with self.refused():
            self.submit(self.proposal("uid-a", "m2", "text 2", page="gamma.md"))
        self.submit(self.proposal("uid-b", "m1", "other writer"))
        for n in range(2, 8):
            self.decide(self.review("reject", held.pop()))
            held.append(self.submit(self.proposal("uid-a", f"m{n}", f"text {n}")))
        self.decide(self.review("reject", held.pop()))
        ninth = self.proposal("uid-a", "m8", "text 8")
        with self.refused():
            self.submit(ninth)
        tomorrow = NOW + wiki.MAX_AGE
        target = self.submit(ninth, now=tomorrow)
        self.assertEqual(self.pending(now=tomorrow), [target])

    def test_undo_does_not_republish(self):
        first = self.publish("uid-a", "m1", "one")
        second = self.publish("uid-b", "m1", "two", base=first)
        third = self.decide(self.review("undo", second))
        self.assertEqual(self.pages(), {"alpha.md": "one"})
        fourth = self.decide(self.review("undo", third))
        self.assertEqual(self.pages(), {})
        with self.refused():
            self.review("undo", fourth)

    def test_withdrawal_before_and_after_submission(self):
        for number in [1, 2]:
            raw, signature = self.proposal("uid-a", f"m{number}", "suggestion")
            if number == 1:
                target = self.submit((raw, signature))
                decision = self.review("approve", target)
                with self.refused(), self.desk() as desk:
                    desk.submit(*self.proposal("uid-a", "other", "another idea"))
            with self.refused(), self.desk() as desk:
                desk.withdraw(raw, signature)
            with self.desk() as desk:
                desk.withdraw(raw, self.sign("alice", raw, "orka-wiki-withdraw"))
            with self.desk() as desk:
                self.assertEqual(desk.submit(raw, signature)["state"], "withdrawn")
        with self.refused():
            self.decide(decision)
        self.assertEqual(self.pending(), [])

    def test_operator_can_block_a_digest_during_revocation(self):
        signed = self.proposal("uid-a", "m1", "held")
        target = wiki.digest(signed[0])
        no_grant = dict(self.policy, grants={})
        with self.desk(policy=no_grant) as desk:
            self.assertTrue(desk.block(target)["blocked"])
        with self.desk() as desk:
            self.assertEqual(desk.submit(*signed)["state"], "blocked")
        pending = self.submit(self.proposal("uid-a", "m2", "next"))
        decision = self.review("approve", pending)
        with self.desk() as desk:
            desk.block(pending)
            desk.block(pending)
        with self.refused():
            self.decide(decision)
        self.assertEqual(self.pending(), [])

    def test_undo_requires_original_attribution(self):
        first = self.publish("uid-a", "m1", "alpha one")
        second = self.publish("uid-b", "m1", "alpha two", base=first)
        decision = self.review("undo", second)
        source = json.loads(decision[0])["sources"]["alpha.md"]
        self.assertEqual(source["owner"], "alice")
        self.assertEqual(source["uid"], "uid-a")
        with self.desk() as desk:
            desk.db.execute("DELETE FROM provenance WHERE revision=?", (first,))
        with self.refused():
            self.decide(decision)
        self.assertEqual(self.pages(), {"alpha.md": "alpha two"})

    def test_policy_revocation(self):
        head = self.publish("uid-a", "m1", "alpha one")
        undo = self.review("undo", head)
        target = self.submit(self.proposal("uid-a", "m2", "alpha two", base=head))
        approval = self.review("approve", target)
        no_editor = dict(self.policy, editors={"frank": self.public["frank"]})
        with self.refused():
            self.decide(undo, policy=no_editor)
        with self.refused():
            self.decide(undo)
        self.assertEqual(self.pending(), [])
        no_owner = dict(self.policy, owners={"bob": self.public["bob"]},
                        grants={"uid-b": self.policy["grants"]["uid-b"]})
        with self.refused():
            self.decide(approval, policy=no_owner)
        with self.assertRaises(KeyError):
            self.submit(self.proposal("uid-a", "m3", "alpha three", base=head), policy=no_owner)
        self.assertEqual(self.pending(policy=no_owner), [])
        with self.refused():
            self.decide(approval)
        self.assertEqual(self.pages(), {"alpha.md": "alpha one"})

    def test_remove_preserves_other_pages_and_blocks_undo(self):
        first = self.publish("uid-a", "m1", "alpha one")
        second = self.publish("uid-b", "m1", "beta one", base=first, page="beta.md")
        removal = self.review("remove", "alpha.md")
        plan = json.loads(removal[0])
        self.assertEqual((plan["action"], plan["target"], plan["head"]), ("remove", "alpha.md", second))
        self.assertEqual(plan["changes"], {"alpha.md": {"before": "alpha one", "after": None}})
        removed = self.decide(removal)
        self.assertNotIn(removed, (first, second))
        self.assertEqual(self.pages(), {"beta.md": "beta one"})
        with self.refused():
            self.review("undo", removed)
        third = self.publish("uid-b", "m2", "beta two", base=removed, page="beta.md")
        restored = self.decide(self.review("undo", third))
        self.assertEqual(self.pages(), {"beta.md": "beta one"})
        with self.refused():
            self.review("undo", restored)
        self.assertEqual(self.pages(), {"beta.md": "beta one"})

    def test_remove_is_bound_to_head_and_cannot_be_replayed(self):
        first = self.publish("uid-a", "m1", "alpha one")
        stale = self.review("remove", "alpha.md")
        second = self.publish("uid-b", "m1", "beta one", base=first, page="beta.md")
        with self.refused():
            self.decide(stale)
        self.assertEqual(self.pages(), {"alpha.md": "alpha one", "beta.md": "beta one"})
        removal = self.review("remove", "alpha.md")
        self.assertEqual(json.loads(removal[0])["head"], second)
        removed = self.decide(removal)
        with self.refused():
            self.decide(removal)
        self.publish("uid-a", "m2", "alpha one", base=removed)
        for signed in (stale, removal):
            with self.refused():
                self.decide(signed)
        self.assertEqual(self.pages(), {"alpha.md": "alpha one", "beta.md": "beta one"})

    def test_remove_requires_an_editor_and_an_existing_page(self):
        head = self.publish("uid-a", "m1", "alpha one")
        for signer, namespace in (("alice", REVIEW), ("frank", REVIEW), ("erin", PROPOSAL)):
            forged = self.review("remove", "alpha.md", signer, namespace)
            with self.refused():
                self.decide(forged)
        for target in ("beta.md", "alpha", head):
            with self.refused():
                self.review("remove", target)
        self.assertEqual(self.pages(), {"alpha.md": "alpha one"})

    def test_cli_removes_a_page(self):
        self.publish("uid-a", "m1", "alpha one")
        policy, data, signature = (self.root / name for name in ("policy", "data", "signature"))
        policy.write_bytes(wiki.encode(self.policy))
        command = [sys.executable, "-B", wiki.__file__, str(self.root / "desk.db"), str(policy)]
        review = subprocess.run([*command, "review", "remove", "alpha.md", "erin"], capture_output=True)
        self.assertEqual(review.returncode, 0)
        data.write_bytes(review.stdout)
        signature.write_bytes(self.sign("erin", review.stdout, REVIEW))
        decided = subprocess.run([*command, "decide", str(data), str(signature)], capture_output=True)
        self.assertEqual(decided.returncode, 0)
        self.assertEqual(self.pages(), {})

    def test_repeated_undo_walks_back_every_approval(self):
        first = self.publish("uid-a", "m1", "alpha one")
        second = self.publish("uid-b", "m1", "beta one", base=first, page="beta.md")
        head = self.publish("uid-b", "m2", "alpha two", base=second)
        for expected in ({"alpha.md": "alpha one", "beta.md": "beta one"}, {"alpha.md": "alpha one"}, {}):
            head = self.decide(self.review("undo", head))
            self.assertEqual(self.pages(), expected)
        with self.refused():
            self.review("undo", head)

    def check_undo_refused_after(self, change):
        first = self.publish("uid-a", "m1", "from alice")
        second = self.publish("uid-b", "m1", "from bob", base=first)
        third = self.publish("uid-b", "m2", "from bob again", base=second)
        head = self.decide(self.review("undo", third))
        self.assertEqual(self.pages(), {"alpha.md": "from bob"})
        change(self.policy)
        self.assertEqual(self.pages(), {"alpha.md": "from bob"})
        with self.assertRaises((KeyError, ValueError)):
            self.decide(self.review("undo", head))
        self.assertEqual(self.pages(), {"alpha.md": "from bob"})

    def test_undo_does_not_restore_text_after_grant_revocation(self):
        self.check_undo_refused_after(lambda policy: policy["grants"].pop("uid-a"))

    def test_undo_does_not_restore_text_after_page_restriction(self):
        self.check_undo_refused_after(lambda policy: policy["grants"]["uid-a"].update(pages=["beta.md"]))

    def test_undo_does_not_restore_text_after_owner_key_rotation(self):
        self.check_undo_refused_after(lambda policy: policy["owners"].update(alice=self.public["frank"]))


def reader_snapshots():
    WikiTest.setUpClass()
    case = WikiTest()
    try:
        case.setUp()

        def emit():
            with case.desk() as desk:
                sys.stdout.buffer.write(wiki.encode(desk.snapshot()))

        first = case.publish("uid-a", "message-a", "Wait 17 seconds.")
        proposal = case.submit(case.proposal("uid-b", "message-b", "Wait 29 seconds.", base=first))
        emit()
        second = case.decide(case.review("approve", proposal))
        emit()
        case.decide(case.review("undo", second))
        emit()
        case.decide(case.review("remove", "alpha.md"))
        emit()
    finally:
        case.doCleanups()
        WikiTest.doClassCleanups()


if __name__ == "__main__":
    if sys.argv[1:] == ["--snapshots"]:
        reader_snapshots()
    else:
        unittest.main()
