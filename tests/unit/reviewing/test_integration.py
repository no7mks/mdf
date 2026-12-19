"""合流分组、两阶段复核与完整 JSON 预算。"""
from dataclasses import replace

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.reviewing.boundaries import pages
from mdf_core.reviewing.capacity import serialized
from support_review import version, point
from mdf_core.reviewing.interaction import interaction_groups, members
from mdf_core.reviewing.packet_files import aggregate_pages, page_index, LIMIT
from mdf_core.reviewing.report import findings, validate_boundary, empty_boundary
from test_sharding import config


def fixture(edges, assigned, indexes=None):
    plan = dict(independent_boundary_ids=[e['boundary_id'] for e in edges], boundaries=edges,
                mode='standard', slots=[dict(model=None)], round_number=2, indexes=indexes or {},
                assigned_previous_findings={'boundary': assigned}, plan_sha256=digest(edges))
    return dict(review_plan=plan, review_base='a' * 40, review_head='b' * 40, policy_ref='b' * 40, rules={}, versions={'src/new': [version('')]}, rules_sha256='r')


def receipt(ctx, page):
    row = empty_boundary(ctx)
    row.update(executed=True, packet_sha256=page['packet_sha256'], page_index=page['page_index'])
    row['checks'] = [dict(boundary_id=k, locations=[point('src/new', version(''))], finding_ids=[], result='ok', evidence='src/new:1') for k in page['expected_boundary_ids']]
    row['previous_findings'] = [dict(id=f['id'], state='resolved', locations=[point('src/new', version(''))], evidence='src/new:1') for f in page['assigned_previous_findings']]
    return row


@pytest.mark.parametrize('edge_count,old_count', [(0, 0), (1, 0), (0, 2), (1, 2)])
def test_paged_old_only_and_mixed(edge_count, old_count):
    edges = [dict(boundary_id=str(i), slots=[]) for i in range(edge_count)]
    old = [dict(id=f'r1-boundary-f{i+1}', evidence='a' * 70000, untouched_path=False) for i in range(old_count)]
    ctx = fixture(edges, old)
    batch = pages(ctx, [], 'a' * 64)
    if not edge_count + old_count:
        assert batch == []
        validate_boundary(ctx, empty_boundary(ctx), [], [])
        return
    assert len(batch) == max(edge_count, old_count)
    assert all(serialized(p) <= LIMIT and p['total_pages'] == len(batch) for p in batch)
    assert serialized(page_index(ctx, batch)) <= LIMIT
    rows = [receipt(ctx, page) for page in batch]
    rows[-1]['independence_degraded'] = True
    summary = aggregate_pages(ctx, batch, rows)
    assert summary['executed'] and summary['independence_degraded'] and len(summary['checks']) == edge_count
    assert len(summary['previous_findings']) == old_count
    for wrong in [rows[:-1], rows + rows, [dict(rows[0], packet_sha256='bad'), *rows[1:]], [dict(rows[0], executed=False), *rows[1:]]]:
        with pytest.raises(MDFError):
            aggregate_pages(ctx, batch, wrong)
    if old_count:
        assert rows[-1]['checks'] == []
        rows[-1]['previous_findings'] = rows[0]['previous_findings']
        with pytest.raises(MDFError):
            aggregate_pages(ctx, batch, rows)
        old[0]['evidence'] *= 2
        with pytest.raises(MDFError, match='超限'):
            pages(ctx, [], 'b' * 64)


def test_large_interaction_graph_and_exact_anchor(tmp_path):
    cfg = config(tmp_path, {'a': ['a/**'], 'b': ['b/**'], 'c': ['c/**'], 'd': ['d/**']})
    cfg.modules['a'] = replace(cfg.get('a'), depends_on=('b',))
    cfg.modules['b'] = replace(cfg.get('b'), depends_on=('c',))
    paths = [f'{"目录"*45}/{i:04}.py' for i in range(1000)]
    interaction = dict(upstream=['c/' + p for p in paths] + ['d/no-peer'], branch_paths=['a/' + p for p in paths])
    indexes = {}
    edges, primary = interaction_groups(cfg, interaction, 'a' * 40, 'b' * 40, indexes)
    assert set(primary) == set(interaction['upstream'])
    assert all(serialized(edge) <= 65536 for edge in edges)
    ctx = fixture(edges, [], indexes)
    for edge in edges:
        group, peers = members(ctx['review_plan'], edge)
        assert bool(peers) == (group != ['d/no-peer'])
        assert not peers or sum(peer['count'] for peer in peers) == 1000
    key = edges[0]['boundary_id']
    row = dict(empty_boundary(ctx), executed=True)
    path = edges[0]['interaction']['block']['first']
    for evidence in [path + ':1', 'a' * 40 + ':' + path]:
        row['checks'] = [dict(boundary_id=key, locations=[], finding_ids=[], evidence=evidence, result='ok')]
        validate_boundary(ctx, row, [key], [])
    for evidence in ['abcdef0', 'other/' + path + ':1', 'a:1', 'd/no-peer:1']:
        row['checks'][0]['evidence'] = evidence
        with pytest.raises(MDFError):
            validate_boundary(ctx, row, [key], [])
    handoff = dict(slot_id='r1', handoff_digest=dict(boundary_hints=['a:1'], exported_changes=[]))
    assert [k for page in pages(ctx, [handoff]) for k in page['expected_boundary_ids']][:-1] == [e['boundary_id'] for e in edges]


def test_old_item_resolution():
    rows = [dict(path=k, kind=k) for k in ['reference', 'required_zero', 'changed']]
    ctx = dict(paths=[r['path'] for r in rows], review_plan=dict(round_number=2, classification=dict(paths=rows), contract_changes=['api/file']))
    old = dict(id='r1-r1-f1', untouched_path=True)
    for path in ['reference', 'required_zero', 'suffix/changed', 'changed', 'api/file']:
        ctx['versions'] = {path: [version(path)]}
        row = dict(previous_findings=[dict(id=old['id'], state='resolved', locations=[point(path, version(path))], evidence=path + ':1')], findings=[])
        if path in ('changed', 'api/file'):
            findings(ctx, row, 'r1', [old])
        else:
            with pytest.raises(MDFError):
                findings(ctx, row, 'r1', [old])


def test_guarded_zero_and_exact_finding_route(tmp_path, monkeypatch):
    from mdf_core.reviewing import classification
    from mdf_core.reviewing.incremental_route import route
    from mdf_core.execution.modules import IgnoreRule
    cfg = config(tmp_path, {'root': ['src/**'], 'overlap': ['src/overlap/**']})
    cfg.modules['root'] = replace(cfg.get('root'), contracts=('external.api',), ignore=(IgnoreRule('src/ignored', '排除'),))
    cases = {'src/overlap/x': 'ambiguous_owner', 'src/ignored': 'ignored', 'external.api': 'contract', 'unowned': 'unowned',
             'src/shared': 'shared', 'src/old': 'previous_finding', 'src/moved': 'previous_finding', 'src/local': 'insufficient_evidence'}
    paths = sorted(cases)
    interaction = dict(upstream=[p for p in paths if p != 'src/local'], branch_paths=['src/shared'], files=['src/shared'])
    review = dict(interaction=interaction)
    previous = dict(reviewers=[dict(id='r1', boundary_checks=[], findings=[dict(path='src/old', id='r1-r1-f1')])],
                    boundary_review=dict(id='boundary', findings=[dict(path='unowned', id='r1-boundary-f1')], checks=[]))
    prior = dict(plan_sha256='abc', exact_moves={'src/old': 'src/moved'})
    monkeypatch.setattr(classification, 'source_modules', lambda *_: (cfg, ''))
    monkeypatch.setattr(classification, 'rule_paths', lambda *_: set())
    monkeypatch.setattr(classification, 'sources', lambda *_: {p: ['upstream_restore'] for p in paths})
    rows = {p: dict(before=None, after=None, diff_bytes=0) for p in paths}
    direct, edges, fields = classification.classify(tmp_path, 'a', 'b', cfg, review, paths, rows, set(), False, {'target_ref_oids': {}}, True, previous, prior)
    assert direct == paths
    for item in fields['classification']['paths']:
        assert cases[item['path']] in item['reasons']
    plan = dict(**fields, independent_boundary_ids=[], boundaries=edges, contract_changes=['api.proto'], slots=[dict(slot_id='r1', paths=paths, modules=['root'])])
    assigned = route(plan, cfg, previous, {})
    assert assigned['r1'][0]['untouched_path'] and assigned['boundary'][0]['untouched_path']


def test_unknown_merge_is_global(tmp_path, monkeypatch):
    from mdf_core.reviewing import git_evidence
    monkeypatch.setattr(git_evidence, 'reachable', lambda *_: set())
    snapshot = dict(merge=None, base='left', head='head')
    review = dict(incoming_commits=[], merges=[dict(resolution_paths=[], resolution_known=False)])
    reasons = git_evidence.sources(tmp_path, snapshot, review, ['a', 'b'], {}, set())
    assert all('unknown_merge' in values for values in reasons.values())


def test_explicit_manual_conclusion_and_exact_unicode_paths():
    from mdf_core.reviewing.history import closed_report
    from mdf_core.reviewing.report import references_path
    text = '# 终稿\n## 结论\n- 通过\n## 已采纳\n- 修复前测试未通过\n## 未解决\n- 无\n'
    assert closed_report(text)
    assert not closed_report(text + '- 仍需修复\n')
    assert not closed_report(text.replace('通过\n##', '不通过\n##', 1))
    assert not closed_report(text.replace('## 已采纳', '## 摘要'))
    assert references_path('见 中文/a.py:1', '中文/a.py', line=True)
    assert not references_path('其他a/b.py:1', 'a/b.py', line=True)
    assert not references_path('其他中文/a.py:1', '中文/a.py', line=True)
    assert not references_path('a/b.py副本:1', 'a/b.py')


@pytest.mark.parametrize('delta', [-1, 0, 1])
@pytest.mark.parametrize('number', [1, 10, 100])
def test_single_boundary_codex_stdin(delta, number):
    from mdf_core.reviewing.dispatch import boundary
    from mdf_core.reviewing.capacity import MAX_BOUNDARY_BYTES
    old = dict(id='r1-boundary-f1', evidence='')
    ctx = fixture([], [old])
    page, = pages(ctx, [])
    def size(body):
        assert f'boundary-f{number}' in boundary(body, number)
        return serialized(body)
    old['evidence'] = 'x' * (MAX_BOUNDARY_BYTES - size(page) + delta)
    if delta > 0:
        with pytest.raises(MDFError) as error:
            pages(ctx, [])
        assert error.value.code == 'review_capacity' and error.value.details['excess'] == delta
    else:
        actual, = pages(ctx, [])
        assert size(actual) == MAX_BOUNDARY_BYTES + delta


@pytest.mark.parametrize('bad', [{}, {'accepted': 'x'}, {'accepted': 3}, {'accepted': [[]]}])
def test_damaged_repair_basis(tmp_path, bad):
    import json
    from mdf_core.reviewing.local_context import accepted_basis
    (tmp_path / 'repair-basis.json').write_text(json.dumps(bad))
    report = dict(reviewers=[], boundary_review=dict(findings=[]))
    with pytest.raises(MDFError) as error:
        accepted_basis(tmp_path, {}, report)
    assert error.value.code == 'invalid_review_report'


def test_dependency_paths_must_be_real_and_owned_by_the_failed_check():
    from mdf_core.reviewing.local_context import repair_paths
    from mdf_core.reviewing.attestation import checks
    edge = dict(kind='module_dependency', source='web', target='core', source_path='web/use.py',
                target_path='.mdf/modules.yaml', boundary_id='edge')
    plan = dict(boundaries=[edge], exact_moves={})
    paths = ['web/use.py', '.mdf/modules.yaml', 'core/other.py', 'core']
    ctx = dict(versions={p: [version(p)] for p in paths}, review_plan=plan)
    check = dict(boundary_id='edge', result='finding', finding_ids=['one'], evidence='web/use.py:1',
                 locations=[point(p, version(p)) for p in paths])
    finding = dict(id='one', path='web/use.py', anchors=[])
    row = dict(id='r1', findings=[finding], boundary_checks=[check])
    checks(ctx, row, [check], ['edge'])
    report = dict(reviewers=[row], boundary_review=dict(id='boundary', checks=[], findings=[]))
    assert repair_paths(plan, report, ['one'], {}) == {'web/use.py'}
    assert repair_paths(plan, report, [], {}) == set()
    finding['path'] = 'core'
    with pytest.raises(MDFError, match='缺少关联'):
        checks(ctx, row, [check], ['edge'])


def test_streamed_blob_measurement_preserves_binary_and_line_boundaries():
    from io import BytesIO
    from mdf_core.reviewing.versions import blob_properties, properties
    class Bounded(BytesIO):
        def read(self, count):
            assert 0 < count <= 65536
            return super().read(count)
    for raw in (b'', b'\0' * 90000, b'x' * 65535 + b'\n', b'\n' * 65536 + b'x', b'a' * 8000 + b'\0'):
        assert blob_properties(Bounded(raw + b'\n'), len(raw)) == properties(raw)


def test_native_against_page_binding_and_raw_schema():
    from mdf_core.reviewing.packet_files import bind_boundary
    ctx = dict(fixture([dict(boundary_id=str(i), evidence='x' * 70000) for i in range(2)], []), mode='against')
    batches = pages(ctx, [])
    assert len(batches) == 2
    rows = []
    for page in batches:
        raw = receipt(ctx, page)
        for key in ('packet_sha256', 'page_index', 'previous_findings'):
            raw.pop(key)
        raw['independence_degraded'] = page['page_index'] == 1
        for field in ('packet_sha256', 'page_index'):
            with pytest.raises(MDFError):
                bind_boundary(ctx, page, dict(raw, **{field: page[field]}), 1)
        bound, number = bind_boundary(ctx, page, raw, 1)
        assert number == 1 and not {'page_index', 'packet_sha256'} & raw.keys()
        rows.append(bound)
    result = aggregate_pages(ctx, batches, rows)
    assert result['independence_degraded'] and result['checks'] == [row['checks'][0] for row in rows]
    assert not {'packet_sha256', 'page_index', 'previous_findings'} & result.keys()
    for bad in (rows[::-1], rows[:1], [rows[0], dict(rows[1], packet_sha256='bad')]):
        with pytest.raises(MDFError):
            aggregate_pages(ctx, batches, bad)


@pytest.mark.parametrize('slot', ['r1', 'boundary'])
def test_touched_resolution_uses_verified_location(slot):
    ctx = fixture([], [])
    old = dict(id=f'r1-{slot}-f1', path='src/new', untouched_path=False)
    location = dict(point(old['path'], version('')), line=7)
    item = dict(id=old['id'], state='resolved', evidence='第七行现已拒绝重复提交。', locations=[location])
    row = dict(previous_findings=[item], findings=[])
    assert not findings(ctx, row, slot, [old])

    for missing in ('无法查证。', ' 尚未核实 ', '未能验证'):
        with pytest.raises(MDFError, match='修复证据'):
            findings(ctx, dict(row, previous_findings=[dict(item, evidence=missing)]), slot, [old])
    item['evidence'] = '重复请求未能写入第二条记录，唯一键已生效。'
    assert not findings(ctx, row, slot, [old])
    for change in (dict(id='r1-r2-f1'), dict(evidence='  '), dict(evidence='src/new:7', locations=[]),
                   dict(state='reopened'), dict(state='not_applicable')):
        with pytest.raises(MDFError):
            findings(ctx, dict(row, previous_findings=[dict(item, **change)]), slot, [old])
    for change in (dict(path='src/unknown'), dict(object_id='f' * 40), dict(comparison=2), dict(layer='staged'),
                   dict(side='before'), dict(line=51), dict(attributes='forged')):
        bad = dict(item, evidence='src/new:7', locations=[location, dict(location, **change)])
        with pytest.raises(MDFError):
            findings(ctx, dict(row, previous_findings=[bad]), slot, [old])

    ctx['paths'] = [old['path']]
    with pytest.raises(MDFError):
        findings(ctx, row, slot, [dict(old, path='src/elsewhere', untouched_path=True)])


def test_untouched_reopen_and_unrelated_resolution():
    from support_review import issue
    ctx = fixture([], [])
    old = dict(issue(ctx, 'r1-r1-f1', 'src/new', cause='src/fix.py'), untouched_path=True)
    ctx['paths'] = ['src/fix.py', 'src/other.py']
    ctx['versions'].update({p: [version(p)] for p in ctx['paths']})
    ctx['review_plan']['slots'] = [dict(slot_id='r1', items=[dict(path=p, comparisons=ctx['versions'][p]) for p in ctx['paths']])]
    item = dict(id=old['id'], state='reopened', evidence='src/new:1', locations=[point('src/new', version(''))])
    row = dict(previous_findings=[item], findings=[issue(ctx, old['id'], 'src/new', cause='src/fix.py')], boundary_checks=[])
    assert findings(ctx, row, 'r1', [old]) == {old['id']}
    item.update(state='resolved', evidence='src/fix.py:1', locations=[point('src/fix.py', version(''))])
    row['findings'] = []
    assert not findings(ctx, row, 'r1', [old])
    for evidence in ('src/new:1', 'src/other.py:1'):
        item['evidence'] = evidence
        with pytest.raises(MDFError, match='untouched_path'):
            findings(ctx, row, 'r1', [old])

    item['locations'] = [point('src/other.py', version(''))]
    with pytest.raises(MDFError, match='untouched_path'):
        findings(ctx, row, 'r1', [old])
