"""Select requirements from pinned Git objects and collect offline command evidence."""

from __future__ import annotations

import ast
import fnmatch
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import shlex
import subprocess
import sys
import tempfile


POLICY = ".harness/verify/checks.json"
PARSER = ".github/scripts/review_checklist_test.py"
GO_MODULE = "github.com/OpenSDLC-Dev/managed-agent-platform/"
FLAGS = "HARNESS_GO_TEST_FLAGS=-json"
HARNESS_PATHS = (
    ".harness/",
    "harness/",
    ".agents/",
    ".claude/",
    ".codex/",
    "tools/harnessdoctor/",
    "tools/harnesshook/",
    "tools/internal/harnesslaunch/",
)
HOST_GUIDES = ("AGENTS.md", "CLAUDE.md", "GEMINI.md")
TARGETS = {
    "harness": ["harness-doctor-test", "verify-commit-gate-test", "issue-triage-guard-test"],
    "review-grammar": ["review-checklist-test"],
    "ci-identifiers": ["identifiers-test"],
    "ci-pins": ["pins-test"],
    "ci-pipes": ["pipes-test"],
    "test-hygiene": ["test-hygiene-test"],
    "gcp-local": [
        "gcp-bootstrap-test",
        "gcp-dbinit-test",
        "gcp-mode2-secret-test",
        "gcp-native-edge-test",
        "gcp-split-check-test",
        "gcp-power-test",
        "gcp-tfvars-test",
        "gcp-env-targets-test",
    ],
}
CITATION_PACKAGES = ("./tools/changelog", "./tools/registrycheck", "./tools/sdkref")
ID = re.compile(r"^[a-z][a-z0-9-]{0,63}$")
RUNTIME_PATHS = ("internal/", "cmd/", "deploy/", "migrations/", "sdk/")


def _unique_fields(pairs):
    fields = {}
    for name, value in pairs:
        if name in fields:
            raise ValueError(f"duplicate JSON field {name}")
        fields[name] = value
    return fields


def validate_policy(raw):
    try:
        data = json.loads(raw, object_pairs_hook=_unique_fields)
    except (UnicodeError, ValueError) as exc:
        raise ValueError(f"invalid {POLICY}: {exc}") from exc
    if (
        not isinstance(data, dict)
        or set(data) not in ({"version", "checks"}, {"version", "checks", "exclusions"})
        or type(data["version"]) is not int
        or data["version"] != 1
        or not isinstance(data["checks"], list)
    ):
        raise ValueError(f"expected version 1 and a checks array in {POLICY}")
    seen = set()
    for item in data["checks"]:
        if not isinstance(item, dict) or set(item) not in ({"id", "when"}, {"id", "when", "check"}):
            raise ValueError(f"invalid check fields in {POLICY}")
        key = item["id"]
        if not isinstance(key, str) or not ID.fullmatch(key) or key in seen:
            raise ValueError(f"invalid or duplicate check ID in {POLICY}")
        seen.add(key)
        if (
            not isinstance(item["when"], list)
            or not item["when"]
            or not all(isinstance(x, str) and x for x in item["when"])
        ):
            raise ValueError(f"{key} needs at least one path pattern")
        if "check" in item:
            reserved = {"citations", "diff-whitespace", "fast", "full", "targeted-go", "project-entry"}
            if (
                key in TARGETS
                or key in reserved
                or key.startswith(("host-", "runtime-", "proposed-"))
                or not isinstance(item["check"], str)
                or not item["check"].strip()
            ):
                raise ValueError(f"{key} needs a distinct manual ID and check")
        elif key not in TARGETS and key != "citations":
            raise ValueError(f"unknown automated check {key}")
    exclusions = data.get("exclusions", [])
    if not isinstance(exclusions, list):
        raise ValueError(f"expected an exclusions array in {POLICY}")
    for row in exclusions:
        fields = {"condition", "package", "tests", "reason"}
        if isinstance(row, dict) and row.get("condition") == "offline":
            fields.add("variable")
        if not isinstance(row, dict) or set(row) != fields:
            raise ValueError("invalid exclusion fields")
        if row["condition"] not in {"offline", "non-linux", "non-linux-gnu", "windows", "root"}:
            raise ValueError("unknown exclusion condition")
        if "variable" in row and not re.fullmatch(r"RUN_(?:LIVE_[A-Z_]+|EVALS)", str(row["variable"])):
            raise ValueError("invalid opt-in variable")
        if not isinstance(row["package"], str) or not re.fullmatch(
            r"[A-Za-z][A-Za-z0-9./_-]*", row["package"]
        ):
            raise ValueError("exclusion requires an exact package")
        if (
            not isinstance(row["tests"], list)
            or not row["tests"]
            or not all(
                isinstance(test, str) and re.fullmatch(r"[A-Za-z][A-Za-z0-9_/-]*", test)
                for test in row["tests"]
            )
        ):
            raise ValueError("exclusion requires exact test identities")
        if not isinstance(row["reason"], str) or not row["reason"].strip():
            raise ValueError("exclusion requires a reason")
    return data["checks"], exclusions


def _review(snapshot):
    # Both the words and the glob semantics come from the trusted object, even on
    # a branch that edits its own checklist matcher. Never import the checkout's copy.
    source = snapshot.read(snapshot.base, PARSER)
    module = {"__name__": "_trusted_checklist", "__file__": str(snapshot.root / PARSER)}
    exec(compile(source, PARSER, "exec"), module)
    items = module["parse_checklist"](snapshot.read(snapshot.base, "REVIEW.md").decode())
    errors = module["validate_items"](items)
    if not {f"R{i:02}" for i in range(1, 17)} <= {item["id"] for item in items}:
        errors.append("the trusted project checklist must include R01 through R16")
    if errors:
        raise ValueError("invalid trusted REVIEW.md: " + ", ".join(errors))
    matches = module["match_items"](items, list(snapshot.changed))
    review = {
        item["id"]: {"id": item["id"], "check": item["check"], "hits": item["hits"]} for item in matches
    }
    # Older baselines call this same directory harness/. Keep the gate audit
    # when the migration itself or an early branch changes only its new path.
    gate_paths = [p for p in snapshot.changed if p.startswith(".harness/")]
    if gate_paths:
        r16 = next(item for item in items if item["id"] == "R16")
        audit = review.setdefault("R16", {"id": "R16", "check": r16["check"], "hits": []})
        audit["hits"] = sorted(set(audit["hits"]).union(gate_paths))
    return list(review.values())


def _runtime(path):
    if path in ("go.mod", "go.sum", "Dockerfile", "compose.yaml", "compose.yml"):
        return True
    if not path.startswith(RUNTIME_PATHS):
        return False
    return not (
        path.endswith(("_test.go", ".md"))
        or PurePosixPath(path).name.startswith("test_")
        or path.startswith("internal/testing/")
    )


def _optional(snapshot, rev, path):
    try:
        return snapshot.read(rev, path)
    except ValueError as exc:
        # Git distinguishes an absent path from a missing/unreadable object. Only
        # the former permits bootstrap or treating a deleted package as absent.
        if "does not exist in " in str(exc) or "exists on disk, but not in " in str(exc):
            return None
        raise


def _bootstrap(snapshot):
    # The first rollout has no policy file in origin/main. Its established Make
    # and skill targets still bind that run; a missing baseline is never an empty plan.
    makefile = snapshot.read(snapshot.base, "Makefile").decode()
    targets = [
        "test-fast",
        "verify",
        "harness-doctor-test",
        "review-checklist-test",
        "identifiers-test",
        "pins-test",
        "pipes-test",
        "test-hygiene-test",
    ]
    for target in targets:
        if not re.search(rf"^{target}:(?:\s|$)", makefile, re.M):
            raise ValueError(f"required target {target} is missing from trusted Makefile")
    rules = []
    docs = ["*.md", ".github/*", *[p + "*" for p in HARNESS_PATHS]]
    for key in ("ci-identifiers", "ci-pins", "ci-pipes"):
        rules.append({"id": key, "when": docs})
    rules += [
        {"id": "harness", "when": [*[p + "*" for p in HARNESS_PATHS], *HOST_GUIDES]},
        {"id": "review-grammar", "when": [".github/scripts/*", "REVIEW.md", ".harness/*"]},
        {"id": "test-hygiene", "when": ["*_test.go", ".github/scripts/test_hygiene*"]},
        {
            "id": "citations",
            "when": [
                "changelog.d/*",
                "docs/DIVERGENCES.md",
                "docs/REFERENCE_PROJECTS.md",
                "tools/sdkref/*",
            ],
        },
    ]
    return rules


def _packages(snapshot):
    packages = set()
    for p in snapshot.changed:
        if not p.endswith(".go") or p.startswith(HARNESS_PATHS):
            continue
        directory = str(PurePosixPath(p).parent)
        # Deleted source files still trigger the remaining package. A whole package
        # removed in this snapshot has no test binary; its consumers build in the baseline.
        if directory in packages:
            continue
        listing = _optional(snapshot, snapshot.tree, directory)
        if listing is not None and re.search(rb"(?m)^.+_test\.go$", listing):
            packages.add(directory)
    return {"./" + p for p in packages}


def plan(snapshot):
    if snapshot.purpose not in ("commit", "done"):
        raise ValueError("expected a commit or done snapshot")
    review = _review(snapshot)
    paths = snapshot.changed
    runtime = any(_runtime(p) for p in paths)
    harness = any(p.startswith(HARNESS_PATHS) or p in HOST_GUIDES or p == "Makefile" for p in paths)
    scope = "runtime" if runtime else "harness" if harness else "project"
    trusted = _optional(snapshot, snapshot.base, POLICY)
    proposed = _optional(snapshot, snapshot.tree, POLICY)
    working_rules, working_exclusions = validate_policy(proposed) if proposed is not None else ([], [])
    if trusted is None:
        rules = _bootstrap(snapshot)
        # Only the audited pre-harness skip matrix is accepted during rollout.
        # Changing the branch's matrix cannot grant its own tests an exclusion.
        canonical = json.dumps(working_exclusions, sort_keys=True, separators=(",", ":")).encode()
        exclusions = (
            working_exclusions if hashlib.sha256(canonical).hexdigest() == INITIAL_EXCLUSIONS else []
        )
    else:
        rules, exclusions = validate_policy(trusted)
    if proposed != trusted:
        rules = [*rules, *working_rules]
    required = set()
    manual = {}
    for rule in rules:
        hits = [p for p in paths if any(fnmatch.fnmatchcase(p, pattern) for pattern in rule["when"])]
        if not hits:
            continue
        key = rule["id"]
        if "check" not in rule:
            required.add(key)
            continue
        # Two definitions of the same manual item are two obligations during a
        # transition. Removing or renaming the working definition cannot vacate the base one.
        if key in manual and manual[key]["check"] != rule["check"]:
            key = "proposed-" + key
        if key in manual and manual[key]["check"] != rule["check"]:
            raise ValueError(f"duplicate manual proof identifier {key}")
        entry = manual.setdefault(key, {"id": key, "check": rule["check"], "hits": []})
        entry["hits"] = sorted(set(entry["hits"]).union(hits))
    review += manual.values()
    full = snapshot.purpose == "done"
    commands = [
        {
            "id": "diff-whitespace",
            "argv": ["git", "diff", "--check", "--no-ext-diff", snapshot.base, snapshot.tree],
        },
        {
            "id": "full" if full else "fast",
            "go_json": True,
            "argv": [
                "make",
                FLAGS,
                *(["verify"] if full else ["build", "crossbuild", "vet", "fmt-check", "test-fast"]),
            ],
        },
    ]
    for key in sorted(required.intersection(TARGETS)):
        if key != "harness" or not full:  # make verify already runs harness-doctor-test.
            commands.append({"id": key, "argv": ["make", *TARGETS[key]]})
    if not full:  # The uncached, full suite already executes every target package.
        packages = _packages(snapshot)
        if "citations" in required:
            packages.update(CITATION_PACKAGES)
        if packages:
            commands.append(
                {
                    "id": "targeted-go",
                    "go_json": True,
                    "argv": ["go", "test", "-count=1", "-json", "-timeout", "30m", *sorted(packages)],
                }
            )
    e2e = []
    if runtime:
        e2e += [
            {
                "id": "runtime-happy",
                "check": "Exercise the changed user flow through its real SDK, API, CLI or Compose entry point.",
            },
            {
                "id": "runtime-edge-1",
                "check": "Exercise a relevant boundary or failure through the same runtime.",
            },
            {
                "id": "runtime-edge-2",
                "check": "Exercise a second distinct boundary or failure through the same runtime.",
            },
        ]
    if harness:
        for host in ("claude", "codex", "antigravity"):
            e2e.append(
                {
                    "id": "host-" + host,
                    "check": f"Exercise the affected {host} client entry point with its native hooks and capture the decisions.",
                }
            )
    if not e2e and paths:
        e2e.append(
            {
                "id": "project-entry",
                "check": "Exercise the affected documentation, build, test or project command and capture its output.",
            }
        )
    return {"commands": commands, "review": review, "e2e": e2e, "scope": scope, "exclusions": exclusions}


# First rollout baseline, audited against the pre-migration repository's explicit
# Go/platform skip sites. Future changes to the matrix take effect from origin/main.
INITIAL_EXCLUSIONS = "5a0d455464be6e8230f87bf4c1b9134ab5f8d3eefdb79e8a7d5141ed8b725a16"
GNU_EXTENSION = re.compile(
    r"(?:find -print0|sort -z|a `sort -z` that sorts in byte order|xargs -0r|sha256sum -z|"
    r"an `rmdir -p --ignore-fail-on-non-empty` that prunes) is unavailable \(.+\); "
    r"these commands need GNU coreutils and findutils, or an implementation carrying the same flags"
)


def _excluded(rows, reason, env):
    for row in rows:
        condition = row["condition"]
        if condition == "non-linux-gnu":
            if sys.platform != "linux" and GNU_EXTENSION.fullmatch(reason):
                return True
            continue
        if reason != row["reason"]:
            continue
        if condition == "offline" and not env.get(row["variable"]):
            return True
        if condition == "root" and getattr(os, "geteuid", lambda: -1)() == 0:
            return True
        if condition == "non-linux" and sys.platform != "linux":
            return True
        if condition == "windows" and os.name == "nt":
            return True
    return False


SECRET_ENV = re.compile(
    r"(?i)(?:passw(?:or)?d|passwd|secret|token|api.?key|authorization|cookie|access.?key|credential|private.?key|connection.?string)"
)
_CREDENTIAL = re.compile(
    r"""(?ix)
    (?P<label>["']?(?:[A-Za-z0-9_./-]*[-_.])?(?:api[-_]?key|private[-_]?key|access[-_]?key|secret[-_]?key|client[-_]?secret|password|passwd|secret(?:[-_]access[-_]key)?|access[-_]key[-_]id|[a-z0-9_-]*token|authorization|proxy-authorization|set-cookie|cookie)["']?\s*[:=]\s*)
    (?P<value>\[REDACTED\]|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|(?:Bearer\s+|Basic\s+)?[^\s,;\]}]+)
    """
)
_BEARER = re.compile(r"(?i)\b(Bearer|Basic)\s+[a-z0-9+/_.=~-]+")
_TOKEN = re.compile(
    r"\b(?:sk-[\w-]{12,}|gh[pousr]_[A-Za-z0-9]{15,}|github_pat_[A-Za-z0-9_]{16,}|AKIA[A-Z0-9]{16}|xox[baprs]-[A-Za-z0-9-]{12,}|eyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+)\b"
)
_URL_PASSWORD = re.compile(r"(://[^/\s@:]+:)[^/\s@]+(@)")
_KEY_BEGIN = re.compile(r"-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----")
_KEY_END = re.compile(r"-----END (?:[A-Z0-9 ]+ )?PRIVATE KEY-----")


def _mask_value(match):
    value = match["value"]
    quote = value[0] if value.startswith(('"', "'")) else ""
    return match["label"] + quote + "[REDACTED]" + quote


class _Redactor:
    def __init__(self):
        self.values = sorted(
            {v for k, v in os.environ.items() if SECRET_ENV.search(k) and len(v) >= 4},
            key=len,
            reverse=True,
        )
        self.private_key = False

    def filter(self, value):
        # Go test events carry logical output in JSON strings. Decode before filtering
        # so escaped newlines, quotes and multi-line keys get the same redaction.
        for secret in self.values:
            value = value.replace(secret, "[REDACTED]")
        clean = []
        for line in value.splitlines(keepends=True):
            if self.private_key or _KEY_BEGIN.search(line):
                self.private_key = not bool(_KEY_END.search(line))
                clean.append("[REDACTED]" + ("\n" if line.endswith("\n") else ""))
                continue
            line = _CREDENTIAL.sub(_mask_value, line)
            line = _BEARER.sub(r"\1 [REDACTED]", line)
            line = _URL_PASSWORD.sub(r"\1[REDACTED]\2", line)
            clean.append(_TOKEN.sub("[REDACTED]", line))
        return "".join(clean)


def redact(text: str) -> str:
    return _Redactor().filter(text)


class _Counts:
    def __init__(self, env, exclusions):
        self.env = env
        self.conditions = {}
        for row in exclusions:
            for test in row["tests"]:
                self.conditions.setdefault((row["package"], test), []).append(row)
        self.n = {"passed": 0, "failed": 0, "skipped": 0}
        self.excluded = []
        self.issues = []
        self.go_tests = 0
        self.go_packages = set()
        self.finished_packages = set()
        self.go_reason = {}
        self.go_problems = {}
        self.go_package_failures = set()
        self.python_problems = {}
        self.package_output = {}
        self.python_count = None
        self.python_excluded = 0
        self.python_skips = []

    def go(self, data):
        action, package, test = data.get("Action"), data.get("Package"), data.get("Test")
        if not isinstance(package, str) or not isinstance(action, str):
            return
        key = (package, test)
        self.go_packages.add(package)
        if action == "output":
            output = data.get("Output", "")
            line = output.strip()
            if not test:
                if "[no test files]" in line:
                    self.package_output[package] = line
                return
            reason = re.search(r"\.go:\d+:\s*(.*)", line)
            if reason:
                self.go_reason[key] = reason[1]
            elif key in self.go_reason and output.startswith(("        ", "\t")) and line:
                # testing splits a multi-line Skipf message into indented output
                # events. Match the entire recorded reason against the frozen policy.
                self.go_reason[key] += " " + line
            return
        if action not in ("pass", "fail", "skip"):
            return
        if not test:
            self.finished_packages.add(package)
            if action == "fail":
                self.go_package_failures.add(package)
                self.go_problems.setdefault(package, {})
                self.issues.append("Go package failed: " + package)
            elif action == "skip" and package not in self.package_output:
                self.n["skipped"] += 1
                self.go_problems.setdefault(package, {})
                self.issues.append("Go package skipped without a no-test-files summary: " + package)
            self.package_output.pop(package, None)
            return
        self.go_tests += 1
        reason = self.go_reason.pop(key, "no reason in test output")
        if action == "pass":
            self.n["passed"] += 1
        elif action == "fail":
            self.go_problems.setdefault(package, {})[test] = "fail"
            self.issues.append(f"Go test failed: {package}/{test}")
        elif package.startswith(GO_MODULE) and _excluded(
            self.conditions.get((package[len(GO_MODULE) :], test), ()), reason, self.env
        ):
            self.excluded.append({"test": f"{package}/{test}", "reason": reason})
        else:
            self.n["skipped"] += 1
            self.go_problems.setdefault(package, {})[test] = "skip"
            self.issues.append(f"required Go test skipped: {package}/{test}: {reason}")

    def python(self, line):
        # -v supplies identity and reason. Compact unittest output may report a
        # skipped count only; it still fails closed for the anonymous remainder.
        value = line.strip()
        # unittest prints an identity in verbose progress and again in the
        # traceback heading, even in compact mode. Subtests add a stable suffix.
        diagnostic = re.fullmatch(r"(?:FAIL|ERROR|UNEXPECTED SUCCESS): (.+)", value)
        progress = re.fullmatch(
            r"(.+?) \.\.\. (FAIL|ERROR|unexpected success|expected failure|skipped .+)", value
        )
        if diagnostic or progress:
            case = (diagnostic or progress)[1]
            match = re.fullmatch(r"(\S+) \(([^)]+)\)(.*)", case)
            if not match:
                return
            method, identity, subtest = match.groups()
            # Older unittest and class/module setup errors print the containing
            # class/module, while current TestCase output includes the method.
            if not identity.endswith("." + method):
                identity += "." + method
            subtest = subtest.strip()
            if progress and progress[2].startswith("skipped "):
                description = progress[2].removeprefix("skipped ")
                try:
                    reason = ast.literal_eval(description)
                except (ValueError, SyntaxError):
                    reason = description
                package, _, test = identity.rpartition(".")
                if _excluded(self.conditions.get((package, test), ()), reason, self.env):
                    self.python_excluded += 1
                    self.excluded.append({"test": identity, "reason": reason})
                    return
                self.python_skips.append(identity + ": " + str(reason))
            self.python_problems.setdefault(identity, set()).add(subtest)
            return
        match = re.fullmatch(r"Ran (\d+) tests? in [^\s]+s", value)
        if match:
            self.python_count = int(match[1])
            return
        if self.python_count is None or not re.fullmatch(r"(?:OK|FAILED)(?: \(.+\))?", value):
            return
        details = {key.strip(): int(n) for key, n in re.findall(r"([a-zA-Z ]+?)=(\d+)", value)}
        skipped = details.get("skipped", 0)
        failed = sum(n for key, n in details.items() if key.strip() != "skipped")
        self.n["passed"] += max(0, self.python_count - skipped - failed)
        self.n["failed"] += failed
        required = max(0, skipped - self.python_excluded)
        self.n["skipped"] += required
        if required:
            self.issues.append(
                "required Python test skipped: " + (", ".join(self.python_skips) or str(required))
            )
        if failed:
            self.issues.append("Python failures, errors or unexpected results: " + str(failed))
        self.python_count, self.python_excluded, self.python_skips = None, 0, []

    def failure_summary(self):
        """A package/parent failing due to its children is one failure per leaf."""
        ids = set()
        failed_go = 0
        for package, tests in self.go_problems.items():
            if not tests:
                ids.add("go-package:" + package)
                failed_go += int(package in self.go_package_failures)
                continue
            parents = set()
            for name in tests:
                pieces = name.split("/")
                parents.update("/".join(pieces[:i]) for i in range(1, len(pieces)))
            for name, action in tests.items():
                if name not in parents:
                    ids.add(f"go:{package}/{name}")
                    failed_go += int(action == "fail")
        for test, variants in self.python_problems.items():
            for subtest in variants - {""} or {""}:
                ids.add(("python:" + test + " " + subtest).rstrip())
        return sorted(ids), failed_go


def _command(check, checkout, artifacts, env, exclusions):
    key, argv = check["id"], check["argv"]
    if (
        not isinstance(key, str)
        or not ID.fullmatch(key)
        or not isinstance(argv, list)
        or not argv
        or not all(isinstance(s, str) and s for s in argv)
    ):
        raise ValueError("invalid verification command")
    log = artifacts / (key + ".log")
    counts, redactor, metadata = _Counts(env, exclusions), _Redactor(), _Redactor()
    fd, tmp = tempfile.mkstemp(dir=artifacts, prefix=".capturing-")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as stream:
            stream.write("$ " + redact(shlex.join(argv)) + "\n")
            try:
                with subprocess.Popen(
                    argv,
                    cwd=checkout,
                    env=env,
                    stdin=subprocess.DEVNULL,
                    stdout=subprocess.PIPE,
                    stderr=subprocess.STDOUT,
                    text=True,
                    errors="replace",
                    encoding="utf-8",
                ) as proc:
                    for line in proc.stdout:
                        if line.startswith("{"):
                            try:
                                raw = json.loads(line)
                            except ValueError:
                                raw = None
                            if isinstance(raw, dict) and "Action" in raw and "Package" in raw:
                                data = raw.copy()
                                if isinstance(data.get("Output"), str):
                                    data["Output"] = redactor.filter(data["Output"])
                                for field in ("Package", "Test"):
                                    if isinstance(data.get(field), str):
                                        data[field] = metadata.filter(data[field])
                                counts.go(data)
                                # Reformat native events only after removing secrets.
                                stream.write(json.dumps(data, ensure_ascii=True) + "\n")
                                continue
                        line = redactor.filter(line)
                        counts.python(line)
                        stream.write(line)
                    status = proc.wait()
            except OSError as exc:
                status = None
                counts.issues.append("cannot run command: " + redact(str(exc)))
            if status != 0:
                counts.issues.append("command exit " + str(status))
            if check.get("go_json") and counts.go_tests == 0:
                counts.issues.append("missing Go -json test results")
            if check.get("go_json") and counts.go_packages != counts.finished_packages:
                missing = ", ".join(sorted(counts.go_packages - counts.finished_packages))
                counts.issues.append("incomplete Go package results: " + missing)
            if counts.python_count is not None:
                counts.issues.append("incomplete Python test summary")
            reason = "; ".join(counts.issues)
            stream.write(f"\nexit {status}\n" + (reason or "PASS") + "\n")
        if log.is_symlink():
            raise ValueError("refusing a symlinked proof log")
        os.replace(tmp, log)
    finally:
        Path(tmp).unlink(missing_ok=True)
    failure_ids, failed_go = counts.failure_summary()
    counts.n["failed"] += failed_go
    return {
        "id": key,
        "passed": not bool(reason),
        "log": log.name,
        "failure_ids": failure_ids,
        "counts": counts.n,
        "excluded": counts.excluded,
        "reason": reason,
        "returncode": status,
    }


def environment():
    from commands import git_environment

    env = git_environment()
    # The general proof runner has no paid/live opt-in. Prevent flags inherited
    # from a caller from spending money or filtering down the required test set.
    for name in list(env):
        if name.startswith("RUN_LIVE_") or name in {
            "RUN_EVALS",
            "GOFLAGS",
            "MAKEFLAGS",
            "GNUMAKEFLAGS",
            "MFLAGS",
        }:
            del env[name]
    # Ignore user-level go env flags and workspaces that could select a different
    # module or silently filter tests. The module cache and proxy environment remain.
    env.update(GOENV="off", GOWORK="off")
    return env


def execute(plan, checkout: Path, artifacts: Path, note=None):
    if artifacts.is_symlink():
        raise ValueError("refusing a symlinked proof directory")
    artifacts.mkdir(mode=0o700, parents=True, exist_ok=True)
    env = environment()
    results = []
    for check in plan["commands"]:
        if note is not None:
            note("Running " + check["id"])
        results.append(_command(check, checkout, artifacts, env, plan.get("exclusions", [])))
    return results
