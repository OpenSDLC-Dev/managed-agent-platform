import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

from project_policy import check_migrations, check_plans, check_references


class ProjectPolicyTest(unittest.TestCase):
    def test_compatibility_evidence_must_resolve_to_a_current_source(self):
        guide = "docs/DIVERGENCES.md"
        register = self.root / guide
        register.parent.mkdir()
        contract = self.root / "contract.go"
        contract.touch()
        register.write_text("Reads the user's AGENTS.md. [Source](../contract.go)\n")
        self.assertEqual(check_references(self.root, [guide]), [])
        for citation in ("AGENTS.md principle #4", "design principle 5",
                         'docs/ARCHITECTURE.md § "Outcome grading"'):
            with self.subTest(citation=citation):
                register.write_text("Evidence\n" + citation)
                self.assertTrue(any(guide + ":2" in e for e in check_references(self.root, [guide])))
        register.write_text("[Source](../missing_contract.go)\n")
        self.assertIn("missing_contract.go", check_references(self.root, [guide])[0])

    def test_source_links_follow_renames_and_accept_directories(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            guide = root / 'docs' / 'ARCHITECTURE.md'
            guide.parent.mkdir()
            src = root / 'internal' / 'domain'
            src.mkdir(parents=True)
            contract = src / 'id_test.go'
            contract.touch()
            guide.write_text('[IDs](../internal/domain/id_test.go) · [Domain](../internal/domain/)\n')
            self.assertEqual(check_references(root, ['docs/ARCHITECTURE.md']), [])
            contract.rename(src / 'wire_test.go')
            self.assertIn('id_test.go', check_references(root, ['docs/ARCHITECTURE.md'])[0])

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.migrations = self.root / "internal/store/migrations"
        self.migrations.mkdir(parents=True)
        self.old = self.migrations / "0002_initial.sql"
        self.old.write_text("SELECT 1;\n")
        self.git("init", "-q")
        self.git("add", ".")
        self.git("-c", "user.name=Test", "-c", "user.email=test@localhost",
                 "-c", "commit.gpgSign=false", "commit", "-qm", "fixture")

    def git(self, *args):
        subprocess.run(["git", *args], cwd=self.root, check=True, capture_output=True)

    def test_hygiene_command_rejects_empty_tests_including_baseline_updates(self):
        script = Path(".github/scripts/test_hygiene_test.py")
        (self.root / script).parent.mkdir(parents=True)
        shutil.copyfile(Path(__file__).resolve().with_name(script.name), self.root / script)
        baseline = (self.root / script).with_name("test_hygiene_baseline.json")
        baseline.write_text("{}\n")
        test = self.root / "internal/example_test.go"
        header = 'package example\nimport "testing"\nfunc TestSize(t *testing.T) {'
        test.write_text(header + ' /* TODO */ }\n')
        env = {**os.environ, "TEST_HYGIENE_MODE": "enforce"}
        command = [sys.executable, str(script)]
        for flags in ([], ["--write-baseline"]):
            result = subprocess.run(command + flags, cwd=self.root, env=env, capture_output=True, text=True)
            self.assertEqual(result.returncode, 1, result.stdout)
            self.assertIn("TestSize has no executable statements", result.stderr)
            self.assertEqual(baseline.read_text(), "{}\n")
        test.write_text(header + ' if len("abc") != 3 { t.Fatal("size") } }\n')
        subprocess.run(command, cwd=self.root, env=env, capture_output=True, check=True)

    def test_ci_and_review_match_governance_changes(self):
        source = Path(__file__).resolve().parents[2]
        script = Path(".github/scripts/review_checklist_test.py")
        (self.root/script).parent.mkdir(parents=True)
        shutil.copyfile(source/script, self.root/script)
        shutil.copyfile(source/"REVIEW.md", self.root/"REVIEW.md")
        self.git("config", "user.name", "Fixture")
        self.git("config", "user.email", "test@localhost")
        self.git("config", "commit.gpgSign", "false")
        self.git("add", ".")
        self.git("commit", "-qm", "trusted checklist")
        for name, expected in (("tools/testimports/main.go", True), ("tools/testimports/packages.txt", True),
                               (".github/scripts/project_policy.py", True), (".github/scripts/project_policy_test.py", True),
                               (".github/scripts/test_hygiene_test.py", True), (".github/scripts/verify_commit_gate_test.py", True),
                               ("internal/domain/dependencies_test.go", True), ("tools/changelog/changelog.go", True),
                               ("tools/changelog/main.go", True),
                               ("tools/revieweval/eval_test.go", True), (".coderabbit.yaml", True),
                               ("tools/example.go", False)):
            with self.subTest(name=name):
                target = self.root/name
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_text("fixture\n")
                self.git("add", name)
                self.git("commit", "-qm", "change one file")
                cmd = [sys.executable, str(script), "--diff", "HEAD~1"]
                hits = subprocess.check_output([*cmd, "--gate-files"], cwd=self.root, text=True).splitlines()
                self.assertEqual(hits, [name] if expected else [])
                review = subprocess.check_output(cmd, cwd=self.root, text=True)
                self.assertEqual("  - R16 " in review, expected)

    def test_existing_and_new_before_or_after_staging(self):
        new = self.migrations / "0003_change.sql"
        new.write_text("SELECT 2;\n")
        self.assertEqual(check_migrations(self.root, "HEAD"), [])
        self.git("add", ".")
        self.assertEqual(check_migrations(self.root, "HEAD"), [])
        self.old.write_text("SELECT 3;\n")
        self.assertTrue(check_migrations(self.root, "HEAD"))
        self.old.unlink()
        self.assertTrue(check_migrations(self.root, "HEAD"))

    def test_rename_duplicate_backfill_and_non_regular_migration(self):
        self.old.rename(self.migrations / "0003_renamed.sql")
        self.assertTrue(check_migrations(self.root, "HEAD"))
        self.git("restore", ".")
        for name in ("0002_duplicate.sql", "0001_backfill.sql", "4_short.sql", "oops.sql"):
            with self.subTest(name=name):
                (self.migrations / name).write_text("SELECT 1;\n")
                self.assertTrue(check_migrations(self.root, "HEAD"))
                (self.migrations / name).unlink()
        (self.migrations / "0003_duplicate.sql").write_text("SELECT 1;\n")
        self.assertTrue(check_migrations(self.root, "HEAD"))
        (self.migrations / "0003_duplicate.sql").unlink()
        (self.migrations / "0004_link.sql").symlink_to(self.old)
        self.assertTrue(check_migrations(self.root, "HEAD"))

    def test_plan_status_must_be_single_and_in_frontmatter(self):
        plans = self.root / "docs/plan"
        plans.mkdir(parents=True)
        plan = plans / "86_example.md"
        for content in ("status: draft\n", "---\n---\nstatus: draft\n",
                        "---\nstatus: stopped\n---\n", "---\nstatus: draft\nstatus: archived\n---\n"):
            plan.write_text(content)
            self.assertTrue(check_plans(self.root))
        plan.write_text("---\nstatus: in-progress\n---\n")
        self.assertEqual(check_plans(self.root), [])
        (plans / "86_other.md").write_text(plan.read_text())
        self.assertTrue(check_plans(self.root))

    def test_upstream_only_migration_and_number_collisions(self):
        self.git("checkout", "-qb", "upstream")
        name = "0003_upstream.sql"
        (self.migrations / name).write_text("SELECT 3;\n")
        self.git("add", ".")
        self.git("-c", "user.name=Test", "-c", "user.email=test@localhost",
                 "-c", "commit.gpgSign=false", "commit", "-qm", "upstream")
        self.git("checkout", "-qb", "topic", "HEAD~1")
        self.assertEqual(check_migrations(self.root, "upstream"), [])
        for colliding in (name, "0003_other.sql"):
            (self.migrations / colliding).write_text("SELECT 4;\n")
            self.assertTrue(check_migrations(self.root, "upstream"))
            (self.migrations / colliding).unlink()
        (self.migrations / "0004_new.sql").write_text("SELECT 4;\n")
        self.assertEqual(check_migrations(self.root, "upstream"), [])


if __name__ == "__main__":
    unittest.main()
