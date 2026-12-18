"""Project completion and commit gates, driven by native host events."""
from __future__ import annotations

import json
import os
from dataclasses import replace
from pathlib import Path
import re
import sys
import uuid

import commands
from doctor_fs import find_root, git as run_git
from hook import HOSTS, SHELL_TOOLS, deny, native_event, role_denial
import proof_store
import snapshots
import verification


_MODES = {"off", "observe", "enforce"}
_WRITES = {"write", "edit", "multiedit", "notebookedit", "apply_patch", "write_file", "write_to_file",
           "edit_file", "replace_file_content", "multi_replace_file_content", "delete_file"}
_DELEGATION = {"agent", "task", "spawn_agent", "followup_task", "wait_agent", "run_subagent", "invoke_subagent"}
_PATH_FIELDS = ("file_path", "notebook_path", "path", "AbsolutePath", "TargetFile",
                "absolutePath", "filePath", "targetFile")
_ABORTED = {"USER_CANCELED", "USER_CANCELLED", "ERROR", "MAX_INVOCATIONS", "MAX_STEPS_EXCEEDED",
            "MAX_FORCED_INVOCATIONS", "MAX_TOKEN_BUDGET_EXCEEDED", "TERMINAL_CUSTOM_HOOK"}
_COMMIT_HELP = ("Stage the intended changes separately, run verify run --for commit and verify stamp "
                "--for commit in that worktree, then pass its exact final line with git commit -m or -F.")
_COMMIT_ACTIVITY = "commit-activity.json"


def proof_status(root, purpose, session):
    return verification.status(root, purpose, session)


def session_token(host, payload):
    key = "conversationId" if host == "antigravity" else "session_id"
    value = payload.get(key)
    if host not in HOSTS or not isinstance(value, str) or not value.strip():
        raise ValueError("Missing native session identity. Restart the trusted project session.")
    return f"{host}:{value}"


def _mode(root):
    configured = os.environ.get("VERIFY_GATE_MODE")
    if not configured:
        path = ".harness/verify/gate.json"
        # The PR introducing the gate has a pre-gate origin/main. Start it in enforce.
        listing = snapshots.git(root, "ls-tree", "-z", "--name-only", "refs/remotes/origin/main", "--", path)
        if listing:
            doc = json.loads(snapshots.git(root, "show", f"refs/remotes/origin/main:{path}"))
            configured = doc.get("mode") if isinstance(doc, dict) else None
            if configured not in _MODES:
                raise ValueError("The trusted project gate mode is invalid.")
        else:
            configured = "enforce"
    if configured not in _MODES:
        raise ValueError("Set VERIFY_GATE_MODE to enforce, observe or off before starting the host.")
    return configured


def _record(token):
    return "sessions/" + proof_store.session_key(token) + "/gate.json"


def session_mode(root, token):
    root = find_root(Path(root)).resolve()
    delivery = snapshots.delivery(root, token)
    return delivery["mode"] if delivery is not None else _mode(root)


def _tracking(root):
    refs = run_git(root, "rev-parse", "--symbolic-full-name", "HEAD", "@{upstream}", check=False)
    names = refs.stdout.splitlines()
    if (not refs.returncode and len(names) == 2 and names[0].startswith(b"refs/heads/")
            and names[1].startswith(b"refs/remotes/")):
        return list(map(os.fsdecode, names))
    return None


def _only_sync(work):
    return not (work["changed"] or work["touched"] or work["owned"] or work["unproven"])


def _at_upstream(root, work, head):
    tracking = work.get("tracking")
    return (tracking is not None and _tracking(root) == tracking
            and snapshots.git(root, "rev-parse", "--verify", tracking[1]).strip() == head.encode())


def _new_root(root):
    return {"baseline": snapshots.observe(root), "tracking": _tracking(root),
            "touched": {}, "changed": False, "unproven": {}, "owned": {}}


def _publish_delivery(root, token, mode, work):
    prefix = "sessions/" + proof_store.session_key(token)
    proof_store.write_json(root, prefix + "/delivery.json",
                           {"session": token, "worktree": str(root), "mode": mode, "paths": sorted(work["owned"])})


def _state(root, token, *, first_event=None):
    state = proof_store.read_json(root, _record(token))
    if state is None:
        if first_event is None:
            raise ValueError("The session has no startup receipt. Run python3 .harness doctor check in this session.")
        state = {"session": token, "mode": _mode(root), "baseline_event": first_event,
                 "roots": {str(root): _new_root(root)}, "pending": {}}
        proof_store.write_json(root, _record(token), state)
    if not isinstance(state, dict) or state.get("session") != token or state.get("mode") not in _MODES:
        raise ValueError("Invalid session attribution record. Inspect the worktree verification state.")
    if not isinstance(state.get("roots"), dict) or not isinstance(state.get("pending"), dict):
        raise ValueError("Incomplete session attribution record.")
    delivery = "sessions/" + proof_store.session_key(token) + "/delivery.json"
    if not proof_store.safe(root, delivery).exists():
        _publish_delivery(root, token, state["mode"], state["roots"][str(root)])
    return state


def start(host, payload, root):
    root = find_root(Path(root)).resolve()
    token = session_token(host, payload)
    with proof_store.locked(root, "native:" + token):
        # A restart or clear for the same session preserves pending changes.
        _state(root, token, first_event="SessionStart")
    return token


def _tool_args(host, payload):
    if host == "antigravity":
        return payload.get("toolCall", {}).get("args", {})
    return payload.get("tool_input", {})


def _tool(host, payload):
    event = native_event(host, payload)
    if host == "antigravity":
        # Some CLI versions include an explicit run_command Cwd in addition to
        # the conversation's default worktree. Match the directory that will run Git.
        workdir = _tool_args(host, payload).get("Cwd")
        if workdir:
            if not isinstance(workdir, str):
                raise ValueError("The tool's Cwd must be a literal directory.")
            event = replace(event, cwd=commands.resolve_dir(event.cwd, workdir))
    return event


def _call_key(host, event, payload):
    for value in (payload.get("tool_use_id"), payload.get("tool_call_id"),
                  payload.get("toolCall", {}).get("id")):
        if isinstance(value, str) and value:
            return proof_store.session_key("call:" + value)
    # Some clients omit native call IDs, but echo the invocation in PostToolUse.
    return proof_store.digest(proof_store.encoded([event.tool, _tool_args(host, payload)]))


def _declared_paths(host, event, payload, root):
    args = _tool_args(host, payload)
    values = []
    if isinstance(args, dict):
        values = [args[k] for k in _PATH_FIELDS if isinstance(args.get(k), str)]
        patch = args.get("patch", args.get("input", ""))
    else:
        patch = args
    if isinstance(patch, str) and event.tool.rsplit(".", 1)[-1] == "apply_patch":
        values.extend(re.findall(r"(?m)^\*{3} (?:Update File|Add File|Delete File|Move to): (.+)$", patch))
    worktrees = {root}
    paths = set()
    for value in values:
        path = Path(os.path.abspath((event.cwd or root) / value))
        paths.add(path.parent.resolve() / path.name)
        if path.is_symlink():
            paths.add(path.resolve())
    if any(not path.is_relative_to(root) for path in paths):
        rows = snapshots.git(root, "worktree", "list", "--porcelain", "-z").split(b"\0")
        worktrees.update(Path(os.fsdecode(row[9:])).resolve() for row in rows if row.startswith(b"worktree "))
    result = {}
    for path in paths:
        # Native tools may edit other open linked checkouts or write external artifacts.
        owner = next((entry for entry in sorted(worktrees, key=lambda p: len(p.parts), reverse=True)
                      if path.is_relative_to(entry)), None)
        if owner is None:
            continue
        name = path.relative_to(owner).as_posix()
        protected = {".verify/.verify-stamp.json", ".verify/path-activity.json", ".verify/" + _COMMIT_ACTIVITY}
        if name in protected or name.startswith(".verify/sessions/"):
            raise ValueError("The verification runner owns the stamp and native session records.")
        if name.split("/", 1)[0] not in {".verify", ".git"}:
            result.setdefault(str(owner), []).append(name)
    return result, bool(values)


def _readonly_shell(command):
    chunks = commands.segments(command)
    for seg in chunks:
        if seg.scope or seg.uncertain or not seg.argv:
            return False
        name, *args = seg.argv
        if name in ("pwd", "Get-Location", "ls", "cat"):
            continue
        if name == "sleep" and args and all(re.fullmatch(r"(?:[0-9]+(?:\.[0-9]+)?)[smhd]?", a) for a in args):
            continue
        if ((name == ".harness/launch" and args[:1] == ["verify"])
                or (name == "python3" and args[:2] == [".harness", "verify"])):
            continue  # Checks run in isolated snapshots and only publish ignored output here.
        if name == "rg" and all(not a.startswith("--pre") for a in args):
            continue
        if name == "git" and args[:1] in (["status"], ["ls-files"], ["rev-parse"], ["diff"], ["log"], ["show"]):
            if all(not a.startswith(("--output", "--ext-diff", "--textconv", "--exec")) for a in args):
                continue
        return False
    return True


def _activity(root):
    return proof_store.read_json(root, "path-activity.json", {"generation": 0, "paths": {}})


def _attributed(root, token, note, after, peer_paths):
    before = note["before"]["entries"]
    paths = note.get("paths", before.keys() | after.keys())
    changes = {name for name in paths if before.get(name) != after.get(name)}
    # A peer committing an already dirty/staged file can return it to a clean
    # status while our opaque command is running, even before its PostToolUse.
    changes -= {name for name in peer_paths if name not in after}
    if not changes:
        return set()
    owner = proof_store.session_key(token)
    with proof_store.locked(root, "path-activity"):
        activity = _activity(root)
        # A native peer may have completed a write during our opaque shell call.
        # An explicitly targeted editor owns its changes; the broader observer
        # excludes changes already accounted for by the peer's event.
        if "paths" not in note:
            for name in changes.copy():
                claim = activity["paths"].get(name)
                if claim and claim[0] > note["generation"] and claim[1] != owner and claim[2] == after.get(name):
                    changes.remove(name)
        if changes:
            activity["generation"] += 1
            for name in changes:
                activity["paths"][name] = [activity["generation"], owner, after.get(name)]
            proof_store.write_json(root, "path-activity.json", activity)
    return changes


def _actual_commit(root, revision):
    raw = snapshots.git(root, "show", "-s", "--no-show-signature", "--format=%T%x00%P%x00%B", revision)
    tree, parents, message = raw.decode("utf-8", "replace").split("\0", 2)
    trailer = message.rstrip("\r\n").rsplit("\n", 1)[-1].removesuffix("\r")
    return tree, parents.split(), trailer


def _candidate(candidate, session):
    if candidate.cwd is None:
        raise ValueError("Provide the commit worktree explicitly with git -C.")
    target = find_root(candidate.cwd).resolve()
    message_trailer = candidate.proof_trailer()
    proof = proof_status(target, "commit", session)
    if proof.get("verdict") != "PASS":
        raise ValueError("The staged tree needs a passing commit verification.")
    if message_trailer != proof["trailer"]:
        raise ValueError("End the commit message with the exact Verified-by line emitted by verify stamp.")
    if any(flag == "--trailer" or flag.startswith("--trailer=") for flag in candidate.argv):
        # Repository-specific trailer commands, placement and duplicate policies can
        # change the resolved tail. A literal final message is still supported there.
        config = snapshots.git(target, "config", "--null", "--name-only", "--list").lower().split(b"\0")
        if any(key.startswith(b"trailer.") for key in config):
            raise ValueError("Use a literal final -m or -F message with this repository's trailer configuration.")
    amend = "--amend" in candidate.argv
    parents = _actual_commit(target, proof["head"])[1] if amend else []
    return target, {"tree": proof["tree"], "head": proof["head"], "trailer": proof["trailer"],
                    "amend": amend, "parents": parents}


def _shell_roots(event, root):
    cwd = event.cwd or root
    directories = {cwd}
    for segment in commands.segments(event.command):
        if not segment.argv:
            continue
        name, *argv = segment.argv
        if name in {"cd", "chdir", "Set-Location", "pushd"} and argv:
            cwd = commands.resolve_dir(cwd, argv[-1])
            directories.add(cwd)
        elif name.rsplit("/", 1)[-1].lower() in {"git", "git.exe"}:
            # Reuse the commit parser's ordered global -C switches for other Git tools.
            _, git_cwd, redirected, _ = commands._git_args(argv, cwd)
            if not redirected:
                directories.add(git_cwd)
    roots = set()
    for directory in directories:
        if directory and directory.is_dir():
            try:
                roots.add(str(find_root(directory).resolve()))
            except ValueError:
                pass  # Native tools may run in an external temporary directory.
    return roots


def _before(target, token, state, note):
    location = str(target)
    if location not in state["roots"]:
        state["roots"][location] = _new_root(target)
        _publish_delivery(target, token, state["mode"], state["roots"][location])
    note["generation"] = _activity(target)["generation"]
    note["before"] = snapshots.observe(target)
    return note


def _pre(host, payload, root, token, state):
    event = _tool(host, payload)
    if state["mode"] == "off":
        return None
    if host == "codex":
        _refresh_shells(state)
    name = event.tool.rsplit(".", 1)[-1]
    args = _tool_args(host, payload)
    role = (args.get("agent_type") or args.get("subagent_type")) if isinstance(args, dict) else None
    delegation = name.lower() in _DELEGATION and role not in {"issue-triage", "reviewer"}
    if delegation or "delegation" in state["pending"]:
        # A worker may outlive the brief spawn call, and some hosts do not report
        # worker writes to the parent's hooks. Reconcile before later tools can
        # run verification, and observe subsequent worker work up to Stop.
        _settle(state, "delegation")
        state["pending"]["delegation"] = {str(root): _before(root, token, state, {})}
    if delegation:
        return None
    is_shell = name in SHELL_TOOLS
    if name.lower() not in _WRITES and not is_shell:
        return None
    if is_shell and _readonly_shell(event.command):
        return None
    notes = {}
    observation = None
    if is_shell:
        for candidate in commands.commits(event.command, event.cwd):
            try:
                target, expected = _candidate(candidate, token)
            except (ValueError, OSError) as exc:
                if state["mode"] != "observe":
                    raise ValueError(f"{exc} {_COMMIT_HELP}") from exc
                target, expected = find_root(candidate.cwd or root).resolve(), None
                observation = str(exc)
            if str(target) in notes:
                raise ValueError("Verify and execute each commit in a worktree as a separate command.")
            notes[str(target)] = {"expected": expected, "commit_attempt": True}
        if not notes:
            notes = {location: {} for location in _shell_roots(event, root)}
            if not notes:
                return None
    else:
        by_root, specified = _declared_paths(host, event, payload, root)
        if specified and not by_root:
            return None
        notes = {location: {"paths": sorted(names)} for location, names in by_root.items()} or {str(root): {}}
    for location, note in notes.items():
        _before(Path(location), token, state, note)
    key = _call_key(host, event, payload)
    if key in state["pending"]:
        _settle(state, key)
    for location, note in notes.items():
        if expected := note.get("expected"):
            target = Path(location)
            admission = proof_store.digest(proof_store.encoded([token, key]))
            with proof_store.locked(target, _COMMIT_ACTIVITY):
                head = snapshots.git(target, "rev-parse", "HEAD").strip().decode("ascii")
                if head != expected["head"] or head != note["before"]["head"]:
                    raise ValueError("The commit parent changed after verification. " + _COMMIT_HELP)
                book = _commit_activity(target)
                book["pending"][admission] = {**expected, "session": token}
                proof_store.write_json(target, _COMMIT_ACTIVITY, book)
            note["admission"] = admission
    state["pending"][key] = notes
    if host == "codex" and name in {"Bash", "exec_command"}:
        # Current Codex does not emit a Bash PostToolUse until this original
        # invocation exits. A client upgraded after startup may only emit Pre.
        required = bool(payload.get("tool_use_id") or payload.get("tool_call_id")) and (
            state.get("baseline_event") == "SessionStart" or state.get("codex_post_seen", False))
        state.setdefault("shells", {})[key] = {"required": required}
    return observation


def _commit_activity(root):
    return proof_store.read_json(root, _COMMIT_ACTIVITY, {"pending": {}, "admitted": {}})


def _matches(expected, previous, tree, parents, trailer):
    ancestry_ok = parents == expected["parents"] if expected["amend"] else parents[:1] == [expected["head"]]
    return (previous == expected["head"] and ancestry_ok and tree == expected["tree"]
            and trailer == expected["trailer"])


def _reconcile_commits(root, token, work, note, view, *, final):
    before = note["before"]["head"]
    after = view["head"]
    admission = note.get("admission")
    moved = before != after and "paths" not in note
    if not moved and not (admission and final):
        return set()
    commits, pulls = [], False
    if moved:
        commits, pulls = _head_moves(root, before, after, explicit=bool(note.get("expected")))
    if (pulls and not note.get("commit_attempt") and _only_sync(work)
            and not work["baseline"]["entries"] and not note["before"]["entries"] and not view["entries"]
            and before in {work["baseline"]["head"], work.get("pull_head")}
            and _at_upstream(root, work, after)
            and run_git(root, "merge-base", "--is-ancestor", before, after, check=False).returncode == 0):
        # Keep the candidate until Stop so later edits or upstream drift still require proof.
        work["pull_head"] = after
        return set()
    peer_paths = set()
    with proof_store.locked(root, _COMMIT_ACTIVITY):
        book = _commit_activity(root)
        if note.get("expected") and not admission:
            # A running hook can finish a tool admitted before the shared ledger existed.
            admission = proof_store.digest(proof_store.encoded([token, note["expected"]]))
            book["pending"][admission] = {**note["expected"], "session": token}
        # Store a confirmed Git OID once. A broad observer and a delayed or
        # missing PostToolUse can independently witness this same transition.
        for oid, previous in reversed(commits):
            receipt = book["admitted"].get(oid)
            if receipt is None:
                tree, parents, trailer = _actual_commit(root, oid)
                matches = [key for key, expected in book["pending"].items()
                           if _matches(expected, previous, tree, parents, trailer)]
                key = matches[0] if len(matches) == 1 else admission
                if key in matches:
                    expected = book["pending"].pop(key)
                    receipt = {"oid": oid, "session": expected["session"], "tree": tree, "trailer": trailer}
                    book["admitted"][oid] = receipt
            if receipt is None:
                work["unproven"][oid] = ("The recorded commit tree, parent or final message differs from the admitted proof."
                                         if note.get("expected") else
                                         "A commit made during this tool call did not have an admitted commit proof.")
                continue
            work["unproven"].pop(oid, None)
            if receipt["session"] == token:
                work["changed"] = True
                work["last_commit"] = receipt
            else:
                paths = snapshots.git(root, "diff", "--no-ext-diff", "--no-renames", "--name-only", "-z", previous, oid, "--")
                peer_paths.update(map(os.fsdecode, filter(None, paths.split(b"\0"))))
        if admission and final:
            # A failed or canceled tool must not leave a reusable permission.
            book["pending"].pop(admission, None)
        proof_store.write_json(root, _COMMIT_ACTIVITY, book)
    if moved and (not commits or peer_paths.intersection(work["touched"])):
        work["changed"] = True
    return peer_paths


def _settle(state, key, *, final=True, views=None):
    notes = state["pending"].get(key, {})
    for location, note in notes.items():
        root = Path(location)
        work = state["roots"][location]
        before = note["before"]
        if views is None:
            after = snapshots.observe(root)
        else:
            if location not in views:
                views[location] = snapshots.observe(root)
            after = views[location]
        token = state["session"]
        peer_paths = _reconcile_commits(root, token, work, note, after, final=final)
        if before == after:
            continue
        for name in _attributed(root, token, note, after["entries"], peer_paths):
            first = before["entries"].get(name)
            value = after["entries"].get(name)
            for registry in (work["touched"], work["owned"]):
                if registry.setdefault(name, first) == value:
                    registry.pop(name)
            if after["head"] != before["head"] and value is None:
                work["owned"].pop(name, None)  # Already in HEAD, hence included in every delivery.
        _publish_delivery(root, token, state["mode"], work)
        if not final:
            note["before"] = after
            note["generation"] = _activity(root)["generation"]
    if final:
        state["pending"].pop(key, None)
        state.get("shells", {}).pop(key, None)


def _refresh_shells(state, views=None):
    if views is None:
        views = {}
    for key in list(state.get("shells", {})):
        _settle(state, key, final=False, views=views)


def _process_id(value):
    if type(value) is int and value >= 0:
        return str(value)
    if isinstance(value, str) and re.fullmatch(r"[0-9]+", value):
        return value
    return None


def _post(host, payload, state):
    event = native_event(host, payload)
    key = _call_key(host, event, payload)
    if host == "codex":
        state["codex_post_seen"] = True
        name = event.tool.rsplit(".", 1)[-1]
        response = payload.get("tool_response")
        shells = state.get("shells", {})
        # Raw unified-exec results expose structured process handles. Never
        # interpret the plain Bash stdout sent by the CLI as a handle.
        if name == "write_stdin":
            process = _process_id(_tool_args(host, payload).get("session_id"))
            key = "process:" + process if process is not None else ""
            if key not in shells:
                return
            if (not isinstance(response, dict) or type(response.get("exit_code")) is not int
                    or _process_id(response.get("session_id")) not in {None, process}):
                # Only a terminal status for this handle closes its original call.
                _settle(state, key, final=False)
                return
        if name == "exec_command" and key in shells and isinstance(response, dict):
            process = _process_id(response.get("session_id"))
            if process is not None and response.get("exit_code") is None:
                handle = "process:" + process
                if handle in shells:
                    raise ValueError("Codex reported a duplicate running process handle.")
                state["pending"][handle] = state["pending"].pop(key)
                shells[handle] = {**shells.pop(key), "required": True, "process": process, "call": key}
                _settle(state, handle, final=False)
                return
        if name in {"Bash", "exec_command"} and key not in shells:
            # A terminal Bash callback may instead identify the original call.
            matches = [handle for handle, shell in shells.items() if shell.get("call") == key]
            if len(matches) == 1:
                key = matches[0]
    _settle(state, key)


def _head_moves(root, before, after, *, explicit):
    """Return local commit candidates and whether every observed move was a fast-forward pull."""
    raw = snapshots.git(root, "reflog", "show", "-z", "--format=%H%x00%gs", "HEAD")
    fields = iter(raw.rstrip(b"\0").split(b"\0"))
    rows = [(row.decode("ascii"), action) for row, action in zip(fields, fields)]
    commits = []
    pulls = not explicit
    active = False
    for (oid, action), (previous, _) in zip(rows, rows[1:]):
        active |= oid == after
        if not active:
            continue
        if not re.fullmatch(rb"pull(?: .*)?: Fast-forward", action):
            pulls = False
        # Git permits callers to name their reflog action. Confirm a known
        # commit's resulting HEAD even if the process selected a custom label.
        established_move = action.startswith((b"checkout:", b"reset:", b"pull:", b"pull ", b"merge ",
                                               b"rebase ", b"rebase:", b"branch:", b"clone:"))
        if not established_move or (explicit and oid == after):
            commits.append((oid, previous))
        if previous == before:
            return commits, pulls
    # Disabled, truncated and rotated reflogs cannot establish the source of the new HEAD.
    return commits or [(after, before)], False


def _stop_exempt(host, payload):
    if payload.get("agent_id") or payload.get("agent_type"):
        return True
    if host == "antigravity":
        return payload.get("fullyIdle") is False or str(payload.get("terminationReason", "")).upper() in _ABORTED
    return False


def _require_done(root, token, work):
    if pulled := work.get("pull_head"):
        view = snapshots.observe(root)
        if (_only_sync(work) and view["head"] == pulled and not view["entries"]
                and _at_upstream(root, work, pulled)):
            return True
        work["changed"] = True
    if work["unproven"]:
        admitted = _commit_activity(root)["admitted"]
        # Another overlapping callback may have since resolved the exact OID.
        for oid in work["unproven"].keys() & admitted.keys():
            receipt = admitted[oid]
            if receipt["session"] == token:
                work["changed"] = True
                work["last_commit"] = receipt
            del work["unproven"][oid]
    if not work["changed"] and not work["touched"] and not work["unproven"]:
        return True
    view = snapshots.observe(root)
    if view == work["baseline"]:
        return True
    if not work["changed"] and not work["unproven"] and all(view["entries"].get(n) == old for n, old in work["touched"].items()):
        return True
    try:
        proof = proof_status(root, "done", token)
    except verification.FailedRun:
        raise
    except (OSError, ValueError) as exc:
        raise ValueError(f"{exc}. Run verify run --for done and verify stamp --for done for this session.") from exc
    if proof["verdict"] == "BLOCKED":
        return False
    if proof["verdict"] != "PASS":
        raise ValueError("This session's delivered content still needs a passing done verification.")
    for oid, reason in work["unproven"].items():
        reachability = run_git(root, "merge-base", "--is-ancestor", oid, "HEAD", check=False).returncode
        if reachability == 0:
            raise ValueError(reason)
        if reachability != 1:
            raise ValueError("Unable to check whether the unverified commit is still in this delivery.")
    if latest := work.get("last_commit"):
        tree, _, trailer = _actual_commit(root, latest["oid"])
        if tree != latest["tree"] or trailer != latest["trailer"]:
            raise ValueError("The admitted commit no longer matches its verification proof.")
    return True


def _carry_legacy_shells(state, views, locations):
    """One continuing observer per worktree for clients which never issued Post."""
    shells = state.get("shells", {})
    for key, shell in list(shells.items()):
        notes = state["pending"][key]
        if shell.get("required") or any(note.get("expected") for note in notes.values()):
            continue
        locations.update(notes)
        del state["pending"][key]
        del shells[key]
    if locations:
        # Old records have no native process or tool IDs to await. Keep watching
        # after Stop without multiplying full worktree snapshots on every turn.
        key = "legacy-shells"
        state["pending"][key] = {p: {"before": views[p], "generation": _activity(Path(p))["generation"]}
                                 for p in locations}
        state.setdefault("shells", {})[key] = {"required": False}


def _check_shells(shells):
    pending = [shell for shell in shells.values() if shell.get("required")]
    running = sorted(shell["process"] for shell in pending if "process" in shell)
    if running:
        raise ValueError("Poll the outstanding Codex processes with write_stdin. Session IDs: " + ", ".join(running))
    if pending:
        # A Bash call can still be running even when the host never provided a handle.
        # Issue one confirmation per call. Retries alone never establish completion.
        code = pending[0].setdefault("confirmation", uuid.uuid4().hex)
        raise ValueError("Codex has not reported shell completion. Poll outstanding processes with write_stdin. "
                         "Only after the user confirms no process remains, run "
                         f"python3 .harness verify resolve-shell --confirm-no-process {code}")


def resolve_shell(root, token, code):
    """Reconcile one missing Codex callback without granting delivery or commit approval."""
    thread = os.environ.get("CODEX_THREAD_ID")
    if not thread or token != "codex:" + thread:
        raise ValueError("Shell recovery requires the current Codex session.")
    if not code or not re.fullmatch(r"[0-9a-f]{32}", code):
        raise ValueError("After user confirmation, supply --confirm-no-process with the code from Stop.")
    with proof_store.locked(root, "native:" + token):
        state = _state(root, token)
        shells = state.get("shells", {})
        if any("process" in shell for shell in shells.values()):
            raise ValueError("Poll outstanding processes with write_stdin before shell recovery.")
        for key, shell in shells.items():
            if shell.get("required") and shell.get("confirmation") == code and state["pending"].get(key):
                # Use the normal terminal path to observe late edits and retire unused commit admissions.
                _settle(state, key)
                proof_store.write_json(root, _record(token), state)
                return
        raise ValueError("No matching pending shell in this session. Check the latest Stop message.")


def _stop(root, token, state):
    # Only consecutive refusals of the same completed failure count. Any other
    # Stop decision (including an outstanding shell) breaks the streak.
    prior = state.pop("stop_failure", {})
    if state["mode"] == "off":
        return
    # Reconciliation records current edits without closing an outstanding
    # process. The matching terminal event still owns its original worktrees.
    views = {}
    _refresh_shells(state, views)
    shells = state.get("shells", {})
    legacy = set()
    for key in list(state["pending"]):
        if key not in shells:
            if token.startswith("codex:") and not state.get("baseline_event") and key != "delegation":
                legacy.update(p for p, note in state["pending"][key].items() if "paths" not in note)
            _settle(state, key, views=views)
    _carry_legacy_shells(state, views, legacy)
    _check_shells(shells)
    cleared = []
    for location, work in state["roots"].items():
        try:
            if _require_done(Path(location), token, work):
                cleared.append(location)
        except verification.FailedRun as failure:
            if state["mode"] != "enforce":
                raise
            same = prior.get("worktree") == location and prior.get("run") == failure.run_id
            count = prior["count"] + 1 if same else 1
            if count < 3:
                state["stop_failure"] = {"worktree": location, "run": failure.run_id, "count": count}
                raise ValueError(f"{failure} Stop {count}/3. {verification.END_OPTION}") from failure
            # Revalidate the exact run under the proof lock. A handoff leaves
            # this delivery pending and cannot clear another worktree's gate.
            verification.block(Path(location), token, failed_run=failure.run_id)

    # A new question in this session now starts from a discharged delivery.
    for location in cleared:
        work = state["roots"][location]
        if work["changed"] or work["touched"] or work["unproven"] or work.get("pull_head"):
            new = _new_root(Path(location))
            new["owned"] = {name: first for name, first in work["owned"].items() if name in new["baseline"]["entries"]}
            state["roots"][location] = new
            _publish_delivery(Path(location), token, state["mode"], new)


def respond(event_name, host, reason):
    result = None
    if event_name == "stop":
        if host == "antigravity":
            result = {"decision": "continue", "reason": reason} if reason else {"decision": "stop"}
        elif reason:
            result = {"decision": "block", "reason": reason}
    elif event_name == "pre-tool-use":
        if reason:
            result = deny(host, reason)
        elif host == "antigravity":
            result = {"decision": "allow"}
    elif event_name == "post-tool-use":
        if host == "antigravity":
            # PostToolUse only accepts an empty object. The Stop check retries
            # pending reconciliation, including any failure reported here.
            result = {}
            if reason:
                print(reason, file=sys.stderr)
        elif reason:
            result = {"hookSpecificOutput": {"hookEventName": "PostToolUse", "additionalContext": reason}}
    if result is not None:
        print(json.dumps(result, separators=(",", ":")))
    return 0


def main(event_name, host, payload, root):
    if host not in HOSTS or event_name not in ("pre-tool-use", "post-tool-use", "stop"):
        print("invalid native verification event or host", file=sys.stderr)
        return 2
    reason = None
    try:
        if event_name == "stop" and _stop_exempt(host, payload):
            return respond(event_name, host, None)
        root = find_root(Path(root)).resolve()
        first_event = None
        if event_name == "pre-tool-use":
            native = native_event(host, payload)
            restriction = role_denial(host, native, root)
            if restriction:
                return respond(event_name, host, restriction)
            # A running client can load this gate after its older SessionStart
            # already fired. The first native tool event still precedes the edit.
            if native.tool:
                first_event = "PreToolUse"
        token = session_token(host, payload)
        with proof_store.locked(root, "native:" + token):
            state = _state(root, token, first_event=first_event)
            try:
                if event_name == "pre-tool-use":
                    reason = _pre(host, payload, root, token, state)
                elif event_name == "post-tool-use":
                    _post(host, payload, state)
                else:
                    _stop(root, token, state)
            except (ValueError, OSError, KeyError, TypeError, AttributeError) as exc:
                reason = str(exc)
            if reason:
                state["diagnostic"] = {"event": event_name, "reason": reason}
                if state["mode"] in ("off", "observe"):
                    print(f"verify [{state['mode']}] {reason}", file=sys.stderr)
                    reason = None
            proof_store.write_json(root, _record(token), state)
    except (ValueError, OSError, KeyError, TypeError, AttributeError) as exc:
        reason = f"Unable to check project verification: {exc}"
    return respond(event_name, host, reason)
