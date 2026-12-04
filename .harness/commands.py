"""Recognize Git commits and their worktrees without evaluating a host shell command."""
from __future__ import annotations

import os
from dataclasses import dataclass, replace
from pathlib import Path
import re
import stat


LOCATION_ENV = {
    "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY",
    "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_PREFIX", "GIT_CEILING_DIRECTORIES",
}
_ASSIGNMENT = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*=")
_HEREDOC = re.compile(r"""<<(-?)[ \t]*(?:'([A-Za-z_][\w.-]*)'|"([A-Za-z_][\w.-]*)"|([A-Za-z_][\w.-]*))[ \t]*\r?\n""", re.ASCII)
_SHORT_VALUE = re.compile(r"^-([aiposeqnzvb]*)([mFCct])(.*)$", re.S)
_TRAILER = re.compile(r"^Verified-By:[ \t]*\S", re.I | re.M)
_OPTION_TRAILER = re.compile(r"^Verified-By[:=][ \t]*\S", re.I)
_VALUE_OPTIONS = {
    "-m", "--message", "-F", "--file", "--trailer", "-c", "-C", "-t", "--reuse-message",
    "--reedit-message", "--template", "--author", "--date", "--fixup", "--squash",
    "--pathspec-from-file", "--cleanup",
}


def git_environment():
    return {key: value for key, value in os.environ.items() if key.upper() not in LOCATION_ENV}


def resolve_dir(base: Path | None, child: str) -> Path | None:
    if not child:
        return base
    if child == "-" or child.startswith("~") or any(ch in child for ch in "$`*?"):
        return None
    path = Path(child)
    if path.is_absolute():
        return Path(os.path.normpath(path))
    return Path(os.path.normpath(base / path)) if base is not None else None


@dataclass
class Segment:
    argv: tuple[str, ...] = ()
    before: str = ""
    scope: str = ""
    isolated: bool = False
    stdin: str | None = None
    uncertain: bool = False


def _heredoc(command, offset):
    header = _HEREDOC.match(command, offset)
    if not header:
        return None
    delimiter = header[2] or header[3] or header[4]
    body = []
    pos = header.end()
    while pos < len(command):
        end = command.find("\n", pos)
        end = len(command) if end < 0 else end + 1
        line = command[pos:end].removesuffix("\n").removesuffix("\r")
        if header[1]:
            line = line.lstrip("\t")
        if line == delimiter:
            return end, "\n".join(body) if not header[4] else None
        body.append(line)
        pos = end
    return None


def segments(command: str) -> list[Segment]:
    """Tokenize the forms shared by native host command events, retaining control flow."""
    result = []
    argv, word = [], []
    quote = before = ""
    quoted = uncertain = False
    stdin = None

    def finish_word():
        nonlocal quoted
        if word or quoted:
            argv.append("".join(word))
            word.clear()
        quoted = False

    def finish_segment():
        nonlocal before, stdin, uncertain
        finish_word()
        if argv:
            result.append(Segment(tuple(argv), before, isolated=before == "|", stdin=stdin,
                                  uncertain=uncertain or bool(quote)))
            argv.clear()
            before = ""
        stdin = None
        uncertain = False

    i = 0
    while i < len(command):
        ch = command[i]
        next_ch = command[i + 1:i + 2]
        i += 1
        if ch == "\\" and quote != "'" and next_ch == "\n":
            i += 1
            continue
        if not quote:
            if ch == "<" and command[i - 2:i - 1] != "<":
                content = _heredoc(command, i - 1)
                if content:
                    i, stdin = content
                    if word and not quoted and re.fullmatch("[0-9]+", "".join(word)):
                        if "".join(word).strip("0"):
                            stdin = None
                        word.clear()
                    finish_segment()
                    before = "\n"
                    continue
            if ch in " \t\r":
                finish_word()
                continue
            if ch in "()":
                finish_segment()
                result.append(Segment(scope=ch, before=before))
                before = ""
                continue
            if ch in ";|&\n":
                old_len = len(result)
                finish_segment()
                op = ch
                if ch in "|&" and next_ch == ch:
                    op += ch
                    i += 1
                if len(result) > old_len and op in ("|", "&"):
                    result[-1].isolated = True
                if ch != "\n" or len(result) > old_len:
                    before = op
                continue
            if ch == "#" and not word and not quoted:
                end = command.find("\n", i)
                i = len(command) if end < 0 else end
                continue
            if ch in "<>*?{}~":
                uncertain = True
        if ch in "'\"":
            if not quote:
                quote = ch
                quoted = True
                continue
            if ch == quote:
                quote = ""
                continue
        if ch == "\\" and quote != "'" and next_ch and next_ch in " \t'\"\\":
            word.append(next_ch)
            quoted = True
            i += 1
            continue
        if quote != "'" and ch in "$`":
            uncertain = True
        word.append(ch)
    finish_segment()
    return result


def _options(argv: tuple[str, ...]):
    """Yield option/operand pairs. A '--' marks the start of positional pathspecs."""
    i = 0
    while i < len(argv):
        raw = argv[i]
        i += 1
        if raw == "--":
            if i < len(argv):
                yield "pathspec", argv[i]
            return
        flag, eq, value = raw.partition("=")
        match = _SHORT_VALUE.match(raw)
        if match:
            for letter in match[1]:
                yield "-" + letter, ""
            flag, value = "-" + match[2], match[3]
            eq = bool(value)
        if flag in _VALUE_OPTIONS:
            if not eq:
                if i == len(argv):
                    yield "missing-operand", flag
                    return
                value = argv[i]
                i += 1
        elif raw.startswith("-"):
            flag = raw
        else:
            flag, value = "pathspec", raw
        yield flag, value


def _read_message(path: Path) -> str:
    # Never block a pre-tool callback on a pipe or terminal.
    if not path.is_file():
        raise ValueError("The commit message file must be an existing regular file.")
    fd = os.open(path, os.O_RDONLY | getattr(os, "O_NONBLOCK", 0))
    with os.fdopen(fd, "rb") as stream:
        if not stat.S_ISREG(os.fstat(stream.fileno()).st_mode):
            raise ValueError("The commit message file must be a regular file.")
        content = stream.read(1024 * 1024 + 1)
    if len(content) > 1024 * 1024:
        raise ValueError("Use an explicit commit message under 1 MiB.")
    if b"\0" in content:
        raise ValueError("The commit message file contains a NUL.")
    return content.decode("utf-8")


@dataclass(frozen=True)
class Commit:
    cwd: Path | None
    argv: tuple[str, ...]
    stdin: str | None = None
    uncertainty: str = ""

    @property
    def legacy_trailer(self) -> bool:
        from_stdin = False
        for flag, value in _options(self.argv):
            if flag in ("-m", "--message") and _TRAILER.search(value):
                return True
            if flag == "--trailer" and _OPTION_TRAILER.match(value):
                return True
            if flag in ("-F", "--file"):
                from_stdin = value == "-"
        return bool(from_stdin and self.stdin and _TRAILER.search(self.stdin))

    def proof_message(self) -> str:
        """Return a determinate message for a commit of the already verified index."""
        if self.cwd is None or self.uncertainty:
            raise ValueError(self.uncertainty or "Specify the target working tree with git -C.")
        messages, trailers = [], []
        file_message = False
        for flag, value in _options(self.argv):
            if flag in ("-m", "--message"):
                if file_message:
                    raise ValueError("Choose one message source.")
                messages.append(value)
            elif flag in ("-F", "--file"):
                if messages or file_message:
                    raise ValueError("Choose one message source.")
                file_message = True
                if value == "-" and self.stdin is None:
                    raise ValueError("Provide a literal message on standard input or use -m.")
                messages.append(self.stdin if value == "-" else _read_message(self.cwd / value))
            elif flag == "--trailer":
                parts = re.fullmatch(r"([A-Za-z0-9-]+)[:=][ \t]*([^\r\n]+)", value)
                if not parts:
                    raise ValueError("Use an explicit key and value for each --trailer.")
                trailers.append(f"{parts[1]}: {parts[2]}")
            elif flag not in ("-q", "--quiet", "-v", "--verbose", "--author", "--date",
                              "--amend", "--allow-empty", "--allow-empty-message",
                              "--no-gpg-sign", "--no-edit"):
                raise ValueError(f"Cannot certify the index and message with {flag}. Stage separately and use git commit -m or -F.")
        if not messages:
            raise ValueError("Provide an explicit commit message with -m or -F.")
        text = "\n\n".join(messages).rstrip("\r\n")
        return text + ("\n\n" + "\n".join(trailers) if trailers else "")

    def proof_trailer(self) -> str:
        return self.proof_message().rstrip("\r\n").rsplit("\n", 1)[-1].removesuffix("\r")


def _creation(argv, directory):
    if argv[:1] == ["clone"]:
        if len(argv) == 3 and all(not a.startswith("-") for a in argv[1:]):
            return True, resolve_dir(directory, argv[2])
        return True, None
    if argv[:1] == ["init"]:
        args = iter(argv[1:])
    elif argv[:2] == ["worktree", "add"]:
        args = iter(argv[2:])
    else:
        return False, None
    for arg in args:
        if arg == "--":
            return True, resolve_dir(directory, next(args, ""))
        if not arg.startswith("-"):
            return True, resolve_dir(directory, arg)
        if arg in ("-b", "-B", "--initial-branch", "--template", "--reason"):
            next(args, None)
        elif "=" not in arg and arg not in ("-q", "--quiet", "--bare", "-f", "--force", "--detach", "--no-checkout"):
            return True, None
    return True, directory


@dataclass(frozen=True)
class Directories:
    success: Path | None
    failure: Path | None
    following: Path | None

    @classmethod
    def fixed(cls, cwd):
        return cls(cwd, cwd, cwd)

    def enter(self, op):
        return self.success if op == "&&" else self.failure if op == "||" else self.following

    def after(self, op, change):
        if op == "&&":
            return replace(change, failure=_common(self.failure, change.failure),
                           following=_common(self.failure, change.following))
        if op == "||":
            return replace(change, success=_common(self.success, change.success),
                           following=_common(self.success, change.following))
        return change


def _common(a, b):
    return a if a == b else None


def _git_args(args, cwd):
    """Consume global options separately from the commit command's options."""
    uncertain = False
    redirected = False
    i = 0
    while i < len(args) and args[i].startswith("-"):
        option, eq, _ = args[i].partition("=")
        i += 1
        if option == "-C" and not eq and i < len(args):
            cwd = resolve_dir(cwd, args[i])
            i += 1
        elif option.startswith("-C"):
            return [], None, True, True
        else:
            if option in ("-c", "--git-dir", "--work-tree", "--namespace", "--config-env"):
                if not eq:
                    i += 1
                redirected |= option in ("--git-dir", "--work-tree")
            uncertain |= option not in ("--no-pager", "--paginate")
    return args[i:], cwd, redirected, uncertain


def commits(command: str, base: Path | None) -> list[Commit]:
    return _commits(command, Path(base) if base else None, [], False)


def _commits(command, base, created, prior_change, depth=0):
    if depth > 32:
        raise ValueError("Split deeply nested shell commands before verification.")
    result = []
    parents = []
    dirs = Directories.fixed(base)
    for seg in segments(command):
        cwd = dirs.enter(seg.before)
        change = Directories.fixed(cwd)
        if seg.scope == "(":
            parents.append(dirs)
            dirs = change
            continue
        if seg.scope == ")":
            if parents:
                dirs = parents.pop()
            continue
        argv = list(seg.argv)
        redirected = False
        # These wrappers run the following executable with the same arguments.
        while argv and (_ASSIGNMENT.match(argv[0]) or argv[0] in ("env", "command", "exec", "call", "&")):
            key = argv.pop(0).partition("=")[0]
            redirected |= key.upper() in LOCATION_ENV
        if not argv:
            continue
        name = argv.pop(0).replace("\\", "/").rsplit("/", 1)[-1].lower().removesuffix(".exe")
        before_count = len(result)
        created_count = len(created)
        if name in ("cd", "chdir", "set-location", "pushd", "push-location"):
            if not seg.isolated:
                dest = resolve_dir(cwd, argv[-1]) if argv else None
                change = Directories(dest, cwd, dest)
        elif name in ("popd", "pop-location"):
            if not seg.isolated:
                change = Directories(None, cwd, None)
        elif name in ("pwsh", "powershell", "bash", "sh", "zsh", "cmd"):
            for i, arg in enumerate(argv):
                if arg.lower() in ("-command", "-lc", "-c", "/c") and i + 1 < len(argv):
                    nested = _commits(" ".join(argv[i + 1:]), cwd, created, prior_change, depth + 1)
                    if seg.uncertain:
                        nested = [replace(c, uncertainty="Use an explicit literal commit command.") for c in nested]
                    result.extend(nested)
                    break
            prior_change = True
        elif name == "git":
            args, directory, extra_redirect, unknown_options = _git_args(argv, cwd)
            redirected |= extra_redirect
            creating, destination = _creation(args, directory)
            if creating:
                created.append(destination)
            elif args[:1] == ["commit"]:
                if any(future is None or (directory and directory.is_relative_to(future)) for future in created):
                    directory = None
                reason = ""
                if seg.uncertain or unknown_options:
                    reason = "Use literal Git options, paths and a determinate commit message."
                if prior_change:
                    reason = "Run preceding commands separately so the index and message can be verified."
                result.append(Commit(directory, tuple(args[1:]), seg.stdin, reason))
            prior_change = True
        else:
            prior_change = True
        dirs = dirs.after(seg.before, change)
        if redirected:
            result[before_count:] = [replace(c, cwd=None) for c in result[before_count:]]
            created[created_count:] = [None] * (len(created) - created_count)
    return result
