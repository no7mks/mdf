"""容量、内聚性、路径隔离与路由的不变量。"""
import random
from dataclasses import replace

import pytest

from mdf_core.execution.modules import ModulesConfig, load_modules
from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.boundaries import graph, obligations, pages
from mdf_core.reviewing.capacity import MAX_BOUNDARY_BYTES, hunks, serialized
from mdf_core.reviewing.incremental_route import route
from mdf_core.reviewing.sharding import plan_review
from mdf_test_support import copy_fixture


def config(tmp_path, mapping):
    seed = load_modules(copy_fixture(tmp_path / 'fixture')).get('default')
    return ModulesConfig({m: replace(seed, name=m, sourceset=tuple(patterns)) for m, patterns in mapping.items()})


def rows(paths, *, lines=1, size=100, binary=False):
    return {p: dict(added=lines, deleted=0, diff_bytes=size, is_binary=binary, diff_sha256='patch-' + p) for p in paths}


@pytest.mark.parametrize('count,lines,size', [(2, 501, 100), (26, 1, 100), (2, 1, 32769), (101, 600, 100)])
def test_deterministic_capacity_and_waiver(tmp_path, count, lines, size):
    cfg = config(tmp_path, {'core': ['src/**']})
    paths = [f'src/sub/{"x"*120}/pkg{i // 20}/file{i:03}.py' for i in range(count)]
    stats = rows(paths, lines=lines, size=size)
    roster = dict(reviewers=3, review_strategy='replicate', models={'code-review': 'Alpha, Beta'})
    result = plan_review(paths, cfg, stats, {}, roster=roster)
    random.Random(64).shuffle(paths)
    assert plan_review(paths, cfg, stats, {}, roster=roster) == result
    assert result['mode'] == 'standard' and not result['auto_switched']
    slots = result['slots']
    assert [s['model'] for s in slots] == ['Alpha', 'Beta', 'Alpha']
    assert all(s['shard_id'] == 'full' and not s['within_capacity'] and s['paths'] == sorted(paths) for s in slots)
    split = plan_review(paths * 2, cfg, stats, {}, roster=dict(roster, review_strategy='partition'))
    assert len({s['shard_id'] for s in split['slots']}) == len(split['slots']) == min(3, count)
    assert sorted(p for s in split['slots'] for p in s['paths']) == sorted(paths)
    assert all(s['paths'] for s in split['slots'])
    waived = plan_review(paths, cfg, stats, {}, roster=roster, waive=True)
    assert waived['capacity_waived'] and len(waived['slots']) == 3 and waived['mode'] == 'standard'
    for solo in (plan_review(paths, cfg, stats, {}), plan_review(paths, cfg, stats, {}, roster=roster, single=True)):
        assert solo['mode'] == 'standard' and [s['paths'] for s in solo['slots']] == [sorted(paths)]
    stats[paths[0]]['diff_sha256'] = 'other'
    assert plan_review(paths, cfg, stats, {}, roster=roster) != result


def test_exact_capacity_binary_and_fixed_overhead():
    paths = [str(i) for i in range(25)]
    stats = rows(paths, lines=40, size=2621)
    stats['0']['diff_bytes'] += 11
    cfg = ModulesConfig()
    result = plan_review(paths, cfg, stats, dict(mdf='规' * 50000))
    assert not result['size']['over_capacity'] and result['size']['diff_bytes'] == 65536
    assert result['size']['fixed_overhead_bytes'] > 150000 and result['mode'] == 'standard'
    with pytest.raises(MDFError, match='超限'):
        plan_review(paths, cfg, stats, dict(mdf='规' * 100000))
    binary = rows([str(i) for i in range(200)], lines=0, binary=True)
    result = plan_review(binary, cfg, binary, {})
    assert result['size']['text_files'] == 0 and result['size']['files'] == 200 and result['mode'] == 'standard'
    assert plan_review([], cfg, {}, {})['mode'] == 'skip'
    assert plan_review([], cfg, {}, {}, roster=dict(reviewers=3), required=True)['size']['reviewers'] == 1


def test_buckets_moves_dfs_oversized_and_order(tmp_path):
    cfg = config(tmp_path, {'app': ['app/**', 'src/**'], 'lib': ['src/lib/**'], 'peer': ['app/**']})
    cfg.modules['app'] = replace(cfg.get('app'), depends_on=('lib',))
    paths = ['app/shared', 'src/lib/key', 'src/code', 'ci.sh', 'pkg/lock']
    stats = rows(paths)
    stats['pkg/lock'].update(diff_bytes=65537)
    plan = plan_review(paths, cfg, stats, {}, roster=dict(reviewers=20, review_strategy='partition'))
    assert plan['shared_overlaps'] == {'app/shared': ['app', 'peer'], 'src/lib/key': ['app', 'lib']}
    assert [s['buckets'][0] for s in plan['slots']] == ['module:lib', 'module:app', 'shared:app+peer', '_unowned', '_unowned']
    assert plan['slots'][-1]['oversized_single_file'] and not plan['slots'][-1]['within_capacity']
    edges = graph(plan, cfg, [], {'src/code': 'src/lib/key'}, {'unknown_merges': ['abc']})
    assert {e['kind'] for e in edges} == {'module_dependency', 'shared_overlap', 'cross_shard_move', 'integration_interaction'}
    plan['boundaries'] = edges
    previous = dict(reviewers=[dict(id='r3', findings=[dict(path='src/code', id='a'), dict(path='src/code', id='b'),
                                                       dict(path='other', id='c')])], boundary_review=dict(id='boundary', findings=[]))
    routed = route(plan, cfg, previous, {'src/code': 'src/lib/key'})
    assert [f['id'] for f in routed['r1']] == ['a', 'b']
    assert routed['boundary'][0]['untouched_path']
    previous['boundary_review']['findings'].append(dict(id='a', path='elsewhere'))
    with pytest.raises(MDFError, match='重复'):
        route(plan, cfg, previous, {})


def test_same_module_partition_binary_and_unchanged_dependency(tmp_path):
    cfg = config(tmp_path, {'core': ['src/**'], 'api': ['api/**']})
    cfg.modules['api'] = replace(cfg.get('api'), depends_on=('core',))
    paths = [f'src/{i}' for i in range(5)]
    stats = rows(paths, binary=True, lines=0)
    plan = plan_review(paths * 2, cfg, stats, {}, roster=dict(review_strategy='partition', reviewers=3))
    assert sorted(len(s['paths']) for s in plan['slots']) == [1, 2, 2]
    assert sorted(p for s in plan['slots'] for p in s['paths']) == paths
    plan['boundaries'] = graph(plan, cfg, [], {}, None)
    edge, = plan['boundaries']
    assert edge['kind'] == 'module_dependency' and edge['slots'] == ['r1', 'r2', 'r3']
    reviewers = [dict(slot_id=s['slot_id'], handoff_digest=dict(boundary_hints=[s['paths'][0]], exported_changes=[])) for s in plan['slots']]
    assert [e['boundary_id'] for e in obligations(plan, reviewers)] == [edge['boundary_id'], 'hint:r1:0', 'hint:r2:0', 'hint:r3:0']


def test_hunks_and_boundary_budget():
    diff = '@@ -1 +1 @@\n-' + 'x' * 190000 + '\n+y\n@@ -5 +5 @@\n-a\n+b\n'
    assert hunks(diff)[0]['long_lines'][0]['window_bytes'] == 8192
    assert hunks(diff)[1]['offset'] == diff.index('@@ -5')
    edges = [dict(kind='contract_change', slots=['r1'], contract='x.proto', source='X' * 2048, boundary_id=str(i)) for i in range(90)]
    plan = dict(mode='standard', boundaries=edges, slots=[dict(model='first')], parent_adjudications={'boundary': {}},
                assigned_previous_findings={'boundary': []}, round_number=1)
    ctx = dict(review_plan=plan, review_base='a', review_head='b', policy_ref='c', rules_sha256='r', contract_diffs={'x.proto': diff})
    rows = [dict(slot_id='r1', handoff_digest=dict(boundary_hints=['api:1'], exported_changes=['api:3']))]
    batches = pages(ctx, rows)
    assert len(batches) >= 2 and all(serialized(p) <= MAX_BOUNDARY_BYTES and 'x' * 10000 not in str(p) for p in batches)
    assert [b for p in batches for b in p['expected_boundary_ids']] == [str(i) for i in range(90)] + ['hint:r1:0']
    assert [e['boundary_id'] for e in obligations(dict(boundaries=[], mode='standard'), rows)] == ['hint:r1:0']


def test_many_hints_on_shared_edge_are_paged_without_loss():
    names = [f'r{i}' for i in range(1, 11)]
    edge = dict(boundary_id='b01-test', slots=names, kind='module_dependency', source='app', target='api')
    plan = dict(mode='sharded', boundaries=[edge], slots=[dict(model=None)], parent_adjudications={'boundary': {}},
                assigned_previous_findings={'boundary': []}, round_number=2)
    ctx = dict(review_plan=plan, review_base='a', review_head='b', policy_ref='c', rules_sha256='r', contract_diffs={})
    reports = [dict(slot_id=name, handoff_digest=dict(boundary_hints=['审' * 240] * 30, exported_changes=[])) for name in names]
    batches = pages(ctx, reports)
    assert len(batches) > 1 and all(serialized(p) <= MAX_BOUNDARY_BYTES for p in batches)
    assert [e for page in batches for e in page['boundaries']] == obligations(plan, reports)


def test_evidence_and_handoff_limits():
    from mdf_core.reviewing.report import validate_slot
    from support_review import shard
    slot = dict(slot_id='r1', shard_id='full', paths=['src/fix.py'])
    old = dict(id='r1-r2-f1', path='other.py', untouched_path=True)
    plan = dict(round_number=2, assigned_previous_findings={'r1': [old]})
    ctx = dict(review_plan=plan, paths=slot['paths'], rules_sha256='rules')
    row = shard(slot, 'rules', assigned=[old])
    with pytest.raises(MDFError, match='untouched_path'):
        validate_slot(ctx, slot, row)
    row['previous_findings'][0]['evidence'] = 'src/fix.py:42'
    validate_slot(ctx, slot, row)
    for bad in (['x'] * 31, ['x' * 241], ['  ']):
        row['handoff_digest']['exported_changes'] = bad
        with pytest.raises(MDFError, match='handoff_digest'):
            validate_slot(ctx, slot, row)
    row['handoff_digest']['exported_changes'] = []
    row['findings'] = [dict(id='r1-r1-f2', path='src/fix.py', priority=2, line=1, evidence='src/fix.py:1', trigger='调用', impact='缺少字段')]
    with pytest.raises(MDFError, match='轮次'):
        validate_slot(ctx, slot, row)


@pytest.mark.parametrize('consumer_changed', [True, False], ids=['sibling', 'unchanged-consumer'])
def test_single_delta_does_not_inherit_module_boundary(tmp_path, consumer_changed):
    cfg = config(tmp_path, {'api': ['api/**'], 'core': ['core/**'], 'other': ['other/**']})
    cfg.modules['api'] = replace(cfg.get('api'), depends_on=('core',))
    paths = ['core/c.py', 'api/a.py' if consumer_changed else 'other/x.py']
    prior = plan_review(paths, cfg, rows(paths, lines=501), {}, roster=dict(reviewers=2, review_strategy='partition'))
    prior['boundaries'] = graph(prior, cfg, [], {}, None)
    edge, = prior['boundaries']
    assert edge['kind'] == 'module_dependency' and len(edge['slots']) == (2 if consumer_changed else 1)
    reviewers = [dict(slot_id=s['slot_id'], handoff_digest=dict(boundary_hints=[], exported_changes=[])) for s in prior['slots']]
    if consumer_changed:
        reviewers[1]['handoff_digest']['boundary_hints'] = ['api/a.py:1']
    checks = [dict(boundary_id=e['boundary_id'], result='ok') for e in obligations(prior, reviewers)]
    assert len(checks) == (2 if consumer_changed else 1)
    delta = ['api/b.py' if consumer_changed else 'api/client.py']
    plan = plan_review(delta, cfg, rows(delta), {}, single=True)
    assert plan['mode'] == 'standard'
    assert graph(plan, cfg, [], {}, None) == []


def test_untouched_boundary_resolved_by_external_contract():
    from mdf_core.reviewing.report import validate_boundary
    old = dict(id='r1-boundary-f1', path='client/read.py', untouched_path=True)
    ctx = dict(paths=[], rules_sha256='rules', review_plan=dict(round_number=2, contract_changes=['schemas/api.proto']))
    row = dict(id='boundary', rules_sha256='rules', executed=True, independence_degraded=False, findings=[], incomplete=[],
               checks=[dict(boundary_id='edge', result='ok', evidence='见schemas/api.proto:1已修复')],
               previous_findings=[dict(id=old['id'], state='resolved', evidence='schemas/api.proto:1 aligned with client/read.py:1')])
    validate_boundary(ctx, row, ['edge'], [old])


def test_chinese_evidence_and_exact_path_boundaries():
    from mdf_core.reviewing.report import anchored, findings
    old = dict(id='r1-r1-f1', untouched_path=True)
    ctx = dict(paths=['src/fix.py'], review_plan=dict(round_number=2))
    item = dict(id=old['id'], state='resolved')
    row = dict(previous_findings=[item], findings=[])
    assert anchored('已在abcdef0修复') and anchored('见HEAD:src/fix.py')
    assert not anchored('xabcdef0z')
    for evidence in ('已在src/fix.py:42修复', '见 src/fix.py:42已修复'):
        item['evidence'] = evidence
        findings(ctx, row, 'r1', [old])
    for evidence in ('my_src/fix.py:42', 'other/src/fix.py:42', '无锚点', 'src/fix.py:42bad'):
        item['evidence'] = evidence
        with pytest.raises(MDFError):
            findings(ctx, row, 'r1', [old])


@pytest.mark.parametrize('strategy', ['partition', 'replicate'])
@pytest.mark.parametrize('trigger', ['export', 'static', 'hint', 'old'])
def test_export_checks_only_for_sharded_slots(tmp_path, strategy, trigger):
    cfg = config(tmp_path, {'core': ['src/**']})
    paths = ['src/a.py', 'src/b.py']
    plan = plan_review(paths, cfg, rows(paths), {}, roster=dict(reviewers=2, review_strategy=strategy))
    plan.update(boundaries=graph(plan, cfg, [], {}, None), round_number=2, parent_adjudications={'boundary': {}},
                assigned_previous_findings={'boundary': []})
    assert not plan['boundaries']
    expected = []
    reports = [dict(slot_id=s['slot_id'], handoff_digest=dict(exported_changes=[], boundary_hints=[])) for s in plan['slots']]
    reports[1]['handoff_digest']['exported_changes'] = ['src/b.py:1 changed type']
    if trigger == 'static':
        plan['boundaries'].append(dict(boundary_id='static'))
        expected.append('static')
    if trigger == 'hint':
        reports[0]['handoff_digest']['boundary_hints'].append('src/a.py:1 unresolved consumer')
        expected.append('hint:r1:0')
    if trigger == 'old':
        plan['assigned_previous_findings']['boundary'].append(dict(id='r1-boundary-f1'))
    if strategy == 'partition':
        expected.append('export:r2:0')
    ctx = dict(review_plan=plan, review_base='a', review_head='b', policy_ref='b', rules_sha256='r', contract_diffs={})
    batch = pages(ctx, reports)
    assert bool(batch) == bool(expected or trigger == 'old')
    assert [key for page in batch for key in page['expected_boundary_ids']] == expected


def test_id_origin_and_exact_path_win_over_previous_recipient(tmp_path):
    cfg = config(tmp_path, {'core': ['src/**']})
    paths = ['src/a.py', 'src/b.py']
    plan = plan_review(paths, cfg, rows(paths), {}, roster=dict(reviewers=2, review_strategy='partition'))
    ordinary = ['r1-r1-f1', 'r0-boundary-f1', 'r1-boundary-f01', 'r1-boundary-f1x']
    previous = dict(reviewers=[dict(id='r1', findings=[dict(id='r12-boundary-f2', path=paths[0])])],
                    boundary_review=dict(id='boundary', findings=[dict(id=k, path='src/original.py') for k in ordinary]))
    previous['boundary_review']['findings'].extend([dict(id='r2-r2-f3', path='src/old.py'), dict(id='r2-r2-f4', path='outside.py')])
    assigned = route(plan, cfg, previous, {'src/original.py': paths[1]})
    assert [f['id'] for f in assigned['boundary']] == ['r12-boundary-f2', 'r2-r2-f4']
    assert [f['id'] for f in assigned['r2']] == ordinary
    assert all(f['current_path'] == paths[1] and not f['untouched_path'] for f in assigned['r2'])
    assert [f['id'] for f in assigned['r1']] == ['r2-r2-f3'] and assigned['r1'][0]['untouched_path']


def test_standard_transitive_consumers_require_current_hint(tmp_path):
    cfg = config(tmp_path, {name: [name + '/**'] for name in 'bad'})
    for name, dep in [('b', 'a'), ('a', 'd')]:
        cfg.modules[name] = replace(cfg.get(name), depends_on=(dep,))
    paths = ['b/input.py']
    plan = plan_review(paths, cfg, rows(paths), {})
    plan['boundaries'] = graph(plan, cfg, [], {}, None)
    row = dict(slot_id='r1', handoff_digest=dict(exported_changes=['b/input.py:1 new argument'], boundary_hints=[]))
    assert not obligations(plan, [row])
    row['handoff_digest']['boundary_hints'].append('b/input.py:1 configuration may reach D')
    assert [e['boundary_id'] for e in obligations(plan, [row])] == ['hint:r1:0']
