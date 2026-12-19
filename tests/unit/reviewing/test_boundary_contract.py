"""边界页的规则、精确归属和因果回执。"""
import json

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.reviewing import dispatch
from mdf_core.reviewing.boundaries import pages
from mdf_core.reviewing.capacity import MAX_BOUNDARY_BYTES, serialized
from mdf_core.reviewing.packet_files import bind_boundary
from mdf_core.reviewing.report import empty_boundary, schema, validate_boundary
from support_review import issue, point, version
from test_integration import fixture


def test_each_page_binds_all_rules_and_charges_hub_once():
    ctx = fixture([dict(boundary_id='edge', slots=[])], [dict(id='old', evidence='x' * 56000)])
    ctx['rules'] = dict(mdf='规范', project={'content': '引号"' * 8400}, agents='约束', modules='模块')
    ctx['hub_overhead'] = {'boundary': 8192}
    # 单个旧项加规则及外壳已超限，即使另起一页也不能派发。
    with pytest.raises(MDFError) as overflow:
        pages(ctx, [])
    details = overflow.value.details
    assert details['excess'] == details['actual'] + 8192 - MAX_BOUNDARY_BYTES > 0

    # 两个可独立容纳的单元须拆页，不能省略规则或重复扣除外壳。
    ctx['review_plan']['boundaries'][0]['evidence'] = 'y' * 35000
    ctx['review_plan']['assigned_previous_findings']['boundary'][0]['evidence'] = 'x' * 54000
    batches = pages(ctx, [])
    assert len(batches) == 2
    assert batches[1]['boundaries'] == [] and batches[1]['assigned_previous_findings']
    for page in batches:
        assert page['rules'] == ctx['rules'] and serialized(page) + 8192 <= MAX_BOUNDARY_BYTES
        assert page['packet_sha256'] == digest({k: v for k, v in page.items() if k != 'packet_sha256'})
    ctx['rules'] = dict(ctx['rules'], mdf='修订')
    assert all(a['packet_sha256'] != b['packet_sha256'] for a, b in zip(batches, pages(ctx, []), strict=True))
    ctx['rules']['project']['content'] = '界' * 45000
    with pytest.raises(MDFError) as exc:
        pages(ctx, [])
    assert exc.value.code == 'review_capacity' and exc.value.details['reserve'] == 8192


def group():
    names = ['lib/a.py']
    key = digest(names)
    edge = dict(kind='integration_interaction', boundary_id='block', slots=[],
                interaction=dict(left='a' * 40, head='b' * 40, block=dict(paths_sha256=key), peers=[]))
    ctx = fixture([edge], [], {key: names})
    ctx['versions']['lib/a.py'] = [version('lib/a.py')]
    return ctx


@pytest.mark.parametrize('against', [False, True])
def test_cross_file_finding_requires_group_and_target(against):
    ctx = group()
    if against:
        ctx['mode'] = 'against'
    key = 'r2-boundary-f1'
    row = dict(empty_boundary(ctx), executed=True, findings=[issue(ctx, key, 'src/new', edge='block')])
    member, target = [point(p, ctx['versions'][p][0]) for p in ('lib/a.py', 'src/new')]
    check = dict(boundary_id='block', result='finding', finding_ids=[key], locations=[member, target],
                 evidence='生产方已更改字段，调用方第 1 行仍使用原名。')
    row['checks'] = [check]

    def verify():
        validate_boundary(ctx, row, ['block'], [])

    verify()
    check['locations'] = [member]
    with pytest.raises(MDFError, match='检查与发现缺少关联'):
        verify()
    check.update(evidence='lib/a.py:1', locations=[target])
    with pytest.raises(MDFError, match='交互证据不属于当前组'):
        verify()
    for bad in (dict(member, object_id='wrong'), dict(member, layer='staged'), dict(member, line=999)):
        check['locations'] = [bad, target]
        with pytest.raises(MDFError):
            verify()
    check['locations'] = [member, target]
    for bad in (dict(path='lib/a.py', comparison=1, boundary_id='block'),
                dict(path='lib/a.py', comparison=1, boundary_id=''), dict(path='', comparison=1, boundary_id='block'),
                dict(path='', comparison=0, boundary_id='foreign')):
        row['findings'][0]['anchors'] = [bad]
        with pytest.raises(MDFError):
            verify()


def test_metadata_and_merge_evidence_are_not_interchangeable():
    ctx = group()
    edge = ctx['review_plan']['boundaries'][0]
    layer = ctx['versions']['lib/a.py'][0]
    layer['after'].update(binary=True)
    layer['review_mode'] = 'metadata_only'
    check = dict(boundary_id='block', result='ok', finding_ids=[], locations=[point('lib/a.py', layer)], evidence='已比对二进制属性')
    row = dict(empty_boundary(ctx), executed=True, checks=[check])
    validate_boundary(ctx, row, ['block'], [])
    check['locations'][0]['attributes'] = ''
    with pytest.raises(MDFError):
        validate_boundary(ctx, row, ['block'], [])
    edge['interaction'] = dict(commit='b' * 40)
    check.update(locations=[point('lib/a.py', layer)], evidence='bbbbbbb')
    with pytest.raises(MDFError, match='完整 merge OID'):
        validate_boundary(ctx, row, ['block'], [])
    check['evidence'] = 'b' * 40
    validate_boundary(ctx, row, ['block'], [])


def test_boundary_instructions_schema_and_unfinished(tmp_path):
    ctx = group()
    ctx['mode'] = 'against'
    page, = pages(ctx, [])
    path = tmp_path / 'boundary-packet.json'
    path.write_text(json.dumps(page))
    for prompt in (dispatch.native(path)['instructions'], dispatch.boundary(page, 1, index_dir=tmp_path)):
        assert str(tmp_path) in prompt and 'index-' in prompt
        assert 'comparison=0' in prompt and 'path=""' in prompt and 'finding_ids' in prompt
        assert 'reopened' in prompt and 'incomplete' in prompt
    for independent in (False, True):
        defs = schema(independent, 'boundary_review')['$defs']
        assert 'comparison' in defs['finding']['properties']['anchors']['description']
        assert 'finding_ids' in defs['boundary_check']['properties']['locations']['description']
    row = dict(empty_boundary(ctx), executed=True, incomplete=['冻结对象读取失败'],
               checks=[dict(boundary_id='block', result='ok', locations=[], evidence='lib/a.py:1', finding_ids=[])])
    with pytest.raises(MDFError):
        bind_boundary(ctx, page, row, 1)
