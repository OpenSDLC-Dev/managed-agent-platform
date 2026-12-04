"""Validation and lossless upgrades of the three native hook registries."""
from __future__ import annotations

import json
import re
import sys
from decimal import Decimal


REGISTRIES = {"claude": ".claude/settings.json", "codex": ".codex/hooks.json",
              "antigravity": ".agents/hooks.json"}
CALLBACKS = {
    "SessionStart": ("map-doctor", "doctor session-start"),
    "PreToolUse": ("map-pretool", "hook pre-tool-use"),
    "PostToolUse": ("map-posttool", "hook post-tool-use"),
    "Stop": ("map-stop", "hook stop"),
}


def _pairs(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"duplicate JSON key {key!r}")
        result[key] = value
    return result


def _invalid_constant(value):
    raise ValueError(f"invalid JSON constant {value}")


def json_object(raw: bytes) -> dict:
    result = json.loads(raw.decode("utf-8"), object_pairs_hook=_pairs, parse_float=Decimal,
                        parse_constant=_invalid_constant)
    if not isinstance(result, dict):
        raise ValueError("expected JSON object")
    return result


def command(host: str, event: str, *, legacy=False) -> str:
    alias, args = CALLBACKS[event]
    target = f"sh .harness/launch {args} {host}"
    if legacy:
        prior = {"SessionStart": "go run ./tools/harnessdoctor session-start",
                 "PreToolUse": "go run ./tools/harnesshook"}
        target = f"{prior[event]} {host}"
    return f'git -c "alias.{alias}=!{target}" {alias}'


def codex_fields(event: str, handler: dict) -> None:
    if "commandWindows" in handler and "command_windows" in handler:
        raise ValueError(f"{event}: duplicate commandWindows and command_windows fields")
    for key in ("commandWindows", "command_windows", "statusMessage"):
        value = handler.get(key)
        if value is not None and not isinstance(value, str):
            raise ValueError(f"{event}: {key} must be a string or null")
    if "async" in handler and type(handler["async"]) is not bool:
        raise ValueError(f"{event}: async must be a boolean")
    for key in ("timeout", "additionalContextLimit"):
        value = handler.get(key)
        if value is None:
            continue
        limit = 2**64 - 1 if key == "timeout" else 2 * sys.maxsize + 1
        if type(value) is not int or value < 0 or value > limit:
            raise ValueError(f"{event}: {key} must be an unsigned integer at most {limit} or null")
        # The native client hashes effective limits into a signed TOML integer.
        retained = (event != "SessionEnd" if key == "timeout" else
                    event in {"PreToolUse", "PostToolUse", "SessionStart", "UserPromptSubmit", "SubagentStart"})
        if retained and value >= 2**63:
            raise ValueError(f"{event}: {key} must fit in a signed 64-bit TOML integer")


def _required_options(host: str, event: str, handler: dict) -> None:
    for field in ("async", "asyncRewake"):
        if field in handler:
            if host == "codex" and field == "asyncRewake":
                raise ValueError(f"{event}: Codex does not support {field}")
            if handler[field] is not False:
                raise ValueError(f"{event} must run synchronously; omit {field} or set it to false")
    if host == "codex":
        for key in ("commandWindows", "command_windows"):
            if handler.get(key) not in (None, handler["command"]):
                raise ValueError(f"{event}: {key} must run the registered command on Windows")


def _covers_tools(host: str, matcher: str, extended: bool) -> bool:
    if matcher in ("", "*", ".*", "^.*$"):
        return True
    if host == "codex":
        return False  # New client/plugin tools must also reach the role guard.
    required = ["Bash", "PowerShell"] if host == "claude" else ["run_command"]
    if extended:
        required += ["Write", "Edit"] if host == "claude" else ["write_file", "edit_file"]
    if host == "antigravity":
        # Antigravity's matcher is a pipe-separated list of native tool names.
        return set(required).issubset(matcher.split("|")) if extended else matcher == "run_command"
    return all(re.fullmatch(matcher, tool) for tool in required)


def validate(host: str, doc: dict, *, canonical: bool, proof: bool) -> None:
    if host == "codex" or (host == "claude" and canonical):
        extra = doc.keys() - {"hooks"}
        if extra:
            raise ValueError(f"unregistered top-level key {sorted(extra)[0]!r} in {host} hook registry")
    required = ("SessionStart", "PreToolUse", "PostToolUse", "Stop") if proof else ("SessionStart", "PreToolUse")
    counts = dict.fromkeys(required, 0)
    def check_handlers(event, matcher, handlers):
        if not isinstance(handlers, list) or not handlers:
            raise ValueError(f"invalid {event} handler list")
        for handler in handlers:
            if not isinstance(handler, dict) or handler.get("type") != "command":
                raise ValueError(f"invalid {event} command handler")
            actual = handler.get("command")
            if not isinstance(actual, str) or not actual:
                raise ValueError(f"unregistered or malformed {event} command")
            if host == "codex":
                codex_fields(event, handler)
            if not canonical or event not in counts or actual != command(host, event):
                continue
            _required_options(host, event, handler)
            if event in ("PreToolUse", "PostToolUse") and not _covers_tools(host, matcher, proof):
                continue
            if event == "Stop" and matcher not in ("", "*", ".*", "^.*$"):
                raise ValueError("Stop must cover completion of the main session")
            counts[event] += 1

    def check_events(events):
        if not isinstance(events, dict):
            raise ValueError("hooks must be an object")
        for event, groups in events.items():
            if host == "antigravity":
                if event == "enabled":
                    if type(groups) is not bool or (canonical and not groups):
                        raise ValueError("invalid or disabled canonical hook")
                    continue
                if event in ("SessionStart", "Stop", "PreInvocation", "PostInvocation"):
                    check_handlers(event, "", groups)
                    continue
            if not isinstance(groups, list):
                raise ValueError(f"{event} must contain hook groups")
            for group in groups:
                if not isinstance(group, dict):
                    raise ValueError(f"invalid {event} hook group")
                matcher = group.get("matcher", "")
                if host == "codex" and event == "Stop" and matcher is None:
                    matcher = ""
                if not isinstance(matcher, str):
                    raise ValueError(f"invalid {event} matcher")
                if canonical and event == "SessionStart" and matcher not in ("*", ""):
                    sources = ("startup", "resume", "clear", "compact", "fork") if proof else ("startup", "clear", "fork")
                    if not all(re.search(matcher, value) for value in sources):
                        raise ValueError(f"SessionStart matcher {matcher!r} excludes new sessions")
                check_handlers(event, matcher, group.get("hooks"))
    if host == "antigravity":
        for events in doc.values():
            check_events(events)
    else:
        check_events(doc.get("hooks", {}))
    if canonical:
        for event, count in counts.items():
            if count != 1:
                raise ValueError(f"expected one {event} command covering {host} policy; found {count}")


def registered_shape(actual, expected, field="") -> bool:
    """A missing canonical entry is repairable. Unknown handlers remain conflicts."""
    if type(actual) is not type(expected):
        return False
    if isinstance(actual, dict):
        return all(k in expected and registered_shape(v, expected[k], k) for k, v in actual.items())
    if isinstance(actual, list):
        owners = {}
        def assign(index, visited):
            for slot, entry in enumerate(expected):
                if slot in visited or not registered_shape(actual[index], entry, field):
                    continue
                visited.add(slot)
                if slot not in owners or assign(owners[slot], visited):
                    owners[slot] = index
                    return True
            return False
        return len(actual) <= len(expected) and all(assign(i, set()) for i in range(len(actual)))
    return field not in {"type", "command", "commandWindows", "command_windows"} or actual == expected


def _legacy_groups(host, event):
    handler = {"type": "command", "command": command(host, event, legacy=True)}
    if host == "antigravity" and event == "SessionStart":
        return [handler]
    group = {"hooks": [handler]}
    if event == "SessionStart":
        group["matcher"] = "startup|clear|fork"
    elif host == "claude":
        group["matcher"] = "Bash|PowerShell"
    elif host == "antigravity":
        group["matcher"] = "run_command"
    return [group]


def _upgrade_known_legacy(host: str, actual: dict) -> None:
    for event, gravity_group in (("SessionStart", "harness-doctor"), ("PreToolUse", "verify-before-commit")):
        container = actual.get(gravity_group, {}) if host == "antigravity" else actual
        if container.get(event) == _legacy_groups(host, event):
            group = container[event][0]
            handler = group if host == "antigravity" and event == "SessionStart" else group["hooks"][0]
            handler["command"] = command(host, event)


def _value_span(document: str, name: str) -> tuple[int, int] | None:
    """Return a top-level member's value span in an already-validated JSON object."""
    decoder = json.JSONDecoder(parse_float=Decimal)
    pos = document.index("{") + 1
    while True:
        pos += len(document[pos:]) - len(document[pos:].lstrip())
        if document[pos] == "}":
            return None
        key, end = decoder.raw_decode(document, pos)
        start = document.index(":", end) + 1
        start += len(document[start:]) - len(document[start:].lstrip())
        _, end = decoder.raw_decode(document, start)
        if key == name:
            return start, end
        pos = end
        pos += len(document[pos:]) - len(document[pos:].lstrip())
        if document[pos] != ",":
            return None
        pos += 1


def merge(host: str, source: bytes, existing: bytes | None, proof: bool) -> bytes:
    wanted = json_object(source)
    validate(host, wanted, canonical=True, proof=proof)
    if existing is None:
        return source
    have = json_object(existing)
    validate(host, have, canonical=False, proof=proof)
    actual, expected = have, wanted
    if host == "claude":
        env = have.get("env", {})
        if isinstance(env, dict):
            for key in ("CLAUDE_CODE_SUBAGENT_MODEL", "CLAUDE_CODE_WORKFLOW_SUBAGENT_MODEL", "CLAUDE_CODE_SUBAGENT_EFFORT"):
                value = env.get(key, "")
                if value != "" and not (key == "CLAUDE_CODE_SUBAGENT_MODEL" and value == "inherit"):
                    raise ValueError(f"env.{key} overrides inheritance")
            if str(env.get("CLAUDE_CODE_SUBAGENT_MODEL_FORCE")).lower() in {"1", "true", "yes", "on"}:
                raise ValueError("env.CLAUDE_CODE_SUBAGENT_MODEL_FORCE overrides inheritance")
        if have.get("disableAllHooks") is True:
            raise ValueError("disableAllHooks prevents SessionStart")
        actual, expected = have.get("hooks", {}), wanted["hooks"]
    if actual == expected and registered_shape(actual, expected):
        return existing
    _upgrade_known_legacy(host, actual.get("hooks", {}) if host == "codex" else actual)
    if not registered_shape(actual, expected):
        raise ValueError("unregistered hook or field; register the source or move it to local settings before sync")
    if host != "claude":
        return source
    # Preserve unrelated JSON lexemes, including high-precision numbers and private settings.
    old, new = existing.decode(), source.decode()
    start, end = _value_span(new, "hooks")
    hooks = new[start:end]
    span = _value_span(old, "hooks")
    if span:
        return (old[:span[0]] + hooks + old[span[1]:]).encode()
    pos = old.index("{") + 1
    return (old[:pos] + '\n  "hooks": ' + hooks + ("," if have else "") + old[pos:]).encode()
