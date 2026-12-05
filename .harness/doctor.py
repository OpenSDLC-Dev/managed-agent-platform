"""Check and synchronize this worktree's project agent adapters offline."""
from __future__ import annotations

import json
import os
import re
import stat
import sys
import tomllib
from pathlib import Path
from typing import TextIO

from catalog import Output, manifest, render, rules
from doctor_fs import (
    Change, Modes, check_links, clean_text, files, find_root, read, read_optional,
    recorded_settings, safe_path,
)
from registry import REGISTRIES, merge


COMMAND = "python3 .harness doctor"
COMMON_MODULES = ("__main__.py", "launch", "hook.py", "commands.py", "gates.py", "checks.py",
                  "verification.py", "snapshots.py", "proof_store.py")
COMPETING = (
    "CLAUDE.md", "GEMINI.md", "AGENTS.override.md", ".claude/CLAUDE.md", ".claude/AGENTS.md",
    ".agents/AGENTS.md", ".agents/GEMINI.md", ".agent/AGENTS.md", ".agent/GEMINI.md",
    "_agents/AGENTS.md", "_agents/GEMINI.md", "_agent/AGENTS.md", "_agent/GEMINI.md",
)


def check_guide(root: Path) -> None:
    text = clean_text(root, "AGENTS.md")
    if text.removesuffix("\n").count("\n") + 1 > 200:
        raise ValueError("AGENTS.md exceeds 200 physical lines")
    if ".harness doctor check" not in text or "sync" not in text:
        raise ValueError("AGENTS.md must explain python3 .harness doctor check and sync")
    for name in COMPETING:
        if os.path.lexists(root / name):
            raise ValueError(f"competing project instructions in {name}; maintain AGENTS.md")
    check_links(root, "AGENTS.md", text)


def check_codex_config(root: Path, catalog: dict) -> None:
    path = ".codex/config.toml"
    raw = read_optional(root, path)
    if raw is None:
        return
    try:
        settings = tomllib.loads(raw.decode())
        for name in ("features", "hooks", "agents"):
            if not isinstance(settings.get(name, {}), dict):
                raise ValueError(f"{name} must be a TOML table")
        features = settings.get("features", {})
        for key in ("codex_hooks", "hooks"):
            if features.get(key, True) is not True:
                raise ValueError(f"features.{key} must be true for project hooks")
        for key in settings.get("hooks", {}):
            if key != "state":
                raise ValueError(f"unregistered project hook hooks.{key}")
        agents = settings.get("agents", {})
        for role in catalog["agents"]:
            name = role["name"]
            if name in agents:
                raise ValueError(f"agents.{name} shadows .codex/agents/{name}.toml")
        for key in ("model", "model_reasoning_effort", "default_subagent_model", "default_subagent_reasoning_effort"):
            if key in agents:
                raise ValueError(f"agents.{key} overrides inheritance")
        enabled = features.get("multi_agent_v2")
        if isinstance(enabled, dict):
            enabled = enabled.get("enabled")
        if enabled is not True and (features.get("multi_agent") is False or agents.get("enabled") is False):
            raise ValueError("project configuration disables required subagents")
    except (tomllib.TOMLDecodeError, UnicodeDecodeError) as error:
        # A parse diagnostic must never quote project setting values.
        raise ValueError(f"{path}: invalid TOML; correct its syntax before syncing") from error
    except ValueError as error:
        raise ValueError(f"{path}: {error}") from error


def managed_trees(host: str | None) -> list[str]:
    trees = []
    if host in (None, "claude"):
        trees.extend((".claude/agents", ".claude/rules", ".claude/skills"))
    if host != "claude":
        trees.append(".agents/skills")
    if host in (None, "antigravity"):
        trees.extend((".agents/agents", ".agents/rules"))
    if host in (None, "codex"):
        trees.append(".codex/agents")
    return trees


def compare(root: Path, host: str | None, data: dict) -> tuple[list[Change], list[str], list[str]]:
    outputs = render(root, host, data)
    modes = Modes(root)
    modules = list(COMMON_MODULES)
    import checks
    checks.validate_policy(read(root, ".harness/verify/checks.json"))
    from registry import json_object
    gate = json_object(read(root, ".harness/verify/gate.json"))
    if set(gate) != {"mode"} or gate["mode"] not in ("enforce", "observe", "off"):
        raise ValueError(".harness/verify/gate.json: expected enforce, observe or off")
    if host in (None, "claude") and any(role.get("claudeBashGuard") for role in data["agents"]):
        modules.append("triage.py")
    for name in modules:
        read(root, ".harness/" + name)
    problems = []
    if not modes.executable(".harness/launch"):
        problems.append(".harness/launch: missing executable permission")
    for tree in managed_trees(host):
        if safe_path(root, tree).exists():
            for extra in sorted(set(files(root, tree)) - outputs.keys()):
                problems.append(f"{extra}: unregistered adapter; register the source or move the file explicitly")
    registry_before = {}
    for client in ((host,) if host else REGISTRIES):
        path = REGISTRIES[client]
        source = f".harness/hooks/{client}.json"
        try:
            src = read(root, source)
            old = read_optional(root, path)
            registry_before[path] = old
            if old is None and client == "claude":
                old = recorded_settings(root, path)
            outputs[path] = Output(merge(client, src, old, True))
        except (ValueError, OSError, re.error) as error:
            problems.append(f"{path} ({source}): {error}")
    changes = []
    index_fixes = []
    for name, output in sorted(outputs.items()):
        path = safe_path(root, name)
        before = read_optional(root, name)
        if name in registry_before and before != registry_before[name]:
            problems.append(f"{name} changed during sync; rerun check")
            continue
        mode = stat.S_IMODE(path.stat().st_mode) if before is not None else 0o644
        differs = before != output.data
        if output.source:
            required = modes.executable(output.source)
            actual = modes.executable(name) if before is not None or modes.index is not None else False
            if required:
                mode |= (mode & 0o444) >> 2 | 0o100
            else:
                mode &= ~0o111
            if required != actual:
                if modes.index is None:
                    differs = True
                else:
                    flag = "+x" if required else "-x"
                    index_fixes.append(f"{name}: stage the executable bit with git add --chmod={flag} -- \"{name}\"")
        elif before is not None:
            differs = before.replace(b"\r\n", b"\n") != output.data.replace(b"\r\n", b"\n")
        if differs:
            changes.append(Change(name, before, output.data, mode))
    return changes, sorted(problems), index_fixes


def run(cwd: Path, argv: list[str], out: TextIO, native_payload=None) -> int:
    args = argv or ["check"]
    action, *rest = args
    host = None
    if action == "check" and len(rest) == 2 and rest[0] == "--host" and rest[1] in REGISTRIES:
        host = rest[1]
    elif action == "session-start" and len(rest) == 1 and rest[0] in REGISTRIES:
        host = rest[0]
    elif not ((action in ("sync", "check") and not rest) or (action == "rules" and rest)):
        print(COMMAND + " [check [--host claude|codex|antigravity] | sync | rules <paths...> | session-start <host>]", file=out)
        return 2
    root = cwd
    problems = []
    try:
        root = find_root(cwd)
        data = manifest(root)
        if action == "rules":
            documents = [(name, read(root, name).decode().rstrip("\r\n")) for name in rules(root, cwd, rest, data)]
            for name, body in documents:
                print(name, body, sep="\n", file=out)
            return 0
        check_guide(root)
        if host in (None, "codex"):
            check_codex_config(root, data)
        changes, conflicts, index_fixes = compare(root, host, data)
        problems.extend(conflicts)
        if action == "sync" and not conflicts:
            for change in changes:
                change.apply(root)
        else:
            problems.extend(f"{change.name}: missing or differs from its source; run {COMMAND} sync"
                            for change in changes)
        problems.extend(index_fixes)
    except (ValueError, OSError, re.error, RuntimeError) as error:
        problems.append(str(error))
    token = None
    if action == "session-start" and native_payload is not None and not problems:
        try:
            from gates import start
            token = start(host, native_payload, root)
        except (OSError, ValueError, KeyError, TypeError) as error:
            problems.append(f"verification session registration failed: {error}")
    status = "FAIL" if problems else "OK"
    message = f"harness-doctor: {status} ({root})"
    if problems:
        message += "\n" + "\n".join(problems) + f"\nCorrect the reported source or conflict, then run {COMMAND} sync and {COMMAND} check."
    if action == "session-start":
        if token:
            message += f"\nVerification session: {token}. Use this token with verify --session."
        if host == "claude":
            message += "\nIf this worktree's AGENTS.md did not load, read it before working."
        if host == "antigravity":
            receipt = {"injectSteps": [{"systemMessage": {"systemMessage": message}}]}
        else:
            receipt = {"hookSpecificOutput": {"hookEventName": "SessionStart", "additionalContext": message}}
        print(json.dumps(receipt, sort_keys=True, separators=(",", ":")), file=out)
        return 0  # A failing hook process can make the client drop its diagnostic.
    print(message, file=out)
    return int(bool(problems))


def main(argv: list[str]) -> int:
    payload = None
    if len(argv) == 2 and argv[0] == "session-start" and not sys.stdin.isatty():
        from registry import json_object
        try:
            raw = sys.stdin.buffer.read()
            payload = json_object(raw) if raw.strip() else None
        except (OSError, ValueError):
            payload = {}  # Preserve the native diagnostic for a malformed startup event.
    return run(Path.cwd(), argv, sys.stdout, payload)
