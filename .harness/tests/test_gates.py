"""Native lifecycle contracts using real Git trees and a controlled proof producer."""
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
import gates
from snapshots import capture


class NativeGatesTests(unittest.TestCase):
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
