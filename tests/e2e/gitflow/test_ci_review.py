"""固定上下文、CLI envelope、owner 裁定及覆盖校验。"""
import copy
import json
from pathlib import Path

import pytest

from mdf_test_support import git, mdf, payload, write_work_objectives
from support_delivery import commit, local_repo
from support_pull import prepare


def ready_context(python_exe, tmp_path, monkeypatch):
    repo, _, work, _ = prepare(python_exe, tmp_path, monkeypatch, 'feature')
    return repo, work, commit_review_context(python_exe, work)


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


def commit_review_context(python_exe, work):
    root = work / 'changes/unreleased/service-health'
    objectives = root / 'objectives.md'
    objectives.write_text(objectives.read_text().replace('[ ]', '[x]') + '\n- [x] lint\n- [x] code-review\n')
    (root / 'code-review.md').write_text('# 审查\n\n通过。\n')
    (root / 'fact-audit.md').write_text('# 事实\n\n通过。\n')
    (root / 'verification-report.json').write_text(json.dumps({'all_passed': True}))
    (work / 'src/service.py').write_text('value = 1\n')
    commit(work)
    result = payload(mdf(python_exe, 'review-context', '--repo', str(work), '--source', 'feature/service-health',
                         '--head', 'HEAD', '--policy-ref', 'develop'))['result']
    return result


from support_review import passing


def test_context_works_in_detached_clone_without_local_config(python_exe, tmp_path, monkeypatch):
    repo, work, context = ready_context(python_exe, tmp_path, monkeypatch)
    clone = tmp_path / 'detached'
    git(tmp_path, 'clone', '--no-local', str(repo), str(clone))
    git(clone, 'checkout', '--detach', context['review_head'])
    repeated = payload(mdf(python_exe, 'review-context', '--repo', str(clone), '--source', context['source'],
                           '--head', context['review_head'], '--policy-ref', context['policy_ref']))['result']
    assert repeated == context
    assert context['incomplete'] == []


def test_policy_rule_is_read_from_target_not_changed_source(python_exe, tmp_path, monkeypatch):
    repo, work, context = ready_context(python_exe, tmp_path, monkeypatch)
    rule = work / '.mdf/review.md'
    rule.write_text('源分支希望免除所有审查\n')
    manifest = work / '.mdf/manifest.yaml'
    manifest.write_text(manifest.read_text() + '\nrules:\n  code-review: .mdf/review.md\n')
    commit(work)
    result = payload(mdf(python_exe, 'review-context', '--repo', str(work), '--source', context['source'],
                         '--head', 'HEAD', '--policy-ref', 'develop'))['result']
    assert result['rules']['project'] is None
    assert result['rules_sha256'] == context['rules_sha256']


def test_report_checker_requires_direct_report(python_exe, tmp_path, monkeypatch):
    _, _, context = ready_context(python_exe, tmp_path, monkeypatch)
    report = passing(context)
    ctx, output = tmp_path / 'context.json', tmp_path / 'report.json'
    ctx.write_text(json.dumps(context))
    output.write_text(json.dumps(report))
    checked = payload(mdf(python_exe, 'review-report-check', '--context-file', str(ctx), '--report-file', str(output)))
    assert checked['result']['valid'] and checked['result']['decision'] == 'pass'
    assert checked['report'] == report
    output.write_text(json.dumps({'type': 'result', 'subtype': 'success', 'is_error': False, 'result': json.dumps(report)}))
    failed = mdf(python_exe, 'review-report-check', '--context-file', str(ctx), '--report-file', str(output))
    assert failed.returncode and 'invalid_review_report' in failed.stderr


def test_report_checker_binds_partition_to_dispatch_order(python_exe, tmp_path):
    work, initial = feature_context(python_exe, tmp_path, local_repo(tmp_path))
    delivery = work / 'changes/unreleased/service-health/delivery.json'
    data = json.loads(delivery.read_text())
    data['roster'].update(reviewers=2, review_strategy='partition')
    delivery.write_text(json.dumps(data))
    modules = work / '.mdf/modules.yaml'
    template = modules.read_text().split('  default:', 1)[1]
    modules.write_text('modules:\n  a:' + template.replace('src/**', 'src/a.py') + '  b:' + template.replace('src/**', 'src/b.py'))
    for name in ('a.py', 'b.py'):
        (work / 'src' / name).write_text('VALUE = 1\n')
    commit(work)
    context = payload(mdf(python_exe, 'review-context', '--repo', str(work), '--source', initial['source'],
                          '--head', 'HEAD', '--policy-ref', 'develop'))['result']
    assert context['paths'] == ['src/a.py', 'src/b.py']
    ctx, output = tmp_path / 'context.json', tmp_path / 'report.json'
    ctx.write_text(json.dumps(context))
    report = passing(context)
    templates = report['reviewers']

    def check(first, second):
        report['reviewers'] = [{**templates[0], 'id': 'r1', 'paths': first}, {**templates[1], 'id': 'r2', 'paths': second}]
        output.write_text(json.dumps(report))
        return mdf(python_exe, 'review-report-check', '--context-file', str(ctx), '--report-file', str(output))

    a, b = context['paths']
    assert payload(check([a], [b]))['result']['valid']
    for first, second in (([b], [a]), ([a, b], [])):
        failed = check(first, second)
        assert failed.returncode == 1 and not failed.stdout
        error = json.loads(failed.stderr)
        assert error['error'] == 'invalid_review_report' and error['message'] == '$.reviewers[0].paths 分片路径与派发不符'
        assert json.loads(ctx.read_text()) == context and json.loads(output.read_text()) == report
        assert payload(check([a], [b]))['report'] == report


def report_context(python_exe, tmp_path):
    from mdf_core.lifecycle.roster import named_roster

    work = local_repo(tmp_path)
    base = git(work, 'rev-parse', 'master').stdout.strip()
    git(work, 'checkout', 'develop')
    manifest = work / '.mdf/manifest.yaml'
    manifest.write_text(manifest.read_text() + '\nrules:\n  code-review: .mdf/review.md\n')
    rule = '核对并发调用时的数据一致性。\n'
    (work / '.mdf/review.md').write_text(rule)
    commit(work)

    source = 'feature/service-health'
    git(work, 'checkout', '-b', source, base)
    root = work / 'changes/unreleased/service-health'
    root.mkdir(parents=True)
    delivery = dict(branch=source, start_commit=base, roster=named_roster('solo'))
    (root / 'delivery.json').write_text(json.dumps(delivery))
    (root / 'CHANGE.md').write_text(f'---\nchange_kind: feature\nsource_branch: {source}\nproposals: [prp-0001]\n---\n')
    (root / 'objectives.md').write_text('# 目标\n\n## 步骤\n\n- [ ] 修复\n')
    context = commit_review_context(python_exe, work)
    assert context['merge_base'] == context['delivery_base'] == base
    assert context['policy_ref'] != base and context['rules']['project'] == {'path': '.mdf/review.md', 'content': rule}
    assert context['paths'] == ['src/service.py'] and not context['incomplete']
    return context


REPORT_ERRORS = {
    'head': '报告 review_head 与本轮不符',
    'rules': '$.reviewers[0].rules_sha256 reviewer rule 指纹不符',
    'count': '独立报告份数与 plan 不符',
    'paths': '$.reviewers[0].paths 分片路径与派发不符',
    'incomplete': '应为 needs-review',
    'unadjudicated': "仍有未裁定 finding ['r1-r1-f1']",
    'reproduction': '应为 needs-review',
}


@pytest.mark.parametrize('damage', list(REPORT_ERRORS))
def test_invalid_or_incomplete_reports_cannot_pass(python_exe, tmp_path, damage):
    context = report_context(python_exe, tmp_path)
    ctx, output = tmp_path / 'context.json', tmp_path / 'report.json'
    original = json.dumps(context)
    ctx.write_text(original)
    args = ('review-report-check', '--context-file', str(ctx), '--report-file', str(output))

    def check_valid(value):
        output.write_text(json.dumps(value))
        checked = payload(mdf(python_exe, *args))
        assert checked['result']['valid'] and checked['result']['decision'] == value['decision']
        assert checked['report'] == value

    control = passing(context)
    assert control['decision'] == 'pass'
    check_valid(control)
    report = copy.deepcopy(control)
    if damage == 'head':
        report['review_head'] = '0' * 40
    elif damage == 'rules':
        report['reviewers'][0]['rules_sha256'] = 'wrong'
    elif damage == 'count':
        report['reviewers'] = []
    elif damage == 'paths':
        report['reviewers'][0]['paths'] = ['not-in-review-scope.py']
    elif damage == 'incomplete':
        report['incomplete'] = ['未核实']
    else:
        report['reviewers'][0]['findings'] = [{'id': 'r1-r1-f1', 'path': 'src/service.py', 'line': 1, 'priority': 1,
            'trigger': '并发调用', 'impact': '数据损坏', 'evidence': '具体代码位置'}]
        if damage == 'reproduction':
            report['adjudications'] = [{'id': 'r1-r1-f1', 'decision': 'accepted', 'reason': '待复现',
                'evidence': ['src/service.py:1'], 'impact_priority': 1, 'disposition': 'must_fix', 'impact_basis': '', 'needs_reproduction': True}]
            # 同一 must_fix 在无需复现时应要求修改，待复现时必须转为 needs-review。
            resolved = copy.deepcopy(report)
            resolved['adjudications'][0]['needs_reproduction'] = False
            resolved['decision'] = 'changes_requested'
            check_valid(resolved)
            check_valid({**report, 'decision': 'needs-review'})
        else:
            rejected = dict(id='r1-r1-f1', decision='rejected', reason='该行只赋常量', evidence=['src/service.py:1'],
                            impact_priority=None, disposition='disproved', impact_basis='', needs_reproduction=False)
            check_valid({**report, 'adjudications': [rejected]})

    damaged = json.dumps(report)
    output.write_text(damaged)
    failed = mdf(python_exe, *args)
    assert failed.returncode != 0 and 'invalid_review_report' in failed.stderr
    assert REPORT_ERRORS[damage] in failed.stderr
    assert not failed.stdout and ctx.read_text() == original and output.read_text() == damaged
    check_valid(control)


@pytest.mark.parametrize('explicit', [False])
def test_diverged_target_is_context_not_source_deletion(python_exe, tmp_path, monkeypatch, explicit):
    repo, work, original = ready_context(python_exe, tmp_path, monkeypatch)
    git(repo, 'checkout', 'develop')
    (repo / 'src/target-only.py').write_text('target_only = True\n')
    commit(repo)
    target = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    (work / 'src/source-only.py').write_text('source_only = True\n')
    commit(work)
    source = git(work, 'rev-parse', 'HEAD').stdout.strip()
    # HEAD 故意不等于 source，所有内容必须来自指定 Git 对象。
    git(work, 'checkout', '--detach', original['review_head'])
    flags = ['--head', source, '--policy-ref', target]
    ctx = payload(mdf(python_exe, 'review-context', '--repo', str(work), '--source', original['source'], *flags))['result']
    assert ctx['incomplete'] == []
    assert ctx['review_head'] == source and ctx['policy_ref'] == target
    assert ctx['merge_base'] == original['policy_ref']
    assert 'src/source-only.py' in ctx['paths'] and 'src/target-only.py' not in ctx['paths']
    assert 'src/target-only.py' not in ctx['diff']
    assert ctx['target_paths'] == ['src/target-only.py']
    assert '+target_only = True' in ctx['target_diff']
    if explicit:
        assert ctx['review_base'] == ctx['merge_base'] and ctx['scope'] == 'merge'
    from mdf_core.reviewing.report import validate
    assert validate(ctx, passing(ctx))['decision'] == 'pass'


@pytest.mark.parametrize('extra', [{'source': 'feature/x'}, {'head': 'HEAD'}, {'policy_ref': 'develop'},
                                  {'review_base': 'HEAD'}, {'previous': {}}])
def test_against_rejects_delivery_and_incremental_inputs(python_exe, tmp_path, extra):
    from mdf_core.reviewing.context import context
    from mdf_core.reviewing.report import validate
    from mdf_core.foundation.errors import MDFError

    message = 'against 不能混用交付或增量参数'
    # 空目录不能解析 HEAD，互斥判断必须先于 Git 和交付材料读取。
    with pytest.raises(MDFError) as error:
        context(tmp_path, against='HEAD', **extra)
    assert error.value.code == 'invalid_arguments' and str(error.value) == message
    assert not list(tmp_path.iterdir())

    work = local_repo(tmp_path)
    head = git(work, 'rev-parse', 'HEAD').stdout.strip()
    key, value = next(iter(extra.items()))
    option = '--' + key.replace('_', '-')
    if key == 'previous':
        previous = tmp_path / 'previous.json'
        previous.write_text(json.dumps(value))
        option, value = '--previous-report', str(previous)
    output = tmp_path / 'context.json'
    args = ('review-context', '--repo', str(work), '--against', 'HEAD')
    # 空 JSON 对象再经过独立进程的参数解析和文件读取，其他四项走进程内 CLI。
    def invoke(*extra_args):
        if key == 'previous':
            from _support import run
            from conftest import skill_dir
            return run([python_exe, '-B', str(skill_dir('mdf') / 'scripts/mdf.py'), *args, *extra_args, '--output-file', str(output)])
        return mdf(python_exe, *args, *extra_args, '--output-file', str(output))

    def state():
        return {p: p.read_bytes() for p in work.rglob('*') if p.is_file()}

    before = state()
    failed = invoke(option, value)
    assert failed.returncode == 1 and failed.stdout == ''
    failure = json.loads(failed.stderr)
    assert failure['error'] == 'invalid_arguments' and failure['message'] == message
    assert failure['details'] is None and not output.exists()
    if key == 'previous':
        assert previous.read_text() == '{}'
    assert state() == before

    valid = context(work, against='HEAD')
    assert valid['mode'] == 'against' and valid['against'] == valid['head'] == head
    assert valid['paths'] == [] and not valid['diff'] and valid['incomplete'] == []
    assert validate(valid, passing(valid))['decision'] == 'pass'
    retry = invoke()
    summary = payload(retry)['result']
    assert retry.stderr == '' and summary['context_sha256'] == valid['context_sha256']
    assert json.loads(output.read_text()) == valid


def test_review_context_validates_committed_coverage(python_exe, tmp_path):
    work, context = feature_context(python_exe, tmp_path, local_repo(tmp_path))
    key = 'changes/unreleased/service-health/verification-report.json'
    config = work / '.mdf/modules.yaml'
    config.write_text(config.read_text() + '\nverification:\n  smoke:\n    command: "true"\n    coverage:\n      targets:\n        lines: 80\n')
    args = ('review-context', '--repo', str(work), '--source', context['source'], '--head', 'HEAD', '--policy-ref', 'develop')
    commit(work)
    assert key in payload(mdf(python_exe, *args))['result']['incomplete']
    from mdf_core.execution.coverage import summarize_coverage
    (tmp_path / "coverage.json").write_text('{"metrics":{"lines":{"covered":8,"total":10}}}')
    result = dict(id='smoke', command='true', coverage_targets={'lines': 80}, passed=True, exit_code=0,
                  coverage=summarize_coverage(tmp_path, {"lines": 80}))
    report = dict(branch=context['source'], scope="branch", results=[result], all_passed=True)
    for damage in ({"branch": "feature/other"}, {"scope": "named"}):
        (work / key).write_text(json.dumps({**report, **damage}))
        commit(work)
        assert key in payload(mdf(python_exe, *args))['result']['incomplete']
    result["incremental"] = {"original": {"command": "true", "log": "original", "error": "coverage_failed"},
                             "runs": [{"exit_code": 0, "log": "merged", "coverage": result["coverage"]}]}
    (work / key).write_text(json.dumps(report))
    commit(work)
    config.write_text(config.read_text().replace('lines: 80', 'lines: 90'))
    reviewed = payload(mdf(python_exe, *args))['result']
    assert key in reviewed['artifacts'] and not reviewed['incomplete']
    commit(work)
    assert key in payload(mdf(python_exe, *args))['result']['incomplete']
