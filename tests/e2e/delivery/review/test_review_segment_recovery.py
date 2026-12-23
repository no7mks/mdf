"""连续修复的授权、延伸与中断恢复。"""
from pathlib import Path

import pytest

from mdf_test_support import mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from test_incremental_plan import lib_module, started
from test_review_recheck import answer, boundary, finish, packet, read, reviewed, save, sha
from .test_review_segments import advance, complete_root, dispatch


@pytest.mark.parametrize('late', [True, False])
def test_repair_move_never_authorizes_earlier_write(python_exe, tmp_path, late):
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    root, left = full / 'next', sha(repo)
    a, b = repo / 'src/own.py', repo / 'src/unrelated.py'
    a.write_text('broken\n')
    commit(repo)
    dispatch(exe, repo, root, left)
    finish(exe, repo, root, finding=True)
    parent = sha(repo)
    if late:
        b.write_text('unrelated\n')
    else:
        a.rename(b)
        b.chmod(0o755)
    commit(repo)
    first = sha(repo)
    if late:
        a.replace(b)
    else:
        b.write_text('fixed\n')
    commit(repo)
    child = root / 'repair'
    sent = packet(exe, repo, child, '--single-incremental', '--against', parent)
    if late:
        assert sent.returncode and first in error_of(sent)['message'] and not child.exists()
        return
    folder = Path(payload(sent)['result']['recheck']['run_dir'])
    assert read(folder / 'plan.json')['plan']['exact_moves'] == {'src/own.py': 'src/unrelated.py'}
    finish(exe, repo, folder)
    finish(exe, repo, Path(advance(exe, repo, child)['run_dir']))
    assert advance(exe, repo, child)['action'] == 'accept'
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['valid']


@pytest.mark.parametrize('temporary', [True, False])
def test_contract_consumer_removed_uses_window_trees(python_exe, tmp_path, temporary):
    exe = python_exe
    _, repo, _ = started(exe, tmp_path, extra_module=lib_module('default'))
    modules = repo / '.mdf/modules.yaml'
    modules.write_text(modules.read_text().replace('    ignore: []', '    contracts: ["src/api.py"]\n    ignore: []', 1))
    (repo / 'lib').mkdir(exist_ok=True)
    (repo / 'lib/use.py').write_text('old\n')
    consumer = repo / 'lib/temp.py'
    if not temporary:
        consumer.write_text('existed\n')
    (repo / 'src/api.py').write_text('old\n')
    commit(repo)
    root = complete_root(exe, repo, tmp_path)
    left = sha(repo)
    (repo / 'src/api.py').write_text('new\n')
    consumer.write_text('temporary\n')
    commit(repo)
    consumer.unlink()
    commit(repo)
    finish(exe, repo, Path(dispatch(exe, repo, root, left)['recheck']['run_dir']))
    second = Path(advance(exe, repo, root)['run_dir'])
    save(second / 'reports/r1.json', answer(read(second / 'shard-r1.json')))
    assert payload(packet(exe, repo, second, '--stage', 'boundary'))['result']['boundary_required']
    page = read(second / 'boundary-packet.json')
    edge, = page['boundaries']
    anchor, = [a for a in edge['cumulative']['anchors'] if a['side'] == 'consumer']
    assert anchor['path'] == edge['target_path'] == ('lib/use.py' if temporary else 'lib/temp.py')
    assert anchor['ref'] == (sha(repo) if temporary else left)
    row = boundary(page)
    row['checks'][0]['evidence'] = anchor['ref'] + ':' + anchor['path']
    save(second / 'reports/boundary.json', row)
    assert advance(exe, repo, root)['action'] == 'accept'
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['valid']


@pytest.mark.parametrize('same', [True, False])
def test_extend_single_packet_keeps_old_findings(python_exe, tmp_path, same):
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    root, left = full / 'next', sha(repo)
    (repo / 'src/own.py').write_text('first\n')
    commit(repo)
    dispatch(exe, repo, root, left)
    finish(exe, repo, root, finding=True)
    original = (root / 'reports/r1.json').read_bytes()
    (repo / ('src/own.py' if same else 'src/other.py')).write_text('second\n')
    commit(repo)
    assert packet(exe, repo, root, '--single-incremental', '--against', left).returncode
    sent = dispatch(exe, repo, root, left)
    assert sent == dispatch(exe, repo, root, left)
    folder = Path(sent['recheck']['run_dir']) if same else root
    shard = read(folder / 'shard-r1.json')
    assert [item['id'] for item in shard['assigned_previous_findings']] == ['r2-r1-f1']
    assert shard['round_number'] == 3
    key = read(root / 'source.json')['layer_plan_sha256']
    archived = full / ('recheck-source-' + key)
    assert (archived / 'reports/r1.json').read_bytes() == original
    finish(exe, repo, folder)
    if same:
        finish(exe, repo, Path(advance(exe, repo, root)['run_dir']))
        assert advance(exe, repo, root)['action'] == 'accept'
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['valid']


def two_steps(exe, tmp_path):
    repo, _, full = reviewed(exe, tmp_path)
    left, root = sha(repo), full / 'next'
    for version in ('first', 'second'):
        (repo / 'src/own.py').write_text(version + '\n')
        commit(repo)
    finish(exe, repo, Path(dispatch(exe, repo, root, left)['recheck']['run_dir']))
    second = Path(advance(exe, repo, root)['run_dir'])
    return repo, root, left, second


@pytest.mark.parametrize('must_fix', [True, False])
def test_extend_unsealed_boundary_never_drops_verdict(python_exe, tmp_path, must_fix):
    from support_review import adjudicate
    exe = python_exe
    repo, root, left, second = two_steps(exe, tmp_path)
    row = answer(read(second / 'shard-r1.json'))
    row['handoff_digest']['boundary_hints'] = ['src/own.py:1']
    save(second / 'reports/r1.json', row)
    payload(packet(exe, repo, second, '--stage', 'boundary'))
    receipt = boundary(read(second / 'boundary-packet.json'))
    receipt['checks'][0]['result'] = 'finding'
    receipt['findings'] = [dict(id='r3-boundary-f1', priority=1 if must_fix else 2, path='src/own.py',
                                line=1, trigger='回滚', impact='误加载', evidence='src/own.py:1')]
    save(second / 'reports/boundary.json', receipt)
    adjudicate(exe, repo, second)
    original = (second / 'adjudications.json').read_bytes()
    assert not (second / 'seal.json').exists()
    (repo / 'src/other.py').write_text('after\n')
    commit(repo)
    next_step = dispatch(exe, repo, root, left)['recheck']
    if must_fix:
        assert next_step['action'] == 'repair'
        assert (second / 'adjudications.json').read_bytes() == original
        assert packet(exe, repo, root, '--stage', 'recheck').returncode
        return
    assert next_step['index'] == 2
    third = Path(next_step['run_dir'])
    old, = read(third / 'plan.json')['plan']['assigned_previous_findings']['boundary']
    assert old['id'] == 'r3-boundary-f1'
    assert read(third / 'plan.json')['plan']['parent_adjudications']['boundary'][old['id']]['disposition'] == 'follow_up'
    key = read(root / 'source.json')['layer_plan_sha256']
    assert (root.parent / ('recheck-source-' + key) / 'segments/1/adjudications.json').read_bytes() == original


def test_extended_boundary_isolated_from_original_hub_worker(python_exe, tmp_path, monkeypatch):
    hub_extension(python_exe, tmp_path, monkeypatch, False)


def test_extend_recovers_accepted_hub_finding(python_exe, tmp_path, monkeypatch):
    hub_extension(python_exe, tmp_path, monkeypatch, True)


def hub_extension(python_exe, tmp_path, monkeypatch, finding):
    import json
    from support_hub import hub, ids, invoke, report
    exe = python_exe
    _, repo, _ = started(exe, tmp_path, extra_module=lib_module('default'))
    modules = repo / '.mdf/modules.yaml'
    modules.write_text(modules.read_text().replace('    ignore: []', '    contracts: ["src/api.py"]\n    ignore: []', 1))
    (repo / 'lib').mkdir(exist_ok=True)
    (repo / 'lib/use.py').write_text('old\n')
    (repo / 'src/api.py').write_text('old\n')
    commit(repo)
    root = complete_root(exe, repo, tmp_path)
    left = sha(repo)
    for i, path in enumerate(('src/api.py', 'lib/use.py')):
        (repo / path).write_text('new\n')
        (repo / 'other.py').write_text(f'{i}\n')
        commit(repo)
    finish(exe, repo, Path(dispatch(exe, repo, root, left)['recheck']['run_dir']))
    folder = Path(advance(exe, repo, root)['run_dir'])

    def send(kind, slot):
        plan = read(folder / 'plan.json')
        path = tmp_path / 'hub.json'
        save(path, dict(delivery_slug='service-health', round=plan['head'], instructions='只读', run_dir=str(folder),
                        single_incremental=True, **{k: plan[k] for k in ('left', 'head', 'snapshot_digest', 'plan_sha256')}))
        return hub(repo, 'dispatch', '--kind', kind, '--slot', slot, '--external', 'all', '--payload-file', path)['task']

    def claim(worker):
        return hub(repo, 'claim', '--worker-id', worker, '--role', 'reviewer', '--isolated')['shared']['payload']['packet']

    def release(task, worker, row):
        payload(report(repo, dict(task, worker_id=worker), monkeypatch, body=json.dumps(row)))
        hub(repo, 'release', *ids(task))

    first = send('code-review', 'reviewer-1')
    row = answer(claim('one'))
    row['handoff_digest']['boundary_hints'] = ['lib/use.py:1']
    save(folder / 'reports/r1.json', row)
    release(first, 'one', row)
    payload(packet(exe, repo, folder, '--stage', 'boundary'))
    old = send('code-review-boundary', 'reviewer-2')
    original = boundary(claim('two'))
    assert len(original['checks']) == 2
    for check in original['checks']:
        check['evidence'] = 'lib/use.py:1'
    # 已释放，但回复尚未由 owner 落盘。延伸后旧累计边须按新消费方重建。
    if finding:
        next(c for c in original['checks'] if c['boundary_id'].startswith('cum:'))['result'] = 'finding'
        original['findings'] = [dict(id='r3-boundary-f1', priority=2, path='lib/use.py', line=1,
                                     trigger='消费方', impact='错误', evidence='lib/use.py:1')]
    release(old, 'two', original)
    (repo / 'lib/use.py').write_text('latest\n')
    commit(repo)
    if finding:
        from mdf_core.hub.store import hub_root, task_dir
        from support_review import adjudicate
        directory = task_dir(hub_root(repo), old['task_id']) / 'results'
        file, = directory.glob('*.json')
        backup = file.rename(tmp_path / 'saved-result')
        denied = packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left)
        assert denied.returncode and not (root / 'source.json').exists()
        backup.rename(file)
        assert dispatch(exe, repo, root, left)['recheck']['action'] == 'adjudicate'
        assert read(folder / 'reports/boundary.json') == original
        adjudicate(exe, repo, folder)
        last = Path(advance(exe, repo, root)['run_dir'])
        old_item, = read(last / 'plan.json')['plan']['assigned_previous_findings']['boundary']
        assert old_item['id'] == 'r3-boundary-f1'
        return
    assert dispatch(exe, repo, root, left)['recheck']['action'] == 'boundary'
    payload(packet(exe, repo, folder, '--stage', 'boundary'))
    new = send('code-review-boundary', 'reviewer-2')
    assert new['round'] != old['round'] and new['input_sha'] == sha(repo) != old['input_sha']
    assert not invoke(repo, 'claim', '--worker-id', 'one', '--role', 'reviewer', '--isolated').stdout
    reply = boundary(claim('three'))
    assert len(reply['checks']) == 1
    assert report(repo, dict(new, worker_id='three'), monkeypatch, body=json.dumps(original)).returncode
    release(new, 'three', reply)
    save(folder / 'reports/boundary.json', reply)
    last = Path(advance(exe, repo, root)['run_dir'])
    save(last / 'reports/r1.json', answer(read(last / 'shard-r1.json')))
    payload(packet(exe, repo, last, '--stage', 'boundary'))
    final = boundary(read(last / 'boundary-packet.json'))
    check, = final['checks']
    assert check['boundary_id'].startswith('cum:')
    check['evidence'] = 'lib/use.py:1'
    save(last / 'reports/boundary.json', final)
    assert advance(exe, repo, root)['action'] == 'accept'


def test_extension_revalidates_parent_inside_hub_transaction(python_exe, tmp_path, monkeypatch):
    from contextlib import contextmanager
    from mdf_core.hub import store
    exe = python_exe
    repo, root, left, second = two_steps(exe, tmp_path)
    finish(exe, repo, second)
    assert advance(exe, repo, root)['action'] == 'accept'
    original = read(root / 'plan.json')
    (repo / 'src/own.py').write_text('third\n')
    commit(repo)
    parent = root.parent / 'reports/r1.json'
    backup = tmp_path / 'saved-parent'
    transaction = store.transaction

    @contextmanager
    def move_parent(path):
        with transaction(path) as hub:
            parent.rename(backup)
            yield hub

    with monkeypatch.context() as patch:
        patch.setattr(store, 'transaction', move_parent)
        failed = packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left)
        assert failed.returncode and backup.is_file()
    assert read(root / 'plan.json') == original
    assert not list(root.parent.glob('recheck-source-*'))
    backup.rename(parent)
    assert dispatch(exe, repo, root, left)['recheck']['index'] == 2


def test_extension_journal_and_missing_source_recover_without_reissue(python_exe, tmp_path, monkeypatch):
    from mdf_core.reviewing import segments
    exe = python_exe
    repo, root, left, second = two_steps(exe, tmp_path)
    finish(exe, repo, second)
    assert advance(exe, repo, root)['action'] == 'accept'
    before = read(root / 'segments.json')
    (repo / 'src/own.py').write_text('third\n')
    commit(repo)
    opts = ('--verify-recheck', '--single-incremental', '--against', left)
    replace = Path.replace

    def stop_publish(path, dest):
        if dest == root:
            raise OSError('发布新层前中断')
        return replace(path, dest)

    with monkeypatch.context() as patch:
        patch.setattr(Path, 'replace', stop_publish)
        assert packet(exe, repo, root, *opts).returncode
    assert not root.exists() and (root.parent / '.next-extension.json').is_file()

    def stop_step(*args):
        raise OSError('发布后首段前中断')

    with monkeypatch.context() as patch:
        patch.setattr(segments, 'publish', stop_step)
        assert packet(exe, repo, root, *opts).returncode
    assert not (root.parent / '.next-extension.json').exists()
    ref = root / 'source.json'
    backup = ref.rename(tmp_path / 'saved-source')
    failed = packet(exe, repo, root, *opts)
    assert failed.returncode and not (root / 'segments/0').exists()
    assert error_of(failed)['details']['missing_receipt'] == str(ref)
    backup.rename(ref)
    resumed = dispatch(exe, repo, root, left)['recheck']
    assert resumed['index'] == 2 and resumed['action'] == 'review_2a'
    finish(exe, repo, Path(resumed['run_dir']))
    assert advance(exe, repo, root)['action'] == 'accept'
    after = read(root / 'segments.json')
    assert [s['sha256'] for s in after['seals'][:2]] == [s['sha256'] for s in before['seals']]
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['valid']


def test_recheck_correction_needs_latest_adjudication_and_restores_sealed_shard(python_exe, tmp_path):
    from support_review import local_request, submit_verdict
    exe = python_exe
    repo, root, left, second = two_steps(exe, tmp_path)
    finish(exe, repo, second, finding=True)
    old, = read(second / 'adjudications.json')['revisions']
    receipt = read(second / 'reports/r1.json')
    receipt['findings'][0]['impact'] = '实际路径已复核'
    save(second / 'reports/r1.json', receipt)
    payload(packet(exe, repo, second, '--stage', 'boundary'))
    assert advance(exe, repo, root)['action'] == 'adjudicate'
    assert not (second / 'seal.json').exists()
    request = dict(local_request(second), previous_sha256=old['sha256'], basis='复核实际调用点后的补充裁定')
    request['adjudications'][0]['reason'] = '实际调用点仅诊断日志受影响'
    payload(submit_verdict(exe, repo, second, request))
    assert advance(exe, repo, root)['action'] == 'accept'
    accepted = payload(packet(exe, repo, root, '--stage', 'recheck'))['result']
    shard = second / 'shard-r1.json'
    backup = shard.rename(tmp_path / 'saved-shard')
    failure = error_of(packet(exe, repo, root, '--stage', 'recheck'))
    details = failure['details']
    assert failure['error'] == 'invalid_review_report' and details['missing_receipt'] == str(shard)
    assert details['left'] == left and details['commit'] == sha(repo)
    assert '--stage recheck ' in details['next_action'] and str(root) in details['next_action']
    backup.rename(shard)
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result'] == accepted


def test_rule_switch_preserves_repeated_hint_and_real_repair_depth(python_exe, tmp_path):
    from support_review import adjudicate
    from .test_review_rule_history import with_rules
    from mdf_core.reviewing.recovery import archived_parent
    exe = python_exe
    repo, _, full, rule = with_rules(exe, tmp_path, ['code-review'], './.agents/review.md')
    left, root = sha(repo), full / 'next'
    for value in ('changed', 'changed twice'):
        (repo / 'src/own.py').write_text(value + '\n')
        commit(repo)
    current = dispatch(exe, repo, root, left)['recheck']
    old = read(root / 'plan.json')
    for i in (2, 3):
        folder = Path(current['run_dir'])
        row = answer(read(folder / 'shard-r1.json'))
        row['handoff_digest']['boundary_hints'] = ['src/own.py:1']
        save(folder / 'reports/r1.json', row)
        payload(packet(exe, repo, folder, '--stage', 'boundary'))
        page = read(folder / 'boundary-packet.json')
        receipt = boundary(page)
        receipt['previous_findings'] = [dict(id=f['id'], state='resolved', evidence='src/own.py:1') for f in page['assigned_previous_findings']]
        receipt['checks'][0]['result'] = 'finding'
        receipt['findings'] = [dict(id=f'r{i}-boundary-f1', priority=1, path='src/own.py',
                                    line=1, trigger='调用', impact='出错', evidence='src/own.py:1')]
        save(folder / 'reports/boundary.json', receipt)
        adjudicate(exe, repo, folder)
        current = advance(exe, repo, root)
    assert current['action'] == 'repair'
    (repo / 'src/own.py').write_text('repair\n')
    commit(repo)
    payload(packet(exe, repo, root / 'repair', '--single-incremental', '--against', old['head']))
    real = read(root / 'repair/plan.json')['plan_sha256']
    rule.write_text('# 规则变化\n')
    commit(repo)
    save(full / 'review-stop.json', dict(stopped=True, identity=old['delivery'], plan_sha256=old['plan_sha256'],
                                         head=sha(repo), reason='规则变化', evidence='全部原槽已停写'))
    payload(packet(exe, repo, root, '--force'))
    switched = read(root / 'plan.json')
    info = switched['plan']['abandoned']
    assert [row['check']['boundary_id'] for row in info['failures']] == ['hint:r1:0', 'hint:r1:0']
    assert len({e['boundary_id'] for e in switched['plan']['boundaries'] if 'previous_check' in e}) == 2
    payload(packet(exe, repo, root, '--force'))
    row = answer(read(root / 'shard-r1.json'))
    row['findings'] = [dict(id='r2-r1-f1', priority=1, path='src/own.py', line=1, trigger='入口', impact='错误', evidence='src/own.py:1')]
    save(root / 'reports/r1.json', row)
    payload(packet(exe, repo, root, '--stage', 'boundary'))
    page = read(root / 'boundary-packet.json')
    receipt = boundary(page)
    receipt['previous_findings'] = [dict(id=f['id'], state='resolved', evidence='src/own.py:1') for f in page['assigned_previous_findings']]
    save(root / 'reports/boundary.json', receipt)
    adjudicate(exe, repo, root)
    (repo / 'src/own.py').write_text('reviewed again\n')
    commit(repo)
    payload(packet(exe, repo, root / 'repair', '--single-incremental', '--against', switched['head']))
    parent = read(root / 'repair/plan.json')
    assert archived_parent(root / 'repair', parent)['plan_sha256'] == real
    assert archived_parent(root / 'repair/repair', parent) is None


def test_same_work_restage_and_two_checks_with_mode_evidence(python_exe, tmp_path):
    from mdf_test_support import git
    from .test_review_recovery import old_receipts, root as prepare_root, supplement, recover
    exe = python_exe
    repo, root = prepare_root(exe, tmp_path, 'verify')
    parent = sha(repo)
    name = 'src/service.py'
    script = repo / name
    finding = old_receipts(exe, repo, root, name)
    send, base = supplement(exe, repo, tmp_path, root, 'verify', finding, name)
    original = script.read_bytes()
    script.write_text('temporary\n')
    git(repo, 'add', name)
    first = send('check', work='fix')
    script.write_bytes(original)
    script.chmod(0o755)
    git(repo, 'add', name)
    assert '暂存内容漂移' in send('check', work='fix', reject=True)
    corrected = dict(base, action='check', work='fix', source_ref='restaged')
    second = payload(recover(exe, repo, tmp_path, corrected))['result']
    assert second['staged_sha256'] != first['staged_sha256']
    assert payload(recover(exe, repo, tmp_path, corrected))['result'] == second
    commit(repo)
    base['head'] = sha(repo)
    script.chmod(0o644)
    (repo / 'src/own.py').write_text('fixed\n')
    git(repo, 'add', name, 'src/own.py')
    assert send('check', work='fix')['segmented']
    commit(repo)
    base['head'] = sha(repo)
    send('bind', work='fix')
    child = root / 'repair'
    sent = payload(packet(exe, repo, child, '--single-incremental', '--against', parent))['result']['recheck']
    folder = Path(sent['run_dir'])
    shard = read(folder / 'shard-r1.json')
    assert shard['assigned_previous_findings'][0]['untouched_path']
    row = answer(shard)
    row['previous_findings'][0]['evidence'] = f"{shard['head']} {name} 100644"
    save(folder / 'reports/r1.json', row)
    assert packet(exe, repo, folder, '--stage', 'boundary').returncode
    row['previous_findings'][0]['evidence'] += ' -> 100755'
    save(folder / 'reports/r1.json', row)
    payload(packet(exe, repo, folder, '--stage', 'boundary'))
    last = Path(advance(exe, repo, child)['run_dir'])
    assert read(last / 'shard-r1.json')['changes'][-1]['new_mode'] == '100644'
    finish(exe, repo, last)
    assert advance(exe, repo, child)['action'] == 'accept'
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['last'] == str(child)


def test_extend_complete_pages_before_summary_then_record(python_exe, tmp_path, monkeypatch):
    from mdf_core.reviewing import rechecks
    from support_review import adjudicate
    from test_review_recheck import record, pointer
    from .test_review_recheck_blockers import _fill_pages, _large_findings, chain_file
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    origin = pointer(repo, ledger)
    left, root = sha(repo), full / 'next'
    for i in range(2):
        (repo / 'src/own.py').write_text(f'v{i}\n')
        commit(repo)
    first = Path(dispatch(exe, repo, root, left)['recheck']['run_dir'])
    row = answer(read(first / 'shard-r1.json'))
    row['handoff_digest']['boundary_hints'] = ['src/own.py:1']
    save(first / 'reports/r1.json', row)
    payload(packet(exe, repo, first, '--stage', 'boundary'))
    _fill_pages(first, _large_findings(2))
    adjudicate(exe, repo, first)
    second = Path(advance(exe, repo, root)['run_dir'])
    save(second / 'reports/r1.json', answer(read(second / 'shard-r1.json')))
    payload(packet(exe, repo, second, '--stage', 'boundary'))
    assert _fill_pages(second) >= 2 and not (second / 'reports/boundary.json').exists()
    for i in (2, 3):
        (repo / 'src/own.py').write_text(f'v{i}\n')
        commit(repo)
        new = dispatch(exe, repo, root, left)['recheck']
        assert new['index'] == i
        finish(exe, repo, Path(new['run_dir']))
        assert advance(exe, repo, root)['action'] == 'accept'
    summary = read(root / 'segments.json')
    key = summary['seals'][1]['source']['layer_plan_sha256']
    original = root.parent / ('recheck-source-' + key) / 'segments/1/reports/boundary.json'
    assert len(read(original)['previous_findings']) == 2
    chain = chain_file(repo, origin)
    write = rechecks.write_json

    def stop(path, value):
        if path == chain:
            raise OSError('marker 后中断')
        write(path, value)

    with monkeypatch.context() as patch:
        patch.setattr(rechecks, 'write_json', stop)
        assert packet(exe, repo, root, '--stage', 'recheck').returncode
    assert (root / 'recheck.json').is_file() and not read(chain)['links']
    accepted = payload(packet(exe, repo, root, '--stage', 'recheck'))['result']
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result'] == accepted
    assert len(read(chain)['links']) == 1
    (repo / 'src/own.py').write_text('ordinary\n')
    commit(repo)
    nxt = root / 'next'
    payload(packet(exe, repo, nxt))
    assert read(nxt / 'plan.json')['plan']['round_number'] == 6
    finish(exe, repo, nxt)
    assert payload(record(exe, repo, nxt))['result']['recorded']


@pytest.mark.parametrize('partial', [False, True])
def test_twice_extended_single_keeps_unreviewed_id_and_edge(python_exe, tmp_path, partial):
    from support_review import adjudicate
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    root, left = full / 'next', sha(repo)
    (repo / 'src/own.py').write_text('first\n')
    commit(repo)
    dispatch(exe, repo, root, left)
    row = answer(read(root / 'shard-r1.json'))
    row['handoff_digest']['boundary_hints'] = ['src/own.py:1']
    save(root / 'reports/r1.json', row)
    payload(packet(exe, repo, root, '--stage', 'boundary'))
    receipt = boundary(read(root / 'boundary-packet.json'))
    receipt['checks'][0]['result'] = 'finding'
    receipt['findings'] = [dict(id='r2-boundary-f1', priority=2, path='src/own.py', line=1,
                                trigger='调用', impact='错误', evidence='src/own.py:1')]
    save(root / 'reports/boundary.json', receipt)
    adjudicate(exe, repo, root)
    (repo / 'src/b.py').write_text('b\n')
    commit(repo)
    dispatch(exe, repo, root, left)
    if partial:
        save(root / 'reports/r1.json', answer(read(root / 'shard-r1.json')))
    (repo / ('src/own.py' if partial else 'src/c.py')).write_text('third\n')
    commit(repo)
    sent = dispatch(exe, repo, root, left)
    folder = Path(sent['recheck']['run_dir']) if partial else root
    plan = read(folder / 'plan.json')['plan']
    old, = plan['assigned_previous_findings']['boundary']
    assert old['id'] == 'r2-boundary-f1'
    assert plan['parent_adjudications']['boundary'][old['id']]['disposition'] == 'follow_up'
    edge, = plan['boundaries']
    assert edge['previous_check']['boundary_id'] == 'hint:r1:0'
    save(folder / 'reports/r1.json', answer(read(folder / 'shard-r1.json')))
    payload(packet(exe, repo, folder, '--stage', 'boundary'))
    response = boundary(read(folder / 'boundary-packet.json'))
    save(folder / 'reports/boundary.json', response)
    stage = 'recheck-next' if partial else 'recheck'
    assert packet(exe, repo, root, '--stage', stage).returncode
    response['previous_findings'] = [dict(id=old['id'], state='resolved', evidence='src/own.py:1')]
    save(folder / 'reports/boundary.json', response)
    if partial:
        for _ in range(2):
            finish(exe, repo, Path(advance(exe, repo, root)['run_dir']))
        assert advance(exe, repo, root)['action'] == 'accept'
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['valid']


@pytest.mark.parametrize('authorized', [False, True])
def test_repair_extension_uses_only_direct_parent_authority(python_exe, tmp_path, authorized):
    from support_review import adjudicate
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    root, left = full / 'next', sha(repo)
    a = repo / 'src/own.py'
    a.write_text('broken\n')
    commit(repo)
    dispatch(exe, repo, root, left)
    parent = sha(repo)
    child = root / 'repair'
    for i, folder in enumerate((root, child), 2):
        row = answer(read(folder / 'shard-r1.json'))
        evidence = 'src/own.py:1 src/b.py:1' if authorized or i == 3 else 'src/own.py:1'
        row['findings'] = [dict(id=f'r{i}-r1-f1', priority=2, path='src/own.py', line=1, trigger='调用', impact='错误', evidence=evidence)]
        save(folder / 'reports/r1.json', row)
        payload(packet(exe, repo, folder, '--stage', 'boundary'))
        adjudicate(exe, repo, folder)
        if i == 2:
            a.write_text('fixed\n')
            commit(repo)
            payload(packet(exe, repo, child, '--single-incremental', '--against', parent))
    old = read(child / 'plan.json')
    (repo / 'src/b.py').write_text('unrelated\n')
    commit(repo)
    result = packet(exe, repo, child, '--single-incremental', '--against', parent)
    if not authorized:
        assert result.returncode and 'src/b.py' in error_of(result)['message']
        assert read(child / 'plan.json') == old
        return
    payload(result)
    assert {f['id'] for f in read(child / 'shard-r1.json')['assigned_previous_findings']} == {'r2-r1-f1', 'r3-r1-f1'}
    finish(exe, repo, child)
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['valid']
