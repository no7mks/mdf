"""Issue 215：连续两次合回时，已验上游 merge 不得再被当成纯材料区间。"""
import json

from mdf_core.lifecycle import catchup, consolidation, target_integration
from mdf_core.lifecycle.delivery_state import locate
from mdf_core.reviewing.materials import proof_path
from mdf_test_support import git, mdf, payload
from support_delivery import commit, write_change
from support_github_flow import error_of
from test_review_integration import complete, finish_pages
from test_review_recheck import fact_branch, integrate, packet, read, reviewed, sha
from .test_review_skip import ready

BRANCH = 'feature/service-health'
API = 'docs/system/interfaces/api.md'


def prepare_delivery(exe, tmp_path):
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
    payload(mdf(exe, 'catch-up', '--repo', str(repo)))
    done = mdf(exe, 'catch-up', '--repo', str(repo), '--complete', '--reviewed-head', sha(repo),
               '--summary', '同步验收')
    assert done.returncode == 0 and payload(done)['completed']
    assert read(catchup.state_path(repo, BRANCH))['review_snapshot']['material_proofs'] == []
    payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    return repo, ledger, full, tmp_path / 'repo'


def merge_target(origin, name, *, code=False):
    git(origin, 'checkout', '-q', 'develop')
    git(origin, 'checkout', '-q', '-b', name)
    if code:
        (origin / 'src/peer.py').write_text(name + '\n')
    else:
        page = origin / API
        page.write_text(page.read_text().rstrip() + f'\n\n{name}\n')
    commit(origin, 'test: ' + name)
    git(origin, 'checkout', '-q', 'develop')
    git(origin, 'merge', '--no-ff', '--no-edit', name)
    head = sha(origin)
    git(origin, 'checkout', '-q', 'master')
    return head


def finish_unbound(exe, repo, *, code=False):
    if code:
        audited = mdf(exe, 'fact-audit', '--repo', str(repo), '--scope', 'paths',
                      '--implementation-path', 'src/peer.py')
    else:
        audited = mdf(exe, 'fact-audit', '--repo', str(repo), '--scope', 'paths', '--document-path', API)
    assert audited.returncode == 0, audited.stderr
    payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))
    done = complete(exe, repo)
    assert done.returncode == 0 and payload(done)['completed']
    state = read(target_integration.state_path(repo, BRANCH))
    assert not state.get('review_bound') and not state.get('review_binding')
    return state


def finish_bound(exe, repo, tmp_path, run):
    payload(packet(exe, repo, run, *integrate(exe, repo, tmp_path)[1]))
    finish_pages(exe, repo, run)
    assert payload(packet(exe, repo, run, '--stage', 'verify'))['result']['valid']
    payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))
    done = complete(exe, repo)
    assert done.returncode == 0 and payload(done)['completed']
    state = read(target_integration.state_path(repo, BRANCH))
    assert state['review_bound'] and state['review_binding']['run_dir'] == str(run)
    return state


def open_second(exe, repo, origin, name, *, code=False):
    merge_target(origin, name, code=code)
    result = mdf(exe, 'incremental-integration', '--repo', str(repo))
    return result


def test_unbound_skip_second_merge_continues_from_accepted_head(python_exe, tmp_path):
    exe = python_exe
    repo, _, _, origin = prepare_delivery(exe, tmp_path)
    review = sha(repo)
    merge_target(origin, 'side-u1')
    first = payload(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert first['plan']['review']['action'] == 'skip'
    accepted = finish_unbound(exe, repo)
    boundary = accepted['accepted_head']
    second = open_second(exe, repo, origin, 'side-u2')
    assert second.returncode == 0, second.stderr
    body = payload(second)
    pending = read(target_integration.state_path(repo, BRANCH))
    assert body['plan']['base'] == pending['base'] == boundary
    assert pending['previous_review'] is None and pending['unbound_head'] == boundary
    assert git(repo, 'merge-base', '--is-ancestor', review, boundary).returncode == 0
    assert git(repo, 'rev-list', '--min-parents=2', boundary, '^' + review).stdout.strip()
    assert git(repo, 'rev-list', '--min-parents=2', sha(repo), '^' + boundary).stdout.strip()


def test_unbound_human_second_merge_continues_from_accepted_head(python_exe, tmp_path):
    exe = python_exe
    repo, _, _, origin = prepare_delivery(exe, tmp_path)
    merge_target(origin, 'side-u1', code=True)
    first = payload(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert first['plan']['review']['action'] == 'focused'
    accepted = finish_unbound(exe, repo, code=True)
    second = open_second(exe, repo, origin, 'side-u2', code=True)
    assert second.returncode == 0, second.stderr
    pending = read(target_integration.state_path(repo, BRANCH))
    assert payload(second)['plan']['base'] == pending['unbound_head'] == accepted['accepted_head']
    assert pending['previous_review'] is None and pending['review_snapshot']['base'] == accepted['accepted_head']


def test_bound_second_merge_keeps_previous_review(python_exe, tmp_path):
    exe = python_exe
    repo, _, full, origin = prepare_delivery(exe, tmp_path)
    merge_target(origin, 'side-u1', code=True)
    run = full / 'next'
    accepted = finish_bound(exe, repo, tmp_path, run)
    second = open_second(exe, repo, origin, 'side-u2', code=True)
    assert second.returncode == 0, second.stderr
    pending = read(target_integration.state_path(repo, BRANCH))
    assert payload(second)['plan']['base'] == accepted['accepted_head']
    assert pending['previous_review']['run_dir'] == str(run)
    assert 'unbound_head' not in pending
    payload(packet(exe, repo, run / 'next', *integrate(exe, repo, tmp_path)[1]))
    assert read(run / 'next' / 'plan.json')['parent']['verification']['checked_head']


def test_missing_unbound_boundary_still_rejects_historical_merge(python_exe, tmp_path):
    exe = python_exe
    repo, _, _, origin = prepare_delivery(exe, tmp_path)
    merge_target(origin, 'side-u1')
    payload(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    accepted = finish_unbound(exe, repo)
    path = target_integration.state_path(repo, BRANCH)
    merge_target(origin, 'side-u2')
    opened = mdf(exe, 'incremental-integration', '--repo', str(repo))
    assert opened.returncode == 0, opened.stderr
    pending = read(path)
    assert pending['unbound_head'] == accepted['accepted_head']
    path.write_text(json.dumps({k: v for k, v in pending.items() if k != 'unbound_head'}))
    failed = error_of(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert failed['error'] == 'invalid_review_report' and failed['details']['reason'] == 'merge'
    assert failed['details']['head'] == accepted['accepted_head']
    assert git(repo, 'merge-base', '--is-ancestor', failed['details']['left'], accepted['accepted_head']).returncode == 0
    assert git(repo, 'merge-base', '--is-ancestor', failed['details']['commit'], accepted['accepted_head']).returncode == 0
    assert failed['message'] == '材料区间不能包含 merge'


def test_missing_or_forged_bound_evidence_still_rejected(python_exe, tmp_path):
    exe = python_exe
    repo, _, full, origin = prepare_delivery(exe, tmp_path)
    merge_target(origin, 'side-u1', code=True)
    run = full / 'next'
    finish_bound(exe, repo, tmp_path, run)
    verification = run / 'verification.json'
    original = verification.read_bytes()
    verification.unlink()
    merge_target(origin, 'side-u2', code=True)
    missing = error_of(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert missing['error'] in {'invalid_review_report', 'invalid_delivery'}
    verification.write_bytes(original)
    body = json.loads(original)
    verification.write_text(json.dumps(dict(body, checked_head='0' * 40)))
    forged = error_of(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert forged['error'] in {'invalid_review_report', 'invalid_delivery'}
    verification.write_bytes(original)
    receipt = read(consolidation.record_path(repo, BRANCH))
    _, data = locate(repo)
    proof = proof_path(repo, data, receipt['proofs'][0]['head'])
    saved = proof.read_bytes()
    proof.unlink()
    missing_proof = error_of(mdf(exe, 'incremental-integration', '--repo', str(repo)))
    assert missing_proof['details']['reason'] == 'missing_proof'
    proof.write_bytes(saved)
    assert payload(mdf(exe, 'incremental-integration', '--repo', str(repo)))['plan']['base']
