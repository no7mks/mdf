"""Issue 205：已验空增量回放时排除自身，并按真实历史绑定选取前驱。"""
from pathlib import Path

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle import catchup, target_integration
from mdf_core.lifecycle.delivery_state import locate
from mdf_core.reviewing.history import predecessor
from mdf_core.reviewing.rechecks import check_frozen_parent
from mdf_test_support import git, mdf, payload
from support_delivery import commit, local_repo
from support_review import local_request, submit_verdict
from test_review_integration import complete, verify
from test_review_packets import answer, boundary, read, save
from test_review_recheck import record
from .test_review_skip import shards


def evidence(root, state):
    root = Path(root)
    files = [p for p in root.iterdir() if p.is_file() and not p.is_symlink()]
    files.extend(p for p in (root / 'reports').rglob('*') if p.is_file() and not p.is_symlink())
    files.append(Path(state))
    return {p: p.read_bytes() for p in files}


def tick_until(path, stop):
    before, after = path.read_text().split(f'- [ ] {stop}', 1)
    path.write_text(before.replace('- [ ]', '- [x]') + f'- [ ] {stop}' + after)


def start_adhoc(exe, tmp):
    repo = local_repo(tmp)
    git(repo, 'checkout', 'develop')
    started = payload(mdf(exe, 'start', '--repo', str(repo), '--kind', 'adhoc',
                          '--name', 'empty-replay', '--work', '复现已验空增量回放'))
    work = Path(started['worktree'])
    return repo, work, work / 'changes/unreleased/empty-replay'


def full_review(exe, work, tmp):
    (work / 'src/own.py').write_text('value = 1\n')
    commit(work)
    full = tmp / 'full'
    payload(mdf(exe, 'review-packet', '--repo', str(work), '--output-dir', str(full)))
    row = answer(read(full / 'shard-r1.json'))
    findings = [dict(id=f'r1-r1-f{i}', priority=2, path='src/own.py', line=1,
                     trigger='输入', impact='局部重复', evidence='src/own.py:1 ' + 'x' * 70000) for i in (1, 2)]
    save(full / 'reports/r1.json', dict(row, findings=findings))
    payload(mdf(exe, 'review-packet', '--repo', str(work), '--output-dir', str(full), '--stage', 'boundary'))
    decisions = local_request(full)
    decisions['adjudications'][0].update(decision='rejected', disposition='disproved', impact_priority=None,
                                        reason='调用端限制输入')
    assert payload(submit_verdict(exe, work, full, decisions))['result']['decision'] == 'pass'
    assert payload(record(exe, work, full))['result']['recorded']
    return full, findings


def prepare_catchup(exe, work, ledger):
    (ledger / 'CHANGE.md').write_text(
        '---\nchange_kind: adhoc\nsource_branch: adhoc/empty-replay\n'
        'proposals: []\nfixed: []\nclosed: []\ndeferred: []\nadrs: []\n'
        'release_notes: none\nbreaking: false\nevidence:\n'
        '  tests: []\n  commands: ["true"]\n  artifacts: []\n---\n\n'
        '# Change\n\n## 结果\n\n已更新。\n\n## 已更新的当前文档\n\n- README.md\n\n## 已知偏差\n\n无。\n')
    (ledger / 'delivery-summary.md').write_text('# summary\n')
    (ledger / 'fact-audit.md').write_text('# 事实\n\n已核对。\n')
    tick_until(ledger / 'objectives.md', 'catch-up')
    payload(mdf(exe, 'verify', 'smart', '--repo', str(work), '--module', 'default'))
    assert mdf(exe, 'fact-audit', '--repo', str(work), '--scope', 'branch').returncode == 0
    commit(work, 'docs: materials before catch-up')


def bind_round(exe, work, root, findings, tmp, *, empty=False):
    plan = payload(mdf(exe, 'catch-up', '--repo', str(work)))['plan']
    if empty:
        assert plan['base'] == plan['head'] and plan['review']['action'] == 'skip'
    path = tmp / f'{root.name}-review.json'
    save(path, plan['review'])
    opts = ('--single-incremental', '--against', plan['base'], '--paths-file', str(path))
    shards(exe, work, root, *opts)
    save(root / 'reports/r1.json', answer(read(root / 'shard-r1.json')))
    staged = payload(mdf(exe, 'review-packet', '--repo', str(work), '--output-dir', str(root), '--stage', 'boundary'))['result']
    assert staged['boundary_required']
    known = {item['id']: item for item in findings}
    packet = read(root / 'boundary-packet.json')
    pages = ([(i, read(root / f'boundary-{i}.json')) for i in range(1, packet['total_pages'] + 1)]
             if 'pages' in packet else [(None, packet)])
    for index, page in pages:
        previous, carried = [], []
        for old in page['assigned_previous_findings']:
            item = known[old['id']]
            status = 'not_applicable' if item['id'].endswith('f1') else 'deferred'
            previous.append(dict(id=item['id'], state=status, evidence='src/own.py:1 调用端限制输入，仍有局部重复'))
            if status == 'deferred':
                carried.append(item)
        row = dict(boundary(page), findings=carried, previous_findings=previous)
        if index is not None:
            row['page_index'] = index
            save(root / f'reports/boundary-{index}.json', row)
        else:
            save(root / 'reports/boundary.json', row)
    verdict = local_request(root)
    verdict['closures'] = []
    assert payload(submit_verdict(exe, work, root, verdict))['result']['decision'] == 'pass'
    verified = payload(verify(exe, work, root))['result']
    if empty:
        assert verified['base'] == verified['checked_head'] == verified['review_head'] == plan['base']
    assert payload(complete(exe, work, 'catch-up'))['completed']
    return verified


def test_verified_empty_increment_replays_into_merge_packet(python_exe, tmp_path):
    exe = python_exe
    repo, work, ledger = start_adhoc(exe, tmp_path)
    full, findings = full_review(exe, work, tmp_path)
    prepare_catchup(exe, work, ledger)
    first = full / 'next'
    verified = bind_round(exe, work, first, findings, tmp_path, empty=True)
    data = locate(work)[1]
    snap = read(first / 'plan.json')['review_snapshot']
    assert predecessor(work, data, verified['base'])['root'] == str(first)
    parent = predecessor(work, data, verified['base'], current=snap)
    assert parent['root'] == str(full) and 'verification' not in parent
    check_frozen_parent(work, data, snap)
    kept = evidence(first, catchup.state_path(work, 'adhoc/empty-replay'))
    payload(mdf(exe, 'consolidate', '--repo', str(work)))
    git(repo, 'checkout', 'develop')
    (repo / 'src/upstream.py').write_text('up = 1\n')
    commit(repo, 'feat: 上游前进')
    pending = payload(mdf(exe, 'incremental-integration', '--repo', str(work)))
    assert pending['plan']['review']['action'] == 'focused'
    path = tmp_path / 'integrate.json'
    save(path, pending['plan']['review'])
    packet_root = first / 'next'
    payload(mdf(exe, 'review-packet', '--repo', str(work), '--output-dir', str(packet_root),
                '--single-incremental', '--against', pending['plan']['base'], '--paths-file', str(path)))
    saved = read(packet_root / 'plan.json')
    assert saved['parent']['root'] == str(first)
    assert saved['plan']['parent_plan_sha256'] == read(first / 'plan.json')['plan_sha256']
    assert evidence(first, catchup.state_path(work, 'adhoc/empty-replay')) == kept
    assert read(first / 'verification.json') == verified
    assert read(first / 'plan.json')['review_snapshot'] == snap
    assert read(target_integration.state_path(work, 'adhoc/empty-replay'))['review_snapshot']['base'] == pending['plan']['base']


def test_shared_endpoint_keeps_prior_round_and_blocks_broken_chain(python_exe, tmp_path):
    exe = python_exe
    _, work, ledger = start_adhoc(exe, tmp_path)
    full, findings = full_review(exe, work, tmp_path)
    prepare_catchup(exe, work, ledger)
    first = full / 'next'
    one = bind_round(exe, work, first, findings, tmp_path, empty=True)
    second = first / 'next'
    two = bind_round(exe, work, second, findings, tmp_path)
    data = locate(work)[1]
    snap1, snap2 = read(first / 'plan.json')['review_snapshot'], read(second / 'plan.json')['review_snapshot']
    assert one['base'] == one['checked_head']
    assert predecessor(work, data, one['base'])['root'] == str(first)
    latest = predecessor(work, data, two['checked_head'])
    assert latest['root'] == str(second)
    assert predecessor(work, data, one['base'], current=snap1)['root'] == str(full)
    replayed = predecessor(work, data, two['base'], current=snap2)
    assert replayed['root'] == str(first) and replayed['verification']['checked_head'] == one['checked_head']
    check_frozen_parent(work, data, snap1)
    check_frozen_parent(work, data, snap2)

    missing = full / 'reports/r1.json'
    hidden = missing.with_suffix('.hidden')
    missing.rename(hidden)
    with pytest.raises(MDFError) as blocked:
        check_frozen_parent(work, data, snap1)
    assert str(full) in str(blocked.value)
    hidden.rename(missing)

    verification = first / 'verification.json'
    original = verification.read_bytes()
    save(verification, dict(read(verification), receipts_sha256='0' * 64))
    with pytest.raises(MDFError) as mismatch:
        check_frozen_parent(work, data, snap1)
    assert str(first) in str(mismatch.value)
    verification.write_bytes(original)

    plan_path = first / 'plan.json'
    saved = read(plan_path)
    save(plan_path, dict(saved, parent=dict(saved['parent'], root=str(first), last=str(first),
                                           verification=read(verification))))
    with pytest.raises(MDFError) as looped:
        check_frozen_parent(work, data, snap2)
    assert str(first) in str(looped.value)
    save(plan_path, saved)
    check_frozen_parent(work, data, snap1)
    check_frozen_parent(work, data, snap2)
