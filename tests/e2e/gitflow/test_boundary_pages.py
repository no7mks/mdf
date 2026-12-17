"""大 handoff 逐页独立调用，所有动态项在同一份 CI 回执中聚合。"""
import json
from types import SimpleNamespace

from mdf_core.reviewing.capacity import serialized, MAX_BOUNDARY_BYTES
from support_delivery import commit
from support_review import shard
from test_ci_review import ready_context
from test_sharded_ci import load


def test_independent_boundary_invocations(python_exe, tmp_path, monkeypatch):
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
            return dict(id='boundary', rules_sha256=body['rules_sha256'], executed=True, independence_degraded=False,
                        checks=checks, previous_findings=[], findings=[], incomplete=[])
        return dict(decision='pass', incomplete=[], adjudications=[])

    monkeypatch.setattr(runner, 'invoke', invoke)
    output = tmp_path / 'artifacts'
    args = SimpleNamespace(repo=repo, source=ctx['source'], head='HEAD', policy_ref=ctx['policy_ref'], backend='codex', output_dir=output)
    assert runner.run(args) == 0
    assert len(seen) == seen[0]['total_pages'] > 1
    report = json.loads((output / 'report.json').read_text())
    assert len(report['boundary_review']['checks']) == len(report['reviewers']) * 60
