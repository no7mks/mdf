"""按原时钟重放独立补审和共享预算。"""
from copy import deepcopy

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.reviewing.recovery_events import apply, replay

B = 'src/B.py'


def event(action, **fields):
    return dict(dict(action=action, head='H', stage='code-review', source_ref=action, time=1), **fields)


def opened(**fields):
    state = replay([])
    initial = dict(session='one', signature='rollback', used=8, same_failure=2, session_used=9, sources='原摘要')
    apply(state, event('open', **dict(initial, **fields)))
    return state


def reserve(state, i=0, **fields):
    args = dict(work=str(i), session='one', signature=str(i))
    apply(state, event('reserve', **dict(args, **fields)))


def test_usage_session_stage_and_signature():
    state = opened()
    with pytest.raises(MDFError, match='stage_budget'):
        reserve(state)
    for total in (8, 7, True, 8.1, '20'):
        with pytest.raises(MDFError):
            apply(state, event('raise', limit=total, message='调额'))
    apply(state, event('raise', limit=20, message='提高到二十'))
    for i in range(12):
        if i == 3:
            with pytest.raises(MDFError, match='session_rework_budget'):
                reserve(state, i)
        reserve(state, i, session='one' if i < 3 else 'two')
        apply(state, event('settle', work=str(i), result='failed'))
        assert state['budgets']['code-review']['used'] == 9 + i
    assert state['sessions'] == {'one': 12, 'two': 9}
    with pytest.raises(MDFError, match='stage_budget'):
        reserve(state, 12, session='three')
    state = opened(used=4, same_failure=4)
    reserve(state, signature='rollback')
    with pytest.raises(MDFError, match='预留'):
        reserve(state, 1, signature='rollback', session='two')
    apply(state, event('settle', work='0', result='failed'))
    with pytest.raises(MDFError, match='same_failure'):
        reserve(state, 1, session='two')


def test_baseline_and_cross_stage():
    state = opened(used=4, same_failure=None, lower_bound=2, missing='早期日志缺失')
    with pytest.raises(MDFError, match='下界'):
        reserve(state)
    e = event('baseline', owner_declared_baseline=3, signature='rollback', message='核定三次')
    with pytest.raises(MDFError):
        apply(state, dict(e, owner_declared_baseline=1))
    apply(state, e)
    with pytest.raises(MDFError):
        apply(state, e)
    reserve(state, session='next')
    assert state['sessions']['next'] == 0
    apply(state, event('settle', work='0', result='stopped'))
    assert state['budgets']['code-review']['same_failure'] == 3
    apply(state, event('complete'))
    with pytest.raises(MDFError, match='结束'):
        reserve(state, 1)


def case(state, *, allow=True, names=None):
    names = names or [B]
    src = dict(stage='code-review', H='H', owner='main', fixer='dev', run='run', paths=names,
               draft={}, finding='F', boundary='Q', evidence=dict(log_sha256='E'))
    key = digest(src)
    if allow:
        apply(state, event('allow', request=key, input=src, paths=names, message='准修'))
    attempt = event('attempt', number=1, task_id='readonly', attempt=1, reviewer='peer', deadline=10, request=key)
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
def test_attempt_timeout_and_transient(second):
    state = opened()
    attempt = case(state)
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
    with pytest.raises(MDFError):
        apply(state, dict(retry, number=3, attempt=3, time=11))
    assert state['budgets']['code-review']['used'] == 8 and state['sessions']['one'] == 9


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
    state = opened(used=6, session_used=11)
    reserve(state, task_id='h', attempt=1)
    with pytest.raises(MDFError, match='预留'):
        reserve(deepcopy(state), 2)
    with pytest.raises(MDFError, match='task/attempt'):
        reserve(deepcopy(state), 2, session='two', task_id='h', attempt=1)
    settlement = event('settle', work='0', result='failed', task_id='h', attempt=1)
    with pytest.raises(MDFError, match='task/attempt'):
        apply(deepcopy(state), dict(settlement, attempt=2))
    apply(state, settlement)
    assert state['sessions']['one'] == 12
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
    other = dict(event('open'), stage='verify', session='one', session_used=9, used=0, signature='v', same_failure=0, sources='日志')
    apply(state, other)
    apply(state, event('complete', stage='verify'))
    for now in (2, 10):
        with pytest.raises(MDFError, match='停写'):
            apply(state, event('complete', time=now))
    apply(state, receipt(attempt, 'reject', time=11))
    apply(state, event('complete', time=12))
    assert state['budgets']['code-review']['complete']
