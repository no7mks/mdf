"""在原计划上纠正 Hub 已释放和未释放回执，检查实际 claim 与隔离。"""
import json

from mdf_core.hub.envelope import review_overhead
from mdf_core.reviewing.capacity import serialized
from mdf_core.reviewing.prompts import instructions, opening
from mdf_test_support import payload
from support_hub import envelope_of, hub, ids, invoke, report
from support_review import adjudicate, local_request, submit_verdict
from test_review_packets import answer, boundary, make_run, read, save, stage, record as record_review


def test_correct_released_review(python_exe, tmp_path, monkeypatch):
    repo, run = make_run(python_exe, tmp_path)
    record = read(run / 'plan.json')
    plan = record['plan']
    path = tmp_path / 'request.json'
    fixed = {k: record[k] for k in ('left', 'head', 'snapshot_digest', 'plan_sha256')}
    costs = review_overhead(repo, run, record['delivery'], 'service-health', plan, record['snapshot_digest'])

    def dispatch(i, source=None, *, denied=False):
        body = dict(delivery_slug='service-health', round=plan['plan_sha256'], instructions='只读核实本槽', decision='额度 1', run_dir=str(run), **fixed)
        if source:
            body['correction_task'] = source
        save(path, body)
        kind = 'code-review-boundary' if i == 3 else 'code-review'
        args = ('dispatch', '--kind', kind, '--slot', f'reviewer-{i}', '--external', 'all', '--payload-file', path)
        if denied:
            failed = invoke(repo, *args)
            assert failed.returncode and '2A 纠正' in failed.stderr
            return
        return hub(repo, *args)

    def submit(task, worker, i, corrected=False):
        claim = hub(repo, 'claim', '--role', 'reviewer', '--worker-id', worker)
        body = claim['shared']['payload']
        packet = body['packet']
        key = f'r{i}' if i < 3 else 'boundary'
        text = body['instructions']
        assert text.startswith('公共工程底线') and text.index('handoff_fields=') < text.index(opening(task['kind']))
        assert json.dumps(claim, ensure_ascii=False).count('以资深软件工程师') == 1
        assert '最严苛' not in str(claim) and '<槽位>' not in text
        print(key, '估算', costs[key], '实耗', serialized(claim) - serialized(packet))
        assert serialized(claim) - serialized(packet) <= costs[key]
        row = answer(packet, i == 1) if i < 3 else boundary(packet)
        if i == 1 and not corrected:
            row['findings'] = [dict(id='r1-r1-f1', priority=2, line=1, path='src/file00.py', trigger='局部格式化',
                                    impact='重复处理', evidence='src/file00.py:1')]
        if corrected:
            row['handoff_digest']['boundary_hints'][0] += ' 已核对'
        payload(report(repo, dict(task, worker_id=worker), monkeypatch, body=json.dumps(row)))
        if not corrected:
            save(run / 'reports' / (key + '.json'), row)
        return row

    workers = ['a' * 96, 'b', 'c']
    original = dispatch(1)['task']
    submit(original, workers[0], 1)
    retry = hub(repo, 'resume', '--task', original['task_id'], '--expected-attempt', 1, '--reason', '重核证据')
    assert envelope_of(repo, retry)['shared']['payload']['decision'] == '重核证据'
    submit(retry, workers[0], 1)
    released = hub(repo, 'release', *ids(retry))
    other = dispatch(2)['task']
    submit(other, workers[1], 2)
    hub(repo, 'release', *ids(other))
    payload(stage(python_exe, repo, run))
    edge = dispatch(3)['task']
    submit(edge, workers[2], 3)
    hub(repo, 'release', *ids(edge))
    prior = adjudicate(python_exe, repo, run)
    first, = read(run / 'adjudications.json')['revisions']
    dispatch(3, original['task_id'], denied=True)
    fixed_task = dispatch(1, original['task_id'])['task']
    dispatch(3, original['task_id'], denied=True)
    assert fixed_task['round'] != original['round'] and fixed_task['rejections'] == 2
    assert not dispatch(1, original['task_id'])['created']
    assert not invoke(repo, 'claim', '--worker-id', workers[1], '--role', 'reviewer').stdout
    amended = submit(fixed_task, workers[0], 1, corrected=True)
    dispatch(3, original['task_id'], denied=True)
    hub(repo, 'release', *ids(fixed_task))
    dispatch(3, original['task_id'], denied=True)
    save(run / 'reports/r1.json', amended)
    payload(stage(python_exe, repo, run))
    assert not (run / 'reports/boundary.json').exists()
    new_edge = dispatch(3, original['task_id'])['task']
    assert new_edge['round'] == fixed_task['round'] and new_edge['patch_sha256'] != edge['patch_sha256']
    submit(new_edge, workers[2], 3)
    hub(repo, 'release', *ids(new_edge))
    assert hub(repo, 'release', *ids(retry)) == released
    assert record_review(python_exe, repo, run).returncode
    request = local_request(run)
    request.update(previous_sha256=prior['sha256'], basis='原槽核实唯一调用，无重复处理')
    assert payload(submit_verdict(python_exe, repo, run, request))['result']['decision'] == 'pass'
    assert read(run / 'adjudications.json')['revisions'][0] == first
    assert payload(record_review(python_exe, repo, run))['result']['recorded']
    decision = dict(orchestration='standalone', until='none', yolo='否', stage_remaining=3, slot_quota=2, known_dead_ends='none')
    for role in ('code-review', 'design-review'):
        native = instructions(dict(original, kind=role), '本槽材料', decision)
        assert native.startswith('公共工程底线') and native.endswith(opening(role) + '\n本槽材料')
        assert ('最严苛' in native) == (role == 'design-review')
        assert 'slot_quota=2' in native and native.count('首轮审完') == 1


def test_cancelled_correction_keeps_counts_regardless_of_task_id_order(tmp_path, monkeypatch):
    from mdf_core.hub import operations, routing
    from mdf_core.reviewing import verdicts
    monkeypatch.setattr(operations, 'result', lambda *_: {})
    monkeypatch.setattr(verdicts, 'writable', lambda *_: None)
    base = dict(role='reviewer', kind='code-review', slot='reviewer-1', local=dict(owner=str(tmp_path / 'repo'), identity=[1]),
                plan_sha256='plan', snapshot='snapshot', review_dir=str(tmp_path / 'run'), instance='instance', delivery_slug='slug')
    old = dict(base, round='original', outcome='accepted', result_sha256='receipt', attempt=2, finished=1, forced=True, failures=1, rejections=1)
    state = dict(active={}, history={'source': old})

    def correct():
        task = dict(base, round='plan')
        token = routing.correction(tmp_path, state, 'source', base['review_dir'], task, True, False)
        return token, task['failures'], task['rejections']

    token, failures, rejections = correct()
    assert (failures, rejections) == (1, 2)
    cancelled = dict(old, round=token, correction_task='source', outcome='cancelled')
    early = dict(cancelled, finished=2, failures=2, rejections=3)
    late = dict(cancelled, finished=3, failures=5, rejections=4)
    sibling = dict(cancelled, slot='reviewer-2', finished=4, failures=9, rejections=6)
    for history in ({'a': late, 'z': early}, {'a': early, 'z': late}):
        state['history'] = dict(history, source=old, sibling=sibling)
        assert correct() == (token, 5, 4)


def test_boundary_correction_requires_accepted_matching_shard(tmp_path, monkeypatch):
    import pytest
    from mdf_core.foundation.errors import MDFError
    from mdf_core.hub import operations, routing
    from mdf_core.reviewing import verdicts
    monkeypatch.setattr(operations, 'result', lambda root, task: dict(id='r1', receipt=task['result_sha256']))
    monkeypatch.setattr(verdicts, 'writable', lambda *_: None)
    base = dict(role='reviewer', kind='code-review', slot='reviewer-1', index=1, local=dict(owner=str(tmp_path / 'repo'), identity=[1]),
                plan_sha256='plan', snapshot='snapshot', review_dir=str(tmp_path / 'run'), instance='instance', delivery_slug='slug')
    original = dict(base, round='first', outcome='accepted', result_sha256='v1', attempt=2, finished=1, forced=True, failures=1, rejections=1)
    state = dict(active={}, history={'source': original})
    (tmp_path / 'run/reports').mkdir(parents=True)
    path = tmp_path / 'run/reports/r1.json'

    def correct(source, boundary=False):
        task = dict(base, round='plan')
        if boundary:
            task.update(slot='reviewer-3', index=3, kind='code-review-boundary')
        return routing.correction(tmp_path, state, source, base['review_dir'], task, True, False)

    source = 'source'
    for i in (2, 3):
        token = correct(source)
        corrected = dict(original, round=token, correction_task=source, result_sha256=f'v{i}', finished=i, rejections=i)
        state['history']['sibling'] = dict(corrected, slot='reviewer-2')
        with pytest.raises(MDFError, match='2A 纠正'):
            correct(source, True)
        state['history'][str(i)] = corrected
        save(path, dict(id='r1', receipt='wrong'))
        with pytest.raises(MDFError, match='2A 纠正'):
            correct(source, True)
        save(path, dict(id='r1', receipt=f'v{i}'))
        assert correct(source, True) == token
        source = str(i)
