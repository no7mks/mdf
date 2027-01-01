"""交付 CI 按直接父轮核实真实影响。每次用固定 Git 对象重放。"""
from copy import deepcopy
import json
from types import SimpleNamespace

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.context import context, replay
from mdf_core.reviewing.report import validate
from support_delivery import commit, local_repo
from support_review import passing
from test_ci_review import feature_context, ready_context
from test_sharded_ci import accept, finding, load


def next_round(repo, base, prior=None):
    return context(repo, base['source'], 'HEAD', base['policy_ref'], prior and prior['review_head'], prior)


def test_ci_defer_escalate_and_history(python_exe, tmp_path):
    repo, base = feature_context(python_exe, tmp_path, local_repo(tmp_path))
    path = 'src/value.py'
    (repo / path).write_text('accept = n > 0\n')
    commit(repo)
    first = next_round(repo, base)
    prior = passing(first)
    a = finding('r1-r1-f1', path)
    b = dict(finding('r1-r1-f2', path), priority=2)
    prior['reviewers'][0]['findings'] = [a, b]
    prior.update(decision='changes_requested', adjudications=[accept(a), dict(accept(b), disposition='follow_up')])
    assert validate(first, prior)['valid']
    (repo / path).write_text('accept = n >= 0\n')
    commit(repo)
    second = next_round(repo, base, prior)
    report = passing(second)
    row = report['reviewers'][0]
    row['previous_findings'][1].update(state='deferred', evidence=path + ':1 消费者与影响未变')
    row['findings'] = [b]
    report['adjudications'] = prior['adjudications'][1:]
    assert validate(second, report)['decision'] == 'pass'
    for damage in ('priority', 'missing', 'duplicate', 'basis'):
        bad = deepcopy(report)
        target = bad['reviewers'][0]['findings']
        if damage == 'priority':
            target[0]['priority'] = 3
        if damage == 'missing':
            target.clear()
        if damage == 'duplicate':
            target *= 2
        if damage == 'basis':
            bad['adjudications'][0]['impact_priority'] = 3
        with pytest.raises(MDFError):
            validate(second, bad)
    (repo / path).write_text('accept = n >= 0\nnew_consumer = True\n')
    commit(repo)
    third = next_round(repo, base, report)
    latest = passing(third)
    row = latest['reviewers'][0]
    row['previous_findings'][0].update(state='reopened', evidence=path + ':2 新消费者破坏契约')
    row['findings'] = [b]
    kept = deepcopy(latest)
    kept.update(decision='pass', adjudications=report['adjudications'])
    assert validate(third, kept)['decision'] == 'pass'
    latest.update(decision='changes_requested', adjudications=[dict(accept(b), impact_priority=1, impact_basis='新增消费者无回退')])
    assert validate(third, latest)['decision'] == 'changes_requested'
    assert replay(repo, latest) == third['review_plan']
    latest['history'][0]['adjudications'][1]['disposition'] = 'must_fix'
    with pytest.raises(MDFError):
        replay(repo, latest)


def test_ci_new_doc_id_keeps_deferred_p2(python_exe, tmp_path):
    repo, base = feature_context(python_exe, tmp_path, local_repo(tmp_path))
    path = 'src/value.py'
    (repo / path).write_text('accept = n > 0\n')
    commit(repo)
    first = next_round(repo, base)
    prior = passing(first)
    old = dict(finding('r1-r1-f1', path), priority=2, trigger='默认标签重复', impact='局部维护成本')
    prior['reviewers'][0]['findings'] = [old]
    prior.update(decision='pass', adjudications=[dict(accept(old), disposition='follow_up')])
    assert validate(first, prior)['decision'] == 'pass'
    (repo / path).write_text('accept = n > 0\n# ADR 生效边界待写\n')
    commit(repo)
    second = next_round(repo, base, prior)
    mid = passing(second)
    row = mid['reviewers'][0]
    row['previous_findings'][0].update(state='deferred', evidence=path + ':1 调用方与影响未变')
    doc = dict(finding('r2-r1-f1', path), priority=2, trigger='ADR 生效边界不清', impact='文档口径冲突')
    row['findings'] = [old, doc]
    mid.update(decision='changes_requested', adjudications=[
        dict(accept(old), disposition='follow_up'), dict(accept(doc), disposition='must_fix')])
    assert validate(second, mid)['decision'] == 'changes_requested'
    (repo / path).write_text('accept = n > 0\n# ADR 自本提交生效，旧调用仍待跟进\n')
    commit(repo)
    third = next_round(repo, base, mid)
    done = passing(third)
    row = done['reviewers'][0]
    states = {item['id']: item for item in row['previous_findings']}
    states[old['id']].update(state='deferred', evidence=path + ':1 调用未扩大，旧 P2 仍待跟进')
    states[doc['id']].update(state='resolved', evidence=path + ':2 ADR 已写生效边界')
    row['findings'] = [old]
    done.update(decision='pass', adjudications=[dict(accept(old), disposition='follow_up')])
    assert validate(third, done)['decision'] == 'pass'
    assert states[old['id']]['state'] == 'deferred'
    assert done['adjudications'][0]['disposition'] == 'follow_up'
    waived = deepcopy(done)
    for item in waived['reviewers'][0]['previous_findings']:
        if item['id'] == old['id']:
            item.update(state='not_applicable', evidence=path + ':1 文档已修')
    waived['reviewers'][0]['findings'] = []
    waived['adjudications'] = []
    with pytest.raises(MDFError, match='反证核实'):
        validate(third, waived)


@pytest.mark.parametrize('priority', [0, 1, 2, 3])
def test_checked_impact_and_pending_precedence(python_exe, tmp_path, priority):
    _, base = feature_context(python_exe, tmp_path, local_repo(tmp_path))
    row = passing(base)
    item = dict(finding('r1-r1-f1', 'src/service.py'), priority=priority)
    row['reviewers'][0]['findings'] = [item]
    decision = dict(accept(item), impact_priority=2, impact_basis='调用方有回退，仅影响标签', disposition='follow_up')
    row['adjudications'] = [decision]
    assert validate(base, row)['decision'] == 'pass'
    decision.update(disposition='must_fix', reason='与当轮诊断验收冲突')
    row['decision'] = 'changes_requested'
    assert validate(base, row)['valid']
    extra = dict(item, id='r1-r1-f2', priority=3)
    row['reviewers'][0]['findings'].append(extra)
    row['adjudications'].append(dict(accept(extra), disposition='follow_up', needs_reproduction=True))
    before = deepcopy((base, row))
    with pytest.raises(MDFError) as error:
        validate(base, row)
    assert error.value.code == 'invalid_review_report'
    assert str(error.value) == '$ 裁定不一致，复开或未决项不得放行，应为 needs-review'
    assert (base, row) == before
    checked = validate(base, dict(row, decision='needs-review'))
    assert checked['valid'] and checked['decision'] == 'needs-review'


def test_ci_wrong_closure_is_comment_then_rerun(python_exe, tmp_path, monkeypatch):
    _, repo, base = ready_context(python_exe, tmp_path, monkeypatch)
    path = 'src/service.py'
    f = finding('r1-r1-f1', path)
    prior = passing(base)
    prior['reviewers'][0]['findings'] = [f]
    prior['adjudications'] = [dict(accept(f), impact_priority=2, impact_basis='有回退，仅影响标签', disposition='follow_up')]
    (tmp_path / 'parent.json').write_text(json.dumps(prior))
    (repo / path).write_text('label = "x"\n')
    commit(repo)
    ctx = next_round(repo, base, prior)
    runner = load('review')
    args = SimpleNamespace(repo=repo, source=base['source'], head='HEAD', policy_ref=base['policy_ref'], backend='codex',
                           previous_report=tmp_path / 'parent.json', review_base=base['review_head'], output_dir=tmp_path / 'job')
    for correct in (False, True):
        candidate = passing(ctx)
        row = candidate['reviewers'][0]
        row['previous_findings'][0].update(state='deferred' if correct else 'not_applicable', evidence=path + ':1 标签仍存在')
        if correct:
            row['findings'] = [f]

        def invoke(repo, backend, prompt, body, schema, prefix):
            if 'slot' in body:
                return candidate['reviewers'][int(body['slot']['slot_id'][1:]) - 1]
            assert body['parent_adjudications'][f['id']]['impact_priority'] == 2
            assert 'history' not in body and body['previous_findings'] == row['previous_findings']
            if correct:
                return dict(decision='pass', adjudications=prior['adjudications'], closures=[], incomplete=[])
            return dict(decision='needs-review', adjudications=[], closures=[], incomplete=['r1-r1-f1 not_applicable 与 src/service.py:1 的调用矛盾'])

        monkeypatch.setattr(runner, 'invoke', invoke)
        args.output_dir = tmp_path / str(correct)
        assert runner.run(args) == (0 if correct else 1)
        current = json.loads((args.output_dir / 'report.json').read_text())
        assert current['history'] == candidate['history']
        publisher = load('publish')
        writes = []

        class Forge:
            github = True
            endpoint = '/pulls'

            def get(self, number):
                return dict(state='open', head=ctx['review_head'], source=base['source'], target=ctx['target'], url='example')

            def api(self, path, method='GET', data=None):
                if method != 'GET':
                    writes.append(data)
                return []

        monkeypatch.setattr(publisher, 'Forge', lambda *a: Forge())
        monkeypatch.setattr(publisher, 'origin', lambda *a: {})
        monkeypatch.setattr(publisher, 'git', lambda *a: None)
        monkeypatch.setattr(publisher, 'sha', lambda *a: base['policy_ref'])
        publisher.publish(SimpleNamespace(repo=repo, number=1, provider='github', approve=True, merge=False,
                                         context_file=args.output_dir / 'context.json', report_file=args.output_dir / 'report.json'))
        published, = writes
        assert published['event'] == ('APPROVE' if correct else 'COMMENT')
        assert 'P1 → P2' in published['body']
        assert ('deferred' if correct else 'not_applicable 与 src/service.py:1 的调用矛盾') in published['body']
        if not correct:
            assert not current['adjudications'] and current['decision'] == 'needs-review'
        else:
            assert replay(repo, current) == ctx['review_plan']


def test_real_owner_budget_and_no_silent_drop(python_exe, tmp_path, monkeypatch):
    from mdf_core.reviewing.capacity import MAX_OWNER_BYTES, serialized
    repo, base = feature_context(python_exe, tmp_path, local_repo(tmp_path))
    runner = load('review')
    args = SimpleNamespace(repo=repo, source=base['source'], head='HEAD', policy_ref=base['policy_ref'], backend='codex')
    item = finding('r1-r1-f1', 'src/service.py')
    seen = []

    def invoke(repo, backend, prompt, body, schema, prefix):
        if 'slot' in body:
            assert '以资深软件工程师' not in prompt
            assert body['rules']['mdf'].count('以资深软件工程师') == 1
            row = passing(base)['reviewers'][int(body['slot']['slot_id'][1:]) - 1]
            if row['id'] == 'r1':
                row['findings'] = [item]
            return row
        assert 'history' not in body and '以资深软件工程师' not in prompt
        seen.append((prompt, deepcopy(body)))
        return dict(decision='changes_requested', incomplete=[], closures=[], adjudications=[accept(item)])

    monkeypatch.setattr(runner, 'invoke', invoke)
    args.output_dir = tmp_path / 'sample'
    assert runner.run(args) == 1
    prompt, compact = seen[0]
    compact.pop('excerpts')
    for slot in compact['review_plan']['slots']:
        slot.pop('paths')
    item['impact'] += 'x' * (MAX_OWNER_BYTES - serialized(compact) - len(prompt.encode()))
    args.output_dir = tmp_path / 'exact'
    assert runner.run(args) == 1
    assert len(seen) == 2 and len(prompt.encode()) + serialized(seen[-1][1]) == MAX_OWNER_BYTES
    item['impact'] += 'x'
    args.output_dir = tmp_path / 'over'
    assert runner.run(args) == 1 and len(seen) == 2
    result = json.loads((args.output_dir / 'report.json').read_text())
    assert result['decision'] == 'needs-review' and 'Owner 载荷超限' in result['incomplete'][0]
    assert result['reviewers'][0]['findings'] == [item]
    assert result['adjudications'][0]['id'] == item['id']
