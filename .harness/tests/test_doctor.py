"""Exercise native registrations and generated files in real temporary worktrees."""
from __future__ import annotations

import io
import json
import os
import subprocess
import sys
import tempfile
import tomllib
import unittest
from pathlib import Path
from unittest.mock import patch

HARNESS = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(HARNESS))


def git(root, *args):
    return subprocess.run(
        ["git", "-C", str(root), *args], check=True, capture_output=True
    ).stdout


def write(root, name, content):
    dest = root / name
    dest.parent.mkdir(parents=True, exist_ok=True)
    dest.write_bytes(content if isinstance(content, bytes) else content.encode())
    return dest


def command(host, alias, subcommand):
    return f'git -c "alias.{alias}=!sh .harness/launch {subcommand} {host}" {alias}'


def old_registrations(host):
    session = {"type": "command", "command": command(host, "map-doctor", "doctor session-start")}
    pre = {"type": "command", "command": command(host, "map-pretool", "hook pre-tool-use")}
    if host == "antigravity":
        return {"harness-doctor": {"SessionStart": [session]},
                "verify-before-commit": {"PreToolUse": [{"matcher": "run_command", "hooks": [pre]}]}}
    group = {"hooks": [pre]}
    if host == "claude":
        group["matcher"] = "Bash|PowerShell"
    return {"hooks": {"SessionStart": [{"matcher": "startup|clear|fork", "hooks": [session]}],
                      "PreToolUse": [group]}}


def registrations(host):
    return json.loads((HARNESS / "hooks" / (host + ".json")).read_text())


class DoctorTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name) / "fixture"
        self.root.mkdir()
        git(self.root, "init", "-q")
        self.put("AGENTS.md", "Run python3 .harness doctor check, then sync.\n")
        roles = []
        for name in ("issue-triage", "reviewer", "verifier"):
            role = {"name": name, "description": "Exercise " + name,
                    "claudeTools": ["Read"], "antigravityTools": ["read_file"]}
            if name == "verifier":
                role["claudeTools"].append("Bash")
                role["antigravityTools"].append("run_command")
            else:
                role["codexEvidenceOnly"] = True
            roles.append(role)
            self.put(f".harness/agents/{name}.md", "Review these files.\n")
        rules = [{"name": "source", "paths": ["Makefile", "src/**"]},
                 {"name": "storage", "paths": ["src/**/io*.go"]}]
        self.put(".harness/manifest.json", json.dumps({"skills": ["example"], "rules": rules, "agents": roles}))
        self.put(".harness/rules/source.md", "Source rule.\n")
        self.put(".harness/rules/storage.md", "Storage rule.\n")
        self.put(".harness/skills/example/SKILL.md", "---\nname: example\ndescription: Run it\n---\nRun.\n")
        self.put(".harness/skills/example/assets/binary", bytes(range(256)))
        for host in ("claude", "codex", "antigravity"):
            self.put(f".harness/hooks/{host}.json", json.dumps(registrations(host)))
        self.put(".harness/verify/checks.json", '{"version": 1, "checks": []}')
        self.put(".harness/verify/gate.json", '{"mode": "enforce"}')
        from doctor import COMMON_MODULES
        for file in (*COMMON_MODULES, "triage.py"):
            self.put(".harness/" + file, "")
        self.put(".harness/launch", "#!/bin/sh\n").chmod(0o755)
        git(self.root, "add", "--chmod=+x", "--", ".harness/launch")

    def put(self, name, content):
        return write(self.root, name, content)

    def call(self, code, *args, cwd=None):
        import doctor
        out = io.StringIO()
        self.assertEqual(doctor.run(cwd or self.root, list(args), out), code, out.getvalue())
        return out.getvalue()

    def test_start_receipt_on_a_windows_code_page(self):
        import doctor
        self.call(0, "sync")
        self.root = self.root.rename(self.root.parent / "é中")
        raw = io.BytesIO()
        pipe = io.TextIOWrapper(raw, encoding="cp1252")
        self.assertEqual(doctor.run(self.root, ["session-start", "claude"], pipe), 0)
        pipe.flush()
        receipt = json.loads(raw.getvalue().decode("utf-8"))
        self.assertIn(str(self.root), receipt["hookSpecificOutput"]["additionalContext"])
        cli = [sys.executable, str(HARNESS), "doctor", "check"]
        env = dict(os.environ, PYTHONIOENCODING="cp1252:strict")
        result = subprocess.run(cli, cwd=self.root, env=env, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(str(self.root), result.stdout.decode("utf-8"))

    def test_workflow(self):
        self.assertIn("missing", self.call(1, "check"))
        self.call(0, "sync")
        self.call(0, "check")
        self.assertEqual((self.root / ".agents/skills/example/assets/binary").read_bytes(), bytes(range(256)))
        self.assertFalse(tomllib.loads((self.root / ".codex/agents/reviewer.toml").read_text())["features"]["shell_tool"])
        self.put(".codex/agents/reviewer.toml", "model = 'different'")
        self.call(0, "check", "--host", "claude")
        self.assertIn(".codex/agents/reviewer.toml", self.call(1, "check"))
        self.call(0, "sync")
        self.call(0)
        self.assertEqual(self.call(0, "rules", "examples/Makefile"), "")
        found = self.call(0, "rules", r"..\..\src\io.go", "../../src/new/io_v2.go",
                          cwd=self.root / ".harness/rules")
        self.assertEqual(found, ".harness/rules/source.md\nSource rule.\n.harness/rules/storage.md\nStorage rule.\n")
        self.assertIn("outside", self.call(1, "rules", "../outside"))

    def test_receipts_conflicts_and_preflight(self):
        self.call(0, "sync")
        for host, file in (("claude", ".claude/settings.json"), ("codex", ".codex/hooks.json"),
                           ("antigravity", ".agents/hooks.json")):
            original = (self.root / file).read_text()
            for bad in ("{", '{"hooks":{}, "hooks":{}}',
                        original.replace("doctor session-start", "doctor unexpected")):
                with self.subTest(host=host, input=bad[:35]):
                    self.put(file, bad)
                    role = self.put(".agents/agents/reviewer.md", "untouched until conflicts resolved\n")
                    receipt = json.loads(self.call(0, "session-start", host))
                    if host == "antigravity":
                        msg = receipt["injectSteps"][0]["systemMessage"]["systemMessage"]
                    else:
                        event = receipt["hookSpecificOutput"]
                        self.assertEqual(event["hookEventName"], "SessionStart")
                        msg = event["additionalContext"]
                    self.assertIn("harness-doctor: FAIL", msg)
                    self.assertIn(file, msg)
                    self.call(1, "sync")
                    self.assertEqual((self.root / file).read_text(), bad)
                    self.assertEqual(role.read_text(), "untouched until conflicts resolved\n")
            self.put(file, original)
            self.call(0, "sync")
            self.assertIn("harness-doctor: OK", self.call(0, "session-start", host))
        self.call(2, "check", "--host", "unknown")

    def test_upgrade_exact_old_registrations_and_preserve_json_numbers(self):
        for host, out in (("claude", ".claude/settings.json"), ("codex", ".codex/hooks.json"),
                          ("antigravity", ".agents/hooks.json")):
            old = json.dumps(old_registrations(host)).replace("sh .harness/launch doctor session-start",
                        "go run ./tools/harnessdoctor session-start").replace(
                        "sh .harness/launch hook pre-tool-use", "go run ./tools/harnesshook")
            if host == "claude":
                old = old.replace('{', '{"precision":0.12345678901234567890123,"empty":[],', 1)
            self.put(out, old)
        self.assertIn(".codex/hooks.json", self.call(1, "check"))
        self.call(0, "sync")
        self.call(0, "check")
        self.assertIn("0.12345678901234567890123", (self.root / ".claude/settings.json").read_text())
        self.assertEqual(json.loads((self.root / ".claude/settings.json").read_text())["empty"], [])
        for path in (".claude/settings.json", ".agents/hooks.json", ".codex/hooks.json"):
            self.assertNotIn("go run", (self.root / path).read_text())
        unknown = json.dumps(registrations("codex")).replace("sh .harness/launch hook pre-tool-use", "go run ./tools/custom")
        old = self.put(".codex/hooks.json", unknown)
        original = old.read_bytes()
        self.call(1, "sync")
        self.assertEqual(old.read_bytes(), original)

    def test_recover_claude_settings_from_index_then_head(self):
        file = ".claude/settings.json"
        self.put(file, '{"permissions":{"deny":["Read(./.env)"]},"custom-number":42}')
        self.call(0, "sync")
        original = (self.root / file).read_bytes()
        git(self.root, "add", file)
        (self.root / file).unlink()
        self.call(0, "sync")
        self.assertEqual((self.root / file).read_bytes(), original)
        git(self.root, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid",
            "commit", "-qm", "settings fixture")
        git(self.root, "rm", "-q", "--", file)
        self.call(0, "sync")
        self.assertEqual((self.root / file).read_bytes(), original)

    def test_leaf_and_directory_links_and_concurrent_changes(self):
        from doctor import compare
        from catalog import manifest
        if os.name != "nt":
            target = Path(self.tmp.name) / "outside.txt"
            target.write_text("preserve\n")
            self.put(".agents/skills/example/file", b"").unlink()
            (self.root / ".agents/skills/example/file").symlink_to(target)
            self.assertIn("linked", self.call(1, "sync"))
            self.assertEqual(target.read_text(), "preserve\n")
            (self.root / ".agents/skills/example/file").unlink()
        self.call(0, "sync")
        src = self.root / ".harness/hooks/claude.json"
        changed = json.loads(src.read_text())
        changed["hooks"]["SessionStart"][0]["hooks"][0]["timeout"] = 35
        src.write_text(json.dumps(changed))
        changes, conflicts, _ = compare(self.root, "claude", manifest(self.root))
        self.assertFalse(conflicts)
        self.assertEqual([c.name for c in changes], [".claude/settings.json"])
        extra = self.put(".claude/settings.json", '{"local":"edited after preflight"}')
        with self.assertRaisesRegex(ValueError, "changed during sync"):
            changes[0].apply(self.root)
        self.assertIn("edited after preflight", extra.read_text())

    def test_sources_root_guidance_and_attachments(self):
        self.call(0, "sync")
        original = (self.root / "AGENTS.md").read_bytes()
        for path, text, diagnostic in (
            ("AGENTS.md", "line\n" * 201, "200"),
            ("AGENTS.md", "doctor check\n", "sync"),
            ("AGENTS.md", original.decode() + "[missing](./absent.md)", "absent.md"),
            (".agents/skills/local/SKILL.md", "local workflow\n", "unregistered adapter"),
            (".claude/CLAUDE.md", "shadowing\n", "competing project instructions"),
            (".harness/agents/extra.md", "new role\n", "entries differ"),
            (".harness/rules/storage.md", "[missing](../absent.md)", "absent.md"),
        ):
            with self.subTest(path=path, diagnostic=diagnostic):
                file = self.root / path
                before = file.read_bytes() if file.exists() else None
                self.put(path, text)
                self.assertIn(diagnostic, self.call(1, "sync"))
                if before is None:
                    file.unlink()
                else:
                    file.write_bytes(before)
        for name in ("__main__.py", "hook.py", "commands.py", "gates.py", "verify/gate.json", "verify/checks.json", "launch"):
            file = self.root / ".harness" / name
            moved = file.with_suffix(".saved")
            file.rename(moved)
            self.assertIn(name, self.call(1, "check"))
            moved.rename(file)
        if os.name == "nt":
            git(self.root, "update-index", "--chmod=-x", ".harness/launch")
        else:
            (self.root / ".harness/launch").chmod(0o644)
        self.assertIn("executable permission", self.call(1, "check"))

    def test_role_schema_and_native_toml(self):
        catalog = self.root / ".harness/manifest.json"
        original = catalog.read_text()
        for name in ("issue-triage", "reviewer", "verifier"):
            with self.subTest(name=name):
                document = json.loads(original)
                document["agents"] = [a for a in document["agents"] if a["name"] != name]
                catalog.write_text(json.dumps(document))
                self.assertIn(name, self.call(1, "check"))
        for name, update, why in (
            ("reviewer", {"codexEvidenceOnly": False}, "evidence-only"),
            ("issue-triage", {"claudeTools": ["Bash"]}, "read-only"),
            ("verifier", {"antigravityTools": ["read_file"]}, "command tool"),
            ("reviewer", {"model": "alternate"}, "model"),
        ):
            with self.subTest(name=name, update=update):
                document = json.loads(original)
                next(a for a in document["agents"] if a["name"] == name).update(update)
                catalog.write_text(json.dumps(document))
                self.assertIn(why, self.call(1, "check"))
        catalog.write_text(original)
        body = 'Check "two" paths C:\\path.\nPreserve DEL (\x7f), tabs\t, λ and 🚀.\n'
        self.put(".harness/agents/reviewer.md", body)
        self.call(0, "sync")
        role = tomllib.loads((self.root / ".codex/agents/reviewer.toml").read_text())
        self.assertEqual(role["developer_instructions"], body)
        self.assertNotIn("model", role)
        self.assertEqual(role["features"], dict.fromkeys(("shell_tool", "apps", "plugins", "request_permissions_tool"), False))
        self.assertIn("tools: Read", (self.root / ".claude/agents/reviewer.md").read_text())
        self.assertIn('tools: ["read_file"]', (self.root / ".agents/agents/reviewer.md").read_text())

    def test_skill_frontmatter_and_mode(self):
        for keys, diagnostic in (
            ("""'name': example\n"description": chosen""", ""),
            ("name: example\ndescription: a\n'model': pinned", "model"),
            ('name: other\n"name": example\ndescription: a', "duplicate"),
            (r'"eff\u006frt": low' + "\nname: example\ndescription: a", "effort"),
        ):
            with self.subTest(keys=keys):
                self.put(".harness/skills/example/SKILL.md", "---\n" + keys + "\n---\nTest.\n")
                self.assertIn(diagnostic, self.call(1 if diagnostic else 0, "sync"))
        self.put(".harness/skills/example/SKILL.md", "---\nname: example\ndescription: go\n---\nRun.\n")
        path = ".harness/skills/example/run.sh"
        self.put(path, "#!/bin/sh\n").chmod(0o755)
        if os.name == "nt":
            git(self.root, "add", "--chmod=+x", path)
            self.assertIn("git add --chmod=+x", self.call(1, "sync"))
            git(self.root, "add", "--chmod=+x", ".agents/skills/example/run.sh", ".claude/skills/example/run.sh")
        self.call(0, "sync")
        self.call(0, "check")
        if os.name != "nt":
            self.assertTrue(os.access(self.root / ".agents/skills/example/run.sh", os.X_OK))

    def test_linked_checkout_ignores_inherited_git_paths(self):
        git(self.root, "add", ".")
        git(self.root, "-c", "user.name=fixture", "-c", "user.email=f@example.invalid", "commit", "-qm", "fixture")
        linked = Path(self.tmp.name) / "linked tree"
        git(self.root, "worktree", "add", "--quiet", "--detach", str(linked))
        nested = linked / ".harness/skills"
        with patch.dict(os.environ, {"GIT_DIR": str(self.root / ".git"), "GIT_WORK_TREE": str(self.root),
                                     "GIT_INDEX_FILE": str(self.root / ".git/index")}):
            self.call(0, "sync", cwd=nested)
            self.call(0, "check", cwd=nested)
            self.assertIn("outside", self.call(1, "rules", str(self.root / "Makefile"), cwd=nested))
            self.assertIn("Storage rule", self.call(0, "rules", "../../src/io.go", cwd=nested))
        self.assertFalse((self.root / ".agents").exists())

    def test_codex_native_toml_settings(self):
        self.call(0, "sync")
        path = ".codex/config.toml"
        for value, problem in (
            ("[agents.reviewer]\nconfig_file = 'other'", ".codex/agents/reviewer.toml"),
            ('agents . "revi\\u0065wer" . shell_tool = true', ".codex/agents/reviewer.toml"),
            ("agents = { verifier = {} }", ".codex/agents/verifier.toml"),
            ("agents.default_subagent_reasoning_effort = 'low'", "overrides inheritance"),
            ("[features]\nmulti_agent = false", "disables required subagents"),
            ("[agents]\nenabled = false\n[features.multi_agent_v2]\nenabled = false", "disables required subagents"),
            ("features = { hooks = false }", "features.hooks"),
            ("[[hooks.SessionStart]]\nmatcher='fork'", "unregistered project hook"),
            ('model = "inva\\qlid"', "invalid TOML"),
            ("local = 1\r\nlocal = 2\r\n", "invalid TOML"),
        ):
            with self.subTest(text=value):
                file = self.put(path, value)
                before = file.read_bytes()
                self.assertIn(problem, self.call(1, "sync"))
                self.assertIn(path, self.call(0, "session-start", "codex"))
                self.assertEqual(file.read_bytes(), before)
                self.call(0, "check", "--host", "claude")
        for value in ("agents.enabled = false\nfeatures.multi_agent_v2.enabled = true",
                      "[features]\nmulti_agent=false\nmulti_agent_v2=true",
                      'model="dev"\n[agents."reviewer.local"]\ndescription="example"\n[hooks.state."a.b"]\nenabled=true'):
            self.put(path, value)
            self.call(0, "check")

    def test_claude_inheritance(self):
        self.call(0, "sync")
        file = self.root / ".claude/settings.json"
        baseline = json.loads(file.read_text())
        for key, value in (("CLAUDE_CODE_SUBAGENT_MODEL", "pinned"),
                           ("CLAUDE_CODE_SUBAGENT_EFFORT", "low"),
                           ("CLAUDE_CODE_SUBAGENT_MODEL_FORCE", 1)):
            with self.subTest(key=key):
                baseline["env"] = {key: value}
                file.write_text(json.dumps(baseline))
                self.assertIn(key, self.call(1, "sync"))
                self.assertEqual(json.loads(file.read_text())["env"][key], value)
        baseline["env"] = {"CLAUDE_CODE_SUBAGENT_MODEL": "inherit", "CLAUDE_CODE_EFFORT_LEVEL": "high"}
        baseline["model"] = "development"
        file.write_text(json.dumps(baseline))
        self.call(0, "sync")
        self.assertEqual(json.loads(file.read_text()), baseline)

    def test_optional_and_required_command_fields(self):
        from registry import codex_fields, validate
        for field, values in {
            "async": [None, "false", 1],
            "commandWindows": [False], "command_windows": [False], "statusMessage": [None, False],
            "timeout": [-1, "19", True, 1.0, 2**63, 2**64],
            "additionalContextLimit": [0.5, -1, 2**63, 2**64],
        }.items():
            for value in values:
                with self.subTest(optional=field, value=value):
                    doc = registrations("codex")
                    handlers = doc["hooks"]["PreToolUse"][0]["hooks"]
                    handlers.append({"type": "command", "command": "echo optional", field: value})
                    for canonical in (False, True):
                        if field == "statusMessage" and value is None:
                            validate("codex", doc, canonical=canonical, proof=True)
                        else:
                            with self.assertRaisesRegex(ValueError, field):
                                validate("codex", doc, canonical=canonical, proof=True)
        codex_fields("SessionEnd", {"timeout": 2**64 - 1})
        codex_fields("Stop", {"additionalContextLimit": 2 * sys.maxsize + 1})
        for event in ("SessionStart", "PreToolUse"):
            for host in ("claude", "codex"):
                for key in ("async", "asyncRewake"):
                    with self.subTest(required=event, host=host, key=key):
                        doc = registrations(host)
                        handler = doc["hooks"][event][0]["hooks"][0]
                        handler[key] = True
                        with self.assertRaisesRegex(ValueError, key):
                            validate(host, doc, canonical=True, proof=True)
            for key in ("command_windows", "commandWindows"):
                doc = registrations("codex")
                handler = doc["hooks"][event][0]["hooks"][0]
                handler[key] = handler["command"]
                validate("codex", doc, canonical=True, proof=True)
                handler[key] = "another program"
                with self.assertRaisesRegex(ValueError, key):
                    validate("codex", doc, canonical=True, proof=True)
            with self.assertRaisesRegex(ValueError, "command_windows"):
                codex_fields(event, {"commandWindows": None, "command_windows": None})

    def test_sync_preserves_auxiliary_command_and_preflights_invalid_configs(self):
        src, dst = ".harness/hooks/codex.json", ".codex/hooks.json"
        doc = registrations("codex")
        optional = {"type": "command", "command": "echo optional", "async": True, "timeout": 8,
                    "commandWindows": "echo optional windows"}
        doc["hooks"]["PreToolUse"][0]["hooks"].append(optional)
        self.put(src, json.dumps(doc))
        self.call(0, "sync")
        original = json.dumps(doc)
        for file, field, value in ((src, "async", "false"), (dst, "timeout", 12.5),
                                   (dst, "commandWindows", "local override")):
            with self.subTest(file=file, field=field):
                broken = json.loads(original)
                broken["hooks"]["PreToolUse"][0]["hooks"][1][field] = value
                before = self.put(file, json.dumps(broken)).read_bytes()
                self.assertIn(file, self.call(1, "sync"))
                self.assertIn(file, self.call(0, "session-start", "codex"))
                self.assertEqual(before, (self.root / file).read_bytes())
                self.put(file, original)
        for file in (src, dst):
            self.put(file, json.dumps({"disableAllHooks": True, **doc}))
            self.assertIn("disableAllHooks", self.call(1, "sync"))
            self.put(file, original)

    def test_required_callbacks_and_matchers(self):
        from registry import validate
        for host in ("claude", "codex", "antigravity"):
            for kind in ("omit pre", "narrow pre", "alias drift", "omit start"):
                doc = registrations(host)
                group = doc["verify-before-commit"] if host == "antigravity" else doc["hooks"]
                first = doc["harness-doctor"] if host == "antigravity" else doc["hooks"]
                if kind == "omit pre":
                    del group["PreToolUse"]
                elif kind == "narrow pre":
                    group["PreToolUse"][0]["matcher"] = "Read"
                elif kind == "omit start":
                    del first["SessionStart"]
                else:
                    handler = group["PreToolUse"][0]["hooks"][0]
                    handler["command"] = handler["command"].replace("map-pretool", "status")
                with self.subTest(host=host, issue=kind), self.assertRaises(ValueError):
                    validate(host, doc, canonical=True, proof=True)
        for matcher in ("resume", "startup"):
            doc = registrations("codex")
            doc["hooks"]["SessionStart"][0]["matcher"] = matcher
            with self.assertRaisesRegex(ValueError, "excludes new sessions"):
                validate("codex", doc, canonical=True, proof=True)
        for disabled in (False, "true", "false", None):
            doc = registrations("antigravity")
            doc["harness-doctor"]["enabled"] = disabled
            with self.assertRaisesRegex(ValueError, "canonical hook"):
                validate("antigravity", doc, canonical=True, proof=True)

    def test_registry_matching_assigns_each_existing_handler_once(self):
        from registry import registered_shape
        h = {"command": "read", "type": "command"}
        timed = {**h, "timeout": 30}
        self.assertTrue(registered_shape([h, timed], [timed, h]))
        self.assertTrue(registered_shape([h], [timed]))
        self.assertFalse(registered_shape([timed, timed], [h, timed]))

    if os.name == "nt":
        def test_windows_junction_and_short_paths(self):
            import ctypes
            from ctypes import wintypes
            source = self.put("src/internal/io.go", "source\n").parent
            alias = Path(self.tmp.name) / "entry"
            subprocess.run(["cmd.exe", "/d", "/c", "mklink", "/J", str(alias), str(source)], check=True)
            try:
                for name in ("io.go", "planned/io.go"):
                    self.assertIn("Storage rule", self.call(0, "rules", name, cwd=alias))
            finally:
                alias.rmdir()
            short_name = ctypes.windll.kernel32.GetShortPathNameW
            short_name.argtypes = [wintypes.LPCWSTR, wintypes.LPWSTR, wintypes.DWORD]
            size = short_name(str(self.root), None, 0)
            self.assertGreater(size, 0)
            buf = ctypes.create_unicode_buffer(size)
            self.assertGreater(short_name(str(self.root), buf, size), 0)
            short = Path(buf.value)
            for cwd, other in ((short, self.root), (self.root, short)):
                self.assertIn("Storage rule", self.call(0, "rules", str(other / "src/new/io.go"), cwd=cwd))


if __name__ == "__main__":
    unittest.main()
