"""交付审查的逐项核实、旧项关闭和末层判定。独立 against 不走裁定。"""
from .capacity import serialized
from .incremental_route import old_findings
from .report import anchored, require, schema
from .schema import check


def follow_up(item):
    return (item and item['decision'] == 'accepted' and item['impact_priority'] in (2, 3)
            and item['disposition'] == 'follow_up' and not item['needs_reproduction'])


def summaries(report):
    result = dict((report or {}).get('retained_adjudications', {}))
    for item in (report or {}).get('adjudications', []):
        key = item['id']
        short = {k: item[k] for k in ('id', 'decision', 'impact_priority', 'disposition', 'needs_reproduction', 'reason')}
        short['evidence'] = item['evidence'][0]
        size = serialized(short)
        require(size <= 512, f'{key} 裁定摘要需要 {size} B，可用 512 B。精简 reason 与首个定位，保留完整证据')
        result[key] = short
    return result


def previous(report):
    return {item['id']: item for row in [*report['reviewers'], report['boundary_review']] for item in row['previous_findings']}


def closures(plan, report):
    prior = {k: v for group in plan['parent_adjudications'].values() for k, v in group.items()}
    return {k for k, v in previous(report).items()
            if v['state'] == 'not_applicable' and prior.get(k, {}).get('decision') == 'accepted'}


def evidence(item, key):
    refs = item['evidence']
    require(item['reason'].strip() and refs and anchored(refs[0]) and all(r.strip() for r in refs), f'{key} 裁定缺理由或定位证据')


def conflict(state, item):
    return ((state == 'reopened' and item['disposition'] in ('follow_up', 'disproved'))
            or (state == 'deferred' and item['decision'] == 'rejected'))


def outcome(plan, report, *, pending=False, local=False):
    findings = old_findings(report)
    old = previous(report)
    required = closures(plan, report)
    for item in report['closures']:
        check(item, schema(part='closure'))
        key = item['id']
        require(key in required, f'{key} 不属于本轮待核实关闭项或已重复')
        required.remove(key)
        evidence(item, key)
    if required:
        require(not local and all(any(k in msg and 'not_applicable' in msg for msg in report['incomplete']) for k in required),
                f'缺少曾采纳项的反证核实 {sorted(required)}')
        pending = True
    blocked = False
    for item in report['adjudications']:
        require(isinstance(item, dict), '裁定项须为对象')
        raw = dict(item)
        if local:
            processing = raw.pop('processing_priority', None)
            reproduction = raw.pop('reproduction', None)
            result = raw.pop('reproduction_result', None)
        check(raw, schema(part='adjudication'))
        key = raw['id']
        require(key in findings, f'{key} 裁定引用不存在或重复的 finding')
        original = findings.pop(key)['priority']
        evidence(raw, key)
        if local:
            require(reproduction in ('failing_test', 'unavailable', 'static') and isinstance(result, str) and result.strip(),
                    f'{key} 需要复现结果或限制与替代证据')
            expected = original if reproduction == 'failing_test' else min(3, original + 1)
            require(type(processing) is int and processing == expected, f'{key} 复现处理级应为 P{expected}')
        impact, action, decision = raw['impact_priority'], raw['disposition'], raw['decision']
        pending |= raw['needs_reproduction'] or decision == 'needs-review'
        if decision == 'accepted':
            require(impact is not None and action in ('must_fix', 'follow_up'), f'{key} 采纳项须给实际级别和处理去向')
            require(impact == original or raw['impact_basis'].strip(), f'{key} 改级须说明触发事实和依据')
            require(impact >= 2 or action == 'must_fix', f'{key} 高影响不能待跟进')
            blocked |= action == 'must_fix'
        elif decision == 'rejected':
            require(action == 'disproved' and impact is None and not raw['needs_reproduction'], f'{key} 驳回须已证伪')
        else:
            require(action == 'pending' and impact is None, f'{key} 待核不得伪填结论')
        state = old.get(key, {}).get('state')
        if conflict(state, raw):
            require(not local, f'{key} {state} 与裁定不一致，先由原槽纠正并重验')
            pending = True
    require(not findings, f'仍有未裁定 finding {sorted(findings)}')
    if local or not pending:
        summaries(report)
    return 'needs-review' if pending else 'changes_requested' if blocked else 'pass'
