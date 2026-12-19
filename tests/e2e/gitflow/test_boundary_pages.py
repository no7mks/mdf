"""大 handoff 逐页独立调用，所有动态项在同一份 CI 回执中聚合。"""
import json
from types import SimpleNamespace

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.capacity import serialized, MAX_BOUNDARY_BYTES
from support_delivery import commit
from support_review import passing, shard, issue, point, checked
from test_ci_review import ready_context
from test_sharded_ci import accept, load, modules, partition


@pytest.mark.parametrize('jump', [False, True])
def test_independent_boundary_invocations(python_exe, tmp_path, monkeypatch, jump):
    _, repo, ctx = ready_context(python_exe, tmp_path, monkeypatch)
    partition(repo, 5)
    for i in range(101):
        folder = repo / 'src' / str(i % 5)
        folder.mkdir(exist_ok=True)
        (folder / f'many{i}.py').write_text('value = 1\n')
    commit(repo)
    runner = load('review')
    frozen = runner.context(repo, ctx['source'], 'HEAD', ctx['policy_ref'])
    seen = []

    def invoke(repo, backend, prompt, body, schema, prefix):
        if 'slot' in body:
            assert 'boundary_hints' in prompt and '跨片' in prompt
            row = shard(body)
            for name in row['handoff_digest']:
                row['handoff_digest'][name] = [f'src/many{i}.py:1 ' + '核对' * 100 for i in range(30)]
            return row
        if 'boundaries' in body:
            assert serialized(body) <= MAX_BOUNDARY_BYTES
            assert body['rules'] == frozen['rules']
            assert all(key in body['rules']['mdf'] for key in ('P0 为', 'P1 为', 'boundary_hints', 'comparison=0', 'incomplete'))
            assert 'packet.rules' in prompt and 'finding_ids' in prompt
            assert not {'checks', 'reviewers', 'findings', 'previous_report'} & body.keys()
            assert body['page_index'] == len(seen) + 1
            seen.append(body)
            checks = [dict(boundary_id=k, evidence='src/0/many0.py:1', result='ok', locations=[], finding_ids=[]) for k in body['expected_boundary_ids']]
            findings = []
            if jump:
                number = 1 if len(seen) == 1 else len(seen) + 1
                findings = [issue(frozen, f'r1-boundary-f{number}', 'src/0/many0.py', edge=checks[0]['boundary_id'])]
            return dict(id='boundary', rules_sha256=body['rules_sha256'], executed=True, independence_degraded=False,
                        checks=checks, previous_findings=[], findings=findings, incomplete=[])
        return dict(decision='pass', incomplete=[], adjudications=[])

    monkeypatch.setattr(runner, 'invoke', invoke)
    output = tmp_path / 'artifacts'
    args = SimpleNamespace(repo=repo, source=ctx['source'], head='HEAD', policy_ref=ctx['policy_ref'], backend='codex', output_dir=output)
    if jump:
        with pytest.raises(MDFError, match='跨页 finding 序号不连续'):
            runner.run(args)
        assert len(seen) == 2
        return
    assert runner.run(args) == 0
    assert len(seen) == seen[0]['total_pages'] > 1
    report = json.loads((output / 'report.json').read_text())
    assert len(report['boundary_review']['checks']) == len(report['reviewers']) * 60


def test_incomplete_shard_with_only_boundary_finding(python_exe, tmp_path, monkeypatch):
    _, repo, ctx = ready_context(python_exe, tmp_path, monkeypatch)
    runner = load('review')
    plan = ctx['review_plan']
    assert not plan['boundaries']
    plan['assigned_previous_findings']['boundary'] = [dict(id='r1-boundary-f1')]
    monkeypatch.setattr(runner, 'context', lambda *args: ctx)

    def incomplete(repo, backend, prompt, body, schema, prefix):
        return dict(shard(body), incomplete=['缺材料'])

    monkeypatch.setattr(runner, 'invoke', incomplete)
    args = SimpleNamespace(repo=repo, source=ctx['source'], head='HEAD', policy_ref=ctx['policy_ref'], backend='codex', output_dir=tmp_path / 'ci')
    with pytest.raises(MDFError) as error:
        runner.run(args)
    assert error.value.code == 'incomplete_review'


def test_reopened_boundary_finding_keeps_new_numbers_contiguous(python_exe, tmp_path, monkeypatch):
    _, repo, initial = ready_context(python_exe, tmp_path, monkeypatch)
    runner = load('review')
    modules(repo, ['api', 'client'])
    partition(repo, 2)
    for package in ('api', 'client'):
        (repo / package / 'code.py').write_text('v=1\n')
    commit(repo)
    first = runner.context(repo, initial['source'], 'HEAD', initial['policy_ref'])
    prior = passing(first)
    path = 'schemas/api.proto'
    edge = next(e for e in first['review_plan']['boundaries'] if e['kind'] == 'contract_change')
    old = [dict(issue(first, f'r1-boundary-f{i}', path, edge=edge['boundary_id']), impact='证据' * 12000) for i in (1, 2)]
    prior['boundary_review']['findings'] = old
    prior.update(adjudications=list(map(accept, old)), decision='changes_requested')
    previous = tmp_path / 'previous.json'
    previous.write_text(json.dumps(prior))
    (repo / path).write_text('string id = 1;\n')
    commit(repo)
    frozen = runner.context(repo, initial['source'], 'HEAD', initial['policy_ref'], prior['review_head'], prior)
    seen = []

    def invoke(repo, backend, prompt, body, schema, prefix):
        if 'slot' in body:
            return shard(body)
        if 'boundaries' in body:
            page = body['page_index']
            assert body['total_pages'] == 2 and serialized(body) <= MAX_BOUNDARY_BYTES
            assigned, = body['assigned_previous_findings']
            assert assigned['id'] == old[page - 1]['id']
            key = f'r2-boundary-f{page}'
            assert key in prompt
            seen.append(key)
            checks = [checked(e, frozen['versions']) for e in body['boundaries']]
            anchor = edge['boundary_id'] if checks else assigned['id']
            findings = [issue(frozen, key, path, edge=anchor)]
            if page == 1:
                findings.insert(0, issue(frozen, old[0]['id'], path, edge=anchor))
            item = dict(id=assigned['id'], state='reopened' if page == 1 else 'resolved', evidence=path + ':1',
                        locations=[point(path, frozen['versions'][path][0])])
            return dict(id='boundary', rules_sha256=body['rules_sha256'], executed=True, independence_degraded=False,
                        checks=checks, previous_findings=[item], findings=findings, incomplete=[])
        assert body['reopened'] == [old[0]['id']]
        return dict(decision='changes_requested', incomplete=[], adjudications=list(map(accept, body['findings'])))

    monkeypatch.setattr(runner, 'invoke', invoke)
    args = SimpleNamespace(repo=repo, source=initial['source'], head='HEAD', policy_ref=initial['policy_ref'], backend='codex',
                           output_dir=tmp_path / 'artifacts', previous_report=previous, review_base=first['review_head'])
    assert runner.run(args) == 1
    assert seen == ['r2-boundary-f1', 'r2-boundary-f2']
    report = json.loads((args.output_dir / 'report.json').read_text())
    assert [f['id'] for f in report['boundary_review']['findings']] == [old[0]['id'], *seen]
    assert json.loads((args.output_dir / 'checked.json').read_text())['valid']
