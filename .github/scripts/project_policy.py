"""Check repository conventions against the PR base and the candidate checkout."""
import argparse
import os
import re
import subprocess
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / ".harness"))
from doctor_fs import check_links


MIGRATIONS = "internal/store/migrations"
VERSION = re.compile(r"([0-9]{4})_[a-z0-9_]+\.sql")
PLAN = re.compile(r"([0-9]{2,})_[a-z0-9][a-z0-9.-]*\.md")
STATUSES = {"draft", "approved", "in-progress", "archived"}
REGISTER = "docs/DIVERGENCES.md"
GUIDES = ("README.md", "REVIEW.md", ".harness/README.md", "docs/ARCHITECTURE.md", "docs/REFERENCE_PROJECTS.md", REGISTER)
UNLINKED_PRODUCT_CITATION = re.compile(
    r"""\bAGENTS\.md(?:['’]s|\s+(?:['"“‘]|principle\b|standing product decisions\b))"""
    r"|\bper AGENTS\.md\b|\bdesign principle\s*#?\d+\b|\bARCHITECTURE\.md\s*§", re.I)


def check_references(root, guides=GUIDES):
    errors = []
    for guide in guides:
        try:
            text = (root / guide).read_text(encoding="utf-8")
            check_links(root, guide, text)
            if guide == REGISTER:
                for number, line in enumerate(text.splitlines(), 1):
                    if UNLINKED_PRODUCT_CITATION.search(line):
                        errors.append(f"{guide}:{number}: link the current contract as evidence")
        except (OSError, ValueError) as exc:
            errors.append(str(exc))
    return errors


def git(root, *args):
    return [os.fsdecode(s) for s in subprocess.check_output(["git", *args], cwd=root).split(b"\0") if s]


def check_migrations(root, base):
    def migrations_at(commit):
        return {p for p in git(root, "ls-tree", "-z", "--name-only", f"{commit}:{MIGRATIONS}") if p.endswith(".sql")}
    common = subprocess.check_output(["git", "merge-base", base, "HEAD"], cwd=root, text=True).strip()
    old = migrations_at(common)
    upstream = migrations_at(base)
    highest = max((int(VERSION.fullmatch(name)[1]) for name in upstream), default=0)
    changed = git(root, "diff", "--no-ext-diff", "--no-renames", "-z", "--name-only",
                  "--diff-filter=DMRT", common, "--", MIGRATIONS)
    errors = [f"{p}: merged migration changed" for p in changed if Path(p).name in old]
    versions = set()
    for path in sorted((root / MIGRATIONS).glob("*.sql")):
        if path.name in old:
            continue
        match = VERSION.fullmatch(path.name)
        if not match or path.is_symlink() or not path.is_file():
            errors.append(f"{path.name}: expected a regular NNNN_name.sql file")
            continue
        if path.name in upstream:
            identical = subprocess.check_output(["git", "show", f"{base}:{MIGRATIONS}/{path.name}"], cwd=root)
            if path.read_bytes() != identical:
                errors.append(f"{path.name}: conflicts with an upstream migration")
            continue
        number = int(match[1])
        if number <= highest or number in versions:
            errors.append(f"{path.name}: expected a unique number above {highest:04}")
        versions.add(number)
    return errors


def check_plans(root):
    errors, numbers = [], set()
    for path in sorted((root / "docs/plan").glob("*.md")):
        match = PLAN.fullmatch(path.name)
        if not match or int(match[1]) in numbers:
            errors.append(f"{path.name}: expected a unique numbered plan")
        else:
            numbers.add(int(match[1]))
        lines = path.read_text(encoding="utf-8").splitlines()
        end = lines.index("---", 1) if "---" in lines[1:] else 0
        status = [s.removeprefix("status:").strip() for s in lines[1:end] if s.startswith("status:")]
        if lines[:1] != ["---"] or len(status) != 1 or status[0] not in STATUSES:
            errors.append(f"{path.name}: expected one supported status in opening frontmatter")
    return errors


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", default="origin/main")
    args = parser.parse_args()
    root = Path(__file__).resolve().parents[2]
    findings = check_migrations(root, args.base) + check_plans(root) + check_references(root)
    print("\n".join(findings) if findings else "migration history, plan metadata and contributor references: OK")
    raise SystemExit(bool(findings))
