#!/usr/bin/env python3
"""Exercise the shipped verification CLI and native commit gate against a real Git index."""
import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]


class CommitProofContract(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.env = dict(os.environ, VERIFY_GATE_MODE="enforce", GIT_CONFIG_NOSYSTEM="1",
                        GIT_CONFIG_GLOBAL=os.devnull)
        self.call(["git", "init", "-q"])
        self.call(["git", "config", "user.name", "Fixture"])
        self.call(["git", "config", "user.email", "fixture@example.invalid"])
        shutil.copytree(ROOT / ".harness", self.root / ".harness",
                        ignore=shutil.ignore_patterns("__pycache__", "tests"))
        for name in (".github/scripts/review_checklist_test.py", "REVIEW.md",
                     "tools/triagecheck/schema.json", "docs/REFERENCE_PROJECTS.md"):
            target = self.root / name
            target.parent.mkdir(exist_ok=True, parents=True)
            shutil.copy2(ROOT / name, target)
        self.put("AGENTS.md", "Maintain via python3 .harness doctor check and sync.\n")
        self.put(".gitignore", "/.verify/\n__pycache__/\n")
        self.put("go.mod", "module fixture.example/test\n\ngo 1.23\n")
        self.put("sample_test.go", 'package sample\nimport ("os"; "testing")\n'
                 'func TestStagedText(t *testing.T) { b,e := os.ReadFile("sample.txt"); '
                 'if e != nil || string(b) != "staged" { t.Fatalf("unexpected value %q", b) } }\n')
        self.put("sample.txt", "base")
        self.put("Makefile", ".PHONY: build crossbuild vet fmt-check test-fast verify\n"
                 "build crossbuild vet fmt-check:\n\tgo vet ./...\n"
                 "test-fast verify:\n\tgo test $(HARNESS_GO_TEST_FLAGS) -count=1 ./...\n")
        self.cli("doctor", "sync")
        self.call(["git", "add", "-A"])
        self.call(["git", "commit", "-qm", "fixture"])
        self.call(["git", "update-ref", "refs/remotes/origin/main", "HEAD"])
        self.session = "claude:fixture"
        start = self.cli("doctor", "session-start", "claude", data={"session_id": "fixture"})
        self.assertIn(self.session, start)
        self.assertIn("harness-doctor: OK", start)

    def put(self, name, value):
        (self.root / name).write_text(value, encoding="utf-8")

    def call(self, argv, data=None, expected=0):
        result = subprocess.run(argv, cwd=self.root, env=self.env, capture_output=True, text=True,
                                input=json.dumps(data) if data is not None else "")
        self.assertEqual(result.returncode, expected, result.stdout + result.stderr)
        return result.stdout.strip()

    def cli(self, *args, data=None, expected=0):
        return self.call([sys.executable, ".harness", *args], data, expected)

    def pre(self, command):
        output = self.cli("hook", "pre-tool-use", "claude", data={
            "session_id": "fixture", "tool_name": "Bash", "cwd": str(self.root),
            "tool_input": {"command": command}})
        return json.loads(output)["hookSpecificOutput"]["permissionDecision"] if output else "allow"

    def verify(self, action, *args, expected=0):
        return self.cli("verify", action, "--for", "commit", "--session", self.session,
                        *args, expected=expected)

    def test_proof_is_issued_for_the_index_and_enforced_by_the_native_gate(self):
        self.put("sample.txt", "staged")
        self.call(["git", "add", "sample.txt"])
        self.put("sample.txt", "unstaged")
        self.assertEqual(self.pre("git status"), "allow")
        command = "git -C " + shlex.quote(str(self.root)) + " commit -m change"
        for _ in range(3):
            self.assertEqual(self.pre(command + ' -m "Verified-by: none"'), "deny")
        probe = {"project-entry": {"argv": [sys.executable, "-c", "print(open('sample.txt').read())"],
                                  "expect": "staged", "note": "Checked the staged text."}}
        self.put(".verify/probes.json", json.dumps(probe))
        self.verify("run", "--probes", ".verify/probes.json")
        self.verify("stamp")
        trailer = self.verify("status").splitlines()[-1]
        self.assertTrue(trailer.startswith("Verified-by: "))
        self.assertEqual(self.pre(command), "deny")
        self.assertEqual(self.pre(command + " -m " + shlex.quote(trailer)), "allow")
        self.put(".verify/message", "change\n\n" + trailer + "\n")
        self.assertEqual(self.pre("git commit -F .verify/message"), "allow")
        self.call(["git", "commit", "-q", "-F", ".verify/message"])
        self.assertEqual(self.call(["git", "show", "HEAD:sample.txt"]), "staged")
        self.assertEqual(self.call(["git", "log", "-1", "--format=%B"]).splitlines()[-1], trailer)
        self.verify("status", expected=1)
        self.assertEqual(self.pre(command + " -m " + shlex.quote(trailer)), "deny")


if __name__ == "__main__":
    unittest.main(verbosity=2)
