"""本地两阶段落盘、Hub 分波与本轮 clear 的完整交接。"""
import json
from pathlib import Path

import pytest

from mdf_core.workspace.clear_commits import load
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_hub import hub, ids, invoke, report, sha
from support_review import shard, issue, point, checked
from test_incremental_plan import started


def read(path):
    return json.loads(path.read_text())


def save(path, value):
    path.write_text(json.dumps(value))


def make_run(python_exe, tmp_path, *, dirty=False):
    _, work, root = started(python_exe, tmp_path)
    ledger = read(root / 'delivery.json')
    ledger['roster'].update(review_strategy='partition', reviewers=2)
    save(root / 'delivery.json', ledger)
    (work / 'src/z').mkdir()
    for i in range(26):
        (work / ('src' if i < 13 else 'src/z') / f'file{i:02}.py').write_text(f'value = {i}\n')
    if not dirty:
        commit(work)
    run = tmp_path / 'run'
    summary = payload(mdf(python_exe, 'review-packet', '--repo', str(work), '--output-dir', str(run)))['result']
    assert len(summary['files']) == 2 and 'diff' not in summary
    return work, run


def answer(packet, hint=False):
    row = shard(packet)
    row['packet_sha256'] = packet['packet_sha256']
    if hint:
        row['handoff_digest']['boundary_hints'] = ['src/file00.py:1']
    return row


def boundary(packet):
    versions = {p: v['comparisons'] for p, v in packet['contracts'].items()}
    checks = [checked(e, versions) for e in packet['boundaries']]
    return dict(packet_sha256=packet['packet_sha256'], id='boundary', rules_sha256=packet['rules_sha256'], checks=checks,
                executed=True, independence_degraded=False, findings=[], previous_findings=[], incomplete=[])


def adjudicate(exe, repo, run, key):
    return payload(mdf(exe, 'review-packet', '--repo', str(repo), '--output-dir', str(run),
                       '--stage', 'adjudicate', '--accept', key))['result']


def from_packet(packet, key, path, cause=''):
    versions = {item['path']: item['comparisons'] for item in packet['slot']['items']}
    return issue(dict(versions=versions), key, path, cause=cause)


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


def test_dirty_start_and_snapshot_drift(python_exe, tmp_path):
    repo, run = make_run(python_exe, tmp_path, dirty=True)
    for key in ('r1', 'r2'):
        save(run / f'reports/{key}.json', answer(read(run / f'shard-{key}.json')))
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
            row['findings'].append(from_packet(read(run / 'shard-r1.json'), 'r1-r1-f1', 'src/file00.py'))
        save(run / f'reports/{key}.json', row)
    assert not payload(stage(python_exe, repo, run))['result']['boundary_required']
    adjudicate(python_exe, repo, run, 'r1-r1-f1')
    tip = sha(repo)
    (repo / 'src/file00.py').write_text('fixed = True\n')
    if unrelated:
        (repo / 'src/other.py').write_text('unexpected = True\n')
    commit(repo)
    assert record(python_exe, repo, run).returncode
    repair = run / 'repair'
    attempted = mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(repair), '--against', tip, '--single-incremental')
    if unrelated:
        assert attempted.returncode and '无关改动' in attempted.stderr and not repair.exists()
        return
    payload(attempted)
    packet = read(repair / 'shard-r1.json')
    assert len(packet['assigned_previous_findings']) == 1 and not (repair / 'shard-r2.json').exists()
    save(repair / 'reports/r1.json', answer(packet))
    assert not payload(stage(python_exe, repo, repair))['result']['boundary_required']
    (repo / 'changes/unreleased/service-health/code-review.md').write_text('# 终稿\n')
    commit(repo)
    result = record(python_exe, repo, run)
    assert payload(result)['result']['recorded'] and load(repo, 'code_review') == sha(repo)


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
    assert 'diff' not in packet and packet['slot']['items'][0]['comparisons'][0]['after']['size'] == 100001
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
    assert packet['slot']['paths'] == [] and packet['commit_evidence']['merges'][0]['commit'] == tip
    save(run / 'reports/r1.json', answer(packet))
    assert payload(stage(python_exe, repo, run))['result']['boundary_required']
    assert read(run / 'boundary-packet.json')['boundaries'][0]['kind'] == 'integration_interaction'


def test_accepted_local_round_replays_old_seam_after_clear(python_exe, tmp_path):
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
    assert mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(followup), '--against', 'HEAD~1').returncode
    payload(mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(followup)))
    packet = read(followup / 'shard-r1.json')
    assert packet['slot']['paths'] == ['src/file00.py'] and packet['left'] == tip and packet['round_number'] == 2
    save(followup / 'reports/r1.json', answer(packet))
    assert payload(stage(python_exe, repo, followup))['result']['boundary_required']
    assert record(python_exe, repo, followup).returncode and load(repo, 'code_review') == tip
    save(followup / 'reports/boundary.json', boundary(read(followup / 'boundary-packet.json')))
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
    packet = read(run / 'shard-r1.json')
    reviewer = answer(packet)
    reviewer['handoff_digest']['boundary_hints'] = ['src/other.py:1']
    edge, = packet['boundaries']
    assert (edge['contract'], edge['source_path'], edge['target_path']) == ('schemas/api.proto', 'src/check.py', 'lib/peer.py')
    versions = {i['path']: i['comparisons'] for i in packet['slot']['items']}
    key = 'r1-r1-f1'
    check, = reviewer['boundary_checks']
    check.update(result='finding', finding_ids=[key], evidence='src/handler.py:1')
    check['locations'].append(point('src/handler.py', versions['src/handler.py'][0]))
    finding = issue(dict(versions=versions), key, 'src/handler.py', edge=edge['boundary_id'])
    finding['anchors'].append(dict(path='src/root.py', comparison=1, boundary_id=''))
    reviewer['findings'].append(finding)
    save(run / 'reports/r1.json', reviewer)
    assert not payload(stage(python_exe, repo, run))['result']['boundary_required']
    adjudicate(python_exe, repo, run, key)
    tip = sha(repo)
    (repo / fix).write_text('fixed\n')
    commit(repo)
    repair = run / 'repair'
    against = tip[:10] if fix == 'schemas/api.proto' else tip
    attempted = mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(repair), '--against', against, '--single-incremental')
    if fix not in ('schemas/api.proto', 'src/root.py'):
        assert attempted.returncode and not repair.exists()
        return
    payload(attempted)
    save(repair / 'reports/r1.json', answer(read(repair / 'shard-r1.json')))
    assert payload(stage(python_exe, repo, repair))['result']['boundary_required']
    page = read(repair / 'boundary-packet.json')
    row = boundary(page)
    if page['assigned_previous_findings']:
        location = point(fix, page['contracts'][fix]['comparisons'][0])
        row['previous_findings'] = [dict(id=key, state='resolved', evidence=fix + ':1', locations=[location])]
    save(repair / 'reports/boundary.json', row)
    assert payload(record(python_exe, repo, run))['result']['recorded']


@pytest.mark.parametrize('rename', [True, False])
def test_shard_repair_exact_move_or_referenced_root(python_exe, tmp_path, rename):
    repo, run = make_run(python_exe, tmp_path)
    for key in ('r1', 'r2'):
        row = answer(read(run / f'shard-{key}.json'))
        if key == 'r1':
            row['findings'].append(from_packet(read(run / 'shard-r1.json'), 'r1-r1-f1', 'src/file00.py', 'src/file01.py'))
        save(run / f'reports/{key}.json', row)
    adjudicate(python_exe, repo, run, 'r1-r1-f1')
    if rename:
        (repo / 'src/file00.py').rename(repo / 'src/renamed.py')
    else:
        (repo / 'src/file01.py').write_text('fixed\n')
    commit(repo)
    repair = run / 'repair'
    payload(mdf(python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(repair), '--against', 'HEAD~1', '--single-incremental'))
    save(repair / 'reports/r1.json', answer(read(repair / 'shard-r1.json')))
    assert not payload(stage(python_exe, repo, repair))['result']['boundary_required']
    (repo / 'changes/unreleased/service-health/code-review.md').write_text('# 终稿\n')
    commit(repo)
    assert payload(record(python_exe, repo, run))['result']['recorded']
