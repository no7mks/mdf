"""验父后的空轮只返回证据，原位置仍可派发和验收。"""
from concurrent.futures import ThreadPoolExecutor
import subprocess

import pytest

from conftest import skill_dir
from mdf_core.hub.store import hub_root, transaction
from mdf_core.lifecycle import catchup, target_integration
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.lifecycle.pull_finish import finish_lock
from mdf_core.reviewing import attempt, local_context, superseded
from mdf_core.reviewing.history import pointer_file
from mdf_core.reviewing.rechecks import chain_path
from mdf_core.workspace import clear_commits
from mdf_test_support import git, mdf, patch_module_command, payload
from support_delivery import commit
from support_github_flow import error_of
from test_incremental_plan import started
from test_review_integration import complete, finish_pages, prepare, verify
from test_review_recheck import (fact_branch, finish, integrate, packet, pointer, prepare_materials,
                                 read, record, reviewed, save, sha)


CONTROL = {'output_dir', 'stage', 'skip_review', 'files'}
COMMON = CONTROL | {'plan_sha256', 'snapshot_digest'}
BRANCH = 'feature/service-health'


def evidence(*paths):
    return {p: (p.read_bytes(), p.stat().st_mtime_ns) for path in paths
            for p in (path.rglob('*') if path.is_dir() else [path]) if p.is_file() and not p.is_symlink()}


def shards(exe, repo, root, *opts, skip=False):
    value = payload(packet(exe, repo, root, *opts))
    assert value['ok'] is True and value['operation'] == 'review-packet'
    result = value['result']
    assert result['stage'] == 'shards' and result['output_dir'] == str(root.resolve())
    assert result['skip_review'] is skip
    keys = COMMON.copy()
    if skip:
        keys.update(('plan', 'left', 'head', 'dirty', 'rules_sha256', 'delivery', 'parent', 'request',
                     'prior_clear', 'context_file', 'context_sha256', 'review_snapshot'))
        if '--against' not in opts:
            keys.update(('target_ref_oids', 'complete_history'))
        assert result['files'] == [] and result['dirty'] is False
        assert result['context_file'] is result['context_sha256'] is None
        assert not root.exists() or not list(root.iterdir())
        plan = result['plan']
        assert plan['mode'] == 'skip' and plan['slots'] == [] and not any(plan['assigned_previous_findings'].values())
        assert all(result[k] == plan[k] for k in ('head', 'left', 'rules_sha256', 'dirty', 'plan_sha256'))
        assert result['plan_sha256'] == digest({k: v for k, v in plan.items() if k != 'plan_sha256'})
        assert result['head'] == sha(repo) and result['snapshot_digest'] == local_context.snapshot(repo)
        parent = result['parent']
        if parent:
            assert plan['parent_receipts_sha256'] == parent.get('verification', parent)['receipts_sha256']
    else:
        assert result['files'] == ['shard-r1.json']
        saved = read(root / 'plan.json')
        assert saved['plan']['mode'] != 'skip'
        assert all(result[k] == saved[k] for k in ('plan_sha256', 'snapshot_digest'))
    assert set(result) == keys
    return result


def twice(exe, repo, root, *opts):
    first = shards(exe, repo, root, *opts, skip=True)
    assert shards(exe, repo, root, *opts, skip=True) == first
    return first


@pytest.mark.parametrize('empty,skips', [(False, False), (False, True), (True, True)])
@pytest.mark.parametrize('change', ['append', 'modify'])
def test_skip_then_same_path(python_exe, tmp_path, empty, skips, change):
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    data = read(ledger / 'delivery.json')
    old = pointer(repo, ledger)
    root = full / 'next'
    if empty:
        root.mkdir()
    state = (full, pointer_file(repo, data), chain_path(repo, data, digest(old)), clear_commits.state_file(repo))
    prior = evidence(*state)
    if skips:
        before = twice(exe, repo, root)
        assert before['delivery'] == attempt.identity(repo, data) and before['parent'] == old
        assert before['request'] == dict(initial_base=None, force=False, waive=False, against=None, single=False, frozen=None)
        assert before['prior_clear'] == before['left'] == old['head']
        assert before['review_snapshot'] is None and 'parent_plan_sha256' not in before['plan']
        assert root.exists() == empty
        against = shards(exe, repo, root, '--against', old['head'][:12], skip=True)
        assert against['request'] == dict(before['request'], against=old['head']) and against['prior_clear'] == old['head']
        assert root.exists() == empty and evidence(*state) == prior
        with finish_lock(repo):
            independent = payload(packet(exe, repo, tmp_path / 'solo', '--against', old['head']))['result']
            assert 'skip_review' not in independent
    (repo / 'src/own.py').write_text('own\nextra\n' if change == 'append' else 'changed\n')
    commit(repo)
    result = shards(exe, repo, root)
    saved = read(root / 'plan.json')
    assert saved['parent'] == old and saved['plan']['round_number'] == 2
    if skips:
        assert saved['plan']['round_number'] == before['plan']['round_number']
    assert read(root / 'shard-r1.json')['paths'] == ['src/own.py']
    finish(exe, repo, root)
    receipts = evidence(root)
    assert shards(exe, repo, root) == result and evidence(root) == receipts
    assert payload(record(exe, repo, root))['result']['recorded']
    fresh = pointer(repo, ledger)
    assert fresh['last'] == str(root) and fresh['head'] == clear_commits.load(repo, 'code_review') == sha(repo)
    assert read(chain_path(repo, data, digest(fresh)))['links'] == []
    assert read(chain_path(repo, data, digest(old)))['archived']


@pytest.mark.parametrize('skips', [False, True])
def test_repair_and_verify_recheck(python_exe, tmp_path, skips):
    exe = python_exe
    _, repo, ledger = started(exe, tmp_path)
    patch_module_command(repo, 'smoke', lambda cmd: cmd + " && grep -qx 'value = 2' src/own.py")
    (repo / 'src/own.py').write_text('value = 1\n')
    commit(repo)
    full = tmp_path / 'full'
    assert 'skip_review' not in payload(packet(exe, repo, full))['result']
    finish(exe, repo, full)
    before = evidence(full)
    repair = full / 'repair'
    left = sha(repo)
    assert packet(exe, repo, repair, '--single-incremental', '--against', left).returncode
    assert not repair.exists() and evidence(full) == before
    assert payload(record(exe, repo, full))['result']['recorded']
    initial = pointer(repo, ledger)
    root = full / 'next'
    if skips:
        twice(exe, repo, root)
    opts = ('--verify-recheck', '--single-incremental', '--against', left)
    assert packet(exe, repo, root, *opts).returncode and not root.exists()
    args = ('verify', '--repo', str(repo), '--scope', 'branch')
    red = mdf(exe, *args)
    assert red.returncode and 'smoke' in red.stderr
    (repo / 'src/own.py').write_text('value = 2\n')
    payload(mdf(exe, *args))
    commit(repo)
    shards(exe, repo, root, *opts)
    assert read(root / 'shard-r1.json')['paths'] == ['src/own.py']
    finish(exe, repo, root)
    for _ in range(2):
        assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['valid']
    chain = chain_path(repo, read(ledger / 'delivery.json'), digest(initial))
    assert len(read(chain)['links']) == 1 and pointer(repo, ledger) == initial
    assert clear_commits.load(repo, 'code_review') == left
    nxt = root / 'next'
    explicit = shards(exe, repo, nxt, '--against', sha(repo), skip=True)
    assert explicit['parent']['head'] == left and explicit['parent']['link']['checked_head'] == sha(repo)
    assert explicit['parent']['rechecks'] == read(chain)['links']
    shards(exe, repo, nxt)
    assert read(nxt / 'plan.json')['left'] == left
    finish(exe, repo, nxt)
    assert payload(record(exe, repo, nxt))['result']['recorded']
    assert read(chain)['archived'] and pointer(repo, ledger)['last'] == str(nxt)


def ready(repo, ledger):
    path = ledger / 'objectives.md'
    before, after = path.read_text().split('- [ ] catch-up', 1)
    path.write_text(before.replace('- [ ]', '- [x]') + '- [ ] catch-up' + after)
    commit(repo)


def freeze_sync(exe, repo, tmp):
    plan = payload(mdf(exe, 'catch-up', '--repo', str(repo)))['plan']
    path = tmp / 'review.json'
    save(path, plan['review'])
    return plan, ('--single-incremental', '--against', plan['base'], '--paths-file', str(path))


@pytest.mark.parametrize('kind', ['fast-forward', 'merge', 'target'])
@pytest.mark.parametrize('skips', [False, True])
def test_real_integration_after_skip(python_exe, tmp_path, kind, skips):
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    root = full / 'next'
    if skips:
        twice(exe, repo, root)
    if kind == 'target':
        fact_branch(exe, repo, ledger)
        prepare_materials(exe, repo, ledger)
        payload(mdf(exe, 'consolidate', '--repo', str(repo)))
        peer = tmp_path / 'repo'
        git(peer, 'checkout', '-q', 'develop')
        module, command = target_integration, 'incremental-integration'
    else:
        ready(repo, ledger)
        remote = tmp_path / 'origin.git'
        git(repo, 'clone', '--bare', str(repo), str(remote))
        git(repo, 'remote', 'add', 'origin', str(remote))
        peer = tmp_path / 'peer'
        git(repo, 'clone', str(remote), str(peer))
        module, command = catchup, 'catch-up'
    (peer / 'src/peer.py').write_text('value = 1\n')
    commit(peer)
    if kind == 'target':
        git(peer, 'checkout', '-q', 'master')
    else:
        git(peer, 'push', 'origin', 'HEAD')
        if kind == 'merge':
            (repo / 'GLOSSARY.md').write_text('术语\n')
            commit(repo)
    base = sha(repo)
    plan, opts = (integrate if kind == 'target' else freeze_sync)(exe, repo, tmp_path)
    assert plan['base'] == base and plan['head'] == sha(repo)
    path = module.state_path(repo, BRANCH)
    assert read(path)['review_bound'] is False
    assert packet(exe, repo, root).returncode and not root.exists()
    first = shards(exe, repo, root, *opts)
    assert read(root / 'shard-r1.json')['paths'] == ['src/peer.py']
    saved = read(root / 'plan.json')
    assert saved['request']['frozen'] == plan['review'] and saved['parent']['last'] == str(full)
    assert read(path)['review_binding'] == attempt.binding(root, saved)
    finish_pages(exe, repo, root)
    before = evidence(root, path)
    assert shards(exe, repo, root, *opts) == first and evidence(root, path) == before
    assert payload(verify(exe, repo, root))['result']['valid']
    if kind == 'target':
        payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))
    assert payload(complete(exe, repo, command))['completed']


def unbound(exe, repo, root, path, plan, opts):
    state = read(path)
    assert plan['review']['action'] == 'skip' and state['review_bound'] is False
    assert 'review_binding' not in state
    prior = evidence(path)
    result = twice(exe, repo, root, *opts)
    assert result['review_snapshot'] == state['review_snapshot']
    assert result['request'] == dict(against=plan['base'], single=True, frozen=plan['review'], force=False, waive=False, initial_base=None)
    assert result['prior_clear'] is None
    assert result['left'] == plan['base'] and result['head'] == plan['head']
    assert verify(exe, repo, root).returncode and not root.exists()
    assert evidence(path) == prior
    return result


@pytest.mark.parametrize('manual,dispatch,advance', [
    (False, False, False), (False, True, False), (True, False, False), (True, True, False), (False, True, True),
])
def test_unbound_fact_then_target(python_exe, tmp_path, manual, dispatch, advance):
    exe = python_exe
    if manual:
        _, repo, ledger = started(exe, tmp_path)
        (repo / 'src/own.py').write_text('own\n')
        (ledger / 'code-review.md').write_text('结论通过\n已采纳：无\n未解决：无\n')
        items = ledger / 'objectives.md'
        items.write_text(items.read_text().replace('- [ ] verify branch', '- [x] code-review\n- [ ] verify branch'))
        commit(repo)
        root = tmp_path / 'independent'
    else:
        repo, ledger, full = reviewed(exe, tmp_path)
        root = full / 'next'
    fact_branch(exe, repo, ledger)
    prepare_materials(exe, repo, ledger)
    payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    other = tmp_path / 'repo'
    git(other, 'checkout', '-q', 'develop')
    doc = 'docs/system/interfaces/api.md'
    page = other / doc
    page.write_text(page.read_text().replace('返回布尔值', '返回 `True`'))
    commit(other)
    git(other, 'checkout', '-q', 'master')
    plan, opts = integrate(exe, repo, tmp_path)
    path = target_integration.state_path(repo, BRANCH)
    assert plan['fact']['action'] == 'audit' and plan['verify']['action'] == 'skip'
    if dispatch:
        result = unbound(exe, repo, root, path, plan, opts)
        if manual:
            assert result['parent'] is result['plan']['parent_plan_sha256'] is None
        else:
            assert result['plan']['parent_plan_sha256'] == result['parent']['last_plan_sha256']
    audited = mdf(exe, 'fact-audit', '--repo', str(repo), '--scope', 'paths', '--document-path', doc)
    assert audited.returncode == 0, audited.stderr
    payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))
    if not advance:
        assert payload(complete(exe, repo))['completed']
        return
    git(other, 'checkout', '-q', 'develop')
    (other / 'src/peer.py').write_text('value = 2\n')
    commit(other)
    git(other, 'checkout', '-q', 'master')
    later, opts = integrate(exe, repo, tmp_path)
    assert later['base'] == plan['base']
    shards(exe, repo, root, *opts)
    assert read(path)['review_bound'] is True
    finish_pages(exe, repo, root)
    assert payload(verify(exe, repo, root))['result']['valid']


@pytest.mark.parametrize('manual,dispatch', [(False, False), (False, True), (True, False), (True, True)])
def test_unbound_catchup_and_occupancy(python_exe, tmp_path, manual, dispatch):
    exe = python_exe
    _, repo, full = prepare(exe, tmp_path, 0, manual=manual)
    ready(repo, repo / 'changes/unreleased/service-health')
    plan, opts = freeze_sync(exe, repo, tmp_path)
    path = catchup.state_path(repo, BRANCH)
    root = tmp_path / 'standalone' if manual else full / 'next'
    if not dispatch:
        assert read(path)['review_bound'] is False and plan['review']['action'] == 'skip'
        assert payload(complete(exe, repo, 'catch-up'))['completed']
        return
    journal = root.parent / '.review-switch.json'
    journal.symlink_to(tmp_path / 'missing')
    if not manual:
        assert packet(exe, repo, root, *opts).returncode and not root.exists()
        journal.unlink()
    result = unbound(exe, repo, root, path, plan, opts)
    if manual:
        assert result['parent'] is None and result['plan']['parent_plan_sha256'] is None
        assert 'parent_receipts_sha256' not in result['plan'] and result['plan']['history_verified'] is False
    else:
        assert result['parent']['last'] == str(full)
    state = read(path)
    for extra in ({'review_bound': True}, {'review_bound': 0}, {'review_binding': None}, {'superseded': None}):
        save(path, dict(state, **extra))
        before = evidence(path)
        assert packet(exe, repo, root, *opts).returncode and not root.exists()
        assert before == evidence(path)
    save(path, state)
    occupied(exe, repo, tmp_path, root, opts)
    assert read(path) == state
    assert payload(complete(exe, repo, 'catch-up'))['completed']
    remote = tmp_path / 'origin.git'
    git(repo, 'clone', '--bare', str(repo), str(remote))
    git(repo, 'remote', 'add', 'origin', str(remote))
    peer = tmp_path / 'peer'
    git(repo, 'clone', str(remote), str(peer))
    (peer / 'src/peer.py').write_text('peer\n')
    commit(peer)
    git(peer, 'push', 'origin', 'HEAD')
    _, opts = freeze_sync(exe, repo, tmp_path)
    shards(exe, repo, root, *opts)
    assert read(path)['review_bound'] is True
    finish_pages(exe, repo, root)
    assert payload(verify(exe, repo, root))['result']['valid']
    assert payload(complete(exe, repo, 'catch-up'))['completed']


def occupied(exe, repo, tmp, root, opts):
    alias = tmp / 'alias'
    alias.symlink_to(root.parent, target_is_directory=True)
    assert packet(exe, repo, alias / root.name, *opts).returncode
    target = tmp / 'target'
    target.mkdir()
    root.symlink_to(target, target_is_directory=True)
    assert packet(exe, repo, root, *opts).returncode and root.is_symlink() and not list(target.iterdir())
    root.unlink()
    root.mkdir()
    for name in ('reports', '.unknown', 'recheck.json', 'verification.json', 'child'):
        item = root / name
        if name == 'reports':
            item.symlink_to(target, target_is_directory=True)
        elif name == 'child':
            item.symlink_to(target / 'missing')
        else:
            item.write_text('{}')
        before = evidence(root)
        assert packet(exe, repo, root, *opts).returncode
        assert evidence(root) == before and not list(target.iterdir()) and list(root.iterdir()) == [item]
        item.unlink()
    root.rmdir()


@pytest.mark.parametrize('bound', [False, True])
def test_existing_skip_is_preserved(python_exe, tmp_path, bound):
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    root = full / 'next'
    opts = ()
    path = catchup.state_path(repo, BRANCH)
    if bound:
        ready(repo, ledger)
        _, opts = freeze_sync(exe, repo, tmp_path)
    result = shards(exe, repo, root, *opts, skip=True)
    saved = {k: v for k, v in result.items() if k not in CONTROL}
    (root / 'reports').mkdir(parents=True)
    save(root / 'plan.json', saved)
    if bound:
        save(path, dict(read(path), review_bound=True, review_binding=attempt.binding(root, saved),
                        observed=superseded.observed(root), reports_stamp=(root / 'reports').stat().st_mtime_ns))
    for extra in (False, True):
        if extra:
            save(root / 'reports/unknown.json', {})
        before = evidence(full, path)
        assert error_of(packet(exe, repo, root, *opts))['error'] == 'invalid_review_report'
        if bound:
            assert verify(exe, repo, root).returncode and complete(exe, repo, 'catch-up').returncode
        assert evidence(full, path) == before
    (repo / 'src/own.py').write_text('new\n')
    commit(repo)
    assert packet(exe, repo, root, *opts).returncode and evidence(full, path) == before


def test_occupation_and_resume(python_exe, tmp_path):
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    root = full / 'next'
    occupied(exe, repo, tmp_path, root, ())
    journal = full / '.review-switch.json'
    journal.write_text('{}')
    assert packet(exe, repo, root).returncode and not root.exists()
    journal.unlink()
    for group in ('native', 'active'):
        with transaction(hub_root(repo)) as state:
            state[group]['holder'] = dict(attempt=1, review_dir=str(root) if group == 'active' else None,
                                          write_set=[str(repo)] if group == 'native' else [])
        assert packet(exe, repo, root).returncode and not root.exists()
        with transaction(hub_root(repo)) as state:
            del state[group]['holder']
    shards(exe, repo, root, skip=True)


@pytest.mark.parametrize('drift', ['head', 'index', 'worktree', 'identity', 'parent', 'directory', 'switch', 'attempt'])
def test_skip_revalidates(python_exe, tmp_path, monkeypatch, drift):
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    root = full / 'next'
    original = local_context.prepare_run
    changed = False

    def change(*args, **kwargs):
        nonlocal changed
        result = original(*args, **kwargs)
        if args[1] != root or changed:
            return result
        changed = True
        if drift == 'head':
            git(repo, 'commit', '--allow-empty', '-m', 'test: 推进 HEAD')
        elif drift == 'index':
            git(repo, 'rm', '--cached', 'src/own.py')
        elif drift == 'worktree':
            (repo / 'src/own.py').write_text('drift\n')
        elif drift == 'identity':
            git(repo, 'config', '--local', f'branch.{BRANCH}.mdf-instance', 'different')
        elif drift == 'parent':
            (full / 'reports/r1.json').rename(full / 'moved')
        elif drift == 'directory':
            root.mkdir()
        elif drift == 'switch':
            (full / '.review-switch.json').symlink_to(tmp_path / 'missing')
        else:
            monkeypatch.setattr(attempt, 'active', lambda *a: (tmp_path / 'pending', {}))
        return result

    monkeypatch.setattr(local_context, 'prepare_run', change)
    assert packet(exe, repo, root).returncode and changed
    assert root.exists() == (drift == 'directory') and not (root / 'plan.json').exists()


@pytest.mark.parametrize('force', [False, True])
def test_competing_requests(python_exe, tmp_path, force):
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    root = full / 'next'
    cli = skill_dir('mdf') / 'scripts/mdf.py'

    def invoke(opts):
        return subprocess.run([exe, str(cli), 'review-packet', '--repo', str(repo), '--output-dir', str(root), *opts],
                              capture_output=True, text=True)

    def race(*requests):
        with ThreadPoolExecutor(2) as pool:
            runs = list(pool.map(invoke, requests))
        for run in runs:
            if run.returncode:
                assert error_of(run)['error'] in ('finish_busy', 'invalid_review_report')
        return [payload(run)['result'] for run in runs if not run.returncode]

    first = race((), ())
    assert first and all(item['skip_review'] is True for item in first) and not root.exists()
    twice(exe, repo, root)
    if force:
        outcomes = race((), ('--force',))
        assert outcomes
        actual = shards(exe, repo, root, '--force')
        assert all(r['skip_review'] or r == actual for r in outcomes)
        prior = evidence(root)
        assert packet(exe, repo, root).returncode and prior == evidence(root)
        return
    left = sha(repo)
    (repo / 'src/own.py').write_text('fixed\n')
    commit(repo)
    special = ('--verify-recheck', '--single-incremental', '--against', left)
    winner, = race((), special)
    assert winner['skip_review'] is False
    opts = special if read(root / 'plan.json')['request'].get('verify_recheck') else ()
    prior = evidence(root)
    retried = race(opts, opts)
    assert retried and all(item == winner for item in retried) and prior == evidence(root)


def test_old_items_override_catchup_skip(python_exe, tmp_path):
    from support_review import local_request, submit_verdict
    from test_review_recheck import answer, boundary
    exe = python_exe
    _, repo, ledger = started(exe, tmp_path)
    (repo / 'src/own.py').write_text('value = 1\n')
    commit(repo)
    full = tmp_path / 'full'
    payload(packet(exe, repo, full))
    row = answer(read(full / 'shard-r1.json'))
    findings = [dict(id=f'r1-r1-f{i}', priority=2, path='src/own.py', line=1,
                     trigger='输入', impact='局部重复', evidence='src/own.py:1 ' + 'x' * 70000) for i in (1, 2)]
    save(full / 'reports/r1.json', dict(row, findings=findings))
    assert not payload(packet(exe, repo, full, '--stage', 'boundary'))['result']['boundary_required']
    decisions = local_request(full)
    decisions['adjudications'][0].update(decision='rejected', disposition='disproved', impact_priority=None, reason='调用端限制输入')
    assert payload(submit_verdict(exe, repo, full, decisions))['result']['decision'] == 'pass'
    assert payload(record(exe, repo, full))['result']['recorded']
    ready(repo, ledger)
    plan, opts = freeze_sync(exe, repo, tmp_path)
    assert plan['review']['action'] == 'skip'
    root = full / 'next'
    shards(exe, repo, root, *opts)
    data = read(root / 'shard-r1.json')
    assert data['paths'] == data['assigned_previous_findings'] == []
    save(root / 'reports/r1.json', answer(data))
    assert payload(packet(exe, repo, root, '--stage', 'boundary'))['result']['pages'] == 2
    for i, item in enumerate(findings, 1):
        page = read(root / f'boundary-{i}.json')
        assert page['expected_boundary_ids'] == []
        old, = page['assigned_previous_findings']
        assert old == dict(item, current_path='src/own.py', untouched_path=True)
        prior = page['parent_adjudications'][item['id']]
        assert prior['decision'] == ('rejected' if i == 1 else 'accepted')
        status = 'not_applicable' if i == 1 else 'deferred'
        reply = dict(boundary(page), page_index=i, findings=[] if i == 1 else [item],
                     previous_findings=[dict(id=item['id'], state=status, evidence='src/own.py:1 调用端限制输入，仍有局部重复')])
        assert reply['executed'] and reply['checks'] == []
        assert verify(exe, repo, root).returncode
        save(root / f'reports/boundary-{i}.json', reply)
    verdict = local_request(root)
    # 已驳回项无需为曾采纳的旧项补反证。
    verdict['closures'] = []
    assert payload(submit_verdict(exe, repo, root, verdict))['result']['decision'] == 'pass'
    assert payload(verify(exe, repo, root))['result']['valid']
    assert (root / 'reports/boundary.json').is_file()
    assert payload(complete(exe, repo, 'catch-up'))['completed']


def test_previous_binding_and_pending_drift(python_exe, tmp_path, monkeypatch):
    from .test_review_reentry import catchup_repo, sync
    exe = python_exe
    repo, full, _, peer = catchup_repo(exe, tmp_path)
    first = full / 'next'
    sync(exe, repo, peer, first, 1)
    assert payload(complete(exe, repo, 'catch-up'))['completed']
    root = first / 'next'
    plan, opts = freeze_sync(exe, repo, tmp_path)
    path = catchup.state_path(repo, BRANCH)
    frozen = read(path)
    assert frozen['previous_review']['run_dir'] == str(first)
    original = local_context.prepare_run
    changed = dict(frozen, review_bound=True, review_binding=dict(run_dir='competitor'))

    def compete(*args, **kwargs):
        result = original(*args, **kwargs)
        if args[1] == root:
            save(path, changed)
        return result

    with monkeypatch.context() as patch:
        patch.setattr(local_context, 'prepare_run', compete)
        assert packet(exe, repo, root, *opts).returncode
    assert not root.exists() and read(path) == changed
    save(path, frozen)
    result = unbound(exe, repo, root, path, plan, opts)
    assert result['parent']['verification'] == read(first / 'verification.json')
    assert payload(complete(exe, repo, 'catch-up'))['completed']


@pytest.mark.parametrize('competitor,empty', [(False, False), (False, True), (True, True)])
def test_binding_failure_preserves_winner(python_exe, tmp_path, monkeypatch, competitor, empty):
    from mdf_core.foundation.errors import MDFError
    from mdf_core.lifecycle import delivery_state
    from test_review_integration import incoming
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 0)
    incoming(other, 1, 0)
    _, opts = integrate(exe, repo, tmp_path)
    path = target_integration.state_path(repo, BRANCH)
    run = full / 'next'
    if empty:
        run.mkdir()
    previous = evidence(full, path)
    original = delivery_state.write_json
    winner = {}

    def fail(file, value):
        if file == path and value.get('review_bound'):
            if competitor:
                original(path, value)
                winner.update(evidence(full, path))
            raise MDFError('注入绑定写失败', code='fault')
        return original(file, value)

    with monkeypatch.context() as patch:
        patch.setattr(delivery_state, 'write_json', fail)
        assert error_of(packet(exe, repo, run, *opts))['error'] == 'fault'
    if competitor:
        assert winner and evidence(full, path) == winner
    else:
        assert evidence(full, path) == previous and run.exists() == empty
        if empty:
            assert run.is_dir() and not list(run.iterdir())
    shards(exe, repo, run, *opts)
    assert read(path)['review_binding'] == attempt.binding(run, read(run / 'plan.json'))
    if competitor:
        assert winner == evidence(full, path)


@pytest.mark.parametrize('drift', ['receipt', 'pointer', 'none'])
def test_skip_after_hub_wait(python_exe, tmp_path, monkeypatch, drift):
    from contextlib import contextmanager
    from mdf_core.hub import store
    repo, ledger, full = reviewed(python_exe, tmp_path)
    root = full / 'next'
    hub = hub_root(repo)
    with transaction(hub):
        pass
    state = hub / 'state.json'
    before = evidence(state)
    moved = tmp_path / 'moved'
    entered = []

    @contextmanager
    def after_wait(folder, *, readonly=False):
        assert readonly and not entered
        with transaction(folder, readonly=True) as active:
            entered.append(folder)
            if drift == 'receipt':
                (full / 'reports/r1.json').rename(moved)
            elif drift == 'pointer':
                pointer_file(repo, read(ledger / 'delivery.json')).rename(moved)
            yield active

    monkeypatch.setattr(store, 'transaction', after_wait)
    result = packet(python_exe, repo, root)
    assert entered == [hub] and evidence(state) == before and not root.exists()
    if drift == 'none':
        assert payload(result)['result']['skip_review'] is True
    else:
        assert moved.is_file() and result.returncode


@pytest.mark.parametrize('change', ['receipt', 'edit', 'replace', 'late'])
def test_binding_failure_preserves_concurrent_files(python_exe, tmp_path, monkeypatch, change):
    from pathlib import Path
    from mdf_core.foundation.errors import MDFError
    from mdf_core.lifecycle import delivery_state
    from test_review_integration import incoming
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 0)
    incoming(other, 1, 0)
    _, opts = integrate(exe, repo, tmp_path)
    path = target_integration.state_path(repo, BRANCH)
    prior = evidence(full, path)
    run = full / 'next'
    run.mkdir()
    receipt = run / 'reports/unknown.json'
    shard = run / 'shard-r1.json'
    original = delivery_state.write_json
    saved = {}

    def fail(file, value):
        if file != path or not value.get('review_bound'):
            return original(file, value)
        if change == 'receipt':
            receipt.write_text('other')
        elif change == 'edit':
            shard.write_text('other')
        elif change == 'replace':
            replacement = tmp_path / 'replacement'
            replacement.write_bytes(shard.read_bytes())
            replacement.replace(shard)
        else:
            # 在开始撤回的第一条 rename 前插入回执，不能依赖更早的一次目录扫描。
            replace = Path.replace

            def intercept(src, dst):
                if not receipt.exists() and (src == run or src.parent == run):
                    receipt.write_text('other')
                return replace(src, dst)

            monkeypatch.setattr(Path, 'replace', intercept)
        saved.update(evidence(run))
        raise MDFError('注入绑定失败', code='fault')

    monkeypatch.setattr(delivery_state, 'write_json', fail)
    failed = packet(exe, repo, run, *opts)
    assert failed.returncode and saved and evidence(path) == {path: prior[path]}
    if change == 'late':
        assert receipt.read_text() == 'other'
    else:
        assert evidence(run) == saved
    assert str(run) in failed.stderr
    assert evidence(full, path).items() >= prior.items()


def test_against_paths_without_integration(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    root = full / 'next'
    file = tmp_path / 'scope.json'
    opts = ('--against', sha(repo), '--single-incremental', '--paths-file', str(file))
    scope = dict(paths=[], interaction={}, action='focused')
    save(file, dict(scope, action='skip'))
    assert packet(exe, repo, root, *opts).returncode and not root.exists()
    save(file, scope)
    assert packet(exe, repo, tmp_path / 'other', *opts).returncode
    result = shards(exe, repo, root, *opts)
    saved = read(root / 'plan.json')
    assert saved['parent'] == pointer(repo, ledger) and saved['request']['frozen'] == scope
    assert saved['review_snapshot'] is None and saved['plan']['history_verified'] is False
    assert read(root / 'shard-r1.json')['paths'] == []
    prior = evidence(root)
    assert shards(exe, repo, root, *opts) == result
    assert verify(exe, repo, root).returncode and evidence(root) == prior


@pytest.mark.parametrize('manual', [False, True])
def test_paths_require_current_integration(python_exe, tmp_path, manual):
    exe = python_exe
    _, repo, full = prepare(exe, tmp_path, 0, manual=manual)
    ready(repo, repo / 'changes/unreleased/service-health')
    root = tmp_path / 'manual' if manual else full / 'next'
    plan, opts = freeze_sync(exe, repo, tmp_path)
    path = catchup.state_path(repo, BRANCH)
    before = evidence(path)
    save(tmp_path / 'review.json', dict(paths=[], interaction={}, action='focused'))
    assert packet(exe, repo, root, *opts).returncode and not root.exists()
    save(tmp_path / 'review.json', plan['review'])
    result = shards(exe, repo, root, *opts, skip=True)
    assert result['review_snapshot'] == read(path)['review_snapshot'] and evidence(path) == before
    assert payload(complete(exe, repo, 'catch-up'))['completed']
    done = evidence(path)
    rejected = error_of(packet(exe, repo, root, *opts))
    assert rejected['error'] == 'invalid_review_report' and '缺少活动尝试' in rejected['message']
    assert not root.exists() and evidence(path) == done
