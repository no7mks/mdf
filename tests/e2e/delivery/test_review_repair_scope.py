"""新 repair 将直接父轮 finding 自身净变化路径纳入复审，并守住证据与准修边界。"""
import json

from mdf_core.workspace.clear_commits import load
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_hub import hub, ids, report
from support_review import adjudicate, local_request, submit_verdict
from test_incremental_plan import started
from test_review_packets import answer, boundary, read, record, save, stage
from test_review_integration import respond

A = 'scripts/process-tests/distribution.test.mjs'
A2 = 'scripts/process-tests/renamed.test.mjs'
B = 'src/build.py'
C = 'scripts/process-tests/other.test.mjs'
IGNORED = 'src/skip.test.py'
MOVED = 'src/moved.test.py'
IMPL = 'src/impl.py'
OWN = 'src/own.py'
RENAMED = 'src/renamed.py'
BIN = 'scripts/process-tests/payload.bin'
BOTH = A + ':1 ' + B + ':1'


def packet(exe, repo, root, *opts):
    return mdf(exe, 'review-packet', '--repo', str(repo), '--output-dir', str(root), *opts)


def sha(repo):
    return git(repo, 'rev-parse', 'HEAD').stdout.strip()


def write(repo, path, text):
    target = repo / path
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(text)


def stamp(root):
    return {p.relative_to(root).as_posix(): (p.read_bytes(), p.stat().st_mtime_ns)
            for p in root.rglob('*') if p.is_file()}


def finding(fid, path, line=1, evidence=None):
    return dict(id=fid, priority=1, path=path, line=line, trigger='断言失败', impact='漏测',
                evidence=evidence or f'{path}:{line}')


def assigned_item(run, fid):
    plan = read(run / 'plan.json')['plan']
    for items in plan['assigned_previous_findings'].values():
        for item in items:
            if item['id'] == fid:
                return item
    raise AssertionError(fid)


def seed(repo, *, ignored=False):
    write(repo, B, 'value = 1\nkeep\n')
    write(repo, A, 'assert(false)\nkeep\n')
    write(repo, C, 'other = 1\nkeep\n')
    write(repo, OWN, 'own = 1\n')
    if ignored:
        modules = repo / '.mdf/modules.yaml'
        modules.write_text(modules.read_text().replace(
            'ignore: []', f'ignore:\n      - pattern: {IGNORED}\n        reason: 生成文件'))
        write(repo, IGNORED, 'skip = 1\nkeep\n')
    commit(repo)


def first_round(exe, repo, run, items, *, origin='r1'):
    payload(packet(exe, repo, run))
    row = answer(read(run / 'shard-r1.json'))
    if origin == 'r1':
        row['findings'] = items
        save(run / 'reports/r1.json', row)
        if payload(stage(exe, repo, run))['result']['boundary_required']:
            save(run / 'reports/boundary.json', boundary(read(run / 'boundary-packet.json')))
    else:
        row['handoff_digest']['boundary_hints'] = [items[0]['path'] + ':1']
        save(run / 'reports/r1.json', row)
        assert payload(stage(exe, repo, run))['result']['boundary_required']
        page = boundary(read(run / 'boundary-packet.json'))
        page['findings'] = items
        save(run / 'reports/boundary.json', page)
    adjudicate(exe, repo, run)
    return sha(repo)


def repair_receipts(exe, repo, repair, fid, evidence, *, state='resolved'):
    packet_row = read(repair / 'shard-r1.json')
    row = answer(packet_row)
    target = next((item for item in packet_row['assigned_previous_findings'] if item['id'] == fid), None)
    if target:
        row['previous_findings'] = [dict(id=fid, state=state, evidence=evidence)]
        if state in ('reopened', 'deferred'):
            row['findings'] = [finding(fid, target['path'], target.get('line', 1))]
            row['findings'][0]['priority'] = target['priority']
    save(repair / 'reports/r1.json', row)
    staged = stage(exe, repo, repair)
    if staged.returncode:
        return staged
    result = payload(staged)['result']
    if result['boundary_required']:
        page = read(repair / 'boundary-packet.json')
        receipt = respond(page) if page.get('expected_boundary_ids') else boundary(page)
        previous = []
        for item in page['assigned_previous_findings']:
            previous.append(dict(id=item['id'], state=state if item['id'] == fid else 'resolved',
                                 evidence=evidence if item['id'] == fid else item.get('current_path', item['path']) + ':1'))
            if item['id'] == fid and state in ('reopened', 'deferred'):
                receipt['findings'] = [finding(fid, item['path'], item.get('line', 1))]
                receipt['findings'][0]['priority'] = item['priority']
        receipt['previous_findings'] = previous
        save(repair / 'reports/boundary.json', receipt)
    return staged


def close_ok(exe, repo, run, repair, fid, evidence):
    staged = repair_receipts(exe, repo, repair, fid, evidence)
    assert staged.returncode == 0, staged.stderr
    adjudicate(exe, repo, repair)
    (repo / 'changes/unreleased/service-health/code-review.md').write_text('# 终稿\n')
    commit(repo)
    return record(exe, repo, run)


def test_ac1_changed_finding_path_closes_via_2b_2a_and_hub(python_exe, tmp_path, monkeypatch):
    _, repo, _ = started(python_exe, tmp_path / 'b')
    seed(repo)
    run = tmp_path / 'b-run'
    parent = first_round(python_exe, repo, run, [finding('r1-boundary-f1', A, evidence=BOTH)], origin='boundary')
    write(repo, B, 'value = 2\nkeep\n')
    write(repo, A, 'assert(true)\nkeep\n')
    commit(repo)
    repair = run / 'repair'
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    plan = read(repair / 'plan.json')['plan']
    paths = plan['slots'][0]['paths']
    assert A in paths and B in paths and C not in paths
    assert plan['contract_changes'] == [] and 'recovery' not in plan
    measured = {row['path'] for row in read(repair / 'shard-r1.json')['measurement']['files']}
    assert {A, B} <= measured
    item = assigned_item(repair, 'r1-boundary-f1')
    assert item['untouched_path'] is False
    assert payload(close_ok(python_exe, repo, run, repair, 'r1-boundary-f1', A + ':1'))['result']['recorded']
    assert load(repo, 'code_review') == sha(repo)

    _, repo, _ = started(python_exe, tmp_path / 'a')
    seed(repo)
    run = tmp_path / 'a-run'
    parent = first_round(python_exe, repo, run, [finding('r1-r1-f1', A, evidence=BOTH),
                                                finding('r1-r1-f2', A, evidence=BOTH)])
    write(repo, B, 'value = 2\nkeep\n')
    write(repo, A, 'assert(true)\nkeep\n')
    commit(repo)
    repair = run / 'repair'
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    assert assigned_item(repair, 'r1-r1-f1')['untouched_path'] is False
    assert assigned_item(repair, 'r1-r1-f2')['untouched_path'] is False
    repair_receipts(python_exe, repo, repair, 'r1-r1-f1', A + ':1')
    row = read(repair / 'reports/r1.json')
    row['previous_findings'] = [dict(id='r1-r1-f1', state='resolved', evidence=A + ':1'),
                                dict(id='r1-r1-f2', state='reopened', evidence=A + ':1')]
    row['findings'] = [finding('r1-r1-f2', A)]
    save(repair / 'reports/r1.json', row)
    payload(stage(python_exe, repo, repair))
    adjudicate(python_exe, repo, repair)
    blocked = record(python_exe, repo, run)
    assert blocked.returncode and not load(repo, 'code_review')

    _, repo, _ = started(python_exe, tmp_path / 'hub')
    seed(repo)
    run = tmp_path / 'hub-run'
    parent = first_round(python_exe, repo, run, [finding('r1-boundary-f1', A, evidence=BOTH)], origin='boundary')
    write(repo, B, 'value = 2\nkeep\n')
    write(repo, A, 'assert(true)\nkeep\n')
    commit(repo)
    repair = run / 'repair'
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    saved = read(repair / 'plan.json')
    dispatch = tmp_path / 'hub-dispatch.json'
    save(dispatch, dict(delivery_slug='service-health', round='repair', instructions='复审', run_dir=str(repair),
                        single_incremental=True, **{k: saved[k] for k in ('left', 'head', 'snapshot_digest', 'plan_sha256')}))
    task = hub(repo, 'dispatch', '--kind', 'code-review', '--slot', 'reviewer-1', '--external', 'all',
               '--payload-file', dispatch)['task']
    body = hub(repo, 'claim', '--worker-id', 'rev', '--role', 'reviewer', '--isolated')['shared']['payload']['packet']
    row = answer(body)
    save(repair / 'reports/r1.json', row)
    payload(report(repo, dict(task, worker_id='rev'), monkeypatch, body=json.dumps(row)))
    hub(repo, 'wait', '--task', task['task_id'], '--timeout', '60')
    hub(repo, 'release', *ids(task))
    assert payload(stage(python_exe, repo, repair))['result']['boundary_required']
    task = hub(repo, 'dispatch', '--kind', 'code-review-boundary', '--slot', 'reviewer-2', '--external', 'all',
               '--payload-file', dispatch)['task']
    body = hub(repo, 'claim', '--worker-id', 'bnd', '--role', 'reviewer', '--isolated')['shared']['payload']['packet']
    receipt = respond(body)
    receipt['previous_findings'] = [dict(id='r1-boundary-f1', state='resolved', evidence=A + ':1')]
    payload(report(repo, dict(task, worker_id='bnd'), monkeypatch, body=json.dumps(receipt)))
    waited = hub(repo, 'wait', '--task', task['task_id'], '--timeout', '60')
    save(repair / 'reports/boundary.json', waited['results'][task['task_id']])
    hub(repo, 'release', *ids(task))
    adjudicate(python_exe, repo, repair)
    (repo / 'changes/unreleased/service-health/code-review.md').write_text('# 终稿\n')
    commit(repo)
    assert payload(record(python_exe, repo, run))['result']['recorded']


def test_ac2_unmodified_or_reverted_path_still_rejects(python_exe, tmp_path):
    for label, mutate in (('plain', False), ('revert', True)):
        _, repo, _ = started(python_exe, tmp_path / label)
        seed(repo)
        run = tmp_path / f'{label}-run'
        parent = first_round(python_exe, repo, run, [finding('r1-r1-f1', A, evidence=BOTH)])
        write(repo, B, 'value = 2\nkeep\n')
        if mutate:
            write(repo, A, 'assert(true)\nkeep\n')
            commit(repo)
            write(repo, A, 'assert(false)\nkeep\n')
        commit(repo)
        repair = run / 'repair'
        payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
        plan = read(repair / 'plan.json')['plan']
        assert A not in plan['slots'][0]['paths']
        assert assigned_item(repair, 'r1-r1-f1')['untouched_path'] is True
        repair_receipts(python_exe, repo, repair, 'r1-r1-f1', A + ':1')
        failed = record(python_exe, repo, run)
        assert failed.returncode and 'untouched_path' in failed.stderr
        assert repair_receipts(python_exe, repo, repair, 'r1-r1-f1', B + ':1').returncode == 0
        adjudicate(python_exe, repo, repair)
        (repo / 'changes/unreleased/service-health/code-review.md').write_text('# 终稿\n')
        commit(repo)
        assert payload(record(python_exe, repo, run))['result']['recorded']


def test_ac3_owner_gate_changed_lines_and_close_exits(python_exe, tmp_path):
    _, repo, _ = started(python_exe, tmp_path / 'gate')
    seed(repo)
    run = tmp_path / 'gate-run'
    parent = first_round(python_exe, repo, run, [finding('r1-r1-f1', A, evidence=BOTH)])
    write(repo, B, 'value = 2\nkeep\n')
    write(repo, A, 'assert(false)\nchanged\n')
    write(repo, C, 'other = 2\nkeep\n')
    commit(repo)
    repair = run / 'repair'
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    assert assigned_item(repair, 'r1-r1-f1')['untouched_path'] is False
    assert C not in read(repair / 'plan.json')['plan']['slots'][0]['paths']
    for evidence in (C + ':2', A + ':1', A + ':999', B + ':999'):
        failed = repair_receipts(python_exe, repo, repair, 'r1-r1-f1', evidence)
        if not failed.returncode:
            failed = record(python_exe, repo, run)
        assert failed.returncode and 'invalid_review_report' in failed.stderr
        assert not load(repo, 'code_review')
    assert repair_receipts(python_exe, repo, repair, 'r1-r1-f1', B + ':1').returncode == 0
    assert load(repo, 'code_review') is None
    reason = 'B:1 与原 finding 无因果关系，resolved 打回'
    request = local_request(repair)
    request['basis'] = reason
    submitted = submit_verdict(python_exe, repo, repair, request)
    assert submitted.returncode == 0, submitted.stderr
    saved = read(repair / 'adjudications.json')['revisions'][-1]['request']
    assert saved['basis'] == reason
    assert load(repo, 'code_review') is None
    repair_receipts(python_exe, repo, repair, 'r1-r1-f1', B + ':1', state='reopened')
    request = local_request(repair)
    request.update(previous_sha256=read(repair / 'adjudications.json')['revisions'][-1]['sha256'],
                   basis='问题仍在，按原 ID 改报 reopened')
    request['adjudications'][0]['reason'] = '问题仍在，按原 ID 改报 reopened'
    verdict = payload(submit_verdict(python_exe, repo, repair, request))['result']
    assert verdict['decision'] == 'changes_requested'
    assert record(python_exe, repo, run).returncode
    assert load(repo, 'code_review') is None

    _, repo, _ = started(python_exe, tmp_path / 'delete')
    seed(repo)
    run = tmp_path / 'delete-run'
    parent = first_round(python_exe, repo, run, [finding('r1-r1-f1', A, evidence=BOTH)])
    (repo / A).unlink()
    write(repo, B, 'value = 2\nkeep\n')
    commit(repo)
    repair = run / 'repair'
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    assert payload(close_ok(python_exe, repo, run, repair, 'r1-r1-f1', A + ':1'))['result']['recorded']

    _, repo, _ = started(python_exe, tmp_path / 'rename')
    seed(repo)
    run = tmp_path / 'rename-run'
    parent = first_round(python_exe, repo, run, [finding('r1-r1-f1', A, evidence=BOTH)])
    (repo / A).rename(repo / A2)
    write(repo, B, 'value = 2\nkeep\n')
    commit(repo)
    repair = run / 'repair'
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    paths = read(repair / 'plan.json')['plan']['slots'][0]['paths']
    assert A in paths and A2 not in paths
    assert repair_receipts(python_exe, repo, repair, 'r1-r1-f1', A + ':1').returncode == 0
    repair_receipts(python_exe, repo, repair, 'r1-r1-f1', A + ':1', state='reopened')
    adjudicate(python_exe, repo, repair)
    assert record(python_exe, repo, run).returncode

    _, repo, _ = started(python_exe, tmp_path / 'move')
    seed(repo)
    run = tmp_path / 'move-run'
    parent = first_round(python_exe, repo, run, [finding('r1-r1-f1', A, evidence=BOTH)])
    (repo / A).rename(repo / MOVED)
    write(repo, B, 'value = 2\nkeep\n')
    commit(repo)
    repair = run / 'repair'
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    plan = read(repair / 'plan.json')['plan']
    assert plan['exact_moves'].get(A) == MOVED
    assert repair_receipts(python_exe, repo, repair, 'r1-r1-f1', A + ':1').returncode == 0
    assert repair_receipts(python_exe, repo, repair, 'r1-r1-f1', MOVED + ':1').returncode == 0

    _, repo, _ = started(python_exe, tmp_path / 'binary')
    seed(repo)
    (repo / BIN).write_bytes(b'\xff\xfe\x00v1')
    commit(repo)
    run = tmp_path / 'binary-run'
    parent = first_round(python_exe, repo, run, [finding('r1-r1-f1', BIN, evidence=BIN + ':1 ' + B + ':1')])
    (repo / BIN).write_bytes(b'\xff\xfe\x00v2')
    write(repo, B, 'value = 2\nkeep\n')
    commit(repo)
    repair = run / 'repair'
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    assert BIN in read(repair / 'plan.json')['plan']['slots'][0]['paths']
    for evidence in (BIN + ':999', B + ':999', B + ':2'):
        failed = repair_receipts(python_exe, repo, repair, 'r1-r1-f1', evidence)
        if not failed.returncode:
            failed = record(python_exe, repo, run)
        assert failed.returncode and 'invalid_review_report' in failed.stderr
        assert not load(repo, 'code_review')
    assert payload(close_ok(python_exe, repo, run, repair, 'r1-r1-f1', B + ':1'))['result']['recorded']


def test_ac4_scope_and_permission_isolation(python_exe, tmp_path):
    _, repo, _ = started(python_exe, tmp_path / 'c')
    seed(repo)
    run = tmp_path / 'c-run'
    parent = first_round(python_exe, repo, run, [finding('r1-r1-f1', A, evidence=BOTH)])
    write(repo, B, 'value = 2\nkeep\n')
    write(repo, A, 'assert(true)\nkeep\n')
    write(repo, C, 'other = 2\nkeep\n')
    commit(repo)
    repair = run / 'repair'
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    assert C not in read(repair / 'plan.json')['plan']['slots'][0]['paths']
    failed = repair_receipts(python_exe, repo, repair, 'r1-r1-f1', C + ':2')
    if not failed.returncode:
        failed = record(python_exe, repo, run)
    assert failed.returncode

    _, repo, _ = started(python_exe, tmp_path / 'ign')
    seed(repo, ignored=True)
    run = tmp_path / 'ign-run'
    parent = first_round(python_exe, repo, run, [finding('r1-r1-f1', IGNORED, evidence=IGNORED + ':1 ' + B + ':1')])
    write(repo, B, 'value = 2\nkeep\n')
    write(repo, IGNORED, 'skip = 2\nkeep\n')
    commit(repo)
    repair = run / 'repair'
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    assert IGNORED not in read(repair / 'plan.json')['plan']['slots'][0]['paths']
    assert assigned_item(repair, 'r1-r1-f1')['untouched_path'] is True

    _, repo, _ = started(python_exe, tmp_path / 'perm')
    seed(repo)
    run = tmp_path / 'perm-run'
    parent = first_round(python_exe, repo, run, [finding('r1-r1-f1', A)])
    (repo / A).rename(repo / IMPL)
    commit(repo)
    repair = run / 'repair'
    dispatched = packet(python_exe, repo, repair, '--against', parent, '--single-incremental')
    if dispatched.returncode == 0:
        plan = read(repair / 'plan.json')['plan']
        assert plan['exact_moves'].get(A) == IMPL
        assert plan.get('permission_moves', {}).get(A) != IMPL
        repair_receipts(python_exe, repo, repair, 'r1-r1-f1', IMPL + ':1')
        failed = record(python_exe, repo, run)
        assert failed.returncode and ('无关改动' in failed.stderr or '缺少对应 finding' in failed.stderr
                                      or 'invalid_review_report' in failed.stderr)
    else:
        assert '无关改动' in dispatched.stderr or '缺少对应 finding' in dispatched.stderr

    _, repo, _ = started(python_exe, tmp_path / 'okmove')
    seed(repo)
    run = tmp_path / 'ok-run'
    parent = first_round(python_exe, repo, run, [finding('r1-r1-f1', OWN), finding('r1-r1-f2', A)])
    (repo / OWN).rename(repo / RENAMED)
    write(repo, A, 'assert(true)\nkeep\n')
    commit(repo)
    repair = run / 'repair'
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    plan = read(repair / 'plan.json')['plan']
    assert plan['permission_moves'].get(OWN) == RENAMED
    repair_receipts(python_exe, repo, repair, 'r1-r1-f1', RENAMED + ':1')
    row = read(repair / 'reports/r1.json')
    row['previous_findings'] = [dict(id='r1-r1-f1', state='resolved', evidence=RENAMED + ':1'),
                                dict(id='r1-r1-f2', state='resolved', evidence=A + ':1')]
    save(repair / 'reports/r1.json', row)
    payload(stage(python_exe, repo, repair))
    if (repair / 'boundary-packet.json').exists() or payload(stage(python_exe, repo, repair))['result']['boundary_required']:
        page = read(repair / 'boundary-packet.json')
        receipt = respond(page) if page.get('expected_boundary_ids') else boundary(page)
        receipt['previous_findings'] = [dict(id=item['id'], state='resolved',
                                             evidence=(RENAMED if item['id'] == 'r1-r1-f1' else A) + ':1')
                                        for item in page['assigned_previous_findings']]
        save(repair / 'reports/boundary.json', receipt)
    adjudicate(python_exe, repo, repair)
    (repo / 'changes/unreleased/service-health/code-review.md').write_text('# 终稿\n')
    commit(repo)
    assert payload(record(python_exe, repo, run))['result']['recorded']


def test_ac5_frozen_history_and_legacy_narrow_repair_exit(python_exe, tmp_path, monkeypatch):
    _, repo, _ = started(python_exe, tmp_path / 'hist')
    seed(repo)
    run = tmp_path / 'hist-run'
    parent = first_round(python_exe, repo, run, [finding('r1-r1-f1', B)])
    write(repo, B, 'value = 2\nkeep\n')
    commit(repo)
    repair = run / 'repair'
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    assert 'permission_moves' not in read(repair / 'plan.json')['plan']
    assert repair_receipts(python_exe, repo, repair, 'r1-r1-f1', B + ':1').returncode == 0
    before = stamp(repair)
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    payload(stage(python_exe, repo, repair))
    assert stamp(repair) == before
    adjudicate(python_exe, repo, repair)
    (repo / 'changes/unreleased/service-health/code-review.md').write_text('# 终稿\n')
    commit(repo)
    frozen = stamp(repair)
    assert payload(record(python_exe, repo, run))['result']['recorded']
    assert stamp(repair) == frozen

    _, repo, _ = started(python_exe, tmp_path / 'legacy')
    seed(repo)
    run = tmp_path / 'legacy-run'
    parent = first_round(python_exe, repo, run, [finding('r1-r1-f1', A, evidence=BOTH)])
    write(repo, B, 'value = 2\nkeep\n')
    write(repo, A, 'assert(true)\nkeep\n')
    commit(repo)
    repair = run / 'repair'
    from mdf_core.cli import build_parser
    from mdf_core.reviewing import local_context
    original = local_context.local

    def narrow(*args, **kwargs):
        kwargs['repair'] = False
        return original(*args, **kwargs)

    monkeypatch.setattr(local_context, 'local', narrow)
    args = build_parser().parse_args(['review-packet', '--repo', str(repo), '--output-dir', str(repair),
                                      '--against', parent, '--single-incremental'])
    args.func(args)
    monkeypatch.setattr(local_context, 'local', original)
    assert A not in read(repair / 'plan.json')['plan']['slots'][0]['paths']
    before = stamp(repair)
    retry = packet(python_exe, repo, repair, '--against', parent, '--single-incremental')
    assert retry.returncode and ('漂移' in retry.stderr or '不匹配' in retry.stderr or '输入不同' in retry.stderr)
    assert stamp(repair) == before
    archive = tmp_path / 'legacy-archive'
    repair.rename(archive)
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    assert A in read(repair / 'plan.json')['plan']['slots'][0]['paths']
    assert payload(close_ok(python_exe, repo, run, repair, 'r1-r1-f1', A + ':1'))['result']['recorded']
    assert stamp(archive) == before
