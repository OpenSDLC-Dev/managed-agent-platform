"""Project catalog, scoped rules, native role formats and skill projections."""
from __future__ import annotations

import json
import re
import tomllib
from dataclasses import dataclass
from pathlib import Path

from doctor_fs import check_links, clean_text, files, read, safe_path, scoped_path
from registry import REGISTRIES, json_object


MANIFEST = ".harness/manifest.json"
SLUG = re.compile(r"[a-z0-9][a-z0-9-]*")
TOOL = re.compile(r"[A-Za-z][A-Za-z0-9_-]*")
ROLE_PATHS = {"claude": ".claude/agents", "codex": ".codex/agents", "antigravity": ".agents/agents"}


def glob(pattern: str) -> re.Pattern:
    if (not isinstance(pattern, str) or any(p in ("", ".", "..") for p in pattern.split("/"))
            or any(c in pattern for c in "\\:,{}[]\x00")):
        raise ValueError(f"invalid rule path pattern {pattern!r}")
    pieces = {"**/": "(?:[^/]+/)*", "**": ".*", "*": "[^/]*", "?": "[^/]"}
    return re.compile("".join(pieces[token] if token in pieces else re.escape(token)
                              for token in re.findall(r"\*\*/|\*\*|\*|\?|[^*?]+", pattern)))


def _schema(table, required: set[str], optional=()):
    if not isinstance(table, dict):
        raise ValueError("expected object")
    extra, missing = table.keys() - required - set(optional), required - table.keys()
    if extra:
        raise ValueError(f"unknown field {sorted(extra)[0]!r}")
    if missing:
        raise ValueError(f"missing field {sorted(missing)[0]!r}")


def _names(items, pattern, what, *, optional=False):
    if (not isinstance(items, list) or (not items and not optional) or
            any(not isinstance(x, str) or not pattern.fullmatch(x) for x in items)):
        raise ValueError(f"invalid {what} list {items!r}")
    if len(set(items)) != len(items):
        raise ValueError(f"duplicate {what} entry")


def _role(role):
    _schema(role, {"name", "description", "claudeTools", "antigravityTools"},
            {"claudeBashGuard", "codexEvidenceOnly"})
    if not isinstance(role["description"], str) or not role["description"].strip():
        raise ValueError("role needs a description")
    name = role["name"]
    for host in ("claudeTools", "antigravityTools"):
        _names(role[host], TOOL, f"{name} {host}")
    for flag in ("claudeBashGuard", "codexEvidenceOnly"):
        if type(role.get(flag, False)) is not bool:
            raise ValueError(f"{flag} must be a boolean")
    guard = role.get("claudeBashGuard", False)
    if guard and "Bash" not in role["claudeTools"]:
        raise ValueError(f"{name} has a Bash guard without the Bash tool")
    if name == "verifier" and (role.get("codexEvidenceOnly") or "Bash" not in role["claudeTools"]
                               or "run_command" not in role["antigravityTools"]):
        raise ValueError("verifier needs a command tool on each host")
    if name in ("issue-triage", "reviewer"):
        allowed = {"Read", "Grep", "Glob"}
        if name == "issue-triage" and guard:
            allowed.add("Bash")
        if not role.get("codexEvidenceOnly") or set(role["antigravityTools"]) != {"read_file"} or not set(role["claudeTools"]) <= allowed:
            raise ValueError(f"{name} needs an evidence-only role with native read-only tools")


def manifest(root: Path) -> dict:
    try:
        data = json_object(read(root, MANIFEST))
        _schema(data, {"skills", "rules", "agents"})
        for key in data:
            if not isinstance(data[key], list):
                raise ValueError(f"{key} must be a list")
        for rule in data["rules"]:
            _schema(rule, {"name", "paths"})
            if not isinstance(rule["paths"], list) or not rule["paths"]:
                raise ValueError(f"rule {rule['name']} has no path patterns")
            for path in rule["paths"]:
                glob(path)
        for role in data["agents"]:
            _role(role)
        for key, values in data.items():
            names = values if key == "skills" else [entry["name"] for entry in values]
            _names(names, SLUG, key, optional=key in ("skills", "rules"))
            if key == "agents":
                missing = {"issue-triage", "reviewer", "verifier"} - set(names)
                if missing:
                    raise ValueError(f"register required role {sorted(missing)[0]}")
            folder = safe_path(root, f".harness/{key}")
            expected = sorted(names if key == "skills" else (name + ".md" for name in names))
            actual = sorted(item.name for item in folder.iterdir()) if folder.exists() else []
            if actual != expected:
                raise ValueError(f"{folder}: entries differ from registered {key} {expected}")
    except ValueError as error:
        raise ValueError(f"{MANIFEST}: {error}") from error
    return data


def rules(root: Path, cwd: Path, paths: list[str], data: dict) -> list[str]:
    names = [scoped_path(cwd, root, path) for path in paths]
    return sorted(f".harness/rules/{rule['name']}.md" for rule in data["rules"]
                  if any(glob(p).fullmatch(name) for p in rule["paths"] for name in names))


def literal(value) -> str:
    # JSON strings and arrays are also YAML values. Match the original renderer's
    # escaping so regenerating unrelated frontmatter produces identical bytes.
    result = json.dumps(value, ensure_ascii=False, separators=(",", ":"))
    for char in ("<", ">", "&", "\u2028", "\u2029"):
        result = result.replace(char, f"\\u{ord(char):04x}")
    return result


def role_text(role: dict, host: str, body: str) -> str:
    name = role["name"]
    if host == "codex":
        values = {"name": name, "description": role["description"], "developer_instructions": body}
        lines = []
        for key, value in values.items():
            string = json.dumps(value, ensure_ascii=False).replace("\x7f", "\\u007f")
            lines.append(f"{key} = {string}")
        if role.get("codexEvidenceOnly"):
            lines.extend(["", "[features]", "shell_tool = false", "apps = false",
                          "plugins = false", "request_permissions_tool = false"])
            values["features"] = dict.fromkeys(("shell_tool", "apps", "plugins", "request_permissions_tool"), False)
        text = "\n".join(lines) + "\n"
        if tomllib.loads(text) != values:
            raise ValueError(f"{name}: generated Codex role does not round-trip")
        return text
    lines = ["---", f"name: {name}", "description: " + literal(role["description"]), "model: inherit"]
    if host == "claude":
        lines.append("tools: " + ", ".join(role["claudeTools"]))
        if role.get("claudeBashGuard"):
            lines += ["hooks:", "  PreToolUse:", "    - matcher: Bash", "      hooks:", "        - type: command",
                      "          command: " + literal('"$CLAUDE_PROJECT_DIR"/.harness/launch hook triage-guard claude')]
    else:
        lines += ["tools: " + literal(role["antigravityTools"]), "mainAgent: false", "subagent: true"]
    return "\n".join(lines) + "\n---\n\n" + body


def skill_header(name: str, contents: bytes) -> None:
    text = contents.decode("utf-8").replace("\r\n", "\n")
    header, sep, body = text.removeprefix("---\n").partition("\n---\n")
    if not text.startswith("---\n") or not sep or not body.strip():
        raise ValueError("expected skill frontmatter and a nonempty body")
    fields = {}
    for line in header.splitlines():
        key, colon, value = line.partition(":")
        if not colon or line.startswith((" ", "\t", "#")):
            continue
        key = key.strip()
        if key.startswith('"'):
            key = json.loads(key)
        elif key.startswith("'") and key.endswith("'"):
            key = key[1:-1].replace("''", "'")
        if key in fields:
            raise ValueError(f"duplicate skill frontmatter key {key!r}")
        fields[key] = value.strip().strip("'\042")
    if fields.get("name") != name or not fields.get("description"):
        raise ValueError(f"expected skill name {name!r} and a description")
    for forbidden in ("model", "effort", "model_reasoning_effort"):
        if forbidden in fields:
            raise ValueError(f"remove the {forbidden} override so the skill inherits its session")


@dataclass(frozen=True)
class Output:
    data: bytes
    source: str = ""  # Preserve both contents and executable bit of skill resources.


def render(root: Path, host: str | None, data: dict) -> dict[str, Output]:
    result = {}
    for skill in data["skills"]:
        prefix = f".harness/skills/{skill}"
        paths = files(root, prefix)
        entry = f"{prefix}/SKILL.md"
        if entry not in paths:
            raise ValueError(f"missing {entry}")
        for src in paths:
            content = read(root, src)
            if src == entry:
                try:
                    skill_header(skill, content)
                except ValueError as error:
                    raise ValueError(f"{src}: {error}") from error
            if src.endswith(".md"):
                check_links(root, src, content.decode())
            rel = src.removeprefix(".harness/")
            if host in (None, "claude"):
                result[".claude/" + rel] = Output(content, src)
            if host != "claude":
                result[".agents/" + rel] = Output(content, src)
    for rule in data["rules"]:
        rel = f"rules/{rule['name']}.md"
        source = ".harness/" + rel
        body = clean_text(root, source)
        check_links(root, source, body)
        if host in (None, "claude"):
            header = "---\npaths: " + literal(rule["paths"]) + "\n---\n\n"
            result[".claude/" + rel] = Output((header + body).encode())
        if host in (None, "antigravity"):
            header = "---\ntrigger: glob\nglobs: " + literal(",".join(rule["paths"])) + "\n---\n\n"
            result[".agents/" + rel] = Output((header + body).encode())
    for role in data["agents"]:
        source = f".harness/agents/{role['name']}.md"
        body = clean_text(root, source)
        check_links(root, source, body)
        if body.startswith("---\n"):
            raise ValueError(f"{source}: role frontmatter belongs in the manifest")
        for client in ((host,) if host else REGISTRIES):
            suffix = ".toml" if client == "codex" else ".md"
            target = f"{ROLE_PATHS[client]}/{role['name']}{suffix}"
            result[target] = Output(role_text(role, client, body).encode())
    return result
