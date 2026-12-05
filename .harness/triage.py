"""The issue-triage role's structured, read-only Git and GitHub interface."""

import os
from pathlib import Path
import re
import subprocess
import sys

from registry import json_object


READER = [".harness/launch", "hook", "triage-read"]
ROOT = Path(__file__).resolve().parent.parent
GIT_READ = ["git", "--no-pager", "-c", "core.fsmonitor=false", "-c", "core.pager=cat",
            "-c", "diff.external=", "-c", "format.pretty=medium", "-c", "log.showSignature=false"]


def _number(value, maximum):
    if not re.fullmatch(r"[1-9][0-9]{0,8}", value) or int(value) > maximum:
        raise ValueError(f"expected an integer between 1 and {maximum}")
    return value


def _issue_list(args):
    state = limit = None
    labels = []
    i = 0
    while i < len(args):
        option = args[i]
        if i + 1 == len(args):
            raise ValueError(f"{option} requires a value")
        value = args[i + 1]
        i += 2
        if option == "--state" and value in ("open", "closed", "all"):
            state = value
        elif option == "--limit":
            limit = _number(value, 100)
        elif option == "--label" and re.fullmatch(r"(?!-)[a-zA-Z0-9._:/+-]+", value):
            labels.append(value)
            if len(labels) > 10:
                raise ValueError("at most 10 --label filters are allowed")
        else:
            raise ValueError(f"invalid issue-list option or argument for {option}")
    result = ["gh", "issue", "list"]
    if state:
        result += ["--state", state]
    if limit:
        result += ["--limit", limit]
    for label in labels:
        result += ["--label", label]
    return result


def _history(subcommand, arguments):
    allowed = ["--oneline", "--stat", "--name-only"] if subcommand == "log" else ["--stat", "--name-only", "--no-patch"]
    revision = count = None
    flags = set()
    paths = []
    args = iter(arguments)
    for arg in args:
        if arg == "--":
            paths = list(args)
            if not paths:
                raise ValueError("at least one repository-relative path is required after --")
            for path in paths:
                if not re.fullmatch(r"(?![-/])[A-Za-z0-9._/@+-]+", path) or ".." in path.split("/"):
                    raise ValueError("invalid repository-relative path")
            break
        if arg in allowed:
            flags.add(arg)
        elif arg == "-n" and subcommand == "log":
            count = _number(next(args, ""), 200)
        elif revision is None and re.fullmatch(r"(?![-^])[A-Za-z0-9._/^~:@-]+", arg):
            revision = arg
        else:
            raise ValueError(f"invalid argument for git-{subcommand}")
    if subcommand == "show" and not revision:
        raise ValueError("git-show requires a revision")
    result = [*GIT_READ, subcommand, "--no-ext-diff", "--no-textconv"]
    if count:
        result += ["-n", count]
    result += [option for option in allowed if option in flags]
    if revision:
        result.append(revision)
    if paths:
        result += ["--", *paths]
    return result


def reader_args(arguments):
    if not arguments:
        raise ValueError("a structured subcommand is required")
    cmd, *args = arguments
    if cmd in ("issue-view", "pr-view"):
        if not args:
            raise ValueError(f"{cmd} requires an issue or PR number")
        number = _number(args[0], 999999999)
        if any(arg != "--comments" for arg in args[1:]):
            raise ValueError(f"{cmd} only accepts --comments after its number")
        return ["gh", cmd.split("-")[0], "view", number] + (["--comments"] if len(args) > 1 else [])
    if cmd == "issue-list":
        return _issue_list(args)
    if cmd in ("git-log", "git-show"):
        return _history(cmd.split("-")[1], args)
    raise ValueError("choose issue-view, issue-list, pr-view, git-log, or git-show")


def guard(stream, cwd):
    try:
        raw = stream.read()
        event = json_object(raw.encode('utf-8') if isinstance(raw, str) else raw)
        command = event["tool_input"]["command"]
        if not isinstance(command, str) or not re.fullmatch(r"(?! )[a-zA-Z0-9._/:@~^+ -]+", command):
            raise ValueError("command contains disallowed characters")
        args = command.split()
        if args[:3] != READER or any(arg.startswith("~") for arg in args):
            raise ValueError("only the structured read-only triage command is allowed")
        if not Path(cwd).samefile(ROOT):
            raise ValueError("invoke the structured reader from the repository root")
        reader_args(args[3:])
    except (ValueError, KeyError, TypeError, OSError) as exc:
        print(f"issue-triage guard: {exc}", file=sys.stderr)
        return 2
    return 0


def read_main(arguments):
    check = arguments[:1] == ["--check"]
    try:
        cmd = reader_args(arguments[1:] if check else arguments)
        if check:
            return 0
        env = os.environ.copy()
        env.update(GH_PAGER="cat", PAGER="cat")
        return subprocess.run(cmd, env=env).returncode
    except (ValueError, OSError) as exc:
        print(f"issue-triage-read: {exc}", file=sys.stderr)
        return 2
