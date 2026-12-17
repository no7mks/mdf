"""大 handoff 逐页独立调用，所有动态项在同一份 CI 回执中聚合。"""
import json
from types import SimpleNamespace

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.capacity import serialized, MAX_BOUNDARY_BYTES
from support_delivery import commit
from support_review import shard
from test_ci_review import ready_context
from test_sharded_ci import accept, finding, load


@pytest.mark.parametrize('jump', [False, True])
def test_independent_boundary_invocations(python_exe, tmp_path, monkeypatch, jump):
    _, repo, ctx = ready_context(python_exe, tmp_path, monkeypatch)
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
        if jump:
            return dict(decision='changes_requested', incomplete=[], adjudications=list(map(accept, body['findings'])))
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
        return dict(shard(body['slot'], body['rules_sha256']), incomplete=['缺材料'])

    monkeypatch.setattr(runner, 'invoke', incomplete)
    args = SimpleNamespace(repo=repo, source=ctx['source'], head='HEAD', policy_ref=ctx['policy_ref'], backend='codex', output_dir=tmp_path / 'ci')
    with pytest.raises(MDFError) as error:
        runner.run(args)
    assert error.value.code == 'incomplete_review'
