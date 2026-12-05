"""Git worktree discovery and safe access to doctor-managed paths."""
from __future__ import annotations

import os
import re
import secrets
import stat
import subprocess
from dataclasses import dataclass
from pathlib import Path, PureWindowsPath


_LOCATION = {
    "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
    "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_PREFIX",
    "GIT_CEILING_DIRECTORIES",
}


def git(cwd: Path, *args: str, check: bool = True) -> subprocess.CompletedProcess:
    environment = {k: v for k, v in os.environ.items() if k.upper() not in _LOCATION}
    result = subprocess.run(["git", *args], cwd=cwd, env=environment, capture_output=True)
    if check and result.returncode:
        reason = result.stderr.decode("utf-8", errors="replace").strip()
        raise ValueError(f"git {args[0]} in {cwd}: {reason}")
    return result


def git_path(directory: Path, option: str) -> str:
    return os.fsdecode(git(directory, "rev-parse", option).stdout).removesuffix("\n").removesuffix("\r")


def find_root(cwd: Path) -> Path:
    reported = Path(git_path(cwd, "--show-toplevel"))
    # Preserve the caller's worktree spelling (including a Windows short name).
    for path in (cwd.absolute(), *cwd.absolute().parents):
        if path.samefile(reported):
            return path
    return reported


def scoped_path(cwd: Path, root: Path, value: str) -> str:
    path = (cwd / value.replace("\\", "/")).resolve()
    directory = path
    while not directory.is_dir() and directory != directory.parent:
        directory = directory.parent
    try:
        if not Path(git_path(directory, "--show-toplevel")).samefile(root):
            raise ValueError("different Git worktree")
        prefix = git_path(directory, "--show-prefix")
    except (OSError, ValueError) as error:
        raise ValueError(f"path outside current worktree: {value} ({error})") from error
    return (Path(prefix) / path.relative_to(directory)).as_posix()


def safe_path(root: Path, name: str) -> Path:
    parts = name.split("/")
    if "\\" in name or "\x00" in name or any(part in ("", ".", "..") for part in parts):
        raise ValueError(f"invalid repository path {name!r}")
    if os.name == "nt" and (":" in name or any(PureWindowsPath(p).is_reserved() for p in parts)):
        raise ValueError(f"invalid repository path {name!r}")
    path = root
    for part in parts:
        path /= part
        try:
            info = path.lstat()
        except FileNotFoundError:
            continue
        reparse = getattr(info, "st_file_attributes", 0) & stat.FILE_ATTRIBUTE_REPARSE_POINT
        if reparse or not (stat.S_ISDIR(info.st_mode) or stat.S_ISREG(info.st_mode)):
            raise ValueError(f"{path}: linked or special harness path")
    return path


def read(root: Path, name: str) -> bytes:
    return safe_path(root, name).read_bytes()


def read_optional(root: Path, name: str) -> bytes | None:
    try:
        return read(root, name)
    except FileNotFoundError:
        return None


def clean_text(root: Path, name: str) -> str:
    try:
        text = read(root, name).decode().replace("\r\n", "\n")
    except UnicodeDecodeError as error:
        raise ValueError(f"{name} must contain UTF-8 text") from error
    if not text.strip():
        raise ValueError(f"{name} must contain non-empty UTF-8 text")
    return text


def files(root: Path, name: str) -> list[str]:
    directory = safe_path(root, name)
    result = []
    for entry in sorted(directory.iterdir()):
        child = entry.relative_to(root).as_posix()
        safe_path(root, child)
        if entry.is_dir():
            result.extend(files(root, child))
        else:
            result.append(child)
    return result


_LINK = re.compile(r"\]\((?:<([^>]+)>|([^\s)]+))\)")


def check_links(root: Path, doc: str, text: str) -> None:
    for angle, normal in _LINK.findall(text):
        link = (angle or normal).partition("#")[0]
        if not link or ":" in link or link.startswith("/"):
            continue
        name = Path(os.path.normpath(Path(doc).parent / link))
        if name.parts[:1] == ("..",):
            continue  # Sibling reference checkouts are optional.
        if not (root / name).exists():
            raise ValueError(f"{doc} references missing {link}")


def recorded_settings(root: Path, name: str) -> bytes | None:
    """Recover staged local settings first, then HEAD after a staged deletion."""
    if git(root, "ls-files", "-z", "--", name).stdout:
        return git(root, "show", ":" + name).stdout
    head = git(root, "rev-parse", "--verify", "--quiet", "HEAD", check=False)
    if head.returncode == 1:
        return None
    if head.returncode or not git(root, "ls-tree", "-z", "HEAD", "--", name).stdout:
        if head.returncode:
            raise ValueError("cannot resolve HEAD to recover shared settings")
        return None
    return git(root, "show", "HEAD:" + name).stdout


class Modes:
    """Git's index stores executable bits on Windows; elsewhere use the filesystem."""

    def __init__(self, root: Path):
        self.root = root
        self.index = None
        if os.name == "nt":
            self.index = {}
            rows = git(root, "ls-files", "--stage", "-z", "--", ".harness", ".claude/skills", ".agents/skills")
            for row in rows.stdout.rstrip(b"\0").split(b"\0"):
                if row:
                    meta, name = row.split(b"\t", 1)
                    self.index[os.fsdecode(name)] = meta.startswith(b"100755 ")

    def executable(self, name: str) -> bool:
        if self.index is not None:
            return self.index.get(name, False)
        return bool(safe_path(self.root, name).stat().st_mode & stat.S_IXUSR)


@dataclass
class Change:
    name: str
    before: bytes | None
    data: bytes
    mode: int

    def apply(self, root: Path) -> None:
        path = safe_path(root, self.name)
        path.parent.mkdir(parents=True, exist_ok=True)
        temp = path.with_name(".doctor-" + secrets.token_hex(12))
        fd = os.open(temp, os.O_CREAT | os.O_EXCL | os.O_WRONLY, self.mode)
        try:
            with os.fdopen(fd, "wb") as stream:
                stream.write(self.data)
            if self.before is not None:
                temp.chmod(self.mode)
            if read_optional(root, self.name) != self.before:
                raise ValueError(f"{self.name} changed during sync; rerun check")
            os.replace(temp, path)
        finally:
            temp.unlink(missing_ok=True)
