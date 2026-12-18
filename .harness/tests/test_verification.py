import json
import sys
import tempfile
import time
import unittest
from pathlib import Path
from unittest.mock import patch

from test_snapshots import repository, git
import verification as v


class ProofTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = repository(Path(tmp.name, "repo"))
        (self.root / "a.txt").write_text("index\n")
        git(self.root, "add", "a.txt")
        (self.root / "a.txt").write_text("unstaged\n")
        self.session = "codex:example"
        self.plan = {"scope": "runtime", "commands": [{"id":"test", "argv":["make","test"]}],
                     "review":[{"id":"R04","check":"compare the wire shape","hits":["a.txt"]}],
                     "e2e":[{"id":"happy","check":"read the staged file"}]}
        self.patch = patch.object(v.checks, "plan", return_value=self.plan)
        self.patch.start()
        self.addCleanup(self.patch.stop)
        def execute(plan, checkout, artifacts):
            contents = (checkout / "a.txt").read_bytes()
            (artifacts / "test.log").write_bytes(contents)
            return [{"id":"test","log":"test.log","passed":True,"counts":{"passed":1,"failed":0,"skipped":0},
                     "excluded":[],"reason":""}]
        self.runner = patch.object(v.checks, "execute", side_effect=execute)
        self.runner.start()
        self.addCleanup(self.runner.stop)
        self.probes = {"happy":{"argv":[sys.executable,"-c","print(open('a.txt').read())"],
                                "expect":"index","note":"The staged value is visible in the checkout."}}

    def test_stamped_index_checks_review_artifacts_and_live_tree(self):
        receipt = v.run(self.root, "commit", self.session, "Change the initial value", self.probes)
        with self.assertRaisesRegex(ValueError, "R04"):
            v.stamp(self.root, "commit", self.session)
        draft = {"review":{"R04":{"note":"The output retains the expected value.", "proof":"test.log"}},
                 "not_checked":[]}
        proof = v.stamp(self.root, "commit", self.session, draft)
        self.assertEqual(v.status(self.root,"commit",self.session)["trailer"], proof["trailer"])
        with self.assertRaises(ValueError):
            v.status(self.root,"commit","codex:other")
        raw = self.root / ".verify" / receipt["directory"] / "test.log"
        raw.write_text("changed report")
        with self.assertRaisesRegex(ValueError, "artifact"):
            v.status(self.root,"commit",self.session)
        raw.write_text("index\n")
        (self.root/"a.txt").write_text("new index\n")
        git(self.root,"add","a.txt")
        with self.assertRaisesRegex(ValueError, "changed|stale"):
            v.status(self.root,"commit",self.session)

    def test_review_order_survives_stamp_round_trip(self):
        self.plan["review"].append({"id": "R02", "check": "inspect ordering", "hits": ["a.txt"]})
        v.run(self.root, "commit", self.session, "Check ordering", self.probes)
        review = {
            "R04": {"note": "The staged value has the expected shape.", "proof": "test.log"},
            "R02": {"note": "The staged value keeps its position.", "proof": "test.log"},
        }
        first = v.stamp(self.root, "commit", self.session, {"review": review})
        self.assertEqual(v.status(self.root, "commit", self.session)["trailer"], first["trailer"])
        other = dict(reversed(review.items()))
        second = v.stamp(self.root, "commit", self.session, {"review": other})
        self.assertEqual(first["report"], second["report"])
        self.assertEqual(first["trailer"], second["trailer"])

    def test_real_failed_probes_count_only_once_per_run(self):
        self.probes["happy"]["expect"] = "absent outcome"
        for n in range(3):
            outcome = v.run(self.root,"done",self.session,"Failure exercise",self.probes, note=f"repair {n}")
            for _ in range(2):
                if n < 2:
                    with self.assertRaises(ValueError):
                        v.status(self.root,"done",self.session)
            self.assertEqual(outcome["verdict"], "BLOCKED" if n == 2 else "FAIL")
        self.assertEqual(v.status(self.root,"done",self.session)["verdict"], "BLOCKED")
        diagnostic = (self.root/".verify/NEEDS-HUMAN.md").read_text()
        self.assertIn("repair 0", diagnostic)
        self.assertIn("repair 2", diagnostic)
        with self.assertRaises(ValueError):
            v.status(self.root,"commit",self.session)

    def test_each_probe_starts_from_the_verified_tree(self):
        self.plan["e2e"] = [{"id": "a-write", "check": "exercise the writer"},
                            {"id": "b-read", "check": "read the staged file"}]
        writer = "from pathlib import Path; Path('a.txt').write_text('changed by probe'); print('written')"
        probes = {
            "a-write": {"argv": [sys.executable, "-c", writer], "expect": "written",
                        "note": "The writer changed its copy."},
            "b-read": self.probes["happy"],
        }
        run = v.run(self.root, "commit", self.session, "Exercise independent flows", probes)
        self.assertEqual(run["verdict"], "UNSTAMPED")
        self.assertEqual((self.root / "a.txt").read_text(), "unstaged\n")

    def test_inspect_reuses_only_current_passing_evidence_without_stamping(self):
        self.probes["happy"]["expect"] = "unstaged"
        run = v.run(self.root, "done", self.session, "Inspect delivery", self.probes)
        report = v.inspect_run(self.root, "done", self.session).decode()
        self.assertIn("VERDICT: CHECKS ONLY", report)
        self.assertIn("RUN: " + run["run"], report)
        self.assertIn("GIT-TREE: " + run["tree"], report)
        self.assertIn("test.log", report)
        with self.assertRaisesRegex(ValueError, "passing verification stamp"):
            v.status(self.root, "done", self.session)
        with self.assertRaisesRegex(ValueError, "no verification run"):
            v.inspect_run(self.root, "done", "codex:other")
        with patch.object(time, "time", return_value=run["time"] + 4000):
            with self.assertRaisesRegex(ValueError, "expired"):
                v.inspect_run(self.root, "done", self.session)
        (self.root / ".verify" / run["directory"] / "test.log").write_text("edited")
        with self.assertRaisesRegex(ValueError, "artifact"):
            v.inspect_run(self.root, "done", self.session)
        (self.root / "a.txt").write_text("different tree")
        with self.assertRaisesRegex(ValueError, "target changed"):
            v.inspect_run(self.root, "done", self.session)
        v.checks.execute.assert_called_once()

    def test_inspect_while_parent_is_running_does_not_launch_checks(self):
        execute = v.checks.execute.side_effect

        def during_run(*args):
            with self.assertRaisesRegex(ValueError, "still running"):
                v.inspect_run(self.root, "done", self.session)
            return execute(*args)

        v.checks.execute.side_effect = during_run
        v.run(self.root, "done", self.session, "Observe parent in progress")
        v.checks.execute.assert_called_once()

    def test_inspect_rejects_incomplete_or_failed_probes(self):
        v.run(self.root, "done", self.session, "Missing probe")
        with self.assertRaisesRegex(ValueError, "required real probes"):
            v.inspect_run(self.root, "done", self.session)
        v.run(self.root, "done", self.session, "Failing probe", self.probes)
        with self.assertRaisesRegex(ValueError, "completed passing checks"):
            v.inspect_run(self.root, "done", self.session)

    def test_done_requires_an_independent_report_and_fresh_attachments(self):
        self.probes["happy"]["expect"] = "unstaged"
        run = v.run(self.root, "done", self.session, "Verify the delivery", self.probes)
        location = self.root / ".verify" / run["directory"]
        template = (location / "verifier-template.md").read_text().splitlines()
        self.assertEqual(template, ["VERDICT: ", "GIT-TREE: " + run["tree"], "SESSION: ", "MODEL: ", "EFFORT: ", ""])
        self.assertFalse((location / "verifier.md").exists())
        notes = {"review": {"R04": {"note": "Observed the delivered value.", "proof": "test.log"}},
                 "verifier": {"session": self.session, "model": "fixture", "effort": "high",
                              "verdict": "PASS", "tree": run["tree"], "report": "independent.md"}}
        attachment = location / "independent.md"
        body = "\n\nIndependent process confirmed the delivered value.\n"
        fields = ["VERDICT: PASS", "GIT-TREE: " + run["tree"], "SESSION: codex:independent",
                  "MODEL: fixture", "EFFORT: high"]
        attachment.write_text("\n".join(fields) + body)
        with self.assertRaisesRegex(ValueError, "independent PASS"):
            v.stamp(self.root, "done", self.session, notes)
        notes["verifier"]["session"] = "codex:independent"
        for i, wrong in enumerate(("VERDICT: FAIL", "GIT-TREE: " + "a" * 40, "SESSION: codex:other",
                                   "MODEL: other", "EFFORT: low")):
            with self.subTest(wrong=wrong):
                changed = fields.copy()
                changed[i] = wrong
                attachment.write_text("\n".join(changed) + body)
                with self.assertRaisesRegex(ValueError, "independent report"):
                    v.stamp(self.root, "done", self.session, notes)
        attachment.write_text("\n".join(fields) + "\n\n")
        with self.assertRaisesRegex(ValueError, "lacks evidence"):
            v.stamp(self.root, "done", self.session, notes)
        attachment.write_text("\n".join(fields) + body)
        with patch.dict(v.os.environ, {"VERIFY_GATE_MODE": "observe"}):
            with self.assertRaisesRegex(ValueError, "enforcing session"):
                v.stamp(self.root, "done", self.session, notes)
        with self.assertRaisesRegex(ValueError, "review"):
            v.stamp(self.root, "done", self.session, notes)
        notes["peer_reviews"] = {"report": "reviews.json"}
        subject = {k: run[k] for k in ("base", "head", "tree")}
        parent = {"session": self.session, "model": "fixture", "effort": "high"}
        verifier = {**parent, **subject, "verdict": "PASS", "session": "codex:independent"}
        peers = [dict(verifier, session="codex:one"), dict(verifier, session="codex:two")]
        proof = {"parent": parent, "verifier": verifier, "reviewers": peers}
        peer_file = location / "reviews.json"
        for change in ({"reviewers": peers[:1]}, {"reviewers": [peers[0], dict(peers[1], head="stale")]},
                       {"verifier": dict(verifier, session="codex:unrelated")}, {"parent": dict(parent, session="another")}):
            peer_file.write_text(json.dumps({**proof, **change}))
            with self.assertRaises(ValueError):
                v.stamp(self.root, "done", self.session, notes)
        peer_file.write_text(json.dumps(proof))
        receipt = v.stamp(self.root, "done", self.session, notes)
        peer_file.write_text(json.dumps(dict(proof, reviewers=peers[::-1])))
        with self.assertRaises(ValueError):
            v.status(self.root, "done", self.session)
        peer_file.write_text(json.dumps(proof))
        peer = v.run(self.root, "commit", "claude:peer", "Check the staged version", self.probes)
        self.assertEqual(peer["verdict"], "FAIL")
        self.assertEqual(v.status(self.root, "done", self.session), receipt)
        shared = self.root / ".verify"
        self.assertEqual(json.loads((shared / ".verify-stamp.json").read_bytes()), receipt)
        self.assertEqual((shared / "evidence.md").read_bytes(), (location / "evidence.md").read_bytes())
        self.assertIn("VERDICT: FAIL", (shared / peer["directory"] / "evidence.md").read_text())
        with patch.object(time, "time", return_value=receipt["time"] + 4000):
            with self.assertRaisesRegex(ValueError, "expired"):
                v.status(self.root, "done", self.session)
        (location / "independent.md").write_text("Edited after signing.")
        with self.assertRaisesRegex(ValueError, "differs|changed"):
            v.status(self.root, "done", self.session)
