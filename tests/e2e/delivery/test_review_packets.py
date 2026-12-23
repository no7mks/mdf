"""本地两阶段落盘、Hub 分波与本轮 clear 的完整交接。"""
import json
from support_review import adjudicate
from pathlib import Path

import pytest

from mdf_core.workspace.clear_commits import load
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_hub import hub, ids, invoke, report, sha
from support_review import shard
from test_incremental_plan import started


def read(path):
    return json.loads(path.read_text())


def save(path, value):
    path.write_text(json.dumps(value))


def make_run(python_exe, tmp_path, *, dirty=False):
    _, work, ledger = started(python_exe, tmp_path)
    data = read(ledger / 'delivery.json')
    data['roster'].update(reviewers=2, review_strategy='partition')
    save(ledger / 'delivery.json', data)
    for i in range(26):
        (work / f'src/file{i:02}.py').write_text(f'value = {i}\n')
    if not dirty:
        commit(work)
    run = tmp_path / 'run'
    summary = payload(mdf(python_exe, 'review-packet', '--repo', str(work), '--output-dir', str(run)))['result']
    assert len(summary['files']) == 2 and 'diff' not in summary
    return work, run


def answer(packet, hint=False):
    row = shard(packet['slot'], packet['rules_sha256'], assigned=packet['assigned_previous_findings'])
    row['packet_sha256'] = packet['packet_sha256']
    if hint:
        row['handoff_digest']['boundary_hints'] = ['src/file00.py:1']
    return row


def boundary(packet):
    checks = [dict(boundary_id=key, result='ok', evidence='src/file00.py:1') for key in packet['expected_boundary_ids']]
    return dict(packet_sha256=packet['packet_sha256'], id='boundary', rules_sha256=packet['rules_sha256'], checks=checks,
                executed=True, independence_degraded=False, findings=[], previous_findings=[], incomplete=[])


def stage(exe, repo, run):
    return mdf(exe, 'review-packet', '--repo', str(repo), '--output-dir', str(run), '--stage', 'boundary')


def record(exe, repo, run):
    left = read(run / 'plan.json')['left']
    return mdf(exe, 'review-record', '--repo', str(repo), '--against', left, '--head', sha(repo), '--run-dir', str(run))


def test_coverage_and_dynamic_boundary_invalidation(python_exe, tmp_path):
    repo, run = make_run(python_exe, tmp_path)
    saved = read(run / 'plan.json')
    assert not payload(mdf(python_exe, 'review-record', '--repo', str(repo), '--against', saved['left'], '--head', sha(repo)))['result']['recorded']
    reports = run / 'reports'
    one = answer(read(run / 'shard-r1.json'), True)
    save(reports / 'r1.json', one)
    assert stage(python_exe, repo, run).returncode and record(python_exe, repo, run).returncode
    two = answer(read(run / 'shard-r2.json'))
    for bad in (dict(two, paths=[]), dict(two, packet_sha256='wrong'), dict(two, incomplete=['missing'])):
        save(reports / 'r2.json', bad)
        assert stage(python_exe, repo, run).returncode
    save(reports / 'r2.json', two)
    assert payload(stage(python_exe, repo, run))['result']['boundary_required']
    assert record(python_exe, repo, run).returncode
    packet = read(run / 'boundary-packet.json')
    assert packet['expected_boundary_ids'] == ['hint:r1:0']
    save(reports / 'boundary.json', dict(boundary(packet), checks=[]))
    assert record(python_exe, repo, run).returncode
    save(reports / 'boundary.json', boundary(packet))
    stale = run / 'boundary-2.json'
    save(stale, {})
    two['handoff_digest']['exported_changes'] = ['src/file25.py:1']
    save(reports / 'r2.json', two)
    assert record(python_exe, repo, run).returncode
    assert payload(stage(python_exe, repo, run))['result']['boundary_required']
    assert not stale.exists()
    assert not (reports / 'boundary.json').exists() and not load(repo, 'code_review')
    save(reports / 'boundary.json', boundary(read(run / 'boundary-packet.json')))
    assert payload(record(python_exe, repo, run))['result']['recorded']


def test_standard_over_capacity_needs_receipt(python_exe, tmp_path):
    _, repo, _ = started(python_exe, tmp_path)
    (repo / 'src/large.py').write_text('a = 1\n' * 1100)
    commit(repo)
    run = tmp_path / 'run'
    payload(mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(run)))
    plan = read(run / 'plan.json')
    assert plan['plan']['mode'] == 'standard' and not plan['plan']['boundaries']
    bare = mdf(python_exe, 'review-record', '--repo', str(repo), '--against', plan['left'], '--head', sha(repo))
    assert payload(bare)['result'] == dict(recorded=False, reason='run_dir_required')
    assert record(python_exe, repo, run).returncode and not load(repo, 'code_review')
    save(run / 'reports/r1.json', answer(read(run / 'shard-r1.json')))
    assert payload(record(python_exe, repo, run))['result']['recorded']


def test_dirty_fixed_layers_without_boundary(python_exe, tmp_path):
    _, repo, _ = started(python_exe, tmp_path)
    path = repo / 'src/service.py'
    path.write_text('staged_only\n')
    git(repo, 'add', 'src/service.py')
    path.write_bytes(b'\0binary')
    path.chmod(0o755)
    (repo / 'src/link').symlink_to('service.py')
    (repo / 'src/removed').touch()
    git(repo, 'add', 'src/removed')
    (repo / 'src/removed').unlink()
    run = tmp_path / 'dirty'
    payload(mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(run)))
    packet = read(run / 'shard-r1.json')
    assert 'diff' not in packet and 'staged_only' not in str(packet)
    assert packet['run_dir'] == str(run.resolve()) and sorted(packet['layers']) == packet['paths']
    save(run / 'reports/r1.json', answer(packet))
    assert not payload(stage(python_exe, repo, run))['result']['boundary_required']
    for name, key, mode, data in [('service.py', 'index', '100644', b'staged_only\n'), ('service.py', 'worktree', '100755', b'\0binary'),
                                  ('link', 'untracked', '120000', b'service.py'), ('removed', 'index', '100644', b'')]:
        layer = packet['layers']['src/' + name][key]
        blob = run / ('layer-' + layer['oid'])
        assert not blob.is_symlink() and not blob.stat().st_mode & 0o222 and blob.read_bytes() == data and layer['mode'] == mode
        blob.chmod(0o600)
        blob.write_bytes(b'altered')
        blob.chmod(0o400)
        assert stage(python_exe, repo, run).returncode
        blob.chmod(0o600)
        blob.write_bytes(data)
        blob.chmod(0o400)
    assert packet['layers']['src/removed']['worktree'] is None and packet['layers']['src/link']['index'] is None
    assert not payload(stage(python_exe, repo, run))['result']['boundary_required']
    git(repo, 'add', 'src/service.py')
    assert stage(python_exe, repo, run).returncode and not load(repo, 'code_review')


def test_dirty_start_and_snapshot_drift(python_exe, tmp_path):
    repo, run = make_run(python_exe, tmp_path, dirty=True)
    for key in ('r1', 'r2'):
        packet = read(run / f'shard-{key}.json')
        assert set(packet['layers']) == set(packet['paths'])
        save(run / f'reports/{key}.json', answer(packet))
    (repo / 'src/file00.py').write_text('unexpected = True\n')
    assert stage(python_exe, repo, run).returncode
    commit(repo)
    assert record(python_exe, repo, run).returncode and not load(repo, 'code_review')


@pytest.mark.parametrize('unrelated', [True, False])
def test_local_repair_delta_closing_materials(python_exe, tmp_path, unrelated):
    repo, run = make_run(python_exe, tmp_path)
    for key in ('r1', 'r2'):
        row = answer(read(run / f'shard-{key}.json'))
        if key == 'r1':
            row['findings'].append(dict(id='r1-r1-f1', priority=2, line=1, path='src/file00.py', trigger='输入', impact='越界', evidence='src/file00.py:1'))
        save(run / f'reports/{key}.json', row)
    assert not payload(stage(python_exe, repo, run))['result']['boundary_required']
    adjudicate(python_exe, repo, run)
    tip = sha(repo)
    (repo / 'src/file00.py').write_text('fixed = True\n')
    if unrelated:
        (repo / 'src/other.py').write_text('unexpected = True\n')
    commit(repo)
    assert record(python_exe, repo, run).returncode
    repair = run / 'repair'
    payload(mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(repair), '--against', tip, '--single-incremental'))
    packet = read(repair / 'shard-r1.json')
    assert len(packet['assigned_previous_findings']) == 1 and not (repair / 'shard-r2.json').exists()
    save(repair / 'reports/r1.json', answer(packet))
    assert not payload(stage(python_exe, repo, repair))['result']['boundary_required']
    (repo / 'changes/unreleased/service-health/code-review.md').write_text('# 终稿\n')
    commit(repo)
    result = record(python_exe, repo, run)
    if unrelated:
        assert result.returncode and '无关改动' in result.stderr and not load(repo, 'code_review')
    else:
        assert payload(result)['result']['recorded'] and load(repo, 'code_review') == sha(repo)
        nxt = repair / 'next'
        skipped = payload(mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(nxt)))['result']
        assert skipped['skip_review'] is True and skipped['parent']['last'] == str(repair)
        assert skipped['plan']['round_number'] == 3 and not nxt.exists()


def test_isolated_worker_reuses_disjoint_shards_and_boundary(python_exe, tmp_path, monkeypatch):
    repo, run = make_run(python_exe, tmp_path)
    plan = read(run / 'plan.json')
    payload_file = tmp_path / 'dispatch.json'
    data = dict(delivery_slug='service-health', round='first', instructions='只读审查', run_dir=str(run),
                **{k: plan[k] for k in ('left', 'head', 'snapshot_digest', 'plan_sha256')})
    args = ['--external', 'all', '--payload-file', payload_file]
    save(payload_file, dict(data, plan_sha256='wrong'))
    assert 'invalid_roster' in invoke(repo, 'dispatch', '--kind', 'code-review', '--slot', 'reviewer-1', *args).stderr
    save(payload_file, data)
    deadline = None
    for i in range(1, 4):
        kind = 'code-review' if i < 3 else 'code-review-boundary'
        if i == 3:
            assert payload(stage(python_exe, repo, run))['result']['boundary_required']
        task = hub(repo, 'dispatch', '--kind', kind, '--slot', f'reviewer-{i}', *args)['task']
        assert not task['write_set']
        claim = ['--worker-id', 'isolated', '--role', 'reviewer']
        if i > 1:
            assert task['deadline'] == deadline
            assert not invoke(repo, 'claim', *claim).stdout
        packet = hub(repo, 'claim', *claim, '--isolated')['shared']['payload']['packet']
        row = answer(packet, i == 1) if i < 3 else boundary(packet)
        payload(report(repo, dict(task, worker_id='isolated'), monkeypatch, body=json.dumps(row)))
        result = hub(repo, 'wait', '--task', task['task_id'], '--timeout', '60')
        deadline = result['tasks'][0]['deadline']
        save(run / 'reports' / (f'r{i}.json' if i < 3 else 'boundary.json'), result['results'][task['task_id']])
        hub(repo, 'release', *ids(task))
    assert payload(record(python_exe, repo, run))['result']['recorded']


def test_invalid_ledger_and_single_file_increment(python_exe, tmp_path):
    _, repo, root = started(python_exe, tmp_path)
    (repo / 'src/big.py').write_text('x' * 100000 + '\n')
    commit(repo)
    run = tmp_path / 'run'
    payload(mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(run), '--single-incremental'))
    packet = read(run / 'shard-r1.json')
    assert packet['paths'] == ['src/big.py'] and packet['slot']['oversized_single_file']
    assert 'diff' not in packet and 'hunks' not in packet['slot'] and 'long_lines' not in str(packet)
    assert git(repo, 'show', packet['head'] + ':src/big.py').stdout == 'x' * 100000 + '\n'
    save(run / 'reports/r1.json', answer(packet))
    assert record(python_exe, repo, run).returncode and not load(repo, 'code_review')
    (root / 'delivery.json').write_text('invalid')
    failed = mdf(python_exe, 'review-prepare', '--repo', str(repo), '--against', sha(repo))
    assert failed.returncode and 'invalid_delivery' in failed.stderr


def test_no_net_patch_integration_evidence(python_exe, tmp_path):
    _, repo, _ = started(python_exe, tmp_path)
    tip = sha(repo)
    path = tmp_path / 'review.json'
    save(path, dict(paths=[], action='focused', interaction=dict(unknown_merges=[tip]), merges=[dict(commit=tip)]))
    run = tmp_path / 'run'
    payload(mdf(python_exe, 'review-packet', '--repo', str(repo), '--paths-file', str(path), '--output-dir', str(run)))
    packet = read(run / 'shard-r1.json')
    assert packet['paths'] == [] and packet['commit_evidence']['merges'][0]['commit'] == tip
    save(run / 'reports/r1.json', answer(packet))
    assert payload(stage(python_exe, repo, run))['result']['boundary_required']
    assert read(run / 'boundary-packet.json')['boundaries'][0]['kind'] == 'integration_interaction'


def test_accepted_local_round_leaves_old_seam_in_history(python_exe, tmp_path):
    repo, run = make_run(python_exe, tmp_path)
    for key in ('r1', 'r2'):
        save(run / f'reports/{key}.json', answer(read(run / f'shard-{key}.json'), key == 'r1'))
    assert payload(stage(python_exe, repo, run))['result']['boundary_required']
    save(run / 'reports/boundary.json', boundary(read(run / 'boundary-packet.json')))
    assert payload(record(python_exe, repo, run))['result']['recorded']
    tip = sha(repo)
    (repo / 'src/file00.py').write_text('changed = True\n')
    commit(repo)
    followup = run / 'next'
    standalone = tmp_path / 'against'
    payload(mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(standalone), '--against', 'HEAD~1'))
    assert read(standalone / 'plan.json')['request']['against'] == tip
    payload(mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(followup)))
    packet = read(followup / 'shard-r1.json')
    assert packet['paths'] == ['src/file00.py'] and packet['left'] == tip and packet['round_number'] == 2
    save(followup / 'reports/r1.json', answer(packet))
    assert not payload(stage(python_exe, repo, followup))['result']['boundary_required']
    assert not (followup / 'boundary-packet.json').exists() and load(repo, 'code_review') == tip
    assert payload(record(python_exe, repo, followup))['result']['recorded']


def test_rule_only_first_round_is_not_skipped(python_exe, tmp_path):
    _, repo, _ = started(python_exe, tmp_path)
    (repo / 'AGENTS.md').write_text('检查变更\n')
    commit(repo)
    plan = payload(mdf(python_exe, 'review-prepare', '--repo', str(repo)))['result']['plan']
    assert plan['rules_changed'] and plan['mode'] == 'standard' and len(plan['slots']) == 1
    assert plan['slots'][0]['paths'] == []


@pytest.mark.parametrize('fix', ['schemas/api.proto', 'src/service.py', 'lib/peer.py', 'src/check.py', 'src/root.py', 'src/other.py'])
def test_boundary_repair_related_files_and_short_against(python_exe, tmp_path, fix):
    from test_incremental_plan import lib_module
    _, repo, _ = started(python_exe, tmp_path, extra_module=lib_module('default'))
    modules = repo / '.mdf/modules.yaml'
    modules.write_text(modules.read_text().replace('    ignore:', '    contracts: ["schemas/*.proto"]\n    ignore:', 1))
    for path in ('src/handler.py', 'schemas/api.proto', 'src/service.py', 'lib/peer.py', 'src/check.py', 'src/root.py', 'src/other.py'):
        (repo / path).parent.mkdir(exist_ok=True)
        (repo / path).write_text('old\n')
    commit(repo)
    run = tmp_path / 'run'
    payload(mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(run)))
    reviewer = answer(read(run / 'shard-r1.json'))
    reviewer['handoff_digest']['boundary_hints'] = ['src/other.py:1']
    save(run / 'reports/r1.json', reviewer)
    assert payload(stage(python_exe, repo, run))['result']['boundary_required']
    packet = read(run / 'boundary-packet.json')
    edge, hint = packet['boundaries']
    assert hint['boundary_id'] == 'hint:r1:0'
    assert (edge['contract'], edge['source_path'], edge['target_path']) == ('schemas/api.proto', 'src/check.py', 'lib/peer.py')
    row = boundary(packet)
    row['checks'][0].update(result='finding', evidence='见src/service.py:1异常')
    row['checks'][1]['evidence'] = 'src/other.py:1'
    row['findings'].append(dict(id='r1-boundary-f1', priority=1, path='src/handler.py', line=1, trigger='读取', impact='错误',
                                evidence='src/handler.py:1 -> src/root.py:1，另见my_src/other.py:1'))
    save(run / 'reports/boundary.json', row)
    adjudicate(python_exe, repo, run)
    tip = sha(repo)
    (repo / fix).write_text('fixed\n')
    commit(repo)
    repair = run / 'repair'
    against = tip[:10] if fix == 'schemas/api.proto' else tip
    payload(mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(repair), '--against', against, '--single-incremental'))
    save(repair / 'reports/r1.json', answer(read(repair / 'shard-r1.json')))
    assert payload(stage(python_exe, repo, repair))['result']['boundary_required']
    packet = read(repair / 'boundary-packet.json')
    assert packet['assigned_previous_findings'][0]['id'] == 'r1-boundary-f1'
    row = boundary(packet)
    row['previous_findings'] = [dict(id='r1-boundary-f1', state='resolved', evidence=fix + ':1')]
    save(repair / 'reports/boundary.json', row)
    result = record(python_exe, repo, run)
    if fix == 'src/other.py':
        assert result.returncode and '缺少对应 finding' in result.stderr and not load(repo, 'code_review')
    else:
        assert payload(result)['result']['recorded'] and load(repo, 'code_review') == sha(repo)


@pytest.mark.parametrize('rename', [True, False])
def test_shard_repair_exact_move_or_referenced_root(python_exe, tmp_path, rename):
    repo, run = make_run(python_exe, tmp_path)
    for key in ('r1', 'r2'):
        row = answer(read(run / f'shard-{key}.json'))
        if key == 'r1':
            row['findings'].append(dict(id='r1-r1-f1', priority=1, path='src/file00.py', line=1, trigger='读取', impact='错误',
                                        evidence='src/file00.py:1 -> src/file01.py:1'))
        save(run / f'reports/{key}.json', row)
    adjudicate(python_exe, repo, run)
    if rename:
        (repo / 'src/file00.py').rename(repo / 'src/renamed.py')
    else:
        (repo / 'src/file01.py').write_text('fixed\n')
    commit(repo)
    repair = run / 'repair'
    payload(mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(repair), '--against', 'HEAD~1', '--single-incremental'))
    response = answer(read(repair / 'shard-r1.json'))
    if not rename:
        save(repair / 'reports/r1.json', response)
        assert 'untouched_path' in stage(python_exe, repo, repair).stderr
        response['previous_findings'][0]['evidence'] = 'src/file01.py:1'
    save(repair / 'reports/r1.json', response)
    assert not payload(stage(python_exe, repo, repair))['result']['boundary_required']
    (repo / 'changes/unreleased/service-health/code-review.md').write_text('# 终稿\n')
    commit(repo)
    assert payload(record(python_exe, repo, run))['result']['recorded']


@pytest.mark.parametrize('origin', ['r1', 'boundary'])
def test_standard_hint_then_empty_delta_requires_parent_and_old_only_receipt(python_exe, tmp_path, origin):
    from mdf_core.reviewing.history import pointer_file
    exe = python_exe
    _, repo, ledger = started(exe, tmp_path)
    pointer = pointer_file(repo, read(ledger / 'delivery.json'))
    (repo / 'src/old.py').write_text('value = 1\n')
    commit(repo)
    run = tmp_path / 'initial'

    def dispatch(root, *extra):
        return mdf(exe, 'review-packet', '--repo', str(repo), '--output-dir', str(root), *extra)

    def bare(run):
        result = mdf(exe, 'review-record', '--repo', str(repo), '--against', read(run / 'plan.json')['left'], '--head', sha(repo))
        assert payload(result)['result'] == dict(recorded=False, reason='run_dir_required')

    payload(dispatch(run))
    item = dict(id=f'r1-{origin}-f1', path='src/old.py', priority=2, line=1, trigger='输入', impact='失败', evidence='src/old.py:1')
    row = answer(read(run / 'shard-r1.json'))
    row['handoff_digest']['boundary_hints'] = ['src/old.py:1 配置分发影响不明']
    if origin == 'r1':
        row['findings'] = [item]
    save(run / 'reports/r1.json', row)
    assert payload(stage(exe, repo, run))['result']['boundary_required']
    bare(run)
    assert record(exe, repo, run).returncode and not pointer.exists() and not load(repo, 'code_review')
    reply = boundary(read(run / 'boundary-packet.json'))
    if origin == 'boundary':
        reply['findings'] = [item]
    save(run / 'reports/boundary.json', reply)
    adjudicate(exe, repo, run)
    assert payload(record(exe, repo, run))['result']['recorded']
    before = pointer.read_bytes()
    assert not payload(mdf(exe, 'review-prepare', '--repo', str(repo)))['result']['skip_review']
    single = ('--against', sha(repo), '--single-incremental')
    assert not payload(mdf(exe, 'review-prepare', '--repo', str(repo), *single))['result']['skip_review']
    assert dispatch(tmp_path / 'verify', *single).returncode
    assert dispatch(tmp_path / 'bypass').returncode and dispatch(tmp_path / 'force', '--force').returncode
    follow = run / 'next'
    payload(dispatch(follow))
    plan = read(follow / 'plan.json')['plan']
    slot, = plan['slots']
    assert slot['paths'] == slot['modules'] == plan['assigned_previous_findings']['r1'] == []
    save(follow / 'reports/r1.json', answer(read(follow / 'shard-r1.json')))
    assert payload(stage(exe, repo, follow))['result']['boundary_required']
    page = read(follow / 'boundary-packet.json')
    assert page['expected_boundary_ids'] == [] and page['assigned_previous_findings'] == [dict(item, current_path=item['path'], untouched_path=True)]
    bare(follow)
    assert record(exe, repo, follow).returncode
    row = boundary(page)
    for state in ('resolved', 'reopened', 'not_applicable'):
        row['findings'] = [item] if state == 'reopened' else []
        row['previous_findings'] = [dict(id=item['id'], state=state, evidence=item['evidence'] if state != 'not_applicable' else '无位置')]
        save(follow / 'reports/boundary.json', row)
        assert record(exe, repo, follow).returncode
    row['previous_findings'][0]['evidence'] = 'src/old.py:1 不适用'
    save(follow / 'reports/boundary.json', row)
    assert record(exe, repo, follow).returncode
    adjudicate(exe, repo, follow)
    old = run / 'reports/boundary.json'
    old.rename(run / 'missing')
    assert record(exe, repo, follow).returncode
    assert pointer.read_bytes() == before and load(repo, 'code_review') == sha(repo)
    (run / 'missing').rename(old)
    assert payload(record(exe, repo, follow))['result']['recorded']
    before = pointer.read_bytes()
    skipped = follow / 'next'
    result = payload(dispatch(skipped))['result']
    assert result['skip_review'] is True and result['files'] == [] and result['plan']['mode'] == 'skip'
    assert payload(dispatch(skipped))['result'] == result and not skipped.exists()
    assert stage(exe, repo, skipped).returncode
    assert mdf(exe, 'review-record', '--repo', str(repo), '--against', result['left'],
               '--head', result['head'], '--run-dir', str(skipped)).returncode
    assert pointer.read_bytes() == before and load(repo, 'code_review') == sha(repo)
    (repo / 'src/old.py').write_text('value = 2\n')
    commit(repo)
    assert payload(dispatch(skipped))['result']['skip_review'] is False
    assert read(skipped / 'shard-r1.json')['paths'] == ['src/old.py']
    assert read(skipped / 'plan.json')['plan']['round_number'] == 3
    save(skipped / 'reports/r1.json', answer(read(skipped / 'shard-r1.json')))
    assert not payload(stage(exe, repo, skipped))['result']['boundary_required']
    assert payload(record(exe, repo, skipped))['result']['recorded']


def test_against_cannot_be_replaced_in_next(python_exe, tmp_path):
    repo, run = make_run(python_exe, tmp_path)
    for key in ('r1', 'r2'):
        save(run / f'reports/{key}.json', answer(read(run / f'shard-{key}.json'), key == 'r1'))
    assert payload(stage(python_exe, repo, run))['result']['boundary_required']
    save(run / 'reports/boundary.json', boundary(read(run / 'boundary-packet.json')))
    assert payload(record(python_exe, repo, run))['result']['recorded']
    tip = sha(repo)
    (repo / 'src/file00.py').write_text('changed = True\n')
    commit(repo)
    followup = run / 'next'
    args = ('review-packet', '--repo', str(repo), '--output-dir', str(followup))

    def originals():
        return {p.relative_to(followup): (p.read_bytes(), p.stat().st_mtime_ns)
                for p in followup.rglob('*') if p.is_file()}

    dispatched = payload(mdf(python_exe, *args, '--against', 'HEAD~1'))
    assert read(followup / 'plan.json')['request']['against'] == tip
    before = originals()
    blocked = mdf(python_exe, *args)
    assert blocked.returncode and str(followup) in blocked.stderr and '原请求续办' in blocked.stderr
    assert originals() == before
    assert payload(mdf(python_exe, *args, '--against', 'HEAD~1'))['result'] == dispatched['result']
    assert originals() == before
    save(followup / 'reports/r1.json', answer(read(followup / 'shard-r1.json')))
    assert not payload(stage(python_exe, repo, followup))['result']['boundary_required']
    assert load(repo, 'code_review') == tip


def repair_chain(python_exe, tmp_path, depth, *, with_boundary=False):
    from support_review import new_id

    repo, run = make_run(python_exe, tmp_path)
    layer = run
    for index in range(depth + 1):
        for file in layer.glob('shard-*.json'):
            packet = read(file)
            key = packet['slot']['slot_id']
            assert packet['paths']
            row = answer(packet, hint=with_boundary and key == 'r1')
            if index < depth and key == 'r1':
                row['findings'].append(dict(id=new_id(packet), priority=2, line=1, path='src/file00.py',
                                            trigger='输入', impact='越界', evidence='src/file00.py:1'))
            save(layer / f'reports/{key}.json', row)
        assert payload(stage(python_exe, repo, layer))['result']['boundary_required'] is with_boundary
        if with_boundary:
            page = read(layer / 'boundary-packet.json')
            assert page['expected_boundary_ids'] == ['hint:r1:0']
            save(layer / 'reports/boundary.json', boundary(page))
        if index < depth:
            adjudicate(python_exe, repo, layer)
            tip = sha(repo)
            (repo / 'src/file00.py').write_text(f'fixed = {index}\n')
            commit(repo)
            layer /= 'repair'
            payload(mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(layer),
                        '--against', tip, '--single-incremental'))

    return repo, run, layer


@pytest.mark.parametrize('depth', [0, 1, 3])
def test_record_repair_prefix(python_exe, tmp_path, monkeypatch, depth):
    import os
    from mdf_core.reviewing import local_context, planning

    repo, run, layer = repair_chain(python_exe, tmp_path, depth)
    if depth == 3:
        closing = local_context.closing_only
        receipt = run / 'reports/r1.json'
        raw = receipt.read_bytes()
        stamp = receipt.stat()

        attrs = Path(git(repo, 'rev-parse', '--path-format=absolute', '--git-path', 'info/attributes').stdout.strip())
        attrs.parent.mkdir(exist_ok=True)
        first = read(run / 'plan.json')['head']
        oid = git(repo, 'rev-parse', first + ':src/file00.py').stdout.strip()
        blob = Path(git(repo, 'rev-parse', '--path-format=absolute', '--git-path', f'objects/{oid[:2]}/{oid[2:]}').stdout.strip())
        hidden = blob.with_suffix('.hidden')
        assert not attrs.exists() and blob.is_file()
        read_text = Path.read_text

        def check_access(path, *args, **kwargs):
            if path == receipt:
                raise PermissionError(path)
            return read_text(path, *args, **kwargs)

        for mode in ('receipt', 'permission', 'mtime', 'attributes', 'missing'):
            changed = []

            def change_after_parent(*args):
                result = closing(*args)
                if args[1] == read(layer.parent / 'plan.json')['head']:
                    changed.append(mode)
                    if mode == 'receipt':
                        save(receipt, dict(read(receipt), packet_sha256='wrong'))
                    elif mode == 'permission':
                        patch.setattr(Path, 'read_text', check_access)
                    elif mode == 'mtime':
                        os.utime(receipt, ns=(stamp.st_atime_ns, stamp.st_mtime_ns + 1000000))
                    elif mode == 'attributes':
                        attrs.write_text('src/file01.py -diff\n')
                    else:
                        blob.rename(hidden)
                return result

            try:
                with monkeypatch.context() as patch:
                    patch.setattr(local_context, 'closing_only', change_after_parent)
                    denied = record(python_exe, repo, run)
                    assert changed == [mode] and denied.returncode and 'Traceback' not in denied.stderr, (mode, denied)
                    if mode == 'permission':
                        assert '无法读取记录: r1.json' in denied.stderr
                    assert not load(repo, 'code_review')
            finally:
                if hidden.exists():
                    hidden.rename(blob)
                attrs.unlink(missing_ok=True)
                receipt.write_bytes(raw)
                os.utime(receipt, ns=(stamp.st_atime_ns, stamp.st_mtime_ns))

    visits = []
    verify = local_context.verify_run

    def visit(repo, root, **kwargs):
        visits.append(root)
        return verify(repo, root, **kwargs)

    monkeypatch.setattr(local_context, 'verify_run', visit)
    plans = []
    plan = planning.plan_review

    def count(*args, **kwargs):
        plans.append(args[0])
        return plan(*args, **kwargs)

    monkeypatch.setattr(planning, 'plan_review', count)
    assert payload(record(python_exe, repo, run))['result']['recorded']
    assert visits == [run.joinpath(*(['repair'] * i)) for i in range(depth + 1)]
    assert len(plans) == depth + 1


def test_record_reuses_verified_packets(python_exe, tmp_path, monkeypatch):
    from mdf_core.reviewing import boundaries, local_context, report

    repo, run, tip = repair_chain(python_exe, tmp_path, 3, with_boundary=True)
    layers = [run, tip.parent.parent, tip.parent, tip]
    shards = sum(len(read(folder / 'plan.json')['plan']['slots']) for folder in layers)
    calls = dict(shard=0, page=0, schema=0)
    seal, enforce, check = local_context.seal, boundaries.enforce_page, report.check

    def count_shard(body, limit):
        if 'slot' in body:
            calls['shard'] += 1
        return seal(body, limit)

    def count_page(page, limit):
        assert page['expected_boundary_ids']
        calls['page'] += 1
        return enforce(page, limit)

    def count_schema(value, schema, **kwargs):
        if 'slot_id' in value or value.get('id') == 'boundary':
            calls['schema'] += 1
        return check(value, schema, **kwargs)

    monkeypatch.setattr(local_context, 'seal', count_shard)
    monkeypatch.setattr(boundaries, 'enforce_page', count_page)
    monkeypatch.setattr(report, 'check', count_schema)
    assert payload(record(python_exe, repo, run))['result']['recorded']
    assert calls == dict(shard=shards, page=len(layers), schema=shards + len(layers))


def test_record_rechecks_packet_inputs_before_child(python_exe, tmp_path, monkeypatch):
    import os
    import measure_code
    from mdf_core.reviewing import local_context, prompts
    from review.test_review_rule_history import files

    repo, run, child = repair_chain(python_exe, tmp_path, 1, with_boundary=True)
    original = files(run)
    closing = local_context.closing_only
    overhead = local_context.review_overhead
    protocol = prompts.protocol
    measure = measure_code.measure
    receipt = run / 'reports/r1.json'
    stamp = receipt.stat()

    def smaller_limit(*args):
        return dict(overhead(*args), r1=local_context.MAX_PACKET_BYTES)

    def changed_protocol(title):
        return protocol(title) + ('!' if title == '影响与复核' else '')

    def changed_measurement(*args, **kwargs):
        row = measure(*args, **kwargs)
        row['files'][0]['value'] += 1
        return row

    for mode, message in [('capacity', '审查载荷超限'), ('measurement', '分片输入被修改'),
                          ('protocol', '边界输入失效'), ('mtime', '边界输入失效'), ('multiple', 'findings[0].line 必须为 integer')]:
        observed = []

        def change(*args):
            result = closing(*args)
            if mode == 'capacity':
                patch.setattr(local_context, 'review_overhead', smaller_limit)
            elif mode == 'measurement':
                patch.setattr(measure_code, 'measure', changed_measurement)
            elif mode == 'protocol':
                patch.setattr(prompts, 'protocol', changed_protocol)
            elif mode == 'mtime':
                os.utime(receipt, ns=(stamp.st_atime_ns, stamp.st_mtime_ns + 1000000))
            else:
                # True 与原行号 1 在 Python 中相等，但类型错误须先于边界和子轮错误报告。
                row = read(receipt)
                row['findings'][0]['line'] = True
                save(receipt, row)
                save(run / 'boundary-packet.json', {})
                save(child / 'shard-r1.json', {})
            observed.append(files(run))
            return result

        with monkeypatch.context() as patch:
            patch.setattr(local_context, 'closing_only', change)
            denied = record(python_exe, repo, run)
        assert denied.returncode and message in denied.stderr, (mode, denied.stderr)
        assert observed == [files(run)] and not load(repo, 'code_review')
        for path, (raw, mtime) in original.items():
            if observed[0][path] != (raw, mtime):
                (run / path).write_bytes(raw)
                os.utime(run / path, ns=(mtime, mtime))
    assert files(run) == original
    assert payload(record(python_exe, repo, run))['result']['recorded']
