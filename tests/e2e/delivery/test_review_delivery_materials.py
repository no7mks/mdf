"""材料归属使用真实交付、审阅命令、提交树与原始回执。"""
from pathlib import Path

import pytest

from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from test_review_recheck import finish, packet, read, reviewed, save, sha


def fact_approval(exe, repo, tmp, base, path, role, *, finding=False):
    audit = payload(mdf(exe, 'fact-audit', '--scope', 'branch', '--base', base, '--force', '--delivery-materials', '--repo', str(repo)))
    ctx = audit['result']
    assert audit['semantic_review'] and path in ctx['paths']
    report = {k: ctx[k] for k in ('schema_version', 'mode', 'operation', 'against', 'worktree_sha256', 'rules_sha256',
                                  'context_sha256', 'paths', 'implementation_paths', 'document_paths', 'related_documents')}
    report.update(decision='pass', findings=[], incomplete=[], warnings=[
        dict(index=i, disposition='accepted', evidence='核对入口与目标页一致') for i in range(len(ctx['audit']['warnings']))])
    if finding:
        report.update(decision='changes_requested', findings=[dict(id='route-1', path=path, line=1, priority=2,
                                                                  trigger='查找使用入口', impact='路由次序不符', evidence=path + ':1')])
    save(tmp / 'ctx.json', ctx)
    save(tmp / 'report.json', report)
    save(tmp / 'basis.json', dict(path=path, role=role, source='用户入口职责', evidence='指向当前指南'))
    args = ['fact-audit-report-check', '--repo', str(repo), '--context-file', str(tmp / 'ctx.json'),
            '--report-file', str(tmp / 'report.json'), '--delivery-materials', '--material-basis', str(tmp / 'basis.json')]
    receipt = payload(mdf(exe, *args))
    assert receipt['result']['valid'] and payload(mdf(exe, *args)) == receipt
    return receipt['result']['decision']


@pytest.mark.parametrize('authorized', [False, True])
def test_fact_entry_requires_real_checked_round(python_exe, tmp_path, authorized):
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    left = sha(repo)
    with (repo / 'README.md').open('a') as stream:
        stream.write('# 使用入口\n\n[文档](docs/README.md)\n')
    commit(repo)
    if authorized:
        fact_approval(exe, repo, tmp_path, left, 'README.md', 'user')
    base = sha(repo)
    (repo / 'src/own.py').write_text('fixed\n')
    commit(repo)
    run = full / 'next'
    result = packet(exe, repo, run, '--verify-recheck', '--against', base, '--single-incremental')
    if not authorized:
        assert result.returncode and error_of(result)['details']['reason'] == 'foreign'
        return
    payload(result)
    ref, = read(run / 'plan.json')['plan']['material_refs']
    assert ref['head'] == base and ref['kind'] == 'fact'
    finish(exe, repo, run)
    assert payload(packet(exe, repo, run, '--stage', 'recheck'))['result']['valid']
    from mdf_core.workspace.gitutil import git_common_dir
    saved, = (git_common_dir(repo) / 'mdf/review-materials').glob('*/records/*.json')
    backup = saved.rename(tmp_path / 'saved.json')
    assert packet(exe, repo, run, '--stage', 'recheck').returncode
    backup.rename(saved)
    assert payload(packet(exe, repo, run, '--stage', 'recheck'))['result']['valid']


def test_hotfix_preparation_survives_later_commit_and_missing_result(python_exe, tmp_path):
    from mdf_test_support import write_work_objectives
    from mdf_core.workspace.gitutil import git_common_dir
    from support_delivery import local_repo
    exe = python_exe
    origin = local_repo(tmp_path)
    git(origin, 'tag', 'v1.2.0', 'master')
    repo = Path(payload(mdf(exe, 'start', '--repo', str(origin), '--kind', 'hotfix', '--name', 'fix-login',
                            '--objectives-file', str(write_work_objectives(tmp_path))))['worktree'])
    command = ('delivery', 'seal-materials', '--repo', str(repo))
    assert payload(mdf(exe, 'delivery', 'resolve-version', '--repo', str(repo)))['result']['version'] == '1.2.1'
    commit(repo)
    fixed = sha(repo)
    (repo / 'src/new.py').write_text('value = 1\n')
    commit(repo)
    storage, = (git_common_dir(repo) / 'mdf/review-materials').iterdir()
    result, = storage.glob('pending/*/resolve_version/*/*.result.json')
    backup = result.rename(tmp_path / 'saved-result.json')
    assert mdf(exe, *command).returncode and not (storage / 'index.json').exists()
    backup.rename(result)
    ref, = payload(mdf(exe, *command))['result']['sealed']
    assert ref['kind'] == 'resolve_version' and ref['head'] == fixed
    before = (storage / 'index.json').stat().st_mtime_ns
    assert payload(mdf(exe, *command))['result']['sealed'] == []
    assert (storage / 'index.json').stat().st_mtime_ns == before


def test_close_bug_and_recheck_use_original_commit(python_exe, tmp_path):
    from mdf_test_support import BUG_NAME, write_release_objectives
    from support_delivery import local_repo
    from mdf_core.execution.verify_run import run_verify_command
    exe = python_exe
    origin = local_repo(tmp_path)
    git(origin, 'tag', 'v1.2.0', 'master')
    repo = Path(payload(mdf(exe, 'start', '--repo', str(origin), '--kind', 'release', '--version', '1.3.0',
                            '--objectives-file', str(write_release_objectives(tmp_path))))['worktree'])
    bug = repo / 'docs/bugs' / BUG_NAME
    bug.write_text(bug.read_text().replace('status: open', 'status: fixed'))
    (repo / 'src/timeout.py').write_text('TIMEOUT = 2\n')
    commit(repo)
    fix = sha(repo)
    record = repo / 'changes/unreleased/1.3.0/bug-close.md'
    results = []
    for i in range(2):
        with record.open('a') as stream:
            stream.write(f'# bug-CD34 第 {i+1} 次核验\n\n核对超时上限。\n')
        test = run_verify_command(repo, f"'{exe}' -B -c 'from src.timeout import TIMEOUT; assert TIMEOUT == 2'", entry='quick')
        save(tmp_path / 'test.json', dict(test, id='bug-CD34', case='timeout', passed=True))
        review = dict(id='bug-CD34', reviewed_head=sha(repo), fix_commits=[fix], review_paths=['src/timeout.py'],
                      decision='pass', evidence='src/timeout.py:1')
        opts = ['--repo', str(repo), '--delivery-record', str(record), '--reproduction', str(tmp_path / 'test.json'),
                '--review', str(tmp_path / 'review.json')]
        args = ['bug', 'close', 'bug-CD34', '--fixed-in', '1.3.0'] if not i else ['delivery', 'seal-materials', '--prepare-closed', 'bug-CD34']
        save(tmp_path / 'review.json', dict(review, unresolved=['timeout']))
        assert mdf(exe, *args, *opts).returncode
        save(tmp_path / 'review.json', review)
        payload(mdf(exe, *args, *opts))
        commit(repo)
        results.append(sha(repo))
    refs = payload(mdf(exe, 'delivery', 'seal-materials', '--repo', str(repo)))['result']['sealed']
    assert [r['head'] for r in refs] == results and all(r['kind'] == 'bug_close' for r in refs)
    assert 'fixed_in: 1.3.0' in bug.read_text()


def test_real_feature_fact_bug_prp_then_target(python_exe, tmp_path):
    from mdf_core.lifecycle.consolidation import record_path
    from mdf_core.reviewing.materials import proof_path
    from mdf_core.lifecycle.delivery_state import locate
    from test_review_recheck import recheck, prepare_materials, integrate
    from review.test_review_recheck_blockers import advance_target, complete_merge
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    initial = sha(repo)
    (repo / 'src/own.py').write_text('fixed\n')
    commit(repo)
    root, _ = recheck(exe, repo, initial, full)
    base = sha(repo)
    with (repo / 'README.md').open('a') as stream:
        stream.write('# 使用入口\n\n[使用指南](docs/user-guide/README.md)\n')
    commit(repo)
    fact_approval(exe, repo, tmp_path, base, 'README.md', 'user')
    prepare_materials(exe, repo, ledger)
    change = ledger / 'CHANGE.md'
    change.write_text(change.read_text().replace('fixed: []', 'fixed: [bug-CD34]'))
    objectives = ledger / 'objectives.md'
    objectives.write_text(objectives.read_text().replace('- [x] catch-up', '- [ ] catch-up'))
    commit(repo)
    sync = payload(mdf(exe, 'catch-up', '--repo', str(repo)))
    payload(mdf(exe, 'catch-up', '--repo', str(repo), '--complete', '--reviewed-head', sync['head'], '--summary', '核对本次交付材料'))
    result = payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    _, data = locate(repo)
    receipt = read(record_path(repo, data['branch']))
    proof = read(proof_path(repo, data, result['head']))
    assert proof['proposal'] == 'prp-0001' and [r['id'] for r in proof['bugs']] == ['bug-CD34']
    assert receipt['strict']['head'] == result['head'] and len(receipt['proofs']) == 1
    advance_target(tmp_path / 'repo', 'advance after fact')
    _, opts = integrate(exe, repo, tmp_path)
    run = root / 'next'
    from mdf_core.workspace.gitutil import git_common_dir
    index, = (git_common_dir(repo) / 'mdf/review-materials').glob('*/index.json')
    backup = index.rename(tmp_path / 'original-index.json')
    assert packet(exe, repo, run, *opts).returncode and not (run / 'plan.json').exists()
    backup.rename(index)
    payload(packet(exe, repo, run, *opts))
    snap = read(run / 'plan.json')['review_snapshot']
    assert snap['material_proofs'] == receipt['proofs'] and snap['material_refs'][0]['kind'] == 'fact'
    complete_merge(exe, repo, run)


@pytest.mark.parametrize('github', [False, True])
def test_release_and_lock_proofs_survive_replay(python_exe, tmp_path, monkeypatch, github):
    from mdf_core.foundation.errors import MDFError
    from mdf_core.lifecycle.delivery_state import locate
    from mdf_core.lifecycle.consolidation import record_path
    from mdf_core.reviewing.materials import material_gap, proof_path
    from support_release_flow import prepared_release
    exe = python_exe
    _, _, repo, _ = prepared_release(exe, tmp_path, monkeypatch, github=github, consolidate=False)
    before = sha(repo)
    first = payload(mdf(exe, 'consolidate', '--repo', str(repo), '--release-date', '2026-11-20'))['head']
    _, data = locate(repo)
    proof = read(proof_path(repo, data, first))
    assert proof['release']['version'] == '1.3.0' and proof['release']['moves']
    assert {item['id'] for item in proof['release']['archived']} >= {'prp-0001', 'bug-CD34'}
    material_gap(repo, before, first, data)
    locked = payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))['head']
    assert locked != first
    receipt = read(record_path(repo, data['branch']))
    assert [r['head'] for r in receipt['proofs']] == [first, locked]
    page = read(proof_path(repo, data, locked))['release']['notes']
    assert page['input']['oid'] and page['output']['mode'] == '100644'
    material_gap(repo, before, locked, data, proofs=receipt['proofs'])
    path = repo / page['path']
    path.write_text(path.read_text() + '\n<!-- manual -->\n')
    commit(repo)
    with pytest.raises(MDFError):
        material_gap(repo, locked, sha(repo), data)


def test_fact_rounds_keep_superseded_versions_and_refuse_missing_receipt(python_exe, tmp_path):
    from mdf_core.foundation.errors import MDFError
    from mdf_core.lifecycle.delivery_state import locate
    from mdf_core.reviewing.material_records import directory
    from mdf_core.reviewing.materials import material_gap
    exe = python_exe
    repo, _, _ = reviewed(exe, tmp_path)
    _, data = locate(repo)
    left = sha(repo)
    name = 'docs/README.md'
    file = repo / name
    old = file.read_text()
    file.write_text(old + '\n- [架构](system/architecture/current.md)\n')
    commit(repo)
    first = sha(repo)
    assert fact_approval(exe, repo, tmp_path, left, name, 'routing', finding=True) == 'changes_requested'
    with pytest.raises(MDFError):
        material_gap(repo, left, first, data)
    file.write_text(old.replace('# Documentation', '# 当前文档') + '\n- [架构](system/architecture/current.md)\n')
    commit(repo)
    assert fact_approval(exe, repo, tmp_path, left, name, 'routing') == 'pass'
    material_gap(repo, left, sha(repo), data)
    root = directory(repo, data)
    entries = read(root / 'index.json')['entries']
    assert [row['head'] for row in entries] == [first, sha(repo)]
    receipt, = [p for p in (root / 'fact' / first).glob('*/*.json') if p.name != 'audit.json']
    backup = receipt.rename(tmp_path / 'receipt.json')
    with pytest.raises(MDFError):
        material_gap(repo, left, sha(repo), data)
    backup.rename(receipt)
    material_gap(repo, left, sha(repo), data)
