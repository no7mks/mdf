"""Issue 61 拒绝路径：材料、Recheck 窗、冻结与证明。"""
import json
from pathlib import Path

from mdf_core.lifecycle import consolidation
from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.reviewing import rechecks
from mdf_core.reviewing.history import material_gap
from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import locate
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from test_review_recheck import (fact_branch, finish, integrate, packet, pointer, prepare_materials, read,
                                 recheck, record, reviewed, sha)


def test_material_gap_accepts_reports_and_rejects_foreign(python_exe, tmp_path):
    repo, ledger, _ = reviewed(python_exe, tmp_path)
    left = sha(repo)
    _, data = locate(repo)
    (ledger / 'verification-report.md').write_text('# Verification Report\n\nscope: branch\n')
    commit(repo)
    material_gap(repo, left, sha(repo), data)
    git(repo, 'reset', '--hard', left)
    (ledger / 'notes.md').write_text('diag\n')
    commit(repo)
    try:
        material_gap(repo, left, sha(repo), data)
        raise AssertionError('诊断材料不得走材料路径')
    except MDFError as exc:
        assert exc.code == 'invalid_review_report' and exc.details['reason'] == 'foreign'
        assert exc.details['path'].endswith('/notes.md')
    git(repo, 'reset', '--hard', left)
    (repo / 'src/own.py').write_text('gap\n')
    commit(repo)
    try:
        material_gap(repo, left, sha(repo), data)
        raise AssertionError('未审代码不得走材料路径')
    except MDFError as exc:
        assert exc.code == 'invalid_review_report' and exc.details['path'] == 'src/own.py'
        assert exc.details['reason'] in {'foreign', 'implementation'}


def test_recheck_rejects_wrong_parent_and_forbidden_flags(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    left = sha(repo)
    (repo / 'src/own.py').write_text('fix\n')
    commit(repo)
    last = pointer(repo, ledger)['last']
    assert packet(exe, repo, Path(last) / 'next', '--verify-recheck', '--against', left).returncode
    assert packet(exe, repo, full / 'repair', '--verify-recheck', '--single-incremental', '--against', left).returncode
    payload(packet(exe, repo, Path(last) / 'next', '--verify-recheck', '--single-incremental', '--against', left))
    finish(exe, repo, Path(last) / 'next')
    assert packet(exe, repo, Path(last) / 'next', '--stage', 'recheck', '--against', left).returncode
    payload(packet(exe, repo, Path(last) / 'next', '--stage', 'recheck'))
    again = payload(packet(exe, repo, Path(last) / 'next', '--stage', 'recheck'))['result']
    assert again['valid']


def test_recheck_window_requires_both_steps_and_rejects_rules(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    left = sha(repo)
    (repo / 'src/own.py').write_text('v2\n')
    commit(repo)
    (repo / 'src/own.py').write_text('v3\n')
    commit(repo)
    last = pointer(repo, ledger)['last']
    first = payload(packet(exe, repo, Path(last) / 'next', '--verify-recheck', '--single-incremental', '--against', left))['result']['recheck']
    assert (first['index'], first['total'], first['action']) == (0, 2, 'review_2a')
    assert not (Path(last) / 'next' / 'segments/1').exists()
    assert packet(exe, repo, Path(last) / 'next', '--stage', 'recheck').returncode
    git(repo, 'reset', '--hard', left)
    (repo / 'AGENTS.md').write_text((repo / 'AGENTS.md').read_text() + '\n# local\n')
    commit(repo)
    failed = packet(exe, repo, Path(last) / 'next', '--verify-recheck', '--single-incremental', '--against', left)
    assert failed.returncode and error_of(failed)['details']['reason'] == 'rules'


def test_recheck_covers_owned_and_external_tests(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    left = sha(repo)
    (repo / 'src/own.py').write_text('mix\n')
    (repo / 'src/test_own.py').write_text('def test_own():\n    assert True\n')
    (repo / 'tests/ext_test.py').write_text('def test_ext():\n    assert True\n')
    commit(repo)
    last = pointer(repo, ledger)['last']
    root = Path(last) / 'next'
    payload(packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left))
    paths = {path for slot in read(root / 'plan.json')['plan']['slots'] for path in slot['paths']}
    assert {'src/own.py', 'src/test_own.py', 'tests/ext_test.py'} <= paths
    finish(exe, repo, root)
    payload(packet(exe, repo, root, '--stage', 'recheck'))


def test_freeze_blocks_chain_rewrite_and_keeps_c2_material(python_exe, tmp_path, monkeypatch):
    from .test_review_recheck_blockers import chain_file, parent_files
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
    from mdf_core.lifecycle import target_integration
    state_path = target_integration.state_path(repo, 'feature/service-health')
    clean = state_path.read_bytes()
    state = read(state_path)
    snap = state['review_snapshot']
    frozen = snap['review_rechecks']
    assert frozen and digest(snap) == state['snapshot_sha256']
    assert not state['review_bound'] and 'review_binding' not in state
    run = root / 'next'
    before = parent_files(repo, recorded)
    changed = dict(snap, review_rechecks=[], review_rechecks_sha256='0' * 64)
    state_path.write_text(json.dumps(dict(state, review_snapshot=changed)))
    damaged = state_path.read_bytes()
    error = error_of(packet(exe, repo, run, *opts))
    assert error['error'] == 'invalid_review_report' and '合流尝试不符' in error['message']
    assert state_path.read_bytes() == damaged and not run.exists() and parent_files(repo, recorded) == before
    state_path.write_bytes(clean)

    # 只改链清单，重复末项使末端目录仍与请求一致，快照、marker 和回执保持原件。
    path = chain_file(repo, recorded)
    raw = path.read_bytes()
    chain = read(path)
    assert chain['links'] == frozen and chain['links_sha256'] == snap['review_rechecks_sha256'] == digest(frozen)
    links = [*frozen, frozen[-1]]
    altered = dict(chain, links=links, links_sha256=digest(links))
    path.write_text(json.dumps(altered))
    rebuilt = []
    freeze = rechecks.freeze_parent

    def observe(*args, **kwargs):
        result = freeze(*args, **kwargs)
        if kwargs.get('frozen_snapshot') == snap:
            rebuilt.append((result, kwargs['selected']))
        return result

    with monkeypatch.context() as patch:
        patch.setattr(rechecks, 'freeze_parent', observe)
        error = error_of(packet(exe, repo, run, *opts))
    assert error['error'] == 'invalid_review_report' and '合流父证据已变化或丢失' in error['message']
    (current, [selected]), = rebuilt
    assert selected['last'] == str(root) and selected['rechecks'] == links
    assert current['review_rechecks'] == links and current['review_rechecks_sha256'] == digest(links)
    assert {key for key, value in current.items() if value != snap.get(key)} == {'review_rechecks', 'review_rechecks_sha256'}
    assert read(path) == altered and state_path.read_bytes() == clean
    assert not run.exists() and parent_files(repo, recorded) == before
    path.write_bytes(raw)
    result = payload(packet(exe, repo, run, *opts))['result']
    assert read(state_path)['review_binding']['plan_sha256'] == result['plan_sha256']
    finish(exe, repo, run)
    assert payload(packet(exe, repo, run, '--stage', 'verify'))['result']['valid']
    assert plan['base']


def test_c2_prefix_after_incremental_consolidate(python_exe, tmp_path):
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
    first = payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    proof = consolidation.record_path(repo, 'feature/service-health')
    original = read_json(proof)
    (ledger / 'delivery-summary.md').write_text('# summary\n\nC2\n')
    commit(repo, 'docs: delivery-summary')
    second = payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))
    receipt = read_json(proof)
    assert receipt['head'] == second['head'] != first['head']
    assert original['proofs'][0] in receipt['proofs']
    git(origin, 'checkout', '-q', 'develop')
    (origin / 'AGENTS.md').write_text((origin / 'AGENTS.md').read_text() + '\n# auth note\n')
    commit(origin, 'docs: authorize note')
    git(origin, 'checkout', '-q', 'master')
    plan, opts = integrate(exe, repo, tmp_path)
    assert plan['base'] in {first['head'], second['head']}
    run = root / 'next'
    payload(packet(exe, repo, run, *opts))
    finish(exe, repo, run)
    assert payload(packet(exe, repo, run, '--stage', 'verify'))['result']['valid']


def test_failed_strict_does_not_issue_or_backfill_prp_proof(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    prepare_materials(exe, repo, ledger)
    exclude = Path(git(repo, 'rev-parse', '--path-format=absolute', '--git-path', 'info/exclude').stdout.strip())
    exclude.parent.mkdir(exist_ok=True)
    with exclude.open('a') as handle:
        handle.write('\n/docs/historical.md\n')
    page = repo / 'docs/historical.md'
    page.write_text('# 历史资料\n\n[旧说明](missing-history.md)\n')
    blocked = mdf(exe, 'consolidate', '--repo', str(repo))
    assert blocked.returncode and error_of(blocked)['error'] == 'post_validation_failed'
    receipt = read_json(consolidation.record_path(repo, 'feature/service-health'))
    assert receipt.get('pending') and not receipt.get('proofs')
    failed_head = sha(repo)
    page.unlink()
    payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))
    later = read_json(consolidation.record_path(repo, 'feature/service-health'))
    heads = {row['head'] for row in later.get('proofs') or []}
    assert failed_head not in heads
    _, data = locate(repo)
    try:
        material_gap(repo, git(repo, 'rev-parse', failed_head + '^').stdout.strip(), failed_head, data)
        raise AssertionError('strict 失败的 PRP 转换不得获得豁免')
    except MDFError as exc:
        assert exc.details['reason'] in {'missing_proof', 'proof_fields', 'prp_oid'}
