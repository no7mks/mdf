"""从真实 Git 分叉到验收。只读审阅结论用 fixture，命令与产物来自 CLI。"""
import json
from pathlib import Path

import pytest

from mdf_test_support import BUG_NAME, PRP_ID, git, mdf, official_objectives, payload, write_release_objectives, write_unreleased_change, write_work_objectives
from support_delivery import commit, start_repo, write_change
from support_github_flow import github_flow_repo
from test_review_delivery_materials import fact_approval
from test_review_integration import complete, finish_pages
from test_review_recheck import finish, packet, read, save, sha
from review.test_review_segments import advance, complete_root, dispatch


def incremental(exe, repo, previous, command, tmp):
    result = payload(mdf(exe, command, '--repo', str(repo)))
    plan = result['plan']
    assert plan['head'] == sha(repo) and plan['review']['action'] == 'focused'
    run = previous / 'next'
    save(tmp / 'review.json', plan['review'])
    payload(packet(exe, repo, run, '--single-incremental', '--against', plan['base'], '--paths-file', str(tmp / 'review.json')))
    assert read(run / 'plan.json')['request']['frozen'] == plan['review']
    finish_pages(exe, repo, run)
    assert payload(packet(exe, repo, run, '--stage', 'verify'))['result']['valid']
    if plan['verify']['action'] == 'smart':
        args = ['--module=' + name for name in plan['verify']['modules']] + ['--paths=' + path for path in plan['verify']['paths']]
        payload(mdf(exe, 'verify', 'smart', '--repo', str(repo), *args, '--report-file', '.mdf/reports/chain-smart.json'))
    if plan['fact']['action'] == 'audit':
        ctx = payload(mdf(exe, *plan['fact']['audit_argv'], cwd=repo))['result']
        report = {k: ctx[k] for k in ('schema_version', 'mode', 'operation', 'against', 'worktree_sha256', 'rules_sha256',
                                      'context_sha256', 'paths', 'implementation_paths', 'document_paths', 'related_documents')}
        report.update(decision='pass', incomplete=[], findings=[], warnings=[
            dict(index=i, disposition='accepted', evidence='已核实规则变更范围') for i in range(len(ctx['audit']['warnings']))])
        save(tmp / 'ctx.json', ctx)
        save(tmp / 'fact.json', report)
        payload(mdf(exe, 'fact-audit-report-check', '--repo', str(repo), '--context-file', str(tmp / 'ctx.json'),
                    '--report-file', str(tmp / 'fact.json')))
    if result.get('incr_consolidate'):
        payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))
    assert payload(complete(exe, repo, command))['completed']
    return run


@pytest.mark.parametrize('github', [False, True])
@pytest.mark.parametrize('kind', ['feature', 'bugfix', 'release', 'hotfix'])
def test_real_material_chain(python_exe, tmp_path, kind, github):
    exe = python_exe
    origin, remote = (github_flow_repo(tmp_path, origin=True, previous_release=kind == 'release') if github
                      else start_repo(tmp_path, previous_release=kind == 'release'))
    bug = origin / 'docs/bugs' / BUG_NAME
    if kind == 'release':
        write_unreleased_change(origin, 'service-health')
        bug.write_text(bug.read_text().replace('status: open', 'status: closed\nfixed_in: 1.3.0'))
        commit(origin)
    if kind == 'hotfix':
        git(origin, 'tag', '-a', 'v1.2.0', '-m', '1.2.0')
        if github:
            (bug.parent / 'bug-EF56-support-timeout.md').write_text(bug.read_text().replace('bug-CD34', 'bug-EF56'))
        else:
            bug.write_text(bug.read_text().replace('status: open', 'status: closed\nfixed_in: 1.2.1'))
        commit(origin)
    if not github:
        git(origin, 'branch', '-f', 'develop', 'master')
    git(origin, 'push', 'origin', '--all')
    git(origin, 'push', 'origin', '--tags')
    opts = {'feature': ['--proposal', PRP_ID, '--roster', 'solo'], 'bugfix': ['--bug', 'bug-CD34'],
            'release': ['--version', '1.3.0'], 'hotfix': ['--name', 'fix-login']}[kind]
    template = github and kind in ('feature', 'release')
    if template:
        objectives = official_objectives(tmp_path, kind, needs_design=False)
    else:
        objectives = (write_release_objectives if kind == 'release' else write_work_objectives)(tmp_path)
    opened = payload(mdf(exe, 'start', '--repo', str(origin), '--kind', kind, *opts, '--objectives-file', str(objectives)))
    repo = Path(opened['worktree'])
    from mdf_core.lifecycle.delivery_state import locate
    from mdf_core.workspace.workflow_policy import target_for
    root, data = locate(repo)
    target = target_for(repo, opened['branch'], data=data)
    if kind == 'bugfix':
        save(root / 'suites.json', {'suites': ['billing']})
    modules = repo / '.mdf/modules.yaml'
    runner = f"'{exe}' -B -m pytest -p no:cacheprovider --junitxml=$MDF_REPORT_DIR/r.xml tests/test_version.py"
    modules.write_text(modules.read_text().replace("echo '<testsuite><testcase/></testsuite>' > $MDF_REPORT_DIR/r.xml", runner))
    (repo / 'tests').mkdir(exist_ok=True)
    (repo / 'tests/test_version.py').write_text('from src.own import value\n\ndef test_value():\n    assert value == 2\n')
    for i, value in enumerate([1, 0, 2]):
        (repo / 'src/own.py').write_text(f'value = {value}\n')
        commit(repo)
        if not i:
            left = sha(repo)
            run = complete_root(exe, repo, tmp_path)
            if template and kind == 'feature':
                from review.test_review_skip import twice
                assert twice(exe, repo, run)['head'] == left
        verify = mdf(exe, 'verify', 'branch', '--repo', str(repo))
        assert verify.returncode == (0 if value == 2 else 1), verify.stderr
        assert read(root / 'verification-report.json')['all_passed'] == (value == 2)
    commit(repo)
    request = dispatch(exe, repo, run, left)['recheck']
    for i in range(2):
        assert request['index'] == i
        finish(exe, repo, Path(request['run_dir']))
        request = advance(exe, repo, run)
    assert request['action'] == 'accept'
    assert payload(packet(exe, repo, run, '--stage', 'recheck'))['result']['valid']
    if template:
        obj = root / 'objectives.md'
        before, after = obj.read_text().split('- [ ] verify branch', 1)
        obj.write_text(before.replace('- [ ]', '- [x]') + '- [ ] verify branch' + after)
        commit(repo)
        route = ('delivery', 'route', '--repo', str(repo))
        assert payload(mdf(exe, *route))['result']['next'] == 'verify branch'
        original = obj.read_text()
        done = payload(mdf(exe, 'delivery', 'complete-stage', '--repo', str(repo), '--stage', 'verify'))['result']
        assert done['commit'] == sha(repo) and obj.read_text() == original.replace('- [ ] verify branch', '- [x] verify branch')
        assert payload(mdf(exe, *route))['result']['next'] == 'fact audit'
    base = sha(repo)
    (repo / 'README.md').write_text('# 使用入口\n\n[使用指南](docs/user-guide/README.md)\n')
    commit(repo)
    assert fact_approval(exe, repo, tmp_path, base, 'README.md', 'user') == 'pass'
    if kind in ('feature', 'bugfix'):
        write_change(repo, opened['branch'], root.name)
        change = root / 'CHANGE.md'
        text = change.read_text().replace('change_kind: fix', f'change_kind: {kind}').replace('fixed: []', 'fixed: [bug-CD34]')
        if kind == 'feature':
            text = text.replace('proposals: []', 'proposals: [prp-0001]')
        change.write_text(text)
    obj = root / 'objectives.md'
    before, after = obj.read_text().split('- [ ] catch-up', 1)
    obj.write_text(before.replace('- [ ]', '- [x]') + '- [ ] catch-up' + after)
    (root / 'code-review.md').write_text('# 审阅\n\n无未解决问题。\n')
    (root / 'fact-audit.md').write_text('# 事实\n\n入口已复核。\n')
    commit(repo)
    if kind == 'release':
        git(repo, 'push', 'origin', 'HEAD')
        peer = tmp_path / 'peer'
        git(tmp_path, 'clone', '--branch', opened['branch'], str(remote), str(peer))
        with (peer / 'AGENTS.md').open('a') as stream:
            stream.write('\n# 同名分支规则说明\n')
        commit(peer)
        git(peer, 'push', 'origin', 'HEAD')
        (root / 'delivery-summary.md').write_text('# 交付\n\n核对业务变化。\n')
        commit(repo)
        run = incremental(exe, repo, run, 'catch-up', tmp_path)
        (root / 'release-reconciliation.md').write_text('# 对账\n\n已核对版本区间。\n')
        commit(repo)
    else:
        payload(mdf(exe, 'catch-up', '--repo', str(repo)))
        payload(complete(exe, repo, 'catch-up'))
    args = []
    if kind in ('release', 'hotfix'):
        args.extend(['--release-date', '2026-11-20'])
    if kind == 'hotfix':
        change = dict(fixed=['bug-EF56' if github else 'bug-CD34'], release_notes={'Fixed': ['超时修复']},
                      body='服务改动。', evidence=dict(tests=['tests/test_version.py'], commands=['python -m pytest'], artifacts=[]))
        if github:
            change['trunk_fixes'] = [dict(bug_id='bug-EF56', trunk_disposition='urgent_support_first', reason='维护线紧急修复')]
        args.extend(['--hotfix-change-json', json.dumps(change)])
    initial = payload(mdf(exe, 'consolidate', '--repo', str(repo), *args))['head']
    if kind == 'release':
        from mdf_core.foundation.yamlutil import read_frontmatter
        version = repo / 'changes/1.3.0'
        meta = read_frontmatter(version / 'CHANGE.md')[0]
        cards = [dict(title=f'{k} {i}', analogy='对照技术原文。', before='之前', after='之后', tip='按技术原文执行。', hot=False, entries=[f'{k}#{i}'])
                 for k, rows in meta['release_notes'].items() for i, _ in enumerate(rows, 1)]
        save(version / 'release-notes.json', dict(project='项目', audience='用户', title='标题', subtitle='本版', summary='说明',
                                                  groups=[dict(id='release', label='变更', cards=cards)]))
        commit(repo)
        payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))
        if github:
            payload(mdf(exe, 'publish', '--repo', str(repo)))
    if template:
        material, _ = locate(repo)
        text = (material / 'objectives.md').read_text()
        for name in ('code-review', 'verify branch', 'fact audit', 'catch-up', 'consolidate'):
            line = next(row for row in objectives.read_text().splitlines() if row.startswith('- [ ] ' + name))
            assert line.replace('[ ]', '[x]') in text
        assert payload(mdf(exe, *route))['result']['next'] == 'merge'
    git(origin, 'checkout', '-q', target)
    agents = origin / 'AGENTS.md'
    agents.write_text('# 主线说明\n' + agents.read_text())
    commit(origin)
    git(origin, 'push', 'origin', target)
    run = incremental(exe, repo, run, 'incremental-integration', tmp_path)
    assert read(run / 'verification.json')['checked_head'] == sha(repo)
    if kind == 'release':
        snap = read(run / 'plan.json')['review_snapshot']
        assert snap['base'] == initial and initial in {r['head'] for r in snap['material_proofs']}
        assert any(r['kind'] == 'release_input' for r in snap['material_refs'])
