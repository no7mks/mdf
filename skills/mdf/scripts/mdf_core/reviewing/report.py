"""本地与 CI 共用的回执、边界证据与历史项复核。"""
import json
from hashlib import sha256
import re
from pathlib import Path

from mdf_core.foundation.errors import MDFError, emit
from mdf_core.lifecycle.delivery_state import read_json
from .boundaries import obligations
from .context import fingerprint, rules_fingerprint
from .schema import check, child, fail
from .incremental_route import old_findings

IDENTITY = ('source', 'delivery_base', 'review_base', 'review_head', 'policy_ref', 'rules_sha256', 'context_sha256')


def require(condition, message, path="$", *, details=None):
    if not condition:
        if details is not None:
            raise MDFError(message, code="invalid_review_report", details=details)
        fail(path, message)


def schema(against=False, part=None):
    name = 'against' if against else 'ci'
    path = Path(__file__).resolve().parents[3] / f'assets/templates/{name}-review-report.schema.json'
    root = json.loads(path.read_text(encoding='utf-8'))
    if not part:
        return root
    definitions = root['$defs']
    parts = ('finding', 'adjudication', 'closure', 'previous_findings', 'decision', 'incomplete')
    return {**definitions[part], '$defs': {k: definitions[k] for k in parts if k in definitions}}


def empty_boundary(ctx):
    result = dict(id='boundary', executed=False, independence_degraded=False, checks=[],
                  rules_sha256=ctx['rules_sha256'], incomplete=[], findings=[])
    if ctx.get('mode') != 'against':
        result['previous_findings'] = []
    return result


def history(ctx):
    previous = ctx.get('previous_report')
    return [*previous['history'], {k: v for k, v in previous.items() if k != 'history'}] if previous else []


def anchored(evidence):
    return re.search(r'\S+:[1-9]\d*\b|\b[0-9a-f]{7,64}\b|\b(?:HEAD|refs/[^\s:]+):\S+', evidence, re.ASCII)


def references_path(evidence, path, *, line=False, prose=False):
    if prose:
        evidence = re.sub(r'^(?:已在|见)', '', evidence)
    end = r'(?a::[1-9]\d*\b)' if line else r'(?![\w./-])'
    return re.search(r'(?<![\w./-])' + re.escape(path) + end, evidence)


def object_copy(value, path="$"):
    if not isinstance(value, dict):
        fail(path, "须为对象")
    return dict(value)


def require_complete(row, path="$"):
    key = child(path, "incomplete")
    if "incomplete" not in row:
        fail(key, "缺失")
    value = row["incomplete"]
    if not isinstance(value, list):
        fail(key, "必须为 array")
    if value:
        fail(key, "须为空数组")


def take_receipt(row, packet, path="$", *, page_index=None, complete=True):
    body = object_copy(row, path)
    if page_index is not None:
        index_path = child(path, "page_index")
        if "page_index" not in body:
            fail(index_path, "缺失")
        if type(body["page_index"]) is not int:
            fail(index_path, "必须为 integer")
        if body["page_index"] != page_index:
            fail(index_path, "与授权页序不符")
        body.pop("page_index")
    stamp = child(path, "packet_sha256")
    if "packet_sha256" not in body:
        fail(stamp, "缺失")
    if not isinstance(body["packet_sha256"], str):
        fail(stamp, "必须为 string")
    if body["packet_sha256"] != packet["packet_sha256"]:
        fail(stamp, "与授权指纹不符")
    body.pop("packet_sha256")
    if complete:
        require_complete(body, path)
    return body


def findings(ctx, row, slot, assigned, *, packet_only=False, path="$"):
    old = {f['id']: f for f in assigned}
    prior = row.get('previous_findings', [])
    prior_path = child(path, "previous_findings")
    if not isinstance(prior, list):
        fail(prior_path, "必须为 array")
    for index, item in enumerate(prior):
        item_path = f"{prior_path}[{index}]"
        if not isinstance(item, dict):
            fail(item_path, "须为对象")
        if "id" not in item:
            fail(child(item_path, "id"), "缺失")
    require(len(prior) == len(old), '上轮问题复核表不完整或路由错误', prior_path)
    seen_old = set()
    for index, item in enumerate(prior):
        item_path = f"{prior_path}[{index}]"
        key = item['id']
        require(key in old and key not in seen_old, '上轮问题复核表不完整或路由错误', child(item_path, "id"))
        seen_old.add(key)
    retained = set()
    for index, item in enumerate(prior):
        item_path = f"{prior_path}[{index}]"
        key, evidence = item['id'], item['evidence']
        evidence_path = child(item_path, "evidence")
        if item['state'] in ('reopened', 'deferred'):
            if item['state'] == 'deferred':
                from .adjudication import follow_up
                prior_item = ctx['review_plan']['parent_adjudications'][slot].get(key)
                location = re.fullmatch(r'[^\s，。；：]+:\d+(?:\s*[-–—]\s*\d+)?', evidence.strip())
                require(not location, f'{key} 延后须说明理由', evidence_path)
                require(follow_up(prior_item), f'{key} 无合格的父轮待跟进裁定', item_path)
            retained.add(key)
            require(anchored(evidence), '保留旧项需要定位证据', evidence_path)
        else:
            require(anchored(evidence), '关闭旧问题需要定位证据', evidence_path)
            if item['state'] == 'resolved' and not packet_only:
                added = ctx.get('repair_added') or ()
                if (added and old[key].get('path') in added) or old[key]['untouched_path']:
                    plan = ctx['review_plan']
                    changed = ctx['paths']
                    if 'classification' in plan:
                        changed = [entry['path'] for entry in plan['classification']['paths'] if entry['kind'] == 'changed']
                    paths = (*changed, *plan.get('contract_changes', ()))
                    if added and old[key].get('path') in added:
                        from .repair_scope import added_resolved_ok
                        require(added_resolved_ok(evidence, old[key]['path'], paths, ctx.get('repair_lines', {})),
                                '新增项解决证据须引用本轮入审净变化路径的实际变化行', evidence_path)
                    else:
                        mode_paths = {r['path']: r for r in plan.get('recheck', {}).get('changes', [])
                                      if r['before_oid'] == r['after_oid'] and r['old_mode'] != r['new_mode']}
                        mode_ref = any(references_path(evidence, p) and all(r[k] in evidence for k in ('commit', 'old_mode', 'new_mode'))
                                       for p, r in mode_paths.items())
                        require(mode_ref or any(references_path(evidence, p, line=True, prose='classification' not in plan)
                                                for p in paths if p not in mode_paths),
                                'untouched_path 解决证据须引用本轮路径', evidence_path)
    number = ctx['review_plan']['round_number']
    seen = set()
    findings_path = child(path, "findings")
    for index, finding in enumerate(row['findings']):
        item_path = f"{findings_path}[{index}]"
        if not isinstance(finding, dict):
            fail(item_path, "须为对象")
        for field in ('id', 'path', 'trigger', 'impact', 'evidence'):
            require(finding[field].strip(), f'finding 需要 {field}', child(item_path, field))
        key = finding['id']
        require(key not in seen, 'finding id 重复', child(item_path, "id"))
        seen.add(key)
        if key in retained:
            require(finding['priority'] == old[key]['priority'], '保留的旧问题不得静默改级', child(item_path, "priority"))
        else:
            require(key not in old and re.fullmatch(rf'r{number}-{slot}-f[1-9][0-9]*', key), 'finding ID 与轮次或槽位不符', child(item_path, "id"))
    require(retained <= seen, '保留的旧问题需要完整 finding', findings_path)
    return {f['id'] for f in prior if f['state'] == 'reopened'}


def check_receipt(row, rules, path, checked, key):
    # 每个检查点都重新读取 schema。JSON 区分 true 和 1，仅成功的结构校验可复用。
    if checked is None:
        return check(row, rules, path=path)
    stamp = sha256(json.dumps([rules, row]).encode()).digest()
    if checked.get(('schema', key)) != stamp:
        check(row, rules, path=path)
        checked['schema', key] = stamp


def validate_slot(ctx, slot, row, *, packet_only=False, path="$", checked=None):
    against = ctx.get('mode') == 'against'
    check_receipt(row, schema(against, 'reviewer'), path, checked, slot['slot_id'])
    key = slot['slot_id']
    require(row['slot_id'] == key, '分片槽位不符', child(path, "slot_id"))
    require(row.get('id', key) == key, '分片槽位不符', child(path, "id") if "id" in row else path)
    require(row['shard_id'] == slot['shard_id'], '分片槽位不符', child(path, "shard_id"))
    require(row['rules_sha256'] == ctx['rules_sha256'], 'reviewer rule 指纹不符', child(path, "rules_sha256"))
    require(sorted(row['paths']) == sorted(slot['paths']), '分片路径与派发不符', child(path, "paths"))
    digest = row['handoff_digest']
    for name, values in digest.items():
        field_path = child(child(path, "handoff_digest"), name)
        require(len(values) <= 30, 'handoff_digest 超限或空白', field_path)
        for index, value in enumerate(values):
            require(value.strip() and len(value) <= 240, 'handoff_digest 超限或空白', f"{field_path}[{index}]")
    assigned = ctx['review_plan']['assigned_previous_findings'][key]
    return findings(ctx, row, key, assigned, packet_only=packet_only, path=path)


def validate_boundary(ctx, row, expected, assigned, *, packet_only=False, path="$", checked=None):
    check_receipt(row, schema(ctx.get('mode') == 'against', 'boundary_review'), path, checked, 'boundary')
    require(row['rules_sha256'] == ctx['rules_sha256'], '边界规则不符', child(path, "rules_sha256"))
    require(row['executed'] == bool(expected or assigned), '边界执行状态不符', child(path, "executed"))
    if not expected and not assigned:
        require(row == empty_boundary(ctx), '未触发边界不得填报', path)
    checks = row['checks']
    checks_path = child(path, "checks")
    for index, check_row in enumerate(checks):
        if not isinstance(check_row, dict):
            fail(f"{checks_path}[{index}]", "须为对象")
        if "boundary_id" not in check_row:
            fail(child(f"{checks_path}[{index}]", "boundary_id"), "缺失")
    require(len(checks) == len(expected), '边界 checks 缺项或重复', checks_path)
    expected_ids, seen_ids = set(expected), set()
    for index, check_row in enumerate(checks):
        bid = check_row['boundary_id']
        require(bid in expected_ids and bid not in seen_ids, '边界 checks 缺项或重复',
                child(f"{checks_path}[{index}]", "boundary_id"))
        seen_ids.add(bid)
    for index, check_row in enumerate(checks):
        require(anchored(check_row['evidence']), '边界检查需要定位证据', child(f"{checks_path}[{index}]", "evidence"))
    from .interaction import members
    plan = ctx['review_plan']
    edges = plan.get('boundaries', [])
    cumulative = {e['boundary_id']: e['cumulative'] for e in edges if 'cumulative' in e}
    for entry in checks:
        item = cumulative.get(entry['boundary_id'])
        if item:
            evidence = entry['evidence']
            require(any(re.search(r'(?<![\w./:-])' + re.escape(a['path']) + r':[1-9]\d*\b', evidence)
                        or references_path(evidence, a['ref'] + ':' + a['path'])
                        for a in item['anchors']), '累计交互证据不属于当前边')
    groups = {edge['boundary_id']: edge for edge in edges if 'interaction' in edge}
    for index, check_row in enumerate(checks):
        edge = groups.get(check_row['boundary_id'])
        if not edge:
            continue
        text, body = check_row['evidence'], edge['interaction']
        evidence_path = child(f"{checks_path}[{index}]", "evidence")
        if packet_only:
            if 'commit' in body:
                require(references_path(text, body['commit']), '须引用本组完整 merge OID', evidence_path)
            continue
        paths, _ = members(plan, edge)
        if paths:
            refs = (body['left'], body['head'])
            require(any(references_path(text, item, line=True) or any(references_path(text, ref + ':' + item) for ref in refs)
                        for item in paths), '交互证据不属于当前组', evidence_path)
        else:
            require('commit' in body and references_path(text, body['commit']), '须引用本组完整 merge OID', evidence_path)
    require(not any(c['result'] == 'finding' for c in checks) or row['findings'], '边界缺少 finding', child(path, "findings"))
    return findings(ctx, row, 'boundary', assigned, packet_only=packet_only, path=path)


def receipts(ctx, reviewers, boundary, *, checked=None):
    plan = ctx['review_plan']
    slots = plan['slots']
    require(len(slots) == len(reviewers), '独立报告份数与 plan 不符')
    direct = [p for s in slots for p in s['paths']]
    references = []
    if 'classification' in plan:
        groups = plan['classification']['reference_groups']
        references = [p for group in groups for p in group['paths']]
        require(all(g['paths'] for g in groups) and sorted(direct + references) == sorted(ctx['paths']), '合流分组遗漏或重复')
        actual = {p: g['boundary_id'] for g in groups for p in g['paths']}
        require(actual == {r['path']: r['boundary_id'] for r in plan['classification']['paths'] if r['kind'] == 'reference'}, '参考组错派')
    require(sorted(set(direct + references)) == sorted(ctx['paths']), '本轮覆盖不完整')
    reopened = set()
    for index, (slot, row) in enumerate(zip(slots, reviewers)):
        reopened.update(validate_slot(ctx, slot, row, checked=checked, path=f"$.reviewers[{index}]" if ctx.get('mode') != 'against'
                                      else f"$.shard_reports[{index}]"))
    edges = obligations(plan, reviewers)
    reopened.update(validate_boundary(ctx, boundary, [e['boundary_id'] for e in edges],
                                      plan['assigned_previous_findings']['boundary'], path="$.boundary_review", checked=checked))
    if ctx.get('previous_report'):
        previous = old_findings(ctx['previous_report'])
        assigned = [f['id'] for row in [*reviewers, boundary] for f in row['previous_findings']]
        require(sorted(assigned) == sorted(previous), '上轮 finding 未唯一复核')
        if 'history' in ctx['previous_report']:
            from .adjudication import summaries
            parent = summaries(ctx['previous_report'])
            for slot, values in plan['assigned_previous_findings'].items():
                expected = {f['id']: parent[f['id']] for f in values if f['id'] in parent}
                require(plan['parent_adjudications'][slot] == expected, f'{slot} 父裁定与原件不符')
    found = {}
    for row in [*reviewers, boundary]:
        for item in row['findings']:
            require(item['id'] not in found, 'finding ID 全局重复')
            found[item['id']] = item
    return found, reopened


def validate(context, report):
    if isinstance(context, dict) and context.get('mode') == 'against':
        from .standalone import validate_against_report
        return validate_against_report(context, report)
    check(report, schema())
    require(isinstance(context, dict) and set(IDENTITY) | {'rules', 'review_plan', 'round', 'paths', 'incomplete', 'roster'} <= set(context),
            'context 缺少必需字段')
    require(context['context_sha256'] == fingerprint({k: v for k, v in context.items() if k != 'context_sha256'}), 'context 内容与指纹不符')
    require(rules_fingerprint(context['rules']) == context['rules_sha256'], '规则内容与指纹不符')
    require(isinstance(context['roster'], dict) and isinstance(context['incomplete'], list), 'context 结构无效')
    require(isinstance(context['paths'], list) and all(isinstance(p, str) for p in context['paths']), 'context paths 无效')
    require(type(context['roster'].get('reviewers')) is int and context['roster']['reviewers'] > 0, '冻结人数无效')
    require(context['roster'].get('review_strategy') in {'replicate', 'partition'}, '冻结策略无效')
    incremental = context.get('previous_report') is not None and not context['review_plan'].get('rules_changed')
    require(context['round'] == ('incremental' if incremental else 'initial'), '上轮报告与 round 不符')
    require(report['history'] == history(context), '历史复核链不符')
    for key in IDENTITY:
        require(context[key] == report[key], f'报告 {key} 与本轮不符')
    reviewers, boundary = report['reviewers'], report['boundary_review']
    receipts(context, reviewers, boundary)
    pending = bool(context['incomplete'] or report['incomplete'] or any(r['incomplete'] for r in [*reviewers, boundary]))
    from .adjudication import outcome
    expected = outcome(context['review_plan'], report, pending=pending)
    decision = report['decision']
    require(decision == expected or (decision == 'error' and expected == 'needs-review'),
            f'裁定不一致，复开或未决项不得放行，应为 {expected}')
    return dict(valid=True, decision=decision, review_head=context['review_head'])


def command_report_check(args):
    context = read_json(Path(args.context_file))
    try:
        report = json.loads(Path(args.report_file).read_text())
    except (OSError, ValueError) as exc:
        raise MDFError(f"无法读取记录: {Path(args.report_file).name}", code="invalid_delivery") from exc
    if not isinstance(report, dict):
        fail("$", "须为对象")
    result = validate(context, report)
    emit({"ok": True, "result": result, "report": report})
