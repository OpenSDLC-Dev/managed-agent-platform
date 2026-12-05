"""Atomic, worktree-local verification records shared by independent host processes."""
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import tempfile

from doctor_fs import safe_path


def safe(root, relative):
    return safe_path(Path(root), ".verify/" + relative)


def ensure_dir(root, relative):
    directory = safe(root, relative)
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    return safe(root, relative)


def read_json(root, relative, default=None):
    try:
        data = safe(root, relative).read_bytes()
    except FileNotFoundError:
        return default
    try:
        return json.loads(data)
    except (UnicodeError, ValueError) as exc:
        raise ValueError(f"invalid JSON in .verify/{relative}") from exc


def write_bytes(root, relative, data):
    path = safe(root, relative)
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    fd, name = tempfile.mkstemp(dir=path.parent, prefix=".writing-")
    try:
        with os.fdopen(fd, "wb") as stream:
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(name, safe(root, relative))
    finally:
        Path(name).unlink(missing_ok=True)


def encoded(value):
    return (json.dumps(value, indent=2, sort_keys=True, ensure_ascii=True) + "\n").encode()


def write_json(root, relative, data):
    write_bytes(root, relative, encoded(data))


def digest(data):
    return hashlib.sha256(data).hexdigest()


def session_key(session):
    return digest(session.encode("utf-8"))


@contextmanager
def locked(root, name):
    path = ensure_dir(root, "locks") / session_key(name)
    safe(root, "locks/" + path.name)
    flags = os.O_RDWR | os.O_CREAT | getattr(os, "O_NOFOLLOW", 0)
    fd = os.open(path, flags, 0o600)
    try:
        if os.name == "nt":
            import msvcrt
            if os.fstat(fd).st_size == 0:
                os.write(fd, b"0")
            os.lseek(fd, 0, 0)
            msvcrt.locking(fd, msvcrt.LK_LOCK, 1)
        else:
            import fcntl
            fcntl.flock(fd, fcntl.LOCK_EX)
        try:
            yield
        finally:
            if os.name == "nt":
                os.lseek(fd, 0, 0)
                msvcrt.locking(fd, msvcrt.LK_UNLCK, 1)
            else:
                fcntl.flock(fd, fcntl.LOCK_UN)
    finally:
        os.close(fd)
