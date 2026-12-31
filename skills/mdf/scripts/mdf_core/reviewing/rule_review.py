"""普通完整轮审阅的规则原文与逐身份覆盖。"""
from difflib import unified_diff
from pathlib import Path

from mdf_core.execution.modules import source_modules
from mdf_core.inspection.code_size import is_test_source
from mdf_core.lifecycle.incremental_plan import CONTRACTS, config_paths
from mdf_core.workspace.merge_policy import ancestor
from .evidence import current_session
from .fact_rules import declared_rule_paths, load_rule_at_tree, manifest_at_tree, tree_entry
from .git_evidence import changes
from .materials import fail
from .testing_inputs import tool_input
from .scope import selected_diff
from .worktree import git


def declarations(repo, ref):
    return dict(declared_rule_paths(manifest_at_tree(repo, ref, required=False) or {}))


def direct_input(path, configs):
    return bool(config_paths([path]) or is_test_source(Path(path))
                or any(c.owns(path) or tool_input(c, path) for c in configs))


def rule_blob(repo, ref, stage, path):
    if not path:
        return dict(present=False, stage=stage)
    value = load_rule_at_tree(repo, ref, stage, path)
    mode, _, oid = tree_entry(repo, ref, path).split()[:3]
    return dict(value, oid=oid, mode=mode)


def ordinary_changes(repo, left, head):
    """完整轮沿第一父链逐步核对。diff-tree 默认省略 merge，逐笔显式指定比较端点。"""
    if left == head:
        return []
    session = current_session(repo)
    if session is not None:
        return session.ordinary_changes(left, head, lambda: _ordinary_changes(repo, left, head), consumer='rule_review.ordinary_changes')
    return _ordinary_changes(repo, left, head)


def _ordinary_changes(repo, left, head):
    pairs = [(head, left)]
    if ancestor(repo, left, head):
        lines = git(repo, 'rev-list', '--reverse', '--first-parent', '--parents', head, '^' + left).stdout.splitlines()
        if lines and lines[0].split()[1:2] == [left]:
            pairs = [line.split()[:2] for line in lines]
    items = changes(repo, {f'{tip} {base}' for tip, base in pairs})
    return [(tip, base, items.get(tip, {})) for tip, base in pairs]


def rule_diffs(repo, left, head):
    """与上一份已验依据比较。途中变更逐笔保留，包括还原和目标切换。"""
    if left == head:
        return []
    old = declarations(repo, left)
    rows = []
    for tip, base, touched in ordinary_changes(repo, left, head):
        new = declarations(repo, tip) if '.mdf/manifest.yaml' in touched else old
        for stage in sorted(old.keys() | new.keys()):
            a, b = old.get(stage), new.get(stage)
            if a == b and a not in touched:
                continue
            before = rule_blob(repo, base, stage, a)
            after = rule_blob(repo, tip, stage, b)
            diff = ''.join(unified_diff(before.get('content', '').splitlines(True), after.get('content', '').splitlines(True),
                                        a or '/dev/null', b or '/dev/null'))
            rows.append(dict(left=base, head=tip, stage=stage, before=before, after=after, diff=diff))
        old = new
    return rows


def direct_rules(repo, rows, changed):
    paths = set()
    for item in rows:
        configs = [source_modules(repo, item[k])[0] for k in ('left', 'head')]
        for key in ('before', 'after'):
            path = item[key].get('path')
            if path in changed and direct_input(path, configs):
                paths.add(path)
    return paths


def check_rule(repo, plan, tip, base, path, row, left, head):
    """规则证据不代替实现、工具、测试或 contract 的覆盖。"""
    inputs = [d for d in plan.get('rule_diffs', []) if d['left'] == base and d['head'] == tip]
    bound = any(path in (d['before'].get('path'), d['after'].get('path')) for d in inputs)
    if path in CONTRACTS:
        bound |= any(d['head'] == tip and d['path'] == path for d in plan.get('policy_diffs', []))
    configs = [source_modules(repo, ref)[0] for ref in (base, tip)]
    if direct_input(path, configs):
        bound &= any(path in slot['paths'] for slot in plan['slots'])
    if any(m.contract(path) for c in configs for m in c.modules.values()):
        bound &= path in plan['contract_changes']
    if bound and not row['binary'] and {row['old'], row['new']} <= {'000000', '100644', '100755'}:
        return
    fail('规则或兼任路径未覆盖', left=left, head=head, commit=tip, path=path, reason='uncovered',
         next_action='核对完整轮原文、直接路径和契约覆盖，无法表达时保留现场')


def policy_diffs(repo, left, head):
    if left == head or not ancestor(repo, left, head):
        return []
    return [dict(left=base, head=tip, path=path, diff=selected_diff(repo, base, tip, [path]))
            for tip, base, items in ordinary_changes(repo, left, head) for path in sorted(CONTRACTS.intersection(items))]
