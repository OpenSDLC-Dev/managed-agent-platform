"""Collect the checks for an exact Git tree, seal the report, and verify its receipts."""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import posixpath
import re
import subprocess
import sys
import tempfile
import time
import uuid

import checks
from doctor_fs import find_root
from proof_store import digest, encoded, ensure_dir, locked, read_json, safe, session_key, write_bytes, write_json
from snapshots import capture
import reviews


VERSION = 1


def _verifier_header(fields):
    labels = (("VERDICT", "verdict"), ("GIT-TREE", "tree"), ("SESSION", "session"),
              ("MODEL", "model"), ("EFFORT", "effort"))
    return [f"{label}: {fields[key]}" for label, key in labels]


def _session(explicit):
    if explicit:
        return explicit
    for host, variable in (("codex", "CODEX_THREAD_ID"), ("claude", "CLAUDE_CODE_SESSION_ID"),
                           ("antigravity", "ANTIGRAVITY_CONVERSATION_ID")):
        value = os.environ.get(variable)
        if value:
            return f"{host}:{value}"
    return "manual"


def _prefix(session, purpose):
    if purpose not in {"commit", "done"} or not session:
        raise ValueError("a session and a valid verification purpose are required")
    return f"sessions/{session_key(session)}/{purpose}"


def _subject(snap, session):
    return {"version": VERSION, "session": session, "purpose": snap.purpose,
            "base": snap.base, "head": snap.head, "tree": snap.tree, "fingerprint": snap.fingerprint}


def _current(root, purpose, session):
    pointer = read_json(root, _prefix(session, purpose) + "-run.json")
    if not isinstance(pointer, dict) or not re.fullmatch(r"[0-9a-f]{64}", str(pointer.get("fingerprint"))):
        raise ValueError(f"no verification run for {session} ({purpose})")
    run_id = pointer.get("run")
    if not isinstance(run_id, str) or not re.fullmatch(r"[0-9a-f]{32}", run_id):
        raise ValueError("malformed verification run pointer")
    directory = f"proof/{pointer['fingerprint'][:12]}/{run_id}"
    return pointer, directory


def _unchanged(snap, record, session):
    for key, expected in _subject(snap, session).items():
        if record.get(key) != expected:
            raise ValueError(f"verified {key} changed; rerun verify for the current {snap.purpose} tree")


def _proof_file(root, directory, name):
    if not isinstance(name, str) or name != Path(name).name or name in {"", ".", ".."} or "\\" in name:
        raise ValueError("invalid proof artifact name")
    return safe(root, directory + "/" + name)


def _check_logs(root, record):
    for name, expected in record["artifacts"].items():
        path = _proof_file(root, record["directory"], name)
        if not path.is_file() or digest(path.read_bytes()) != expected:
            raise ValueError(f"proof artifact missing or changed: {name}")


def _one_line(value, field):
    if not isinstance(value, str) or not value.strip() or any(c in value for c in "\r\n\x00"):
        raise ValueError(f"{field} requires a nonempty, single-line observation")
    return checks.redact(value.strip())


def _probe(check_id, spec, checkout, root, directory):
    if not isinstance(spec, dict):
        raise ValueError(f"{check_id}: specify argv, expect and note")
    argv = spec.get("argv")
    if not isinstance(argv, list) or not argv or not all(isinstance(s, str) and s for s in argv):
        raise ValueError(f"{check_id}: argv must be a nonempty array of strings")
    needle = _one_line(spec.get("expect"), check_id + ".expect")
    note = _one_line(spec.get("note"), check_id + ".note")
    logfile = "probe-" + digest(check_id.encode())[:16] + ".log"
    # The probe definition is explicitly supplied by the operator. Only the output,
    # sanitized argv and observation are persisted. No shell expansion is performed.
    with tempfile.TemporaryFile() as output:
        try:
            child = subprocess.run(argv, cwd=checkout, stdin=subprocess.DEVNULL, stdout=output,
                                   stderr=subprocess.STDOUT, timeout=1800, env=checks.environment())
            rc = child.returncode
        except (OSError, subprocess.TimeoutExpired) as exc:
            output.write(str(exc).encode("utf-8", "replace"))
            rc = 1
        output.seek(0)
        text = checks.redact(output.read().decode("utf-8", "replace"))
    found = needle in text
    reason = "" if not rc and found else f"exit {rc}, expected output {needle!r} present={found}"
    write_bytes(root, directory + "/" + logfile, text.encode())
    return {"id": check_id, "passed": not reason, "log": logfile, "reason": reason,
            "note": note, "argv": [checks.redact(s) for s in argv],
            "counts": {"passed": 0, "failed": int(bool(reason)), "skipped": 0}, "excluded": []}


def _known_items(plan):
    return {item["id"] for item in plan["review"] + plan["e2e"]}


def _report(record, verdict, observations=None, trailer=""):
    observations = observations or {}
    results = record["results"]
    counts = {key: sum(r["counts"].get(key, 0) for r in results) for key in ("passed","failed","skipped")}
    fields = [f"VERDICT: {verdict}", f"CHANGE: {record['change']}", f"SCOPE: {record['scope']} ({record['purpose']})",
              f"TREE-FINGERPRINT: {record['fingerprint']}", f"GIT-TREE: {record['tree']}",
              f"BASE: {record['base']}", f"SESSION: {record['session']}", f"RUN: {record['run']}",
              f"TESTS: {counts['passed']} passed, {counts['failed']} failed, {counts['skipped']} required skipped",
              "TRIGGERED:"]
    for result in results:
        status_text = "pass" if result["passed"] else "fail"
        proof = ".verify/" + record["directory"] + "/" + result["log"]
        fields.append(f"- {result['id']}: {status_text} {result.get('note') or result.get('reason','')} [{proof}]")
    for key, item in sorted(observations.get("review", {}).items()):
        fields.append(f"- {key}: {item['note']} [.verify/{record['directory']}/{item['proof']}]")
    fields.append("E2E: " + (", ".join(record["required_e2e"]) or "no runtime behavior in this change"))
    if "verifier" in observations:
        verifier = observations["verifier"]
        fields.append(f"VERIFIER: {verifier['session']} {verifier['model']} {verifier['effort']} "
                      f"{verifier['verdict']} [.verify/{record['directory']}/{verifier['report']}]")
        peers = observations["peer_reviews"]
        fields.append(f"REVIEWERS: {', '.join(peers['sessions'])} [.verify/{record['directory']}/{peers['report']}]")
    fields.append("NOT CHECKED:")
    excluded = [item for r in results for item in r.get("excluded", [])]
    for item in excluded:
        fields.append("- " + json.dumps(item, ensure_ascii=False, sort_keys=True))
    extra = observations.get("not_checked", [])
    fields.extend("- " + reason for reason in extra)
    if not excluded and not extra:
        fields.append("- none declared")
    if trailer:
        fields.append(trailer)
    return ("\n".join(fields) + "\n").encode()


def _write_current(root, receipt, report, worktree_handoff):
    """Publish the latest human-readable view while holding the worktree report lock."""
    if worktree_handoff is not None:
        write_bytes(root, "NEEDS-HUMAN.md", worktree_handoff)
    write_bytes(root, "evidence.md", report)
    write_json(root, ".verify-stamp.json", receipt)


def _publish(root, receipt, report, worktree_handoff=None):
    # A session's immutable artifacts and receipt remain available when another
    # session updates the two human-facing files in this worktree.
    directory = receipt["directory"]
    write_bytes(root, directory + "/evidence.md", report)
    if worktree_handoff is not None:
        write_bytes(root, directory + "/worktree-handoff.md", worktree_handoff)
    write_json(root, directory + "/stamp.json", receipt)
    write_json(root, _prefix(receipt["session"], receipt["purpose"]) + "-stamp.json", receipt)
    with locked(root, "latest-report"):
        _write_current(root, receipt, report, worktree_handoff)


def _record_failure(root, session, record, failures, note):
    name = _prefix(session, record["purpose"]) + "-failures.json"
    past = read_json(root, name, {})
    note = " ".join(note.split())
    latest = {}
    for result in failures:
        # The same failing leaf may appear in the baseline and a targeted suite
        # during this run. A command-level fallback is for anonymous failures.
        for key in result.get("failure_ids") or ["command:" + result["id"]]:
            if key in latest:
                continue
            history = past.get(key, [])
            if not any(item["fingerprint"] == record["fingerprint"] and item["note"] == note
                       for item in history):
                history = [*history, {
                    "run": record["run"], "at": record["time"], "fingerprint": record["fingerprint"],
                    "reason": result["reason"], "note": note,
                    "log": record["directory"] + "/" + result["log"],
                    "digest": record["artifacts"][result["log"]],
                }][-3:]
            latest[key] = history
    # An intervening pass (including a successful run) resets the missed check.
    write_json(root, name, latest)
    exhausted = {key: history for key, history in latest.items() if len(history) == 3}
    if not exhausted:
        return None

    def markdown(directory):
        lines = ["# Verification needs human input", "", f"Session {session}", f"Git tree {record['tree']}"]
        for key, rounds in sorted(exhausted.items()):
            lines.extend(["", f"## {key}"])
            for index, attempt in enumerate(rounds, 1):
                target = posixpath.relpath(attempt["log"], directory)
                lines.append(f"{index}. {attempt['note'] or 'No repair hypothesis supplied'}. "
                             f"{attempt['reason']} [output]({target})")
        lines.extend(["", "Resolve the failed check or its prerequisite and run verification again."])
        return ("\n".join(lines) + "\n").encode()

    attachments = {r["log"]: r["digest"] for rounds in exhausted.values() for r in rounds}
    return markdown(record["directory"]), markdown("."), attachments


def run(root, purpose, session, change, probes=None, note=""):
    change = _one_line(change, "change summary")
    probes = probes or {}
    if not isinstance(probes, dict):
        raise ValueError("probe input must be an object keyed by triggered check ID")
    with capture(root, purpose, session) as snap:
        plan = checks.plan(snap)
        unknown = set(probes) - _known_items(plan)
        if unknown:
            raise ValueError("untriggered probe IDs: " + ", ".join(sorted(unknown)))
        subject = _subject(snap, session)
        run_id = uuid.uuid4().hex
        directory = f"proof/{snap.fingerprint[:12]}/{run_id}"
        artifacts = ensure_dir(root, directory)
        prefix = _prefix(session, purpose)
        pointer = {"run": run_id, "fingerprint": snap.fingerprint, "state": "running"}
        with locked(root, prefix):
            write_json(root, prefix + "-run.json", pointer)
        with snap.checkout() as checkout:
            results = checks.execute(plan, checkout, artifacts)
        for key, spec in sorted(probes.items()):
            with snap.checkout() as checkout:
                results.append(_probe(key, spec, checkout, root, directory))
        required_commands = [item["id"] for item in plan["commands"]]
        if [r["id"] for r in results] != required_commands + sorted(probes):
            raise ValueError("runner returned an incomplete or reordered check set")
        record = {**subject, "run": run_id, "directory": directory, "time": int(time.time()),
                  "scope": plan["scope"], "change": change, "results": results,
                  "plan_hash": digest(encoded(plan)), "required_e2e": [x["id"] for x in plan["e2e"]],
                  "required_review": [x["id"] for x in plan["review"]], "probes": sorted(probes)}
        if purpose == "done":
            record["required_reviewers"] = reviews.reviewer_count(snap.changed)
        record["artifacts"] = {r["log"]: digest(_proof_file(root, directory, r["log"]).read_bytes())
                               for r in results}
    with capture(root, purpose, session) as current:
        _unchanged(current, record, session)
    failures = [r for r in results if not r["passed"] or r["counts"].get("failed") or r["counts"].get("skipped")]
    with locked(root, prefix):
        if read_json(root, prefix + "-run.json") != pointer:
            raise ValueError("a newer verification run superseded this one")
        blocker = _record_failure(root, session, record, failures, checks.redact(note))
        verdict = "BLOCKED" if blocker else "FAIL" if failures else "UNSTAMPED"
        write_json(root, directory + "/run.json", record)
        write_json(root, prefix + "-run.json", {**pointer, "state": verdict, "record": digest(encoded(record))})
        template = {"review": {key: {"note": "", "proof": ""} for key in record["required_review"] if key not in probes},
                    "not_checked": []}
        if purpose == "done":
            template["verifier"] = {"session": "", "model": "", "effort": "", "verdict": "",
                                    "tree": record["tree"], "report": "verifier.md"}
            template["peer_reviews"] = {"report": "reviews.json"}
            target = {k: record[k] for k in ("base", "head", "tree")}
            child = dict(target, session="", model="", effort="", verdict="")
            draft = {"parent": {"session": session, "model": "", "effort": ""},
                     "verifier": child, "reviewers": [child] * record["required_reviewers"]}
            write_json(root, directory + "/reviews-template.json", draft)
            header = "\n".join(_verifier_header(template["verifier"])) + "\n\n"
            write_bytes(root, directory + "/verifier-template.md", header.encode())
        write_json(root, directory + "/observations.json", template)
        report = _report(record, verdict)
        receipt = {**subject, "run": run_id, "directory": directory, "verdict": verdict, "trailer": "",
                   "record": digest(encoded(record)), "report": digest(report), "time": record["time"]}
        worktree_handoff = None
        if blocker:
            archived, worktree_handoff, attachments = blocker
            receipt.update(blocker=digest(archived), worktree_blocker=digest(worktree_handoff),
                           blocker_artifacts=attachments)
            write_bytes(root, directory + "/NEEDS-HUMAN.md", archived)
        _publish(root, receipt, report, worktree_handoff)
    return receipt


def _load_run(root, snap, session):
    pointer, directory = _current(root, snap.purpose, session)
    if pointer["fingerprint"] != snap.fingerprint:
        raise ValueError("verification target changed; rerun verify")
    record = read_json(root, directory + "/run.json")
    if not record or digest(encoded(record)) != pointer.get("record"):
        raise ValueError("verification run is incomplete or its record changed")
    _unchanged(snap, record, session)
    if record["directory"] != directory or record["run"] != pointer["run"]:
        raise ValueError("verification run identity differs")
    if digest(encoded(checks.plan(snap))) != record["plan_hash"]:
        raise ValueError("triggered checks changed; rerun verification")
    _check_logs(root, record)
    return pointer, record


def _observations(root, record, supplied):
    if supplied is None:
        supplied = read_json(root, record["directory"] + "/observations.json")
    if not isinstance(supplied, dict) or set(supplied) - {"review", "not_checked", "verifier", "peer_reviews"}:
        raise ValueError("observations must contain review and not_checked")
    review = supplied.get("review", {})
    if not isinstance(review, dict):
        raise ValueError("expected an observation for each triggered review item")
    expected = set(record["required_review"]) - set(record["probes"])
    if set(review) != expected:
        raise ValueError("review observations must cover exactly: " + ", ".join(sorted(expected)))
    validated = {}
    for key, item in review.items():
        if not isinstance(item, dict):
            raise ValueError(f"{key}: provide a note and proof filename")
        note = _one_line(item.get("note"), key)
        artifact = item.get("proof")
        if artifact not in record["artifacts"]:
            raise ValueError(f"{key}: cite an artifact captured by this run")
        if _proof_file(root, record["directory"], artifact).stat().st_size == 0:
            raise ValueError(f"{key}: cited artifact is empty")
        validated[key] = {"note": note, "proof": artifact}
    boundaries = supplied.get("not_checked", [])
    if not isinstance(boundaries, list):
        raise ValueError("not_checked must be a list of boundaries and reasons")
    notes = {"review": validated, "not_checked": [_one_line(item, "not_checked") for item in boundaries]}
    if record["purpose"] == "done":
        verifier = supplied.get("verifier")
        fields = ("session", "model", "effort", "verdict", "tree", "report")
        if not isinstance(verifier, dict) or not all(verifier.get(k) for k in fields):
            raise ValueError("attach the independent verifier report, session, model, effort, verdict and tree")
        checked = {key: _one_line(verifier[key], "verifier." + key) for key in fields}
        if (checked["session"].split(":")[-1] == record["session"].split(":")[-1]
                or checked["tree"] != record["tree"] or checked["verdict"] != "PASS"):
            raise ValueError("independent PASS for this Git tree is required")
        attachment = _proof_file(root, record["directory"], checked["report"])
        if attachment.suffix != ".md" or attachment.name in {"evidence.md", "NEEDS-HUMAN.md"}:
            raise ValueError("attach a separate Markdown verifier report")
        content = attachment.read_bytes()
        text = content.decode("utf-8")
        if not text.strip() or checks.redact(text) != text:
            raise ValueError("supply a nonempty, redacted verifier report")
        expected = _verifier_header(checked)
        lines = text.splitlines()
        if lines[:5] != expected or lines[5:6] != [""] or not any(line.strip() for line in lines[6:]):
            raise ValueError("the independent report differs from its required header or lacks evidence")
        checked["sha256"] = digest(content)
        notes["verifier"] = checked
        peers = supplied.get("peer_reviews")
        if not isinstance(peers, dict) or not peers.get("report"):
            raise ValueError("attach independent reviewer evidence for this delivery")
        peer_path = _proof_file(root, record["directory"], peers["report"])
        if peer_path.suffix != ".json" or not peer_path.is_file():
            raise ValueError("attach a JSON report from the independent reviews")
        data = peer_path.read_bytes()
        proof = json.loads(data)
        expected = {k: record[k] for k in ("base", "head", "tree")}
        reviews.validate(dict(expected, reviewers=record["required_reviewers"]), proof)
        if (proof["parent"]["session"] != record["session"]
                or any(proof["verifier"][k] != checked[k] for k in ("session", "model", "effort", "verdict", "tree"))):
            raise ValueError("review evidence does not belong to this development and verification session")
        notes["peer_reviews"] = {"report": peer_path.name, "sha256": digest(data),
                                "sessions": [r["session"] for r in proof["reviewers"]]}
    return notes


def _fresh(record):
    try:
        age_limit = int(os.environ.get("VERIFY_STAMP_MAX_AGE", "3600"))
    except ValueError as exc:
        raise ValueError("VERIFY_STAMP_MAX_AGE must be a positive number of seconds") from exc
    age = time.time() - record["time"]
    if age_limit < 1 or age < -1 or age > age_limit:
        raise ValueError("verification proof expired; rerun verify")


def stamp(root, purpose, session, observations=None):
    from gates import session_mode
    if session_mode(root, session) != "enforce":
        raise ValueError("A verification stamp requires an enforcing session.")
    with capture(root, purpose, session) as snap, locked(root, _prefix(session, purpose)):
        pointer, record = _load_run(root, snap, session)
        if pointer["state"] not in {"UNSTAMPED", "PASS"}:
            raise ValueError("completed passing checks are required before stamping")
        _fresh(record)
        for result in record["results"]:
            if not result["passed"] or result["counts"]["failed"] or result["counts"]["skipped"]:
                raise ValueError(f"{result['id']}: required check failed or skipped")
        missing = set(record["required_e2e"]) - set(record["probes"])
        if missing:
            raise ValueError("run the required real probes using --probes: " + ", ".join(sorted(missing)))
        notes = _observations(root, record, observations)
        proof_id = digest(encoded([pointer["record"], notes]))
        count = len(record["results"]) + len(notes["review"])
        trailer = f"Verified-by: {record['scope']},checks({count}),proof({proof_id[:16]}) (fp:{snap.fingerprint[:12]})"
        report = _report(record, "PASS", notes, trailer)
        receipt = {**_subject(snap, session), "run": record["run"], "directory": record["directory"],
                   "verdict": "PASS", "trailer": trailer, "record": pointer["record"],
                   "report": digest(report), "time": record["time"], "observations": notes}
        _publish(root, receipt, report)
        write_json(root, _prefix(session, purpose) + "-run.json", {**pointer, "state": "PASS"})
        return receipt


def status(root, purpose, session):
    with capture(root, purpose, session) as snap, locked(root, _prefix(session, purpose)):
        pointer, record = _load_run(root, snap, session)
        receipt = read_json(root, _prefix(session, purpose) + "-stamp.json")
        if not isinstance(receipt, dict) or receipt.get("verdict") not in {"PASS", "BLOCKED"}:
            raise ValueError("a passing verification stamp is required")
        _unchanged(snap, receipt, session)
        directory = record["directory"]
        if receipt != read_json(root, directory + "/stamp.json") or receipt["record"] != pointer["record"]:
            raise ValueError("verification stamp does not match the recorded run")
        report = safe(root, directory + "/evidence.md").read_bytes()
        if digest(report) != receipt["report"] or receipt["verdict"] != pointer["state"]:
            raise ValueError("verification evidence was modified")
        worktree_handoff = None
        if receipt["verdict"] == "PASS":
            _fresh(record)
            notes = _observations(root, record, receipt.get("observations"))
            proof_id = digest(encoded([pointer["record"], notes]))
            count = len(record["results"]) + len(notes["review"])
            expected = f"Verified-by: {record['scope']},checks({count}),proof({proof_id[:16]}) (fp:{snap.fingerprint[:12]})"
            if receipt["trailer"] != expected or report != _report(record, "PASS", notes, expected):
                raise ValueError("verification report or trailer differs from the sealed results")
        else:
            blocker = safe(root, directory + "/NEEDS-HUMAN.md").read_bytes()
            if not blocker or digest(blocker) != receipt.get("blocker"):
                raise ValueError("missing or modified human handoff")
            for path, expected in receipt.get("blocker_artifacts", {}).items():
                if digest(safe(root, path).read_bytes()) != expected:
                    raise ValueError("human handoff log differs from its sealed result")
            worktree_handoff = safe(root, directory + "/worktree-handoff.md").read_bytes()
            if digest(worktree_handoff) != receipt["worktree_blocker"]:
                raise ValueError("archived worktree handoff differs from its sealed result")
        with locked(root, "latest-report"):
            latest = read_json(root, ".verify-stamp.json")
            if not isinstance(latest, dict):
                raise ValueError("missing current worktree stamp")
            if latest.get("run") == record["run"]:
                if latest != receipt or safe(root, "evidence.md").read_bytes() != report:
                    raise ValueError("worktree evidence differs from its sealed report")
                if receipt["verdict"] == "BLOCKED":
                    published = safe(root, "NEEDS-HUMAN.md").read_bytes()
                    if digest(published) != receipt.get("worktree_blocker", receipt["blocker"]):
                        raise ValueError("worktree human handoff differs from the recorded blocker")
            elif purpose == "done":
                # A parallel session published since this delivery was signed.
                # Put the report just verified back at the path named in AGENTS.md.
                _write_current(root, receipt, report, worktree_handoff)
        return receipt


def _input(path):
    return json.loads(Path(path).read_bytes()) if path else None


def main(argv):
    parser = argparse.ArgumentParser(
        prog="python3 .harness verify", formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog="Example probe file for the project-entry check:\n" + json.dumps({"project-entry": {
            "argv": ["python3", ".harness", "doctor", "check"], "expect": "harness-doctor: OK",
            "note": "The registered adapters match their sources."}}, indent=2))
    parser.add_argument("action", choices=("triggers","run","stamp","status"))
    parser.add_argument("--for", dest="purpose", choices=("commit","done"), default="done")
    parser.add_argument("--session", help="session token from the native startup receipt")
    parser.add_argument("--change", default="Verify the current project changes")
    parser.add_argument("--note", default="", help="repair hypothesis for this verification run")
    parser.add_argument("--probes", metavar="PATH", help="JSON file keyed by triggered probe IDs")
    parser.add_argument("--observations", help="review observations and verification boundaries for stamp")
    args = parser.parse_args(argv)
    try:
        root = find_root(Path.cwd())
        session = _session(args.session)
        if args.action == "triggers":
            with capture(root, args.purpose, session) as snap:
                print(json.dumps({**_subject(snap, session), **checks.plan(snap)}, indent=2, ensure_ascii=False))
            return 0
        if args.action == "run":
            receipt = run(root, args.purpose, session, args.change, _input(args.probes), args.note)
        elif args.action == "stamp":
            receipt = stamp(root, args.purpose, session, _input(args.observations))
        else:
            receipt = status(root, args.purpose, session)
        print(f"VERDICT: {receipt['verdict']} ({receipt['purpose']}, fp:{receipt['fingerprint'][:12]})")
        print(f"Evidence: .verify/{receipt['directory']}/evidence.md")
        if receipt["trailer"]:
            print(receipt["trailer"])
        elif receipt["verdict"] == "UNSTAMPED":
            print(f"Complete .verify/{receipt['directory']}/observations.json and run verify stamp --for {args.purpose}.")
        return int(receipt["verdict"] in {"FAIL", "BLOCKED"})
    except (OSError, ValueError, KeyError, TypeError) as exc:
        print(f"verify: {exc}", file=sys.stderr)
        return 1
