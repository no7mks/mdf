"""从顺序事件重算阶段余额、占用、独立补审和已固定的修复窗。"""
from pathlib import PurePosixPath
import re

from mdf_core.lifecycle.delivery_state import digest
from .report import require

SAME_FAILURE_LIMIT = 10
SESSION_LIMIT = 24


def strings(row, *keys):
    for key in keys:
        require(isinstance(row.get(key), str) and row[key].strip(), f'缺少 {key}')


def number(value, name, minimum=0):
    require(type(value) is int and value >= minimum, f'{name} 须为不小于 {minimum} 的整数')
    return value


def paths(items):
    require(isinstance(items, list) and items and len(set(items)) == len(items), '需要不重复的精确路径')
    for name in items:
        path = PurePosixPath(name)
        require(name and path.parts and not path.is_absolute() and '..' not in path.parts and str(path) == name
                and not re.search(r'[\0*?\[\]\\]', name), f'非法补审路径 {name}')
    return set(items)


def event_key(e):
    action = e['action']
    if action == 'check':
        return [action, e['work'], e['head'], e['source_ref']]
    if action in ('reserve', 'settle', 'bind'):
        return [action, e['work']]
    if action in ('attempt', 'result', 'correct'):
        return [action, e['request'], number(e['number'], 'number', 1)]
    return [action, e['source_ref']]


def task(e):
    strings(e, 'task_id')
    return [e['task_id'], number(e['attempt'], 'attempt', 1)]


def validate_mode(e, location):
    require('yolo' in e, f'{location} 缺少 yolo')
    require(type(e['yolo']) is bool, f'{location} 的 yolo 须为布尔值')


def check_budget(state, budget, e):
    session, signature = e['session'], e['signature']
    require(not budget.get('complete'), '阶段已完成')
    require(budget['same_failure'] is not None, '同一失败次数缺证，需核定下界')
    used = state['sessions'].setdefault(session, 0)
    if e['yolo']:
        return
    active = list(state['active'].values())
    require(budget['same_failure'] < SAME_FAILURE_LIMIT, 'rework_same_failure')
    require(used < SESSION_LIMIT, 'session_rework_budget')
    require(budget['used'] < budget['limit'], 'rework_stage_budget')
    same = [a for a in active if a['stage'] == budget['stage']]
    count = budget['same_failure'] if signature == budget['signature'] else 0
    require(used + sum(a['session'] == session for a in active) < SESSION_LIMIT and budget['used'] + len(same) < budget['limit']
            and count + sum(a['signature'] == signature for a in same) < SAME_FAILURE_LIMIT, '额度已预留，等待结算')


def decisions(case, e):
    action = e['action']
    if action in ('look', 'allow'):
        authorized = paths(e['paths'])
        require(authorized <= set(case['input']['paths']), '决定超出补审范围')
        case[action] = sorted(set(case[action]) | authorized)
        return
    attempts = case['attempts']
    last = attempts[-1] if attempts else {}
    if action == 'extend':
        require(last and e['time'] >= case['deadline'] and last.get('outcome') in (None, 'transient'), '原等待未到期或已有结论')
        case['deadline'] = number(e['deadline'], 'deadline', e['time'] + 1)
        return
    require(case['deadline'] is not None, '缺少原尝试')
    strings(e, 'reviewer')
    if action == 'attempt':
        require(e['time'] < case['deadline'], 'wait_timeout，先查原任务并核实续等授权')
        require(set(case['look']) == set(case['input']['paths']), '缺少补审许可')
        require(e['reviewer'] not in (case['input']['owner'], case['input']['fixer']), '补审须独立')
        require(e['number'] == len(attempts) + 1 <= 2 and (not last or last.get('outcome') == 'transient'),
                '先核对在途尝试，已有结论或已达两次不可重派')
        attempts.append(dict(task=task(e), reviewer=e['reviewer'], started=e['time']))
        return
    require(last and e['number'] == len(attempts) and task(e) == last['task'] and last['reviewer'] == e['reviewer'],
            '须由原尝试提交')
    strings(e, 'status_ref')
    require(e.get('stopped') is True, '先确认停写并释放只读槽')
    outcome = e['outcome']
    if action == 'correct':
        require(last.get('outcome') == 'malformed' and outcome == 'reviewed'
                and all(item['decision'] == last['opinions'].get(path, {}).get('decision', 'insufficient')
                        for path, item in e['opinions'].items()), '仅原人按原意补正格式')
    else:
        require(action == 'result' and 'outcome' not in last, '原尝试已经结算')
    if outcome == 'transient':
        require(e['response'] is None or isinstance(e['response'], str), '保留原响应，无响应填 null')
        require(e['reason'] in ('dispatch', 'crash', 'disconnect', 'format') and e.get('no_conclusion') is True
                and not e.get('opinions'), '存在结论，不可瞬时重试')
    else:
        strings(e, 'response')
        require(outcome in ('reviewed', 'malformed'), '补审结论无效')
        opinions = e['opinions']
        expected = set(case['input']['paths'])
        require(isinstance(opinions, dict) and opinions and set(opinions) <= expected, '补审路径不符')
        if outcome == 'reviewed':
            require(set(opinions) == expected, '须逐路径说明结论')
        for item in opinions.values():
            if outcome == 'reviewed':
                strings(item, 'basis')
            require(item['decision'] in ('necessary', 'reject', 'insufficient'), '路径结论无效')
        last['opinions'] = opinions
    # 到期后只补记原结论和停写证据。格式补正不能改变首次交卷是否超时。
    if action == 'result' and e['time'] >= case['deadline']:
        last['timed_out'] = True
    last.update(outcome=outcome, ended=e['time'])


def unbound_run(state, case):
    src = case['input']
    run = src['run']
    prior = state['bindings'].get(run)
    if prior:
        old = state['cases'][prior['request']]['input']
        archived = src.get('archived_parent')
        require(archived and old['run'] == run and old['identity'] == src['identity'] and archived['run'] not in state['bindings']
                and archived['plan_sha256'] == old['plan_sha256'] != src['plan_sha256'], '同一父轮不可另绑终点')
    return run


def apply(state, e, location='恢复事件'):
    validate_mode(e, location)
    action, stage = e['action'], e['stage']
    strings(e, 'action', 'stage', 'head', 'source_ref')
    if action in ('raise', 'look', 'allow', 'baseline', 'extend'):
        strings(e, 'message')
    if action == 'open':
        strings(e, 'session', 'signature', 'sources')
        require(stage not in state['budgets'], '不得重置期初计数')
        used = number(e['used'], 'used')
        shared = number(e['session_used'], 'session_used')
        require(state['sessions'].setdefault(e['session'], shared) == shared, '会话用量冲突')
        count = e['same_failure']
        if count is None:
            strings(e, 'missing')
            number(e['lower_bound'], 'lower_bound')
        else:
            number(count, 'same_failure', number(e.get('lower_bound', 0), 'lower_bound'))
        limit = 20 if stage in ('pr', 'integrate', 'collab-mode') else 16
        state['budgets'][stage] = dict(stage=stage, used=used, limit=limit, signature=e['signature'],
                                       same_failure=count, lower_bound=e.get('lower_bound', 0))
        return
    budget = state['budgets'].get(stage)
    if action in ('raise', 'baseline', 'reserve', 'complete'):
        require(budget and not budget.get('complete'), '须先核对该阶段期初记录或阶段已结束')
    if action in ('reserve', 'bind', 'check', 'complete'):
        for case in state['cases'].values():
            if case['input']['stage'] == stage and case['attempts']:
                require(case['attempts'][-1].get('outcome'), '先确认原尝试停写，核对等待余额')
    if action == 'raise':
        budget['limit'] = number(e['limit'], 'limit', max(budget['limit'], budget['used']) + 1)
    elif action == 'baseline':
        require(budget['same_failure'] is None and budget['signature'] == e['signature'], '已知计数不可覆盖或签名不符')
        budget['same_failure'] = number(e['owner_declared_baseline'], 'owner_declared_baseline', budget['lower_bound'])
        budget['owner_declared_baseline'] = e['source_ref']
    elif action == 'complete':
        require(not any(a['stage'] == stage for a in state['active'].values()), '先结算在途预留')
        budget.update(complete=True)
    elif action == 'reserve':
        strings(e, 'work', 'session', 'signature')
        require(e['work'] not in state['active'], 'work 已预留')
        check_budget(state, budget, e)
        if 'task_id' in e or 'attempt' in e:
            require(task(e) not in state['tasks'], 'Hub task/attempt 已预留')
            state['tasks'].append(task(e))
        require('request' in e or 'adopt' not in e, '采纳须提供补审请求')
        if 'request' in e:
            case = request_case(state, e)
            run = unbound_run(state, case)
            last = (case['attempts'] or [{}])[-1]
            require(not last.get('timed_out'), 'wait_timeout，超时补记的结论不能准修')
            require(last.get('outcome') == 'reviewed', '尚无合格独立结论')
            require(isinstance(e['adopt'], dict) and e['adopt'], '缺少采纳依据')
            for path, reason in e['adopt'].items():
                require(path in case['allow'] and last['opinions'][path]['decision'] == 'necessary'
                        and isinstance(reason, str) and reason.strip(), f'缺少准修、独立支持或采纳依据 {path}')
            require(not any(state['cases'][a['request']]['input']['run'] == run for a in state['active'].values()
                            if 'request' in a), '已有修复在途')
        state['active'][e['work']] = e
    elif action in ('settle', 'bind', 'check'):
        work = state['active'].get(e['work'])
        require(work and work['stage'] == stage, '预留已结算或阶段不符')
        if action == 'settle':
            require(e['result'] in ('failed', 'passed', 'stopped'), '结算结果无效')
            if 'task_id' in work or 'task_id' in e or 'attempt' in e:
                require(task(e) == task(work), 'Hub task/attempt 不符')
            if e['result'] == 'failed':
                budget['used'] += 1
                state['sessions'][work['session']] += 1
                budget['same_failure'] = (budget['same_failure'] if budget['signature'] == work['signature'] else 0) + 1
                budget['signature'] = work['signature']
            elif e['result'] == 'passed' and budget['signature'] == work['signature']:
                budget['same_failure'] = 0
            del state['active'][e['work']]
        else:
            require('request' in work, '该预留未绑定补审请求，无需 check/bind，请按原范围结算')
            case = state['cases'][work['request']]
            run = unbound_run(state, case)
            if not e['yolo']:
                require(budget['same_failure'] < SAME_FAILURE_LIMIT and budget['used'] < budget['limit']
                        and state['sessions'][work['session']] < SESSION_LIMIT, '触及止损，暂停绑定')
            if action == 'bind':
                if run in state['bindings']:
                    # 仅在重放视图中按保全位置展示旧窗。原 bind 的事件前缀仍按原 run 查验。
                    archive = case['input']['archived_parent']['run']
                    state['bindings'][archive] = state['bindings'].pop(run)
                state['bindings'][run] = dict(request=work['request'], stage=stage, work=e['work'],
                                             P=case['input']['P'], H=work['head'], R=e['head'], paths=sorted(work['adopt']))
    else:
        require(action in ('look', 'allow', 'attempt', 'result', 'extend', 'correct'), '未知恢复动作')
        if 'input' in e:
            require(action in ('look', 'allow') and digest(e['input']) == e['request'], '补审输入摘要不符')
            state['cases'].setdefault(e['request'], dict(input=e['input'], look=[], allow=[], attempts=[], deadline=None))
        case = request_case(state, e)
        if action == 'attempt' and not case['attempts']:
            case['deadline'] = number(e['deadline'], 'deadline', e['time'] + 1)
        if action == 'attempt':
            src = case['input']
            for key, previous in state['cases'].items():
                old = previous['input']
                if key != e['request'] and previous['attempts'] and set(old['paths']).intersection(src['paths']):
                    require(any(old[k] != src[k] for k in ('run', 'H', 'finding', 'boundary', 'draft'))
                            or old['evidence']['log_sha256'] != src['evidence']['log_sha256'], '相同证据不得更换请求重派')
            require(task(e) not in state['tasks'], 'task/attempt 已使用')
            state['tasks'].append(task(e))
        decisions(case, e)


def request_case(state, e):
    case = state['cases'].get(e['request'])
    require(case and case['input']['stage'] == e['stage'] and case['input']['H'] == e['head'], '补审请求、阶段或 H 不符')
    return case


def replay(events, path='events.json'):
    state = dict(budgets={}, sessions={}, active={}, cases={}, bindings={}, tasks=[])
    for index, row in enumerate(events):
        apply(state, row['event'], f'{path} events[{index}]')
    return state
