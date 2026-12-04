"""Worktree fingerprints and the original verification gate for migrating existing stamps."""
import hashlib
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time

from commands import git_environment


def git(cwd, *args, check=True):
    result = subprocess.run(["git", *args], cwd=cwd, env=git_environment(),
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if check and result.returncode:
        raise ValueError(result.stderr.decode(errors="replace").strip() or "Git worktree lookup failed")
    return result


def git_dir(cwd):
    result = git(cwd, "rev-parse", "--absolute-git-dir", check=False)
    if result.returncode:
        return None
    return Path(os.fsdecode(result.stdout.rstrip(b"\r\n"))).resolve()


def stamp_path(cwd):
    directory = git_dir(cwd)
    if directory is None:
        raise ValueError("not inside a git worktree")
    return directory / ".verify-stamp"


def fingerprint(cwd):
    root = Path(os.fsdecode(git(cwd, "rev-parse", "--show-toplevel").stdout.rstrip(b"\r\n")))
    head_result = git(root, "rev-parse", "--verify", "HEAD", check=False)
    head = b"UNBORN" if head_result.returncode else head_result.stdout.rstrip(b"\r\n")
    payload = hashlib.sha256(b"HEAD " + head + b"\n")
    changed = set(git(root, "diff", "-z", "--cached", "--name-only").stdout.split(b"\0"))
    changed.update(git(root, "ls-files", "-z", "--others", "--exclude-standard").stdout.split(b"\0"))
    if not head_result.returncode:
        changed.update(git(root, "diff", "-z", "--name-only", "HEAD").stdout.split(b"\0"))
    for name in sorted(changed - {b""}):
        path = root / os.fsdecode(name)
        if path.is_symlink():
            value = b"symlink:" + os.fsencode(os.readlink(path)).rstrip(b"\n")
            digest = hashlib.sha256(value).hexdigest().encode("ascii")
        elif path.is_file():
            with path.open("rb") as stream:
                digest = hashlib.file_digest(stream, "sha256").hexdigest().encode("ascii")
        else:
            digest = b"MISSING"
        payload.update(b"PATH " + name + b"\0" + digest + b"\n")
    return payload.hexdigest()


def partially_staged(cwd):
    paths = iter(git(cwd, "status", "--porcelain=v1", "-z").stdout.split(b"\0"))
    for entry in paths:
        if len(entry) < 3:
            continue
        xy = entry[:2]
        if xy not in (b"??", b"!!") and b" " not in xy:
            return True
        if xy[:1] in (b"R", b"C"):
            next(paths, None)
    return False


def _write_atomic(target, text):
    name = None
    try:
        with tempfile.NamedTemporaryFile("w", encoding="utf-8", dir=target.parent,
                                         prefix=target.name + ".", delete=False) as stream:
            name = stream.name
            stream.write(text)
        os.replace(name, target)
    finally:
        if name is not None:
            Path(name).unlink(missing_ok=True)


def write(cwd, method):
    if "\n" in method or "\r" in method:
        raise ValueError("expected a single-line verification method")
    stamp = stamp_path(cwd)
    _write_atomic(stamp, f"timestamp={int(time.time())}\nmethod={method}\nfingerprint={fingerprint(cwd)}\n")
    return stamp


def _stamp_problem(cwd, known):
    if known == "unknown":
        return "the client did not identify the commit worktree"
    if known == "changed":
        return "an earlier commit in this shell call can invalidate this worktree stamp"
    path = stamp_path(cwd)
    if not path.is_file():
        return "no verification stamp found"
    fields = dict(line.split("=", 1) for line in path.read_text(encoding="utf-8").splitlines() if "=" in line)
    timestamp = fields.get("timestamp", "")
    if not re.fullmatch(r"[0-9]{1,20}", timestamp) or not fields.get("fingerprint"):
        return "verification stamp is malformed"
    method = fields.get("method", "unknown")
    age = int(os.environ.get("VERIFY_STAMP_MAX_AGE", "3600"))
    if int(time.time()) - int(timestamp) > age:
        return f"verification stamp ({method}) is older than {age}s"
    if fields["fingerprint"] != fingerprint(cwd):
        return f"worktree changed since last verification ({method})"
    if partially_staged(cwd):
        return "staged index differs from verified working tree (partial staging)"
    return None


def check(cwd, session, trailer, known, mode):
    """Return the denial and optional counter to clear once the entire shell call is accepted."""
    counter = Path(os.environ.get("VERIFY_GATE_STATE_FILE") or (stamp_path(cwd).parent / f".verify-gate-blocks-{session}"))
    if not counter.is_absolute():
        root = git(cwd, "rev-parse", "--show-toplevel").stdout.rstrip(b"\r\n")
        counter = Path(os.fsdecode(root)) / counter
    problem = None if trailer else _stamp_problem(cwd, known)
    if problem is None:
        return None, counter
    if mode == "observe":
        print(f"verify-commit-gate [observe]: allowing unverified git commit ({problem}). "
              "Run `make test-fast` / `make verify` or include a `Verified-By: <method|none>` trailer.", file=sys.stderr)
        return None, None
    max_blocks = int(os.environ.get("VERIFY_GATE_MAX_BLOCKS", "2"))
    try:
        text = counter.read_text().strip()
        count = int(text) if re.fullmatch(r"[0-9]{1,20}", text) else 0
    except FileNotFoundError:
        count = 0
    if count >= max_blocks:
        print(f"verify-commit-gate [enforce]: escape valve triggered after {count} consecutive blocks ({problem}) "
              "— allowing commit. Record `Verified-By:` and verify in CI.", file=sys.stderr)
        return None, counter
    _write_atomic(counter, f"{count + 1}\n")
    return (f"verify-commit-gate [enforce]: blocked unverified git commit ({problem}) [block {count + 1}/{max_blocks}]. "
            "Run `make test-fast` / `make verify` (which updates .git/.verify-stamp) "
            "or add a `Verified-By: <method|none>` trailer to the commit message."), None


def main(argv):
    if not argv or argv[0] not in ("--fingerprint", "--stamp-path", "--check-partial-staging", "--write"):
        print("usage: legacy-stamp {--fingerprint|--stamp-path|--check-partial-staging|--write METHOD}", file=sys.stderr)
        return 2
    cwd = Path.cwd()
    try:
        if argv[0] == "--write":
            if git_dir(cwd) is not None:
                write(cwd, " ".join(argv[1:]) or "manual")
        elif argv[0] == "--fingerprint":
            print(fingerprint(cwd))
        elif argv[0] == "--stamp-path":
            print(stamp_path(cwd))
        else:
            return 0 if partially_staged(cwd) else 1
    except (OSError, ValueError) as exc:
        print(f"verify-stamp: {exc}", file=sys.stderr)
        return 1
    return 0
