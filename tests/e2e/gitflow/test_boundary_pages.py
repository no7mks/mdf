"""大 handoff 逐页独立调用，所有动态项在同一份 CI 回执中聚合。"""
import json
import re
from types import SimpleNamespace

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.capacity import serialized, MAX_BOUNDARY_BYTES, MAX_OWNER_BYTES
from support_delivery import commit, local_repo
from support_review import passing, shard
from test_ci_review import feature_context
from test_sharded_ci import accept, finding, load, modules


@pytest.mark.parametrize('jump', [False, True])
def test_independent_boundary_invocations(python_exe, tmp_path, monkeypatch, jump):
    repo, ctx = feature_context(python_exe, tmp_path, local_repo(tmp_path))
    ledger = repo / 'changes/unreleased/service-health/delivery.json'
    data = json.loads(ledger.read_text())
    data['roster'].update(reviewers=5, review_strategy='partition')
    ledger.write_text(json.dumps(data))
    for i in range(101):
        (repo / f'src/many{i}.py').write_text('value = 1\n')
    commit(repo)
    runner = load('review')
    seen = []

    def invoke(repo, backend, prompt, body, schema, prefix):
        if 'slot' in body:
            row = shard(body['slot'], body['rules_sha256'])
            for name in row['handoff_digest']:
                row['handoff_digest'][name] = [f'src/many{i}.py:1 ' + '核对' * 100 for i in range(30)]
            return row
        if 'boundaries' in body:
            assert serialized(body) <= MAX_BOUNDARY_BYTES
            assert not {'checks', 'reviewers', 'findings', 'previous_report'} & body.keys()
            assert body['page_index'] == len(seen) + 1
            seen.append(body)
            checks = [dict(boundary_id=k, evidence='src/many0.py:1', result='ok') for k in body['expected_boundary_ids']]
            findings = []
            if jump:
                number = 1 if len(seen) == 1 else len(seen) + 1
                findings = [finding(f'r1-boundary-f{number}', 'src/many0.py')]
            return dict(id='boundary', rules_sha256=body['rules_sha256'], executed=True, independence_degraded=False,
                        checks=checks, previous_findings=[], findings=findings, incomplete=[])
        return dict(decision='pass', incomplete=[], closures=[], adjudications=[])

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
    assert len(report['reviewers']) == 5
    assert len(report['boundary_review']['checks']) == len(report['reviewers']) * 60


def test_incomplete_shard_with_only_boundary_finding(python_exe, tmp_path, monkeypatch):
    repo, ctx = feature_context(python_exe, tmp_path, local_repo(tmp_path))
    runner = load('review')
    plan = ctx['review_plan']
    assert not plan['boundaries']
    plan['assigned_previous_findings']['boundary'] = [dict(id='r1-boundary-f1')]
    monkeypatch.setattr(runner, 'context', lambda *args: ctx)

    def incomplete(repo, backend, prompt, body, schema, prefix):
        return dict(shard(body['slot'], body['rules_sha256']), incomplete=['缺材料'])

    monkeypatch.setattr(runner, 'invoke', incomplete)
    args = SimpleNamespace(repo=repo, source=ctx['source'], head='HEAD', policy_ref=ctx['policy_ref'], backend='codex', output_dir=tmp_path / 'ci')
    with pytest.raises(MDFError) as error:
        runner.run(args)
    assert error.value.code == 'incomplete_review'


def test_reopened_boundary_finding_keeps_new_numbers_contiguous(python_exe, tmp_path, monkeypatch):
    reopened_pages(python_exe, tmp_path, monkeypatch, oversized=True)


def test_reopened_boundary_findings_reach_owner(python_exe, tmp_path, monkeypatch):
    reopened_pages(python_exe, tmp_path, monkeypatch, oversized=False)


def reopened_pages(python_exe, tmp_path, monkeypatch, *, oversized):
    repo, initial = feature_context(python_exe, tmp_path, local_repo(tmp_path))
    runner = load('review')
    modules(repo, ['api', 'client'])
    commit(repo)
    first = runner.context(repo, initial['source'], 'HEAD', initial['policy_ref'])
    prior = passing(first)
    path = 'schemas/api.proto'
    old = [dict(finding(f'r1-boundary-f{i}', path), impact='证据' * (12000 if oversized else 9000)) for i in (1, 2)]
    prior['boundary_review']['findings'] = old
    prior.update(adjudications=list(map(accept, old)), decision='changes_requested')
    previous = tmp_path / 'previous.json'
    previous.write_text(json.dumps(prior))
    (repo / path).write_text('string id = 1;\n')
    commit(repo)
    seen, owners = [], []

    def invoke(repo, backend, prompt, body, schema, prefix):
        if 'slot' in body:
            row = shard(body['slot'], body['rules_sha256'])
            if not oversized and row['slot_id'] == 'r1':
                # 动态边的原文在压缩页保留，Owner 只需要 findings 和复核结论。
                row['handoff_digest']['boundary_hints'] = [f'{path}:1 消费方 {i} ' + '核对字段兼容性' * 26 for i in range(30)]
            return row
        if 'boundaries' in body:
            page = body['page_index']
            assert body['total_pages'] == 2 and len(prompt.encode()) + serialized(body) <= MAX_BOUNDARY_BYTES
            assigned, = body['assigned_previous_findings']
            assert assigned['id'] == old[page - 1]['id']
            key = f'r2-boundary-f{page}'
            assert key in prompt
            seen.append(key)
            findings = [finding(key, path)]
            if page == 1:
                findings.insert(0, old[0])
            checks = [dict(boundary_id=k, evidence=path + ':1', result='finding') for k in body['expected_boundary_ids']]
            item = dict(id=assigned['id'], state='reopened' if page == 1 else 'resolved', evidence=path + ':1')
            return dict(id='boundary', rules_sha256=body['rules_sha256'], executed=True, independence_degraded=False,
                        checks=checks, previous_findings=[item], findings=findings, incomplete=[])
        owners.append((prompt, body))
        return dict(decision='changes_requested', incomplete=[], closures=[], adjudications=list(map(accept, body['findings'])))

    monkeypatch.setattr(runner, 'invoke', invoke)
    args = SimpleNamespace(repo=repo, source=initial['source'], head='HEAD', policy_ref=initial['policy_ref'], backend='codex',
                           output_dir=tmp_path / 'artifacts', previous_report=previous, review_base=first['review_head'])
    assert runner.run(args) == 1
    assert seen == ['r2-boundary-f1', 'r2-boundary-f2']
    report = json.loads((args.output_dir / 'report.json').read_text())
    checked = json.loads((args.output_dir / 'checked.json').read_text())
    boundary = report['boundary_review']
    assert [(f['id'], f['state']) for f in boundary['previous_findings']] == [(old[0]['id'], 'reopened'), (old[1]['id'], 'resolved')]
    ids = [old[0]['id'], *seen]
    assert [f['id'] for f in boundary['findings']] == ids
    assert [a['id'] for a in report['adjudications']] == ids
    assert checked['valid'] and checked['decision'] == report['decision']
    if oversized:
        assert not owners and report['decision'] == 'needs-review'
        reason, = report['incomplete']
        match = re.fullmatch(r'Owner 载荷超限，需要 ([0-9]+) B，可用 ([0-9]+) B', reason)
        assert match and int(match[1]) > MAX_OWNER_BYTES > int(match[2]) > 0
        assert all(a['decision'] == 'needs-review' for a in report['adjudications'])
    else:
        (prompt, body), = owners
        assert len(prompt.encode()) + serialized(body) <= MAX_OWNER_BYTES
        assert body['reopened'] == [old[0]['id']]
        assert [f['id'] for f in body['closing_findings']] == [old[1]['id']]
        assert body['findings'] == boundary['findings']
        assert report['adjudications'] == list(map(accept, body['findings']))
        assert report['incomplete'] == [] and report['decision'] == 'changes_requested'
