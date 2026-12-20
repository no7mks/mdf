"""未验 next 转完整轮，旧 repair 的补审绑定只用于历史回放。"""
from pathlib import Path

import pytest

from mdf_core.lifecycle.delivery_state import digest
from mdf_core.reviewing.rechecks import freeze_parent
from mdf_core.reviewing.recovery import journal
from mdf_test_support import git, payload
from support_delivery import commit
from test_review_recheck import answer, finish, packet, read, record, save, sha
from test_review_recovery import A, B, old_receipts, repair_receipts, root, supplement
from test_review_rule_history import files


@pytest.mark.parametrize('nested', [False, True])
def test_switch_bound_repair(python_exe, tmp_path, monkeypatch, nested):
    exe = python_exe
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
    if nested:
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
