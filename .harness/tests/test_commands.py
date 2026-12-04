import os
from pathlib import Path
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import commands


def has_test_trailer(candidate):
    try:
        return candidate.proof_trailer() == "Verified-By: manual check"
    except (ValueError, OSError):
        return False


class CommitContracts(unittest.TestCase):
    def test_scopes_and_bound_messages(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            folder = root / "one space"
            folder.mkdir()
            line = "Verified-by: unit (fp:123456789abc)"
            message = "subject\n\n" + line
            for cmd in (f"git -C 'one space' commit -m '{message}'",
                        f"cd 'one space' && git commit -m subject --trailer '{line}'",
                        f"git -C 'one space' commit -F - <<'MSG'\n{message}\nMSG\n"):
                with self.subTest(cmd=cmd):
                    [candidate] = commands.commits(cmd, root)
                    self.assertEqual(candidate.cwd, folder)
                    self.assertEqual(candidate.proof_trailer(), line)
            (folder / "msg.txt").write_text(message + "\n", encoding="utf-8")
            [file_commit] = commands.commits("git -C 'one space' commit -F msg.txt", root)
            self.assertEqual(file_commit.proof_trailer(), line)

    def test_index_and_message_must_be_fixed_before_the_call(self):
        root = Path.cwd()
        for command in ("git add . && git commit -m subject",
                        "git commit --only one -m subject", "git commit -am subject",
                        "git commit -F -", "git commit --edit -m subject", "git commit"):
            with self.subTest(command=command):
                [target] = commands.commits(command, root)
                with self.assertRaises(ValueError):
                    target.proof_trailer()
        self.assertEqual(commands.commits("echo 'git commit -m text'", root), [])

    def test_worktree_resolution_corpus(self):
        root = Path.cwd()
        nested = root / "one space"
        cases = [
            ("git status", []),
            ("echo \"git commit\"", []),
            ("git add . && git commit -m ok", [root]),
            ("git add x\ngit commit -m 'fix\n\nVerified-By: make verify'", [root]),
            ("git -C \"one space\" commit --trailer \"Verified-By: none\"", [nested]),
            ("Set-Location -LiteralPath \"one space\"; git.exe commit -m ok", [nested]),
            ("git -C \"one space\" commit -m first && git commit -m second", [nested, root]),
            ("git -C\"one space\" commit -m first && git commit -m second", [root]),
            ("git -C=other commit -m first", []),
            ("GIT_INDEX_FILE=foreign git commit -m sample; git commit -m next", [None, root]),
            ("GIT_DIR=other/.git git -C \"one space\" commit --trailer \"Verified-By: manual\"", [None]),
            ("git --work-tree /elsewhere -C \"one space\" commit -m ok", [None]),
            ("GIT_WORK_TREE=foreign sh -c 'git commit -m sample'", [None]),
            ("LANG=C git commit -m sample", [root]),
            ("git init \"one space\" && git -C \"one space\" commit -m first", [None]),
            ("git -C \"one space\" init && git -C \"one space\" commit --trailer \"Verified-By: manual\"", [None]),
            ("git worktree add -b topic \"one space\" HEAD && git -C \"one space\" commit -m first", [None]),
            ("sh -c 'git init \"one space\"' && git -C \"one space/subdir\" commit -m first", [None]),
            ("git init other && git -C \"one space\" commit -m unrelated", [nested]),
            ("git clone origin \"one space\" && git -C \"one space\" commit -m first", [None]),
            ("git clone origin \"one space\" && git commit -m unrelated", [root]),
            ("git clone ../other/source.git && git -C source commit -m first", [None]),
            ("git commit -m first && echo \"Verified-By: other\"", [root]),
            ("(cd \"one space\" && git status); git commit -m root", [root]),
            ("(cd \"one space\" && (git commit -m child)); git commit -m root", [nested, root]),
            ("echo \"(cd somewhere)\"; git commit -m root", [root]),
            ("git commit -m change \\\n --trailer 'Verified-By=manual check'", [root]),
            ("git com\\\nmit -m change", [root]),
            ("git 'com\\\nmit' -m change", []),
            ("test -d optional && cd \"one space\"; git commit -m change", [None]),
            ("cd \"one space\" && git commit -m change", [nested]),
            ("test -d optional && cd \"one space\" && git commit -m change", [nested]),
            ("test -d optional && cd \"one space\" && git commit -m child; git commit -m next", [nested, None]),
            ("cd \"one space\" | cat; git commit -m root", [root]),
            ("true | cd \"one space\"; git commit -m root", [root]),
            ("cd \"one space\" & git commit -m root", [root]),
            ("cd \"one space\" || git commit -m fallback", [root]),
        ]
        for text, expected in cases:
            with self.subTest(text=text):
                self.assertEqual([c.cwd for c in commands.commits(text, root)], expected)

    def test_heredoc_attachment(self):
        here = " <<'MSG'\nsubject\n\nVerified-By: manual check\nMSG\n"
        root = Path.cwd()
        cases = [
            ("git commit -F -" + here, [True]),
            ("git commit -F -" + here.lstrip(), [True]),
            ("git commit -F - 00" + here.strip(), [True]),
            ("git commit -F - 0" + here.strip(), [True]),
            ("git commit -F - 3" + here.strip(), [False]),
            ("git commit -F - <" + here.strip(), [False]),
            ("git commit --file=-" + here + "git commit -m next", [True, False]),
            ("cat" + here + "git commit -F -", [False]),
            ("git commit -m subject" + here, [False]),
            ("git commit -m -F-" + here, [False]),
            ("git commit --message --file=-" + here, [False]),
            ("git commit -F - -F other-file" + here, [False]),
            ("git commit -F - <<'MSG'\nno trailer\nMSG\n", [False]),
        ]
        for cmd, expected in cases:
            with self.subTest(cmd=cmd):
                self.assertEqual([has_test_trailer(c) for c in commands.commits(cmd, root)], expected)

    def test_message_option_forms(self):
        message = "fix\n\nVerified-By: manual check"
        for argv in (["-qm", message], ["-m" + message], ["--message=" + message]):
            self.assertTrue(has_test_trailer(commands.Commit(Path.cwd(), tuple(argv))), argv)
        for argv in (["-am", message], ["-qsm" + message], ["--", "-m", message], ["-F" + message], ["-Smy-key", message],
                     ["--trailer", "Verified-By= "], ["-m", "Verified-By=manual"]):
            self.assertFalse(has_test_trailer(commands.Commit(Path.cwd(), tuple(argv))), argv)
