"""Issue 212：catch-up 冻结后的 consolidate 证明须能交给 incremental-integration。"""
import json

from mdf_core.lifecycle import catchup, consolidation, target_integration
from mdf_core.lifecycle.delivery_state import locate
from mdf_core.reviewing.materials import proof_path
from mdf_test_support import git, mdf, payload
from support_delivery import commit, write_change
from support_github_flow import error_of
from support_release_flow import analyze_history
from test_review_integration import incoming
from test_review_recheck import fact_branch, finish, packet, read, reviewed, sha
from .test_review_skip import freeze_sync, ready


BRANCH = 'feature/service-health'


def catchup_ready(exe, tmp_path, *, incoming_change=False):
    repo, ledger, full = reviewed(exe, tmp_path)
    fact_branch(exe, repo, ledger)
    write_change(repo, BRANCH, 'service-health')
    change = ledger / 'CHANGE.md'
    change.write_text(change.read_text().replace('proposals: []', 'proposals: [prp-0001]')
                      .replace('change_kind: fix', 'change_kind: feature'))
    (ledger / 'verification-report.md').write_text('# Verification Report\n\nscope: branch\n')
    (ledger / 'delivery-summary.md').write_text('# summary\n')
    payload(mdf(exe, 'verify', '--scope', 'branch', '--repo', str(repo)))
    ready(repo, ledger)
    if incoming_change:
        remote = tmp_path / 'origin.git'
        git(repo, 'clone', '--bare', str(repo), str(remote))
        git(repo, 'remote', 'add', 'origin', str(remote))
        peer = tmp_path / 'peer'
        git(repo, 'clone', str(remote), str(peer))
        incoming(peer, 1, 0, suffix='cu')
        git(peer, 'push', 'origin', 'HEAD')
        plan, opts = freeze_sync(exe, repo, tmp_path)
        run = full / 'next'
        payload(packet(exe, repo, run, *opts))
        finish(exe, repo, run)
        assert payload(packet(exe, repo, run, '--stage', 'verify'))['result']['valid']
    else:
        payload(mdf(exe, 'catch-up', '--repo', str(repo)))
    done = mdf(exe, 'catch-up', '--repo', str(repo), '--complete', '--reviewed-head', sha(repo),
               '--summary', '同步验收')
    assert done.returncode == 0 and payload(done)['completed']
    state = read(catchup.state_path(repo, BRANCH))
    assert state['review_snapshot']['material_proofs'] == []
    assert bool(state.get('review_bound')) is incoming_change
    return repo, ledger, full


def hide_strict_break(repo):
    exclude = type(repo)(git(repo, 'rev-parse', '--path-format=absolute', '--git-path', 'info/exclude').stdout.strip())
    exclude.parent.mkdir(exist_ok=True)
    exclude.write_text((exclude.read_text() if exclude.exists() else '') + '\n/docs/historical.md\n')
    (repo / 'docs/historical.md').write_text('# 历史资料\n\n[旧说明](missing-history.md)\n')


def test_skip_catchup_then_consolidate_keeps_incremental_open(python_exe, tmp_path):
    repo, _, _ = catchup_ready(python_exe, tmp_path)
    consolidated = payload(mdf(python_exe, 'consolidate', '--repo', str(repo)))
    done = payload(mdf(python_exe, 'incremental-integration', '--repo', str(repo)))
    assert done['completed'] and done['head'] == consolidated['head']
    again = payload(mdf(python_exe, 'incremental-integration', '--repo', str(repo)))
    assert again['completed'] and again['head'] == consolidated['head']
    assert 'status: implemented' in (repo / 'docs/proposals/prp-0001-service-health.md').read_text()


def test_bound_catchup_accepts_later_consolidate_proof(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = catchup_ready(exe, tmp_path, incoming_change=True)
    frozen = list(read(catchup.state_path(repo, BRANCH))['review_snapshot']['material_proofs'])
    consolidated = payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    receipt = read(consolidation.record_path(repo, BRANCH))
    _, data = locate(repo)
    proof = proof_path(repo, data, consolidated['head'])
    assert frozen == [] and receipt['proofs'][0]['head'] == consolidated['head'] and proof.is_file()
    original = proof.read_text()
    proof.unlink()
    missing = error_of(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert missing['details']['reason'] == 'missing_proof' and missing['details']['commit'] == consolidated['head']
    proof.write_text(original)
    body = json.loads(original)
    proof.write_text(json.dumps(dict(body, expected_tree='0' * 40)))
    digest = error_of(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert digest['details']['reason'] == 'proof_digest'
    proof.write_text(original)
    plan = payload(mdf(exe, 'incremental-integration-plan', '--repo', str(repo)))['result']
    assert plan['review']['action'] == 'skip' and plan['incoming_commits'] == []
    done = payload(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert done['completed'] and done['head'] == consolidated['head']
    snap = read(target_integration.state_path(repo, BRANCH))['review_snapshot']
    assert snap['material_proofs'] == receipt['proofs']
    assert read(catchup.state_path(repo, BRANCH))['review_snapshot']['material_proofs'] == frozen
    again = payload(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert again['completed'] and sha(repo) == consolidated['head']
    (repo / 'src/own.py').write_text('foreign\n')
    commit(repo, 'feat: 夹带业务变更')
    pending = payload(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert not pending['completed'] and pending['plan']['review']['action'] == 'focused'
    assert 'src/own.py' in pending['plan']['review']['paths']
    assert ledger.exists()


def test_retry_consolidate_after_squash_accepts_new_proof(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, _ = catchup_ready(exe, tmp_path, incoming_change=True)
    hide_strict_break(repo)
    failed = mdf(exe, 'consolidate', '--repo', str(repo))
    assert failed.returncode and read(consolidation.record_path(repo, BRANCH))['pending']
    prp = repo / 'docs/proposals/prp-0001-service-health.md'
    assert 'status: implemented' in prp.read_text()
    prp.write_text(prp.read_text().replace('status: implemented', 'status: ready', 1))
    (repo / 'docs/historical.md').unlink()
    commit(repo, 'docs: 撤回失败转换并修复引用')
    analyze_history(repo)
    if not read(catchup.state_path(repo, BRANCH)).get('completed_head'):
        payload(mdf(exe, 'catch-up', '--repo', str(repo)))
        payload(mdf(exe, 'catch-up', '--repo', str(repo), '--complete', '--reviewed-head', sha(repo),
                    '--summary', '同步验收'))
    consolidated = payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    frozen = read(catchup.state_path(repo, BRANCH))['review_snapshot']['material_proofs']
    assert frozen == [] and consolidated['strict']['findings'] == []
    done = payload(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert done['completed'] and done['head'] == consolidated['head']
    assert read(consolidation.record_path(repo, BRANCH))['proofs'][0]['head'] == consolidated['head']
    assert ledger.exists()
