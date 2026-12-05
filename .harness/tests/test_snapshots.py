import os
import subprocess
import tempfile
import unittest
from pathlib import Path

import sys
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from snapshots import capture
import proof_store


def git(root, *args):
    return subprocess.check_output(["git", "-C", str(root), *args]).decode().strip()


def repository(root):
    root.mkdir(parents=True, exist_ok=True)
    git(root, "init", "-q")
    git(root, "config", "user.name", "Proof test")
    git(root, "config", "user.email", "proof@example.invalid")
    (root / ".gitignore").write_text("/.verify/\n")
    (root / "a.txt").write_text("base\n")
    git(root, "add", ".")
    git(root, "commit", "-qm", "base")
    git(root, "update-ref", "refs/remotes/origin/main", "HEAD")
    return root


class SnapshotTests(unittest.TestCase):
    def test_checkout_preserves_reachable_release_tags(self):
        with tempfile.TemporaryDirectory() as directory:
            root = repository(Path(directory, "repo"))
            git(root, "tag", "-a", "v1.2.3", "-m", "release")
            git(root, "tag", "unrelated")
            with capture(root, "commit") as snap, snap.checkout() as checkout:
                self.assertEqual(git(checkout, "tag", "--list"), "v1.2.3")
                self.assertEqual(git(checkout, "rev-parse", "v1.2.3"), git(root, "rev-parse", "v1.2.3"))

    def test_release_tags_are_frozen_for_all_checkouts_and_the_stamp(self):
        with tempfile.TemporaryDirectory() as directory:
            root = repository(Path(directory, "repo"))
            git(root, "tag", "v1.0.0")
            with capture(root, "done") as original:
                with original.checkout() as first:
                    self.assertEqual(git(first, "tag", "--list"), "v1.0.0")
                git(root, "tag", "v2.0.0")
                with original.checkout() as second:
                    self.assertEqual(git(second, "tag", "--list"), "v1.0.0")
                with capture(root, "done") as updated, updated.checkout() as latest:
                    self.assertEqual(updated.tree, original.tree)
                    self.assertNotEqual(updated.fingerprint, original.fingerprint)
                    self.assertEqual(git(latest, "tag", "--list"), "v1.0.0\nv2.0.0")

    def test_private_index_preserves_git_racy_timestamp_check(self):
        with tempfile.TemporaryDirectory() as directory:
            root = repository(Path(directory, "repo"))
            git(root, "config", "core.checkStat", "minimal")
            git(root, "config", "core.trustctime", "false")
            source = root / "a.txt"
            timestamp = (1_700_000_000, 1_700_000_000)
            source.write_bytes(b"left\n")
            os.utime(source, timestamp)
            git(root, "add", "a.txt")
            os.utime(root / ".git/index", timestamp)
            source.write_bytes(b"next\n")
            os.utime(source, timestamp)
            self.assertEqual(git(root, "diff-files", "--name-only"), "a.txt")
            with capture(root, "done") as snapshot:
                self.assertEqual(snapshot.read(snapshot.tree, "a.txt"), b"next\n")
            self.assertEqual(git(root, "show", ":a.txt"), "left")

    def test_scoped_done_tree_preserves_committed_branch_changes_and_literal_paths(self):
        with tempfile.TemporaryDirectory() as directory:
            root = repository(Path(directory, "repo")).resolve()
            (root / "committed").write_text("branch\n")
            git(root, "add", "committed")
            git(root, "commit", "-qm", "branch work")
            name = ":(glob)part[one]"
            if sys.platform == "win32":
                name = "part[one]"
            (root / name).write_text("owned\n")
            (root / "a.txt").write_text("unrelated staged version\n")
            git(root, "add", "a.txt")
            (root / "a.txt").write_text("unrelated unstaged version\n")
            session = "claude:scoped"
            path = "sessions/" + proof_store.session_key(session)
            proof_store.write_json(root, path + "/delivery.json", {"session": session, "worktree": str(root),
                                  "mode": "enforce", "paths": [name]})
            with capture(root, "done", session) as snapshot:
                self.assertEqual(set(snapshot.changed), {"committed", name})
                with snapshot.checkout() as check:
                    self.assertEqual((check / "a.txt").read_text(), "base\n")
                    self.assertEqual((check / name).read_text(), "owned\n")
            self.assertEqual(git(root, "show", ":a.txt"), "unrelated staged version")
            proof_store.write_json(root, path + "/gate.json", {})
            proof_store.safe(root, path + "/delivery.json").unlink()
            with self.assertRaisesRegex(ValueError, "delivery record is missing"):
                with capture(root, "done", session):
                    pass

    def test_isolated_checkout_matches_index_including_partial_file(self):
        with tempfile.TemporaryDirectory() as directory:
            root = repository(Path(directory, "repo"))
            (root/".verify").mkdir()
            (root/".verify"/"ignored").write_text("local evidence")
            path = root / "a.txt"
            path.write_text("staged\n")
            git(root, "add", "a.txt")
            path.write_text("private unstaged\n")
            (root / "new file").write_text("untracked\n")
            with capture(root, "commit") as snapshot:
                with snapshot.checkout() as checkout:
                    self.assertEqual((checkout / "a.txt").read_text(), "staged\n")
                    self.assertFalse((checkout / "new file").exists())
                    self.assertEqual(git(checkout, "write-tree"), snapshot.tree)
                    self.assertEqual(git(checkout, "rev-parse", "origin/main"), snapshot.base)
                self.assertEqual(snapshot.changed, ("a.txt",))
            self.assertEqual(path.read_text(), "private unstaged\n")
            self.assertEqual(git(root, "show", ":a.txt"), "staged")
            with capture(root, "done") as snapshot:
                with snapshot.checkout() as checkout:
                    self.assertEqual((checkout / "a.txt").read_text(), path.read_text())
                    self.assertTrue((checkout / "new file").is_file())
                self.assertEqual(set(snapshot.changed), {"a.txt", "new file"})

    def test_proof_cannot_be_reused_across_worktrees_or_missing_baseline(self):
        with tempfile.TemporaryDirectory() as directory:
            root = repository(Path(directory, "repo"))
            other = Path(directory, "linked")
            git(root, "worktree", "add", "-q", "--detach", str(other))
            with capture(root, "commit") as a, capture(other, "commit") as b:
                self.assertEqual(a.tree, b.tree)
                self.assertNotEqual(a.fingerprint, b.fingerprint)
            git(root, "update-ref", "-d", "refs/remotes/origin/main")
            with self.assertRaisesRegex(ValueError, "origin/main"):
                with capture(root, "commit"):
                    pass
