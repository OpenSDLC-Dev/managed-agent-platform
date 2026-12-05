import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import reviews


class ReviewEvidenceTest(unittest.TestCase):
    def test_ordinary_docs_and_gate_changes(self):
        self.assertEqual(reviews.reviewer_count(["docs/ARCHITECTURE.md", "README.md"]), 1)
        for path in ("AGENTS.md", "REVIEW.md", "Makefile", ".harness/README.md",
                     ".agents/skills/custom/SKILL.md", "internal/example.go"):
            with self.subTest(path=path):
                self.assertEqual(reviews.reviewer_count(["README.md", path]), 2)

    def test_records_bind_sessions_to_commit_and_parent_configuration(self):
        subject = {"base": "b", "head": "h", "tree": "t", "reviewers": 2}
        person = {"session": "parent", "model": "example", "effort": "high"}
        def child(session):
            return dict(person, session=session, verdict="PASS", head="h", tree="t", base="b")
        evidence = {"parent": person, "verifier": child("v"), "reviewers": [child("1"), child("2")]}
        reviews.validate(subject, evidence)
        for field, value in (("session", "1"), ("session", "1 "), ("model", "other"), ("effort", "medium"),
                             ("head", "previous"), ("base", "previous"), ("tree", "other"), ("verdict", "FAIL")):
            with self.subTest(field=field):
                bad = dict(evidence, reviewers=[child("1"), dict(child("2"), **{field: value})])
                with self.assertRaises(ValueError):
                    reviews.validate(subject, bad)
        with self.assertRaises(ValueError):
            reviews.validate(subject, dict(evidence, reviewers=[child("1")]))
        for field in ("effort", "model"):
            with self.subTest(field=field):
                unobserved = {"parent": dict(person, **{field:"unknown"}),
                              "verifier": dict(child("v"), **{field:"unknown"}),
                              "reviewers": [dict(child(k), **{field:"unknown"}) for k in ("1","2")]}
                with self.assertRaises(ValueError):
                    reviews.validate(subject, unobserved)
        unusable = [dict(x, effort="undisclosed-mode") for x in (person, child("v"), child("1"), child("2"))]
        with self.assertRaisesRegex(ValueError, "reasoning effort"):
            reviews.validate(subject, {"parent":unusable[0], "verifier":unusable[1], "reviewers":unusable[2:]})
