"""固定上下文、CLI envelope、owner 裁定及覆盖校验。"""
import copy
import json

import pytest

from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_pull import prepare


def ready_context(python_exe, tmp_path, monkeypatch):
    repo, _, work, _ = prepare(python_exe, tmp_path, monkeypatch, 'feature')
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
    return repo, work, result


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


@pytest.mark.parametrize('envelope', ['plain', 'omitted', 'false'])
def test_report_checker_accepts_offline_outputs(python_exe, tmp_path, monkeypatch, envelope):
    _, _, context = ready_context(python_exe, tmp_path, monkeypatch)
    report = passing(context)
    if envelope != 'plain':
        report = {'type': 'result', 'subtype': 'success', 'result': json.dumps(report)}
        if envelope == 'false':
            report['is_error'] = False
    ctx, output = tmp_path / 'context.json', tmp_path / 'report.json'
    ctx.write_text(json.dumps(context))
    output.write_text(json.dumps(report))
    checked = payload(mdf(python_exe, 'review-report-check', '--context-file', str(ctx), '--report-file', str(output)))
    assert checked['result']['valid'] and checked['result']['decision'] == 'pass'


def test_report_checker_binds_partition_to_dispatch_order(python_exe, tmp_path, monkeypatch):
    _, work, initial = ready_context(python_exe, tmp_path, monkeypatch)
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
        items = {i['layer_checks'][0]['location']['path']: i for row in templates for i in row['reviewed']}
        report['reviewers'] = [dict(row, reviewed=[items[p] for p in paths]) for row, paths in zip(templates, (first, second))]
        output.write_text(json.dumps(report))
        return mdf(python_exe, 'review-report-check', '--context-file', str(ctx), '--report-file', str(output))

    a, b = context['paths']
    assert payload(check([a], [b]))['result']['valid']
    for failed in (check([b], [a]), check([a, b], [])):
        assert failed.returncode != 0 and 'invalid_review_report' in failed.stderr


@pytest.mark.parametrize('damage', ['head', 'rules', 'count', 'paths', 'incomplete', 'unadjudicated', 'reproduction'])
def test_invalid_or_incomplete_reports_cannot_pass(python_exe, tmp_path, monkeypatch, damage):
    _, _, context = ready_context(python_exe, tmp_path, monkeypatch)
    report = passing(context)
    if damage == 'head':
        report['review_head'] = '0' * 40
    elif damage == 'rules':
        report['reviewers'][0]['rules_sha256'] = 'wrong'
    elif damage == 'count':
        report['reviewers'] = []
    elif damage == 'paths':
        # 空 paths 在 context 无实现变更时仍合法；用越界路径强制失败。
        report['reviewers'][0]['paths'] = ['not-in-review-scope.py']
    elif damage == 'incomplete':
        report['incomplete'] = ['未核实']
    else:
        from support_review import issue
        report['reviewers'][0]['findings'] = [issue(context, 'r1-r1-f1', 'src/service.py')]
        if damage == 'reproduction':
            report['adjudications'] = [{'id': 'r1-r1-f1', 'decision': 'accepted', 'reason': '待复现',
                'evidence': ['src/service.py:1'], 'needs_reproduction': True}]
    ctx, output = tmp_path / 'context.json', tmp_path / 'report.json'
    ctx.write_text(json.dumps(context))
    output.write_text(json.dumps(report))
    failed = mdf(python_exe, 'review-report-check', '--context-file', str(ctx), '--report-file', str(output))
    assert failed.returncode != 0 and 'invalid_review_report' in failed.stderr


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
    assert 'diff' not in ctx
    assert ctx['target_paths'] == ['src/target-only.py']
    assert 'target_diff' not in ctx
    if explicit:
        assert ctx['review_base'] == ctx['merge_base'] and ctx['scope'] == 'merge'
    from mdf_core.reviewing.report import validate
    assert validate(ctx, passing(ctx))['decision'] == 'pass'


@pytest.mark.parametrize('extra', [{'source': 'feature/x'}, {'head': 'HEAD'}, {'policy_ref': 'develop'},
                                  {'review_base': 'HEAD'}, {'previous': {}}])
def test_against_rejects_delivery_and_incremental_inputs(python_exe, tmp_path, monkeypatch, extra):
    _, work, _ = ready_context(python_exe, tmp_path, monkeypatch)
    from mdf_core.reviewing.context import context
    from mdf_core.foundation.errors import MDFError
    with pytest.raises(MDFError, match='不能混用'):
        context(work, against='HEAD', **extra)


def test_review_context_validates_committed_coverage(python_exe, tmp_path, monkeypatch):
    _, work, context = ready_context(python_exe, tmp_path, monkeypatch)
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
