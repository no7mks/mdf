"""#43 合流重入、未完工替换与 Hub 实际投递。"""
import hashlib
import json
from support_review import adjudicate
from concurrent.futures import ThreadPoolExecutor
import subprocess

import pytest

from conftest import skill_dir
from mdf_core.lifecycle import catchup, target_integration
from mdf_core.reviewing.capacity import serialized, MAX_BOUNDARY_BYTES, MAX_PACKET_BYTES
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_hub import hub, ids, invoke, report, sha
from test_review_integration import prepare, packet, integrate, incoming, finish_pages, complete, consolidate, verify, respond
from test_review_packets import answer, stage, read, save


def catchup_repo(exe, tmp):
    _, repo, full = prepare(exe, tmp, 1)
    ledger = repo / 'changes/unreleased/service-health/objectives.md'
    before, after = ledger.read_text().split('- [ ] catch-up', 1)
    ledger.write_text(before.replace('- [ ]', '- [x]') + '- [ ] catch-up' + after)
    commit(repo)
    remote = tmp / 'origin.git'
    git(repo, 'clone', '--bare', str(repo), str(remote))
    git(repo, 'remote', 'add', 'origin', str(remote))
    peer = tmp / 'peer'
    git(repo, 'clone', str(remote), str(peer))
    return repo, full, ledger, peer


def sync(exe, repo, peer, root, i):
    incoming(peer, 1, 1, suffix=str(i))
    git(peer, 'push', 'origin', 'HEAD')
    plan = payload(mdf(exe, 'catch-up', '--repo', str(repo)))['plan']
    file = peer.parent / 'review.json'
    save(file, plan['review'])
    payload(packet(exe, repo, root, '--single-incremental', '--against', plan['base'], '--paths-file', str(file)))
    finish_pages(exe, repo, root)
    payload(verify(exe, repo, root))


def test_second_bound_catchup(python_exe, tmp_path):
    repo, full, ledger, peer = catchup_repo(python_exe, tmp_path)
    first = full / 'next'
    sync(python_exe, repo, peer, first, 1)
    assert not (first / 'boundary-packet.json').exists()
    assert payload(complete(python_exe, repo, 'catch-up'))['completed']
    git(repo, 'update-ref', 'refs/remotes/origin/develop', sha(peer))
    second = first / 'next'
    sync(python_exe, repo, peer, second, 2)
    assert read(second / 'plan.json')['plan']['parent_plan_sha256'] == read(first / 'plan.json')['plan_sha256']
    assert payload(complete(python_exe, repo, 'catch-up'))['completed']


def test_objectives_retry_and_no_boundary(python_exe, tmp_path):
    repo, full, ledger, peer = catchup_repo(python_exe, tmp_path)
    root = full / 'next'
    sync(python_exe, repo, peer, root, 1)
    state_file = catchup.state_path(repo, 'feature/service-health')
    state = read(state_file)
    for file in (root, root / 'verification.json', root / 'reports/r1.json'):
        missing = file.with_suffix('.missing')
        file.rename(missing)
        assert complete(python_exe, repo, 'catch-up').returncode and read(state_file) == state
        missing.rename(file)
    save(state_file, dict(state, review_binding=None))
    assert complete(python_exe, repo, 'catch-up').returncode
    save(state_file, state)
    text = ledger.read_text()
    item = next(i for i in catchup.parse_items(text) if i['name'] == 'catch-up')
    wanted = catchup.completion_text(text, item, sha(repo))
    ledger.write_text(wanted + 'extra')
    assert complete(python_exe, repo, 'catch-up').returncode
    ledger.write_text(wanted)
    git(repo, 'add', str(ledger))
    assert verify(python_exe, repo, root).returncode
    assert payload(complete(python_exe, repo, 'catch-up'))['completed']
    assert ledger.read_text() == wanted


def test_multiline_manual_baseline(python_exe, tmp_path):
    other, repo, _ = prepare(python_exe, tmp_path, 1, manual=True)
    folder = repo / 'changes/unreleased/service-health'
    (folder / 'code-review.md').write_text('# Code Review\n## 结论\n通过\n## 已采纳\n- 修复前测试不通过，已修复\n## 未解决\n\n- 无\n')
    steps = folder / 'objectives.md'
    steps.write_text(steps.read_text().replace('- [x] code-review', '* [X] code-review'))
    commit(repo)
    consolidate(repo)
    incoming(other, 1, 1)
    _, opts = integrate(python_exe, repo, tmp_path)
    root = tmp_path / 'manual'
    payload(packet(python_exe, repo, root, *opts))
    saved = read(root / 'plan.json')
    assert saved['plan']['history_verified'] is False
    finish_pages(python_exe, repo, root)
    save(root / 'plan.json', dict(saved, plan=dict(saved['plan'], history_verified=True)))
    assert verify(python_exe, repo, root).returncode


@pytest.mark.parametrize('progress', ['none', 'partial', 'boundary', 'complete', 'verified'])
def test_superseded_retry(python_exe, tmp_path, progress, monkeypatch):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 1)
    # 仅进入边界阶段的三例还要验证超容量时不拆出第二个槽。
    reaches_boundary = progress in ('boundary', 'complete', 'verified')
    incoming(other, 26 if reaches_boundary else 1, 1)
    plan, opts = integrate(exe, repo, tmp_path)
    old = full / 'next'
    payload(packet(exe, repo, old, *opts))
    state = target_integration.state_path(repo, 'feature/service-health')
    original_binding = read(state)['review_binding']
    assert original_binding['plan_sha256'] == read(old / 'plan.json')['plan_sha256']
    assert original_binding['parent_plan_sha256'] == read(full / 'plan.json')['plan_sha256']
    if progress != 'none':
        row = answer(read(old / 'shard-r1.json'))
        path = row['paths'][0]
        row['findings'] = [dict(id='r2-r1-f1', priority=2, path=path, line=1, trigger='输入', impact='失败', evidence=path + ':1')]
        save(old / 'reports/r1.json', row)
    if reaches_boundary:
        assert not (old / 'shard-r2.json').exists()
        payload(stage(exe, repo, old))
    if progress in ('complete', 'verified'):
        save(old / 'reports/boundary.json', respond(read(old / 'boundary-packet.json')))
    if progress == 'verified':
        adjudicate(exe, repo, old)
        payload(verify(exe, repo, old))
    incoming(other, 1, 0, suffix='again')
    replacement, opts = integrate(exe, repo, tmp_path)
    assert replacement['base'] == plan['base']
    run = old / 'next'
    if progress == 'none':
        from mdf_core.reviewing import superseded
        pending = state.read_bytes()
        shard = old / 'shard-r1.json'
        original = shard.read_bytes()
        recover = superseded.recover
        injected = False

        def corrupt(*args, **kwargs):
            nonlocal injected
            result = recover(*args, **kwargs)
            if not injected:
                shard.write_text('{}')
                injected = True
            return result

        with monkeypatch.context() as patch:
            patch.setattr(superseded, 'recover', corrupt)
            denied = packet(exe, repo, run, *opts)
        assert injected and denied.returncode and '分片输入被修改' in denied.stderr
        assert not run.exists() and state.read_bytes() == pending
        shard.write_bytes(original)
        first = payload(packet(exe, repo, run, *opts))
        assert payload(packet(exe, repo, run, *opts)) == first
    else:
        payload(packet(exe, repo, run, *opts))
    current = read(run / 'plan.json')
    replaced = current['parent']['replaced']
    assert all(replaced[key] == value for key, value in original_binding.items())
    assert current['plan']['history_verified'] and current['plan']['parent_plan_sha256'] == original_binding['plan_sha256']
    binding = read(state)['review_binding']
    assert binding['run_dir'] == str(run) and binding['plan_sha256'] == current['plan_sha256']
    assigned = current['plan']['assigned_previous_findings']
    assert [f['id'] for items in assigned.values() for f in items] == ([] if progress == 'none' else ['r2-r1-f1'])
    finish_pages(exe, repo, run)
    payload(verify(exe, repo, run))
    consolidate(repo)
    assert payload(complete(exe, repo))['completed']


def claim(repo, root, kind, slot, limit, label='round'):
    saved = read(root / 'plan.json')
    file = root.parent / 'dispatch.json'
    body = dict(delivery_slug='service-health', round=label, instructions='只读核查', run_dir=str(root), single_incremental=True,
                **{k: saved[k] for k in ('left', 'head', 'snapshot_digest', 'plan_sha256')})
    save(file, body)
    args = ['--kind', kind, '--slot', f'reviewer-{slot}', '--external', 'all', '--payload-file', file]
    save(file, dict(body, instructions='核' * limit))
    assert 'review_capacity' in invoke(repo, 'dispatch', *args).stderr
    save(file, body)
    task = hub(repo, 'dispatch', *args)['task']
    worker = 'x' * 96
    grant = hub(repo, 'claim', '--role', 'reviewer', '--worker-id', worker)
    assert grant['worker_id'] == worker and serialized(grant) <= limit
    print(kind, 'grant', serialized(grant), 'packet', serialized(grant['shared']['payload']['packet']))
    return grant['shared']['payload'], dict(task, worker_id=worker)


@pytest.mark.parametrize('boundary', [False, True])
def test_hub_real_limits(tmp_path, python_exe, boundary, monkeypatch):
    tmp = tmp_path / ('长路径' * 16) / ('repository-' * 11)
    tmp.mkdir(parents=True)
    exe = python_exe
    other, repo, full = prepare(exe, tmp, 0, large_old=boundary)
    if not boundary:
        # 先测实际证据槽，再用 fast-import 构造数千个可重放的普通 commit。
        file = tmp / 'range.json'
        facts = dict(paths=[], interaction={}, action='focused', own_commits=[sha(repo)])
        save(file, facts)
        opts = ['--against', sha(repo), '--single-incremental', '--paths-file', str(file)]
        assert packet(exe, repo, tmp / 'sample', *opts).returncode
        payload(packet(exe, repo, full / 'next', *opts))
        (full / 'next').rename(tmp / 'sample')
        size = serialized(read(tmp / 'sample/shard-r1.json'))
        count = (MAX_PACKET_BYTES - 2100 - size) // (len(sha(repo)) + 4)
        stream = []
        for i in range(count):
            stream.extend(['commit refs/heads/batch', 'committer Test <test@example.org> 1700000000 +0000', 'data 1', 'x'])
            if not i:
                stream.append('from ' + sha(other))
            stream.append('')
        subprocess.run(['git', 'fast-import', '--quiet'], cwd=other, input='\n'.join(stream) + '\n', text=True, check=True)
        git(other, 'checkout', 'batch')
        # 一个改后还原的上游路径触发 focused，并保持 D 为空。
        (other / 'src/service.py').write_text('temp\n')
        commit(other)
        git(other, 'restore', '--source=HEAD^', '--', 'src/service.py')
        commit(other)
        git(other, 'branch', '-f', 'develop', sha(other))
        plan, opts = integrate(exe, repo, tmp)
        root = full / 'next'
        payload(packet(exe, repo, root, *opts))
        body, task = claim(repo, root, 'code-review', 1, MAX_PACKET_BYTES)
        compact = body['packet']['commit_evidence']
        chunks = [s for key in compact['indexes'] for s in read(root / f'index-{key}.json')['items']]
        restored = json.loads(''.join(chunks))
        assert restored['incoming_commits'] == plan['review']['incoming_commits']
        assert len(restored['incoming_commits']) == count + 2 and body['packet']['paths'] == []
        original = serialized(dict(body['packet'], commit_evidence=restored))
        assert MAX_PACKET_BYTES - 4096 < original <= MAX_PACKET_BYTES - 1024
        print('uncompacted', original)
        row = answer(body['packet'])
        payload(report(repo, task, monkeypatch, body=json.dumps(row)))
        save(root / 'reports/r1.json', row)
        hub(repo, 'release', *ids(task))
        payload(stage(exe, repo, root))
        save(root / 'reports/boundary.json', respond(read(root / 'boundary-packet.json')))
        payload(verify(exe, repo, root))
        return
    incoming(other, 26, 0)
    _, opts = integrate(exe, repo, tmp)
    root = full / 'next'
    payload(packet(exe, repo, root, *opts))

    def handoffs(length):
        row = answer(read(root / 'shard-r1.json'))
        for name in row['handoff_digest']:
            # 单槽用 JSON 转义字符达到相同字节量，仍遵守每条 240 字符的上限。
            row['handoff_digest'][name] = ['证' + '\x01' * length] * 30
        save(root / 'reports/r1.json', row)
        return payload(stage(exe, repo, root))['result']

    assert handoffs(80)['pages'] == 1
    size = serialized(read(root / 'boundary-packet.json'))
    from mdf_core.hub.envelope import review_overhead
    current = read(root / 'plan.json')
    estimate = review_overhead(repo, root, current['delivery'], 'service-health', current['plan'], current['snapshot_digest'])
    assert handoffs(80 + (MAX_BOUNDARY_BYTES - estimate['boundary'] - size) // (3 * 30 * 6))['pages'] == 1
    single, task = claim(repo, root, 'code-review-boundary', 2, MAX_BOUNDARY_BYTES, 'single')
    assert serialized(single['packet']) > 120000
    reply = respond(single['packet'])
    reply['previous_findings'] = [dict(id='r1-r1-f1', state='not_applicable', evidence='tool.py:1')]
    payload(report(repo, task, monkeypatch, body=json.dumps(reply)))
    hub(repo, 'release', *ids(task))
    result = handoffs(210)
    body, _ = claim(repo, root, 'code-review-boundary', 2, MAX_BOUNDARY_BYTES)
    assert result['pages'] == body['packet']['total_pages'] == 2
    assert all(serialized(read(root / f'boundary-{i}.json')) <= MAX_BOUNDARY_BYTES for i in [1, 2])


def test_superseded_integrity_and_competing_processes(python_exe, tmp_path):
    from mdf_core.reviewing.local_context import prepare_run
    exe = python_exe
    other, repo, _ = prepare(exe, tmp_path, 1, manual=True)
    incoming(other, 1, 1)
    first, opts = integrate(exe, repo, tmp_path)
    request = dict(against=first['base'], frozen=first['review'], single=True, force=False, waive=False, initial_base=None)
    dirs = [tmp_path / name for name in ('alpha', 'beta')]
    fingerprints = [prepare_run(repo, root, request)[1]['plan_sha256'] for root in dirs]
    assert len(set(fingerprints)) == 1 and not any(root.exists() for root in dirs)
    cli = skill_dir('mdf') / 'scripts/mdf.py'

    def dispatch(root):
        cmd = [exe, str(cli), 'review-packet', '--repo', str(repo), '--output-dir', str(root), *opts]
        return subprocess.run(cmd, capture_output=True, text=True)

    with ThreadPoolExecutor(2) as pool:
        results = list(pool.map(dispatch, dirs))
    winners = [root for root, proc in zip(dirs, results) if proc.returncode == 0]
    assert len(winners) == 1 and sum(root.exists() for root in dirs) == 1
    old = winners[0]
    finish_pages(exe, repo, old)
    payload(verify(exe, repo, old))
    state = target_integration.state_path(repo, 'feature/service-health')
    binding = read(state)['review_binding']
    (repo / 'src/newer.py').write_text('new\n')
    commit(repo)
    for file in (old / 'verification.json', old / 'reports/r1.json', old / 'reports/boundary.json'):
        moved = file.with_suffix('.moved')
        file.rename(moved)
        assert mdf(exe, 'incremental-integration', '--repo', str(repo)).returncode
        assert read(state)['review_binding'] == binding
        moved.rename(file)
    _, opts = integrate(exe, repo, tmp_path)
    save(old / 'reports/r1.json', read(old / 'reports/r1.json'))
    assert packet(exe, repo, old / 'next', *opts).returncode


@pytest.mark.parametrize('verified', [False, True])
def test_superseded_preserves_inherited_item_and_rejects_missing_parent(python_exe, tmp_path, verified):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 1)
    incoming(other, 1, 1)
    _, opts = integrate(exe, repo, tmp_path)
    first = full / 'next'
    payload(packet(exe, repo, first, *opts))
    finish_pages(exe, repo, first, finding=True)
    payload(verify(exe, repo, first))
    consolidate(repo)
    payload(complete(exe, repo))
    incoming(other, 1, 1, suffix='more')
    _, opts = integrate(exe, repo, tmp_path)
    unfinished = first / 'next'
    payload(packet(exe, repo, unfinished, *opts))
    if verified:
        row = answer(read(unfinished / 'shard-r1.json'))
        row['previous_findings'][0]['evidence'] = 'src/newmore0.py:1'
        save(unfinished / 'reports/r1.json', row)
        payload(stage(exe, repo, unfinished))
        previous = respond(read(unfinished / 'boundary-packet.json'))
        previous['checks'][0]['result'] = 'finding'
        previous['checks'][0]['evidence'] += ' src/ref0.py:1'
        previous['findings'] = [dict(id='r3-boundary-f1', priority=2, path='src/newmore0.py', line=1,
                                     trigger='输入', impact='异常', evidence='src/newmore0.py:1')]
        save(unfinished / 'reports/boundary.json', previous)
        adjudicate(exe, repo, unfinished)
        payload(verify(exe, repo, unfinished))
    (repo / 'src/extra.py').write_text('extra\n')
    commit(repo)
    _, opts = integrate(exe, repo, tmp_path)
    run = unfinished / 'next'
    previous = first / 'reports/r1.json'
    previous.rename(first / 'missing')
    assert packet(exe, repo, run, *opts).returncode
    (first / 'missing').rename(previous)
    payload(packet(exe, repo, run, *opts))
    findings = read(run / 'plan.json')['plan']['assigned_previous_findings']
    assert [item['id'] for item in findings['r1']] == ['r2-r1-f1']
    assert [item['id'] for item in findings['boundary']] == (['r3-boundary-f1'] if verified else [])
    if verified:
        plan = read(run / 'plan.json')['plan']
        assert any(r['path'] == 'src/ref0.py' and 'previous_finding' in r['reasons'] for r in plan['classification']['paths'])
        row = answer(read(run / 'shard-r1.json'))
        row['previous_findings'][0]['evidence'] = 'src/extra.py:1'
        save(run / 'reports/r1.json', row)
        payload(stage(exe, repo, run))
        result = respond(read(run / 'boundary-packet.json'))
        result['previous_findings'] = [dict(id='r3-boundary-f1', state='not_applicable', evidence='src/newmore0.py:1')]
        save(run / 'reports/boundary.json', result)
        adjudicate(exe, repo, run)
        (repo / 'src/ref0.py').write_text('fixed\n')
        commit(repo)
        repair = run / 'repair'
        payload(packet(exe, repo, repair, '--against', plan['head'], '--single-incremental'))
        finish_pages(exe, repo, repair)
        payload(verify(exe, repo, run))


def test_mixed_protections_and_both_previous_phases(python_exe, tmp_path):
    from test_incremental_plan import started, lib_module, merge
    from test_review_packets import record
    exe = python_exe
    other, repo, _ = started(exe, tmp_path)
    git(other, 'checkout', 'develop')
    modules = other / '.mdf/modules.yaml'
    replace = ('    contracts: ["*.proto"]\n    ignore:\n      - pattern: src/skip.py\n        reason: 生成文件')
    modules.write_text(modules.read_text().replace('    ignore: []', replace)
                       + lib_module().replace('lib/**', 'src/dual.py') + lib_module().replace('  lib:', '  separate:'))
    paths = ['src/skip.py', 'src/dual.py', 'src/old.py', 'src/shared.py', 'src/ref.py', 'guard.proto', 'outside.py']
    for path in paths:
        (other / path).write_text('base\n')
    (other / 'api.proto').write_text('a\n')
    commit(other)
    merge(repo)
    (repo / 'src/shared.py').write_text('own\n')
    commit(repo)
    full = tmp_path / 'full'
    payload(packet(exe, repo, full))
    slot = answer(read(full / 'shard-r1.json'))
    item = dict(priority=2, line=1, trigger='触发', impact='影响', evidence='src/old.py:1', path='src/old.py')
    slot['findings'] = [dict(item, id='r1-r1-f1')]
    save(full / 'reports/r1.json', slot)
    payload(stage(exe, repo, full))
    result = respond(read(full / 'boundary-packet.json'))
    result['findings'] = [dict(item, id='r1-boundary-f1')]
    save(full / 'reports/boundary.json', result)
    adjudicate(exe, repo, full)
    assert payload(record(exe, repo, full))['result']['recorded']
    consolidate(repo)
    for content in ('delta\n', 'base\n'):
        for path in paths:
            (other / path).write_text(content)
        if content == 'base\n':
            (other / 'api.proto').write_text('b\n')
        commit(other)
    _, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    payload(packet(exe, repo, run, *opts))
    plan = read(run / 'plan.json')['plan']
    entries = {r['path']: r for r in plan['classification']['paths']}
    for path, reason in zip(paths, ('ignored', 'ambiguous_owner', 'previous_finding', 'shared', 'upstream_restore', 'contract', 'unowned')):
        assert reason in entries[path]['reasons']
    assert entries['src/ref.py']['kind'] == 'reference'
    assert [i['id'] for group in plan['assigned_previous_findings'].values() for i in group] == ['r1-r1-f1', 'r1-boundary-f1']
    row = answer(read(run / 'shard-r1.json'))
    for bad in ('src/ref.py:1', 'src/old.py:1', '其他api.proto:1'):
        row['previous_findings'][0]['evidence'] = bad
        save(run / 'reports/r1.json', row)
        assert stage(exe, repo, run).returncode
    row['previous_findings'][0]['evidence'] = 'api.proto:1'
    save(run / 'reports/r1.json', row)
    payload(stage(exe, repo, run))
    result = respond(read(run / 'boundary-packet.json'))
    result['previous_findings'] = [dict(id='r1-boundary-f1', state='resolved', evidence='api.proto:1')]
    save(run / 'reports/boundary.json', result)
    payload(verify(exe, repo, run))
    consolidate(repo)
    payload(complete(exe, repo))
    (other / 'lib').mkdir()
    (other / 'lib/only.py').write_text('x\n')
    commit(other)
    _, opts = integrate(exe, repo, tmp_path)
    payload(packet(exe, repo, run / 'next', *opts))
    following = read(run / 'next/plan.json')['plan']
    assert not {e['boundary_id'] for e in plan['boundaries']}.intersection(e['boundary_id'] for e in following['boundaries'])


def test_reverse_parents_after_conflict(python_exe, tmp_path):
    other, repo, full = prepare(python_exe, tmp_path, 1)
    (other / 'src/own.py').write_text('conflict\n')
    commit(other)
    before, remote = sha(repo), sha(other)
    assert mdf(python_exe, 'incremental-integration', '--repo', str(repo)).returncode
    git(repo, 'merge', '--abort')
    tree = git(repo, 'rev-parse', 'HEAD^{tree}').stdout.strip()
    swapped = git(repo, 'commit-tree', tree, '-p', remote, '-p', before, '-m', 'test: 反向提交').stdout.strip()
    git(repo, 'update-ref', 'HEAD', swapped, before)
    _, opts = integrate(python_exe, repo, tmp_path)
    root = full / 'next'
    payload(packet(python_exe, repo, root, *opts))
    record = read(root / 'plan.json')
    assert record['review_snapshot']['merge'] is None and not record['plan']['classification']['counts']['reference']


def test_nested_octopus_unknown_merge(python_exe, tmp_path):
    other, repo, full = prepare(python_exe, tmp_path, 1)
    for name in ('one', 'two'):
        git(other, 'checkout', '-b', name, 'develop')
        (other / f'src/{name}.py').write_text('a\n')
        commit(other)
    git(other, 'checkout', 'develop')
    incoming(other, 1, 1)
    git(other, 'merge', '--no-edit', 'one', 'two')
    plan, opts = integrate(python_exe, repo, tmp_path)
    assert sha(other) in plan['review']['unknown_merges']
    root = full / 'next'
    payload(packet(python_exe, repo, root, *opts))
    entries = read(root / 'plan.json')['plan']['classification']['paths']
    assert 'unknown_merge' in next(e for e in entries if e['path'] == 'src/ref0.py')['reasons']
    finish_pages(python_exe, repo, root)
    payload(verify(python_exe, repo, root))


def test_cross_delivery_pointer(python_exe, tmp_path):
    from mdf_core.reviewing.history import pointer_file
    from mdf_core.lifecycle.delivery_state import locate
    one, two = tmp_path / 'first', tmp_path / 'second'
    one.mkdir()
    two.mkdir()
    _, repo, _ = prepare(python_exe, one, 0)
    other, work, full = prepare(python_exe, two, 1)
    first = read(pointer_file(repo, locate(repo)[1]))
    second = pointer_file(work, locate(work)[1])
    assert first['instance'] != read(second)['instance']
    save(second, first)
    incoming(other, 1, 1)
    integrated = mdf(python_exe, 'incremental-integration', '--repo', str(work))
    if integrated.returncode:
        return
    plan = payload(integrated)['plan']
    path = two / 'review.json'
    save(path, plan['review'])
    opts = ('--single-incremental', '--against', plan['base'], '--paths-file', str(path))
    assert packet(python_exe, work, full / 'next', *opts).returncode


def test_boundary_only_pages_reject_misrouted_old_items(python_exe, tmp_path):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 1)
    incoming(other, 1, 1)
    _, opts = integrate(exe, repo, tmp_path)
    old = full / 'next'
    payload(packet(exe, repo, old, *opts))
    finish_pages(exe, repo, old)
    file = old / 'reports/boundary.json'
    previous = read(file)
    findings = [dict(id=f'r2-boundary-f{i}', priority=2, path='src/new0.py', line=1,
                     trigger='触发', impact='后果', evidence='src/new0.py:1 ' + 'x' * 70000) for i in (1, 2)]
    expected = [dict(id=item['id'], state='resolved', evidence='src/newfix0.py:1') for item in findings]
    previous['findings'] = findings
    save(file, previous)
    adjudicate(exe, repo, old)
    verified = payload(verify(exe, repo, old))['result']
    assert verified['history_verified'] and verified['plan_sha256'] == read(old / 'plan.json')['plan_sha256']
    consolidate(repo)
    assert payload(complete(exe, repo))['completed']
    incoming(other, 1, 1, suffix='fix')
    _, opts = integrate(exe, repo, tmp_path)
    root = old / 'next'
    payload(packet(exe, repo, root, *opts))
    record = read(root / 'plan.json')
    assert record['parent']['verification'] == verified
    assert record['plan']['history_verified'] and record['plan']['parent_plan_sha256'] == verified['plan_sha256']
    reports = root / 'reports'
    save(reports / 'r1.json', answer(read(root / 'shard-r1.json')))
    assert payload(stage(exe, repo, root))['result']['pages'] == 2

    def fingerprint(packet):
        body = {key: value for key, value in packet.items() if key != 'packet_sha256'}
        return hashlib.sha256(json.dumps(body, sort_keys=True, ensure_ascii=False).encode()).hexdigest()

    index = read(root / 'boundary-packet.json')
    assert index['total_pages'] == 2 and index['packet_sha256'] == fingerprint(index)
    rows = []
    for i, resolution in enumerate(expected, 1):
        page = read(root / f'boundary-{i}.json')
        assert page['page_index'] == i and page['total_pages'] == 2
        assert [item['id'] for item in page['assigned_previous_findings']] == [resolution['id']]
        assert page['packet_sha256'] == fingerprint(page)
        rows.append(dict(respond(page), page_index=i, previous_findings=[resolution]))
    assert index['pages'] == [row['packet_sha256'] for row in rows]
    assert rows[0]['packet_sha256'] != rows[1]['packet_sha256']
    assert rows[1]['executed'] is True and rows[1]['checks'] == []
    summary = reports / 'boundary.json'
    second = reports / 'boundary-2.json'

    def rejected(message):
        result = verify(exe, repo, root)
        assert result.returncode and message in result.stderr, result.stderr
        assert not summary.exists() and not (root / 'verification.json').exists()

    save(reports / 'boundary-1.json', rows[0])
    rejected('无法读取记录: boundary-2.json')
    for change, message in (
        (dict(page_index=rows[0]['page_index']), 'page_index 与授权页序不符'),
        (dict(packet_sha256=rows[0]['packet_sha256']), 'packet_sha256 与授权指纹不符'),
        (dict(previous_findings=[]), 'previous_findings 上轮问题复核表不完整或路由错误'),
        (dict(previous_findings=rows[0]['previous_findings']), 'previous_findings[0].id 上轮问题复核表不完整或路由错误'),
    ):
        save(second, {**rows[1], **change})
        rejected('$.pages[1].' + message)
    save(second, rows[1])
    assert payload(verify(exe, repo, root))['result']['valid']
    result = read(summary)
    assert result['packet_sha256'] == index['packet_sha256']
    assert result['previous_findings'] == expected
