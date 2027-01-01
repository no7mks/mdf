"""复核状态、裁定、规则身份及 UTF-8 容量边界。"""
from copy import deepcopy

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.adjudication import outcome, summaries
from mdf_core.reviewing.boundaries import pages
from mdf_core.reviewing.capacity import MAX_BOUNDARY_BYTES, MAX_OWNER_BYTES, MAX_PACKET_BYTES, enforce, serialized
from mdf_core.reviewing.context import rules_fingerprint, fingerprint
from mdf_core.reviewing.light_context import RED_LINES
from mdf_core.reviewing.local_context import shard_packet
from mdf_core.reviewing.packet_files import page_index
from mdf_core.reviewing.prepare import local
from mdf_core.reviewing.prompts import boundary_prompt, opening, protocol, reviewer_prompt
from mdf_core.reviewing.report import findings
from support_delivery import local_repo
from test_integration import fixture


def accepted(key, level):
    return dict(id=key, decision='accepted', needs_reproduction=False, impact_priority=level,
                impact_basis='消费方已有回退', reason='只有可选标签受影响', disposition='follow_up', evidence=['src/tag.py:2'])


def local_fields(item, original):
    return dict(item, reproduction='static', reproduction_result='静态证据，未构造红测',
                processing_priority=min(3, original + 1))


def report_for(old, state, item, evidence):
    row = dict(previous_findings=[dict(id=old['id'], state=state, evidence=evidence)], findings=[old])
    return dict(reviewers=[row], boundary_review=dict(previous_findings=[], findings=[]), adjudications=[item], closures=[])


def test_summary_limit_and_mixed_dispositions():
    item = accepted('r1-r1-f1', 2)
    report = dict(adjudications=[item])
    item['reason'] += 'x' * (512 - serialized(summaries(report)[item['id']]))
    assert serialized(summaries(report)[item['id']]) == 512
    item['reason'] += 'x'
    with pytest.raises(MDFError, match='513 B'):
        summaries(report)


@pytest.mark.parametrize('level', [2, 3])
@pytest.mark.parametrize('state', ['deferred', 'reopened'])
def test_prior_follow_up_can_pass_when_deferred_or_reopened(level, state):
    key = 'r1-r1-f1'
    old = dict(id=key, priority=1, path='src/tag.py', line=2, trigger='无标签', evidence='src/tag.py:2', impact='局部')
    prior = accepted(key, level)
    plan = dict(parent_adjudications={'r1': {key: prior}}, round_number=2)
    ctx = dict(review_plan=plan)
    item = accepted(key, level)
    row = dict(previous_findings=[dict(id=key, state=state, evidence='src/tag.py:2 新调用方有回退')], findings=[old])
    report = dict(reviewers=[row], boundary_review=dict(previous_findings=[], findings=[]), adjudications=[item], closures=[])
    assert findings(ctx, row, 'r1', [old]) == ({key} if state == 'reopened' else set())
    assert outcome(plan, report) == 'pass'
    item.update(disposition='must_fix', reason='本轮要求保留标签')
    assert outcome(plan, report) == 'changes_requested'
    if state == 'deferred':
        for invalid in (None, dict(prior, decision='rejected'), dict(prior, impact_priority=1),
                        dict(prior, disposition='must_fix'), dict(prior, needs_reproduction=True)):
            plan['parent_adjudications']['r1'][key] = invalid
            with pytest.raises(MDFError, match='父轮'):
                findings(ctx, row, 'r1', [old])


@pytest.mark.parametrize('local', [False, True])
@pytest.mark.parametrize('level', [2, 3])
@pytest.mark.parametrize('disposition', ['follow_up', 'disproved'])
def test_reopened_p2_p3_can_follow_up_or_disprove(local, level, disposition):
    key = 'r1-r1-f1'
    old = dict(id=key, priority=level, path='src/tag.py', line=2, trigger='无标签', evidence='src/tag.py:2', impact='局部')
    if disposition == 'follow_up':
        item = dict(accepted(key, level), impact_basis='', reason='调用未扩大，继续延期')
        expected = 'pass'
    else:
        item = dict(id=key, decision='rejected', needs_reproduction=False, impact_priority=None, impact_basis='',
                    reason='调用方保证非空，原触发不成立', disposition='disproved', evidence=['src/tag.py:2'])
        expected = 'pass'
    if local:
        item = local_fields(item, level)
    plan = dict(parent_adjudications={'r1': {key: accepted(key, level)}}, round_number=2)
    report = report_for(old, 'reopened', item, 'src/tag.py:2 文档未重述，调用未扩大')
    assert outcome(plan, report, local=local) == expected
    assert report['adjudications'][0]['disposition'] == disposition
    assert report['adjudications'][0]['reason'] and report['adjudications'][0]['evidence']


@pytest.mark.parametrize('local', [False, True])
@pytest.mark.parametrize('level', [0, 1])
def test_reopened_actual_p0_p1_must_fix(local, level):
    key = 'r1-r1-f1'
    old = dict(id=key, priority=level, path='src/tag.py', line=2, trigger='无标签', evidence='src/tag.py:2', impact='主路径失败')
    item = dict(accepted(key, level), impact_basis='', disposition='follow_up', reason='试图延期')
    if local:
        item = local_fields(item, level)
    plan = dict(parent_adjudications={'r1': {}}, round_number=2)
    report = report_for(old, 'reopened', item, 'src/tag.py:2 主路径仍失败')
    with pytest.raises(MDFError, match='高影响不能待跟进'):
        outcome(plan, report, local=local)
    item.update(disposition='must_fix', reason='实际高影响必须修复')
    assert outcome(plan, report, local=local) == 'changes_requested'


def test_cannot_close_accepted_finding_without_owner_counterevidence():
    key = 'r1-r1-f1'
    plan = dict(parent_adjudications={'r1': {key: accepted(key, 2)}})
    previous = [dict(id=key, state='not_applicable', evidence='src/a:1 不适用')]
    report = dict(reviewers=[], boundary_review=dict(previous_findings=previous, findings=[]), closures=[], adjudications=[])
    with pytest.raises(MDFError, match='反证核实'):
        outcome(plan, report, local=True)
    report['closures'] = [dict(id=key, evidence=['src/caller:2'], reason='唯一调用方保证非空，原触发条件不成立')]
    assert outcome(plan, report, local=True) == 'pass'


def test_rule_identity_and_packet_text(tmp_path, monkeypatch):
    from mdf_core.foundation import constants
    repo = local_repo(tmp_path)
    ctx = local(repo, 'HEAD', force=True)
    slot, = ctx['review_plan']['slots']
    rules = ctx['rules']
    original = rules['mdf']
    before = rules_fingerprint(rules)
    light = fingerprint([rules, RED_LINES])
    packet = shard_packet(repo, ctx, slot)
    checked = {}
    assert shard_packet(repo, ctx, slot, checked=checked) == packet
    for modified in (original.replace('白盒', '静态'), original + '改动'):
        changed = deepcopy(ctx)
        changed['rules']['mdf'] = modified
        assert rules_fingerprint(changed['rules']) == before
        assert fingerprint([changed['rules'], RED_LINES]) != light
        updated = shard_packet(repo, changed, slot)
        assert shard_packet(repo, changed, slot, checked=checked) == updated
        assert packet['packet_sha256'] != updated['packet_sha256']
        assert (serialized(updated) == serialized(packet)) == (len(modified) == len(original))
    monkeypatch.setattr(constants, 'PROTOCOL_VERSION', constants.PROTOCOL_VERSION + 1)
    assert rules_fingerprint(rules) != before
    assert fingerprint([rules, RED_LINES]) == light


def test_boundary_exact_bytes_index_and_large_item():
    key = 'r1-boundary-f1'
    item = dict(id=key, evidence='src/tag.py:2')
    ctx = fixture([], [item])
    ctx['review_plan']['parent_adjudications']['boundary'] = summaries(dict(adjudications=[accepted(key, 2)]))
    prompt = boundary_prompt(2, 1)
    limit = MAX_BOUNDARY_BYTES - len(prompt.encode())
    item['evidence'] += 'x' * (limit - serialized(pages(ctx, [])[0]))
    batch = pages(ctx, [])
    assert serialized(batch[0]) == limit and batch[0]['parent_adjudications'][key]['id'] == key
    item['evidence'] += 'x'
    with pytest.raises(MDFError, match=key):
        pages(ctx, [])
    batch *= 2
    size = serialized(page_index(ctx, batch))
    ctx['hub_overhead'] = dict(boundary_index=MAX_BOUNDARY_BYTES - size)
    assert 'pages' in page_index(ctx, batch)
    ctx['hub_overhead']['boundary_index'] += 1
    assert 'pages_sha256' in page_index(ctx, batch)


@pytest.mark.parametrize('limit,prompt', [(MAX_OWNER_BYTES, protocol('Findings 与裁定')),
                                          (MAX_PACKET_BYTES, reviewer_prompt(2, 'r1')), (MAX_BOUNDARY_BYTES, boundary_prompt(2, 1))],
                         ids=['owner', 'shard', 'boundary'])
def test_prompt_and_stdin_share_byte_budget(limit, prompt):
    body = dict(text='源')
    available = limit - len(prompt.encode())
    body['text'] += 'x' * (available - serialized(body))
    enforce(body, available)
    body['text'] += 'x'
    with pytest.raises(MDFError, match='超限'):
        enforce(body, available)
    assert '最严苛' not in prompt
    if '-boundary-f' in prompt:
        assert opening('code-review') in prompt


@pytest.mark.parametrize('count', [9, 99])
def test_boundary_prompt_growth_after_first_page(count):
    from mdf_core.reviewing.packet_files import validate_page
    from test_integration import receipt
    old = [dict(id=f'r1-boundary-f{i}', evidence='x' * size, untouched_path=False)
           for i, size in enumerate((70000, 70000, 50000), 1)]
    ctx = fixture([], old)
    _, second = pages(ctx, [])
    limit = MAX_BOUNDARY_BYTES - len(boundary_prompt(2, 1).encode())
    old[-1]['evidence'] += 'x' * (limit - serialized(second))
    batch = pages(ctx, [])
    row = receipt(ctx, batch[0])
    row.pop('packet_sha256')
    row.pop('page_index')
    row['findings'] = [dict(id=f'r2-boundary-f{i}', path='src/tag.py', line=1, trigger='缺值', impact='异常',
                            evidence='src/tag.py:1', priority=2) for i in range(1, count + 1)]
    start = validate_page(ctx, row, batch[0], 1)
    assert start == count + 1
    assert serialized(batch[1]) + len(boundary_prompt(2, start).encode()) <= MAX_BOUNDARY_BYTES
    assert [f for page in batch for f in page['assigned_previous_findings']] == old


@pytest.mark.parametrize('location', ['src/tag.py:2', 'src/tag.py:2-4', 'src/tag.py:2–4', 'src/tag.py:2 - 4'])
def test_deferred_location_alone_is_not_a_reason(location):
    key = 'r1-r1-f1'
    item = dict(id=key, path='src/tag.py', line=2, priority=2, trigger='缺值', impact='只有日志', evidence='src/tag.py:2')
    plan = dict(parent_adjudications={'r1': {key: accepted(key, 2)}}, round_number=2)
    row = dict(previous_findings=[dict(id=key, state='deferred', evidence=location)], findings=[item])
    with pytest.raises(MDFError, match='延后须说明理由'):
        findings(dict(review_plan=plan), row, 'r1', [item])
    for text in (location + ' 仅影响日志', '仅影响日志，见' + location):
        row['previous_findings'][0]['evidence'] = text
        assert findings(dict(review_plan=plan), row, 'r1', [item]) == set()


@pytest.mark.parametrize('start', [10, 100])
def test_indivisible_later_page_uses_actual_prompt_size(start):
    from mdf_core.reviewing.boundaries import enforce_page
    old = [dict(id=f'r1-boundary-f{i}', evidence='x' * 70000) for i in (1, 2)]
    ctx = fixture([], old)
    available = MAX_BOUNDARY_BYTES - len(boundary_prompt(2, start).encode())
    old[1]['evidence'] += 'x' * (available - serialized(pages(ctx, [])[1]))
    _, second = pages(ctx, [])
    assert serialized(second) == available
    enforce_page(second, available)
    old[1]['evidence'] += 'x'
    with pytest.raises(MDFError, match=f"r1-boundary-f2 超限，需要 {available + 1} B，可用 {available} B"):
        enforce_page(pages(ctx, [])[1], available)


def test_replayed_boundary_isolated_and_rechecks_contract_and_budget():
    path = 'schemas/api.proto'
    ctx = fixture([dict(boundary_id='edge', kind='contract_change', contract=path)], [])
    ctx['contract_diffs'][path] = 'old'
    checked = {}

    def replay():
        page, = pages(ctx, [], 'stamp', checked=checked)
        return page

    original = pages(ctx, [], 'stamp')
    for _ in range(2):
        page = replay()
        assert page == original[0]
        page['contracts'][path] = 'mutated'
        page['expected_boundary_ids'].clear()
    assert replay() == original[0]
    ctx['contract_diffs'][path] = 'new'
    assert replay()['contracts'][path] == 'new'
    assert replay()['packet_sha256'] != original[0]['packet_sha256']
    ctx['hub_overhead'] = dict(boundary=MAX_BOUNDARY_BYTES)
    with pytest.raises(MDFError, match='超限'):
        replay()
