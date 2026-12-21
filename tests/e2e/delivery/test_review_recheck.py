"""Verify Recheck 父链、交付材料与合流空 next 衔接。"""
import json
from support_review import adjudicate, new_id
from pathlib import Path

from mdf_core.lifecycle import consolidation, target_integration
from mdf_core.lifecycle.delivery_state import read_json
from mdf_core.reviewing.history import pointer_file
from mdf_core.workspace.gitutil import git_common_dir
from mdf_test_support import git, mdf, payload
from support_delivery import commit, write_change
from support_github_flow import error_of
from support_review import shard
from test_incremental_plan import started


def read(path):
    return json.loads(Path(path).read_text())


def save(path, value):
    Path(path).write_text(json.dumps(value))


def sha(repo):
    return git(repo, 'rev-parse', 'HEAD').stdout.strip()


def packet(exe, repo, root, *opts):
    return mdf(exe, 'review-packet', '--repo', str(repo), '--output-dir', str(root), *opts)


def answer(packet_row):
    row = shard(packet_row['slot'], packet_row['rules_sha256'], assigned=packet_row['assigned_previous_findings'])
    row['packet_sha256'] = packet_row['packet_sha256']
    return row


def boundary(packet_row):
    checks = [dict(boundary_id=key, result='ok', evidence='src/own.py:1') for key in packet_row['expected_boundary_ids']]
    return dict(packet_sha256=packet_row['packet_sha256'], id='boundary', rules_sha256=packet_row['rules_sha256'],
                checks=checks, executed=True, independence_degraded=False, findings=[], previous_findings=[], incomplete=[])


def finish(exe, repo, run, *, finding=False):
    run = Path(run)
    for file in run.glob('shard-*.json'):
        row = answer(read(file))
        if finding and row['slot_id'] == 'r1' and row['paths']:
            row['findings'] = [dict(id=new_id(read(file)), priority=2, path=row['paths'][0],
                                    line=1, trigger='输入', impact='错误', evidence=row['paths'][0] + ':1')]
        save(run / 'reports' / (row['slot_id'] + '.json'), row)
    staged = payload(packet(exe, repo, run, '--stage', 'boundary'))['result']
    if staged['boundary_required']:
        page = read(run / 'boundary-packet.json')
        if 'pages' in page:
            for i in range(1, page['total_pages'] + 1):
                item = read(run / f'boundary-{i}.json')
                previous = [dict(id=f['id'], state='resolved', evidence='src/own.py:1')
                            for f in item['assigned_previous_findings']]
                save(run / f'reports/boundary-{i}.json', dict(boundary(item), page_index=i, previous_findings=previous))
        else:
            save(run / 'reports/boundary.json', boundary(page))
    if finding:
        adjudicate(exe, repo, run)


def record(exe, repo, run):
    left = read(Path(run) / 'plan.json')['left']
    return mdf(exe, 'review-record', '--repo', str(repo), '--against', left, '--head', sha(repo), '--run-dir', str(run))


def reviewed(exe, tmp_path):
    _, repo, ledger = started(exe, tmp_path)
    (repo / 'src/own.py').write_text('own\n')
    commit(repo)
    full = (tmp_path / 'full').resolve()
    payload(packet(exe, repo, full))
    finish(exe, repo, full)
    assert payload(record(exe, repo, full))['result']['recorded']
    return repo, ledger, full


def pointer(repo, ledger):
    return read(pointer_file(repo, read(ledger / 'delivery.json')))


def recheck(exe, repo, left, parent_last):
    root = Path(parent_last) / 'next'
    payload(packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left))
    finish(exe, repo, root)
    accepted = payload(packet(exe, repo, root, '--stage', 'recheck'))['result']
    assert accepted['valid']
    return root, accepted


def prepare_materials(exe, repo, ledger):
    write_change(repo, 'feature/service-health', 'service-health')
    change = ledger / 'CHANGE.md'
    change.write_text(change.read_text().replace('proposals: []', 'proposals: [prp-0001]')
                      .replace('change_kind: fix', 'change_kind: feature'))
    (ledger / 'verification-report.md').write_text('# Verification Report\n\nscope: branch\n')
    (ledger / 'delivery-summary.md').write_text('# summary\n')
    (ledger / 'fact-audit.md').write_text('# 事实\n\n已核对。\n')
    text = (ledger / 'objectives.md').read_text().replace('- [ ]', '- [x]').replace('- [x] consolidate', '- [ ] consolidate')
    (ledger / 'objectives.md').write_text(text)
    payload(mdf(exe, 'verify', '--scope', 'branch', '--repo', str(repo)))
    commit(repo, 'docs: delivery materials before consolidate')


def fact_branch(exe, repo, ledger):
    audited = mdf(exe, 'fact-audit', '--repo', str(repo), '--scope', 'branch')
    assert audited.returncode == 0, audited.stderr
    (ledger / 'fact-audit.md').write_text('# 事实\n\nbranch quick 已核对。\n')
    text = (ledger / 'objectives.md').read_text()
    if '- [ ] fact audit' in text:
        (ledger / 'objectives.md').write_text(text.replace('- [ ] fact audit', '- [x] fact audit'))
    commit(repo, 'docs: fact audit')
    return audited


def integrate(exe, repo, tmp_path):
    plan = payload(mdf(exe, 'incremental-integration', '--repo', str(repo)))['plan']
    path = tmp_path / 'review.json'
    save(path, plan['review'])
    return plan, ('--single-incremental', '--against', plan['base'], '--paths-file', str(path))


def hub_round(exe, repo, run, tmp, monkeypatch):
    from support_hub import hub, ids, invoke, report
    from test_review_integration import respond
    saved = read(run / 'plan.json')
    path = tmp / 'dispatch.json'
    save(path, dict(delivery_slug='service-health', round=saved['head'], instructions='只读', run_dir=str(run),
                    single_incremental=True, **{k: saved[k] for k in ('left', 'head', 'snapshot_digest', 'plan_sha256')}))
    slots = saved['plan']['slots']
    for i, slot in enumerate(slots, 1):
        task = hub(repo, 'dispatch', '--kind', 'code-review', '--slot', f'reviewer-{i}', '--external', 'all',
                   '--payload-file', path)['task']
        body = hub(repo, 'claim', '--worker-id', 'one', '--role', 'reviewer', '--isolated')['shared']['payload']['packet']
        row = answer(body)
        payload(report(repo, dict(task, worker_id='one'), monkeypatch, body=json.dumps(row)))
        save(run / 'reports' / (slot['slot_id'] + '.json'), row)
        hub(repo, 'release', *ids(task))
    staged = payload(packet(exe, repo, run, '--stage', 'boundary'))['result']
    if not staged['boundary_required']:
        return
    task = hub(repo, 'dispatch', '--kind', 'code-review-boundary', '--slot', f'reviewer-{len(slots) + 1}',
               '--external', 'all', '--payload-file', path)['task']
    worker = 'one'
    if len(slots) == 1:
        assert not invoke(repo, 'claim', '--worker-id', worker, '--role', 'reviewer', '--isolated').stdout
        worker = 'two'
    body = hub(repo, 'claim', '--worker-id', worker, '--role', 'reviewer', '--isolated')['shared']['payload']['packet']
    row = respond(body)
    payload(report(repo, dict(task, worker_id=worker), monkeypatch, body=json.dumps(row)))
    save(run / 'reports' / 'boundary.json', row)
    hub(repo, 'release', *ids(task))


def test_recheck_materials_and_merge_handoff(python_exe, tmp_path, monkeypatch):
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    origin = tmp_path / 'repo'
    recorded = pointer(repo, ledger)
    left = sha(repo)
    (repo / 'src/own.py').write_text('own fixed\n')
    (repo / 'src/test_own.py').write_text('def test_own():\n    assert True\n')
    commit(repo, 'fix: verify recheck')
    root, accepted = recheck(exe, repo, left, recorded['last'])
    assert pointer(repo, ledger)['head'] == recorded['head']
    assert pointer(repo, ledger)['last'] == recorded['last']
    assert Path(accepted['root']) == root
    fact_branch(exe, repo, ledger)
    prepare_materials(exe, repo, ledger)
    consolidated = payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    receipt = read_json(consolidation.record_path(repo, 'feature/service-health'))
    assert receipt['proofs'] and receipt['identity']['branch'] == 'feature/service-health'
    from mdf_core.lifecycle.delivery_state import digest
    proof = git_common_dir(repo) / 'mdf/consolidate-proofs' / digest(receipt['identity'])
    assert any(proof.glob('*.json'))
    git(origin, 'checkout', '-q', 'develop')
    (origin / 'AGENTS.md').write_text((origin / 'AGENTS.md').read_text() + '\n# auth note\n')
    commit(origin, 'docs: authorize note')
    git(origin, 'checkout', '-q', 'master')
    plan, opts = integrate(exe, repo, tmp_path)
    assert plan['base'] == consolidated['head']
    assert plan['review']['action'] == 'focused' and plan['review']['paths'] == []
    assert 'rules_or_contract_changed' in plan['review']['reasons']
    blocked = packet(exe, repo, full / 'next', *opts)
    assert blocked.returncode and error_of(blocked)['error'] == 'invalid_review_report'
    assert error_of(blocked)['message'] == '必须从上一轮末次已验目录继续'
    assert error_of(blocked)['details']['reason'] == 'parent_dir'
    run = root / 'next'
    payload(packet(exe, repo, run, *opts))
    saved = read(run / 'plan.json')
    assert saved['left'] == plan['base'] and saved['parent']['last'] == str(root)
    hub_round(exe, repo, run, tmp_path, monkeypatch)
    verified = payload(packet(exe, repo, run, '--stage', 'verify'))['result']
    assert verified['valid'] and verified['base'] == plan['base']
    state = read(target_integration.state_path(repo, 'feature/service-health'))
    assert state['review_bound'] and state['review_snapshot']['review_rechecks']
    assert state['review_binding']['snapshot_sha256'] == state['snapshot_sha256']
    payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))
    done = mdf(exe, 'incremental-integration', '--repo', str(repo), '--complete',
               '--reviewed-head', sha(repo), '--summary', '合流机械验收')
    if done.returncode:
        err = error_of(done)
        raise AssertionError('纯规则 --complete 未通过: ' + json.dumps(err, ensure_ascii=False))
    assert payload(done)['completed']
    git(origin, 'checkout', '-q', 'develop')
    (origin / 'AGENTS.md').write_text((origin / 'AGENTS.md').read_text() + '\n# second note\n')
    commit(origin, 'docs: authorize again')
    git(origin, 'checkout', '-q', 'master')
    nxt_plan, nxt_opts = integrate(exe, repo, tmp_path)
    nxt = run / 'next'
    payload(packet(exe, repo, nxt, *nxt_opts))
    assert read(nxt / 'plan.json')['parent']['last'] == str(run)
    finish(exe, repo, nxt)
    assert payload(packet(exe, repo, nxt, '--stage', 'verify'))['result']['valid']
    assert nxt_plan['base']


def test_markdown_and_prp_without_recheck(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    origin = tmp_path / 'repo'
    prepare_materials(exe, repo, ledger)
    payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    git(origin, 'checkout', '-q', 'develop')
    (origin / 'AGENTS.md').write_text((origin / 'AGENTS.md').read_text() + '\n# auth note\n')
    commit(origin, 'docs: authorize note')
    git(origin, 'checkout', '-q', 'master')
    plan, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    payload(packet(exe, repo, run, *opts))
    finish(exe, repo, run)
    assert payload(packet(exe, repo, run, '--stage', 'verify'))['result']['valid']
    assert plan['base'] == sha(repo) or plan['review']['diff_range'].startswith(plan['base'])


def test_ordinary_increment_after_recheck_keeps_full_range(python_exe, tmp_path):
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
    saved = read(nxt / 'plan.json')
    assert saved['left'] == recorded['head']
    assert saved['parent']['last'] == str(root)
    assert saved['plan']['round_number'] == read(root / 'plan.json')['plan']['round_number'] + 1
    finish(exe, repo, nxt)
    assert payload(record(exe, repo, nxt))['result']['recorded']
    fresh = pointer(repo, ledger)
    assert fresh['root'] == str(nxt) and fresh['head'] == sha(repo)
    from mdf_core.lifecycle.delivery_state import digest
    ident = digest(dict(branch=recorded['branch'], instance=recorded['instance'], start=recorded['start']))
    archived = read(git_common_dir(repo) / 'mdf/review-rechecks' / ident / (digest(recorded) + '.json'))
    assert archived['archived'] and archived['links']
