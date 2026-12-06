"""Print the required independent review tier or validate its host-observed records."""
import argparse
import json
import os
import sys
from pathlib import Path

from doctor_fs import find_root
from snapshots import git


EFFORT = ("minimal", "low", "medium", "high", "xhigh", "max", "ultra")


def reviewer_count(paths):
    for name in paths:
        path = Path(name)
        if path.name in {"AGENTS.md", "CLAUDE.md", "GEMINI.md", "REVIEW.md", "SKILL.md"}:
            return 2
        if name in {"README.md", "STATE.md", "CHANGELOG.md"}:
            continue
        if path.suffix != ".md" or path.parts[0] not in {"docs", "changelog.d"}:
            return 2
    return 1


def subject(root):
    base = git(root, "rev-parse", "--verify", "origin/main^{commit}").decode().strip()
    head = git(root, "rev-parse", "--verify", "HEAD^{commit}").decode().strip()
    tree = git(root, "rev-parse", head + "^{tree}").decode().strip()
    paths = git(root, "diff", "--no-renames", "--name-only", "-z", base + "..." + head)
    names = [os.fsdecode(path) for path in paths.split(b"\0") if path]
    return {"base": base, "head": head, "tree": tree, "reviewers": reviewer_count(names)}


def validate(expected, record):
    parent, verifier, reviewers = record["parent"], record["verifier"], record["reviewers"]
    if not isinstance(reviewers, list) or len(reviewers) < expected["reviewers"]:
        raise ValueError("missing independent reviewers for this diff")
    sessions = set()
    for run in (parent, verifier, *reviewers):
        for key in ("session", "model", "effort"):
            value = run[key]
            if (not isinstance(value, str) or value != value.strip() or not value.isprintable()
                    or value.casefold() in {"", "unknown", "unconfirmed", "unobserved", "unspecified", "undisclosed"}):
                raise ValueError(f"missing observed {key}")
        identity = run["session"].split(":")[-1].casefold()
        if not identity or any(c.isspace() for c in run["session"]) or identity in sessions:
            raise ValueError("sessions must be distinct")
        sessions.add(identity)
        if run["model"] != parent["model"]:
            raise ValueError("model substitution")
        effort, floor = run["effort"], parent["effort"]
        if effort not in (*EFFORT, "native-inherited"):
            raise ValueError("unrecognized reasoning effort")
        if effort != floor and (effort not in EFFORT or floor not in EFFORT or EFFORT.index(effort) < EFFORT.index(floor)):
            raise ValueError("reduced or incomparable reasoning effort")
    for run in (verifier, *reviewers):
        if run["verdict"] != "PASS" or any(run[key] != expected[key] for key in ("base", "head", "tree")):
            raise ValueError("missing passing review for current base, head and tree")


def main(args):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--evidence", type=Path, help="JSON with parent, verifier and reviewers from host records")
    arg = parser.parse_args(args)
    try:
        result = subject(find_root(Path.cwd()))
        if arg.evidence:
            validate(result, json.loads(arg.evidence.read_text(encoding="utf-8")))
            result["verdict"] = "PASS"
        print(json.dumps(result))
        return 0
    except (ValueError, OSError, KeyError, TypeError) as err:
        print(f"review evidence: {err}", file=sys.stderr)
        return 1
