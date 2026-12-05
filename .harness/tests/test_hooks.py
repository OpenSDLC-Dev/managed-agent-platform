import json
from pathlib import Path
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import hook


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
