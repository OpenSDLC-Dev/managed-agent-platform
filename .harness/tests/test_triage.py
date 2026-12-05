import contextlib
import io
import json
from pathlib import Path
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import triage


class StructuredReaderTests(unittest.TestCase):
    def test_git_and_gh_arguments(self):
        self.assertEqual(triage.reader_args(["issue-list", "--label", "area/store", "--state", "open"]),
                         ["gh", "issue", "list", "--state", "open", "--label", "area/store"])
        argv = triage.reader_args(["git-show", "--stat", "HEAD", "--", "Makefile"])
        self.assertIn("format.pretty=medium", argv)
        self.assertEqual(argv[-7:], ["show", "--no-ext-diff", "--no-textconv", "--stat", "HEAD", "--", "Makefile"])

    def test_guard_binds_reader_and_payload(self):
        root = Path(triage.__file__).resolve().parent.parent
        cmd = ".harness/launch hook triage-read git-log -n 2"
        payload = lambda text: io.StringIO(json.dumps({"tool_input": {"command": text}}))
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(triage.guard(payload(cmd), root), 0)
            self.assertEqual(triage.guard(payload(cmd), root / ".harness"), 2)
            self.assertEqual(triage.guard(payload(cmd + "\n"), root), 2)
            self.assertEqual(triage.guard(payload(cmd + " --unsupported"), root), 2)
