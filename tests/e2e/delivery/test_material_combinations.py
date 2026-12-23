"""同一真实输入跨多轮归属、冻结和恢复。"""
import json
from pathlib import Path

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.consolidation import record_path
from mdf_core.lifecycle.delivery_state import digest, locate
from mdf_core.reviewing.material_records import directory
from mdf_core.reviewing.materials import material_gap, proof_path
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_release_flow import prepared_release
from test_review_delivery_materials import fact_approval
from test_review_recheck import finish, packet, prepare_materials, read, recheck, record, reviewed, save, sha


@pytest.mark.parametrize('github', [True, False])
def test_notes_only_certified_by_lock(python_exe, tmp_path, monkeypatch, github):
    exe = python_exe
    _, _, repo, _ = prepared_release(exe, tmp_path, monkeypatch, github=github, consolidate=False)
    _, data = locate(repo)
    first = payload(mdf(exe, 'consolidate', '--repo', str(repo), '--release-date', '2026-11-20'))['head']
    receipt = record_path(repo, data['branch'])
    assert not read(receipt)['input_proofs']
    locked = payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))['head']
    refs = read(receipt)['input_proofs']
    assert refs and first != locked
    bodies = [read(directory(repo, data) / 'records' / (r['sha256'] + '.json')) for r in refs]
    assert any(b['payload']['consumer_head'] == locked and any(p.endswith('release-notes.json') for p in b['payload']['reviewed_inputs']) for b in bodies)


def test_archive_move_proof_cannot_be_erased(python_exe, tmp_path, monkeypatch):
    _, _, repo, _ = prepared_release(python_exe, tmp_path, monkeypatch)
    _, data = locate(repo)
    head = sha(repo)
    receipt = record_path(repo, data['branch'])
    proof = proof_path(repo, data, head)
    body, state = read(proof), read(receipt)
    base = body['start_head']
    material_gap(repo, base, head, data)
    assert body['release']['moves']
    body['release']['moves'] = []
    state['proofs'][-1]['sha256'] = digest(body)
    save(proof, body)
    save(receipt, state)
    with pytest.raises(MDFError):
        material_gap(repo, base, head, data)


@pytest.mark.parametrize('damage', ['kind', 'exit', 'smoke'])
def test_fixed_requires_complete_branch(python_exe, tmp_path, damage):
    exe = python_exe
    repo, ledger, _ = reviewed(exe, tmp_path)
    prepare_materials(exe, repo, ledger)
    change = ledger / 'CHANGE.md'
    change.write_text(change.read_text().replace('fixed: []', 'fixed: [bug-CD34]'))
    path = ledger / 'verification-report.json'
    report = read(path)
    if damage == 'kind':
        report['kind'] = 'release'
    elif damage == 'exit':
        report['results'][0]['exit_code'] = 1
    else:
        report['results'] = [r for r in report['results'] if r['entry'] != 'smoke']
    save(path, report)
    commit(repo)
    before = sha(repo)
    assert mdf(exe, 'consolidate', '--repo', str(repo)).returncode
    assert sha(repo) == before and not git(repo, 'status', '--porcelain').stdout


def test_ordinary_next_binds_fact(python_exe, tmp_path):
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    left = sha(repo)
    (repo / 'src/own.py').write_text('rechecked\n')
    commit(repo)
    run, _ = recheck(exe, repo, left, full)
    base = sha(repo)
    (repo / 'README.md').write_text('# 使用入口\n\n[文档](docs/README.md)\n')
    commit(repo)
    fact_approval(exe, repo, tmp_path, base, 'README.md', 'user')
    (repo / 'src/own.py').write_text('next\n')
    commit(repo)
    nxt = run / 'next'
    payload(packet(exe, repo, nxt))
    plan = read(nxt / 'plan.json')['plan']
    ref, = plan['material_refs']
    assert ref['kind'] == 'fact'
    finish(exe, repo, nxt)
    root = directory(repo, locate(repo)[1])
    path = root / 'records' / (ref['sha256'] + '.json')
    backup = path.rename(tmp_path / 'old-record')
    assert record(exe, repo, nxt).returncode
    backup.rename(path)
    assert payload(record(exe, repo, nxt))['result']['recorded']


@pytest.mark.parametrize('decision', ['needs-review', 'changes_requested'])
def test_fact_retry_after_round_interruption(python_exe, tmp_path, monkeypatch, decision):
    from mdf_core.reviewing import fact_materials
    exe = python_exe
    repo, _, _ = reviewed(exe, tmp_path)
    base = sha(repo)
    (repo / 'README.md').write_text('# 使用入口\n\n[文档](docs/README.md)\n')
    commit(repo)
    root = directory(repo, locate(repo)[1])
    ctx = payload(mdf(exe, 'fact-audit', '--repo', str(repo), '--scope', 'branch', '--base', base, '--force', '--delivery-materials'))['result']
    report = {k: ctx[k] for k in ('schema_version', 'mode', 'operation', 'against', 'worktree_sha256', 'rules_sha256',
                                  'context_sha256', 'paths', 'implementation_paths', 'document_paths', 'related_documents')}
    report.update(decision=decision, incomplete=['待核'] if decision == 'needs-review' else [], warnings=[
        dict(index=i, disposition='accepted', evidence='核对入口') for i in range(len(ctx['audit']['warnings']))],
        findings=[] if decision == 'needs-review' else [dict(id='r1', priority=2, line=1, path='README.md', trigger='入口', impact='错链', evidence='README.md:1')])
    save(tmp_path / 'context', ctx)
    save(tmp_path / 'report', report)
    args = ('fact-audit-report-check', '--repo', str(repo), '--delivery-materials', '--context-file', str(tmp_path / 'context'),
            '--report-file', str(tmp_path / 'report'))
    series = root / 'fact' / (base + '.json')
    write = fact_materials.write_json

    def stop(path, body):
        if path == series:
            raise OSError('series 中断')
        write(path, body)

    with monkeypatch.context() as patch:
        patch.setattr(fact_materials, 'write_json', stop)
        assert mdf(exe, *args).returncode
    assert payload(mdf(exe, *args))['result']['decision'] == decision
    assert len(read(series)['rounds']) == 1
    assert fact_approval(exe, repo, tmp_path, base, 'README.md', 'user') == 'pass'
    assert len(read(series)['rounds']) == 2
    material_gap(repo, base, sha(repo), locate(repo)[1])


@pytest.mark.parametrize('abandon', [False, True])
def test_seal_finds_commit_not_pending_directory(python_exe, tmp_path, abandon):
    from support_delivery import local_repo
    from mdf_test_support import write_work_objectives
    origin = local_repo(tmp_path)
    git(origin, 'tag', 'v1.2.0', 'master')
    repo = Path(payload(mdf(python_exe, 'start', '--repo', str(origin), '--kind', 'hotfix', '--name', 'fix-login',
                            '--objectives-file', str(write_work_objectives(tmp_path))))['worktree'])
    ledger, data = locate(repo)
    root = directory(repo, data)
    parent = sha(repo)
    raw = (ledger / 'delivery.json').read_bytes()
    payload(mdf(python_exe, 'delivery', 'resolve-version', '--repo', str(repo)))
    if abandon:
        (ledger / 'delivery.json').write_bytes(raw)
        (ledger / 'fact-audit.md').write_text('未修改版本\n')
    commit(repo)
    args = ('delivery', 'seal-materials', '--repo', str(repo))
    if abandon:
        assert not payload(mdf(python_exe, *args))['result']['sealed']
        return
    pending = root / 'pending' / parent
    backup = pending.rename(tmp_path / 'saved')
    assert mdf(python_exe, *args).returncode and not (root / 'index.json').exists()
    backup.rename(pending)
    assert payload(mdf(python_exe, *args))['result']['sealed'][0]['head'] == sha(repo)


@pytest.mark.parametrize('status', ['failure', 'skipped', 'wrong', 'duplicate', 'passed'])
def test_bug_close_reads_reproduction_case(python_exe, tmp_path, status):
    from mdf_test_support import BUG_NAME, write_release_objectives
    from support_delivery import local_repo
    origin = local_repo(tmp_path)
    git(origin, 'tag', 'v1.2.0', 'master')
    repo = Path(payload(mdf(python_exe, 'start', '--repo', str(origin), '--kind', 'release', '--version', '1.3.0',
                            '--objectives-file', str(write_release_objectives(tmp_path))))['worktree'])
    bug = repo / 'docs/bugs' / BUG_NAME
    bug.write_text(bug.read_text().replace('status: open', 'status: fixed'))
    (repo / 'src/timeout.py').write_text('TIMEOUT = 2\n')
    commit(repo)
    before = bug.read_bytes()
    ledger = repo / 'changes/unreleased/1.3.0/bug-close.md'
    ledger.write_text('# bug-CD34\n\n验证超时上限。\n')
    xml = tmp_path / 'test.xml'
    case = 'other' if status == 'wrong' else 'timeout'
    inner = f'<{status}/>' if status in ('failure', 'skipped') else ''
    row = f'<testcase name="{case}" classname="service">{inner}</testcase>'
    xml.write_text('<testsuite>' + row * (2 if status == 'duplicate' else 1) + '</testsuite>')
    save(tmp_path / 'result', dict(id='bug-CD34', command='pytest', exit_code=0, case='timeout', passed=True, report=str(xml)))
    save(tmp_path / 'review', dict(id='bug-CD34', reviewed_head=sha(repo), fix_commits=[sha(repo)], review_paths=['src/timeout.py'],
                                  decision='pass', evidence='src/timeout.py:1'))
    answer = mdf(python_exe, 'bug', 'close', 'bug-CD34', '--fixed-in', '1.3.0', '--repo', str(repo), '--delivery-record', str(ledger),
                 '--reproduction', str(tmp_path / 'result'), '--review', str(tmp_path / 'review'))
    if status != 'passed':
        assert answer.returncode and bug.read_bytes() == before
    else:
        assert payload(answer)['status'] == 'closed'


def test_partial_original_never_becomes_visible(tmp_path, monkeypatch):
    import os
    from mdf_core.reviewing.material_records import store
    raw = b'original content'
    seen = []

    def interrupt(src, dest):
        seen.append(Path(dest))
        assert Path(src).read_bytes() == raw
        raise OSError('发布前中断')

    with monkeypatch.context() as patch:
        patch.setattr(os, 'link', interrupt)
        with pytest.raises(OSError):
            store(tmp_path, 'report', raw)
    assert not seen[0].exists()
    ref = store(tmp_path, 'report', raw)
    stamp = seen[0].stat().st_mtime_ns
    assert store(tmp_path, 'report', raw) == ref and seen[0].stat().st_mtime_ns == stamp
    seen[0].write_bytes(b'bad')
    with pytest.raises(MDFError):
        store(tmp_path, 'report', raw)


def test_manifest_cannot_also_drive_suite(tmp_path):
    from support_delivery import local_repo
    from mdf_core.lifecycle.archive_proof import safe_paths
    from mdf_core.reviewing.git_evidence import changes
    repo = local_repo(tmp_path)
    modules = repo / '.mdf/modules.yaml'
    modules.write_text(modules.read_text().replace('    ignore: []', '    ignore: []\n    extra_inputs: [".mdf/manifest.yaml"]'))
    commit(repo)
    base = sha(repo)
    manifest = repo / '.mdf/manifest.yaml'
    manifest.write_text(manifest.read_text().replace('1.2.0', '1.3.0'))
    commit(repo)
    head = sha(repo)
    with pytest.raises(MDFError, match='兼任'):
        safe_paths(repo, base, head, changes(repo, {head})[head])


def test_adr_structural_link_only(tmp_path):
    from support_delivery import local_repo
    from mdf_core.reviewing.fact_materials import structural_rewrite
    repo = local_repo(tmp_path)
    name = 'docs/context/adr/adr-0001.md'
    target = 'docs/system/architecture/current.md'
    constraint = '调用必须先完成校验。'
    link = '[架构](../../system/architecture/current.md)'
    adr = repo / name
    adr.parent.mkdir(parents=True, exist_ok=True)
    adr.write_text('# 决策\n\n保留历史。\n\n' + constraint + '\n')
    commit(repo)
    left = sha(repo)
    with (repo / target).open('a') as stream:
        stream.write('\n' + constraint + '\n')
    adr.write_text(adr.read_text().replace(constraint, link))
    commit(repo)
    basis = dict(target=target, constraint=constraint, link=link)
    structural_rewrite(repo, name, left, sha(repo), basis)
    adr.write_text(adr.read_text().replace(link, link + '替换原决策。'))
    commit(repo)
    with pytest.raises(MDFError):
        structural_rewrite(repo, name, left, sha(repo), dict(basis, link=link + '替换原决策。'))


@pytest.mark.parametrize('stop_at', ['round', 'index'])
def test_fact_publication_resumes_without_second_clear(python_exe, tmp_path, monkeypatch, stop_at):
    from mdf_core.reviewing import fact_materials
    from mdf_core.workspace import clear_commits
    exe = python_exe
    repo, _, _ = reviewed(exe, tmp_path)
    base = sha(repo)
    (repo / 'README.md').write_text('# 入口\n\n[文档](docs/README.md)\n')
    commit(repo)
    root = directory(repo, locate(repo)[1])
    immutable = fact_materials.immutable
    calls = []
    update = clear_commits.record

    def count(*args, **kwargs):
        calls.append(args)
        return update(*args, **kwargs)

    def stop(path, body):
        if 'previous_round_sha256' in body:
            raise OSError('单轮发布前中断')
        return immutable(path, body)

    def stop_publish(*args):
        raise OSError('索引发布前中断')

    monkeypatch.setattr(clear_commits, 'record', count)
    with monkeypatch.context() as patch:
        patch.setattr(fact_materials, 'immutable' if stop_at == 'round' else 'publish', stop if stop_at == 'round' else stop_publish)
        with pytest.raises(AssertionError):
            fact_approval(exe, repo, tmp_path, base, 'README.md', 'user')
    assert not (root / 'index.json').exists()
    before = len(calls)
    args = ('fact-audit-report-check', '--repo', str(repo), '--delivery-materials', '--context-file', str(tmp_path / 'ctx.json'),
            '--report-file', str(tmp_path / 'report.json'), '--material-basis', str(tmp_path / 'basis.json'))
    receipt = payload(mdf(exe, *args))
    assert payload(mdf(exe, *args)) == receipt and len(calls) == before
    assert len(read(root / 'index.json')['entries']) == 1


def test_frozen_release_input_uses_original_receipt(python_exe, tmp_path, monkeypatch):
    from mdf_core.reviewing.design_reviews import reviewed_gap
    _, _, repo, _ = prepared_release(python_exe, tmp_path, monkeypatch, consolidate=False)
    _, data = locate(repo)
    parent = sha(repo)
    path = repo / 'changes/unreleased/1.3.0/release-reconciliation.md'
    path.write_text('# 对账\n\n已核对发布范围。\n')
    commit(repo)
    tip = sha(repo)
    payload(mdf(python_exe, 'consolidate', '--repo', str(repo), '--release-date', '2026-11-20'))
    frozen = reviewed_gap(repo, parent, tip, data)
    ref, = frozen['material_refs']
    live = record_path(repo, data['branch'])
    save(live, dict(identity=dict(read(live)['identity'], instance='other'), input_proofs=[]))
    assert reviewed_gap(repo, parent, tip, data, frozen=frozen) == frozen
    receipt = directory(repo, data) / 'receipts' / (ref['sha256'] + '.json')
    backup = receipt.rename(tmp_path / 'receipt')
    with pytest.raises(MDFError):
        reviewed_gap(repo, parent, tip, data, frozen=frozen)
    backup.rename(receipt)
    assert reviewed_gap(repo, parent, tip, data, frozen=frozen) == frozen


def test_multi_bug_seal_missing_first_parent_blocks_later_index(python_exe, tmp_path):
    from mdf_test_support import BUG_NAME, write_release_objectives
    from support_delivery import local_repo
    from mdf_core.execution.verify_run import run_verify_command
    origin = local_repo(tmp_path)
    git(origin, 'tag', 'v1.2.0', 'master')
    repo = Path(payload(mdf(python_exe, 'start', '--repo', str(origin), '--kind', 'release', '--version', '1.3.0',
                            '--objectives-file', str(write_release_objectives(tmp_path))))['worktree'])
    bug = repo / 'docs/bugs' / BUG_NAME
    bug.write_text(bug.read_text().replace('status: open', 'status: fixed'))
    (bug.parent / 'bug-EF56-timeout.md').write_text(bug.read_text().replace('bug-CD34', 'bug-EF56'))
    (repo / 'src/timeout.py').write_text('TIMEOUT = 2\n')
    commit(repo)
    fix = sha(repo)
    ledger, data = locate(repo)
    root = directory(repo, data)
    record_file = ledger / 'bug-close.md'
    for i, name in enumerate(('bug-CD34', 'bug-EF56', 'bug-CD34')):
        with record_file.open('a') as stream:
            stream.write(f'# {name} 第 {i+1} 次核验\n\n核对超时上限。\n')
        test = run_verify_command(repo, f"'{python_exe}' -B -c 'from src.timeout import TIMEOUT; assert TIMEOUT == 2'", entry='quick')
        save(tmp_path / 'test', dict(test, id=name, case='timeout', passed=True))
        save(tmp_path / 'review', dict(id=name, reviewed_head=sha(repo), fix_commits=[fix], review_paths=['src/timeout.py'],
                                       decision='pass', evidence='src/timeout.py:1'))
        args = ['bug', 'close', name, '--fixed-in', '1.3.0'] if i < 2 else ['delivery', 'seal-materials', '--prepare-closed', name]
        payload(mdf(python_exe, *args, '--repo', str(repo), '--delivery-record', str(record_file),
                    '--reproduction', str(tmp_path / 'test'), '--review', str(tmp_path / 'review')))
        if i == 1:
            commit(repo)
            first = sha(repo)
    commit(repo)
    folder = root / 'pending' / fix
    backup = folder.rename(tmp_path / 'saved')
    args = ('delivery', 'seal-materials', '--repo', str(repo))
    failed = mdf(python_exe, *args)
    from support_github_flow import error_of
    assert failed.returncode and error_of(failed)['details']['commit'] == first and not (root / 'index.json').exists()
    backup.rename(folder)
    refs = payload(mdf(python_exe, *args))['result']['sealed']
    assert [r['head'] for r in refs] == [first, sha(repo)]
    assert len(read(root / 'records' / (refs[0]['sha256'] + '.json'))['payload']) == 2
    assert not payload(mdf(python_exe, *args))['result']['sealed']


@pytest.mark.parametrize('source', ['wrong_round', 'wrong_path', 'valid'])
def test_fact_structure_links_exact_finding(python_exe, tmp_path, source):
    from mdf_core.workspace import clear_commits
    exe = python_exe
    repo, _, _ = reviewed(exe, tmp_path)
    name = 'docs/context/adr/check-input.md'
    target = 'docs/system/architecture/current.md'
    constraint = '处理数据前必须校验所有输入。'
    link = '[架构](../../system/architecture/current.md)'
    adr = repo / name
    adr.parent.mkdir(parents=True, exist_ok=True)
    adr.write_text('---\nid: adr-check-input\ntype: adr\nstatus: accepted\n---\n\n# 校验\n\n保留原决策。\n\n' + constraint + '\n')
    commit(repo)
    base = sha(repo)
    with (repo / 'docs/README.md').open('a') as stream:
        stream.write('\n- [架构](system/architecture/current.md)\n')
    commit(repo)
    args = ('fact-audit', '--repo', str(repo), '--scope', 'branch', '--base', base, '--force', '--delivery-materials')
    check = ('fact-audit-report-check', '--repo', str(repo), '--delivery-materials', '--context-file', str(tmp_path / 'ctx'),
             '--report-file', str(tmp_path / 'report'))

    def audit(decision):
        ctx = payload(mdf(exe, *args))['result']
        save(tmp_path / 'ctx', ctx)
        report = {k: ctx[k] for k in ('schema_version', 'mode', 'operation', 'against', 'worktree_sha256', 'rules_sha256',
                                      'context_sha256', 'paths', 'implementation_paths', 'document_paths', 'related_documents')}
        report.update(decision=decision, incomplete=[], warnings=[
            dict(index=i, disposition='accepted', evidence='核对入口') for i in range(len(ctx['audit']['warnings']))], findings=[])
        if decision == 'changes_requested':
            report['findings'] = [dict(id='f1', priority=2, line=9, path='docs/README.md' if source == 'wrong_path' else name,
                                       trigger='结构复核', impact='当前约束缺失', evidence=constraint)]
        save(tmp_path / 'report', report)

    audit('changes_requested')
    payload(mdf(exe, *check))
    series = directory(repo, locate(repo)[1]) / 'fact' / (base + '.json')
    key = read(series)['rounds'][0]['sha256']
    adr.write_text(adr.read_text().replace(constraint, link))
    with (repo / target).open('a') as stream:
        stream.write('\n' + constraint + '\n')
    commit(repo)
    audit('pass')
    save(tmp_path / 'basis', dict(path=name, role='structure', source='f1', evidence='迁移原约束', constraint=constraint,
                                  link=link, target=target, round_sha256='0' * 64 if source == 'wrong_round' else key))
    clear = clear_commits.load(repo, 'fact_audit')
    result = mdf(exe, *check, '--material-basis', str(tmp_path / 'basis'))
    if source == 'valid':
        assert payload(result)['result']['valid']
    else:
        assert result.returncode and clear_commits.load(repo, 'fact_audit') == clear
