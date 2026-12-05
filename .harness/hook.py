"""Translate project tool events to native Claude, Codex and Antigravity decisions."""

from dataclasses import dataclass
import json
import os
from pathlib import Path
import sys

import commands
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


def main(argv):
    if argv[:1] == ["triage-read"]:
        import triage
        return triage.read_main(argv[1:])
    if argv == ["triage-guard", "claude"]:
        import triage
        return triage.guard(sys.stdin.buffer, Path.cwd())
    if len(argv) != 2 or argv[0] not in {"pre-tool-use", "post-tool-use", "stop"} or argv[1] not in HOSTS:
        print("usage: hook {pre-tool-use,post-tool-use,stop} HOST | triage-read ARGS | triage-guard claude", file=sys.stderr)
        return 2
    import gates
    try:
        payload = json_object(sys.stdin.buffer.read())
    except (ValueError, OSError) as error:
        return gates.respond(argv[0], argv[1], f"Invalid native event: {error}")
    return gates.main(argv[0], argv[1], payload, ROOT)
