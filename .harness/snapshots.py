"""Construct exact Git trees without changing the user's index or object database."""
from __future__ import annotations

from contextlib import contextmanager
from dataclasses import dataclass
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

from commands import git_environment
from doctor_fs import find_root
import proof_store


def git(root: Path, *args: str, env=None, data=None) -> bytes:
    settings = git_environment()
    settings["GIT_OPTIONAL_LOCKS"] = "0"
    if env:
        settings.update(env)
    result = subprocess.run(
        ["git", "-c", "core.fsmonitor=false", "-c", f"core.hooksPath={os.devnull}", *args],
        cwd=root, input=data, env=settings, capture_output=True,
    )
    if result.returncode:
        detail = result.stderr.decode("utf-8", "replace").strip()
        raise ValueError(f"git {args[0]}: {detail or 'exit ' + str(result.returncode)}")
    return result.stdout


def _text(data):
    return os.fsdecode(data).removesuffix("\n").removesuffix("\r")


def _git_path(root, name):
    return Path(_text(git(root, "rev-parse", "--path-format=absolute", "--git-path", name)))


def _paths(data):
    return {os.fsdecode(entry) for entry in data.split(b"\0") if entry}


def delivery(root, session):
    """A native host records its delivery in each worktree it touched."""
    if session is None:
        return None
    prefix = "sessions/" + proof_store.session_key(session)
    record = proof_store.read_json(root, prefix + "/delivery.json")
    if record is None:
        if proof_store.read_json(root, prefix + "/gate.json") is not None:
            raise ValueError("the native session delivery record is missing")
        return None  # Standalone verification covers the entire checkout.
    if (not isinstance(record, dict) or record.get("session") != session or record.get("worktree") != str(root)
            or record.get("mode") not in {"enforce", "observe", "off"} or not isinstance(record.get("paths"), list)):
        raise ValueError("invalid native session delivery record")
    for name in record["paths"]:
        if (not isinstance(name, str) or os.path.isabs(name) or "\0" in name
                or name.split("/", 1)[0] in {".git", ".verify"}
                or any(part in {"", ".", ".."} for part in name.split("/"))):
            raise ValueError("invalid Git path in native session delivery record")
    return record


def _pathspec(paths):
    return b"".join(os.fsencode(p) + b"\0" for p in sorted(paths))


@dataclass
class Snapshot:
    root: Path
    purpose: str
    base: str
    head: str
    tree: str
    fingerprint: str
    changed: tuple[str, ...]
    object_format: str
    env: dict[str, str]
    release_tags: bytes

    def read(self, revision, path):
        return git(self.root, "show", f"{revision}:{path}", env=self.env)

    @contextmanager
    def checkout(self):
        """Materialize the tree in a separate repo with the original parent and trusted base."""
        with tempfile.TemporaryDirectory(prefix="platform-verify-checkout-") as tmp:
            dest = Path(tmp)
            git(dest, "init", "-q", f"--object-format={self.object_format}")
            alternates = dest / ".git/objects/info/alternates"
            alternate_paths = [self.env["GIT_OBJECT_DIRECTORY"], str(_git_path(self.root, "objects"))]
            if any("\n" in path or "\r" in path for path in alternate_paths):
                raise ValueError("Git object directory cannot be represented in an alternates file")
            alternates.write_bytes(b"".join(os.fsencode(path) + b"\n" for path in alternate_paths))
            git(dest, "update-ref", "HEAD", self.head)
            git(dest, "update-ref", "refs/remotes/origin/main", self.base)
            if self.release_tags:
                git(dest, "update-ref", "--stdin", data=self.release_tags)
            git(dest, "read-tree", "--reset", "-u", self.tree)
            # make ripgrep validates these pinned, ignored downloads against the tracked manifest.
            assets = Path("internal/ripgrep/assets")
            if (dest / assets / "manifest.json").is_file():
                for archive in (self.root / assets).glob("ripgrep-*.tar.gz"):
                    target = dest / assets / archive.name
                    if not archive.is_symlink() and archive.is_file() and not target.exists():
                        shutil.copyfile(archive, target)
            yield dest


@contextmanager
def _private_index(root):
    with tempfile.TemporaryDirectory(prefix="platform-verify-index-") as tmp:
        work = Path(tmp)
        index = work / "index"
        objects = work / "objects"
        objects.mkdir()
        actual_index = _git_path(root, "index")
        if actual_index.exists():
            # Git compares entry mtimes with the index timestamp to detect racy writes.
            shutil.copy2(actual_index, index)
        original_objects = str(_git_path(root, "objects"))
        # Git accepts a C-quoted alternates entry when the path contains a list separator.
        alternate = json.dumps(original_objects, ensure_ascii=False) if os.pathsep in original_objects else original_objects
        env = {"GIT_INDEX_FILE": str(index), "GIT_OBJECT_DIRECTORY": str(objects),
               "GIT_ALTERNATE_OBJECT_DIRECTORIES": alternate}
        if git(root, "ls-files", "-z", "--", ".verify", env=env):
            raise ValueError("verification evidence must be local, outside the tracked tree")
        yield env


def _stage_worktree(root, env, owned=None):
    dirty = _paths(git(root, "diff-files", "--no-renames", "--name-only", "-z", "--", env=env))
    dirty.update(_paths(git(root, "ls-files", "--others", "--exclude-standard", "-z", env=env)))
    selected = {p for p in dirty if p != ".verify" and not p.startswith(".verify/")}
    if owned is not None:
        selected &= owned
    if selected:
        git(root, "--literal-pathspecs", "add", "-A", "--pathspec-from-file=-",
            "--pathspec-file-nul", env=env, data=_pathspec(selected))


def _diff_entries(root, *revisions, env):
    raw = git(root, "diff", "--raw", "-z", "--no-renames", "--no-abbrev",
              "--no-ext-diff", *revisions, "--", env=env)
    fields = iter(raw.rstrip(b"\0").split(b"\0"))
    return {os.fsdecode(name): header.decode("ascii") for header, name in zip(fields, fields)}


def observe(root):
    """Attribute edits during a merge while preserving every real index stage."""
    head = _text(git(root, "rev-parse", "--verify", "HEAD^{commit}"))
    with _private_index(root) as env:
        index = _diff_entries(root, "--cached", head, env=env)
        # The raw diff reports 'U' for an unmerged entry. Preserve the actual
        # stage numbers, modes and object IDs so changing stages is observable.
        for entry in git(root, "ls-files", "--unmerged", "-z", env=env).split(b"\0"):
            if entry:
                stage, raw_name = entry.split(b"\t", 1)
                name = os.fsdecode(raw_name)
                index[name] = index.get(name, "") + " " + stage.decode("ascii")
        _stage_worktree(root, env)
        tree = _text(git(root, "write-tree", env=env))
        working = _diff_entries(root, head, tree, env=env)
        entries = {name: [index.get(name), working.get(name)] for name in index.keys() | working.keys()}
        return {"head": head, "tree": tree, "entries": entries}


@contextmanager
def capture(directory: Path, purpose: str, session: str | None = None):
    if purpose not in {"commit", "done"}:
        raise ValueError(f"unknown verification purpose: {purpose}")
    root = find_root(Path(directory)).resolve()
    try:
        base = _text(git(root, "rev-parse", "--verify", "refs/remotes/origin/main^{commit}"))
    except ValueError as exc:
        raise ValueError("origin/main is unavailable; fetch the trusted project baseline") from exc
    head = _text(git(root, "rev-parse", "--verify", "HEAD^{commit}"))
    merge_base = _text(git(root, "merge-base", head, base))
    object_format = _text(git(root, "rev-parse", "--show-object-format"))
    git_dir = Path(_text(git(root, "rev-parse", "--absolute-git-dir"))).resolve()
    with _private_index(root) as env:
        if git(root, "ls-files", "-z", "--unmerged", env=env):
            raise ValueError("resolve unmerged index entries before verifying")
        if purpose == "done":
            attribution = delivery(root, session)
            owned = set(attribution["paths"]) if attribution is not None else None
            if owned is not None:
                staged = _paths(git(root, "diff", "--cached", "--no-renames", "--name-only", "-z", head, "--", env=env))
                if unrelated := staged - owned:
                    git(root, "--literal-pathspecs", "restore", "--staged", "--source=" + head,
                        "--pathspec-from-file=-", "--pathspec-file-nul", env=env, data=_pathspec(unrelated))
            _stage_worktree(root, env, owned)
        tree = _text(git(root, "write-tree", env=env))
        changed = set()
        for revision in {merge_base, head}:
            changed.update(_paths(git(root, "diff", "--no-ext-diff", "--no-renames",
                                      "--name-only", "-z", revision, tree, "--", env=env)))
        release_tags = git(root, "for-each-ref", "--merged=" + head, "--sort=refname",
                           "--format=create %(refname) %(objectname)", "refs/tags/v[0-9]*")
        identity = json.dumps([str(git_dir), purpose, base, head, tree, hashlib.sha256(release_tags).hexdigest()],
                              separators=(",", ":"))
        fingerprint = hashlib.sha256(identity.encode()).hexdigest()
        yield Snapshot(root, purpose, base, head, tree, fingerprint, tuple(sorted(changed)), object_format, env, release_tags)
