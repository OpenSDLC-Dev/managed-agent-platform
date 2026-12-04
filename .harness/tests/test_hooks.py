import contextlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import hook
import legacy_stamp


class HostContracts(unittest.TestCase):
    def test_native_inputs(self):
        root = Path.cwd()
        for host, payload, expected in [
            ("claude", {"cwd": str(root), "tool_name": "Bash", "tool_input": {"command": "git status"}}, root),
            ("codex", {"cwd": str(root), "tool_name": "Bash", "tool_input": {"cmd": "git status"}}, None),
            ("codex", {"cwd": str(root), "tool_name": "exec_command", "tool_input": {"cmd": "git status", "workdir": "one"}}, root / "one"),
            ("antigravity", {"cwd": str(root), "toolCall": {"name": "run_command", "args": {"CommandLine": "git status", "Cwd": "two"}}}, root),
        ]:
            with self.subTest(host=host):
                event = hook.native_event(host, payload)
                self.assertEqual(event.cwd, expected)
                self.assertEqual(event.command, "git status")
        self.assertEqual(hook.deny("antigravity", "missing")["decision"], "deny")
        for host in ("claude", "codex"):
            self.assertEqual(hook.deny(host, "missing")["hookSpecificOutput"]["permissionDecision"], "deny")

    def test_role_restrictions(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / ".harness").mkdir()
            agents = [{"name": "custom-reader", "codexEvidenceOnly": True}, {"name": "verifier"}]
            (root / ".harness/manifest.json").write_text(json.dumps({"agents": agents}))
            (root / ".codex/agents").mkdir(parents=True)
            (root / ".codex/agents/orphan.toml").touch()
            for role in ("issue-triage", "reviewer", "custom-reader", "orphan"):
                for name in ("Bash", "apply_patch", "spawn_agent", "mcp__service__update", "view_image"):
                    event = hook.native_event("codex", {"tool_name": name, "agent_type": role, "tool_input": "text"})
                    self.assertEqual(bool(hook.role_denial("codex", event, root)), name != "view_image")
            for role in ("independent", "verifier"):
                event = hook.native_event("codex", {"tool_name": "Bash", "agent_type": role})
                self.assertIsNone(hook.role_denial("codex", event, root))

    def test_stamp_and_compound_gate(self):
        with tempfile.TemporaryDirectory() as temp, mock.patch.dict(os.environ, {"VERIFY_GATE_MODE": "enforce"}):
            root = Path(temp)
            subprocess.run(["git", "init", "-q", str(root)], check=True)
            stamp = legacy_stamp.write(root, "unit")
            self.assertIn(legacy_stamp.fingerprint(root), stamp.read_text())
            (root / "test").write_text("unverified")
            base = {"tool_name": "Bash", "cwd": str(root), "session_id": "test"}
            def decision(command):
                return hook.legacy_pre_tool("claude", hook.native_event("claude", {
                    **base, "tool_input": {"command": command}}), root)
            call = "git commit -m first --trailer 'Verified-By: test'; git commit -m second"
            self.assertIn("block 1/2", decision(call))
            self.assertIn("block 2/2", decision(call))
            with contextlib.redirect_stderr(io.StringIO()) as diagnostic:
                self.assertIsNone(decision(call))
                self.assertIn("escape valve", diagnostic.getvalue())
            self.assertIn("block 1/2", decision(call))

    def test_relative_counter_uses_commit_worktree_root(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            subprocess.run(["git", "init", "-q", str(root)], check=True)
            sub = root / "sub"
            sub.mkdir()
            with mock.patch.dict(os.environ, {"VERIFY_GATE_STATE_FILE": ".fixture-counter"}):
                reason, _ = legacy_stamp.check(sub, "fixture", False, "known", "enforce")
            self.assertIn("block 1/2", reason)
            self.assertEqual((root / ".fixture-counter").read_text(), "1\n")
            self.assertFalse((sub / ".fixture-counter").exists())
