"""材料归属使用真实交付、审阅命令、提交树与原始回执。"""
from pathlib import Path

import pytest

from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from test_review_recheck import finish, packet, read, reviewed, save, sha


def fact_approval(exe, repo, tmp, base, path, role):
    audit = payload(mdf(exe, 'fact-audit', '--scope', 'branch', '--base', base, '--force', '--delivery-materials', '--repo', str(repo)))
    ctx = audit['result']
    assert audit['semantic_review'] and path in ctx['paths']
    report = {k: ctx[k] for k in ('schema_version', 'mode', 'operation', 'against', 'worktree_sha256', 'rules_sha256',
                                  'context_sha256', 'paths', 'implementation_paths', 'document_paths', 'related_documents')}
    report.update(decision='pass', findings=[], incomplete=[], warnings=[
        dict(index=i, disposition='accepted', evidence='核对入口与目标页一致') for i in range(len(ctx['audit']['warnings']))])
    save(tmp / 'ctx.json', ctx)
    save(tmp / 'report.json', report)
    save(tmp / 'basis.json', dict(path=path, role=role, source='用户入口职责', evidence='指向当前指南'))
    args = ['fact-audit-report-check', '--repo', str(repo), '--context-file', str(tmp / 'ctx.json'),
            '--report-file', str(tmp / 'report.json'), '--delivery-materials', '--material-basis', str(tmp / 'basis.json')]
    receipt = payload(mdf(exe, *args))
    assert receipt['result']['valid'] and payload(mdf(exe, *args)) == receipt


@pytest.mark.parametrize('authorized', [False, True])
def test_fact_entry_requires_real_checked_round(python_exe, tmp_path, authorized):
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    left = sha(repo)
    with (repo / 'README.md').open('a') as stream:
        stream.write('\n[文档](docs/README.md)\n')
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
