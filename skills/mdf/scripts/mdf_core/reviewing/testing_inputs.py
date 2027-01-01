"""只在材料证明与交付审查中区分测试说明和执行输入。"""
import re

from mdf_core.execution.modules import SUITE_DOC_DIR, match, source_modules
from mdf_core.execution.playbooks import PLAYBOOK_DIR, validate_playbook
from mdf_core.execution.verification import parse_named_commands
from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.yamlutil import frontmatter_span, parse_yaml
from .fact_rules import rule_paths_at
from .git_evidence import blob_contents, changes
from .worktree import git, sha


def testing_page(path):
    return path.startswith(SUITE_DOC_DIR + '/') and path.endswith('.md')


def recorded_testing_selection(saved, *, repair=False):
    """新派发用当前测试说明页规则；重放已落盘轮次时沿用该轮 plan 记录的选集。"""
    if saved is None:
        return True
    plan = saved.get('plan') or {}
    if 'testing_changes' in plan or 'testing_restored' in plan:
        return True
    if repair:
        return any(testing_page(path) for slot in plan.get('slots') or [] for path in slot.get('paths') or [])
    return False


def tool_input(config, path):
    for module in config.modules.values():
        for suite in (module.quick, module.smoke, module.release):
            if any(match(path, pattern.removeprefix('./')) for pattern in (*suite.tests, *suite.extra_inputs, *module.extra_inputs)):
                return True
    return False


def _key_count(value):
    if isinstance(value, dict):
        return len(value) + sum(map(_key_count, value.values()))
    if isinstance(value, list):
        return sum(map(_key_count, value))
    return 0


def _document(raw):
    text = raw.decode('utf-8')
    if '\0' in text:
        raise ValueError('含二进制内容')
    start, end, body = frontmatter_span(text)
    header = text[start:end]
    meta = parse_yaml(header)
    # 子集每个映射条目占一行。按解析后保留的条目数检查覆盖，列表中不同对象允许同名键。
    lines = (line.strip() for line in header.splitlines())
    keys = sum(1 for line in lines if line and not line.startswith('#') and
               (not line.startswith('- ') or re.match(r'^[A-Za-z_][A-Za-z0-9_-]*\s*:', line[2:].strip())))
    if keys != _key_count(meta):
        raise ValueError('重复的 frontmatter 键')
    return meta, text[body:]


def _members(repo, ref, named, suite):
    entries = git(repo, 'ls-tree', '-rz', ref, '--', PLAYBOOK_DIR).stdout.split('\0')
    files = {}
    for entry in entries:
        if not entry.endswith('.md'):
            continue
        header, path = entry.split('\t', 1)
        mode, kind, oid = header.split()
        if mode != '100644' or kind != 'blob':
            raise ValueError('无法核对 playbook')
        files[path] = oid
    blobs = dict(blob_contents(repo, files.values()))
    return {path: oid for path, oid in files.items()
            if suite in validate_playbook(path, set(named), *_document(blobs[oid]))['suites']}


def _inputs(repo, ref, path, raw):
    config = source_modules(repo, ref)[0]
    if (config.fact_owns(path) or tool_input(config, path) or path in rule_paths_at(repo, ref, required=True)
            or any(p.startswith('./') and match(path, p[2:]) for m in config.modules.values() for p in m.sourceset)):
        raise ValueError('兼任其他输入')
    meta, _ = _document(raw)
    meta.pop('evidence', None)
    named = config.named_owner()
    name = path[len(SUITE_DOC_DIR) + 1:-3]
    if name not in named:
        return meta
    commands, parallel = parse_named_commands(meta)
    members = _members(repo, ref, named, name)
    if not commands and not members:
        raise ValueError('无可用命令或 playbook')
    for key in ('command', 'commands', 'parallel'):
        meta.pop(key, None)
    return named[name], commands, parallel, members, meta


def description_only(repo, base, tip, path, row):
    if not testing_page(path) or row['binary'] or row['old'] != '100644' or row['new'] != '100644':
        return False
    try:
        blobs = dict(blob_contents(repo, (row['before'], row['after'])))
        return _inputs(repo, base, path, blobs[row['before']]) == _inputs(repo, tip, path, blobs[row['after']])
    except (MDFError, ValueError, RecursionError):
        return False


def input_changes(repo, steps):
    return [(base, tip, path) for tip, base, items in steps for path, row in sorted(items.items())
            if testing_page(path) and not description_only(repo, base, tip, path, row)]


def integration_inputs(repo, paths, commits, merges):
    """逐笔检查两侧普通提交与 merge 相对第一父的实际结果，不能只比较净差异。"""
    pages = {p for p in paths if testing_page(p)}
    if not pages:
        return []
    rows = changes(repo, set(commits))
    parents = {m['commit']: sha(repo, m['commit'] + '^1') for m in merges}
    rows = {**rows, **changes(repo, {f'{tip} {base}' for tip, base in parents.items()})}
    steps = []
    for tip in sorted(rows):
        items = {p: row for p, row in rows[tip].items() if p in pages}
        if items:
            base = parents.get(tip) or sha(repo, tip + '^1')
            steps.append((tip, base, items))
    return input_changes(repo, steps)
