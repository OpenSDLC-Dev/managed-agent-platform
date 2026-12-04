"""Translate project tool events to native Claude, Codex and Antigravity decisions."""

from dataclasses import dataclass
import json
import os
from pathlib import Path
import re
import sys

import commands
import legacy_stamp
from registry import json_object


ROOT = Path(__file__).resolve().parent.parent
HOSTS = ("claude", "codex", "antigravity")
SHELL_TOOLS = {"Bash", "PowerShell", "exec_command", "shell_command", "run_command"}
READ_TOOLS = {"read_file", "list_dir", "grep_files", "view_image"}


@dataclass(frozen=True)
class Event:
    tool: str
    role: str
    command: str
    cwd: Path | None
    session: str


def _field(doc, name):
    value = doc.get(name, "")
    if not isinstance(value, str):
        raise ValueError(f"expected a string field {name}")
    return value


def native_event(host, payload):
    if host not in HOSTS or not isinstance(payload, dict):
        raise ValueError("invalid native host or event")
    raw = _field(payload, "cwd")
    cwd = Path(raw) if raw else None
    if host == "antigravity":
        call = payload.get("toolCall", {})
        args = call.get("args", {})
        return Event(_field(call, "name"), "", _field(args, "CommandLine"), cwd,
                     _field(payload, "conversationId"))
    tool = _field(payload, "tool_name")
    # Codex permits arbitrary JSON arguments for other tools, including scalar strings.
    args = payload.get("tool_input")
    if not isinstance(args, dict):
        args = {}
    workdir = _field(args, "workdir")
    if workdir:
        cwd = commands.resolve_dir(cwd, workdir)
    elif host == "codex" and tool in SHELL_TOOLS:
        # The envelope cwd may differ from the shell cwd of a normalized call.
        cwd = None
    return Event(tool, _field(payload, "agent_type"), _field(args, "command") or _field(args, "cmd"),
                 cwd, _field(payload, "session_id"))


def _evidence_only(root, role):
    if role in ("reviewer", "issue-triage"):
        return True
    manifest = json.loads((root / ".harness/manifest.json").read_bytes())
    for agent in manifest["agents"]:
        if agent["name"] == role:
            return agent.get("codexEvidenceOnly", False)
    if "/" in role or "\\" in role or Path(role + ".toml").drive:
        return False
    # A project adapter may survive removal of its canonical manifest entry.
    return os.path.lexists(root / ".codex/agents" / (role + ".toml"))


def role_denial(host, event, root):
    if host == "codex" and event.role and _evidence_only(Path(root), event.role):
        if event.tool not in READ_TOOLS:
            return f"{event.role} accepts file evidence only. Request this evidence from the parent session."
    return None


def deny(host, reason):
    if host == "antigravity":
        return {"decision": "deny", "reason": reason}
    return {"hookSpecificOutput": {"hookEventName": "PreToolUse", "permissionDecision": "deny",
                                   "permissionDecisionReason": reason}}


def legacy_pre_tool(host, event, root):
    restriction = role_denial(host, event, root)
    if restriction or event.tool not in SHELL_TOOLS:
        return restriction
    mode = os.environ.get("VERIFY_GATE_MODE") or "observe"
    if mode == "off":
        return None
    targets = commands.commits(event.command, event.cwd)
    if not targets:
        return None
    if mode not in ("observe", "enforce"):
        print(f"verify-commit-gate: unknown VERIFY_GATE_MODE={mode}; falling back to observe", file=sys.stderr)
        mode = "observe"
    session = re.sub(r"[^A-Za-z0-9_.-]+", "_", event.session)[:64] or "default"
    prior = set()
    unknown_predecessor = False
    resets = set()
    for target in targets:
        directory = target.cwd
        identity = legacy_stamp.git_dir(directory) if directory and directory.is_dir() else None
        if identity is None:
            directory = root
            known = "unknown"
            unknown_predecessor = True
        elif identity in prior or unknown_predecessor:
            known = "changed"
        else:
            known = "known"
        prior.add(identity)
        reason, counter = legacy_stamp.check(directory, session, target.legacy_trailer, known, mode)
        if reason:
            return reason
        if counter is not None:
            resets.add(counter)
    for counter in resets:
        counter.unlink(missing_ok=True)
    return None


def main(argv):
    if argv[:1] == ["triage-read"]:
        import triage
        return triage.read_main(argv[1:])
    if argv == ["triage-guard", "claude"]:
        import triage
        return triage.guard(sys.stdin.buffer, Path.cwd())
    if len(argv) != 2 or argv[0] != "pre-tool-use" or argv[1] not in HOSTS:
        print("usage: hook pre-tool-use HOST | triage-read ARGS | triage-guard claude", file=sys.stderr)
        return 2
    host = argv[1]
    try:
        event = native_event(host, json_object(sys.stdin.buffer.read()))
        reason = legacy_pre_tool(host, event, ROOT)
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as exc:
        reason = f"Could not check platform tool policy: {exc}"
    if reason:
        print(json.dumps(deny(host, reason), separators=(",", ":")))
    return 0
