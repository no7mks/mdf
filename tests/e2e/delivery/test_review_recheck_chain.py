"""Issue 61 父链：repair、规则重审、已验合流后续办与回执时间戳。"""
import os
from pathlib import Path

from mdf_core.lifecycle import consolidation, target_integration
from mdf_core.lifecycle.delivery_state import digest, locate, read_json
from mdf_core.reviewing.history import pointer_file
from mdf_core.reviewing.rechecks import chain_path
from mdf_core.workspace.gitutil import git_common_dir
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from test_review_recheck import (fact_branch, finish, hub_round, integrate, packet, pointer, prepare_materials,
                                 read, recheck, record, reviewed, sha)


def test_recheck_repair_then_ordinary_increment(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    recorded = pointer(repo, ledger)
    left = sha(repo)
    (repo / 'src/own.py').write_text('broken\n')
    commit(repo)
    root = Path(recorded['last']) / 'next'
    payload(packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left))
    finish(exe, repo, root, finding=True)
    parent_head = sha(repo)
    (repo / 'src/own.py').write_text('repaired\n')
    commit(repo)
    repair = root / 'repair'
    payload(packet(exe, repo, repair, '--single-incremental', '--against', parent_head))
    saved = read(repair / 'plan.json')
    assert saved['request']['purpose'] == 'verify_recheck' and saved['plan']['round_number'] == read(root / 'plan.json')['plan']['round_number'] + 1
    finish(exe, repo, repair)
    accepted = payload(packet(exe, repo, root, '--stage', 'recheck'))['result']
    assert accepted['valid'] and accepted['last'] == str(repair)
    assert pointer(repo, ledger)['last'] == recorded['last']
    (repo / 'src/own.py').write_text('ordinary\n')
    commit(repo)
    nxt = repair / 'next'
    payload(packet(exe, repo, nxt))
    plan = read(nxt / 'plan.json')
    assert plan['left'] == recorded['head'] and plan['parent']['last'] == str(repair)
    finish(exe, repo, nxt)
    assert payload(record(exe, repo, nxt))['result']['recorded']
    fresh = pointer(repo, ledger)
    assert fresh['root'] == str(nxt) and fresh['head'] == sha(repo)


def test_recheck_repair_rejects_verification_report(python_exe, tmp_path):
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
    (repo / 'src/own.py').write_text('repaired\n')
    (ledger / 'verification-report.md').write_text('# Verification Report\n\nscope: branch\n')
    commit(repo)
    repair = root / 'repair'
    dispatched = packet(exe, repo, repair, '--single-incremental', '--against', parent_head)
    if dispatched.returncode:
        assert error_of(dispatched)['error'] == 'invalid_review_report'
        return
    finish(exe, repo, repair)
    failed = packet(exe, repo, root, '--stage', 'recheck')
    assert failed.returncode and error_of(failed)['error'] == 'invalid_review_report'


def test_two_recheck_windows_may_touch_same_path(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    recorded = pointer(repo, ledger)
    left = sha(repo)
    (repo / 'src/own.py').write_text('v2\n')
    commit(repo)
    first, _ = recheck(exe, repo, left, recorded['last'])
    mid = sha(repo)
    (repo / 'src/own.py').write_text('v3\n')
    commit(repo)
    second, accepted = recheck(exe, repo, mid, first)
    assert accepted['root'] == str(second) and pointer(repo, ledger)['head'] == recorded['head']


def test_rules_change_after_recheck_rereviews_from_start(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    recorded = pointer(repo, ledger)
    left = sha(repo)
    (repo / 'src/own.py').write_text('recheck\n')
    commit(repo)
    root, _ = recheck(exe, repo, left, recorded['last'])
    (repo / 'AGENTS.md').write_text((repo / 'AGENTS.md').read_text() + '\n# local rule\n')
    commit(repo)
    nxt = root / 'next'
    payload(packet(exe, repo, nxt))
    saved = read(nxt / 'plan.json')
    start = read(ledger / 'delivery.json')['start_commit']
    assert saved['left'] == start and saved['plan']['rules_changed']
    assert saved['parent']['last'] == str(root)
    covered = {path for slot in saved['plan']['slots'] for path in slot['paths']}
    assert 'AGENTS.md' not in covered
    finish(exe, repo, nxt)
    assert payload(record(exe, repo, nxt))['result']['recorded']


def test_touch_report_fails_but_touch_plan_passes(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    recorded = pointer(repo, ledger)
    left = sha(repo)
    (repo / 'src/own.py').write_text('fixed\n')
    commit(repo)
    root, _ = recheck(exe, repo, left, recorded['last'])
    report = root / 'reports' / 'r1.json'
    stamp = report.stat()
    os.utime(report, ns=(stamp.st_atime_ns, stamp.st_mtime_ns + 1_000_000))
    failed = packet(exe, repo, root, '--stage', 'recheck')
    assert failed.returncode
    os.utime(report, ns=(stamp.st_atime_ns, stamp.st_mtime_ns))
    plan = root / 'plan.json'
    plan_stamp = plan.stat()
    os.utime(plan, ns=(plan_stamp.st_atime_ns, plan_stamp.st_mtime_ns + 1_000_000))
    payload(packet(exe, repo, root, '--stage', 'recheck'))


def accepted_evidence(repo, ledger, full, run):
    data = read(ledger / 'delivery.json')
    pointer_path = pointer_file(repo, data)
    chain = chain_path(repo, data, digest(read(pointer_path)))
    state = target_integration.state_path(repo, 'feature/service-health')
    assert read(state)['review_binding']['run_dir'] == str(run)
    receipt = consolidation.record_path(repo, 'feature/service-health')
    proofs = git_common_dir(repo) / 'mdf/consolidate-proofs' / digest(read(receipt)['identity'])
    assert any(proofs.glob('*.json'))
    files = [pointer_path, chain, state, receipt, *full.rglob('*'), *proofs.rglob('*')]
    return {path: (path.read_bytes(), path.stat().st_mtime_ns) for path in files if not path.is_dir()}


def test_accepted_merge_rejects_recheck_and_continues_from_e(python_exe, tmp_path, monkeypatch):
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    origin = tmp_path / 'repo'
    recorded = pointer(repo, ledger)
    left = sha(repo)
    (repo / 'src/own.py').write_text('fixed\n')
    commit(repo)
    root, _ = recheck(exe, repo, left, recorded['last'])
    fact_branch(exe, repo, ledger)
    prepare_materials(exe, repo, ledger)
    payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    git(origin, 'checkout', '-q', 'develop')
    (origin / 'AGENTS.md').write_text((origin / 'AGENTS.md').read_text() + '\n# auth note\n')
    commit(origin, 'docs: authorize note')
    git(origin, 'checkout', '-q', 'master')
    plan, opts = integrate(exe, repo, tmp_path)
    run = root / 'next'
    payload(packet(exe, repo, run, *opts))
    hub_round(exe, repo, run, tmp_path, monkeypatch)
    assert payload(packet(exe, repo, run, '--stage', 'verify'))['result']['valid']
    payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))
    done = mdf(exe, 'incremental-integration', '--repo', str(repo), '--complete',
               '--reviewed-head', sha(repo), '--summary', '合流机械验收')
    assert done.returncode == 0 and payload(done)['completed']
    nxt = run / 'next'
    assert not nxt.exists() and not nxt.is_symlink()
    head = sha(repo)
    refs = git(repo, 'show-ref', '--head').stdout
    before = accepted_evidence(repo, ledger, full, run)
    blocked = packet(exe, repo, nxt, '--verify-recheck', '--single-incremental', '--against', plan['base'])
    error = error_of(blocked)
    assert error['error'] == 'invalid_review_report'
    details = error['details']
    assert details['reason'] == 'accepted_merge'
    assert (details['left'], details['head']) == (plan['base'], head)
    assert details['next_action'] == '已验合流后从原增量入口续办，不得另开主链 Recheck'
    assert not nxt.exists() and not nxt.is_symlink()
    assert accepted_evidence(repo, ledger, full, run) == before
    assert git(repo, 'show-ref', '--head').stdout == refs
    git(origin, 'checkout', '-q', 'develop')
    (origin / 'AGENTS.md').write_text((origin / 'AGENTS.md').read_text() + '\n# second note\n')
    commit(origin, 'docs: authorize again')
    git(origin, 'checkout', '-q', 'master')
    nxt_plan, nxt_opts = integrate(exe, repo, tmp_path)
    payload(packet(exe, repo, nxt, *nxt_opts))
    assert read(nxt / 'plan.json')['parent']['last'] == str(run)
    finish(exe, repo, nxt)
    assert payload(packet(exe, repo, nxt, '--stage', 'verify'))['result']['valid']
    assert nxt_plan['base'] == head


def test_mark_pending_keeps_identity_and_proofs(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    prepare_materials(exe, repo, ledger)
    payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    receipt = read_json(consolidation.record_path(repo, 'feature/service-health'))
    assert receipt['proofs'] and receipt['identity']
    consolidation.mark_pending(repo, 'feature/service-health')
    pending = read_json(consolidation.record_path(repo, 'feature/service-health'))
    assert pending['pending'] and pending['identity'] == receipt['identity'] and pending['proofs'] == receipt['proofs']
    _, data = locate(repo)
    assert data['branch'] == 'feature/service-health'
