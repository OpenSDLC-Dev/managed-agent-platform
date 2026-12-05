"""A repair history follows one failing test across exact-tree runs."""

import re
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from test_snapshots import repository
import verification


class RepairHistoryTests(unittest.TestCase):
    def test_distinct_failed_tests_and_clickable_handoffs(self):
        fixture = """
from pathlib import Path
import unittest
class Colors(unittest.TestCase):
    def outcome(self, color):
        if Path('a.txt').read_text().split()[0] == color:
            self.fail("needs " + color)
    def test_red(self): self.outcome("red")
    def test_green(self): self.outcome("green")
    def test_blue(self): self.outcome("blue")
unittest.main()
"""
        plan = {
            "scope": "project",
            "commands": [{"id": "full", "argv": [sys.executable, "suite.py"]}],
            "review": [],
            "e2e": [],
        }
        with (
            tempfile.TemporaryDirectory() as tmp,
            patch.object(verification.checks, "plan", return_value=plan),
        ):
            root = repository(Path(tmp) / "repo")
            (root / "suite.py").write_text(fixture)

            def attempt(color, note):
                (root / "a.txt").write_text(color)
                return verification.run(
                    root, "done", "example", "Test exact failure identity", note=note
                )

            for color in ("red", "green", "blue"):
                self.assertEqual(attempt(color, "fix " + color)["verdict"], "FAIL")
            self.assertFalse((root / ".verify/NEEDS-HUMAN.md").exists())
            # A repeated failed attempt on the same content/hypothesis does not add a round.
            self.assertEqual(attempt("red 1", "repair one")["verdict"], "FAIL")
            self.assertEqual(attempt("red 1", "repair one")["verdict"], "FAIL")
            self.assertEqual(attempt("red 2", "repair two")["verdict"], "FAIL")
            blocked = attempt("red 3", "repair three")
            self.assertEqual(blocked["verdict"], "BLOCKED")
            self.assertEqual(verification.status(root, "done", "example")["verdict"], "BLOCKED")
            base = root / ".verify"
            for note in ("one", "two", "three"):
                peer = verification.run(root, "done", "peer", "Independent repair", note=note)
            self.assertEqual(peer["verdict"], "BLOCKED")
            for session in ("example", "peer", "example"):
                verification.status(root, "done", session)
                self.assertIn(f"Session {session}\n", (base / "NEEDS-HUMAN.md").read_text())
            for doc in (base / "NEEDS-HUMAN.md", base / blocked["directory"] / "NEEDS-HUMAN.md"):
                markdown = doc.read_text()
                self.assertIn("Colors.test_red", markdown)
                links = re.findall(r"\[output\]\(([^)]+)\)", markdown)
                self.assertEqual(len(links), 3)
                self.assertEqual(len(set(links)), 3)
                for link in links:
                    self.assertFalse(Path(link).is_absolute())
                    self.assertIn("needs red", (doc.parent / link).read_text())
            earlier = base / next(iter(blocked["blocker_artifacts"]))
            saved = earlier.read_bytes()
            earlier.write_text("altered earlier evidence")
            with self.assertRaisesRegex(ValueError, "handoff log"):
                verification.status(root, "done", "example")
            earlier.write_bytes(saved)
            # Each distinct publication of the handoff is sealed.
            (base / "NEEDS-HUMAN.md").write_text("edited")
            with self.assertRaisesRegex(ValueError, "handoff"):
                verification.status(root, "done", "example")
