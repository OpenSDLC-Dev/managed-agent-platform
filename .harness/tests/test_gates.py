"""Native lifecycle contracts using real Git trees and a controlled proof producer."""
import contextlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from unittest import TestCase, mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import gates
import proof_store
from snapshots import capture


class NativeGatesTests(TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.git("init", "-q")
        (self.root / ".gitignore").write_text("/.verify/\n")
        (self.root / "before").write_text("base\n")
        self.git("add", ".")
        self.git("commit", "-qm", "initial")
        self.git("update-ref", "refs/remotes/origin/main", "HEAD")
        self.records = {}
        patch = mock.patch.object(gates, "proof_status", side_effect=self.status)
        patch.start()
        self.addCleanup(patch.stop)
        env = mock.patch.dict(os.environ, {"VERIFY_GATE_MODE": "enforce"})
        env.start()
        self.addCleanup(env.stop)

    def git(self, *args):
        return subprocess.run(["git", "-c", "user.email=fixtures@example.test", "-c",
                               "user.name=Fixture", *args], cwd=self.root, capture_output=True,
                              check=True, text=True).stdout.strip()

    def certify(self, purpose, host="claude", sid="a", verdict="PASS", root=None):
        with capture(root or self.root, purpose, f"{host}:{sid}") as snap:
            value = {"head": snap.head, "tree": snap.tree, "verdict": verdict,
                     "fingerprint": snap.fingerprint, "trailer": f"Verified-by: unit (fp:{snap.fingerprint[:12]})"}
            self.records[(snap.root, purpose, f"{host}:{sid}")] = value
        return value["trailer"]

    def status(self, root, purpose, session):
        value = self.records.get((Path(root), purpose, session))
        with capture(Path(root), purpose, session) as live:
            if not value or value["fingerprint"] != live.fingerprint:
                raise ValueError(f"missing {purpose} proof")
        return value

    def call(self, event, host="claude", sid="a", **fields):
        key = "conversationId" if host == "antigravity" else "session_id"
        payload = {key: sid, "cwd": str(self.root), **fields}
        out = io.StringIO()
        if event == "session-start":
            gates.start(host, payload, self.root)
        else:
            with contextlib.redirect_stdout(out):
                self.assertEqual(gates.main(event, host, payload, self.root), 0)
        return json.loads(out.getvalue()) if out.getvalue() else {}

    def edit(self, name, sid="a"):
        payload = {"tool_name": "Write", "tool_input": {"file_path": str(self.root / name)}, "tool_use_id": name}
        self.assertEqual(self.call("pre-tool-use", sid=sid, **payload), {})
        (self.root / name).write_text("authored\n")
        self.call("post-tool-use", sid=sid, **payload)

    def delegate(self, sid):
        tool = {"tool_name": "Agent", "tool_input": {"subagent_type": "general-purpose"}}
        self.call("pre-tool-use", sid=sid, **tool)
        self.call("post-tool-use", sid=sid, **tool)

    def admitted_commit(self, sid):
        trailer = self.certify("commit", sid=sid)
        tool = {"tool_name": "Bash", "tool_use_id": "commit",
                "tool_input": {"command": f"git commit -m example --trailer '{trailer}'"}}
        self.assertEqual(self.call("pre-tool-use", sid=sid, **tool), {})
        self.git("commit", "-qm", "example", "--trailer", trailer)
        return tool, trailer

    def test_delegation_and_matching_commit_are_one_delivery(self):
        self.call("session-start")
        for filename, post in (("one", True), ("two", False)):
            with self.subTest(post=post):
                self.delegate("a")
                self.edit(filename)
                self.git("add", filename)
                tool, _ = self.admitted_commit("a")
                if post:
                    self.call("post-tool-use", **tool)
                self.certify("done")
                self.assertEqual(self.call("stop"), {})

    def test_delegation_observes_a_peers_commit_before_or_after_its_post(self):
        self.call("session-start", sid="peer")
        for filename, post in (("one", True), ("two", False)):
            with self.subTest(post=post):
                self.edit(filename, sid="peer")
                self.git("add", filename)
                self.call("session-start", sid=filename)
                self.delegate(filename)
                tool, _ = self.admitted_commit("peer")
                if post:
                    self.call("post-tool-use", sid="peer", **tool)
                self.assertEqual(self.call("stop", sid=filename), {})
                if not post:
                    self.call("post-tool-use", sid="peer", **tool)
                self.assertEqual(self.call("stop", sid="peer")["decision"], "block")
                self.certify("done", sid="peer")
                self.assertEqual(self.call("stop", sid="peer"), {})

    def test_broad_observation_still_rejects_an_extra_unadmitted_commit(self):
        self.call("session-start")
        self.delegate("a")
        self.edit("one")
        self.git("add", "one")
        tool, trailer = self.admitted_commit("a")
        self.call("post-tool-use", **tool)
        with mock.patch.dict(os.environ, {"GIT_REFLOG_ACTION": "project-task"}):
            self.git("commit", "-qm", "extra", "--allow-empty", "--trailer", trailer)
        self.certify("done")
        self.assertIn("admitted commit proof", self.call("stop")["reason"])

    def test_canceled_commit_does_not_admit_a_later_matching_object(self):
        self.call("session-start")
        self.edit("one")
        self.git("add", "one")
        trailer = self.certify("commit")
        tool = {"tool_name": "Bash", "tool_input": {"command": f"git commit -m example --trailer '{trailer}'"}}
        self.assertEqual(self.call("pre-tool-use", **tool), {})
        self.call("post-tool-use", **tool)  # The proposed command exited before writing a commit.
        self.delegate("a")
        self.git("commit", "-qm", "example", "--trailer", trailer)
        self.certify("done")
        self.assertIn("admitted commit proof", self.call("stop")["reason"])

    def test_preexisting_changes_and_read_only_session(self):
        (self.root / "before").write_text("preexisting\n")
        self.call("session-start")
        self.call("session-start", sid="b")
        read = {"tool_name": "Bash", "tool_input": {"command": "git status --short"}, "tool_use_id": "read"}
        self.call("pre-tool-use", **read)
        self.edit("other", sid="b")
        self.call("post-tool-use", **read)
        self.assertEqual(self.call("stop"), {})
        self.assertEqual(self.call("stop", sid="b")["decision"], "block")

    def incoming(self):
        remote = tempfile.TemporaryDirectory()
        self.addCleanup(remote.cleanup)
        self.git("clone", "-q", "--no-local", ".", remote.name)
        branch = self.git("branch", "--show-current")
        self.git("remote", "add", "upstream", remote.name)
        self.git("fetch", "-q", "upstream")
        self.git("branch", "--set-upstream-to", "upstream/" + branch)
        for name in ("one", "two"):
            Path(remote.name, name).write_text("incoming\n")
            self.git("-C", remote.name, "add", name)
            self.git("-C", remote.name, "commit", "-qm", name)

    def pull(self, host="claude"):
        tool = {"tool_name": "Bash", "tool_use_id": "pull",
                "tool_input": {"command": "git pull --ff-only --no-stat"}}
        self.assertEqual(self.call("pre-tool-use", host, **tool), {})
        self.git("pull", "--ff-only", "--no-stat")
        self.assertEqual(self.call("post-tool-use", host, **tool), {})

    def test_clean_pull_discharges_only_the_sync(self):
        self.incoming()
        self.call("session-start", "codex")
        self.pull("codex")
        self.assertEqual(self.call("stop", "codex"), {})
        gates.proof_status.assert_not_called()
        self.assertFalse((self.root / ".verify/.verify-stamp.json").exists())
        state = proof_store.read_json(self.root, gates._record("codex:a"))
        self.assertEqual(state["roots"][str(self.root)]["baseline"]["head"], self.git("rev-parse", "HEAD"))
        tool = {"tool_name": "Bash", "tool_input": {"command": "touch local"}}
        self.call("pre-tool-use", "codex", **tool)
        (self.root / "local").touch()
        self.call("post-tool-use", "codex", **tool)
        self.assertIn("missing done proof", self.call("stop", "codex")["reason"])

    def test_pull_with_existing_index_worktree_or_untracked_changes_needs_proof(self):
        self.incoming()
        (self.root / "before").write_text("staged\n")
        self.git("add", "before")
        (self.root / "before").write_text("working\n")
        (self.root / "untracked").touch()
        self.call("session-start")
        self.pull()
        self.assertIn("missing done proof", self.call("stop")["reason"])

    def test_pull_followed_by_edit_in_same_delivery_needs_proof(self):
        self.incoming()
        self.call("session-start")
        self.pull()
        self.edit("one")
        self.assertIn("missing done proof", self.call("stop")["reason"])

    def test_pull_rechecks_upstream_at_stop(self):
        self.incoming()
        self.call("session-start")
        self.pull()
        upstream = self.git("rev-parse", "--symbolic-full-name", "@{upstream}")
        self.git("update-ref", upstream, "HEAD^")
        self.assertIn("missing done proof", self.call("stop")["reason"])

    def test_pull_merge_needs_proof(self):
        self.incoming()
        self.git("commit", "--allow-empty", "-qm", "divergent")
        self.call("session-start")
        tool = {"tool_name": "Bash", "tool_input": {"command": "git pull --no-rebase"}}
        self.call("pre-tool-use", **tool)
        self.git("pull", "--no-rebase", "--no-edit")
        self.call("post-tool-use", **tool)
        self.assertIn("missing done proof", self.call("stop")["reason"])

    def test_pull_without_remote_tracking_needs_proof(self):
        self.incoming()
        branch = self.git("branch", "--show-current")
        self.git("branch", "--unset-upstream")
        self.call("session-start")
        tool = {"tool_name": "Bash", "tool_input": {"command": "git pull upstream " + branch}}
        self.call("pre-tool-use", **tool)
        self.git("pull", "--ff-only", "upstream", branch)
        self.call("post-tool-use", **tool)
        self.assertIn("missing done proof", self.call("stop")["reason"])

    def test_other_fast_forward_to_upstream_is_not_a_pull(self):
        self.incoming()
        self.call("session-start")
        tool = {"tool_name": "Bash", "tool_input": {"command": "git fetch upstream && git merge --ff-only @{u}"}}
        self.call("pre-tool-use", **tool)
        self.git("fetch", "-q", "upstream")
        self.git("merge", "--ff-only", "@{upstream}")
        self.call("post-tool-use", **tool)
        self.assertIn("missing done proof", self.call("stop")["reason"])

    def test_local_commit_pushed_to_tracking_tip_still_requires_commit_admission(self):
        self.incoming()
        self.call("session-start")
        self.delegate("a")
        self.git("commit", "--allow-empty", "-qm", "local")
        self.git("push", "-q", "upstream", "HEAD:refs/heads/other")
        self.git("branch", "--set-upstream-to", "upstream/other")
        self.assertEqual(self.git("rev-parse", "HEAD"), self.git("rev-parse", "@{upstream}"))
        self.certify("done")
        self.assertIn("admitted commit proof", self.call("stop")["reason"])

    def test_unmerged_index_allows_resolution_tools_and_blocks_proof(self):
        branch = self.git("branch", "--show-current")
        self.git("switch", "-qc", "incoming")
        (self.root / "before").write_text("incoming\n")
        self.git("commit", "-qam", "theirs")
        self.git("switch", "-q", branch)
        (self.root / "before").write_text("current\n")
        self.git("commit", "-qam", "ours")
        self.call("session-start")
        merge = {"tool_name": "Bash", "tool_input": {"command": "git merge --no-ff --no-commit incoming"}}
        self.assertEqual(self.call("pre-tool-use", **merge), {})
        with self.assertRaises(subprocess.CalledProcessError) as conflict:
            self.git("merge", "--no-ff", "--no-commit", "incoming")
        self.assertEqual(conflict.exception.returncode, 1)
        stages = self.git("ls-files", "--unmerged")
        self.assertEqual(len(stages.splitlines()), 3)
        for purpose in ("commit", "done"):
            with self.assertRaisesRegex(ValueError, "resolve unmerged"):
                with capture(self.root, purpose, "claude:a"):
                    pass
        # Missing PostToolUse for the conflicting merge; a new responder can start too.
        self.assertIn("resolve unmerged", self.call("stop")["reason"])
        self.call("session-start", sid="recovery")
        self.edit("other", sid="recovery")
        self.edit("before", sid="recovery")
        self.assertEqual(self.git("ls-files", "--unmerged"), stages)
        denied = self.call("pre-tool-use", sid="recovery", tool_name="Bash", tool_input={"command": "git commit -m merge"})
        self.assertIn("resolve unmerged", denied["hookSpecificOutput"]["permissionDecisionReason"])
        stage = {"tool_name": "Bash", "tool_input": {"command": "git add before"}}
        self.assertEqual(self.call("pre-tool-use", sid="recovery", **stage), {})
        self.git("add", "before")
        self.assertEqual(self.call("post-tool-use", sid="recovery", **stage), {})
        self.assertEqual(self.git("ls-files", "--unmerged"), "")
        with capture(self.root, "commit", "claude:recovery") as snap:
            self.assertEqual(snap.read(snap.tree, "before"), b"authored\n")
        with capture(self.root, "done", "claude:recovery") as snap:
            self.assertEqual(set(snap.changed), {"before", "other"})

    def test_delivery_tree_excludes_unrelated_staged_untracked_and_peer_work(self):
        (self.root / "preexisting.go").write_text("unrelated\n")
        (self.root / "staged.go").write_text("already staged\n")
        self.git("add", "staged.go")
        self.call("session-start")
        self.call("session-start", sid="peer")
        args = {"tool_name": "Bash", "tool_input": {"command": "git mv before after"}, "tool_use_id": "rename"}
        self.call("pre-tool-use", **args)
        self.edit("other.go", sid="peer")
        self.git("mv", "before", "after")
        self.call("post-tool-use", **args)
        with capture(self.root, "done", "claude:a") as snap:
            self.assertEqual(set(snap.changed), {"before", "after"})
            with snap.checkout() as checkout:
                self.assertEqual((checkout / "after").read_text(), "base\n")
                self.assertFalse((checkout / "staged.go").exists())
        with capture(self.root, "done", "claude:peer") as snap:
            self.assertEqual(snap.changed, ("other.go",))
        with capture(self.root, "commit", "claude:a") as snap:
            self.assertEqual(set(snap.changed), {"before", "after", "staged.go"})
        with capture(self.root, "done", "manual:independent") as snap:
            self.assertEqual(set(snap.changed), {"before", "after", "staged.go", "preexisting.go", "other.go"})
        self.certify("done")
        self.assertEqual(self.call("stop"), {})
        self.status(self.root, "done", "claude:a")
        self.assertEqual(self.call("stop"), {})

    def test_committed_clean_tree_requires_done_proof(self):
        self.call("session-start")
        self.edit("new")
        self.git("add", "new")
        trailer = self.certify("commit")
        tool = {"tool_name": "Bash", "tool_use_id": "commit", "tool_input":
                {"command": "git commit -m 'example' --trailer '" + trailer + "'"}}
        self.assertEqual(self.call("pre-tool-use", **tool), {})
        self.git("commit", "-qm", "example", "--trailer", trailer)
        self.call("post-tool-use", **tool)
        self.assertEqual(self.git("status", "--porcelain"), "")
        self.assertEqual(self.call("stop")["decision"], "block")
        self.certify("done")
        self.assertEqual(self.call("stop"), {})

    def test_worker_without_hooks_is_attributed_before_verification(self):
        (self.root / "prior").write_text("outside\n")
        self.call("session-start")
        launch = {"tool_name": "Agent", "tool_input": {"subagent_type": "general-purpose"}}
        self.call("pre-tool-use", **launch)
        self.call("post-tool-use", **launch)
        (self.root / "child").write_text("asynchronous change\n")
        verify = {"tool_name": "Bash", "tool_input": {"command": "python3 .harness verify run --for done"}}
        self.call("pre-tool-use", **verify)
        with capture(self.root, "done", "claude:a") as snapshot:
            self.assertEqual(snapshot.changed, ("child",))
        self.certify("done")
        self.call("post-tool-use", **verify)
        self.assertEqual(self.call("stop"), {})

    def test_codex_async_original_bash_waits_for_terminal_post(self):
        self.call("session-start", "codex")
        self.call("session-start", "codex", "peer")
        script = self.root / "delayed.py"
        script.write_text("import pathlib, sys\nprint('ready', flush=True)\nsys.stdin.readline()\n"
                          "pathlib.Path('late').write_text('finished')\nprint('Process running with session ID 44')\n")
        # The CLI reports only the original Bash Pre and its terminal Bash Post.
        # While a native exec is running, write_stdin polls do not emit hooks.
        bash = {"tool_name": "Bash", "tool_use_id": "original", "tool_input": {"command": "python3 delayed.py"}}
        self.assertEqual(self.call("pre-tool-use", "codex", **bash), {})
        with subprocess.Popen([sys.executable, script], cwd=self.root, text=True, stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE) as process:
            try:
                self.assertEqual(process.stdout.readline(), "ready\n")
                self.assertEqual(self.call("stop", "codex", "peer"), {})
                for continuation in (False, True, True):
                    self.assertIn("write_stdin", self.call("stop", "codex", stop_hook_active=continuation)["reason"])
                    self.assertIsNone(process.poll())
                output, _ = process.communicate("\n", timeout=5)
            finally:
                if process.poll() is None:
                    process.kill()
            self.assertEqual(process.returncode, 0)
        self.call("post-tool-use", "codex", tool_response=output, **bash)
        self.assertIn("missing done proof", self.call("stop", "codex")["reason"])
        with capture(self.root, "done", "codex:a") as snap:
            self.assertEqual(snap.changed, ("late",))
        self.certify("done", host="codex")
        self.assertEqual(self.call("stop", "codex"), {})

    def test_codex_pre_only_session_keeps_observing_after_stop(self):
        tool = {"tool_name": "Bash", "tool_use_id": "old-shell", "tool_input": {"command": "python3 delayed.py"}}
        self.assertEqual(self.call("pre-tool-use", "codex", **tool), {})
        self.assertEqual(self.call("stop", "codex"), {})
        (self.root / "late").write_text("changed after first stop")
        self.call("pre-tool-use", "codex", tool_name="Bash", tool_use_id="verify",
                  tool_input={"command": "python3 .harness verify run --for done"})
        self.assertIn("missing done proof", self.call("stop", "codex")["reason"])
        self.certify("done", host="codex")
        self.assertEqual(self.call("stop", "codex"), {})

    def test_codex_receiptless_historical_observers_are_preserved(self):
        self.call("session-start", "codex")
        tool = {"tool_name": "Bash", "tool_use_id": "before-upgrade", "tool_input": {"command": "python3 old.py"}}
        self.call("pre-tool-use", "codex", **tool)
        prefix = "sessions/" + proof_store.session_key("codex:a") + "/gate.json"
        previous = proof_store.read_json(self.root, prefix)
        previous.pop("baseline_event")
        previous.pop("shells")
        proof_store.write_json(self.root, prefix, previous)
        self.assertEqual(self.call("stop", "codex"), {})
        (self.root / "historical").write_text("late change made by old tool")
        self.assertIn("missing done proof", self.call("stop", "codex")["reason"])
        self.certify("done", host="codex")
        self.assertEqual(self.call("stop", "codex"), {})

    def resolve_shell(self, *args, sid="a"):
        with (contextlib.chdir(self.root), mock.patch.dict(os.environ, {"CODEX_THREAD_ID": sid}),
              contextlib.redirect_stdout(io.StringIO()) as out, contextlib.redirect_stderr(io.StringIO()) as err):
            code = gates.verification.main(["resolve-shell", *args])
        return code, out.getvalue() + err.getvalue()

    def shell_confirmation(self):
        reason = self.call("stop", "codex", stop_hook_active=True)["reason"]
        match = re.search(r"--confirm-no-process ([a-f0-9]{32})\b", reason)
        self.assertIsNotNone(match, reason)
        return match[1]

    def test_codex_missing_approval_callback_stays_with_its_own_session(self):
        self.call("session-start", "codex")
        tool = {"tool_name": "Bash", "tool_use_id": "rejected", "tool_input": {"command": "python3 task.py"}}
        self.call("pre-tool-use", "codex", **tool)
        self.assertIn("write_stdin", self.call("stop", "codex", stop_hook_active=False)["reason"])
        confirmation = self.shell_confirmation()
        for _ in range(3):
            self.assertEqual(self.shell_confirmation(), confirmation)
        self.call("session-start", "codex", "restarted")
        self.assertEqual(self.call("stop", "codex", "restarted"), {})
        args = ("--confirm-no-process", confirmation)
        self.assertEqual(self.resolve_shell()[0], 1)
        self.assertEqual(self.resolve_shell(*args, sid="restarted")[0], 1)
        self.assertEqual(self.resolve_shell(*args, "--session", "codex:a", sid="restarted")[0], 1)
        self.assertEqual(self.shell_confirmation(), confirmation)
        self.assertEqual(self.resolve_shell(*args)[0], 0)
        self.assertEqual(self.call("stop", "codex"), {})
        self.call("pre-tool-use", "codex", **tool)
        self.assertNotEqual(self.shell_confirmation(), confirmation)
        self.assertEqual(self.resolve_shell(*args)[0], 1)

    def test_shell_confirmation_preserves_edits_and_other_calls(self):
        self.call("session-start", "codex")
        for name in ("one", "two"):
            self.call("pre-tool-use", "codex", tool_name="Bash", tool_use_id=name,
                      tool_input={"command": "python3 task.py"})
        first = self.shell_confirmation()
        (self.root / "late").write_text("work after Stop")
        self.assertEqual(self.resolve_shell("--confirm-no-process", first)[0], 0)
        second = self.shell_confirmation()
        self.assertNotEqual(first, second)
        self.assertEqual(self.resolve_shell("--confirm-no-process", second)[0], 0)
        self.assertIn("missing done proof", self.call("stop", "codex")["reason"])
        self.certify("done", host="codex")
        self.assertEqual(self.call("stop", "codex"), {})

    def test_shell_confirmation_cannot_close_a_delayed_process_handle(self):
        self.call("session-start", "codex")
        tool = {"tool_name": "exec_command", "tool_call_id": "late", "tool_input": {"cmd": "make test"}}
        self.call("pre-tool-use", "codex", **tool)
        confirmation = self.shell_confirmation()
        self.call("post-tool-use", "codex", tool_response={"session_id": 52}, **tool)
        self.assertEqual(self.resolve_shell("--confirm-no-process", confirmation)[0], 1)
        reason = self.call("stop", "codex")["reason"]
        self.assertIn("52", reason)
        self.assertNotIn("--confirm-no-process", reason)
        self.call("post-tool-use", "codex", tool_name="write_stdin", tool_input={"session_id": 52},
                  tool_response={"exit_code": 1})
        self.assertEqual(self.call("stop", "codex"), {})

    def test_shell_confirmation_retires_unused_commit_admission(self):
        self.call("session-start", "codex")
        (self.root / "new").write_text("staged")
        self.git("add", "new")
        trailer = self.certify("commit", host="codex")
        tool = {"tool_name": "exec_command", "tool_call_id": "cancel",
                "tool_input": {"workdir": str(self.root), "cmd": f"git commit -m example -m '{trailer}'"}}
        self.assertEqual(self.call("pre-tool-use", "codex", **tool), {})
        self.assertTrue(gates._commit_activity(self.root)["pending"])
        self.assertEqual(self.resolve_shell("--confirm-no-process", self.shell_confirmation())[0], 0)
        self.assertFalse(gates._commit_activity(self.root)["pending"])
        self.assertFalse(gates._commit_activity(self.root)["admitted"])

    def test_codex_nonzero_shell_exit_and_readonly_process_do_not_fence_stop(self):
        self.call("session-start", "codex")
        readonly = {"tool_name": "Bash", "tool_use_id": "timer", "tool_input": {"command": "sleep 10"}}
        self.call("pre-tool-use", "codex", **readonly)
        command = {"tool_name": "Bash", "tool_use_id": "nonzero", "tool_input": {"command": "exit 7"}}
        self.call("pre-tool-use", "codex", **command)
        rc = subprocess.run([sys.executable, "-c", "import sys; sys.exit(7)"], cwd=self.root).returncode
        self.assertEqual(rc, 7)
        self.call("post-tool-use", "codex", tool_response="", **command)
        self.assertEqual(self.call("stop", "codex"), {})

    def test_codex_structured_processes_keep_their_original_worktrees(self):
        with tempfile.TemporaryDirectory() as tmp:
            linked = (Path(tmp) / "linked").resolve()
            self.git("worktree", "add", "-q", "--detach", str(linked), "HEAD")
            self.call("session-start", "codex")
            self.call("session-start", "codex", "peer")
            for call, process, target in (("alpha", 41, self.root), ("beta", 42, linked)):
                tool = {"tool_name": "exec_command", "tool_use_id": call,
                        "tool_input": {"cmd": "python3 delayed.py", "workdir": str(target)}}
                self.call("pre-tool-use", "codex", **tool)
                self.call("post-tool-use", "codex", tool_response={"session_id": process, "output": "ready"}, **tool)
            for _ in range(4):
                reason = self.call("stop", "codex")["reason"]
                self.assertIn("write_stdin", reason)
                self.assertIn("41", reason)
                self.assertIn("42", reason)
            poll = {"tool_name": "write_stdin", "tool_use_id": "distinct-poll", "tool_input": {"session_id": 42, "chars": ""}}
            self.call("post-tool-use", "codex", "peer", tool_response={"exit_code": 0, "output": ""}, **poll)
            self.assertEqual(self.call("stop", "codex", "peer"), {})
            self.call("post-tool-use", "codex", tool_response={"session_id": 42, "output": ""}, **poll)
            (linked / "second").write_text("original target")
            self.call("post-tool-use", "codex", tool_response={"exit_code": 0, "output": ""}, **poll)
            self.assertIn("write_stdin", self.call("stop", "codex")["reason"])
            (self.root / "first").write_text("first result")
            poll["tool_input"]["session_id"] = 41
            self.call("post-tool-use", "codex", tool_response={"exit_code": 0, "output": ""}, **poll)
            self.assertIn("missing done proof", self.call("stop", "codex")["reason"])
            self.certify("done", host="codex")
            self.assertIn("missing done proof", self.call("stop", "codex")["reason"])
            self.certify("done", host="codex", root=linked)
            self.assertEqual(self.call("stop", "codex"), {})

    def test_actual_commit_message_rechecked_when_post_is_absent(self):
        self.call("session-start")
        self.edit("new")
        self.git("add", "new")
        trailer = self.certify("commit")
        self.call("pre-tool-use", tool_name="Bash", tool_input={"command": "git commit -m 'x' --trailer '" + trailer + "'"})
        self.git("commit", "-qm", "changed by editor")
        self.certify("done")
        self.assertEqual(self.call("stop")["decision"], "block")

    def test_stop_receipts_do_not_mint_pass_or_consume_failures(self):
        self.call("session-start")
        self.edit("new")
        for _ in range(4):
            self.assertEqual(self.call("stop")["decision"], "block")
        self.assertFalse((self.root / ".verify/NEEDS-HUMAN.md").exists())
        self.certify("done", verdict="BLOCKED")
        self.assertEqual(self.call("stop"), {})
        self.records.clear()
        self.assertEqual(self.call("stop")["decision"], "block")
        denial = self.call("pre-tool-use", tool_name="Bash", tool_input={"command": "git commit -m 'x'"})
        self.assertEqual(denial["hookSpecificOutput"]["permissionDecision"], "deny")

    def test_native_event_modes_and_checkouts(self):
        for host in ("codex", "antigravity"):
            self.call("session-start", host)
            args = {"toolCall": {"name": "run_command", "args": {"CommandLine": "git commit -m test"}}}
            if host == "codex":
                args = {"tool_name": "exec_command", "tool_input": {"cmd": "git commit -m test"}}
            out = self.call("pre-tool-use", host, **args)
            self.assertEqual(out["decision"] if host == "antigravity" else out["hookSpecificOutput"]["permissionDecision"], "deny")
        write = {"toolCall": {"name": "write_to_file", "id": "one", "args": {"TargetFile": str(self.root / "native")}}}
        self.assertEqual(self.call("pre-tool-use", "antigravity", **write), {"decision": "allow"})
        (self.root / "native").write_text("native edit")
        self.assertEqual(self.call("post-tool-use", "antigravity", **write), {})
        self.assertEqual(self.call("stop", "antigravity", fullyIdle=True)["decision"], "continue")
        self.assertEqual(self.call("stop", "antigravity", fullyIdle=False)["decision"], "stop")
        self.assertEqual(self.call("stop", "antigravity", terminationReason="USER_CANCELED")["decision"], "stop")
        with mock.patch.dict(os.environ, {"VERIFY_GATE_MODE": "off"}):
            self.call("session-start", "codex", "off")
            out = self.call("pre-tool-use", "codex", "off", agent_type="reviewer", tool_name="apply_patch", tool_input="patch")
            self.assertEqual(out["hookSpecificOutput"]["permissionDecision"], "deny")

    def test_partial_index_file_message_and_postcommit_edit(self):
        self.call("session-start")
        self.edit("before")
        self.git("add", "before")
        trailer = self.certify("commit")
        (self.root / "before").write_text("unstaged part\n")
        message = self.root / ".verify" / "message"
        message.write_text(f"partial\n\n{trailer}\n")
        args = {"tool_name": "Bash", "tool_input": {"command": "git commit -F .verify/message"}}
        self.assertEqual(self.call("pre-tool-use", **args), {})
        self.git("commit", "-q", "-F", str(message))
        self.call("post-tool-use", **args)
        self.assertEqual(self.git("show", "HEAD:before"), "authored")
        self.certify("done")
        self.edit("more")
        self.assertEqual(self.call("stop")["decision"], "block")
        self.certify("done")
        self.assertEqual(self.call("stop"), {})

    def test_linked_worktree_uses_its_own_proof_and_message(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        linked = (Path(tmp.name) / "linked space").resolve()
        self.git("worktree", "add", "-q", "--detach", str(linked), "HEAD")
        self.call("session-start", "antigravity")
        edit = {"toolCall": {"id": "a", "name": "write_to_file", "args": {"TargetFile": str(linked / "before")}}}
        self.call("pre-tool-use", "antigravity", **edit)
        (linked / "before").write_text("linked\n")
        self.call("post-tool-use", "antigravity", **edit)
        self.git("-C", str(linked), "add", "before")
        move = {"toolCall": {"id": "mv", "name": "run_command",
                            "args": {"CommandLine": f"git -C '{linked}' mv before after"}}}
        self.call("pre-tool-use", "antigravity", **move)
        self.git("-C", str(linked), "mv", "before", "after")
        self.call("post-tool-use", "antigravity", **move)
        with capture(linked, "done", "antigravity:a") as snap:
            self.assertEqual(set(snap.changed), {"before", "after"})
        wrong = self.certify("commit", "antigravity")
        args = {"Cwd": str(linked), "CommandLine": f"git commit -m body --trailer '{wrong}'"}
        native = {"toolCall": {"id": "b", "name": "run_command", "args": args}}
        self.assertEqual(self.call("pre-tool-use", "antigravity", **native)["decision"], "deny")
        trailer = self.certify("commit", "antigravity", root=linked)
        args["CommandLine"] = f"git -C '{linked}' commit -m body --trailer '{trailer}'"
        self.assertEqual(self.call("pre-tool-use", "antigravity", **native)["decision"], "allow")
        self.git("-C", str(linked), "commit", "-qm", "body", "--trailer", trailer)
        self.call("post-tool-use", "antigravity", **native)
        self.certify("done", "antigravity")
        self.assertEqual(self.call("stop", "antigravity")["decision"], "continue")
        self.certify("done", "antigravity", root=linked)
        self.assertEqual(self.call("stop", "antigravity")["decision"], "stop")

    def test_session_record_and_modes(self):
        self.assertIn("startup receipt", self.call("stop")["reason"])
        self.call("session-start")
        with mock.patch.dict(os.environ, {"VERIFY_GATE_MODE": "off"}):
            self.assertEqual(gates.session_mode(self.root, "claude:a"), "enforce")
            self.assertEqual(gates.session_mode(self.root, "manual:a"), "off")
            reject = self.call("pre-tool-use", tool_name="Bash", tool_input={"command": "git commit -m example"})
            self.assertEqual(reject["hookSpecificOutput"]["permissionDecision"], "deny")
        with mock.patch.dict(os.environ, {"VERIFY_GATE_MODE": "observe"}), contextlib.redirect_stderr(io.StringIO()) as log:
            self.call("session-start", sid="monitor")
            args = {"tool_name": "Bash", "tool_input": {"command": "git commit -m example"}}
            self.assertEqual(self.call("pre-tool-use", sid="monitor", **args), {})
            self.git("commit", "-qm", "example", "--allow-empty")
            self.call("post-tool-use", sid="monitor", **args)
            self.assertEqual(self.call("stop", sid="monitor"), {})
            self.assertIn("missing done proof", log.getvalue())
            self.assertFalse((self.root / ".verify/.verify-stamp.json").exists())

    def test_running_client_upgrades_before_its_first_tool(self):
        # The client loaded the old startup registration, then the worktree upgraded.
        # Its first tool must capture a baseline AND enforce the new commit policy.
        (self.root / "prior").write_text("already dirty\n")
        for host in ("claude", "codex", "antigravity"):
            with self.subTest(host=host):
                command = f"git -C '{self.root}' commit -m unverified"
                tool = ({"toolCall": {"name": "run_command", "args": {"CommandLine": command}}}
                        if host == "antigravity" else {"tool_name": "Bash", "tool_input": {"command": command}})
                result = self.call("pre-tool-use", host, **tool)
                self.assertIn("missing commit proof", str(result))
                self.assertEqual(gates.session_mode(self.root, host + ":a"), "enforce")
        self.edit("mine")
        self.call("session-start")  # A subsequent real startup keeps the earlier baseline.
        with capture(self.root, "done", "claude:a") as snap:
            self.assertEqual(snap.changed, ("mine",))
        self.assertEqual(self.call("stop")["decision"], "block")
        self.assertFalse((self.root / ".verify/.verify-stamp.json").exists())

    def test_repair_unadmitted_commit_by_verified_amend(self):
        self.call("session-start")
        tool = {"tool_name": "Bash", "tool_input": {"command": "./project-task"}}
        self.assertEqual(self.call("pre-tool-use", **tool), {})
        self.git("commit", "-qm", "generated release", "--allow-empty")
        self.call("post-tool-use", **tool)
        self.certify("done")
        self.assertIn("admitted commit proof", self.call("stop")["reason"])
        trailer = self.certify("commit")
        tool = {"tool_name": "Bash", "tool_input": {"command": f"git commit --amend -m fixed --trailer '{trailer}'"}}
        self.assertEqual(self.call("pre-tool-use", **tool), {})
        self.git("commit", "--amend", "--allow-empty", "-qm", "fixed", "--trailer", trailer)
        self.call("post-tool-use", **tool)
        self.certify("done")
        self.assertEqual(self.call("stop"), {})
