"""新 repair 的 D ∩ F 补入、变化行索引与新增项 resolved 证据门。"""
import re

from mdf_core.lifecycle.incremental_plan import classify
from .fact_rules import rule_paths_at
from .incremental_route import old_findings
from .scope import review_document
from .testing_inputs import testing_page
from .worktree import git


def added_paths(repo, left, head, config, changed, selected, contracts, previous, *, testing_pages=True):
    findings = {item['path'] for item in old_findings(previous).values()}
    rules = rule_paths_at(repo, left, required=True) | rule_paths_at(repo, head, required=True)
    blocked = set(selected) | set(contracts) | rules
    return sorted(path for path in (set(changed) - blocked) & findings
                  if not config.is_ignored(path) and (
                      (testing_pages and testing_page(path)) or classify(path) == 'code' and not review_document(path)))


def _hunk_lines(patch):
    added, deleted = set(), set()
    old = new = None
    for line in patch.splitlines():
        if line.startswith('@@ '):
            match = re.match(r'@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@', line)
            old, new = (int(match.group(1)), int(match.group(2))) if match else (None, None)
            continue
        if old is None:
            continue
        if line.startswith('+'):
            added.add(new)
            new += 1
        elif line.startswith('-'):
            deleted.add(old)
            old += 1
        elif line.startswith(' '):
            old += 1
            new += 1
    return added, deleted


def _blob_lines(repo, ref, path):
    try:
        shown = git(repo, 'show', f'{ref}:{path}', check=False)
    except UnicodeDecodeError:
        return 0
    if shown.returncode:
        return 0
    text = shown.stdout
    if not text:
        return 0
    return text.count('\n') + (0 if text.endswith('\n') else 1)


def change_index(repo, left, head, rows, patches):
    index = {}
    for path, row in rows.items():
        added, deleted = _hunk_lines(patches.get(path, ''))
        binary = bool(row['is_binary'])
        textless = bool(binary or (row['added'] == 0 and row['deleted'] == 0 and not added and not deleted))
        index[path] = dict(added=sorted(added), deleted=sorted(deleted), textless=textless,
                           left_count=0 if binary else _blob_lines(repo, left, path),
                           head_count=0 if binary else _blob_lines(repo, head, path))
    return index


def cited_lines(evidence, path):
    pattern = r'(?<![\w./-])' + re.escape(path) + r':([1-9]\d*)(?:-[1-9]\d*)?\b'
    return [int(match.group(1)) for match in re.finditer(pattern, evidence)]


def _changed_line(info, line):
    if line in info['deleted'] and line <= info['left_count']:
        return True
    if line in info['added'] and line <= info['head_count']:
        return True
    return False


def added_resolved_ok(evidence, finding_path, reviewed, lines):
    hits = [(path, line) for path in reviewed for line in cited_lines(evidence, path)]
    if not hits:
        return False
    if testing_page(finding_path):
        return any(path == finding_path and path in lines and _changed_line(lines[path], line) for path, line in hits)
    own = lines.get(finding_path) or {}
    if own.get('textless'):
        return any(_textless_hit(finding_path, path, line, lines) for path, line in hits)
    return any(_changed_line(lines[path], line) for path, line in hits if path in lines)


def _textless_hit(finding_path, path, line, lines):
    info = lines.get(path)
    if not info:
        return False
    if path == finding_path:
        return 1 <= line <= max(info['left_count'], info['head_count'])
    return _changed_line(info, line)
