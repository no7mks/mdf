"""容量、内聚性、路径隔离与路由的不变量。"""
import random
from dataclasses import replace

import pytest

from mdf_core.execution.modules import ModulesConfig, load_modules
from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.boundaries import graph, obligations, pages
from mdf_core.reviewing.capacity import MAX_BOUNDARY_BYTES, serialized
from support_review import version, point, synthetic
from mdf_core.reviewing.incremental_route import route
from mdf_core.reviewing.sharding import plan_review
from mdf_test_support import copy_fixture


def config(tmp_path, mapping):
    seed = load_modules(copy_fixture(tmp_path / 'fixture')).get('default')
    return ModulesConfig({m: replace(seed, name=m, sourceset=tuple(patterns)) for m, patterns in mapping.items()})


def rows(paths, *, lines=1, size=100, binary=False):
    return {p: dict(added=lines, deleted=0, diff_bytes=size, is_binary=binary, diff_sha256='patch-' + p) for p in paths}


@pytest.mark.parametrize('count,lines,size', [(2, 501, 100), (26, 1, 100), (2, 1, 32769), (101, 600, 100)])
def test_deterministic_replication_and_single(tmp_path, count, lines, size):
    cfg = config(tmp_path, {'core': ['src/**']})
    paths = [f'src/sub/{"x"*120}/pkg{i // 20}/file{i:03}.py' for i in range(count)]
    stats = rows(paths, lines=lines, size=size)
    roster = dict(reviewers=3, review_strategy='replicate', models={'code-review': 'Alpha, Beta'})
    result = plan_review(paths, cfg, stats, {}, roster=roster)
    random.Random(64).shuffle(paths)
    assert plan_review(paths, cfg, stats, {}, roster=roster) == result
    assert result['mode'] == 'standard'
    assert [s['model'] for s in result['slots']] == ['Alpha', 'Beta', 'Alpha']
    assert all(s['paths'] == sorted(paths) for s in result['slots'])
    assert len(plan_review(paths, cfg, stats, {}, roster=roster, single=True)['slots']) == 1
    assert len(plan_review(paths, cfg, stats, {}, max_shards=2)['slots']) <= 2
    stats[paths[0]]['diff_sha256'] = 'other'
    assert plan_review(paths, cfg, stats, {}, roster=roster) != result


def test_exact_capacity_binary_and_fixed_overhead():
    paths = [str(i) for i in range(25)]
    stats = rows(paths, lines=40, size=2621)
    stats['0']['diff_bytes'] += 11
    cfg = ModulesConfig()
    result = plan_review(paths, cfg, stats, dict(mdf='规' * 50000))
    assert result['size']['diff_bytes'] == 65536
    assert result['size']['fixed_overhead_bytes'] > 150000 and result['mode'] == 'standard'
    with pytest.raises(MDFError, match='超限'):
        plan_review(paths, cfg, stats, dict(mdf='规' * 150000))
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
    stats['pkg/lock'].update(diff_bytes=65537, hunks=[])
    plan = plan_review(paths, cfg, stats, {}, roster=dict(reviewers=20, review_strategy='partition'))
    assert plan['shared_overlaps'] == {'app/shared': ['app', 'peer'], 'src/lib/key': ['app', 'lib']}
    assert [s['buckets'][0] for s in plan['slots']] == ['module:lib', 'module:app', 'shared:app+peer', '_unowned', '_unowned']
    assert plan['slots'][-1]['diff_bytes'] == 65537
    edges = graph(plan, cfg, [], {'src/code': 'src/lib/key'}, {'unknown_merges': ['abc']}, None, None)
    assert {e['kind'] for e in edges} == {'module_dependency', 'shared_overlap', 'cross_shard_move', 'integration_interaction'}
    plan['boundaries'] = edges
    plan['independent_boundary_ids'] = [e['boundary_id'] for e in edges]
    previous = dict(reviewers=[dict(id='r3', findings=[dict(path='src/code', id='a'), dict(path='src/code', id='b'),
                                                       dict(path='other', id='c')])], boundary_review=dict(id='boundary', findings=[]))
    routed = route(plan, cfg, previous, {'src/code': 'src/lib/key'})
    assert [f['id'] for f in routed['r1']] == ['a', 'b']
    assert routed['boundary'][0]['untouched_path']
    previous['boundary_review']['findings'].append(dict(id='a', path='elsewhere'))
    with pytest.raises(MDFError, match='重复'):
        route(plan, cfg, previous, {})


def test_boundary_pointer_budget():
    edges = [dict(kind='contract_change', slots=['r1'], contract='x.proto', source='X' * 2048, boundary_id=str(i)) for i in range(90)]
    plan = dict(mode='sharded', left='a', head='b', independent_boundary_ids=[e['boundary_id'] for e in edges], boundaries=edges,
                slots=[dict(model='first')], assigned_previous_findings={'boundary': []}, round_number=1)
    ctx = dict(review_plan=plan, review_base='a', review_head='b', policy_ref='c', rules={}, rules_sha256='r', versions={'x.proto': [version('x.proto')]})
    rows = [dict(slot_id='r1', handoff_digest=dict(boundary_hints=['api:1'], exported_changes=['api:3']))]
    batches = pages(ctx, rows)
    assert len(batches) >= 2 and all(serialized(p) <= MAX_BOUNDARY_BYTES and 'x' * 10000 not in str(p) for p in batches)
    assert [b for p in batches for b in p['expected_boundary_ids']] == [str(i) for i in range(90)] + ['hint:r1:0', 'export:r1:0']
    assert not obligations(dict(boundaries=[], mode='standard', independent_boundary_ids=[]), rows)


def test_many_hints_on_shared_edge_are_paged_without_loss():
    names = [f'r{i}' for i in range(1, 11)]
    edge = dict(boundary_id='b01-test', slots=names, kind='module_dependency', source='app', target='api')
    plan = dict(mode='sharded', independent_boundary_ids=['b01-test'], boundaries=[edge], slots=[dict(model=None)], assigned_previous_findings={'boundary': []}, round_number=2)
    ctx = dict(review_plan=plan, review_base='a', review_head='b', policy_ref='c', rules={}, rules_sha256='r', versions={})
    reports = [dict(slot_id=name, handoff_digest=dict(boundary_hints=['审' * 240] * 30, exported_changes=[])) for name in names]
    batches = pages(ctx, reports)
    assert len(batches) > 1 and all(serialized(p) <= MAX_BOUNDARY_BYTES for p in batches)
    assert [e for page in batches for e in page['boundaries']] == obligations(plan, reports)


def test_evidence_and_handoff_limits():
    from mdf_core.reviewing.report import validate_slot
    from support_review import shard
    slot = dict(slot_id='r1', shard_id='full', paths=['src/fix.py'])
    old = dict(id='r1-r2-f1', path='other.py', untouched_path=True)
    from mdf_core.reviewing.local_context import shard_packet
    plan = dict(round_number=2, slots=[slot], assigned_previous_findings={'r1': []}, boundaries=[], left='a', head='b', plan_sha256='p', integration={})
    ctx = synthetic(dict(review_plan=plan, paths=slot['paths'], rules={}, rules_sha256='rules'))
    plan['assigned_previous_findings']['r1'] = [old]
    row = shard(shard_packet(None, ctx, slot))
    ctx['versions']['other.py'] = [version('other.py')]
    row['previous_findings'][0]['locations'] = [point('other.py', version('other.py'))]
    with pytest.raises(MDFError, match='untouched_path'):
        validate_slot(ctx, slot, row)
    row['previous_findings'][0].update(evidence='src/fix.py:42', locations=[point('src/fix.py', version('src/fix.py'))])
    validate_slot(ctx, slot, row)
    for bad in (['x'] * 31, ['x' * 241], ['  ']):
        row['handoff_digest']['exported_changes'] = bad
        with pytest.raises(MDFError, match='handoff_digest'):
            validate_slot(ctx, slot, row)
    row['handoff_digest']['exported_changes'] = []
    from support_review import issue
    row['findings'] = [issue(ctx, 'r1-r1-f2', 'src/fix.py')]
    with pytest.raises(MDFError, match='轮次'):
        validate_slot(ctx, slot, row)


@pytest.mark.parametrize('consumer_changed', [True, False], ids=['sibling', 'unchanged-consumer'])
def test_single_delta_rechecks_module_boundary(tmp_path, consumer_changed):
    cfg = config(tmp_path, {'api': ['api/**'], 'core': ['core/**'], 'other': ['other/**']})
    cfg.modules['api'] = replace(cfg.get('api'), depends_on=('core',))
    paths = ['core/c.py', 'api/a.py' if consumer_changed else 'other/x.py']
    prior = plan_review(paths, cfg, rows(paths, lines=501), {}, max_shards=2)
    prior['boundaries'] = graph(prior, cfg, [], {}, None, None, None)
    edge, = prior['boundaries']
    prior['independent_boundary_ids'] = [edge['boundary_id']]
    assert edge['kind'] == 'module_dependency' and len(edge['slots']) == (2 if consumer_changed else 1)
    reviewers = [dict(slot_id=s['slot_id'], boundary_checks=[], handoff_digest=dict(boundary_hints=[], exported_changes=[])) for s in prior['slots']]
    if consumer_changed:
        reviewers[1]['handoff_digest']['boundary_hints'] = ['api/a.py:1']
    checks = [dict(boundary_id=e['boundary_id'], result='ok') for e in obligations(prior, reviewers)]
    previous = dict(reviewers=reviewers, boundary_review=dict(executed=True, checks=checks, findings=[]))
    delta = ['api/b.py' if consumer_changed else 'api/client.py']
    plan = plan_review(delta, cfg, rows(delta), {}, single=True)
    assert plan['mode'] == 'standard'
    edges = graph(plan, cfg, [], {}, None, previous, prior)
    assert edge['boundary_id'] in {e['boundary_id'] for e in edges}
    assert len(edges) == (2 if consumer_changed else 1)


def test_untouched_boundary_resolved_by_external_contract():
    from mdf_core.reviewing.report import validate_boundary
    old = dict(id='r1-boundary-f1', path='client/read.py', untouched_path=True)
    ctx = dict(paths=[], versions={'schemas/api.proto': [version('')]}, rules_sha256='rules',
               review_plan=dict(round_number=2, boundaries=[], contract_changes=['schemas/api.proto']))
    row = dict(id='boundary', rules_sha256='rules', executed=True, independence_degraded=False, findings=[], incomplete=[],
               checks=[dict(boundary_id='edge', result='ok', locations=[], finding_ids=[], evidence='见schemas/api.proto:1已修复')],
               previous_findings=[dict(id=old['id'], state='resolved', locations=[point('schemas/api.proto', version(''))],
                                       evidence='schemas/api.proto:1 aligned with client/read.py:1')])
    validate_boundary(ctx, row, ['edge'], [old])


def test_chinese_evidence_and_exact_path_boundaries():
    from mdf_core.reviewing.report import anchored, findings
    old = dict(id='r1-r1-f1', untouched_path=True)
    ctx = dict(paths=['src/fix.py'], versions={'src/fix.py': [version('')]}, review_plan=dict(round_number=2))
    item = dict(id=old['id'], state='resolved', locations=[point('src/fix.py', version(''))])
    row = dict(previous_findings=[item], findings=[])
    assert anchored('已在abcdef0修复') and anchored('见HEAD:src/fix.py')
    assert not anchored('xabcdef0z')
    for evidence in ('已在src/fix.py:42修复', '见 src/fix.py:42已修复'):
        item['evidence'] = evidence
        findings(ctx, row, 'r1', [old])
    for evidence in ('my_src/fix.py:42', 'other/src/fix.py:42', '无锚点', 'src/fix.py:42bad'):
        item['evidence'] = evidence
        item['locations'][0]['path'] = evidence.partition(':')[0]
        with pytest.raises(MDFError):
            findings(ctx, row, 'r1', [old])


@pytest.mark.parametrize('count,lines,size', [(26, 26, 100), (2, 1001, 5000), (2, 2, 65537), (26, 1001, 65537), (800, 1000000, 8000000)])
def test_thresholds_never_expand_requests_or_duplicate_history(count, lines, size):
    cfg = ModulesConfig()
    paths = [f'm{i}/file.py' for i in range(count)]
    stats = rows(paths, lines=0, size=0)
    stats[paths[0]].update(added=lines, diff_bytes=size)
    replica = dict(review_strategy='replicate', reviewers=2)
    plan = plan_review(paths, cfg, stats, {}, roster=replica)
    assert len(plan['slots']) == 2 and all(s['paths'] == sorted(paths) for s in plan['slots'])
    previous = dict(reviewers=[dict(id='r1', findings=[dict(path=paths[0], id='old')])], boundary_review=dict(findings=[]))
    assigned = route(plan, cfg, previous, {})
    assert len(assigned['r1']) == 1 and not assigned['r2'] and not assigned['boundary']
    for options in ({}, dict(single=True, roster=replica), dict(max_shards=1)):
        assert len(plan_review(paths, cfg, stats, {}, **options)['slots']) == 1
    for options in (dict(max_shards=3), dict(roster=dict(review_strategy='partition', reviewers=3))):
        slots = plan_review(paths, cfg, stats, {}, **options)['slots']
        assert len(slots) == min(3, count) and sorted(p for s in slots for p in s['paths']) == sorted(paths)
    zero = rows(paths, lines=0, binary=True, size=0)
    assert len(plan_review(paths, cfg, zero, {}, max_shards=2**62)['slots']) == count
