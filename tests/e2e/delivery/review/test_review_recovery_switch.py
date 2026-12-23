"""未验 next 转完整轮，旧 repair 的补审绑定只用于历史回放。"""
from hashlib import sha256
from pathlib import Path
from time import time

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.reviewing.rechecks import freeze_parent
from mdf_core.reviewing.recovery import journal
from mdf_core.reviewing.recovery_events import apply, replay
from mdf_test_support import git, payload
from support_delivery import commit
from test_review_recheck import answer, finish, packet, read, record, save, sha
from .test_review_recovery import A, B, old_receipts, recover, repair_receipts, root, site, supplement
from .test_review_rule_history import files


def switch_bound_repair(exe, tmp_path, nested, monkeypatch=None):
    repo, run = root(exe, tmp_path, 'verify')
    ledger = repo / 'changes/unreleased/service-health'
    parent = run
    if nested:
        finish(exe, repo, run, finding=True)
        p = sha(repo)
        (repo / A).write_text('first repair\n')
        commit(repo)
        parent = run / 'repair'
        payload(packet(exe, repo, parent, '--against', p, '--single-incremental'))
    finding = old_receipts(exe, repo, parent, B)
    p = sha(repo)
    send, base = supplement(exe, repo, tmp_path, parent, 'verify', finding, B)
    (repo / B).write_text('approved\n')
    git(repo, 'add', B)
    send('check', work='fix')
    commit(repo)
    base['head'] = sha(repo)
    send('bind', work='fix')
    child = parent / 'repair'
    payload(packet(exe, repo, child, '--against', p, '--single-incremental'))
    send('settle', work='fix', result='stopped')
    if nested:
        old_receipts(exe, repo, child, B)
        (repo / B).write_text('follow-up\n')
        commit(repo)
        payload(packet(exe, repo, child / 'repair', '--against', base['head'], '--single-incremental'))
    else:
        repair_receipts(exe, repo, child, B, finding)
    events = journal(repo, base['identity'])
    original = events.read_bytes()
    before = files(run)
    old = read(run / 'plan.json')
    with (repo / 'AGENTS.md').open('a') as stream:
        stream.write('\n审查事务边界。\n')
    commit(repo)
    head = sha(repo)
    stop = dict(stopped=True, identity=old['delivery'], plan_sha256=old['plan_sha256'], head=head,
                reason='规则变化', evidence='原任务已停止，无在途槽')
    archive = run.parent / ('abandoned-' + digest(stop))
    save(run.parent / 'review-stop.json', stop)
    force = (exe, repo, run, '--force')
    if nested and monkeypatch:
        rename = Path.rename

        def interrupt(path, target):
            if target == run:
                raise OSError('模拟归档后发布前中断')
            return rename(path, target)

        with monkeypatch.context() as patch:
            patch.setattr(Path, 'rename', interrupt)
            assert packet(*force).returncode
        assert not run.exists() and files(archive) == before
    payload(packet(*force))
    assert files(archive) == before
    new = files(run)
    payload(packet(*force))
    assert files(run) == new
    plan = read(run / 'plan.json')['plan']
    assert 'recovery' not in plan and plan['abandoned']['original'] == str(run)
    assert finding in [f['id'] for group in plan['assigned_previous_findings'].values() for f in group]
    return repo, run, ledger, archive, before, events, original, head, stop


@pytest.mark.parametrize('nested', [False, True])
def test_switch_bound_repair(python_exe, tmp_path, monkeypatch, nested):
    exe = python_exe
    repo, run, ledger, archive, before, events, original, head, stop = switch_bound_repair(exe, tmp_path, nested, monkeypatch)
    force = (exe, repo, run, '--force')
    if not nested:
        path = run / 'plan.json'
        original_plan = path.read_bytes()
        save(run / 'reports/r1.json', answer(read(run / 'shard-r1.json')))
        foreign = dict(stop, identity=dict(stop['identity'], instance='foreign'))
        for change, reason in [(dict(original=str(archive)), '原切换现场'), (dict(archive=str(run)), '原切换现场'),
                               (dict(inventory='0' * 64), '旧包或停止依据'), (dict(stop=foreign), '交付身份不符')]:
            bad = read(path)
            bad['plan']['abandoned'].update(change)
            save(path, bad)
            denied = packet(exe, repo, run, '--stage', 'boundary')
            assert denied.returncode and reason in denied.stderr
            path.write_bytes(original_plan)
        log = tmp_path / 'before.log'
        content = log.read_bytes()
        log.write_bytes(b'changed')
        assert 'before.log' in packet(*force).stderr
        log.write_bytes(content)
    finish(exe, repo, run, finding=not nested)
    if not nested:
        # 新完整轮仍能在同名位置修复本轮 finding，不能借用被保全的授权。
        item, = read(run / 'reports/r1.json')['findings']
        (repo / item['path']).write_text('fixed again\n')
        commit(repo)
        payload(packet(exe, repo, run / 'repair', '--single-incremental', '--against', head))
        assert 'recovery' not in read(run / 'repair/plan.json')['plan']
        finish(exe, repo, run / 'repair')
    assert payload(record(exe, repo, run))['result']['recorded']
    data = read(ledger / 'delivery.json')
    freeze_parent(repo, data, sha(repo))
    (repo / A).write_text('next\n')
    commit(repo)
    nxt = run / 'next' if nested else run / 'repair/next'
    payload(packet(exe, repo, nxt))
    assert files(archive) == before and events.read_bytes() == original


@pytest.mark.parametrize('nested', [False, True])
def test_new_authorization_after_switch(python_exe, tmp_path, nested, monkeypatch):
    exe = python_exe
    repo, run, ledger, archive, before, events, _, head, _ = switch_bound_repair(exe, tmp_path, nested)
    parent = run
    if nested:
        old_receipts(exe, repo, run, B)
        item, = read(run / 'reports/r1.json')['findings']
        (repo / item['path']).write_text('full repair\n')
        commit(repo)
        parent = run / 'repair'
        payload(packet(exe, repo, parent, '--against', head, '--single-incremental'))
    target = 'src/second.py'
    finding = old_receipts(exe, repo, parent, target)
    archived = archive / parent.relative_to(run)
    old_events = read(events)['events']
    old = payload(recover(exe, repo, tmp_path))['result']
    first = old['bindings'][str(parent)]
    base = site(exe, repo, tmp_path, 'code-review')

    def send(action, reject=False, **fields):
        response = recover(exe, repo, tmp_path, dict(base, source_ref='new-' + action, action=action, **fields))
        if reject:
            assert response.returncode and 'Traceback' not in response.stderr
            return response.stderr
        return payload(response)['result']

    send('open', session='two', session_used=0, used=0, signature='second', same_failure=0, sources='完整轮')
    work = dict(session='two', work='second', signature='second', adopt={target: '独立核实第二处问题'})
    assert '补审请求' in send('reserve', reject=True, request=first['request'], **work)
    log = tmp_path / 'second.log'
    log.write_text('FAIL second consumer\n')
    evidence = dict(log_ref=str(log), log_sha256=sha256(log.read_bytes()).hexdigest(), steps='回滚', command='probe',
                    expected='静默', actual='通知')
    bundle = dict(run=str(parent), owner='main', fixer='dev', finding=finding, boundary='hint:r1:0',
                  evidence=evidence, paths=[target], draft_sources={})
    request = send('look', paths=[target], message='新轮补审', bundle=bundle)['request']
    assert request != first['request']
    send('allow', paths=[target], request=request, message='仅允许本轮修复')
    task = dict(request=request, reviewer='peer2', number=1, task_id='readonly2', attempt=1)
    send('attempt', deadline=int(time()) + 300, **task)
    send('result', stopped=True, status_ref='已释放', response='支持', outcome='reviewed',
         opinions={target: dict(decision='necessary', basis=target + ':1')}, **task)
    reserve = dict(request=request, **work)
    # 即使请求已获独立支持，切换凭据或真实父计划漂移均不得写入预留。
    unchanged = events.read_bytes()
    for path, key in [(run.parent / '.review-switch.json', 'record_sha256'), (parent / 'plan.json', 'plan_sha256')]:
        raw = path.read_bytes()
        save(path, dict(read(path), **{key: '0' * 64}))
        send('reserve', reject=True, **reserve)
        assert events.read_bytes() == unchanged
        path.write_bytes(raw)
    assert send('reserve', **reserve) == send('reserve', **reserve)
    left = base['head']
    (repo / target).write_text('second fix\n')
    git(repo, 'add', target)
    send('check', work='second')
    commit(repo)
    base['head'] = sha(repo)
    assert send('bind', work='second') == send('bind', work='second')
    send('settle', work='second', result='passed')
    duplicate = dict(base, **reserve, action='reserve', source_ref='duplicate', time=int(time()))
    with pytest.raises(MDFError, match='同一父轮'):
        apply(replay(read(events)['events']), dict(duplicate, work='duplicate', head=left))
    child = parent / 'repair'
    payload(packet(exe, repo, child, '--against', left, '--single-incremental'))
    current = read(child / 'plan.json')['plan']['recovery']
    assert current['request'] == request and current['paths'] == [target]
    repair_receipts(exe, repo, child, target, finding)
    # 替换为旧子轮的真实绑定，即使重算计划摘要也不得通过。
    path = child / 'plan.json'
    raw = path.read_bytes()
    forged = read(path)
    plan = forged['plan']
    plan['recovery'] = read(archived / 'repair/plan.json')['plan']['recovery']
    plan.pop('plan_sha256')
    forged['plan_sha256'] = plan['plan_sha256'] = digest(plan)
    save(path, forged)
    denied = packet(exe, repo, child, '--stage', 'boundary')
    assert denied.returncode and '补审绑定变化' in denied.stderr
    path.write_bytes(raw)
    if not nested:
        import os
        from mdf_core.reviewing import local_context
        closing = local_context.closing_only
        old_plan = archive / 'plan.json'
        stamp = old_plan.stat()
        unchanged = events.read_bytes()

        def touch_archive(*args):
            result = closing(*args)
            if args[1] == left:
                os.utime(old_plan, ns=(stamp.st_atime_ns, stamp.st_mtime_ns + 1000000))
            return result

        with monkeypatch.context() as patch:
            patch.setattr(local_context, 'closing_only', touch_archive)
            denied = record(exe, repo, run)
        assert denied.returncode and '旧包或停止依据发生变化' in denied.stderr
        assert events.read_bytes() == unchanged
        os.utime(old_plan, ns=(stamp.st_atime_ns, stamp.st_mtime_ns))
    assert payload(record(exe, repo, run))['result']['recorded']
    freeze_parent(repo, read(ledger / 'delivery.json'), sha(repo))
    (repo / A).write_text('next\n')
    commit(repo)
    payload(packet(exe, repo, child / 'next'))
    state = payload(recover(exe, repo, tmp_path))['result']
    assert state['bindings'][str(archived)] == first
    assert state['bindings'][str(parent)]['request'] == request
    assert state['sessions'] == dict(old['sessions'], two=0)
    assert state['budgets']['verify'] == old['budgets']['verify'] and state['budgets']['code-review']['used'] == 0
    assert read(events)['events'][:len(old_events)] == old_events and files(archive) == before
