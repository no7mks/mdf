"""合流分组、两阶段复核与完整 JSON 预算。"""
from dataclasses import replace

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.reviewing.boundaries import pages
from mdf_core.reviewing.capacity import serialized
from mdf_core.reviewing.classification import dimensions
from mdf_core.reviewing.interaction import interaction_groups, members
from mdf_core.reviewing.packet_files import aggregate_pages, page_index, LIMIT
from mdf_core.reviewing.report import findings, validate_boundary, empty_boundary
from test_sharding import config


def fixture(edges, assigned, indexes=None):
    plan = dict(boundaries=edges, mode='standard', slots=[dict(model=None)], round_number=2, indexes=indexes or {},
                parent_adjudications={'boundary': {}},
                assigned_previous_findings={'boundary': assigned}, plan_sha256=digest(edges))
    return dict(review_plan=plan, review_base='a' * 40, review_head='b' * 40, policy_ref='b' * 40, contract_diffs={}, rules_sha256='r')


def receipt(ctx, page):
    row = empty_boundary(ctx)
    row.update(executed=True, packet_sha256=page['packet_sha256'], page_index=page['page_index'])
    row['checks'] = [dict(boundary_id=k, result='ok', evidence='src/new:1') for k in page['expected_boundary_ids']]
    row['previous_findings'] = [dict(id=f['id'], state='resolved', evidence='src/new:1') for f in page['assigned_previous_findings']]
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
        row['checks'] = [dict(boundary_id=key, evidence=evidence, result='ok')]
        validate_boundary(ctx, row, [key], [])
    for evidence in ['abcdef0', 'other/' + path + ':1', 'a:1', 'd/no-peer:1']:
        row['checks'][0]['evidence'] = evidence
        with pytest.raises(MDFError):
            validate_boundary(ctx, row, [key], [])
    handoff = dict(slot_id='r1', handoff_digest=dict(boundary_hints=['a:1'], exported_changes=[]))
    assert [k for page in pages(ctx, [handoff]) for k in page['expected_boundary_ids']][:-1] == [e['boundary_id'] for e in edges]


def test_dimensions_and_old_item_resolution():
    limits = dict(diff_lines=1000, text_files=25, diff_bytes=65536)
    assert not dimensions(limits)
    for key in limits:
        assert dimensions({**limits, key: limits[key] + 1}) == [key]
    assert dimensions({k: n + 1 for k, n in limits.items()}) == list(limits)
    rows = [dict(path=k, kind=k) for k in ['reference', 'required_zero', 'changed']]
    ctx = dict(paths=[r['path'] for r in rows], review_plan=dict(round_number=2, classification=dict(paths=rows), contract_changes=['api/file']))
    old = dict(id='r1-r1-f1', untouched_path=True)
    for path in ['reference', 'required_zero', 'suffix/changed', 'changed', 'api/file']:
        row = dict(previous_findings=[dict(id=old['id'], state='resolved', evidence=path + ':1')], findings=[])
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
    previous = dict(reviewers=[dict(id='r1', findings=[dict(path='src/old', id='r1-r1-f1')])],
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
    plan = dict(**fields, boundaries=edges, contract_changes=['api.proto'], slots=[dict(slot_id='r1', paths=paths, modules=['root'])])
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


def test_cumulative_pages_keep_exact_anchors_and_contract_headers():
    edges = []
    for i in range(2):
        path = f'src/api{i}.py'
        item = dict(left='a' * 40, head='b' * 40, coverage_key=digest(i),
                    anchors=[dict(ref='b' * 40, path=path, mode='100755', oid='c' * 40)],
                    origins=[dict(index=i, paths=[path], inputs_sha256='x' * 70000)],
                    contract_diffs={path: '@@ -1 +1 @@\n-old\n+' + 'y' * 65000})
        edges.append(dict(boundary_id='cum:' + digest(item), kind='contract_change', contract=path, slots=['r1'], cumulative=item))
    ctx = fixture(edges, [])
    batch = pages(ctx, [], 'stamp')
    assert len(batch) == 2
    rows = []
    for i, page in enumerate(batch):
        assert serialized(page) <= 128 * 1024
        assert page['expected_boundary_ids'] == [edges[i]['boundary_id']]
        edge, = page['boundaries']
        assert edge['cumulative']['contract_diffs'] == {edge['contract']: ['@@ -1 +1 @@']}
        assert edge['cumulative']['origins'][0]['index'] == i
        row = receipt(ctx, page)
        row['checks'][0]['evidence'] = 'b' * 40 + ':' + edge['contract']
        rows.append(row)
    assert len(aggregate_pages(ctx, batch, rows)['checks']) == 2
    with pytest.raises(MDFError):
        aggregate_pages(ctx, batch, rows[:-1])
    rows[0]['checks'][0]['evidence'] = rows[1]['checks'][0]['evidence']
    with pytest.raises(MDFError, match='累计交互证据'):
        aggregate_pages(ctx, batch, rows)
