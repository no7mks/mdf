"""#68 从已释放的 2A/2B 原件恢复，不改父结论或重新领取原槽。"""
from support_review import adjudicate, new_id
from concurrent.futures import ThreadPoolExecutor
from hashlib import sha256
from pathlib import Path
from time import time
import json
import subprocess

import pytest

from mdf_core.lifecycle.delivery_state import digest, locate
from mdf_core.reviewing.history import pointer_file
from mdf_core.lifecycle.pull_finish import finish_lock
from mdf_core.reviewing.recovery import journal, transact
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from test_incremental_plan import started
from test_review_integration import consolidate, incoming, integrate, prepare, respond, verify
from test_review_recheck import answer, boundary, finish, packet, read, record, reviewed, save, sha
from .test_review_recheck_blockers import _large_findings, chain_file

A, B, C = 'src/own.py', 'src/consumer.py', 'src/other.py'
PROBE = 'from src.own import publish; assert not publish(False); assert publish(True)'


def recover(exe, repo, tmp, e=None):
    args = ['review-recovery', '--repo', str(repo)]
    if e:
        path = tmp / (e['source_ref'] + '.json')
        save(path, e)
        args += ['--event-file', str(path)]
    return mdf(exe, *args)


def site(exe, repo, tmp, stage='code-review'):
    status = payload(recover(exe, repo, tmp))['result']
    return dict(identity=status['identity'], head=status['head'], stage=stage, yolo=False)


def old_receipts(exe, repo, run, b, *, large=False):
    shard = read(run / 'shard-r1.json')
    row = answer(shard)
    a = row['paths'][0]
    for check in row['previous_findings']:
        check['evidence'] = a + ':1'
    finding = new_id(shard)
    row['findings'] = [dict(id=finding, priority=2, path=a, line=1, trigger='回滚', impact='误重载', evidence=a + ':1')]
    row['handoff_digest']['boundary_hints'] = [b + ':1']
    save(run / 'reports/r1.json', row)
    staged = payload(packet(exe, repo, run, '--stage', 'boundary'))['result']
    for i in range(1, staged['pages'] + 1):
        multi = staged['pages'] > 1
        page = read(run / (f'boundary-{i}.json' if multi else 'boundary-packet.json'))
        receipt = respond(page)
        for check in receipt['checks']:
            if check['boundary_id'] == 'hint:r1:0':
                check.update(evidence=b + ':1')
        if large:
            receipt['findings'] = _large_findings()
        if multi:
            receipt.update(page_index=i, previous_findings=[dict(id=f['id'], state='resolved', evidence=a + ':1')
                                                           for f in page['assigned_previous_findings']])
        save(run / 'reports' / (f'boundary-{i}.json' if multi else 'boundary.json'), receipt)
    if not multi:
        adjudicate(exe, repo, run)
    return finding


def ignore(modules, b):
    modules.write_text(modules.read_text().replace('ignore: []', f'ignore:\n      - pattern: {b}\n        reason: 生成文件'))


def root(exe, tmp, stage, b=B, ignored=False):
    if stage == 'incremental-integration':
        other, repo, full = prepare(exe, tmp, 1)
        incoming(other, 1, 1)
        _, opts = integrate(exe, repo, tmp)
        run = full / 'next'
    elif stage == 'verify':
        if ignored:
            _, repo, _ = started(exe, tmp)
            modules = repo / '.mdf/modules.yaml'
            ignore(modules, b)
            (repo / A).write_text('before\n')
            commit(repo)
            full = tmp / 'full'
            payload(packet(exe, repo, full))
            finish(exe, repo, full)
            assert payload(record(exe, repo, full))['result']['recorded']
        else:
            repo, _, full = reviewed(exe, tmp)
        left = sha(repo)
        (repo / A).write_text('broken\n')
        commit(repo)
        run = full / 'next'
        opts = ('--verify-recheck', '--single-incremental', '--against', left)
    else:
        _, repo, _ = started(exe, tmp)
        (repo / A).write_text('broken\n')
        if ignored:
            modules = repo / '.mdf/modules.yaml'
            ignore(modules, b)
        commit(repo)
        run, opts = tmp / 'full', ()
    payload(packet(exe, repo, run, *opts))
    return repo, run


def check_reserve_rejections(send, repo, work, drafts, draft):
    assert f'缺少准修、独立支持或采纳依据 {C}' in send('reserve', reject=True, **dict(work, adopt={C: '同目录'}))
    if drafts:
        error = send('reserve', reject=True, **dict(work, adopt_draft={}))
        assert any(f'缺少 {name}' in error for name in drafts)
    if draft:
        (repo / C).write_text('unrelated')
        assert '漂移' in send('reserve', reject=True, **work)
        assert (repo / C).read_text() == 'unrelated'
        (repo / C).unlink()


def supplement(exe, repo, tmp, run, stage, finding, b, *, draft=False, drafts=(), yolo=False, check_rejections=False):
    """每个现场独立走完授权。相同阶段和授权状态的拒绝只在代表用例中验证。"""
    base = site(exe, repo, tmp, stage)
    path = journal(repo, base['identity'])

    def send(action, reject=False, **fields):
        e = dict(base, action=action, source_ref=action, **fields)
        if reject:
            before = path.read_bytes()
        response = recover(exe, repo, tmp, e)
        if reject:
            assert response.returncode and 'Traceback' not in response.stderr, response.stdout
            assert path.read_bytes() == before
            return response.stderr
        return payload(response)['result']

    send('open', session='one', session_used=9, used=18 if yolo else 16, same_failure=None, signature='rollback', lower_bound=2,
         sources='挂起摘要及旧 Git 日志', missing='首次失败次数不明')
    if check_rejections:
        assert 'owner_declared_baseline' in send('baseline', reject=True, message='按一次', signature='rollback', owner_declared_baseline=1)
    send('baseline', message='按三次', signature='rollback', owner_declared_baseline=3)
    log = tmp / 'before.log'
    if not log.exists():
        log.write_text('FAIL rollback: consumer reloaded')
    evidence = dict(steps='订阅后回滚', command='python -B -c ' + repr(PROBE), expected='不重载', actual='重载',
                    log_sha256=sha256(log.read_bytes()).hexdigest(), log_ref=str(log))
    drafts = [b] if draft else drafts
    bundle = dict(run=str(run), owner='main', fixer='dev', finding=finding, boundary='hint:r1:0', evidence=evidence,
                  paths=[b, C], draft_sources={name: '原作者草稿' for name in drafts})
    decision = dict(message='仅补审', paths=[b, C], bundle=bundle)
    looked = send('look', **decision)
    request = looked['request']
    if check_rejections:
        before = path.read_bytes()
        assert send('look', **decision) == looked
        assert path.read_bytes() == before
    send('allow', request=request, paths=[b, C], message='独立支持时准修')
    task = dict(request=request, number=1, reviewer='peer', task_id='readonly', attempt=1)
    send('attempt', **task, deadline=int(time()) + 300)
    if check_rejections:
        assert '在途尝试' in send('attempt', reject=True, **dict(task, number=2, attempt=2))
    result = dict(task, stopped=True, status_ref='已释放', response='支持 B，拒绝 C', outcome='reviewed',
                  opinions={b: dict(decision='necessary', basis=b + ':1'), C: dict(decision='reject', basis='无交互')})
    send('result', **result)
    work = dict(request=request, session='one', work='fix', signature='rollback', adopt={b: '回滚后消费者误重载'},
                adopt_draft={name: '采用原草稿' for name in drafts})
    if check_rejections:
        assert 'rework_stage_budget' in send('reserve', reject=True, **work)
    if yolo:
        base['yolo'] = True
    else:
        budget = send('raise', message='总上限二十', limit=20)['budget']
        assert (budget['used'], budget['limit']) == (16, 20)
    if check_rejections:
        check_reserve_rejections(send, repo, work, drafts, draft)
    assert send('reserve', **work)['request'] == request
    actions = ['open', 'baseline', 'look', 'allow', 'attempt', 'result']
    if not yolo:
        actions.append('raise')
    assert [row['event']['action'] for row in read(path)['events']] == actions + ['reserve']
    return send, base


def repair_receipts(exe, repo, child, b, finding):
    shard = read(child / 'shard-r1.json')
    assert b in shard['paths']
    row = answer(shard)
    for previous in row['previous_findings']:
        previous['evidence'] = b + ':1'
    save(child / 'reports/r1.json', row)
    staged = payload(packet(exe, repo, child, '--stage', 'boundary'))['result']
    assigned = list(shard['assigned_previous_findings'])
    if staged['boundary_required']:
        page = read(child / 'boundary-packet.json')
        assigned.extend(page['assigned_previous_findings'])
        receipt = boundary(page)
        receipt.update(previous_findings=[dict(id=f['id'], state='resolved', evidence=b + ':1')
                                          for f in page['assigned_previous_findings']])
        save(child / 'reports/boundary.json', receipt)
    assert [f['id'] for f in assigned] == [finding]
    return assigned[0]


def reject_damaged_journal(path, *request):
    original = path.read_bytes()
    events = read(path)
    assert events['sha256'] == digest(events['events'])
    events['events'][0]['event']['used'] = 0
    assert events['sha256'] != digest(events['events'])
    save(path, events)
    error = error_of(packet(*request))
    assert error['error'] == 'invalid_review_report' and f'恢复记录损坏 {path}' in error['message']
    assert read(path) == events
    path.write_bytes(original)


def accept_after_restore(exe, repo, run, path, originals):
    pointer = pointer_file(repo, locate(repo)[1])
    chain = chain_file(repo, read(pointer))
    marker = run / 'recheck.json'
    request = (exe, repo, run, '--stage', 'recheck')
    before, recorded = chain.read_bytes(), pointer.read_bytes()
    assert not marker.exists() and read(chain)['links'] == []
    reject_damaged_journal(path, *request)
    assert not marker.exists() and chain.read_bytes() == before and pointer.read_bytes() == recorded
    for receipt, original in originals.items():
        assert (receipt.read_bytes(), receipt.stat().st_mtime_ns) == original

    result = payload(packet(*request))['result']
    child = run / 'repair'
    assert result['valid'] and result['last'] == str(child)
    accepted = read(chain)
    link, = accepted['links']
    assert accepted['links_sha256'] == digest([link])
    assert (link['root'], link['last']) == (str(run), str(child))
    assert read(marker)['index'] == 0 and read(marker)['link_sha256'] == digest(link) == result['link_sha256']
    sealed = {p: p.read_bytes() for p in (path, marker, chain)}
    error = error_of(packet(exe, repo, child, '--stage', 'boundary'))
    assert error['error'] == 'invalid_review_report' and '不得覆盖已验 Recheck 目录' in error['message']
    assert pointer.read_bytes() == recorded and all(p.read_bytes() == raw for p, raw in sealed.items())


@pytest.mark.parametrize('stage,b,ignored,prefix,draft', [
    ('code-review', B, False, False, True), ('code-review', B, True, False, False),
    ('code-review', 'external.py', False, True, False), ('verify', B, False, True, False), ('verify', B, True, False, False),
    ('incremental-integration', B, False, False, False)])
def test_supplement_replay(python_exe, tmp_path, stage, b, ignored, prefix, draft):
    exe = python_exe
    repo, run = root(exe, tmp_path, stage, b, ignored)
    finding = old_receipts(exe, repo, run, b)
    parent = sha(repo)
    originals = {p: (p.read_bytes(), p.stat().st_mtime_ns) for p in (run / 'reports').glob('*.json')}
    if prefix:
        (repo / A).write_text('prefix\n')
        commit(repo)
    if draft:
        (repo / b).write_text('draft')
    send, base = supplement(exe, repo, tmp_path, run, stage, finding, b, draft=draft, check_rejections=True)
    if stage == 'code-review' and not prefix and not draft:
        from support_review import local_request, submit_verdict
        request = local_request(run)
        previous, = read(run / 'adjudications.json')['revisions']
        request.update(previous_sha256=previous['sha256'], basis='独立补审补充失败证据')
        request['adjudications'][0].update(reason='回滚后消费者误重载，本轮必须修', disposition='must_fix')
        verdict = payload(submit_verdict(exe, repo, run, request))['result']
        assert verdict['decision'] == 'changes_requested'
        assert read(run / 'adjudications.json')['revisions'][0] == previous
    (repo / b).write_text('fixed\n')
    git(repo, 'add', b)
    send('check', work='fix')
    commit(repo)
    base['head'] = sha(repo)
    bound = send('bind', work='fix')
    assert send('bind', work='fix') == bound
    child = run / 'repair'
    payload(packet(exe, repo, child, '--against', parent, '--single-incremental'))
    plan = read(child / 'plan.json')['plan']
    assert (plan.get('purpose') == 'verify_recheck') == (stage == 'verify')
    assert plan['recovery']['paths'] == [b]
    assert repair_receipts(exe, repo, child, b, finding)['untouched_path'] == (not prefix)
    assert send('settle', work='fix', result='passed')['budget']['used'] == 16
    send('complete')
    path = journal(repo, base['identity'])
    if stage == 'code-review':
        assert payload(record(exe, repo, run))['result']['recorded']
    elif stage == 'verify':
        accept_after_restore(exe, repo, run, path, originals)
    else:
        assert payload(verify(exe, repo, run))['result']['valid']
        (repo / 'src/extra.py').write_text('additional\n')
        commit(repo)
        consolidate(repo)
        _, opts = integrate(exe, repo, tmp_path)
        payload(packet(exe, repo, child / 'next', *opts))
    for receipt, original in originals.items():
        assert (receipt.read_bytes(), receipt.stat().st_mtime_ns) == original
    if draft:
        error = error_of(packet(exe, repo, child / 'repair', '--against', sha(repo), '--single-incremental'))
        assert error['error'] == 'invalid_review_report' and '已验或已有后继的父轮只读' in error['message']
        log = tmp_path / 'before.log'
        before = log.read_bytes()
        log.write_bytes(b'changed')
        error = error_of(packet(exe, repo, child, '--stage', 'boundary'))
        assert error['error'] == 'invalid_review_report' and f'复现日志缺失或变化 {log}' in error['message']
        log.write_bytes(before)
    if stage != 'verify':
        reject_damaged_journal(path, exe, repo, child, '--stage', 'boundary')


@pytest.mark.parametrize('used,shared', [(15, 9), (7, 23)])
def test_concurrent_last_slot(python_exe, tmp_path, used, shared):
    exe = python_exe
    _, repo, _ = started(exe, tmp_path)
    base = site(exe, repo, tmp_path)
    opened = dict(base, action='open', source_ref='summary', used=used, session='one', session_used=shared,
                  signature='rollback', same_failure=3, sources='摘要及日志')
    with ThreadPoolExecutor(2) as pool:
        sent = list(pool.map(lambda e: recover(exe, repo, tmp_path, e), (opened, dict(opened, source_ref='conflict'))))
    assert sum(r.returncode == 0 for r in sent) == 1
    winner = opened if not sent[0].returncode else dict(opened, source_ref='conflict')
    payload(recover(exe, repo, tmp_path, winner))
    assert recover(exe, repo, tmp_path, dict(winner, used=0)).returncode
    jobs = [dict(base, action='reserve', source_ref=w, work=w, session='one', signature='rollback') for w in ('a', 'b')]
    with ThreadPoolExecutor(2) as pool:
        responses = list(pool.map(lambda e: recover(exe, repo, tmp_path, e), jobs))
    assert sum(r.returncode == 0 for r in responses) == 1
    job = jobs[next(i for i, r in enumerate(responses) if not r.returncode)]
    payload(recover(exe, repo, tmp_path, job))
    settled = dict(base, action='settle', source_ref='failed', work=job['work'], result='failed')
    for _ in range(2):
        result = payload(recover(exe, repo, tmp_path, settled))['result']
        assert result['budget']['used'] == used + 1 and result['sessions']['one'] == shared + 1


@pytest.mark.parametrize('stage', ['code-review', 'verify', 'incremental-integration'])
def test_first_aggregate_direct_parent(python_exe, tmp_path, stage):
    exe = python_exe
    other, repo, _ = started(exe, tmp_path)
    (repo / A).write_text('before\n')
    commit(repo)
    full = tmp_path / 'full'
    payload(packet(exe, repo, full))
    old_receipts(exe, repo, full, B, large=True)
    assert payload(record(exe, repo, full))['result']['recorded']
    run = full / 'next'
    if stage == 'incremental-integration':
        consolidate(repo)
        git(other, 'checkout', '-q', 'develop')
        (other / 'src/new.py').write_text('new\n')
        commit(other)
        _, opts = integrate(exe, repo, tmp_path)
    else:
        left = sha(repo)
        (repo / A).write_text('updated\n')
        commit(repo)
        opts = ('--verify-recheck', '--single-incremental', '--against', left) if stage == 'verify' else ()
    payload(packet(exe, repo, run, *opts))
    old_receipts(exe, repo, run, B)
    page = run / 'reports/boundary-2.json'
    summary = page.with_name('boundary.json')
    assert page.exists() and not summary.exists()
    original = read(page)
    left = sha(repo)
    a = read(run / 'shard-r1.json')['paths'][0]
    child = run / 'repair'
    args = (exe, repo, child, '--against', left, '--single-incremental')
    page.unlink()
    assert packet(*args).returncode and not summary.exists()
    save(page, dict(original, page_index=1))
    assert packet(*args).returncode and not summary.exists()
    save(page, original)
    save(summary, {})
    assert packet(*args).returncode and read(summary) == {}
    summary.unlink()
    adjudicate(exe, repo, run)
    (repo / a).write_text('fix\n')
    commit(repo)
    payload(packet(*args))
    assert summary.exists() and not (run / 'recheck.json').exists() and not (run / 'verification.json').exists()
    stamp = summary.stat().st_mtime_ns
    finish(exe, repo, child)
    assert stamp == summary.stat().st_mtime_ns
    summary.unlink()
    assert packet(exe, repo, child, '--stage', 'boundary').returncode and not summary.exists()


def test_first_supplement_rechecks_parent_after_exclusive_summary(python_exe, tmp_path, monkeypatch):
    from mdf_core.reviewing import record_publish

    repo, full = root(python_exe, tmp_path, 'code-review')
    old_receipts(python_exe, repo, full, B, large=True)
    assert payload(record(python_exe, repo, full))['result']['recorded']
    (repo / A).write_text('updated\n')
    commit(repo)
    run = full / 'next'
    payload(packet(python_exe, repo, run))
    finding = old_receipts(python_exe, repo, run, B)
    assert (run / 'reports/boundary-2.json').exists()
    adjudicate(python_exe, repo, run)
    summary = run / 'reports/boundary.json'
    expected = read(summary)
    summary.unlink()
    log = tmp_path / 'before.log'
    log.write_bytes(b'failure')
    evidence = dict(steps='回滚', expected='不重载', actual='误重载', command='check', log_ref=str(log),
                    log_sha256=sha256(log.read_bytes()).hexdigest())
    bundle = dict(run=str(run), owner='main', fixer='dev', finding=finding, boundary='hint:r1:0', paths=[B], evidence=evidence)
    look = dict(site(python_exe, repo, tmp_path), action='look', source_ref='look', message='只读', paths=[B], bundle=bundle)
    allow = dict(look, action='allow', source_ref='allow', message='准修')
    events = journal(repo, look['identity'])
    write = record_publish._write_summary_exclusive
    winner = []

    def compete(path, value):
        save(path, {'winner': True})
        winner.append(path.stat().st_ino)
        write(path, value)

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, '_write_summary_exclusive', compete)
        assert '拒绝覆盖赢家' in recover(python_exe, repo, tmp_path, look).stderr
    assert not events.exists() and read(summary) == {'winner': True} and winner == [summary.stat().st_ino]
    summary.unlink()

    moved = tmp_path / 'moved.json'
    for event, original in ((look, run / 'reports/r1.json'), (allow, run / 'adjudications.json')):
        def drop(path, value):
            write(path, value)
            original.rename(moved)

        with monkeypatch.context() as patch:
            patch.setattr(record_publish, '_write_summary_exclusive', drop)
            denied = recover(python_exe, repo, tmp_path, event)
        assert denied.returncode and original.name in denied.stderr
        assert not events.exists() and read(summary) == expected
        moved.rename(original)
        summary.unlink()

    request = payload(recover(python_exe, repo, tmp_path, look))['result']['request']
    assert read(summary) == expected and len(read(events)['events']) == 1
    summary.rename(moved)
    denied = recover(python_exe, repo, tmp_path, allow)
    assert denied.returncode and not summary.exists() and len(read(events)['events']) == 1
    moved.rename(summary)
    assert payload(recover(python_exe, repo, tmp_path, allow))['result']['request'] == request


@pytest.mark.parametrize('action', ['look', 'allow', 'repair'])
def test_summary_recheck_reads_each_marker_once_after_write(python_exe, tmp_path, monkeypatch, action):
    from mdf_core.reviewing import rechecks
    from test_review_packets import repair_chain
    from test_review_recheck import recheck
    from .test_review_record_v3 import _make_multipage_layer

    repo, full, last = repair_chain(python_exe, tmp_path, 0)
    assert payload(record(python_exe, repo, full))['result']['recorded']
    markers = []
    for n in range(3):
        left = sha(repo)
        (repo / 'src/file01.py').write_text(f'recheck = {n}\n')
        commit(repo)
        last, _ = recheck(python_exe, repo, left, last)
        markers.append(last / 'recheck.json')
    for n in range(26):
        (repo / f'src/file{n:02}.py').write_text(f'updated = {n}\n')
    commit(repo)
    run = last / 'next'
    payload(packet(python_exe, repo, run))
    summary = _make_multipage_layer(python_exe, repo, run, with_finding=True)
    adjudicate(python_exe, repo, run)
    expected = read(summary)
    summary.unlink()

    if action == 'repair':
        left = sha(repo)
        (repo / 'src/file00.py').write_text('fixed = 2\n')
        commit(repo)
        published = run / 'repair/plan.json'
        args = ('review-packet', '--repo', str(repo), '--output-dir', str(run / 'repair'), '--against', left, '--single-incremental')
    else:
        log = tmp_path / 'before.log'
        log.write_bytes(b'failure')
        evidence = dict(steps='回滚', expected='不重载', actual='误重载', command='check', log_ref=str(log),
                        log_sha256=sha256(log.read_bytes()).hexdigest())
        finding = read(run / 'reports/r1.json')['findings'][0]['id']
        bundle = dict(run=str(run), owner='main', fixer='dev', finding=finding, boundary='hint:r1:0', paths=[B], evidence=evidence)
        event = tmp_path / 'event.json'
        base = site(python_exe, repo, tmp_path)
        save(event, dict(base, action=action, source_ref=action, message='只读' if action == 'look' else '准修', paths=[B], bundle=bundle))
        published = journal(repo, base['identity'])
        args = ('review-recovery', '--repo', str(repo), '--event-file', str(event))

    before, after = set(), []
    original = rechecks.read_recorded_json

    def observe(path, session, **kwargs):
        if path.name == 'recheck.json':
            if summary.exists():
                after.append((session, path))
            else:
                before.add(session)
        return original(path, session, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(rechecks, 'read_recorded_json', observe)
        result = payload(mdf(python_exe, *args))['result']
    assert read(summary) == expected and after
    fresh = after[0][0]
    assert fresh is not None and fresh not in before and not fresh.two_pass
    assert after == [(fresh, marker) for marker in markers]
    stamps = [p.stat().st_mtime_ns for p in (summary, published)]
    assert payload(mdf(python_exe, *args))['result'] == result
    assert [p.stat().st_mtime_ns for p in (summary, published)] == stamps


@pytest.mark.parametrize('scenario', ['prefix', 'revert', 'repeat', 'dirty', 'drift', 'nested'])
def test_window_boundaries(python_exe, tmp_path, scenario):
    exe = python_exe
    stage = 'verify' if scenario == 'repeat' else 'code-review'
    repo, run = root(exe, tmp_path, stage)
    parent = sha(repo)
    finding = old_receipts(exe, repo, run, B)
    if scenario in ('prefix', 'repeat', 'nested'):
        path = B if scenario == 'prefix' else A
        (repo / path).write_text('earlier\n')
        commit(repo)
    if scenario == 'nested':
        run = run / 'repair'
        payload(packet(exe, repo, run, '--against', parent, '--single-incremental'))
        finding = old_receipts(exe, repo, run, B)
        parent = sha(repo)
    if scenario == 'prefix':
        log = tmp_path / 'evidence'
        log.write_bytes(b'failure')
        evidence = dict(steps='回滚', expected='不重载', actual='误重载', command='check', log_ref=str(log),
                        log_sha256=sha256(log.read_bytes()).hexdigest())
        bundle = dict(run=str(run), owner='main', fixer='dev', finding=finding, boundary='hint:r1:0',
                      paths=[B], evidence=evidence)
        e = dict(site(exe, repo, tmp_path), action='look', source_ref='proof', message='只读', paths=[B], bundle=bundle)
        response = recover(exe, repo, tmp_path, e)
        assert response.returncode and B in response.stderr and sha(repo) in response.stderr
        return
    # dirty 在预留时仍是干净的普通 code-review，首次无关写入发生在 bind 前。
    send, base = supplement(exe, repo, tmp_path, run, stage, finding, B, check_rejections=scenario == 'dirty')
    if scenario == 'revert':
        (repo / C).write_text('foreign\n')
        commit(repo)
        bad = sha(repo)
        git(repo, 'revert', '--no-edit', 'HEAD')
    (repo / B).write_text('fixed\n')
    if scenario in ('nested', 'drift'):
        git(repo, 'add', B)
        send('check', work='fix')
        if scenario == 'drift':
            (repo / B).write_text('drifted')
    if scenario == 'repeat':
        (repo / A).write_text('second\n')
        git(repo, 'add', A, B)
        assert 'repeated_path' in send('check', reject=True, work='fix')
    commit(repo)
    base['head'] = sha(repo)
    if scenario == 'dirty':
        (repo / C).write_text('unrelated')
        send('bind', reject=True, work='fix')
        assert (repo / C).read_text() == 'unrelated'
    elif scenario == 'nested':
        send('bind', work='fix')
        child = run / 'repair'
        payload(packet(exe, repo, child, '--against', parent, '--single-incremental'))
        repair_receipts(exe, repo, child, B, finding)
        assert payload(record(exe, repo, run.parent))['result']['recorded']
        (repo / B).write_text('second\n')
        commit(repo)
        assert packet(exe, repo, child, '--against', parent, '--single-incremental').returncode
    else:
        error = send('bind', reject=True, work='fix')
        if scenario == 'drift':
            assert 'check' in error
        elif scenario == 'repeat':
            assert 'repeated_path' in error
        else:
            assert C in error and bad in error


def test_regression_and_supplemental_hint(python_exe, tmp_path):
    """真实未改消费者触发错误，修复只改 B 加回归，补交风险后原边界结果失效。"""
    exe = python_exe
    _, repo, _ = started(exe, tmp_path, seed='def reload_event(committed):\n    return True\n')
    b = 'src/shared.py'
    (repo / A).write_text('from src.shared import reload_event\n\ndef publish(commit):\n    return reload_event(commit)\n')
    commit(repo)
    run = tmp_path / 'full'
    payload(packet(exe, repo, run))
    assert b not in read(run / 'shard-r1.json')['paths']
    finding = old_receipts(exe, repo, run, b)
    parent = sha(repo)
    failed = subprocess.run([exe, '-B', '-c', PROBE], cwd=repo, text=True, capture_output=True)
    assert failed.returncode and 'AssertionError' in failed.stderr
    (tmp_path / 'before.log').write_text(failed.stderr)
    send, base = supplement(exe, repo, tmp_path, run, 'code-review', finding, b)
    test = repo / 'tests/test_rollback.py'
    test.parent.mkdir(exist_ok=True)
    test.write_text('''import unittest
from src.own import publish


class Delivery(unittest.TestCase):
    def test_rollback(self):
        self.assertFalse(publish(False))

    def test_normal(self):
        self.assertTrue(publish(True))
''')

    def check(label):
        cmd = [exe, '-B', '-m', 'unittest', 'discover', '-v', '-s', 'tests', '-p', test.name]
        result = subprocess.run(cmd, cwd=repo, text=True, capture_output=True)
        (tmp_path / f'{label}.log').write_text(result.stderr)
        assert 'test_rollback' in result.stderr and 'test_normal' in result.stderr and 'Ran 2 tests' in result.stderr
        return result

    red = check('red')
    assert red.returncode and 'FAIL: test_rollback' in red.stderr and 'failures=1' in red.stderr
    (repo / b).write_text('def reload_event(committed):\n    return committed\n')
    assert check('green').returncode == 0
    git(repo, 'add', b, str(test))
    send('check', work='fix')
    commit(repo)
    base['head'] = sha(repo)
    send('bind', work='fix')
    child = run / 'repair'
    payload(packet(exe, repo, child, '--single-incremental', '--against', parent))
    assigned = repair_receipts(exe, repo, child, b, finding)
    assert assigned['untouched_path'] and not (child / 'boundary-packet.json').exists()
    path = child / 'reports/r1.json'
    row = read(path)
    assert row['previous_findings'] == [dict(id=finding, state='resolved', evidence=b + ':1')]
    save(path, dict(row, paths=[]))
    assert record(exe, repo, run).returncode
    row['handoff_digest']['boundary_hints'] = [b + ':1']
    save(path, row)
    assert payload(packet(exe, repo, child, '--stage', 'boundary'))['result']['boundary_required']
    assert record(exe, repo, run).returncode
    page = read(child / 'boundary-packet.json')
    assert page['expected_boundary_ids'] == ['hint:r1:0']
    receipt = boundary(page)
    receipt['checks'][0]['evidence'] = b + ':1'
    save(child / 'reports/boundary.json', receipt)
    assert payload(record(exe, repo, run))['result']['recorded']


def test_declared_closing_drafts(python_exe, tmp_path):
    exe = python_exe
    repo, run = root(exe, tmp_path, 'code-review')
    finding = old_receipts(exe, repo, run, B)
    names = [f'changes/unreleased/service-health/{name}.md' for name in ('objectives', 'code-review')]
    for name in names:
        with (repo / name).open('a') as stream:
            stream.write('\n进度备注\n')
    send, base = supplement(exe, repo, tmp_path, run, 'code-review', finding, B, drafts=names, check_rejections=True)
    (repo / B).write_text('fixed\n')
    git(repo, 'add', B, *names)
    send('check', work='fix')
    commit(repo)
    base['head'] = sha(repo)
    send('bind', work='fix')


def test_check_rejects_unapproved_ignored_test_before_commit(python_exe, tmp_path):
    exe = python_exe
    ignored = 'src/test_ign.py'
    repo, run = root(exe, tmp_path, 'verify', 'src/test_*.py', ignored=True)
    approved = 'src/test_consumer.py'
    finding = old_receipts(exe, repo, run, approved)
    send, base = supplement(exe, repo, tmp_path, run, 'verify', finding, approved, check_rejections=True)
    normal = 'src/service_test.py'
    for name in (approved, ignored, normal):
        (repo / name).write_text('test = True\n')
    git(repo, 'add', approved, ignored, normal)
    path = journal(repo, base['identity'])
    before = path.read_bytes()
    check = dict(base, action='check', source_ref='check', work='fix')
    reason = error_of(recover(exe, repo, tmp_path, check))['details']
    assert reason['reason'] == 'ignored' and reason['path'] == ignored
    assert path.read_bytes() == before and sha(repo) == base['head']
    git(repo, 'rm', '--cached', ignored)
    (repo / ignored).rename(tmp_path / 'kept.py')
    send('check', work='fix')
    commit(repo)
    base['head'] = sha(repo)
    send('bind', work='fix')


def test_status_during_finish_lock(python_exe, tmp_path):
    exe = python_exe
    _, repo, _ = started(exe, tmp_path)
    base = site(exe, repo, tmp_path)
    e = dict(base, action='open', source_ref='summary', used=8, session='one', session_used=9,
             signature='rollback', same_failure=3, sources='摘要及日志')
    payload(recover(exe, repo, tmp_path, e))
    path = journal(repo, base['identity'])
    before = path.read_bytes()
    with finish_lock(repo):
        assert site(exe, repo, tmp_path) == base
        change = dict(base, action='raise', limit=20, message='总额二十', source_ref='owner')
        assert error_of(recover(exe, repo, tmp_path, change))['error'] == 'finish_busy'
    assert path.read_bytes() == before


@pytest.mark.parametrize('action', ['check', 'bind'])
def test_plain_work_diagnostic(python_exe, tmp_path, action):
    exe = python_exe
    _, repo, _ = started(exe, tmp_path)
    base = site(exe, repo, tmp_path)
    opened = dict(base, action='open', source_ref='summary', used=7, session='one', session_used=9,
                  signature='rollback', same_failure=3, sources='摘要及日志')
    payload(recover(exe, repo, tmp_path, opened))
    slot = dict(base, action='reserve', work='fix', session='one', signature='rollback', source_ref='slot')
    payload(recover(exe, repo, tmp_path, slot))
    result = recover(exe, repo, tmp_path, dict(base, action=action, work='fix', source_ref=action))
    assert '未绑定补审请求' in error_of(result)['message']
    payload(recover(exe, repo, tmp_path, dict(base, action='settle', work='fix', source_ref='done', result='passed')))


def test_raise_does_not_authorize_unrelated_repair(python_exe, tmp_path):
    exe = python_exe
    repo, run = root(exe, tmp_path, 'code-review')
    old_receipts(exe, repo, run, B)
    base = site(exe, repo, tmp_path)
    opened = dict(base, action='open', source_ref='summary', used=8, session='one', session_used=9,
                  signature='rollback', same_failure=3, sources='摘要及日志')
    payload(recover(exe, repo, tmp_path, opened))
    payload(recover(exe, repo, tmp_path, dict(base, action='raise', source_ref='owner', message='调额', limit=20)))
    (repo / B).write_text('unauthorized\n')
    commit(repo)
    child = run / 'repair'
    payload(packet(exe, repo, child, '--single-incremental', '--against', base['head']))
    repair_receipts(exe, repo, child, B, 'r1-r1-f1')
    message = error_of(record(exe, repo, run))['message']
    assert '缺少对应 finding' in message and B in message and '补审' in message


def test_expired_receipt_replay_preserves_timeout(python_exe, tmp_path):
    exe = python_exe
    repo, run = root(exe, tmp_path, 'code-review')
    finding = old_receipts(exe, repo, run, B)
    base = site(exe, repo, tmp_path)

    def submit(action, **fields):
        return recover(exe, repo, tmp_path, dict(base, action=action, source_ref=action, **fields))

    payload(submit('open', used=7, session='one', session_used=9, signature='rollback', same_failure=3, sources='摘要及日志'))
    evidence = dict(steps='回滚', expected='不重载', actual='误重载', command='check',
                    log_ref='trace:event', log_sha256=sha256(b'failure').hexdigest())
    bundle = dict(run=str(run), owner='main', fixer='dev', finding=finding, boundary='hint:r1:0', paths=[B], evidence=evidence)
    request = payload(submit('look', message='补审', paths=[B], bundle=bundle))['result']['request']
    payload(submit('allow', request=request, message='准修', paths=[B]))
    task = dict(request=request, number=1, reviewer='peer', task_id='readonly', attempt=1)
    with finish_lock(repo):
        transact(repo, dict(base, **task, action='attempt', source_ref='attempt', deadline=10), now=1)
    assert '停写' in error_of(submit('complete'))['message']
    result = dict(task, stopped=True, status_ref='原槽已释放', response='支持 B', outcome='reviewed',
                  opinions={B: dict(decision='necessary', basis=B + ':1')})
    late = payload(submit('result', **result))['result']
    assert late['status'] == 'wait_timeout' and late['deadline'] == 10
    assert 'wait_timeout' in error_of(submit('reserve', work='fix', session='one', signature='rollback',
                                            request=request, adopt={B: '采纳'}))['message']
    assert submit('extend', request=request, message='继续', deadline=int(time()) + 100).returncode
    status = payload(recover(exe, repo, tmp_path))['result']
    assert status['cases'][request]['status'] == 'wait_timeout'
    assert status['cases'][request]['attempts'][0]['opinions'] == result['opinions']
    payload(submit('complete'))
    path = journal(repo, base['identity'])
    before = path.read_bytes()
    assert payload(submit('result', **result))['result'] == late and path.read_bytes() == before


def test_over_limit_binding_and_return_to_normal(python_exe, tmp_path):
    exe = python_exe
    repo, run = root(exe, tmp_path, 'code-review')
    finding = old_receipts(exe, repo, run, B)
    send, base = supplement(exe, repo, tmp_path, run, 'code-review', finding, B, yolo=True, check_rejections=True)
    parent = base['head']
    (repo / B).write_text('fixed\n')
    git(repo, 'add', B)
    base['yolo'] = False
    assert '触及止损' in send('check', work='fix', reject=True)
    base['yolo'] = True
    send('check', work='fix')
    commit(repo)
    base['head'] = sha(repo)
    base['yolo'] = False
    assert '触及止损' in send('bind', work='fix', reject=True)
    base['yolo'] = True
    bound = send('bind', work='fix')
    result = send('settle', work='fix', result='failed')
    assert result['budget']['used'] == 19 and result['budget']['limit'] == 16
    path = journal(repo, base['identity'])
    before = path.read_bytes()
    assert send('bind', work='fix') == bound
    assert send('settle', work='fix', result='failed') == result
    base['yolo'] = False
    assert '同键异内容' in send('bind', work='fix', reject=True)
    status = payload(recover(exe, repo, tmp_path))['result']
    assert status['bindings'][str(run)]['R'] == base['head']
    assert 'rework_stage_budget' in send('reserve', work='next', session='one', signature='rollback', reject=True)
    assert path.read_bytes() == before
    send('raise', limit=20, message='总上限二十')
    child = run / 'repair'
    payload(packet(exe, repo, child, '--against', parent, '--single-incremental'))
    assert read(child / 'plan.json')['plan']['recovery']['R'] == base['head']
    assert read(path)['events'][:-1] == json.loads(before)['events']


def test_missing_mode_is_local_to_dependent_replay(python_exe, tmp_path):
    from mdf_core.lifecycle.manual import STEPS
    exe = python_exe
    primary, repo, _ = started(exe, tmp_path)
    base = site(exe, repo, tmp_path)
    opened = dict(base, action='open', source_ref='summary', used=1, session='one', session_used=1,
                  signature='rollback', same_failure=1, sources='摘要及日志')
    for bad in (None, 0, 1, 'true', 'false'):
        assert 'yolo' in error_of(recover(exe, repo, tmp_path, dict(opened, yolo=bad)))['message']
    assert '缺少 yolo' in error_of(recover(exe, repo, tmp_path, {k: v for k, v in opened.items() if k != 'yolo'}))['message']
    payload(recover(exe, repo, tmp_path, opened))
    path = journal(repo, base['identity'])
    data = read(path)
    row, = data['events']
    del row['event']['yolo']
    row['content'] = digest({k: v for k, v in row['event'].items() if k != 'time'})
    data['sha256'] = digest(data['events'])
    save(path, data)
    original = path.read_bytes()
    slot = dict(base, action='reserve', source_ref='slot', session='one', signature='rollback', work='one')
    for event in (None, opened, slot, dict(slot, yolo=True)):
        message = error_of(recover(exe, repo, tmp_path, event))['message']
        assert str(path) in message and 'events[0]' in message and '缺少 yolo' in message
    # 同一 Git common dir 的另一条完整事件链可正常续办。
    obj = tmp_path / 'manual.md'
    obj.write_text('# 目标\n\n## 步骤\n\n' + ''.join(f"- [{'x' if name == 'start' else ' '}] {name}\n" for name in STEPS))
    other = Path(payload(mdf(exe, 'start', '--repo', str(primary), '--kind', 'feature', '--manual',
                             '--name', 'another', '--objectives-file', str(obj)))['worktree'])
    other_base = site(exe, other, tmp_path)
    for event in (opened, slot, dict(base, action='settle', source_ref='end', work='one', result='passed')):
        payload(recover(exe, other, tmp_path, dict(event, **other_base)))
    assert not payload(recover(exe, other, tmp_path))['result']['active']
    assert path.read_bytes() == original
