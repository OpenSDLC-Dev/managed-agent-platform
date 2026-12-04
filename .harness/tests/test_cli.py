import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[2]
CLI = ROOT / ".harness"
HOSTS = ("claude", "codex", "antigravity")


class EntryPointTests(unittest.TestCase):
    def test_other_clients_can_use_pretool_without_claude_triage(self):
        with tempfile.TemporaryDirectory() as tmp:
            copy = Path(tmp, ".harness")
            shutil.copytree(CLI, copy, ignore=shutil.ignore_patterns("triage.py", "__pycache__"))
            for host in ("codex", "antigravity"):
                with self.subTest(host=host):
                    cmd = [sys.executable, str(copy), "hook", "pre-tool-use", host]
                    result = subprocess.run(cmd, input="{}", text=True, capture_output=True)
                    self.assertEqual(result.returncode, 0, result.stderr)

    def test_installed_project_reports_each_host_from_subdirectory(self):
        for host in HOSTS:
            with self.subTest(host=host):
                command = [sys.executable, str(CLI), "doctor", "check", "--host", host]
                result = subprocess.run(command, cwd=ROOT / "tools", capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn(f"harness-doctor: OK ({ROOT})", result.stdout)

    def test_startup_speaks_each_clients_protocol(self):
        for host in HOSTS:
            with self.subTest(host=host):
                command = [sys.executable, str(CLI), "doctor", "session-start", host]
                result = subprocess.run(command, cwd=ROOT, input="{}", text=True, capture_output=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                receipt = json.loads(result.stdout)
                if host == "antigravity":
                    message = receipt["injectSteps"][0]["systemMessage"]["systemMessage"]
                else:
                    message = receipt["hookSpecificOutput"]["additionalContext"]
                self.assertIn(f"harness-doctor: OK ({ROOT})", message)

    @unittest.skipIf(os.name == "nt", "POSIX fixture for a Windows Store-style empty alias")
    def test_launcher_probes_the_interpreter_without_consuming_hook_input(self):
        with tempfile.TemporaryDirectory() as tmp:
            first = Path(tmp, "python3")
            first.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            first.chmod(0o755)
            Path(tmp, "python").symlink_to(sys.executable)
            env = dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"])
            result = subprocess.run(
                [str(CLI / "launch"), "hook", "pre-tool-use", "codex"],
                cwd=ROOT, env=env, text=True, capture_output=True,
                input=json.dumps({"agent_type": "reviewer", "tool_name": "write_file"}),
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(json.loads(result.stdout)["hookSpecificOutput"]["permissionDecision"], "deny")
