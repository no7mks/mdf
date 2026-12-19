"""真实 Git 大体积输入与只读 CI controller。模拟 CLI 与平台，不访问网络。"""
import importlib.util
import json
from copy import deepcopy
from types import SimpleNamespace

import pytest

from conftest import skill_dir
from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.capacity import MAX_BOUNDARY_BYTES, MAX_PACKET_BYTES, MAX_OWNER_BYTES, serialized
from mdf_core.reviewing.context import context, fingerprint
from mdf_core.reviewing.report import validate
from mdf_core.reviewing.scope import blocks
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_review import passing, shard
from test_ci_review import ready_context


def load(name):
    spec = importlib.util.spec_from_file_location('example_' + name, skill_dir('mdf') / f'assets/ci/{name}.py')
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def modules(repo, names):
    path = repo / '.mdf/modules.yaml'
    body = path.read_text().split('  default:', 1)[1]
    parts = ['modules:\n']
    for name in names:
        parts.append(f'  {name}:' + body.replace('src/**', f'{name}/**'))
        if name == 'client':
            parts.append('    depends_on: [api]\n')
        if name == 'api':
            parts.append('    contracts: ["schemas/*.proto"]\n')
        (repo / name).mkdir(exist_ok=True)
    path.write_text(''.join(parts))
    (repo / 'schemas').mkdir()
    (repo / 'schemas/api.proto').write_text('string user_id = 1;\n')


def finding(key, path):
    return dict(id=key, path=path, line=1, priority=1, trigger='读取用户字段', impact='缺少字段', evidence=path + ':1')


def accept(item):
    return dict(id=item['id'], decision='accepted', evidence=[item['evidence']], reason='消费方缺少适配', needs_reproduction=False)


def fake_cli(repo, backend, prompt, body, schema, prefix):
    assert not {'artifacts', 'target_diff', 'previous_report', 'reviewers'} & body.keys()
    if 'slot' in body:
        assert serialized(body) <= MAX_PACKET_BYTES
        assert 'diff' not in body and 'MARKER-' not in str(body) and 'hunks' not in body['slot']
        patch = git(repo, 'diff', body['left'], body['head'], '--', *body['paths']).stdout
        assert sorted(p for p, _ in blocks(patch)) == sorted(body['paths'])
        return shard(body['slot'], body['rules_sha256'])
    if 'boundaries' in body:
        assert serialized(body) <= MAX_BOUNDARY_BYTES and 'diff' not in body
        assert 'git diff' in prompt and 'git show' in prompt
        assert any(e['target'] == 'client' and e['source'] == 'api' for e in body['boundaries'])
        patch = git(repo, 'diff', body['left'], body['head'], '--', 'client/read.py').stdout
        field = body['contracts']['schemas/api.proto'].split('+string ')[1].split()[0]
        broken = f"record['{field}']" not in patch
        checks = [dict(boundary_id=key, result='finding' if broken else 'ok', evidence='client/read.py:1 -> schemas/api.proto:1')
                  for key in body['expected_boundary_ids']]
        return dict(id='boundary', rules_sha256=body['rules_sha256'], executed=True, independence_degraded=False, checks=checks,
                    incomplete=[], previous_findings=[], findings=[finding('r1-boundary-f1', 'client/read.py')] if broken else [])
    assert serialized(body) <= MAX_OWNER_BYTES and 'diff' not in body and 'diff' not in body['context']
    assert set(json.loads(schema.read_text())['properties']) == {'decision', 'adjudications', 'incomplete'}
    if body['findings']:
        assert 'r1-boundary-f1' in body['excerpts']
    return dict(decision='changes_requested' if body['findings'] else 'pass', incomplete=[], adjudications=list(map(accept, body['findings'])))


@pytest.mark.parametrize('adapted', [True, False])
def test_boundary_pair_large_ci_and_publish(python_exe, tmp_path, monkeypatch, adapted):
    _, repo, initial = ready_context(python_exe, tmp_path, monkeypatch)
    names = ['api', 'client', 'orders', 'storage', 'payment', 'large']
    modules(repo, names)
    field = 'user_id' if adapted else 'id'
    (repo / 'client/read.py').write_text(f"value = record['{field}']\n")
    if adapted:
        for name in names:
            for i in range(65 if name == 'large' else 12):
                (repo / name / f'p{i}.py').write_text(f'# MARKER-{name}-{i}\n' + 'x' * 10500 + '\n')
    commit(repo)
    output = tmp_path / 'artifacts'
    base = initial['policy_ref']
    source = initial['source']
    prepared = mdf(python_exe, 'review-prepare', '--repo', str(repo))
    ctx_file = tmp_path / 'ctx.json'
    summary = mdf(python_exe, 'review-context', '--repo', str(repo), '--source', source, '--head', 'HEAD',
                  '--policy-ref', base, '--output-file', str(ctx_file))
    for result in (summary, prepared):
        assert 'diff --git' not in result.stdout and 'MARKER-' not in result.stdout and 'diff' not in payload(result)['result']
    ctx = json.loads(ctx_file.read_text())
    plan = ctx['review_plan']
    assert 'schemas/api.proto' not in ctx['paths'] and plan['contract_changes'] == ['schemas/api.proto']
    if adapted:
        assert len(ctx['paths']) >= 120 and plan['size']['diff_bytes'] >= 1.2 * 1024**2
        assert len(plan['slots']) == ctx['roster']['reviewers']
        assert all(s['paths'] == ctx['paths'] and s['over_capacity'] for s in plan['slots'])
    runner = load('review')
    sizes = []

    def invoke(*args):
        sizes.append((args[-1].name, serialized(args[3])))
        return fake_cli(*args)

    monkeypatch.setattr(runner, 'invoke', invoke)
    args = SimpleNamespace(repo=repo, source=source, head='HEAD', policy_ref=base, backend='codex', output_dir=output)
    assert runner.run(args) == (0 if adapted else 1)
    assert len(sizes) == len(plan['slots']) + 2
    print('bytes', plan['size'], sizes)
    report_file = output / 'report.json'
    result = payload(mdf(python_exe, 'review-report-check', '--context-file', str(ctx_file), '--report-file', str(report_file)))
    report = result['report']
    boundary = report['boundary_review']
    assert boundary['executed'] and all(c['result'] == ('ok' if adapted else 'finding') for c in boundary['checks'])
    assert result['result']['decision'] == ('pass' if adapted else 'changes_requested')
    writes = []

    class Forge:
        github = True
        endpoint = '/pulls'

        def get(self, number):
            return dict(state='open', head=ctx['review_head'], source=source, target=ctx['target'], url='example')

        def api(self, path, method='GET', data=None):
            if method != 'GET':
                writes.append(data)
            return []

    publisher = load('publish')
    monkeypatch.setattr(publisher, 'Forge', lambda *a: Forge())
    monkeypatch.setattr(publisher, 'origin', lambda *a: {})
    monkeypatch.setattr(publisher, 'git', lambda *a: None)
    monkeypatch.setattr(publisher, 'sha', lambda *a: base)
    args = SimpleNamespace(repo=repo, number=1, provider='github', approve=False, merge=False, context_file=ctx_file, report_file=report_file)
    publisher.publish(args)
    assert len(writes) == 1
    if not adapted:
        assert 'client/read.py:1' in writes[0]['body']
    writes.clear()
    plan['size']['diff_bytes'] += 1
    ctx['context_sha256'] = report['context_sha256'] = fingerprint({k: v for k, v in ctx.items() if k != 'context_sha256'})
    ctx_file.write_text(json.dumps(ctx))
    report_file.write_text(json.dumps(report))
    with pytest.raises((ValueError, MDFError)):
        publisher.publish(args)
    assert not writes


def test_three_rounds_route_seams_and_blockers(python_exe, tmp_path, monkeypatch):
    _, repo, initial = ready_context(python_exe, tmp_path, monkeypatch)
    modules(repo, ['api', 'client', 'private'])
    for name in ['api', 'client', 'private']:
        (repo / name / 'code.py').write_text('a = 1\n')
    ledger = repo / 'changes/unreleased/service-health/delivery.json'
    data = json.loads(ledger.read_text())
    data['roster'].update(review_strategy='partition', reviewers=3)
    ledger.write_text(json.dumps(data))
    commit(repo)

    def next_round(prior=None):
        return context(repo, initial['source'], 'HEAD', initial['policy_ref'], prior and prior['review_head'], prior)

    first = next_round()
    prior = passing(first)
    assert len(prior['reviewers']) == 3
    for row in [prior['reviewers'][0], prior['boundary_review']]:
        row['findings'] = [finding(f"r1-{row['id']}-f{i}", 'api/code.py') for i in (1, 2)]
        prior['adjudications'].extend(map(accept, row['findings']))
    prior['boundary_review']['checks'][0]['result'] = 'finding'
    prior['decision'] = 'changes_requested'
    (repo / 'api/code.py').write_text('a = 2\n')
    commit(repo)
    for key in ('reviewers', 'adjudications'):
        bad = deepcopy(prior)
        bad[key].pop()
        with pytest.raises(MDFError):
            next_round(bad)
    second = next_round(prior)
    assert second['paths'] == ['api/code.py']
    fixed = passing(second)
    assert len(fixed['reviewers']) == 1 and fixed['boundary_review']['executed']
    assert len(fixed['boundary_review']['previous_findings']) == len(fixed['reviewers'][0]['previous_findings']) == 2
    assert validate(second, fixed)['decision'] == 'pass'
    for evidence in ('', '未定位'):
        bad = deepcopy(fixed)
        bad['boundary_review']['previous_findings'][0]['evidence'] = evidence
        with pytest.raises(MDFError):
            validate(second, bad)
    bad = deepcopy(fixed)
    bad['boundary_review']['previous_findings'][0]['state'] = 'reopened'
    bad['boundary_review']['findings'] = [dict(prior['boundary_review']['findings'][0], priority=3)]
    with pytest.raises(MDFError, match='改级'):
        validate(second, bad)
    for i in range(26):
        (repo / f'private/{i}.py').write_text('fix = 1\n')
    commit(repo)
    third = next_round(fixed)
    result = passing(third)
    assert len(result['reviewers']) == 3 and not result['boundary_review']['executed']
    assert all(p.startswith('private/') for p in third['paths'])
    assert validate(third, result)['decision'] == 'pass'
    (repo / 'private/1.py').write_text('fix = 2\n')
    commit(repo)
    last = next_round(result)
    assert last['paths'] == ['private/1.py'] and not passing(last)['boundary_review']['executed']


def test_rule_change_rebuilds_first_round_and_retains_previous_findings(python_exe, tmp_path, monkeypatch):
    _, repo, first = ready_context(python_exe, tmp_path, monkeypatch)
    old = passing(first)
    item = finding('r1-r1-f1', 'src/service.py')
    old['reviewers'][0]['findings'] = [item]
    old.update(decision='changes_requested', adjudications=[accept(item)])
    config = repo / '.mdf/modules.yaml'
    config.write_text(config.read_text() + '\nbudgets:\n  quick: 60\n')
    commit(repo)
    second = context(repo, first['source'], 'HEAD', first['policy_ref'], old['review_head'], old)
    assert second['round'] == 'initial' and second['review_base'] == first['delivery_base']
    assert second['review_plan']['assigned_previous_findings']['r1'][0]['id'] == item['id']
    approved = passing(second)
    assert validate(second, approved)['valid']
    (repo / 'src/test.py').write_text('ok = True\n')
    commit(repo)
    third = context(repo, first['source'], 'HEAD', first['policy_ref'], second['review_head'], approved)
    assert third['round'] == 'incremental' and third['paths'] == ['src/test.py']


def test_missing_material_and_boundary_incomplete_cannot_pass(python_exe, tmp_path, monkeypatch):
    _, repo, initial = ready_context(python_exe, tmp_path, monkeypatch)
    modules(repo, ['api', 'client'])
    commit(repo)
    current = context(repo, initial['source'], 'HEAD', initial['policy_ref'])
    for damage in ('incomplete', 'duplicate', 'anchor', 'unadjudicated', 'pending'):
        proposed = passing(current)
        boundary = proposed['boundary_review']
        if damage == 'incomplete':
            boundary['incomplete'] = ['missing']
        elif damage == 'duplicate':
            boundary['checks'] *= 2
        elif damage == 'anchor':
            boundary['checks'][0]['evidence'] = '无锚点'
        else:
            item = finding('r1-boundary-f1', 'schemas/api.proto')
            boundary['findings'] = [item]
            boundary['checks'][0]['result'] = 'finding'
            if damage == 'pending':
                proposed['adjudications'] = [dict(accept(item), needs_reproduction=True)]
        with pytest.raises(MDFError):
            validate(current, proposed)
    (repo / 'changes/unreleased/service-health/verification-report.json').unlink()
    commit(repo)
    missing = context(repo, initial['source'], 'HEAD', initial['policy_ref'])
    with pytest.raises(MDFError):
        validate(missing, passing(missing))
