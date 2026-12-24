"""Issue 61 阻塞项：连续合流、冻结门禁、验收父链、多页回放与覆盖。"""
import json
from support_review import adjudicate
from pathlib import Path

from mdf_core.lifecycle import target_integration
from mdf_core.lifecycle.delivery_state import digest, locate
from mdf_core.reviewing import rechecks
from mdf_core.reviewing.history import pointer_file
from mdf_core.reviewing.materials import proof_path
from mdf_core.workspace.gitutil import git_common_dir
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from test_review_recheck import (answer, boundary, fact_branch, finish, integrate, packet, pointer,
                                 prepare_materials, read, recheck, record, reviewed, save, sha)


def merge_ready(exe, tmp_path, *, separate_fact_commit=True):
    repo, ledger, _ = reviewed(exe, tmp_path)
    origin = tmp_path / 'repo'
    recorded = pointer(repo, ledger)
    left = sha(repo)
    (repo / 'src/own.py').write_text('fixed\n')
    commit(repo)
    root, _ = recheck(exe, repo, left, recorded['last'])
    if separate_fact_commit:
        fact_branch(exe, repo, ledger)
    else:
        # 仍在干净的 Recheck 终点核对事实，随其余材料一次提交 fact-audit.md 和 objectives。
        audited = mdf(exe, 'fact-audit', '--repo', str(repo), '--scope', 'branch')
        assert audited.returncode == 0, audited.stderr
    prepare_materials(exe, repo, ledger)
    payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    advance_target(origin, 'auth note')
    return repo, ledger, root, origin, recorded


def advance_target(origin, note):
    git(origin, 'checkout', '-q', 'develop')
    (origin / 'AGENTS.md').write_text((origin / 'AGENTS.md').read_text() + f'\n# {note}\n')
    commit(origin, 'docs: ' + note)
    git(origin, 'checkout', '-q', 'master')


def complete_merge(exe, repo, run):
    finish(exe, repo, run)
    assert payload(packet(exe, repo, run, '--stage', 'verify'))['result']['valid']
    payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))
    done = mdf(exe, 'incremental-integration', '--repo', str(repo), '--complete',
               '--reviewed-head', sha(repo), '--summary', '合流机械验收')
    assert done.returncode == 0 and payload(done)['completed']


def chain_file(repo, recorded):
    ident = digest(dict(branch=recorded['branch'], instance=recorded['instance'], start=recorded['start']))
    return git_common_dir(repo) / 'mdf/review-rechecks' / ident / (digest(recorded) + '.json')


def empty_chain(path):
    body = json.loads(path.read_text())
    body['links'] = []
    body['links_sha256'] = digest([])
    path.write_text(json.dumps(body))


def test_consecutive_merges_verify_e_and_drop_old_rechecks(python_exe, tmp_path, monkeypatch):
    from mdf_core.reviewing import history, replay

    def check_redispatch(child, options, parents):
        # 只统计候选链发现读取。选中的直接父、验权和发布前复核各自仍需实读。
        seen = []
        accepted, discover = history.accepted, history._merge_chain

        def observe(folder):
            seen.append((history.current_session(repo).phase, folder))
            return accepted(folder)

        def counted(*args):
            with monkeypatch.context() as patch:
                patch.setattr(history, 'accepted', observe)
                return discover(*args)

        with monkeypatch.context() as patch:
            patch.setattr(history, '_merge_chain', counted)
            payload(packet(exe, repo, child, *options))
        assert seen == [(phase, parent) for phase in ('A', 'B') for parent in parents]

    exe = python_exe
    repo, _, root, origin, recorded = merge_ready(exe, tmp_path)
    plan, opts = integrate(exe, repo, tmp_path)
    run = root / 'next'
    payload(packet(exe, repo, run, *opts))
    first = read(target_integration.state_path(repo, 'feature/service-health'))
    assert first['review_snapshot']['review_rechecks']
    complete_merge(exe, repo, run)
    advance_target(origin, 'second note')
    nxt_plan, nxt_opts = integrate(exe, repo, tmp_path)
    second = read(target_integration.state_path(repo, 'feature/service-health'))
    assert second['review_snapshot']['review_rechecks'] == []
    assert second['review_snapshot']['parent_sha256'] == first['review_snapshot']['parent_sha256']
    nxt = run / 'next'
    payload(packet(exe, repo, nxt, *nxt_opts))
    check_redispatch(nxt, nxt_opts, [run])
    complete_merge(exe, repo, nxt)
    advance_target(origin, 'third note')
    third_plan, third_opts = integrate(exe, repo, tmp_path)
    third = read(target_integration.state_path(repo, 'feature/service-health'))
    assert third['review_snapshot']['review_rechecks'] == []
    payload(packet(exe, repo, nxt / 'next', *third_opts))
    assert plan['base'] and nxt_plan['base'] and third_plan['base'] and recorded['head']

    # 在 A 和 B 之间移走最早的 verification，B 必须由真实状态重新发现并拒绝。
    oldest = run / 'verification.json'
    moved = tmp_path / 'missing-verification.json'
    pending = target_integration.state_path(repo, 'feature/service-health')
    before = pending.read_bytes(), parent_files(repo, recorded)
    reverify = replay.reverify_redispatch

    def drop_oldest(*args, **kwargs):
        oldest.rename(moved)
        return reverify(*args, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(replay, 'reverify_redispatch', drop_oldest)
        error = error_of(packet(exe, repo, nxt / 'next', *third_opts))
    assert error['error'] == 'invalid_delivery' and '无法读取记录: verification.json' in error['message']
    moved.rename(oldest)
    check_redispatch(nxt / 'next', third_opts, [nxt, run])
    assert (pending.read_bytes(), parent_files(repo, recorded)) == before


def parent_files(repo, recorded):
    pointer_path = pointer_file(repo, locate(repo)[1])
    assert read(pointer_path) == recorded
    return {p: (p.read_bytes(), p.stat().st_mtime_ns)
            for p in [pointer_path, *Path(recorded['root']).rglob('*')] if p.is_file()}


def test_freeze_and_open_merge_reject_tampered_parent_chain(python_exe, tmp_path, monkeypatch):
    exe = python_exe
    repo, _, root, origin, recorded = merge_ready(exe, tmp_path)
    path = chain_file(repo, recorded)
    original = path.read_text()
    state_path = target_integration.state_path(repo, 'feature/service-health')
    run = root / 'next'
    before = parent_files(repo, recorded)
    empty_chain(path)
    error = error_of(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert error['error'] == 'invalid_review_report' and error['details']['reason'] == 'foreign'
    assert error['details']['path'] == 'src/own.py'
    pending = read(state_path)
    assert pending['merge_input']['before'] == pending['base']
    assert not {'review_snapshot', 'review_binding', 'accepted_head'} & pending.keys()
    assert not run.exists() and parent_files(repo, recorded) == before
    path.write_text(original)
    plan, opts = integrate(exe, repo, tmp_path)
    assert plan['base'] == pending['base']
    issued = payload(packet(exe, repo, run, *opts))['result']
    bound = state_path.read_bytes()
    before = parent_files(repo, recorded)
    empty_chain(path)
    error = error_of(packet(exe, repo, run, *opts))
    assert error['error'] == 'invalid_review_report' and error['details']['reason'] == 'parent_dir'
    assert state_path.read_bytes() == bound and parent_files(repo, recorded) == before
    path.write_text(original)
    assert payload(packet(exe, repo, run, *opts))['result'] == issued
    complete_merge(exe, repo, run)
    advance_target(origin, 'second note')
    second, opts = integrate(exe, repo, tmp_path)
    state = read(state_path)
    snap = state['review_snapshot']
    assert state.get('previous_review') and snap['review_rechecks'] == []
    assert second['base'] == snap['base'] and digest(snap) == state['snapshot_sha256']
    assert not state['review_bound'] and 'review_binding' not in state
    before = parent_files(repo, recorded)
    request = (exe, repo, run / 'next', *opts)
    clean = state_path.read_bytes()
    changed = dict(snap, material_proofs=[*snap['material_proofs'], dict(head='0' * 40, sha256='0' * 64)])
    save(state_path, dict(state, review_snapshot=changed))
    damaged = state_path.read_bytes()
    error = error_of(packet(*request))
    assert error['error'] == 'invalid_review_report' and '合流尝试不符' in error['message']
    assert state_path.read_bytes() == damaged and parent_files(repo, recorded) == before
    assert not (run / 'next').exists()
    state_path.write_bytes(clean)

    # 保持冻结快照原样。派发先验父轮材料，合流重入直接按快照复核证明原件。
    item = snap['material_proofs'][0]
    proof = proof_path(repo, locate(repo)[1], item['head'])
    raw = proof.read_bytes()
    assert digest(read(proof)) == item['sha256']
    altered = dict(read(proof), strict_ok=False)
    assert digest(altered) != item['sha256']
    save(proof, altered)
    error = error_of(packet(*request))
    assert error['error'] == 'invalid_review_report' and error['details']['reason'] == 'proof_digest'
    assert error['details']['commit'] == item['head']
    assert state_path.read_bytes() == clean and parent_files(repo, recorded) == before
    reads = []
    read_json = rechecks.read_json

    def observe(file):
        value = read_json(file)
        if file == proof:
            reads.append(digest(value))
        return value

    with monkeypatch.context() as patch:
        patch.setattr(rechecks, 'read_json', observe)
        error = error_of(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert error['error'] == 'invalid_review_report' and '合流父证据已变化或丢失' in error['message']
    assert reads == [digest(altered)] and read(proof) == altered
    assert read(state_path) == state and parent_files(repo, recorded) == before and not (run / 'next').exists()
    proof.write_bytes(raw)
    resumed, _ = integrate(exe, repo, tmp_path)
    assert resumed['base'] == second['base'] and read(state_path)['review_snapshot'] == snap
    result = payload(packet(*request))['result']
    assert read(state_path)['review_binding']['plan_sha256'] == result['plan_sha256']


def blocked_recheck(exe, repo, state_path, run, left, reason):
    before = state_path.read_bytes()
    error = error_of(packet(exe, repo, run, '--verify-recheck', '--single-incremental', '--against', left))
    assert error['error'] == 'invalid_review_report' and error['details']['reason'] == reason
    assert error['details']['left'] == left and error['details']['head'] == sha(repo)
    assert state_path.read_bytes() == before and not run.exists()


def test_merge_input_and_previous_review_block_recheck(python_exe, tmp_path):
    exe = python_exe
    repo, _, root, origin, recorded = merge_ready(exe, tmp_path)
    path = chain_file(repo, recorded)
    original = path.read_text()
    empty_chain(path)
    error = error_of(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert error['error'] == 'invalid_review_report' and error['details']['reason'] == 'foreign'
    assert error['details']['path'] == 'src/own.py'
    state_path = target_integration.state_path(repo, 'feature/service-health')
    state = read(state_path)
    assert state['merge_input']['before'] == state['base'] and 'review_snapshot' not in state
    assert 'accepted_head' not in state
    run = root / 'next'
    blocked_recheck(exe, repo, state_path, run, sha(repo), 'active_merge')
    path.write_text(original)
    plan, opts = integrate(exe, repo, tmp_path)
    assert plan['base'] == state['base']
    payload(packet(exe, repo, run, *opts))
    complete_merge(exe, repo, run)
    accepted = read(state_path)
    blocked_recheck(exe, repo, state_path, run / 'next', recorded['head'], 'accepted_merge')
    advance_target(origin, 'second note')
    empty_chain(path)
    error = error_of(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert error['error'] == 'invalid_review_report' and 'Recheck 链接摘要不符' in error['message']
    pending = read(state_path)
    assert pending['base'] == accepted['accepted_head'] and pending['previous_review']['run_dir'] == str(run)
    assert pending['previous_review']['verified_sha256'] == accepted['verified_sha256']
    assert not {'accepted_head', 'review_snapshot', 'snapshot_sha256', 'review_binding'} & pending.keys()
    blocked_recheck(exe, repo, state_path, run / 'next', plan['base'], 'active_merge')
    path.write_text(original)
    resumed, _ = integrate(exe, repo, tmp_path)
    assert resumed['base'] == pending['base'] and read(state_path)['review_snapshot']['base'] == resumed['base']


def test_old_recheck_root_cannot_join_new_full_chain(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    recorded = pointer(repo, ledger)
    left = sha(repo)
    (repo / 'src/own.py').write_text('recheck\n')
    commit(repo)
    root, _ = recheck(exe, repo, left, recorded['last'])
    (repo / 'src/own.py').write_text('ordinary\n')
    commit(repo)
    nxt = root / 'next'
    payload(packet(exe, repo, nxt))
    finish(exe, repo, nxt)
    assert payload(record(exe, repo, nxt))['result']['recorded']
    git(repo, 'reset', '--hard', read(root / 'plan.json')['head'])
    marker = root / 'recheck.json'
    saved = marker.read_text()
    marker.unlink()
    assert packet(exe, repo, root, '--stage', 'recheck').returncode
    marker.write_text(saved)
    fresh = pointer(repo, ledger)
    ident = digest(dict(branch=fresh['branch'], instance=fresh['instance'], start=fresh['start']))
    current = read(git_common_dir(repo) / 'mdf/review-rechecks' / ident / (digest(fresh) + '.json'))
    assert current['links'] == [] and full.exists()


def _large_findings(round_number=1):
    prefix = f'r{round_number}-boundary'
    return [dict(id=f'{prefix}-f1', priority=2, path='src/own.py', line=1, trigger='边界', impact='错误',
                 evidence='src/own.py:1 ' + 'y' * 70000),
            dict(id=f'{prefix}-f2', priority=2, path='src/own.py', line=1, trigger='边界', impact='错误',
                 evidence='src/own.py:1 ' + 'z' * 70000)]


def _fill_pages(root, findings=None):
    body = read(root / 'boundary-packet.json')
    pages = body.get('total_pages', 1)
    if pages < 2:
        save(root / 'reports/boundary.json', dict(boundary(body), findings=findings or []))
        return pages
    for i in range(1, pages + 1):
        item = read(root / f'boundary-{i}.json')
        previous = [dict(id=f['id'], state='resolved', evidence='src/own.py:1')
                    for f in item['assigned_previous_findings']]
        save(root / f'reports/boundary-{i}.json', dict(boundary(item), page_index=i, previous_findings=previous,
                                                      findings=(findings or []) if i == 1 else []))
    return pages


def test_multipage_recheck_repair_does_not_rewrite_history(python_exe, tmp_path):
    from test_incremental_plan import started
    exe = python_exe
    _, repo, ledger = started(exe, tmp_path)
    (repo / 'src/own.py').write_text('own\n')
    commit(repo)
    full = (tmp_path / 'full').resolve()
    payload(packet(exe, repo, full))
    row = answer(read(full / 'shard-r1.json'))
    row['handoff_digest']['boundary_hints'] = ['src/own.py:1']
    save(full / 'reports/r1.json', row)
    payload(packet(exe, repo, full, '--stage', 'boundary'))
    save(full / 'reports/boundary.json', dict(boundary(read(full / 'boundary-packet.json')), findings=_large_findings()))
    adjudicate(exe, repo, full)
    assert payload(record(exe, repo, full))['result']['recorded']
    recorded = pointer(repo, ledger)
    left = sha(repo)
    (repo / 'src/own.py').write_text('broken\n')
    commit(repo)
    root = Path(recorded['last']) / 'next'
    payload(packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left))
    row = answer(read(root / 'shard-r1.json'))
    row['previous_findings'] = [dict(id=item['id'], state='resolved', evidence='src/own.py:1')
                                for item in read(root / 'plan.json')['plan']['assigned_previous_findings'].get('r1', [])]
    row['findings'] = [dict(id='r2-r1-f1', priority=2, path='src/own.py', line=1, trigger='输入',
                            impact='错误', evidence='src/own.py:1')]
    save(root / 'reports/r1.json', row)
    payload(packet(exe, repo, root, '--stage', 'boundary'))
    assigned = read(root / 'plan.json')['plan']['assigned_previous_findings'].get('boundary', [])
    pages = _fill_pages(root, findings=[])
    assert pages >= 2 and assigned
    adjudicate(exe, repo, root)
    parent_head = sha(repo)
    (repo / 'src/own.py').write_text('repaired\n')
    commit(repo)
    repair = root / 'repair'
    payload(packet(exe, repo, repair, '--single-incremental', '--against', parent_head))
    summary = root / 'reports' / 'boundary.json'
    assert summary.is_file() and not (root / 'recheck.json').exists()
    saved_summary = summary.read_text()
    summary.unlink()
    assert packet(exe, repo, repair, '--stage', 'boundary').returncode and not summary.exists()
    summary.write_text(saved_summary)
    finish(exe, repo, repair)
    payload(packet(exe, repo, root, '--stage', 'recheck'))
    page_file = root / 'boundary-1.json'
    blob = page_file.read_text()
    page_file.unlink()
    assert packet(exe, repo, root, '--stage', 'recheck').returncode and not page_file.exists()
    page_file.write_text(blob)
    assert summary.is_file()
    summary.unlink()
    assert packet(exe, repo, root, '--stage', 'recheck').returncode and not summary.exists()


def test_rules_rereview_still_covers_external_tests(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    recorded = pointer(repo, ledger)
    left = sha(repo)
    (repo / 'src/own.py').write_text('recheck\n')
    commit(repo)
    root, _ = recheck(exe, repo, left, recorded['last'])
    (repo / 'AGENTS.md').write_text((repo / 'AGENTS.md').read_text() + '\n# local rule\n')
    (repo / 'tests').mkdir(exist_ok=True)
    (repo / 'tests/ext_test.py').write_text('def test_ext():\n    assert True\n')
    (repo / 'pytest.ini').write_text('[pytest]\n')
    commit(repo)
    nxt = root / 'next'
    dispatched = packet(exe, repo, nxt)
    if dispatched.returncode:
        err = error_of(dispatched)
        assert err['error'] == 'invalid_review_report' and err['details']['reason'] == 'uncovered'
        assert err['details']['path'] in {'tests/ext_test.py', 'pytest.ini'}
        return
    saved = read(nxt / 'plan.json')
    covered = {path for slot in saved['plan']['slots'] for path in slot['paths']}
    assert saved['plan']['rules_changed'] and saved['left'] == read(ledger / 'delivery.json')['start_commit']
    finish(exe, repo, nxt)
    missing = {'tests/ext_test.py', 'pytest.ini'} - covered
    failed = record(exe, repo, nxt)
    assert missing and failed.returncode and error_of(failed)['details']['path'] in missing


def test_ordinary_increment_allows_repeated_path(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    recorded = pointer(repo, ledger)
    left = sha(repo)
    (repo / 'src/own.py').write_text('recheck\n')
    commit(repo)
    root, _ = recheck(exe, repo, left, recorded['last'])
    (repo / 'src/own.py').write_text('one\n')
    commit(repo)
    (repo / 'src/own.py').write_text('two\n')
    commit(repo)
    nxt = root / 'next'
    payload(packet(exe, repo, nxt))
    finish(exe, repo, nxt)
    assert payload(record(exe, repo, nxt))['result']['recorded']
    assert pointer(repo, ledger)['head'] == sha(repo) and recorded['head']


def test_recheck_repair_rejects_restored_non_closing_material(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    recorded = pointer(repo, ledger)
    left = sha(repo)
    (repo / 'src/own.py').write_text('broken\n')
    commit(repo)
    root = Path(recorded['last']) / 'next'
    payload(packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left))
    finish(exe, repo, root, finding=True)
    parent_head = sha(repo)
    (ledger / 'fact-audit.md').write_text('# 事实\n\nsneak\n')
    (ledger / 'verification-report.md').write_text('# Verification Report\n\nscope: branch\n')
    commit(repo)
    (ledger / 'fact-audit.md').unlink()
    (ledger / 'verification-report.md').unlink()
    (repo / 'src/own.py').write_text('repaired\n')
    commit(repo)
    dispatched = packet(exe, repo, root / 'repair', '--single-incremental', '--against', parent_head)
    assert dispatched.returncode and error_of(dispatched)['error'] == 'invalid_review_report'
