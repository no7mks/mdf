# /// script
# requires-python = ">=3.11"
# dependencies = ["pyyaml==6.0.3"]
# ///
"""Repository checks only. Not shipped with the Skill.
D2 decides the CLI runtime and YAML library. S14 can keep or replace this tool.
"""

import os
import re
import subprocess
import sys
from datetime import datetime
from pathlib import Path
from urllib.parse import unquote

import yaml


def git(*args):
    return subprocess.check_output(["git", *args], text=True).rstrip("\n")


os.chdir(git("rev-parse", "--show-toplevel"))
ROOT = Path.cwd()
SKILL = Path("skills/mdf")
ENTRY = SKILL / "SKILL.md"
ROUTES = [SKILL / name for name in ("intents", "references", "guidelines")]
FENCE = re.compile(r"^\s*(`{3,}|~{3,})")
CODE = re.compile(r"(?<!`)(`+)(?!`).*?(?<!`)\1(?!`)", re.S)
LINK = re.compile(
    r"(?:\[[^\n]*?\]\(|^[ \t]*\[[^\]\n]+\]:)\s*"
    r"(<[^>\n]*>|(?:\\.|[^\s()<>]|\([^()\s]*\))+)",
    re.M,
)
errors = []


def error(path, line, message):
    errors.append(f"{path}:{line}: {message}")


def yaml_error(path, exc, offset=0):
    mark = getattr(exc, "problem_mark", None)
    line = mark.line + 1 if mark else 1
    error(path, line + offset, getattr(exc, "problem", None) or str(exc).splitlines()[0])


def front_matter(lines):
    if not lines or lines[0] != "---" or "---" not in lines[1:]:
        error(ENTRY, 1, "missing or incomplete YAML front matter")
        return
    try:
        data = yaml.safe_load("\n".join(lines[1:lines.index("---", 1)]))
    except yaml.YAMLError as exc:
        yaml_error(ENTRY, exc, 1)
        return
    if not isinstance(data, dict):
        error(ENTRY, 2, "front matter must be a mapping")
        return
    for key in ("name", "description"):
        value = data.get(key)
        if not isinstance(value, str) or not value.strip():
            error(ENTRY, 2, f"front matter requires a non-empty string for {key}")


def prose(path, lines):
    # Keep line numbers intact when removing code.
    fence = None
    for number, line in enumerate(lines, 1):
        if fence:
            marker = line.strip()
            if marker.startswith(fence) and not marker.strip(fence[0]):
                fence = None
        elif match := FENCE.match(line):
            fence = match[1]
            start = number
        else:
            continue
        lines[number - 1] = ""
    if fence:
        error(path, start, "unclosed code fence")
    return CODE.sub(lambda m: "\n" * m[0].count("\n"), "\n".join(lines))


def local_links(path, text):
    boundary = SKILL if path.is_relative_to(SKILL) else Path()
    for match in LINK.finditer(text):
        raw = match[1].removeprefix("<").removesuffix(">")
        if re.match(r"[a-zA-Z][a-zA-Z0-9+.-]*:|//", raw):
            continue
        name = re.split(r"[?#]", raw, 1)[0]
        if not name:
            continue
        name = unquote(re.sub(r"\\([()])", r"\1", name))
        target = Path(name[1:]) if name.startswith("/") else path.parent / name
        try:
            target = target.resolve().relative_to(ROOT)
            valid = target.is_relative_to(boundary) and target.exists()
        except (OSError, ValueError, RuntimeError):
            valid = False
        if not valid:
            error(path, text.count("\n", 0, match.start()) + 1, f"invalid local link: {raw}")
        yield target


def check():
    paths = map(Path, git("ls-files", "-co", "--exclude-standard", "-z").split("\0"))
    files = {p for p in paths if p.is_file()}
    if ENTRY not in files:
        error(ENTRY, 1, "missing Skill entry")
    graph = {}
    yaml_count = md_count = link_count = 0
    for path in sorted(files):
        if path.suffix.lower() in {".yaml", ".yml"}:
            yaml_count += 1
            try:
                list(yaml.safe_load_all(path.read_bytes()))
            except yaml.YAMLError as exc:
                yaml_error(path, exc)
        elif path.suffix.lower() == ".md":
            md_count += 1
            try:
                lines = path.read_text(encoding="utf-8").splitlines()
            except UnicodeDecodeError as exc:
                error(path, exc.object[:exc.start].count(b"\n") + 1, "invalid UTF-8")
                continue
            if path == ENTRY:
                front_matter(lines)
            text = prose(path, lines)
            if not path.is_relative_to(SKILL / "assets"):
                links = list(local_links(path, text))
                graph[path] = links
                link_count += len(links)

    seen = set()
    pending = [ENTRY]
    while pending:
        path = pending.pop()
        if path not in seen:
            seen.add(path)
            pending.extend(graph.get(path, []))
    routes = {p for p in files if p.suffix.lower() == ".md" and any(d in p.parents for d in ROUTES)}
    for path in sorted(routes - seen):
        error(path, 1, "unreachable from SKILL.md")
    return [
        f"YAML files: {yaml_count}",
        f"Markdown files: {md_count}",
        f"Skill front matter: {int(ENTRY in files)}",
        f"Local links: {link_count}",
        f"Route files: {len(routes)}",
    ]


try:
    head = git("rev-parse", "--verify", "--quiet", "HEAD")
except subprocess.CalledProcessError:
    head = "unborn"
state = "dirty" if git("status", "--porcelain") else "clean"
counts = check()
flow = subprocess.run(
    [sys.executable, "tests/test_git_flow.py"], text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT
)
counts.append(flow.stdout.rstrip())
if flow.returncode:
    error(Path("tests/test_git_flow.py"), 1, f"Git Flow tests exited with {flow.returncode}")
verification = subprocess.run(
    [sys.executable, "tests/test_verification.py"], text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT
)
counts.append(verification.stdout.rstrip())
if verification.returncode:
    error(Path("tests/test_verification.py"), 1, f"Verification tests exited with {verification.returncode}")
coverage = subprocess.run(
    [sys.executable, "tests/test_coverage.py"], text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT
)
counts.append(coverage.stdout.rstrip())
if coverage.returncode:
    error(Path("tests/test_coverage.py"), 1, f"Coverage tests exited with {coverage.returncode}")
code = int(bool(errors))
log = Path(".logs") / f"check-{datetime.now():%Y%m%d-%H%M%S-%f}.log"
log.parent.mkdir(exist_ok=True)
report = "\n".join([
    f"HEAD: {head}", f"Worktree: {state}", *counts, *errors,
    "FAIL" if errors else "PASS", f"Exit code: {code}", "",
])
log.write_text(report, encoding="utf-8")
print(report, end="")
print(f"Log: {log}")
raise SystemExit(code)
