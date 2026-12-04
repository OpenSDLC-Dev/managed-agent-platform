"""Contracts for trusted trigger selection and real command evidence."""

import importlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE if (HERE / "checks.py").exists() else HERE.parent))
checks = importlib.import_module("checks")


def source_root():
    return Path(subprocess.check_output(["git", "rev-parse", "--show-toplevel"], text=True).strip())


class Change:
    base, head, tree = "base", "head", "tree"

    def __init__(self, changed, purpose="commit"):
        self.changed, self.purpose, self.root = tuple(changed), purpose, source_root()
        self.files = {}
        for path in ["Makefile", "REVIEW.md", ".github/scripts/review_checklist_test.py"]:
            self.files[self.base, path] = (self.root / path).read_bytes()
        self.files[self.tree, "REVIEW.md"] = self.files[self.base, "REVIEW.md"]

    def read(self, rev, path):
        try:
            return self.files[rev, path]
        except KeyError:
            raise ValueError(f"git show: fatal: path {path!r} does not exist in {rev!r}")


class Selection(unittest.TestCase):
    def test_bootstrap_frozen_review_and_removed_paths(self):
        change = Change(["internal/api/removed.go", "docs/renamed.md"])
        change.files[change.tree, "REVIEW.md"] = b"# New rules with no checks"
        change.files[change.tree, ".github/scripts/review_checklist_test.py"] = (
            b"raise RuntimeError('working parser executed')"
        )
        selection = checks.plan(change)
        review = {item["id"]: item for item in selection["review"]}
        self.assertEqual(review["R04"]["hits"], ["internal/api/removed.go"])
        self.assertEqual(selection["scope"], "runtime")
        self.assertTrue(
            {"runtime-happy", "runtime-edge-1", "runtime-edge-2"} <= {i["id"] for i in selection["e2e"]}
        )

    def test_proposed_policy_cannot_remove_trusted_command_or_add_exemptions(self):
        change = Change(["NEW.entry"])
        path = ".harness/verify/checks.json"
        rule = {"id": "ci-pins", "when": ["*.entry"]}
        change.files[change.base, path] = json.dumps({"version": 1, "checks": [rule]}).encode()
        change.files[change.tree, path] = b'{"version":1,"checks":[]}'
        self.assertIn("ci-pins", {cmd["id"] for cmd in checks.plan(change)["commands"]})
        change.files[change.tree, path] = b'{"version":1,"checks":[],"allow_skipped":["*"]}'
        with self.assertRaises(ValueError):
            checks.plan(change)

    def test_truthful_missing_baseline_and_full_rung(self):
        change = Change([".harness/doctor.py", "internal/domain/docs_test.go"], "done")
        selection = checks.plan(change)
        self.assertEqual(selection["scope"], "harness")
        self.assertEqual(
            {e["id"] for e in selection["e2e"]}, {"host-claude", "host-codex", "host-antigravity"}
        )
        args = [word for c in selection["commands"] for word in c["argv"]]
        self.assertIn("verify", args)
        self.assertNotIn("test-fast", args)
        del change.files[change.base, "REVIEW.md"]
        with self.assertRaises(ValueError):
            checks.plan(change)

    def test_working_policy_cannot_exempt_tests_or_alias_required_proof(self):
        change = Change(["NEW.entry"])
        source = (
            HERE / "checks.json"
            if (HERE / "checks.json").is_file()
            else HERE.parent / "verify/checks.json"
        )
        baseline = json.loads(source.read_bytes())
        proposed = json.loads(source.read_bytes())
        proposed["exclusions"][0]["tests"].append("TestOther")
        change.files[change.tree, checks.POLICY] = json.dumps(proposed).encode()
        self.assertEqual(checks.plan(change)["exclusions"], [])
        change.files[change.base, checks.POLICY] = json.dumps(baseline).encode()
        self.assertEqual(checks.plan(change)["exclusions"], baseline["exclusions"])
        proposed["checks"].append({"id": "runtime-happy", "when": ["*.entry"], "check": "other"})
        change.files[change.tree, checks.POLICY] = json.dumps(proposed).encode()
        with self.assertRaises(ValueError):
            checks.plan(change)

    def test_policy_integrity_and_proposed_obligations(self):
        change = Change(["a.file"])
        trusted = {
            "version": 1,
            "checks": [{"id": "docs-flow", "when": ["*.file"], "check": "old flow"}],
        }
        proposed = {
            "version": 1,
            "checks": [{"id": "docs-flow", "when": ["*.file"], "check": "new flow"}],
        }
        change.files[change.base, checks.POLICY] = json.dumps(trusted).encode()
        change.files[change.tree, checks.POLICY] = json.dumps(proposed).encode()
        self.assertEqual(
            {item["check"] for item in checks.plan(change)["review"]}, {"old flow", "new flow"}
        )
        original = change.read

        def corrupt(rev, path):
            if rev == change.base and path == checks.POLICY:
                raise ValueError("git show: unreadable object")
            return original(rev, path)

        change.read = corrupt
        with self.assertRaisesRegex(ValueError, "unreadable object"):
            checks.plan(change)


class Execution(unittest.TestCase):
    def run_commands(self, *commands):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            policy = (
                HERE / "checks.json"
                if (HERE / "checks.json").is_file()
                else HERE.parent / "verify/checks.json"
            )
            exclusions = json.loads(policy.read_bytes())["exclusions"]
            results = checks.execute(
                {"commands": list(commands), "exclusions": exclusions}, root, root / "proof"
            )
            return [(r, (root / "proof" / r["log"]).read_text()) for r in results]

    def test_real_exit_and_redaction(self):
        with patch.dict(os.environ, {"HARNESS_API_TOKEN": "distinct-secret-0123456"}):
            cmd = {
                "id": "bad",
                "argv": [
                    sys.executable,
                    "-c",
                    "import os,sys; print(os.environ['HARNESS_API_TOKEN']); print('Authorization: Bearer example-123456789'); sys.exit(7)",
                ],
            }
            ((result, log),) = self.run_commands(cmd)
        self.assertFalse(result["passed"])
        self.assertIn("7", result["reason"])
        self.assertNotIn("distinct-secret", log + str(result))
        self.assertNotIn("example-123456789", log)
        self.assertIn("[REDACTED]", log)

    def test_go_events_required_skip_and_opt_in_identity(self):
        mod = "github.com/OpenSDLC-Dev/managed-agent-platform/"
        pkg = mod + "internal/mcp"

        def command(id_, name, reason):
            events = [
                {
                    "Action": "output",
                    "Package": pkg,
                    "Test": name,
                    "Output": "    live_test.go:20: " + reason + "\n",
                },
                {"Action": "skip", "Package": pkg, "Test": name},
                {"Action": "pass", "Package": pkg, "Test": "TestOffline"},
                {"Action": "pass", "Package": pkg},
            ]
            return {
                "id": id_,
                "go_json": True,
                "argv": [
                    sys.executable,
                    "-c",
                    "import sys;sys.stdout.write("
                    + repr("\n".join(json.dumps(e) for e in events))
                    + ")",
                ],
            }

        reason = "RUN_LIVE_MCP_TESTS is not set: skipping the live MCP tier (no third-party server is dialled)"
        (allowed, _), (unexpected, _), (changed, _) = self.run_commands(
            command("allowed", "TestLiveServerListsItsTools", reason),
            command("unknown", "TestOther", reason),
            command("changed", "TestLiveServerListsItsTools", "no bash"),
        )
        self.assertTrue(allowed["passed"], allowed)
        self.assertEqual(allowed["counts"], {"passed": 1, "failed": 0, "skipped": 0})
        self.assertEqual(len(allowed["excluded"]), 1)
        for r in [unexpected, changed]:
            self.assertFalse(r["passed"])
            self.assertEqual(r["counts"]["skipped"], 1)

    def test_redaction_multi_line_sensitive_output_is_idempotent(self):
        values = [
            "PRIVATE_KEY=opaque-secret",
            'API_KEY="opaque-secret"',
            "password: opaque-secret",
            "Authorization: Basic opaque-secret",
            "https://username:opaque-secret@server/",
            "-----BEGIN PRIVATE KEY-----\nopaque-secret\n-----END PRIVATE KEY-----",
        ]
        for value in values:
            with self.subTest(value=value):
                clean = checks.redact(value)
                self.assertNotIn("opaque-secret", clean)
                self.assertEqual(checks.redact(clean), clean)
        self.assertEqual(checks.redact("TestReadOnly works"), "TestReadOnly works")

    def test_go_skip_reason_split_across_output_events(self):
        policy = HERE.parent / "verify/checks.json"
        exclusions = json.loads(policy.read_bytes())["exclusions"]
        package = checks.GO_MODULE + "internal/memsync"
        case = {"Package": package, "Test": "TestRemoveCommandsUnderBash"}
        lines = ["    shell_test.go:283: an `rmdir -p --ignore-fail-on-non-empty` that prunes "
                 "is unavailable (exit status 1: rmdir: illegal option -- -\n",
                 "        usage: rmdir [-pv] directory ...); these commands need GNU coreutils "
                 "and findutils, or an implementation carrying the same flags\n",
                 "--- SKIP: TestRemoveCommandsUnderBash (0.01s)\n"]
        for platform, required_skips in (("darwin", 0), ("linux", 1)):
            counts = checks._Counts({}, exclusions)
            with self.subTest(platform=platform), patch.object(sys, "platform", platform):
                for line in lines:
                    counts.go({**case, "Action": "output", "Output": line})
                counts.go({**case, "Action": "skip"})
                self.assertEqual(counts.n["skipped"], required_skips)
                if counts.excluded:
                    self.assertIn("usage: rmdir", counts.excluded[0]["reason"])
    def test_no_inherited_filter_or_paid_tier(self):
        chosen = {
            "GIT_DIR": "external",
            "GIT_INDEX_FILE": "another-index",
            "GOFLAGS": "-short",
            "RUN_LIVE_MCP_TESTS": "1",
            "RUN_EVALS": "1",
            "MAKEFLAGS": "-n",
        }
        with patch.dict(os.environ, chosen):
            env = checks.environment()
        for name in chosen:
            self.assertNotIn(name, env)
        self.assertEqual(env["GOWORK"], "off")

    def test_summary_attributes_broken_or_absent_dependencies(self):
        pkg = checks.GO_MODULE + "internal/executor"
        test = "TestTheInstallReadsItsCredentialsFromTheScratchHome"
        output = [
            {
                "Action": "output",
                "Package": pkg,
                "Test": test,
                "Output": "  packages_credentials_test.go:545: no bash: missing from PATH",
            },
            {"Action": "skip", "Package": pkg, "Test": test},
            {"Action": "pass", "Package": pkg},
        ]
        result, log = self.run_commands(
            {
                "id": "dependency",
                "go_json": True,
                "argv": [
                    sys.executable,
                    "-c",
                    "print(" + repr("\n".join(json.dumps(e) for e in output)) + ")",
                ],
            }
        )[0]
        self.assertFalse(result["passed"])
        self.assertIn("no bash", result["reason"])
        self.assertIn("exit 0", log)
        self.assertEqual(result["excluded"], [])

    def test_go_failures_follow_leaves_or_an_unidentified_package(self):
        package = "example.invalid/contract"
        events = [
            {"Action": "fail", "Package": package, "Test": name}
            for name in ["TestStore/remove/nested", "TestStore/remove", "TestStore/read", "TestStore"]
        ]
        events.extend({"Action": "fail", "Package": p} for p in (package, "example.invalid/build"))
        run = {
            "id": "full",
            "argv": [
                sys.executable,
                "-c",
                "print(" + repr("\n".join(json.dumps(e) for e in events)) + ")",
            ],
        }
        result, _ = self.run_commands(run)[0]
        self.assertEqual(
            set(result["failure_ids"]),
            {
                "go:example.invalid/contract/TestStore/remove/nested",
                "go:example.invalid/contract/TestStore/read",
                "go-package:example.invalid/build",
            },
        )
        self.assertEqual(result["counts"]["failed"], 3)

    def test_unittest_verbose_and_compact_attribute_the_same_subtest(self):
        suite = """
import unittest
class Choice(unittest.TestCase):
    def test_cases(self):
        for name in ("red", "green"):
            with self.subTest(color=name):
                self.assertEqual(name, "green")
    def test_broken(self): raise ValueError("fixture issue")
unittest.main()
"""
        for extra in ([], ["-v"]):
            result, _ = self.run_commands(
                {"id": "tests", "argv": [sys.executable, "-c", suite, *extra]}
            )[0]
            self.assertEqual(
                set(result["failure_ids"]),
                {
                    "python:__main__.Choice.test_cases (color='red')",
                    "python:__main__.Choice.test_broken",
                },
            )
            self.assertEqual(result["counts"]["failed"], 2)

    def test_go_evidence_missing_and_unittest_skip(self):
        cmds = [
            {"id": "empty", "go_json": True, "argv": [sys.executable, "-c", "print('ok')"]},
            {
                "id": "python",
                "argv": [
                    sys.executable,
                    "-c",
                    "import unittest;Case=type('Case',(unittest.TestCase,),{'test_x':unittest.skip('requires toy')(lambda self:None)});unittest.main()",
                ],
            },
        ]
        (empty, _), (py, _) = self.run_commands(*cmds)
        for r in (empty, py):
            self.assertFalse(r["passed"])
        self.assertEqual(py["counts"]["skipped"], 1)


if __name__ == "__main__":
    unittest.main()
