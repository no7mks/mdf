"""按原时钟重放独立补审和共享预算。"""
from copy import deepcopy

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.reviewing.recovery_events import apply, replay

B = 'src/B.py'


def event(action, **fields):
    return dict(dict(action=action, yolo=False, head='H', stage='code-review', source_ref=action, time=1), **fields)


def opened(**fields):
    state = replay([])
    initial = dict(session='one', signature='rollback', used=16, same_failure=2, session_used=21, sources='原摘要')
    apply(state, event('open', **dict(initial, **fields)))
    return state


def reserve(state, i=0, **fields):
    args = dict(work=str(i), session='one', signature=str(i))
    apply(state, event('reserve', **dict(args, **fields)))


def test_usage_session_stage_and_signature():
    state = opened()
    with pytest.raises(MDFError, match='stage_budget'):
        reserve(state)
    for total in (16, 15, True, 16.1, '20'):
        with pytest.raises(MDFError):
            apply(state, event('raise', limit=total, message='调额'))
    apply(state, event('raise', limit=20, message='提高到二十'))
    for i in range(4):
        if i == 3:
            with pytest.raises(MDFError, match='session_rework_budget'):
                reserve(state, i)
        reserve(state, i, session='one' if i < 3 else 'two')
        apply(state, event('settle', work=str(i), result='failed'))
        assert state['budgets']['code-review']['used'] == 17 + i
    assert state['sessions'] == {'one': 24, 'two': 1}
    with pytest.raises(MDFError, match='stage_budget'):
        reserve(state, 4, session='three')
    state = opened(used=4, same_failure=9)
    reserve(state, signature='rollback')
    with pytest.raises(MDFError, match='预留'):
        reserve(state, 1, signature='rollback', session='two')
    apply(state, event('settle', work='0', result='failed'))
    with pytest.raises(MDFError, match='same_failure'):
        reserve(state, 1, session='two')


@pytest.mark.parametrize('yolo', [False, True])
def test_baseline_and_cross_stage(yolo):
    state = opened(yolo=yolo, used=4, same_failure=None, lower_bound=2, missing='早期日志缺失')
    attempt = case(state, yolo=yolo)
    apply(state, receipt(attempt))
    with pytest.raises(MDFError, match='次数缺证.*下界'):
        reserve(state, yolo=yolo)
    e = event('baseline', owner_declared_baseline=3, signature='rollback', message='核定三次')
    with pytest.raises(MDFError):
        apply(state, dict(e, owner_declared_baseline=1))
    apply(state, e)
    with pytest.raises(MDFError):
        apply(state, e)
    reserve(state, session='next', yolo=yolo)
    assert state['sessions']['next'] == 0
    apply(state, event('settle', work='0', result='stopped'))
    assert state['budgets']['code-review']['same_failure'] == 3
    reserve(state, 1, signature='rollback', session='fresh', yolo=yolo)
    apply(state, event('settle', work='1', result='failed', yolo=yolo))
    assert state['budgets']['code-review']['same_failure'] == 4
    assert state['sessions'] == {'one': 21, 'next': 0, 'fresh': 1}
    apply(state, event('complete'))
    with pytest.raises(MDFError, match='结束'):
        reserve(state, 2, yolo=yolo)


def case(state, *, allow=True, names=None, yolo=False):
    names = names or [B]
    src = dict(stage='code-review', H='H', owner='main', fixer='dev', run='run', paths=names,
               draft={}, finding='F', boundary='Q', evidence=dict(log_sha256='E'))
    key = digest(src)
    if allow:
        apply(state, event('allow', request=key, input=src, paths=names, message='准修'))
    attempt = event('attempt', number=1, task_id='readonly', attempt=1, reviewer='peer', deadline=10, request=key, yolo=yolo)
    if allow:
        with pytest.raises(MDFError, match='补审许可'):
            apply(deepcopy(state), attempt)
    apply(state, event('look', request=key, input=src, paths=names, message='补审'))
    for person in ('main', 'dev'):
        with pytest.raises(MDFError, match='独立'):
            apply(deepcopy(state), dict(attempt, reviewer=person))
    apply(state, attempt)
    return attempt


def receipt(attempt, opinion='necessary', **fields):
    result = dict(attempt, action='result', outcome='reviewed', time=2, stopped=True, response='原响应',
                  status_ref='记录', opinions={B: dict(decision=opinion, basis='src/B.py:1')})
    return dict(result, **fields)


@pytest.mark.parametrize('decision', ['necessary', 'reject', 'insufficient'])
def test_opinion_does_not_create_budget(decision):
    state = opened(used=7)
    attempt = case(state, allow=False)
    apply(state, receipt(attempt, decision))
    key = attempt['request']
    with pytest.raises(MDFError):
        reserve(state, request=key, adopt={B: '证实'})
    apply(state, event('allow', request=key, paths=[B], message='准修'))
    if decision == 'necessary':
        reserve(state, request=key, adopt={B: '证实'})
    else:
        with pytest.raises(MDFError):
            reserve(state, request=key, adopt={B: '证实'})
    with pytest.raises(MDFError):
        apply(state, dict(attempt, number=2, attempt=2, reviewer='other'))


@pytest.mark.parametrize('second', ['transient', 'reviewed'])
@pytest.mark.parametrize('yolo', [False, True])
def test_attempt_timeout_and_transient(second, yolo):
    state = opened(yolo=yolo)
    attempt = case(state, yolo=yolo)
    retry = dict(attempt, number=2, attempt=2, reviewer='other')
    with pytest.raises(MDFError, match='在途'):
        apply(deepcopy(state), retry)
    failed = receipt(attempt, outcome='transient', reason='crash', opinions={}, no_conclusion=True)
    with pytest.raises(MDFError, match='停写'):
        apply(state, dict(failed, stopped=False))
    apply(state, failed)
    with pytest.raises(MDFError, match='wait_timeout'):
        apply(deepcopy(state), dict(retry, time=10, deadline=999))
    apply(state, event('extend', request=attempt['request'], time=10, deadline=12, message='仅续等两秒'))
    apply(state, dict(retry, time=10))
    apply(state, dict(failed if second == 'transient' else receipt(retry), time=11, number=2, attempt=2, reviewer='other'))
    with pytest.raises(MDFError, match='已达两次'):
        apply(state, dict(retry, number=3, attempt=3, time=11))
    assert state['budgets']['code-review']['used'] == 16 and state['sessions']['one'] == 21


def test_malformed_refusal():
    state = opened()
    attempt = case(state)
    invalid = receipt(attempt, 'reject', outcome='malformed')
    apply(state, invalid)
    for item in [dict(attempt, number=2, attempt=2), dict(receipt(attempt), action='correct'),
                 dict(invalid, action='correct', reviewer='other', outcome='reviewed')]:
        with pytest.raises(MDFError):
            apply(deepcopy(state), item)
    apply(state, dict(invalid, action='correct', outcome='reviewed'))
    assert state['cases'][attempt['request']]['attempts'][0]['opinions'][B]['decision'] == 'reject'


def test_incomplete_refusal_and_input_alias():
    state = opened()
    attempt = case(state, names=[B, 'C'])
    case_data = state['cases'][attempt['request']]
    invalid = receipt(attempt, 'reject', outcome='malformed', opinions={B: dict(decision='reject')})
    apply(state, invalid)
    other = dict(case_data['input'], paths=[B], fixer='renamed')
    key = digest(other)
    apply(state, event('look', input=other, request=key, paths=[B], message='再看'))
    with pytest.raises(MDFError, match='重派'):
        apply(deepcopy(state), dict(attempt, request=key, task_id='another'))
    correction = dict(receipt(attempt, 'reject'), action='correct')
    correction['opinions']['C'] = dict(decision='necessary', basis='C:1')
    with pytest.raises(MDFError):
        apply(deepcopy(state), correction)
    correction['opinions']['C']['decision'] = 'insufficient'
    apply(state, correction)


def test_hub_and_session_reservations():
    state = opened(used=6, session_used=23)
    reserve(state, task_id='h', attempt=1)
    with pytest.raises(MDFError, match='预留'):
        reserve(deepcopy(state), 2)
    with pytest.raises(MDFError, match='task/attempt'):
        reserve(deepcopy(state), 2, session='two', task_id='h', attempt=1)
    settlement = event('settle', work='0', result='failed', task_id='h', attempt=1)
    with pytest.raises(MDFError, match='task/attempt'):
        apply(deepcopy(state), dict(settlement, attempt=2))
    apply(state, settlement)
    assert state['sessions']['one'] == 24
    reserve(state, 2, session='two', task_id='h', attempt=2)


@pytest.mark.parametrize('outcome,decision', [('reviewed', 'reject'), ('reviewed', 'necessary'),
                                              ('malformed', 'necessary'), ('transient', None)])
def test_expired_result_is_evidence_only(outcome, decision):
    state = opened(used=7)
    attempt = case(state)
    key = attempt['request']
    result = receipt(attempt, decision, time=10, outcome=outcome)
    if outcome == 'transient':
        result.update(opinions={}, reason='disconnect', no_conclusion=True, response=None)
    for wrong in (dict(stopped=False), dict(reviewer='other'), dict(attempt=2)):
        with pytest.raises(MDFError):
            apply(deepcopy(state), dict(result, **wrong))
    apply(state, result)
    current = state['cases'][key]
    last, = current['attempts']
    assert last['outcome'] == outcome and last['timed_out'] and current['deadline'] == 10
    if decision:
        assert last['opinions'][B]['decision'] == decision
    if outcome == 'malformed':
        apply(state, dict(result, action='correct', outcome='reviewed', time=11))
    with pytest.raises(MDFError, match='wait_timeout'):
        reserve(deepcopy(state), request=key, adopt={B: '已采纳'})
    retry = dict(attempt, number=2, attempt=2, time=11)
    with pytest.raises(MDFError, match='wait_timeout'):
        apply(deepcopy(state), retry)
    extend = event('extend', request=key, time=11, deadline=15, message='明确续等')
    if outcome == 'transient':
        apply(state, extend)
        apply(state, retry)
        apply(state, receipt(retry, time=12))
        reserve(state, request=key, adopt={B: '仅用第二次及时结论'})
    else:
        with pytest.raises(MDFError):
            apply(state, extend)
    assert state['budgets']['code-review']['used'] == 7


def test_complete_waits_for_stopped_attempt():
    state = opened()
    attempt = case(state)
    other = dict(event('open'), stage='verify', session='one', session_used=21, used=0, signature='v', same_failure=0, sources='日志')
    apply(state, other)
    apply(state, event('complete', stage='verify'))
    for now in (2, 10):
        with pytest.raises(MDFError, match='停写'):
            apply(state, event('complete', time=now))
    apply(state, receipt(attempt, 'reject', time=11))
    apply(state, event('complete', time=12))
    assert state['budgets']['code-review']['complete']


@pytest.mark.parametrize('stage,used,same,shared,reason', [
    ('verify', 8, 9, 12, 'rework_same_failure'),
    ('code-review', 15, 1, 12, 'rework_stage_budget'),
    ('pr', 19, 1, 12, 'rework_stage_budget'),
    ('integrate', 19, 1, 12, 'rework_stage_budget'),
    ('collab-mode', 19, 1, 12, 'rework_stage_budget'),
    ('incremental-integration', 8, 1, 23, 'session_rework_budget'),
])
def test_last_round_and_mode_switch(stage, used, same, shared, reason):
    state = opened(stage=stage, used=used, same_failure=same, session_used=shared)
    slot = dict(stage=stage, signature='rollback')
    reserve(state, **slot)
    with pytest.raises(MDFError, match='预留'):
        reserve(state, 1, **slot)
    passed = deepcopy(state)
    apply(passed, event('settle', stage=stage, result='passed', work='0'))
    assert not passed['active'] and passed['budgets'][stage]['used'] == used and passed['sessions']['one'] == shared
    reserve(passed, 1, **slot)
    for i in range(3):
        apply(state, event('settle', stage=stage, result='failed', work=str(i), yolo=i > 0))
        assert state['budgets'][stage]['used'] == used + i + 1
        assert state['budgets'][stage]['same_failure'] == same + i + 1
        assert state['sessions']['one'] == shared + i + 1
        if i == 0 and reason != 'rework_stage_budget':
            apply(state, event('raise', stage=stage, message='仅提高阶段上限', limit=30))
        with pytest.raises(MDFError, match=reason):
            reserve(state, i + 1, **slot)
        reserve(state, i + 1, **slot, yolo=True)


@pytest.mark.parametrize('used,limit', [(18, 16), (18, 20)])
def test_raise_above_usage_and_limit(used, limit):
    state = opened(used=used, yolo=True)
    if limit == 20:
        apply(state, event('raise', limit=20, message='总额二十'))
    floor = max(used, limit)
    for amount in (floor - 1, floor, True, 21.0, '21'):
        with pytest.raises(MDFError):
            apply(state, event('raise', limit=amount, yolo=True, message='调整'))
    assert state['budgets']['code-review']['limit'] == limit
    apply(state, event('raise', limit=floor + 1, message='调整'))
    reserve(state)
    assert state['budgets']['code-review']['limit'] == floor + 1


@pytest.mark.parametrize('yolo', [False, True])
def test_repair_exclusion(yolo):
    state = opened(used=0)
    attempt = case(state)
    args = dict(request=attempt['request'], adopt={B: '证实'}, yolo=yolo)
    with pytest.raises(MDFError, match='停写'):
        reserve(state, **args)
    apply(state, receipt(attempt))
    with pytest.raises(MDFError, match='准修'):
        reserve(state, **dict(args, adopt={'other': '越权'}))
    reserve(state, task_id='hub', attempt=1, **args)
    with pytest.raises(MDFError, match='已有修复在途'):
        reserve(state, 1, **args)
    with pytest.raises(MDFError, match='work 已预留'):
        reserve(state, yolo=yolo)
    with pytest.raises(MDFError, match='task/attempt'):
        reserve(state, 2, task_id='hub', attempt=1, yolo=yolo)
    reserve(state, 3, yolo=yolo)


@pytest.mark.parametrize('fields', [{}, *[{'yolo': value} for value in (None, 0, 1, 'true', 'false')]])
def test_strict_event_mode(fields):
    e = event('complete')
    del e['yolo']
    e.update(fields)
    with pytest.raises(MDFError, match='yolo'):
        apply(opened(), e)
    with pytest.raises(MDFError, match=r'events.json events\[0\].*yolo'):
        replay([dict(event=e)])
