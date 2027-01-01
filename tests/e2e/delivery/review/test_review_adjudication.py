"""本地逐层裁定、跨轮延后及并发订正。"""
from copy import deepcopy

import pytest

from mdf_core.workspace.clear_commits import load
from mdf_test_support import payload
from support_delivery import commit
from support_review import adjudicate, local_request, submit_verdict
from test_incremental_plan import started
from test_review_integration import prepare, incoming, integrate, respond
from test_review_recheck import answer, packet, read, record, reviewed, save, sha


def finding(key, level, path):
    return dict(id=key, priority=level, path=path, line=1, trigger='合法值为零' if level == 1 else '复制默认标签',
                impact='拒绝合法输入' if level == 1 else '局部维护成本', evidence=path + ':1')


def first(exe, repo, run, path, origin, level):
    p = read(run / 'shard-r1.json')
    number = p['round_number']
    a = finding(f'r{number}-r1-f1', 1, path)
    b = finding(f'r{number}-{origin}-f{2 if origin == "r1" else 1}', level, path)
    row = answer(p)
    row['findings'] = [a, b] if origin == 'r1' else [a]
    row['handoff_digest']['boundary_hints'] = [path + ':1 标签']
    save(run / 'reports/r1.json', row)
    payload(packet(exe, repo, run, '--stage', 'boundary'))
    page = respond(read(run / 'boundary-packet.json'))
    if origin == 'boundary':
        page['findings'] = [b]
    save(run / 'reports/boundary.json', page)
    return b


def follow(exe, repo, fix, b):
    def reply(p, row):
        row['previous_findings'] = []
        for old in p['assigned_previous_findings']:
            still = old['id'] == b['id']
            row['previous_findings'].append(dict(id=old['id'], state='deferred' if still else 'resolved',
                                                 evidence=b['path'] + ':1 ' + ('局部重复，调用方不变' if still else '改为含零')))
            if still:
                assert p['parent_adjudications'][b['id']]['impact_priority'] == b['priority']
                assert old['priority'] == b['priority']
                row['findings'] = [b]
        save(fix / 'reports' / (row['id'] + '.json'), row)

    p = read(fix / 'shard-r1.json')
    reply(p, answer(p))
    if payload(packet(exe, repo, fix, '--stage', 'boundary'))['result']['boundary_required']:
        p = read(fix / 'boundary-packet.json')
        reply(p, respond(p))
    assert adjudicate(exe, repo, fix)['decision'] == 'pass'
    revision = read(fix / 'adjudications.json')['revisions'][-1]
    item, = revision['request']['adjudications']
    assert item['id'] == b['id'] and item['processing_priority'] == min(b['priority'] + 1, 3)


@pytest.mark.parametrize('mode,origin,level', [('record', 'r1', 2), ('record', 'boundary', 3), ('recheck', 'r1', 3), ('verify', 'boundary', 2)])
def test_defer_after_fix(python_exe, tmp_path, mode, origin, level):
    exe = python_exe
    path = 'src/own.py'
    if mode == 'verify':
        other, repo, full = prepare(exe, tmp_path, 0)
        incoming(other, 1, 0)
        _, opts = integrate(exe, repo, tmp_path)
        run = full / 'next'
        path = 'src/new0.py'
    else:
        if mode == 'record':
            _, repo, _ = started(exe, tmp_path)
            run = tmp_path / 'first'
            opts = ()
        else:
            repo, _, full = reviewed(exe, tmp_path)
            run = full / 'next'
            opts = ('--verify-recheck', '--single-incremental', '--against', sha(repo))
        (repo / path).write_text('valid = value > 0; label = "x"; other = "x"\n')
        commit(repo)
    payload(packet(exe, repo, run, *opts))
    b = first(exe, repo, run, path, origin, level)
    assert adjudicate(exe, repo, run)['decision'] == 'changes_requested'
    left = sha(repo)
    (repo / path).write_text('valid = value >= 0; label = "x"; other = "x"\n')
    commit(repo)
    fix = run / 'repair'
    payload(packet(exe, repo, fix, '--single-incremental', '--against', left))
    follow(exe, repo, fix, b)
    before = load(repo, 'code_review')
    if mode == 'record':
        assert payload(record(exe, repo, run))['result']['recorded']
        assert load(repo, 'code_review') == sha(repo)
        third = fix / 'next'
        payload(packet(exe, repo, third))
        follow(exe, repo, third, b)
        assert payload(record(exe, repo, third))['result']['recorded']
    else:
        assert payload(packet(exe, repo, run, '--stage', mode))['result']['valid']
        assert before == load(repo, 'code_review')


def test_revision_cas_and_replay(python_exe, tmp_path):
    exe = python_exe
    _, repo, _ = started(exe, tmp_path)
    path = 'src/own.py'
    (repo / path).write_text('value = 1\n')
    commit(repo)
    run = tmp_path / 'first'
    payload(packet(exe, repo, run))
    first(exe, repo, run, path, 'r1', 2)
    request = local_request(run)
    file = run / 'adjudications.json'

    def send(body):
        return submit_verdict(exe, repo, run, body)

    def unchanged(body, expected):
        before = file.read_bytes(), file.stat().st_mtime_ns
        assert payload(send(body))['result'] == expected
        assert before == (file.read_bytes(), file.stat().st_mtime_ns)

    assert record(exe, repo, run).returncode and not file.exists()
    result = payload(send(request))['result']
    assert result['decision'] == 'changes_requested' and record(exe, repo, run).returncode
    unchanged(request, result)
    corrected = deepcopy(request)
    corrected.update(previous_sha256=result['sha256'])
    corrected['adjudications'][0].update(impact_priority=2, disposition='follow_up', impact_basis='调用方有回退，只有诊断缺失')
    assert send(corrected).returncode
    corrected['basis'] = '新证据 src/own.py:1 回退'
    second = payload(send(corrected))['result']
    assert second['decision'] == 'pass'
    unchanged(request, result)
    assert send(dict(corrected, basis='并发变更')).returncode
    assert len(read(file)['revisions']) == 2
    assert payload(record(exe, repo, run))['result']['recorded']
    unchanged(corrected, second)
    assert send(dict(request, basis='封存后', previous_sha256=second['sha256'])).returncode
    changed = read(file)
    changed['revisions'][0]['request']['basis'] = '篡改'
    save(file, changed)
    assert packet(exe, repo, run / 'next').returncode


def retain(exe, repo, run, item, state, evidence):
    def reply(packet_row, row):
        row['previous_findings'] = []
        for old in packet_row['assigned_previous_findings']:
            still = old['id'] == item['id']
            row['previous_findings'].append(dict(id=old['id'], state=state if still else 'resolved',
                                                 evidence=evidence if still else old['path'] + ':1 已关闭'))
            if still:
                row['findings'] = [item]
        save(run / 'reports' / (row['id'] + '.json'), row)

    shard = read(run / 'shard-r1.json')
    reply(shard, answer(shard))
    if payload(packet(exe, repo, run, '--stage', 'boundary'))['result']['boundary_required']:
        page = read(run / 'boundary-packet.json')
        reply(page, respond(page))


def test_reopened_p2_follow_up_then_next_round_can_defer(python_exe, tmp_path):
    exe = python_exe
    _, repo, _ = started(exe, tmp_path)
    path = 'src/own.py'
    (repo / path).write_text('valid = value > 0; label = "x"; other = "x"\n')
    commit(repo)
    run = tmp_path / 'first'
    payload(packet(exe, repo, run))
    item = first(exe, repo, run, path, 'r1', 2)
    assert adjudicate(exe, repo, run)['decision'] == 'changes_requested'
    left = sha(repo)
    (repo / path).write_text('valid = value >= 0; label = "x"; other = "x"\n')
    commit(repo)
    repair = run / 'repair'
    payload(packet(exe, repo, repair, '--single-incremental', '--against', left))
    follow(exe, repo, repair, item)
    assert payload(record(exe, repo, run))['result']['recorded']
    (repo / path).write_text('valid = value >= 0; label = "x"; other = "x"\n# ADR 待补\n')
    commit(repo)
    nxt = repair / 'next'
    payload(packet(exe, repo, nxt))
    retain(exe, repo, nxt, item, 'reopened', path + ':1 文档未写生效边界，调用未扩大')
    assert adjudicate(exe, repo, nxt)['decision'] == 'pass'
    saved = read(nxt / 'adjudications.json')['revisions'][-1]['request']['adjudications']
    kept, = [row for row in saved if row['id'] == item['id']]
    assert kept['disposition'] == 'follow_up' and kept['reason'] and kept['evidence']
    assert payload(record(exe, repo, nxt))['result']['recorded']
    later = nxt / 'next'
    payload(packet(exe, repo, later))
    retain(exe, repo, later, item, 'deferred', path + ':1 调用未扩大，继续延期')
    assert adjudicate(exe, repo, later)['decision'] == 'pass'
    assert payload(record(exe, repo, later))['result']['recorded']
