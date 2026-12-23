"""Issue 61 高风险验收：证明、归档、注入、catch-up 与 CRLF。"""
import json
import os
from pathlib import Path

from mdf_core.lifecycle import catchup, consolidation, target_integration
from mdf_core.lifecycle.delivery_state import digest, locate, read_json
from mdf_core.reviewing.history import pointer_file
from mdf_core.reviewing.materials import proof_path
from mdf_core.workspace.gitutil import git_common_dir
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from test_review_integration import incoming
from test_review_recheck import (fact_branch, finish, integrate, packet, pointer, prepare_materials, read,
                                 recheck, record, reviewed, save, sha)
from .test_review_recheck_blockers import advance_target, chain_file, complete_merge, merge_ready


def arm_catchup(ledger):
    text = ledger.read_text().replace('- [ ]', '- [x]').replace('- [x] catch-up', '- [ ] catch-up')
    ledger.write_text(text)


def test_forged_proof_fields_block_merge_freeze(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, root, origin, recorded = merge_ready(exe, tmp_path, separate_fact_commit=False)
    _, data = locate(repo)
    receipt = read_json(consolidation.record_path(repo, 'feature/service-health'))
    head = receipt['proofs'][0]['head']
    path = proof_path(repo, data, head)
    original = path.read_text()
    body = json.loads(original)
    state_path = target_integration.state_path(repo, 'feature/service-health')
    pending = None
    for key, value in (('expected_tree', '0' * 40), ('start_head', '1' * 40), ('after_oid', '2' * 40),
                       ('before_oid', '3' * 40)):
        path.write_text(json.dumps(dict(body, **{key: value})))
        failed = mdf(exe, 'incremental-integration', '--repo', str(repo))
        error = error_of(failed)
        assert error['error'] == 'invalid_review_report' and error['details']['reason'] == 'proof_digest', key
        assert error['details']['commit'] == head and read(path) == dict(body, **{key: value}), key
        state = read(state_path)
        assert state['merge_input']['before'] == head and 'review_snapshot' not in state, key
        if pending is None:
            pending = state, sha(repo)
        else:
            assert (state, sha(repo)) == pending, key
        path.write_text(original)
    plan, opts = integrate(exe, repo, tmp_path)
    assert plan['head'] == pending[1] and read(state_path)['review_snapshot']['material_proofs'] == receipt['proofs']
    payload(packet(exe, repo, root / 'next', *opts))
    assert plan['base'] and recorded['head'] and origin.exists() and ledger.exists()


def test_catchup_freeze_then_reconsolidate_keeps_proofs(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, root, origin, recorded = merge_ready(exe, tmp_path, separate_fact_commit=False)
    arm_catchup(ledger / 'objectives.md')
    commit(repo)
    remote = tmp_path / 'origin.git'
    git(repo, 'clone', '--bare', str(repo), str(remote))
    git(repo, 'remote', 'add', 'origin', str(remote))
    peer = tmp_path / 'peer'
    git(repo, 'clone', str(remote), str(peer))
    incoming(peer, 1, 0, suffix='cu')
    git(peer, 'push', 'origin', 'HEAD')
    receipt = consolidation.record_path(repo, 'feature/service-health')
    proofs = read(receipt)['proofs']
    payload(mdf(exe, 'catch-up', '--repo', str(repo)))
    state_path = catchup.state_path(repo, 'feature/service-health')
    frozen = list(read(state_path)['review_snapshot']['material_proofs'])
    assert frozen and frozen == proofs
    (ledger / 'delivery-summary.md').write_text('# summary\n\ncatch-up C2\n')
    commit(repo, 'docs: delivery-summary')
    before = state_path.read_bytes(), receipt.read_bytes(), sha(repo)
    blocked = mdf(exe, 'consolidate', '--repo', str(repo), '--incremental')
    error = error_of(blocked)
    assert error['error'] == 'stage_prerequisite' and error['details']['pending'] == ['catch-up']
    assert (state_path.read_bytes(), receipt.read_bytes(), sha(repo)) == before
    assert read(state_path)['review_snapshot']['material_proofs'] == frozen
    plan = payload(mdf(exe, 'catch-up', '--repo', str(repo)))['plan']
    assert read(state_path)['review_snapshot']['material_proofs'] == frozen
    file = tmp_path / 'review.json'
    save(file, plan['review'])
    run = root / 'next'
    payload(packet(exe, repo, run, '--single-incremental', '--against', plan['base'], '--paths-file', str(file)))
    finish(exe, repo, run)
    assert payload(packet(exe, repo, run, '--stage', 'verify'))['result']['valid']
    done = mdf(exe, 'catch-up', '--repo', str(repo), '--complete', '--reviewed-head', sha(repo), '--summary', '同步验收')
    assert done.returncode == 0 and payload(done)['completed']
    payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))
    assert read(state_path)['review_snapshot']['material_proofs'] == frozen
    assert read(receipt)['proofs'] == frozen and read(receipt)['incremental']
    assert recorded['head'] and origin.exists()


def test_archive_tamper_and_duplicate_consume_fail(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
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
    archived = chain_file(repo, recorded)
    original = archived.read_text()
    body = json.loads(original)
    body['links'] = []
    body['links_sha256'] = digest([])
    archived.write_text(json.dumps(body))
    (repo / 'src/own.py').write_text('after-archive\n')
    commit(repo)
    assert packet(exe, repo, nxt / 'next').returncode
    archived.write_text(original)
    payload(packet(exe, repo, nxt / 'next'))
    marker = root / 'recheck.json'
    saved = marker.read_text()
    marker.unlink()
    assert packet(exe, repo, root, '--stage', 'recheck').returncode
    marker.write_text(saved)
    fresh = pointer(repo, ledger)
    assert fresh['root'] == str(nxt)
    ident = digest(dict(branch=fresh['branch'], instance=fresh['instance'], start=fresh['start']))
    current = read(git_common_dir(repo) / 'mdf/review-rechecks' / ident / (digest(fresh) + '.json'))
    assert current['links'] == [] and pointer_file(repo, read(ledger / 'delivery.json')).is_file()


def test_recheck_covers_fixture_config_and_tool_input(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    left = sha(repo)
    (repo / 'src/own.py').write_text('mix\n')
    (repo / 'tests').mkdir(exist_ok=True)
    (repo / 'tests/fixture.json').write_text('{}\n')
    (repo / 'tests/tool_input.txt').write_text('input\n')
    (repo / 'pytest.ini').write_text('[pytest]\n')
    commit(repo)
    last = pointer(repo, ledger)['last']
    root = Path(last) / 'next'
    payload(packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left))
    paths = {path for slot in read(root / 'plan.json')['plan']['slots'] for path in slot['paths']}
    assert {'src/own.py', 'tests/fixture.json', 'tests/tool_input.txt', 'pytest.ini'} <= paths
    finish(exe, repo, root)
    payload(packet(exe, repo, root, '--stage', 'recheck'))


def test_recheck_rejects_external_contract_and_restore(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    modules = repo / '.mdf/modules.yaml'
    modules.write_text(modules.read_text().replace('    ignore: []', '    contracts: ["docs/schema.json"]\n    ignore: []'))
    commit(repo, 'docs: declare contract')
    recorded = pointer(repo, ledger)
    (repo / 'src/own.py').write_text('after-rule\n')
    commit(repo)
    # 规则变化后须先完整重审，再测外部 contract。
    nxt = Path(recorded['last']) / 'next'
    payload(packet(exe, repo, nxt))
    finish(exe, repo, nxt)
    assert payload(record(exe, repo, nxt))['result']['recorded']
    left = sha(repo)
    (repo / 'docs').mkdir(exist_ok=True)
    (repo / 'docs/schema.json').write_text('{}\n')
    commit(repo)
    last = pointer(repo, ledger)['last']
    failed = packet(exe, repo, Path(last) / 'next', '--verify-recheck', '--single-incremental', '--against', left)
    assert failed.returncode and error_of(failed)['details']['reason'] == 'external_contract'
    git(repo, 'reset', '--hard', left)
    (repo / 'src/own.py').write_text('v2\n')
    commit(repo)
    (repo / 'src/own.py').write_text('own\n')
    (repo / 'src/extra.py').write_text('extra\n')
    commit(repo)
    first = payload(packet(exe, repo, Path(last) / 'next', '--verify-recheck', '--single-incremental', '--against', left))['result']['recheck']
    assert (first['index'], first['total'], first['action']) == (0, 2, 'review_2a')
    assert not (Path(last) / 'next' / 'segments/1').exists()
    assert packet(exe, repo, Path(last) / 'next', '--stage', 'recheck').returncode


def test_restore_rejected_at_recheck_accept_and_merge_replay(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    recorded = pointer(repo, ledger)
    left = sha(repo)
    (repo / 'src/own.py').write_text('temp\n')
    commit(repo)
    (repo / 'src/own.py').write_text('own\n')
    (repo / 'src/more.py').write_text('more\n')
    commit(repo)
    root = Path(recorded['last']) / 'next'
    first = payload(packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left))['result']['recheck']
    assert (first['index'], first['total'], first['action']) == (0, 2, 'review_2a')
    assert not (root / 'segments/1').exists()
    assert packet(exe, repo, root, '--stage', 'recheck').returncode
    fact_branch(exe, repo, ledger)
    prepare_materials(exe, repo, ledger)
    payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    origin = tmp_path / 'repo'
    advance_target(origin, 'auth note')
    before_merge = sha(repo)
    assert mdf(exe, 'incremental-integration', '--repo', str(repo)).returncode
    git(repo, 'reset', '--hard', before_merge)
    state = target_integration.state_path(repo, 'feature/service-health')
    if state.exists():
        state.unlink()
    root.rename(tmp_path / 'incomplete-recheck')
    git(repo, 'reset', '--hard', left)
    (repo / 'src/own.py').write_text('fixed\n')
    commit(repo)
    root, _ = recheck(exe, repo, left, recorded['last'])
    fact_branch(exe, repo, ledger)
    prepare_materials(exe, repo, ledger)
    payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    origin = tmp_path / 'repo'
    advance_target(origin, 'auth note')
    plan, opts = integrate(exe, repo, tmp_path)
    payload(packet(exe, repo, root / 'next', *opts))
    assert plan['base']


def test_superseded_partial_and_destroyed_old_chain(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, root, origin, recorded = merge_ready(exe, tmp_path, separate_fact_commit=False)
    plan, opts = integrate(exe, repo, tmp_path)
    old = root / 'next'
    payload(packet(exe, repo, old, *opts))
    row = read(old / 'shard-r1.json')
    from test_review_recheck import answer
    save(old / 'reports/r1.json', answer(row))
    advance_target(origin, 'again')
    replacement, opts = integrate(exe, repo, tmp_path)
    assert replacement['base'] == plan['base']
    path = chain_file(repo, recorded)
    original = path.read_text()
    body = json.loads(original)
    body['links'] = []
    body['links_sha256'] = digest([])
    path.write_text(json.dumps(body))
    state = target_integration.state_path(repo, 'feature/service-health')
    before = state.read_bytes()
    run = old / 'next'
    receipt = (old / 'reports/r1.json').read_bytes()
    error = error_of(packet(exe, repo, run, *opts))
    assert error['error'] == 'invalid_review_report' and 'Recheck 链接摘要不符' in error['message']
    assert state.read_bytes() == before and not run.exists()
    assert (old / 'reports/r1.json').read_bytes() == receipt and pointer(repo, ledger) == recorded
    path.write_text(original)
    result = payload(packet(exe, repo, run, *opts))['result']
    assert read(run / 'plan.json')['left'] == plan['base']
    assert read(state)['review_binding']['plan_sha256'] == result['plan_sha256']
    assert ledger.exists()


def test_consecutive_catchup_blocks_destroyed_old_chain(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, root, origin, recorded = merge_ready(exe, tmp_path, separate_fact_commit=False)
    arm_catchup(ledger / 'objectives.md')
    commit(repo)
    remote = tmp_path / 'origin.git'
    git(repo, 'clone', '--bare', str(repo), str(remote))
    git(repo, 'remote', 'add', 'origin', str(remote))
    peer = tmp_path / 'peer'
    git(repo, 'clone', str(remote), str(peer))
    incoming(peer, 1, 0, suffix='one')
    git(peer, 'push', 'origin', 'HEAD')
    plan = payload(mdf(exe, 'catch-up', '--repo', str(repo)))['plan']
    file = tmp_path / 'review.json'
    save(file, plan['review'])
    first = root / 'next'
    payload(packet(exe, repo, first, '--single-incremental', '--against', plan['base'], '--paths-file', str(file)))
    finish(exe, repo, first)
    payload(packet(exe, repo, first, '--stage', 'verify'))
    done = mdf(exe, 'catch-up', '--repo', str(repo), '--complete', '--reviewed-head', sha(repo), '--summary', '同步验收')
    assert done.returncode == 0 and payload(done)['completed']
    git(repo, 'update-ref', 'refs/remotes/origin/develop', sha(peer))
    incoming(peer, 1, 0, suffix='two')
    git(peer, 'push', 'origin', 'HEAD')
    path = chain_file(repo, recorded)
    original = path.read_text()
    body = json.loads(original)
    body['links'] = []
    body['links_sha256'] = digest([])
    path.write_text(json.dumps(body))
    state = catchup.state_path(repo, 'feature/service-health')
    completed = read(state)
    failed = mdf(exe, 'catch-up', '--repo', str(repo))
    error = error_of(failed)
    assert error['error'] == 'invalid_review_report' and 'Recheck 链接摘要不符' in error['message']
    pending = read(state)
    assert pending['base'] == completed['completed_head'] and pending['merge_input']['other'] == sha(peer)
    assert pending['previous_review']['run_dir'] == str(first)
    assert pending['previous_review']['verified_sha256'] == completed['verified_sha256']
    assert not {'completed_head', 'review_snapshot', 'snapshot_sha256', 'review_binding'} & pending.keys()
    assert not (first / 'next').exists() and pointer(repo, ledger) == recorded
    path.write_text(original)
    resumed = payload(mdf(exe, 'catch-up', '--repo', str(repo)))['plan']
    current = read(state)
    assert resumed['base'] == pending['base'] and current['previous_review'] == pending['previous_review']
    assert current['review_snapshot']['base'] == resumed['base'] and 'completed_head' not in current
    assert origin.exists() and recorded['head']


def test_tampered_receipts_report_details(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    recorded = pointer(repo, ledger)
    left = sha(repo)
    (repo / 'src/own.py').write_text('fixed\n')
    commit(repo)
    root, _ = recheck(exe, repo, left, recorded['last'])
    path = chain_file(repo, recorded)
    original = path.read_text()
    body = json.loads(original)
    body['links'] = []
    body['links_sha256'] = digest([])
    path.write_text(json.dumps(body))
    failed = packet(exe, repo, root / 'next')
    err = error_of(failed)
    assert failed.returncode and err['error'] == 'invalid_review_report'
    assert err['details'] and set(err['details']) >= {'left', 'head', 'commit', 'path', 'missing_receipt', 'reason',
                                                      'next_action'}
    path.write_text(original)
    report = root / 'reports' / 'r1.json'
    saved = report.read_text()
    stamp = report.stat()
    report.write_text(saved.replace('}', ', "tamper": true}', 1))
    failed = packet(exe, repo, root, '--stage', 'recheck')
    assert failed.returncode
    report.write_text(saved)
    os.utime(report, ns=(stamp.st_atime_ns, stamp.st_mtime_ns))
    payload(packet(exe, repo, root, '--stage', 'recheck'))


def test_nested_recheck_repair_requires_each_layer(python_exe, tmp_path):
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
    (repo / 'src/own.py').write_text('partial\n')
    commit(repo)
    repair = root / 'repair'
    payload(packet(exe, repo, repair, '--single-incremental', '--against', parent_head))
    finish(exe, repo, repair, finding=True)
    mid = sha(repo)
    (repo / 'src/own.py').write_text('repaired\n')
    commit(repo)
    nested = repair / 'repair'
    payload(packet(exe, repo, nested, '--single-incremental', '--against', mid))
    finish(exe, repo, nested)
    accepted = payload(packet(exe, repo, root, '--stage', 'recheck'))['result']
    assert accepted['valid'] and accepted['last'] == str(nested)
    shard = nested / 'shard-r1.json'
    blob = shard.read_text()
    shard.unlink()
    assert packet(exe, repo, root, '--stage', 'recheck').returncode and not shard.exists()
    shard.write_text(blob)


def test_raw_crlf_prp_blob_is_rejected(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    prepare_materials(exe, repo, ledger)
    payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    left = sha(repo)
    path = repo / 'docs/proposals/prp-0001-service-health.md'
    raw = path.read_bytes().replace(b'\n', b'\r\n')
    path.write_bytes(raw)
    commit(repo, 'docs: crlf prp')
    _, data = locate(repo)
    from mdf_core.foundation.errors import MDFError
    from mdf_core.reviewing.materials import material_gap
    try:
        material_gap(repo, left, sha(repo), data)
        raise AssertionError('原始 CRLF blob 不得按材料通过')
    except MDFError as exc:
        assert exc.code == 'invalid_review_report'
        assert exc.details['reason'] in {'crlf_or_missing', 'missing_proof', 'prp_status_line', 'foreign'}
        assert exc.details['path'] in {None, 'docs/proposals/prp-0001-service-health.md'}
