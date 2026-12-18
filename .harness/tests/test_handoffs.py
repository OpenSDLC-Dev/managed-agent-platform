"""Delivery handoffs through native Stop events, with real Git snapshots and check logs."""
import contextlib
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

from test_snapshots import repository
import gates
import verification as v


class Handoffs(unittest.TestCase):
    def setUp(self):
        tmp = self.enterContext(tempfile.TemporaryDirectory())
        self.root = repository(Path(tmp, "repo"))
        self.enterContext(patch.dict(os.environ, {"VERIFY_GATE_MODE": "enforce"}))
        self.check = {"id": "fixture", "argv": [sys.executable, "-c", "raise SystemExit('missing cluster')"]}
        plan = {"scope": "project", "commands": [self.check], "review": [], "e2e": []}
        self.enterContext(patch.object(v.checks, "plan", return_value=plan))
        self.session = "codex:owner"
        self.base = self.root / ".verify"
        self.handoff = self.base / "NEEDS-HUMAN.md"
        self.history = self.base / (v._prefix(self.session, "done") + "-failures.json")
        gates.start("codex", {"session_id": "owner"}, self.root)
        tool = {"tool_name": "apply_patch", "tool_input": {"input": "*** Update File: a.txt"}}
        self.hook("pre-tool-use", **tool)
        (self.root / "a.txt").write_text("changed")
        self.hook("post-tool-use", **tool)

    def hook(self, event="stop", **kwargs):
        payload = {"session_id": "owner", "cwd": str(self.root), **kwargs}
        with contextlib.redirect_stdout(io.StringIO()) as out:
            self.assertEqual(gates.main(event, "codex", payload, self.root), 0)
        return json.loads(out.getvalue() or "{}")

    def attempt(self):
        receipt = v.run(self.root, "done", self.session, "Exercise handoff")
        self.assertEqual(receipt["verdict"], "FAIL")
        return receipt

    def assert_blocked(self):
        result = v.status(self.root, "done", self.session)
        self.assertEqual(result["verdict"], "BLOCKED")
        self.assertEqual(result["trailer"], "")
        self.assertEqual(self.hook(), {})
        with self.assertRaisesRegex(ValueError, "passing checks"):
            v.stamp(self.root, "done", self.session)
        denied = self.hook("pre-tool-use", tool_name="exec_command",
                           tool_input={"cmd": "git commit -m example", "workdir": str(self.root)})
        self.assertEqual(denied["hookSpecificOutput"]["permissionDecision"], "deny")
        return result

    def test_three_stops_convert_one_failed_run_without_consuming_repair_attempts(self):
        failed = self.attempt()
        history = self.history.read_bytes()
        for count in (1, 2):
            decision = self.hook()
            self.assertEqual(decision["decision"], "block")
            self.assertIn(f"Stop {count}/3", decision["reason"])
            self.assertIn("结束验证", decision["reason"])
            self.assertFalse(self.handoff.exists())
            with self.assertRaises(v.FailedRun):
                v.status(self.root, "done", self.session)
        self.assertEqual(self.hook(), {})
        receipt = self.assert_blocked()
        self.assertEqual(receipt["run"], failed["run"])
        self.assertEqual(self.history.read_bytes(), history)
        self.assertIn("Three consecutive Stop", self.handoff.read_text())
        self.assertIn(failed["directory"] + "/fixture.log", self.handoff.read_text())
        self.handoff.write_text("altered")
        self.assertIn("handoff", self.hook()["reason"])

    def test_expired_failure_cannot_count_or_finish_an_automatic_handoff(self):
        failed = self.attempt()
        self.assertIn("1/3", self.hook()["reason"])
        self.assertIn("2/3", self.hook()["reason"])
        with (patch.dict(os.environ, {"VERIFY_STAMP_MAX_AGE": "3600"}),
              patch.object(v.time, "time", return_value=failed["time"] + 4000)):
            for _ in range(3):
                self.assertIn("expired", self.hook().get("reason", ""))
            with self.assertRaisesRegex(ValueError, "expired"):
                v.block(self.root, self.session, failed_run=failed["run"])
        self.assertFalse(self.handoff.exists())
        self.assertIn("1/3", self.hook()["reason"])

    def test_stale_or_modified_evidence_interrupts_the_streak(self):
        failed = self.attempt()
        self.assertIn("1/3", self.hook()["reason"])
        self.assertIn("2/3", self.hook()["reason"])
        log = self.base / failed["directory"] / "fixture.log"
        original = log.read_bytes()
        log.write_bytes(b"changed")
        for _ in range(3):
            self.assertIn("artifact", self.hook()["reason"])
        with self.assertRaisesRegex(ValueError, "artifact"):
            v.block(self.root, self.session, reason="No cluster")
        log.write_bytes(original)
        self.assertIn("1/3", self.hook()["reason"])
        (self.root / "a.txt").write_text("new work")
        for _ in range(3):
            self.assertIn("target changed", self.hook()["reason"])
        self.assertFalse(self.handoff.exists())

    def test_new_run_or_another_session_cannot_complete_a_streak(self):
        first = self.attempt()
        self.assertIn("1/3", self.hook()["reason"])
        gates.start("codex", {"session_id": "peer"}, self.root)
        self.assertEqual(self.hook(session_id="peer"), {})
        self.assertIn("2/3", self.hook()["reason"])
        self.attempt()
        with self.assertRaisesRegex(ValueError, "superseded"):
            v.block(self.root, self.session, failed_run=first["run"])
        self.assertIn("1/3", self.hook()["reason"])
        self.assertFalse(self.handoff.exists())

    def test_user_decision_reuses_a_failure_and_preserves_its_log(self):
        failed = self.attempt()
        history = self.history.read_bytes()
        with patch.object(v.checks, "execute", side_effect=AssertionError("unexpected rerun")):
            v.block(self.root, self.session, reason="Kubernetes is unavailable")
        result = self.assert_blocked()
        self.assertEqual(result["run"], failed["run"])
        self.assertEqual(self.history.read_bytes(), history)
        self.assertIn("Kubernetes is unavailable", self.handoff.read_text())
        self.assertIn("fixture.log", self.handoff.read_text())
        (self.root / "a.txt").write_text("later edit")
        self.assertIn("target changed", self.hook()["reason"])

    def test_preflight_requires_explicit_user_choice_and_redacts_the_reason(self):
        def cli(*args):
            with (contextlib.chdir(self.root), contextlib.redirect_stdout(io.StringIO()) as out,
                  contextlib.redirect_stderr(io.StringIO()) as err):
                self.assertEqual(v.main(["block", "--session", self.session, *args]), 1)
            return out.getvalue() + err.getvalue()

        self.assertIn("--user-confirmed", cli("--reason", "missing cluster"))
        self.assertIn("--for done", cli("--user-confirmed", "--for", "commit", "--reason", "missing cluster"))
        self.assertIn("environment reason", cli("--user-confirmed"))
        self.assertFalse(self.handoff.exists())
        with patch.dict(os.environ, {"FIXTURE_SECRET": "sensitive-example"}):
            result = cli("--user-confirmed", "--reason", "No Docker network sensitive-example")
        self.assertIn("VERDICT: BLOCKED", result)
        self.assertNotIn("sensitive-example", self.handoff.read_text())
        self.assertIn("No checks ran", self.handoff.read_text())
        self.assertFalse(self.history.exists())
        self.assert_blocked()

    def test_no_handoff_while_running_and_pending_shell_breaks_the_streak(self):
        execute = v.checks.execute

        def during_run(*args):
            with self.assertRaisesRegex(ValueError, "still running"):
                v.block(self.root, self.session, reason="No cluster")
            for _ in range(3):
                self.assertIn("still running", self.hook()["reason"])
            return execute(*args)

        with patch.object(v.checks, "execute", side_effect=during_run):
            self.attempt()
        self.assertIn("1/3", self.hook()["reason"])
        self.assertIn("2/3", self.hook()["reason"])
        tool = {"tool_name": "exec_command", "tool_use_id": "call", "tool_input": {"cmd": "python3 task.py"}}
        self.hook("pre-tool-use", **tool)
        self.assertIn("write_stdin", self.hook()["reason"])
        self.hook("post-tool-use", **tool)
        self.assertIn("1/3", self.hook()["reason"])
        self.assertFalse(self.handoff.exists())

    def test_preflight_on_new_tree_does_not_relabel_previous_failure(self):
        earlier = self.attempt()
        (self.root / "a.txt").write_text("new work")
        result = v.block(self.root, self.session, reason="No cluster")
        self.assertNotEqual(result["run"], earlier["run"])
        self.assertNotEqual(result["fingerprint"], earlier["fingerprint"])
        previous = self.base / earlier["directory"] / "evidence.md"
        self.assertIn("VERDICT: FAIL", previous.read_text())
        self.assertIn("No checks ran", self.handoff.read_text())
        self.assert_blocked()

    def test_missing_shell_callback_after_block_preserves_failure_evidence(self):
        failed = self.attempt()
        self.hook("pre-tool-use", tool_name="Bash", tool_use_id="orphan",
                  tool_input={"command": "python3 task.py"})
        v.block(self.root, self.session, reason="Missing cluster")
        original = self.handoff.read_bytes()
        reason = self.hook()["reason"]
        code = reason.split("--confirm-no-process ")[1]
        with patch.dict(os.environ, {"CODEX_THREAD_ID": "owner"}):
            gates.resolve_shell(self.root, self.session, code)
        self.assertEqual(self.assert_blocked()["run"], failed["run"])
        self.assertEqual(self.handoff.read_bytes(), original)
        (self.root / "a.txt").write_text("changed after recovery")
        self.assertIn("target changed", self.hook()["reason"])

    def test_passing_checks_without_stamp_are_not_a_failure(self):
        self.check["argv"] = [sys.executable, "-c", "print('OK')"]
        self.assertEqual(v.run(self.root, "done", self.session, "Successful check")["verdict"], "UNSTAMPED")
        for _ in range(3):
            self.assertIn("passing verification stamp", self.hook()["reason"])
        with self.assertRaisesRegex(ValueError, "passing verification stamp"):
            v.block(self.root, self.session, reason="No Docker")
        self.assertFalse(self.handoff.exists())
