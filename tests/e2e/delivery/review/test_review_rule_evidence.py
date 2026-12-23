"""完整轮的合并差异、定向审阅的抵消依据和切换时的 Hub 交接。"""
import hashlib
import json
from support_review import adjudicate
from pathlib import Path

import pytest

from _support import run
from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.rechecks import check_frozen_parent, freeze_parent
from mdf_core.reviewing.rule_review import policy_diffs
from mdf_core.reviewing.scope import selected_diff
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from support_hub import hub, ids, invoke, report
from test_review_recheck import answer, finish, packet, read, record, reviewed, save, sha
from .test_review_rule_history import dispatch, files, sign, with_rules


@pytest.mark.parametrize('conflict', [False, True])
def test_first_parent_contracts(python_exe, tmp_path, conflict):
    exe = python_exe
    repo, ledger, parent = reviewed(exe, tmp_path)
    if conflict:
        parent, _ = dispatch(exe, repo, parent)
        payload(packet(exe, repo, parent, '--stage', 'recheck'))
    left = sha(repo)
    contracts = ['AGENTS.md', '.mdf/manifest.yaml', '.mdf/modules.yaml']
    git(repo, 'switch', '-c', 'side')
    for name in contracts:
        with (repo / name).open('a') as stream:
            stream.write('\n# from side\n')
    commit(repo)
    git(repo, 'switch', '-')
    if conflict:
        with (repo / 'AGENTS.md').open('a') as stream:
            stream.write('\n# local\n')
        commit(repo)
    first = sha(repo)
    merge = run(['git', 'merge', '--no-ff', '--no-commit', 'side'], cwd=repo)
    assert merge.returncode == int(conflict)
    if conflict:
        (repo / 'AGENTS.md').write_text(git(repo, 'show', 'HEAD:AGENTS.md').stdout + '\n# resolved\n')
    commit(repo)
    head = sha(repo)
    rows = policy_diffs(repo, left, head)
    assert {(r['left'], r['head'], r['path']) for r in rows if r['head'] == head} == {(first, head, p) for p in contracts}
    assert len(rows) == 3 + int(conflict)
    for row in rows:
        assert row['diff'] == selected_diff(repo, row['left'], row['head'], [row['path']])
    preview = payload(mdf(exe, 'review-prepare', '--repo', str(repo), '--force'))['result']
    assert preview['plan']['policy_diffs'] == rows
    root = parent / 'next'
    payload(packet(exe, repo, root, '--force'))
    assert read(root / 'shard-r1.json')['policy_diffs'] == rows
    finish(exe, repo, root)
    assert payload(record(exe, repo, root))['result']['recorded']
    freeze_parent(repo, read(ledger / 'delivery.json'), head)


def test_cancelled_design_needs_each_original_diff(python_exe, tmp_path):
    exe = python_exe
    path = '.agents/design.md'
    repo, ledger, full, rule = with_rules(exe, tmp_path, ['design'], path)
    data = read(ledger / 'delivery.json')
    original = rule.read_bytes()
    left = sha(repo)
    rule.write_text('# 原规则（标题）\n')
    commit(repo)
    mid = sha(repo)
    rule.write_bytes(original)
    commit(repo)
    head = sha(repo)
    statement = sign(exe, repo, ledger, left, tmp_path)
    body = read(statement)
    assert read(body['context'])['paths'] == [] and not read(body['context'])['diff']
    changes = []
    for start, end in ((left, mid), (mid, head)):
        raw = selected_diff(repo, start, end, [path]).encode()
        changes.append(dict(left=start, head=end, path=path, diff_sha256=hashlib.sha256(raw).hexdigest(),
                            evidence=f'{end}:{path}:1 仅标题往返，条款和实现未改变'))
    for invalid in [None, changes[:1], changes[::-1], [dict(changes[0], diff_sha256='f' * 64), changes[1]],
                    [changes[0], dict(changes[1], path='foreign')], [changes[0], dict(changes[1], evidence=' ')]]:
        save(statement, dict(body, reverted_changes=invalid) if invalid is not None else body)
        with pytest.raises(MDFError, match='抵消'):
            freeze_parent(repo, data, head)
    save(statement, dict(body, reverted_changes=changes))
    snap = dict(base=head, **freeze_parent(repo, data, head))
    bound = snap['design_rule_reviews'][0]['changes']
    assert [r['diff_sha256'] for r in bound] == [r['diff_sha256'] for r in changes]
    root, _ = dispatch(exe, repo, full)
    payload(packet(exe, repo, root, '--stage', 'recheck'))
    current = dict(base=sha(repo), **freeze_parent(repo, data, sha(repo)))
    check_frozen_parent(repo, data, current)
    save(statement, dict(body, reverted_changes=[dict(changes[0], evidence='替换后的依据'), changes[1]]))
    with pytest.raises(MDFError):
        check_frozen_parent(repo, data, current)


def request(tmp, root, name):
    saved = read(root / 'plan.json')
    path = tmp / 'payload.json'
    save(path, dict(delivery_slug='service-health', round=name, instructions='只读', run_dir=str(root),
                    single_incremental=saved['plan']['single_incremental'],
                    **{k: saved[k] for k in ('left', 'head', 'snapshot_digest', 'plan_sha256')}))
    return ('dispatch', '--kind', 'code-review', '--slot', 'reviewer-1', '--external', 'all', '--payload-file', path)


def test_dispatch_rechecks_after_assemble(python_exe, tmp_path, monkeypatch):
    from mdf_core.hub import routing
    repo, _, full = reviewed(python_exe, tmp_path)
    root, _ = dispatch(python_exe, repo, full)
    opts = request(tmp_path, root, 'pending')
    archive = full / 'abandoned-test'
    assemble = routing.assemble

    def interrupt(*args):
        task = assemble(*args)
        root.rename(archive)
        return task

    with monkeypatch.context() as patch:
        patch.setattr(routing, 'assemble', interrupt)
        blocked = invoke(repo, *opts)
    assert not hub(repo, 'status')['active']
    assert error_of(blocked)['error'] == 'stale_head'
    archive.rename(root)
    assert hub(repo, *opts)['created']


def test_switched_repair_hub_round(python_exe, tmp_path, monkeypatch):
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    root = full / 'next'

    def repair_round(label, depth):
        tip = sha(repo)
        (repo / 'src/own.py').write_text(label + '\n')
        commit(repo)
        child = root.joinpath(*(['repair'] * depth))
        payload(packet(exe, repo, child, '--against', tip, '--single-incremental'))
        opts = request(tmp_path, child, f'r2-repair-{depth}')
        new = hub(repo, *opts)
        assert new['created'] and not hub(repo, *opts)['created']
        task = new['task']
        packet_row = hub(repo, 'claim', '--worker-id', 'one', '--role', 'reviewer', '--isolated')['shared']['payload']['packet']
        row = answer(packet_row)
        if depth == 1:
            row['findings'] = [dict(id='r3-r1-f1', priority=2, path='src/own.py', line=1, trigger='输入',
                                    impact='错误', evidence='src/own.py:1')]
        payload(report(repo, dict(task, worker_id='one'), monkeypatch, body=json.dumps(row)))
        save(child / 'reports/r1.json', row)
        assert hub(repo, 'release', *ids(task))['outcome'] == 'accepted'
        assert not hub(repo, *opts)['created']
        payload(packet(exe, repo, child, '--stage', 'boundary'))
        if depth == 1:
            adjudicate(exe, repo, child)
        return task['round']

    left = sha(repo)
    (repo / 'src/own.py').write_text('broken\n')
    commit(repo)
    payload(packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left))
    finish(exe, repo, root, finding=True)
    prior = [repair_round(f'first-{depth}', depth) for depth in (1, 2)]
    old = read(root / 'plan.json')
    before = files(root)
    git(repo, 'switch', '-c', 'policy')
    with (repo / 'AGENTS.md').open('a') as stream:
        stream.write('\n# 新要求\n')
    commit(repo)
    git(repo, 'switch', '-')
    git(repo, 'merge', '--no-ff', '--no-edit', 'policy')
    save(full / 'review-stop.json', dict(stopped=True, identity=old['delivery'], plan_sha256=old['plan_sha256'],
                                         head=sha(repo), reason='规则变化', evidence='原 repair 槽已释放'))
    payload(packet(exe, repo, root, '--force'))
    finish(exe, repo, root, finding=True)
    for depth in (1, 2):
        assert repair_round(f'second-{depth}', depth) != prior[depth - 1]
    assert files(Path(read(root / 'plan.json')['plan']['abandoned']['archive'])) == before
    assert payload(record(exe, repo, root))['result']['recorded']


def test_manual_cancel_after_archive(python_exe, tmp_path, monkeypatch):
    from mdf_core.reviewing.preservation import inventory
    exe = python_exe
    repo, _, full, rule = with_rules(exe, tmp_path, ['design'], '.agents/design.md')
    root, opts = dispatch(exe, repo, full)
    original = files(root)
    old = read(root / 'plan.json')
    rule.write_text('# 新规则\n')
    commit(repo)
    save(full / 'review-stop.json', dict(stopped=True, identity=old['delivery'], plan_sha256=old['plan_sha256'],
                                         head=sha(repo), reason='规则变化', evidence='原任务已停'))
    rename = Path.rename

    def interrupt(path, dest):
        if dest == root:
            raise OSError('归档后中断')
        return rename(path, dest)

    with monkeypatch.context() as patch:
        patch.setattr(Path, 'rename', interrupt)
        assert packet(exe, repo, root, '--force').returncode
    journal = full / '.review-switch.json'
    info = read(journal)['abandoned']
    archive = Path(info['archive'])
    assert not root.exists() and inventory(archive) == info['inventory'] and files(archive) == original
    assert info['original'] == str(root) and info['plans'] == [old['plan_sha256']]
    assert not (archive / 'recheck.json').exists() and not hub(repo, 'status')['active']
    # 仅临时 fixture 模拟持有人已保留新提交、恢复原现场。回移本身不改 Git。
    git(repo, 'branch', 'preserve-new-policy', 'HEAD')
    git(repo, 'reset', '--keep', old['head'])
    assert packet(exe, repo, root, *opts).returncode and not root.exists()
    archive.rename(root)
    journal.rename(full / 'cancelled-switch.json')
    payload(packet(exe, repo, root, *opts))
    assert files(root) == original
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['valid']


def test_merge_after_signed_design_interval(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, full, rule = with_rules(exe, tmp_path, ['design'], '.agents/design.md')
    left = sha(repo)
    rule.write_text('# 新标题\n')
    commit(repo)
    right = sha(repo)
    sign(exe, repo, ledger, left, tmp_path)
    git(repo, 'switch', '-c', 'implementation')
    (repo / 'src/own.py').write_text('side\n')
    commit(repo)
    git(repo, 'switch', '-')
    git(repo, 'merge', '--no-ff', '--no-edit', 'implementation')
    root = full / 'next'
    payload(packet(exe, repo, root))
    plan = read(root / 'plan.json')['plan']
    assert plan['design_rule_reviews'][0]['head'] == right
    assert plan['slots'][0]['paths'] == ['src/own.py']
    finish(exe, repo, root)
    assert payload(record(exe, repo, root))['result']['recorded']
