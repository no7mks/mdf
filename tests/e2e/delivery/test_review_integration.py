"""#43 真实分叉，经过两个本地入口、packet、Hub 和验收。"""
import json

import pytest

from support_review import adjudicate
from mdf_core.lifecycle import consolidation, target_integration
from mdf_core.lifecycle.delivery_state import digest, write_json
from mdf_core.reviewing.history import pointer_file
from mdf_core.workspace.clear_commits import load
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_hub import hub, ids, invoke, report, sha
from test_incremental_plan import started, merge
from test_review_packets import save, read, answer, boundary, stage, record


def packet(exe, repo, root, *opts):
    return mdf(exe, 'review-packet', '--repo', str(repo), '--output-dir', str(root), *opts)


def verify(exe, repo, root):
    return packet(exe, repo, root, '--stage', 'verify')


def consolidate(repo):
    write_json(consolidation.record_path(repo, 'feature/service-health'), {'head': sha(repo)})


def prepare(exe, tmp, count, *, manual=False, large_old=False):
    other, repo, ledger = started(exe, tmp)
    git(other, 'checkout', '-q', 'develop')
    for i in range(count):
        (other / f'src/ref{i}.py').write_text('old\n')
    if count:
        commit(other)
        merge(repo)
    (repo / 'src/own.py').write_text('own\n')
    commit(repo)
    root = tmp / 'full'
    if manual:
        (ledger / 'code-review.md').write_text('结论通过\n已采纳：无\n未解决：无\n')
        text = (ledger / 'objectives.md').read_text().replace('- [ ] verify branch', '- [x] code-review\n- [ ] verify branch')
        (ledger / 'objectives.md').write_text(text)
        commit(repo)
    else:
        payload(packet(exe, repo, root))
        for file in root.glob('shard-*.json'):
            row = answer(read(file))
            if large_old:
                row['findings'] = [dict(id='r1-r1-f1', priority=2, line=1, path='tool.py',
                                        trigger='调用', impact='异常', evidence='tool.py:1 ' + 'x' * 61000)]
            save(root / 'reports' / (row['slot_id'] + '.json'), row)
        if large_old:
            adjudicate(exe, repo, root)
        assert payload(record(exe, repo, root))['result']['recorded']
        assert read(pointer_file(repo, read(ledger / 'delivery.json')))['last'] == str(root)
    consolidate(repo)
    return other, repo, root


def incoming(other, changed, restored, *, rules=False, suffix=''):
    for i in range(restored):
        (other / f'src/ref{i}.py').write_text('different\n')
    if rules:
        (other / 'AGENTS.md').write_text('changed\n')
    if restored or rules:
        commit(other)
    for i in range(restored):
        (other / f'src/ref{i}.py').write_text('old\n')
    if rules:
        git(other, 'restore', '--source=HEAD^', '--', 'AGENTS.md')
    for i in range(changed):
        (other / f'src/new{suffix}{i}.py').write_text('new\n')
    commit(other)


def integrate(exe, repo, tmp):
    plan = payload(mdf(exe, 'incremental-integration', '--repo', str(repo)))['plan']
    path = tmp / 'review.json'
    save(path, plan['review'])
    return plan, ('--single-incremental', '--against', plan['base'], '--paths-file', str(path))


def complete(exe, repo, kind='incremental-integration'):
    return mdf(exe, kind, '--repo', str(repo), '--complete', '--reviewed-head', sha(repo), '--summary', '通过')


def respond(page):
    row = boundary(page)
    for check, edge in zip(row['checks'], page['boundaries']):
        group = edge.get('interaction')
        if group:
            check['evidence'] = group['block']['first'] + ':1' if 'block' in group else group['commit']
    return row


def worker_round(exe, repo, run, tmp, monkeypatch):
    saved = read(run / 'plan.json')
    path = tmp / 'dispatch.json'
    save(path, dict(delivery_slug='service-health', round=saved['head'], instructions='只读', run_dir=str(run),
                    single_incremental=True, **{k: saved[k] for k in ('left', 'head', 'snapshot_digest', 'plan_sha256')}))
    slots = saved['plan']['slots']
    for i in range(1, len(slots) + 2):
        last = i > len(slots)
        kind = 'code-review-boundary' if last else 'code-review'
        if last:
            assert payload(stage(exe, repo, run))['result']['boundary_required']
        task = hub(repo, 'dispatch', '--kind', kind, '--slot', f'reviewer-{i}', '--external', 'all', '--payload-file', path)['task']
        worker = 'one'
        if last and len(slots) == 1:
            assert not invoke(repo, 'claim', '--worker-id', worker, '--role', 'reviewer', '--isolated').stdout
            worker = 'two'
        body = hub(repo, 'claim', '--worker-id', worker, '--role', 'reviewer', '--isolated')['shared']['payload']['packet']
        row = respond(body) if last else answer(body)
        payload(report(repo, dict(task, worker_id=worker), monkeypatch, body=json.dumps(row)))
        save(run / 'reports' / ('boundary.json' if last else f'r{i}.json'), row)
        hub(repo, 'release', *ids(task))


@pytest.mark.parametrize('changed,restored', [(1, 24), (1, 25), (26, 0), (0, 26)])
def test_real_fork_and_hub(python_exe, tmp_path, monkeypatch, changed, restored):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, restored)
    clear = load(repo, 'code_review')
    incoming(other, changed, restored)
    plan, opts = integrate(exe, repo, tmp_path)
    preview = payload(mdf(exe, 'review-prepare', '--repo', str(repo), *opts))['result']['plan']
    assert preview == plan['review_plan']
    assert preview['classification']['counts'] == dict(changed=changed, required_zero=restored, reference=0)
    run = full / 'next'
    payload(packet(exe, repo, run, *opts))
    actual = read(run / 'plan.json')['plan']
    assert actual['classification']['counts'] == dict(changed=changed, required_zero=0, reference=restored)
    assert actual['history_verified'] and actual['size']['files'] == changed + restored
    assert actual['size']['text_files'] == changed and len(actual['slots']) == 1
    assert actual['over_capacity_dimensions'] == (['text_files'] if changed == 26 else [])
    assert not (changed == 0 and actual['slots'][0]['paths'])
    if restored == 25:
        git(other, 'update-ref', 'refs/remotes/origin/develop', sha(repo))
        assert packet(exe, repo, tmp_path / 'empty', *opts).returncode
    worker_round(exe, repo, run, tmp_path, monkeypatch)
    result = payload(verify(exe, repo, run))['result']
    assert result['valid'] and result['history_verified'] and result['checked_head'] == sha(repo)
    assert load(repo, 'code_review') == clear
    consolidate(repo)
    if restored == 25:
        (run / 'verification.json').unlink()
        assert complete(exe, repo).returncode
        payload(verify(exe, repo, run))
    assert payload(complete(exe, repo))['completed']


def finish_pages(exe, repo, run, *, finding=False):
    for file in run.glob('shard-*.json'):
        row = answer(read(file))
        if finding and row['slot_id'] == 'r1':
            row['findings'] = [dict(id=f"r{read(file)['round_number']}-r1-f1", priority=2, path=row['paths'][0],
                                    line=1, trigger='输入', impact='错误', evidence=row['paths'][0] + ':1')]
        save(run / 'reports' / (row['slot_id'] + '.json'), row)
    if payload(stage(exe, repo, run))['result']['boundary_required']:
        page = read(run / 'boundary-packet.json')
        save(run / 'reports/boundary.json', respond(page))
    if finding:
        adjudicate(exe, repo, run)


def test_pre_left_nested_history_and_git_attributes(python_exe, tmp_path, monkeypatch):
    exe = python_exe
    other, repo, _ = started(exe, tmp_path)
    git(other, 'checkout', 'develop')
    fork = sha(other)
    for i in range(30):
        (other / f'src/old{i}.py').write_text('old\n')
    (other / 'AGENTS.md').write_text('旧规则\n')
    commit(other)
    merge(repo)
    (repo / 'src/own.py').write_text('own\n')
    commit(repo)
    full = tmp_path / 'full'
    payload(packet(exe, repo, full))
    finish_pages(exe, repo, full)
    assert payload(record(exe, repo, full))['result']['recorded']
    consolidate(repo)
    git(other, 'checkout', '-b', 'nested', fork)
    incoming(other, 1, 0)
    merge(other)
    git(other, 'branch', '-f', 'develop', sha(other))
    plan, opts = integrate(exe, repo, tmp_path)
    assert len(plan['review']['paths']) == 31 and 'rules_or_contract_changed' in plan['review']['reasons']
    assert plan['verify']['action'] == 'smart' and 'AGENTS.md' in plan['fact']['rules_changed']
    run = full / 'next'
    payload(packet(exe, repo, run, *opts))
    groups = read(run / 'plan.json')['plan']['classification']
    assert 'AGENTS.md' in read(run / 'shard-r1.json')['commit_evidence']['rule_paths']
    assert groups['counts'] == dict(changed=1, reference=30, required_zero=0)
    assert all(p['reasons'] == ['pre_left'] for p in groups['paths'] if p['kind'] == 'reference')
    worker_round(exe, repo, run, tmp_path, monkeypatch)
    assert payload(verify(exe, repo, run))['result']['history_verified']


@pytest.mark.parametrize('manual', [False, True])
def test_repair_next_chain_and_material_tail(python_exe, tmp_path, manual):
    exe = python_exe
    other, repo, root = prepare(exe, tmp_path, 1, manual=manual)
    for i in range(3):
        incoming(other, 1, 1, suffix=str(i))
        plan, opts = integrate(exe, repo, tmp_path)
        run = tmp_path / 'manual' if manual and not i else root / 'next'
        payload(packet(exe, repo, run, *opts))
        initial = read(run / 'plan.json')['plan']
        assert initial['history_verified'] == (not manual)
        assert initial['classification']['counts']['reference'] == int(not manual)
        finish_pages(exe, repo, run, finding=i == 0)
        root = run
        if not i:
            old = sha(repo)
            (repo / 'src/new00.py').write_text('fixed\n')
            commit(repo)
            root = run / 'repair'
            payload(packet(exe, repo, root, '--against', old, '--single-incremental'))
            repair = read(root / 'plan.json')['plan']
            assert not repair['boundaries'] and repair['assigned_previous_findings']['r1']
            finish_pages(exe, repo, root)
        (repo / 'GLOSSARY.md').write_text(f'术语 {i}\n')
        commit(repo)
        result = payload(verify(exe, repo, run))['result']
        assert result['valid'] and result['history_verified'] == (not manual)
        assert result['review_head'] != result['checked_head'] == sha(repo)
        consolidate(repo)
        assert payload(complete(exe, repo))['completed']
    if not manual:
        (tmp_path / 'full/next/reports/r1.json').unlink()
        incoming(other, 1, 1, suffix='more')
        assert mdf(exe, 'incremental-integration', '--repo', str(repo)).returncode


def test_strict_snapshot_and_index(python_exe, tmp_path):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 26)
    incoming(other, 0, 26, rules=True)
    plan, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    for bad in (dict(plan['review'], paths=[]), dict(plan['review'], interaction={}), dict(plan['review'], target_ref_oids={})):
        save(tmp_path / 'review.json', bad)
        assert packet(exe, repo, run, *opts).returncode
    assert not run.exists()
    save(tmp_path / 'review.json', plan['review'])
    payload(packet(exe, repo, run, *opts))
    actual = read(run / 'plan.json')['plan']
    assert actual['classification']['counts']['required_zero'] == 26 and len(actual['slots']) == 1
    finish_pages(exe, repo, run)
    index = next(f for f in run.glob('index-*.json') if len(read(f)['items']) > 1)
    original = read(index)
    save(index, dict(original, items=list(reversed(original['items']))))
    assert verify(exe, repo, run).returncode
    save(index, original)
    payload(verify(exe, repo, run))
    consolidate(repo)
    save(run / 'reports/r1.json', read(run / 'reports/r1.json'))
    assert complete(exe, repo).returncode and verify(exe, repo, run).returncode
    state = read(target_integration.state_path(repo, 'feature/service-health'))
    assert state['review_bound'] and not state.get('accepted_head')


@pytest.mark.parametrize('fork,upstream', [(False, False), (True, False), (True, True)])
def test_catchup_machine_gate(python_exe, tmp_path, fork, upstream):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 1)
    ledger = repo / 'changes/unreleased/service-health/objectives.md'
    before, after = ledger.read_text().split('- [ ] catch-up', 1)
    ledger.write_text(before.replace('- [ ]', '- [x]') + '- [ ] catch-up' + after)
    commit(repo)
    remote = tmp_path / 'origin.git'
    git(repo, 'clone', '--bare', str(repo), str(remote))
    git(repo, 'remote', 'add', 'origin', str(remote))
    peer = tmp_path / 'peer'
    git(repo, 'clone', str(remote), str(peer))
    incoming(peer, 1, 1)
    git(peer, 'push', 'origin', 'HEAD')
    if upstream:
        git(other, 'fetch', str(peer), 'HEAD:refs/heads/candidate')
        git(other, 'update-ref', 'refs/remotes/origin/develop', sha(peer))
    if fork:
        (repo / 'GLOSSARY.md').write_text('术语\n')
        commit(repo)
    plan = payload(mdf(exe, 'catch-up', '--repo', str(repo)))['plan']
    path = tmp_path / 'review.json'
    save(path, plan['review'])
    run = full / 'next'
    payload(packet(exe, repo, run, '--single-incremental', '--against', plan['base'], '--paths-file', str(path)))
    assert read(run / 'plan.json')['plan']['classification']['counts']['reference'] == int(upstream)
    finish_pages(exe, repo, run)
    assert complete(exe, repo, 'catch-up').returncode
    payload(verify(exe, repo, run))
    assert payload(complete(exe, repo, 'catch-up'))['completed']


def test_multipage_external_worker_and_replay(python_exe, tmp_path, monkeypatch):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 0, large_old=True)
    incoming(other, 101, 0)
    _, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    payload(packet(exe, repo, run, *opts))
    for file in run.glob('shard-*.json'):
        row = answer(read(file))
        for name in row['handoff_digest']:
            # 单槽下用 JSON 转义字符触发分页，保留原有的条数和字符数。
            row['handoff_digest'][name] = [f'src/new{i}.py:1 ' + '\x01' * 220 for i in range(30)]
        save(run / 'reports' / (row['id'] + '.json'), row)
    size = payload(stage(exe, repo, run))['result']['pages']
    assert size > 1
    path = tmp_path / 'dispatch.json'
    saved = read(run / 'plan.json')
    save(path, dict(delivery_slug='service-health', round='paged', instructions='逐页核对', run_dir=str(run),
                    single_incremental=True, **{k: saved[k] for k in ('left', 'head', 'snapshot_digest', 'plan_sha256')}))
    slot = 'reviewer-' + str(len(saved['plan']['slots']) + 1)
    task = hub(repo, 'dispatch', '--kind', 'code-review-boundary', '--slot', slot, '--external', 'all', '--payload-file', path)['task']
    claim = hub(repo, 'claim', '--worker-id', 'pages', '--role', 'reviewer')
    assert claim['shared']['payload']['packet']['total_pages'] == size
    rows = []
    for i in range(1, size + 1):
        page = read(run / f'boundary-{i}.json')
        previous = [dict(id=f['id'], state='not_applicable', evidence='tool.py:1') for f in page['assigned_previous_findings']]
        rows.append(dict(respond(page), page_index=i, previous_findings=previous))
    payload(report(repo, dict(task, worker_id='pages'), monkeypatch, body=json.dumps(dict(pages=rows))))
    assert invoke(repo, 'release', *ids(task)).returncode
    assert verify(exe, repo, run).returncode
    for i, row in enumerate(rows, 1):
        save(run / f'reports/boundary-{i}.json', row)
    hub(repo, 'release', *ids(task))
    assert 'adjudications.json' in verify(exe, repo, run).stderr
    adjudicate(exe, repo, run)
    payload(verify(exe, repo, run))
    summary = run / 'reports/boundary.json'
    assert len(read(summary)['checks']) == sum(len(row['checks']) for row in rows)
    save(summary, dict(read(summary), checks=[]))
    assert verify(exe, repo, run).returncode


@pytest.mark.parametrize('path', ['src/unreviewed.py', 'AGENTS.md', 'docs/system/tool.md'])
def test_material_gap_rejects_transient_change(python_exe, tmp_path, path):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 1)
    file = repo / path
    file.write_text('test\n')
    if path.endswith('.md') and '/' in path:
        file.chmod(0o755)
    commit(repo)
    git(repo, 'revert', '--no-edit', 'HEAD')
    consolidate(repo)
    incoming(other, 1, 1)
    integrated = mdf(exe, 'incremental-integration', '--repo', str(repo))
    if integrated.returncode:
        assert not read(target_integration.state_path(repo, 'feature/service-health')).get('review_binding')
        return
    plan = payload(integrated)['plan']
    path = tmp_path / 'review.json'
    save(path, plan['review'])
    opts = ('--single-incremental', '--against', plan['base'], '--paths-file', str(path))
    assert packet(exe, repo, full / 'next', *opts).returncode
    assert not read(target_integration.state_path(repo, 'feature/service-health')).get('review_binding')


def test_structural_and_binary_restore(python_exe, tmp_path):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 6)
    base = sha(other)
    (other / 'src/ref0.py').unlink()
    (other / 'src/ref1.py').rename(other / 'src/moved.py')
    (other / 'src/ref2.py').write_bytes(b'binary\0')
    (other / 'src/ref3.py').chmod(0o755)
    (other / 'src/ref4.py').unlink()
    (other / 'src/ref4.py').symlink_to('ref5.py')
    (other / 'src/ref5.py').write_text('new\n')
    commit(other)
    git(other, 'restore', '--source=' + base, '--', 'src')
    commit(other)
    _, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    payload(packet(exe, repo, run, *opts))
    actual = read(run / 'plan.json')['plan']['classification']
    # 两个移动端点均保留，包括仅在途中存在的 moved.py。
    assert actual['counts'] == dict(changed=0, required_zero=6, reference=1)
    assert {p['path'] for p in actual['paths'] if p['kind'] == 'required_zero'} == {'src/moved.py', *(f'src/ref{i}.py' for i in range(5))}
    assert actual['reference_groups'][0]['paths'] == ['src/ref5.py']
    finish_pages(exe, repo, run)
    payload(verify(exe, repo, run))


def test_git_batch_and_text_proof(python_exe, tmp_path, monkeypatch):
    from mdf_core.reviewing import git_evidence as evidence
    from mdf_core.foundation.errors import MDFError
    other, repo, _ = started(python_exe, tmp_path)
    (repo / 'src/binary').write_bytes(b'a' * 7999 + b'\0')
    (repo / 'src/plain').write_bytes(b'a' * 8000 + b'\0')
    (repo / '.gitattributes').write_text('src/bin binary\nsrc/ambiguous diff=custom\n')
    commit(repo)
    head = sha(repo)
    paths = ['src/bin', 'src/ambiguous', 'src/normal']
    attrs = evidence.attributes(repo, head, paths)
    assert [evidence.text_attributes(attrs[p]) for p in paths] == [False, False, True]
    binary, plain = [git(repo, 'rev-parse', 'HEAD:src/' + name).stdout.strip() for name in ('binary', 'plain')]
    assert evidence.binary_objects(repo, {binary, plain}) == {binary}
    with pytest.raises(MDFError):
        evidence.binary_objects(repo, {'0' * 40})
    base = sha(other)
    path = other / 'src/多 行.py'
    path.write_text('0')
    commit(other)
    # 仍逐次提交同一路径，待历史完整后一次取回所有 OID。
    for i in range(1, 100):
        path.write_text(str(i))
        git(other, 'commit', '-am', 'test: 提交当前阶段')
    commits = set(git(other, 'rev-list', f'{base}..HEAD').stdout.splitlines())
    assert len(commits) == 100
    calls = []
    run = evidence.subprocess.run

    def count(args, **kwargs):
        calls.append(args)
        return run(args, **kwargs)

    monkeypatch.setattr(evidence.subprocess, 'run', count)
    result = evidence.changes(repo, commits)
    assert len(calls) == 1 and set(result) == commits and all('src/多 行.py' in group for group in result.values())


def test_atomic_binding_and_pointer_loss(python_exe, tmp_path, monkeypatch):
    from mdf_core.reviewing import local_context
    from mdf_core.foundation.errors import MDFError
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 0)
    incoming(other, 26, 0)
    _, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    path = target_integration.state_path(repo, 'feature/service-health')
    original = read(path)
    write = local_context.write
    pointer = pointer_file(repo, read(repo / 'changes/unreleased/service-health/delivery.json'))
    value = read(pointer)
    pointer.unlink()
    assert packet(exe, repo, tmp_path / 'no-parent', *opts).returncode
    save(pointer, dict(value, instance='wrong'))
    assert packet(exe, repo, run, *opts).returncode
    save(pointer, value)

    def fail_last(file, body):
        if file.name == 'shard-r1.json':
            raise MDFError('注入末片写失败', code='fault')
        write(file, body)

    def race(file, body):
        if file.name == 'plan.json':
            save(path, dict(original, review_bound=True, review_binding={'run_dir': 'competitor'}))
        write(file, body)

    for inject in (fail_last, race):
        with monkeypatch.context() as patch:
            patch.setattr(local_context, 'write', inject)
            assert packet(exe, repo, run, *opts).returncode
        assert not run.exists()
        if inject is race:
            assert read(path)['review_binding']['run_dir'] == 'competitor'
            save(path, original)
        else:
            assert read(path) == original
    payload(packet(exe, repo, run, *opts))
    assert read(path)['review_binding']['plan_sha256'] == read(run / 'plan.json')['plan_sha256']


def test_bound_retry_and_superseding_implementation(python_exe, tmp_path):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 1)
    pointer = pointer_file(repo, read(repo / 'changes/unreleased/service-health/delivery.json'))
    original = read(pointer)
    state = target_integration.state_path(repo, 'feature/service-health')
    assert original['root'] == original['last'] == str(full)
    assert original['head'] == load(repo, 'code_review') == sha(repo)
    assert original['plan_sha256'] == read(full / 'plan.json')['plan_sha256']

    def check_binding(folder, summary, parent_sha, old_ids):
        current = read(state)
        saved = read(folder / 'plan.json')
        plan = saved['plan']
        shard = read(folder / 'shard-r1.json')
        assert read(pointer) == original and current['review_pointer'] == digest(original)
        assert current['review_bound'] and 'accepted_head' not in current
        assert saved['review_snapshot'] == current['review_snapshot']
        assert saved['head'] == current['review_snapshot']['head'] == sha(repo)
        assert summary['result']['snapshot_digest'] == saved['snapshot_digest'] == shard['snapshot_digest']
        assert summary['result']['plan_sha256'] == saved['plan_sha256'] == plan['plan_sha256'] == shard['plan_sha256']
        assert current['review_binding'] == dict(run_dir=str(folder), plan_sha256=saved['plan_sha256'],
                                                 parent_plan_sha256=parent_sha, snapshot_sha256=digest(saved['review_snapshot']))
        assert plan['history_verified'] and plan['parent_plan_sha256'] == parent_sha
        assert [f['id'] for items in plan['assigned_previous_findings'].values() for f in items] == old_ids
        assert [f['id'] for f in shard['assigned_previous_findings']] == old_ids
        return current, saved, shard

    incoming(other, 1, 1)
    first, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    pending = read(state)
    assert not pending['review_bound'] and not pending.get('review_binding')
    assert first['base'] == original['head'] and pending['review_pointer'] == digest(original)
    summary = payload(packet(exe, repo, run, *opts))
    bound, saved, shard = check_binding(run, summary, original['plan_sha256'], [])
    assert saved['review_snapshot']['merge']['commit'] == first['head']
    classification = saved['plan']['classification']
    assert classification['counts'] == dict(changed=1, required_zero=0, reference=1)
    assert sorted((p['path'], p['kind'], p['reasons']) for p in classification['paths']) == [
        ('src/new0.py', 'changed', ['git_delta']),
        ('src/ref0.py', 'reference', ['upstream_restore']),
    ]
    assert bound['review_snapshot'] == pending['review_snapshot']
    assert payload(packet(exe, repo, run, *opts)) == summary
    assert read(state) == bound and read(pointer) == original
    assert read(run / 'plan.json') == saved and read(run / 'shard-r1.json') == shard
    finish_pages(exe, repo, run, finding=True)
    old_ids = ['r2-r1-f1']
    assert [f['id'] for f in read(run / 'reports/r1.json')['findings']] == old_ids
    verified = payload(verify(exe, repo, run))['result']
    assert verified['valid'] and verified['history_verified'] and verified['checked_head'] == first['head']
    prior = read(state)
    (repo / 'src/extra.py').write_text('extra\n')
    commit(repo)
    consolidate(repo)

    def check_stale(failed):
        assert failed.returncode and 'invalid_review_report' in failed.stderr
        assert '材料区间夹带其他文件' in failed.stderr and 'src/extra.py' in failed.stderr
        assert read(state) == prior and read(run / 'verification.json') == verified and read(pointer) == original

    check_stale(complete(exe, repo))
    check_stale(verify(exe, repo, run))
    replacement, opts = integrate(exe, repo, tmp_path)
    assert replacement['base'] == first['base'] and 'src/extra.py' in replacement['review']['paths']
    pending = read(state)
    assert not pending['review_bound'] and not pending.get('review_binding')
    assert all(pending['superseded'][key] == value for key, value in prior['review_binding'].items())
    failed = complete(exe, repo)
    assert failed.returncode and '本轮合流须完成绑定复核' in failed.stderr
    assert read(state) == pending and read(pointer) == original
    next_run = run / 'next'
    updated = payload(packet(exe, repo, next_run, *opts))
    assert updated['result']['plan_sha256'] != verified['plan_sha256']
    _, rebound, _ = check_binding(next_run, updated, verified['plan_sha256'], old_ids)
    # 父链仍已验证，但新增实现后的 HEAD 不再是原双亲合流提交。
    assert rebound['review_snapshot']['merge'] is None
    classification = rebound['plan']['classification']
    assert classification['counts'] == dict(changed=2, required_zero=1, reference=0)
    assert sorted((p['path'], p['kind'], p['reasons']) for p in classification['paths']) == [
        ('src/extra.py', 'changed', ['git_delta']),
        ('src/new0.py', 'changed', ['git_delta']),
        ('src/ref0.py', 'required_zero', ['topology_unverified']),
    ]
    finish_pages(exe, repo, next_run)
    assert [(f['id'], f['state']) for f in read(next_run / 'reports/r1.json')['previous_findings']] == [('r2-r1-f1', 'resolved')]
    result = payload(verify(exe, repo, next_run))['result']
    assert result['valid'] and result['history_verified'] and result['checked_head'] == replacement['head']
    assert payload(complete(exe, repo))['completed']
    assert read(state)['accepted_head'] == replacement['head'] and read(pointer) == original


@pytest.mark.parametrize('external', [False, True])
def test_standard_boundary_fallback_or_native(python_exe, tmp_path, monkeypatch, external):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 25)
    incoming(other, 1, 25)
    _, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    payload(packet(exe, repo, run, *opts))
    plan = read(run / 'plan.json')
    path = tmp_path / 'payload.json'
    save(path, dict(delivery_slug='service-health', round='small', instructions='只读', run_dir=str(run), single_incremental=True,
                    **{k: plan[k] for k in ('left', 'head', 'snapshot_digest', 'plan_sha256')}))
    args = ['--payload-file', path]
    task = hub(repo, 'dispatch', '--kind', 'code-review', '--slot', 'reviewer-1', '--external', 'all', *args)['task']
    claim = ['--role', 'reviewer', '--worker-id', 'one', '--isolated']
    row = answer(hub(repo, 'claim', *claim)['shared']['payload']['packet'])
    payload(report(repo, dict(task, worker_id='one'), monkeypatch, body=json.dumps(row)))
    save(run / 'reports/r1.json', row)
    hub(repo, 'release', *ids(task))
    payload(stage(exe, repo, run))
    mode = ['--external', 'all'] if external else ['--auto']
    task = hub(repo, 'dispatch', '--kind', 'code-review-boundary', '--slot', 'reviewer-2', *mode, *args)['task']
    if external:
        assert not invoke(repo, 'claim', *claim).stdout
        task = hub(repo, 'fallback', '--task', task['task_id'], '--expected-attempt', 1, '--reason', '无独立 Worker', '--confirm')
    assert task['worker_id'] == 'native'
    row = respond(read(run / 'boundary-packet.json'))
    save(run / 'reports/boundary.json', row)
    payload(report(repo, task, monkeypatch, body=json.dumps(row)))
    hub(repo, 'release', *ids(task))
    assert payload(verify(exe, repo, run))['result']['valid']


def test_local_merge_absorbed_later_and_reversed_order(python_exe, tmp_path):
    from mdf_core.reviewing.git_evidence import topology
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 2)
    git(other, 'checkout', '-b', 'side')
    incoming(other, 0, 1)
    git(repo, 'merge', '--no-ff', '--no-edit', 'side')
    git(other, 'checkout', 'develop')
    git(other, 'merge', '--no-ff', '--no-edit', 'side')
    incoming(other, 1, 2)
    plan, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    payload(packet(exe, repo, run, *opts))
    saved = read(run / 'plan.json')
    assert saved['plan']['classification']['counts'] == dict(changed=1, required_zero=2, reference=0)
    snap = saved['review_snapshot']
    pair = snap['merge']
    reversed_pair = dict(pair, before=pair['other'], other=pair['before'])
    assert not topology(repo, dict(snap, base=pair['before'], merge=reversed_pair), plan['review'])


def test_conflict_chooses_left(python_exe, tmp_path):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 1)
    (other / 'src/own.py').write_text('their version\n')
    commit(other)
    assert mdf(exe, 'incremental-integration', '--repo', str(repo)).returncode
    git(repo, 'checkout', '--ours', 'src/own.py')
    commit(repo)
    plan, opts = integrate(exe, repo, tmp_path)
    assert 'src/own.py' in plan['review']['merges'][0]['resolution_paths']
    run = full / 'next'
    payload(packet(exe, repo, run, *opts))
    saved = read(run / 'plan.json')
    assert saved['review_snapshot']['merge']['commit'] == sha(repo)
    assert saved['plan']['classification']['counts'] == dict(changed=0, required_zero=1, reference=0)
    finish_pages(exe, repo, run)
    payload(verify(exe, repo, run))


def test_dirty_and_unbound_manual_plan(python_exe, tmp_path):
    _, repo, _ = started(python_exe, tmp_path)
    file = tmp_path / 'partial.json'
    save(file, dict(paths=['src/service.py'], interaction={'upstream': ['src/service.py']}, history_verified=True))
    (repo / 'src/dirty.py').write_text('change\n')
    plan = payload(mdf(python_exe, 'review-prepare', '--repo', str(repo), '--against', sha(repo), '--paths-file', str(file)))['result']['plan']
    assert not plan['history_verified'] and not plan['review_snapshot_sha256']
    assert plan['classification']['paths'][0]['reasons'] == ['dirty']


def test_pre_left_binary_attribute_and_special_file(python_exe, tmp_path):
    exe = python_exe
    other, repo, _ = started(exe, tmp_path)
    git(other, 'checkout', 'develop')
    (other / '.gitattributes').write_text('src/attr.py binary\nsrc/unknown.py diff=custom\n')
    commit(other)
    # 先固定属性，让本轮嵌套的普通提交只引入路径。
    fork = sha(other)
    for name in ('attr', 'text', 'unknown'):
        (other / f'src/{name}.py').write_text('ordinary text\n')
    (other / 'src/nul.py').write_bytes(b'a' * 7999 + b'\0')
    (other / 'src/link.py').symlink_to('text.py')
    commit(other)
    merge(repo)
    (repo / 'src/own.py').write_text('own\n')
    commit(repo)
    full = tmp_path / 'full'
    payload(packet(exe, repo, full))
    finish_pages(exe, repo, full)
    assert payload(record(exe, repo, full))['result']['recorded']
    consolidate(repo)
    git(other, 'checkout', '-b', 'nested-files', fork)
    incoming(other, 1, 0)
    merge(other)
    git(other, 'branch', '-f', 'develop', sha(other))
    increment, opts = integrate(exe, repo, tmp_path)
    link = 'src/link.py'
    assert link in increment['review']['paths'] and link in increment['verify']['paths']
    fact = increment['fact']
    assert fact['action'] == 'audit' and link in fact['implementation']
    assert fact['path_inputs']['implementation'] == sorted(set(fact['implementation']) - {link})
    run = full / 'next'
    payload(packet(exe, repo, run, *opts))
    plan = read(run / 'plan.json')['plan']
    row, = (item for item in plan['classification']['paths'] if item['path'] == link)
    assert row['kind'] == 'required_zero' and 'non_text_or_structural' in row['reasons']
    assert plan['classification']['counts'] == dict(changed=1, required_zero=4, reference=1)
    assert plan['classification']['reference_groups'][0]['paths'] == ['src/text.py']
    assert plan['size']['text_files'] == 3
    assert {b['path'] for b in plan['slots'][0]['binary']} == {'src/nul.py', 'src/attr.py'}
    finish_pages(exe, repo, run)
    assert payload(verify(exe, repo, run))['result']['valid']


def test_record_without_run_or_failed_record_cannot_authorize(python_exe, tmp_path):
    exe = python_exe
    _, repo, root = prepare(exe, tmp_path, 0)
    pointer = pointer_file(repo, read(repo / 'changes/unreleased/service-health/delivery.json'))
    original = read(pointer)
    args = ['review-record', '--repo', str(repo), '--against', read(root / 'plan.json')['left'], '--head', sha(repo)]
    assert payload(mdf(exe, *args, '--failed'))['result']['reason'] == 'invalidated'
    assert not pointer.exists()
    assert payload(record(exe, repo, root))['result']['recorded']
    assert read(pointer) == original
    (repo / 'src/more.py').write_text('more\n')
    commit(repo)
    result = payload(mdf(exe, 'review-record', '--repo', str(repo), '--against', original['head'], '--head', sha(repo)))['result']
    assert result == dict(recorded=False, reason='run_dir_required')
    assert read(pointer) == original and load(repo, 'code_review') == original['head']


def test_completion_requires_actual_files_and_bound_state(python_exe, tmp_path):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 1)
    incoming(other, 1, 1)
    _, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    payload(packet(exe, repo, run, *opts))
    finish_pages(exe, repo, run)
    payload(verify(exe, repo, run))
    consolidate(repo)
    state = target_integration.state_path(repo, 'feature/service-health')
    initial = read(state)
    state.rename(state.with_suffix('.missing'))
    assert complete(exe, repo).returncode and not state.exists()
    state.with_suffix('.missing').rename(state)
    for file in (run / 'reports/r1.json', run / 'reports/boundary.json', run / 'verification.json', run):
        moved = file.with_suffix('.missing')
        file.rename(moved)
        assert complete(exe, repo).returncode and read(state) == initial
        moved.rename(file)
    for field in ('review_binding', 'review_bound', 'review_snapshot'):
        save(state, {k: v for k, v in initial.items() if k != field})
        assert complete(exe, repo).returncode and 'accepted_head' not in read(state)
    save(state, initial)
    assert payload(complete(exe, repo))['completed']


def test_continuous_repairs_and_plan_identity(python_exe, tmp_path):
    from mdf_core.reviewing.local_context import prepare_run
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 1)
    incoming(other, 1, 1)
    plan, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    request = dict(against=plan['base'], frozen=plan['review'], single=True, force=False, waive=False, initial_base=None)
    _, before = prepare_run(repo, run, request)
    assert not run.exists()
    payload(packet(exe, repo, run, *opts))
    assert before == read(run / 'plan.json')
    finish_pages(exe, repo, run, finding=True)
    last = run
    for i in range(2):
        previous = sha(repo)
        (repo / 'src/new0.py').write_text(f'fix {i}\n')
        commit(repo)
        last = last / 'repair'
        payload(packet(exe, repo, last, '--against', previous, '--single-incremental'))
        assert read(last / 'plan.json')['history_verified']
        finish_pages(exe, repo, last, finding=i == 0)
    result = payload(verify(exe, repo, run))['result']
    assert result['review_head'] == result['checked_head'] == sha(repo)
    (run / 'repair/reports/r1.json').unlink()
    assert verify(exe, repo, run).returncode


@pytest.mark.parametrize('failed', [False, True])
def test_material_tail_after_other_worktree_advances_clear(python_exe, tmp_path, failed):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 25)
    ledger = read(repo / 'changes/unreleased/service-health/delivery.json')
    own = pointer_file(repo, ledger)
    assert read(own)['head'] == load(repo, 'code_review') == sha(repo)

    peer = tmp_path / 'peer'
    git(repo, 'worktree', 'add', '-b', 'feature/peer', str(peer), 'develop')
    data = dict(ledger, branch='feature/peer', slug='peer', start_commit=sha(peer))
    write_json(peer / 'changes/unreleased/peer/delivery.json', data)
    (peer / 'src/peer.py').write_text('peer\n')
    commit(peer)
    root = tmp_path / 'peer-run'
    payload(packet(exe, peer, root, '--force'))
    save(root / 'reports/r1.json', answer(read(root / 'shard-r1.json')))
    assert payload(record(exe, peer, root))['result']['recorded']
    theirs = pointer_file(peer, data)
    original = theirs.read_bytes()
    assert theirs != own and load(repo, 'code_review') == sha(peer)

    # 本实例普通增量的父轮与端点也不能漂移到另一个分支。
    preview = payload(mdf(exe, 'review-prepare', '--repo', str(repo)))['result']
    assert preview['left'] == read(own)['head'] and not preview['skip_review']
    skipped = payload(packet(exe, repo, full / 'next'))['result']
    assert skipped['skip_review'] is True and skipped['parent'] == read(own)
    assert skipped['prior_clear'] == read(own)['head'] and not (full / 'next').exists()
    assert load(repo, 'code_review') == sha(peer) and theirs.read_bytes() == original
    assert packet(exe, repo, tmp_path / 'unrelated').returncode
    (repo / 'changes/unreleased/service-health/verification-report.json').write_text('{}')
    commit(repo)
    consolidate(repo)
    if failed:
        result = payload(mdf(exe, 'review-record', '--repo', str(repo), '--against', ledger['start_commit'], '--head', sha(repo), '--failed'))['result']
        assert result == dict(recorded=False, reason='scope_changed')
    assert theirs.read_bytes() == original and load(repo, 'code_review') == sha(peer)
    incoming(other, 1, 25)
    _, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    result = packet(exe, repo, run, *opts)
    if failed:
        assert result.returncode, read(run / 'plan.json')['plan']['classification']['counts']
        assert not own.exists() and not (run / 'plan.json').exists()
        assert 'review_binding' not in read(target_integration.state_path(repo, ledger['branch']))
    else:
        payload(result)
        plan = read(run / 'plan.json')['plan']
        assert plan['history_verified'] and plan['classification']['counts'] == dict(changed=1, required_zero=0, reference=25)
        # 另一实例在派发后更新 clear，已绑定的合流仍按原始端点续办。
        (peer / 'src/peer.py').write_text('updated\n')
        commit(peer)
        update = root / 'next'
        payload(packet(exe, peer, update))
        finish_pages(exe, peer, update)
        assert payload(record(exe, peer, update))['result']['recorded']
        assert load(repo, 'code_review') == sha(peer)
        assert payload(packet(exe, repo, run, *opts))['result']['plan_sha256'] == plan['plan_sha256']
        finish_pages(exe, repo, run)
        assert payload(verify(exe, repo, run))['result']['history_verified']


@pytest.mark.parametrize('path,reason', [('src/own.py', 'scope_changed'), ('AGENTS.md', 'rules_changed')])
def test_failure_on_changed_content_preserves_prior_run(python_exe, tmp_path, path, reason):
    _, repo, full = prepare(python_exe, tmp_path, 0)
    pointer = pointer_file(repo, read(repo / 'changes/unreleased/service-health/delivery.json'))
    original = pointer.read_bytes()
    clear = sha(repo)
    (repo / path).write_text('changed\n')
    commit(repo)
    result = mdf(python_exe, 'review-record', '--repo', str(repo), '--against', read(full / 'plan.json')['left'], '--head', sha(repo), '--failed')
    assert payload(result)['result'] == dict(recorded=False, reason=reason)
    assert pointer.read_bytes() == original and load(repo, 'code_review') == clear


def test_local_side_merged_before_review_then_absorbed(python_exe, tmp_path):
    exe = python_exe
    other, repo, _ = started(exe, tmp_path)
    git(other, 'checkout', '-b', 'side', 'develop')
    (other / 'src/side.py').write_text('local\n')
    commit(other)
    git(repo, 'merge', '--no-ff', '--no-edit', 'side')
    full = tmp_path / 'full'
    payload(packet(exe, repo, full))
    finish_pages(exe, repo, full)
    assert payload(record(exe, repo, full))['result']['recorded']
    consolidate(repo)
    git(other, 'checkout', 'develop')
    incoming(other, 1, 0)
    git(other, 'merge', '--no-ff', '--no-edit', 'side')
    _, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    original = read(full / 'plan.json')
    save(full / 'plan.json', dict(original, target_ref_oids={'refs/heads/develop': sha(other)}))
    assert packet(exe, repo, run, *opts).returncode and not run.exists()
    save(full / 'plan.json', original)
    payload(packet(exe, repo, run, *opts))
    entries = read(run / 'plan.json')['plan']['classification']['paths']
    side = next(p for p in entries if p['path'] == 'src/side.py')
    assert side['kind'] == 'required_zero' and 'local_touch' in side['reasons'], side


def test_reverted_external_contract_requires_boundary(python_exe, tmp_path):
    exe = python_exe
    other, repo, _ = started(exe, tmp_path)
    config = repo / '.mdf/modules.yaml'
    config.write_text(config.read_text().replace('    ignore: []', '    contracts: ["docs/schema.json"]\n    ignore: []'))
    (repo / 'src/own.py').write_text('own\n')
    commit(repo)
    full = tmp_path / 'full'
    payload(packet(exe, repo, full))
    finish_pages(exe, repo, full)
    assert payload(record(exe, repo, full))['result']['recorded']
    consolidate(repo)
    git(other, 'checkout', 'develop')
    contract = other / 'docs/schema.json'
    contract.write_text('{}')
    commit(other)
    contract.unlink()
    incoming(other, 1, 0)
    _, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    payload(packet(exe, repo, run, *opts))
    plan = read(run / 'plan.json')['plan']
    assert 'docs/schema.json' not in plan['integration']['paths'] and not plan['contract_changes']
    assert any(e['kind'] == 'contract_change' and e['contract'] == 'docs/schema.json' for e in plan['boundaries'])
    finish_pages(exe, repo, run)
    assert payload(verify(exe, repo, run))['result']['valid']
