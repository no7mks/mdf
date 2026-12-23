"""代码审查按固定 source 的 module 归属过滤；文档不进强制 paths。"""
from copy import deepcopy
from pathlib import Path

import pytest

from mdf_test_support import git, mdf, payload, write_work_objectives
from support_delivery import commit, local_repo
from test_ci_review import commit_review_context, passing
from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.context import context
from mdf_core.reviewing.report import validate


def feature_context(python_exe, tmp_path, repo):
    from mdf_core.lifecycle.delivery_state import locate
    from mdf_core.lifecycle.consolidation import update_child_objects

    result = payload(mdf(python_exe, 'start', '--repo', str(repo), '--kind', 'feature',
                         '--proposal', 'prp-0001', '--roster', 'solo',
                         '--objectives-file', str(write_work_objectives(tmp_path))))
    work = Path(result['worktree'])
    root, data = locate(work)
    (root / 'CHANGE.md').write_text(
        '---\nchange_kind: feature\nsource_branch: feature/service-health\nproposals: [prp-0001]\n---\n')
    update_child_objects(work, root, data)
    initial = commit_review_context(python_exe, work)
    assert initial['delivery_base'] == initial['policy_ref'] == result['start_commit']
    assert initial['incomplete'] == [] and initial['paths'] == ['src/service.py']
    return work, initial


def review(work, original, explicit):
    if explicit:
        return context(work, against=original['policy_ref'])
    return context(work, original['source'], 'HEAD', original['policy_ref'])


def assert_scope(work, ctx, left, head, paths):
    plan = ctx['review_plan']
    assert plan['left'] == left and plan['head'] == head
    assert ctx['paths'] == paths and ctx['incomplete'] == []
    assert ctx['rules']['modules'] == (work / '.mdf/modules.yaml').read_text()
    assert plan['rules_sha256'] == ctx['rules_sha256']
    assert [(s['slot_id'], s['shard_id'], s['paths']) for s in plan['slots']] == [('r1', 'full', paths)]
    assert ctx['diff'] == git(work, 'diff', '--full-index', '--no-renames', left, head, '--', *paths).stdout


def write_rule(repo, text):
    manifest = repo / '.mdf/manifest.yaml'
    manifest.write_text(manifest.read_text() + '\nrules:\n  code-review: .mdf/review.md\n')
    (repo / '.mdf/review.md').write_text(text)


def check_divergence(repo, work, initial, explicit, old, head):
    base = initial['policy_ref']
    write_rule(repo, '按目标分支审查。\n')
    (repo / 'src/target-only.py').write_text('target_only = True\n')
    commit(repo)
    target = git(repo, 'rev-parse', 'develop').stdout.strip()
    assert len({base, head, target}) == 3
    assert git(work, 'merge-base', '--all', head, target).stdout.split() == [base]
    if explicit:
        current = context(work, against=target)
        assert current['mode'] == 'against' and current['scope'] == 'head'
        assert current['against'] == target and current['head'] == head
        assert not {'merge_base', 'delivery_base', 'review_base', 'policy_ref', 'target_diff'} & current.keys()
        assert current['rules'] == old['rules'] and current['rules_sha256'] == old['rules_sha256']
        assert current['rules']['project']['content'] == '按当前 HEAD 审查。\n'
        assert_scope(work, current, target, head, ['src/service.py', 'src/target-only.py'])
        assert '-target_only = True' in current['diff']
        field = 'against'
    else:
        current = context(work, initial['source'], head, target)
        assert current['scope'] == 'delivery' and current['review_head'] == head
        assert current['merge_base'] == current['delivery_base'] == current['review_base'] == base
        assert current['policy_ref'] == target and current['target'] == 'develop'
        assert old['rules']['project'] is None
        assert current['rules']['project'] == {'path': '.mdf/review.md', 'content': '按目标分支审查。\n'}
        assert current['rules_sha256'] != old['rules_sha256']
        assert_scope(work, current, base, head, ['src/service.py'])
        assert current['diff'] == old['diff'] and current['target_paths'] == ['src/target-only.py']
        assert current['target_diff'] == git(repo, 'diff', '--full-index', base, target, '--', 'src/target-only.py').stdout
        field = 'policy_ref'

    def state():
        return {p: p.read_bytes() for root in (repo, work) for p in root.rglob('*') if p.is_file()}

    report = passing(old)
    before = state()
    inputs = deepcopy((current, report))
    with pytest.raises(MDFError) as error:
        validate(current, report)
    assert error.value.code == 'invalid_review_report' and str(error.value) == f'$ 报告 {field} 与本轮不符'
    assert (current, report) == inputs and state() == before
    assert validate(current, passing(current))['decision'] == 'pass'
    assert review(work, initial, explicit) == old


@pytest.mark.parametrize('explicit', [False, True])
@pytest.mark.parametrize('change', ['modify', 'delete', 'move-in', 'move-out'])
def test_review_excludes_unowned_and_ignored_changes(python_exe, tmp_path, explicit, change):
    repo = local_repo(tmp_path)
    # 保留原来的先增后删，另在真正的左端点跟踪文件，才能触发删除和跨界 rename。
    tracked = '.codex/skills/mdf/tracked.py'
    owned = 'src/tracked.py'
    if change != 'modify':
        git(repo, 'checkout', 'develop')
        original = repo / (owned if change == 'move-in' else tracked)
        original.parent.mkdir(parents=True, exist_ok=True)
        original.write_text('tracked = 42\n')
        commit(repo)
    work, initial = feature_context(python_exe, tmp_path, repo)
    vendor = work / '.codex/skills/mdf/tool.py'
    vendor.parent.mkdir(parents=True, exist_ok=True)
    vendor.write_text('vendor = 1\n')
    vendor.with_name('SKILL.md').write_text('# Installed MDF\n')
    project = work / 'src/moved.py'
    if change == 'move-in':
        project.write_text('project = 1\n')
    generated = work / 'src/generated.py'
    generated.write_text('generated = 1\n')
    modules = work / '.mdf/modules.yaml'
    modules.write_text(modules.read_text().replace('    ignore: []',
        '    ignore:\n      - pattern: src/generated.py\n        reason: generated'))
    commit(work)
    if change == 'delete':
        vendor.unlink()
        (work / tracked).unlink()
        write_rule(work, '按当前 HEAD 审查。\n')
    elif change == 'move-in':
        project.rename(vendor.with_name('new.py'))
        (work / owned).rename(work / tracked)
    elif change == 'move-out':
        vendor.rename(project)
        (work / tracked).rename(work / owned)
    else:
        vendor.write_text('vendor = 2\n')
    generated.write_text('generated = 2\n')
    (work / 'src/service.py').write_text('project = 2\n')
    document = work / 'docs/system/interfaces/api.md'
    document.write_text(document.read_text() + '\n项目事实变更。\n')
    commit(work)
    base = initial['policy_ref']
    head = git(work, 'rev-parse', 'HEAD').stdout.strip()
    changes = git(work, 'diff', '--name-status', '-M100%', base, head, '--', tracked, owned, str(vendor)).stdout.splitlines()
    # tool.py 在起点尚不存在，modify 和 move-in 到 HEAD 都是新增。
    added_tool = 'A\t.codex/skills/mdf/tool.py'
    if change == 'modify':
        assert changes == [added_tool]
    elif change == 'delete':
        assert changes == [f'D\t{tracked}']
    elif change == 'move-in':
        assert changes == [added_tool, f'R100\t{owned}\t{tracked}']
    elif change == 'move-out':
        assert changes == [f'R100\t{tracked}\t{owned}']
    expected = ['src/service.py']
    if change in ('move-in', 'move-out'):
        expected.append(owned)
    if change == 'move-out':
        expected.append('src/moved.py')
    ctx = review(work, initial, explicit)
    assert 'src/service.py' in ctx['paths']
    assert 'docs/system/interfaces/api.md' not in ctx['paths']
    assert 'src/generated.py' not in ctx['paths']
    assert not any(p.startswith('.codex/') for p in ctx['paths'])
    assert '.codex/skills/mdf' not in ctx['diff']
    assert 'generated = ' not in ctx['diff']
    assert ('src/moved.py' in ctx['paths']) == (change == 'move-out')
    assert_scope(work, ctx, base, head, sorted(expected))
    assert validate(ctx, passing(ctx))['decision'] == 'pass'
    if change == 'delete':
        check_divergence(repo, work, initial, explicit, ctx, head)


@pytest.mark.parametrize('explicit', [False, True])
@pytest.mark.parametrize('owners', ['outside', 'one', 'all'])
def test_review_uses_source_ownership_and_overlapping_ignore(python_exe, tmp_path, explicit, owners):
    work, initial = feature_context(python_exe, tmp_path, local_repo(tmp_path))
    modules = work / '.mdf/modules.yaml'
    module = modules.read_text().split('  default:\n', 1)[1]
    ignored = module.replace('    ignore: []',
        '    ignore:\n      - pattern: src/new.py\n        reason: generated')
    if owners == 'outside':
        config = 'modules:\n  default:\n' + ignored.replace('src/**', 'other/**')
    else:
        config = 'modules:\n  default:\n' + ignored + '  overlapping:\n' + (ignored if owners == 'all' else module)
    modules.write_text(config)
    (work / 'src/new.py').write_text('new = True\n')
    commit(work)
    head = git(work, 'rev-parse', 'HEAD').stdout.strip()
    ctx = review(work, initial, explicit)
    assert ('src/new.py' in ctx['paths']) == (owners == 'one')
    assert ('+new = True' in ctx['diff']) == (owners == 'one')
    assert ctx['rules']['modules'] == config and 'scope' not in ctx['rules']
    modules.write_text(config + '\nbudgets:\n  quick: 60\n')
    if explicit:
        with pytest.raises(MDFError, match='clean|dirty_worktree') as error:
            context(work, against=initial['policy_ref'])
        assert error.value.code == 'dirty_worktree'
        assert modules.read_text() == config + '\nbudgets:\n  quick: 60\n'
        assert git(work, 'rev-parse', 'HEAD').stdout.strip() == head
        commit(work)
        repeated = context(work, against=initial['policy_ref'])
        assert repeated['paths'] == ctx['paths']
        assert repeated['rules']['modules'] == modules.read_text()
        assert repeated['rules_sha256'] != ctx['rules_sha256']
        assert repeated['head'] != ctx['head']
    else:
        # 当前脏配置不影响固定 source。
        repeated = context(work, initial['source'], head, initial['policy_ref'])
        assert repeated == ctx


@pytest.mark.parametrize('explicit', [False, True])
def test_review_excludes_documents_in_broad_sourceset(python_exe, tmp_path, explicit):
    work, initial = feature_context(python_exe, tmp_path, local_repo(tmp_path))
    modules = work / '.mdf/modules.yaml'
    modules.write_text(modules.read_text().replace('"src/**"', '"**"'))
    doc = work / 'docs/system/interfaces/api.md'
    doc.write_text(doc.read_text() + '\n事实修订。\n')
    (work / 'src/service.py').write_text('VALUE = 2\n')
    commit(work)
    ctx = review(work, initial, explicit)
    assert 'src/service.py' in ctx['paths']
    assert not any(p.startswith(('docs/', 'changes/')) for p in ctx['paths'])
    assert '事实修订' not in ctx['diff']
