"""本地与 CI 共用的回执、边界证据与历史项复核。"""
import json
import re
from pathlib import Path

from mdf_core.foundation.errors import MDFError, emit
from .reviewer_cli import read_json
from .boundaries import obligations
from .context import fingerprint, rules_fingerprint
from .schema import check
from .incremental_route import old_findings

IDENTITY = ('source', 'delivery_base', 'review_base', 'review_head', 'policy_ref', 'rules_sha256', 'context_sha256')


def require(condition, message):
    if not condition:
        raise MDFError(message, code="invalid_review_report")


def schema(against=False, part=None):
    name = 'against' if against else 'ci'
    path = Path(__file__).resolve().parents[3] / f'assets/templates/{name}-review-report.schema.json'
    root = json.loads(path.read_text(encoding='utf-8'))
    if not part:
        return root
    definitions = root['$defs']
    return {**definitions[part], '$defs': {k: v for k, v in definitions.items() if k not in ('round_report', 'owner_adjudication', 'reviewer', 'boundary_review')}}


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


def findings(ctx, row, slot, assigned):
    from .attestation import location, cause
    old = {f['id']: f for f in assigned}
    prior = row.get('previous_findings', [])
    require(len(prior) == len(old) and {f['id'] for f in prior} == set(old), '上轮问题复核表不完整或路由错误')
    reopened = set()
    for item in prior:
        key, evidence = item['id'], item['evidence']
        for point in item['locations']:
            location(ctx, point)
        require(evidence.strip(), '旧项缺少处置证据')
        if item['state'] == 'reopened':
            reopened.add(key)
            require(evidence.strip(), '重新打开需要证据')
        else:
            require(item['locations'], '关闭旧问题需要定位证据')
            if item['state'] == 'resolved' and not old[key]['untouched_path']:
                # 已核验的位置无需在正文重复，但单独声明未核实不能作为修复证据。
                require(not re.fullmatch(r'(?:尚未|未能|未|无法|不能)(?:定位|查证|核实|验证)[。.!！]?', evidence.strip()), '旧项缺少修复证据')
            else:
                require(anchored(evidence) or any(x['location_kind'] == 'metadata' for x in item['locations']), '关闭旧问题需要定位证据')
            if item['state'] == 'resolved' and old[key]['untouched_path']:
                plan = ctx['review_plan']
                changed = ctx['paths']
                if 'classification' in plan:
                    changed = [item['path'] for item in plan['classification']['paths'] if item['kind'] == 'changed']
                paths = set(changed).union(plan.get('contract_changes', ()))
                anchors = old[key].get('anchors', [])
                if anchors:
                    from .attestation import edge_paths
                    related = {a['path'] for a in anchors if a['path']}
                    ids = {a['boundary_id'] for a in anchors if a['boundary_id']}
                    for edge in plan.get('boundaries', []):
                        if edge['boundary_id'] in ids:
                            related.update(edge_paths(edge))
                    if related:
                        paths.intersection_update(related | {plan.get('exact_moves', {}).get(p) for p in related})
                require(any(x['path'] in paths and (x['location_kind'] == 'metadata' or references_path(evidence, x['path'], line=True, prose=True))
                            for x in item['locations']),
                        'untouched_path 解决证据须引用本轮路径')
    number = ctx['review_plan']['round_number']
    seen = set()
    for finding in row['findings']:
        for field in ('id', 'path', 'trigger', 'impact', 'evidence'):
            require(finding[field].strip(), f'finding 需要 {field}')
        location(ctx, finding)
        cause(ctx, row, finding, slot)
        key = finding['id']
        require(key not in seen, 'finding id 重复')
        seen.add(key)
        if key in reopened:
            require(finding['priority'] == old[key]['priority'], '重新打开的旧问题不得静默改级')
        else:
            require(re.fullmatch(rf'r{number}-{slot}-f[1-9]\d*', key), 'finding ID 与轮次或槽位不符')
    require(reopened <= seen, '重新打开的旧问题需要完整 finding')
    return reopened


def validate_slot(ctx, slot, row):
    against = ctx.get('mode') == 'against'
    check(row, schema(against, 'reviewer'))
    key = slot['slot_id']
    require(row['slot_id'] == key and row.get('id', key) == key and row['shard_id'] == slot['shard_id'], '分片槽位不符')
    require(row['rules_sha256'] == ctx['rules_sha256'], 'reviewer rule 指纹不符')
    from .attestation import coverage, checks
    coverage(ctx, slot, row)
    checks(ctx, row, row['boundary_checks'], slot['assigned_boundary_ids'])
    for values in row['handoff_digest'].values():
        require(len(values) <= 30 and all(x.strip() and len(x) <= 240 for x in values), 'handoff_digest 超限或空白')
    return findings(ctx, row, key, ctx['review_plan']['assigned_previous_findings'][key])


def validate_boundary(ctx, row, expected, assigned):
    check(row, schema(ctx.get('mode') == 'against', 'boundary_review'))
    require(row['rules_sha256'] == ctx['rules_sha256'], '边界规则不符')
    require(row['executed'] == bool(expected or assigned), '边界执行状态不符')
    if not expected and not assigned:
        require(row == empty_boundary(ctx), '未触发边界不得填报')
    checks = row['checks']
    from .attestation import checks as verify_checks
    verify_checks(ctx, row, checks, expected)
    from .interaction import members
    plan = ctx['review_plan']
    groups = {edge['boundary_id']: edge for edge in plan.get('boundaries', []) if 'interaction' in edge}
    for check_row in checks:
        edge = groups.get(check_row['boundary_id'])
        if not edge:
            continue
        text, body = check_row['evidence'], edge['interaction']
        paths, _ = members(plan, edge)
        if not paths:
            require('commit' in body and references_path(text, body['commit']), '须引用本组完整 merge OID')
            continue
        # verify_checks 已按冻结版本逐个校验定位。提供定位时，文字不能代替本组成员。
        if check_row['locations']:
            matched = any(point['path'] in paths for point in check_row['locations'])
        else:
            refs = (body['left'], body['head'])
            matched = any(references_path(text, path, line=True) or any(references_path(text, ref + ':' + path) for ref in refs)
                          for path in paths)
        require(matched, '交互证据不属于当前组')
    require(not any(c['result'] == 'finding' for c in checks) or row['findings'], '边界缺少 finding')
    return findings(ctx, row, 'boundary', assigned)


def receipts(ctx, reviewers, boundary):
    plan = ctx['review_plan']
    slots = plan['slots']
    require(len(slots) == len(reviewers), '独立报告份数与 plan 不符')
    direct = [p for s in slots for p in s['paths']]
    if plan['mode'] == 'sharded':
        require(len(slots) >= 2 and all(s['paths'] for s in slots) and len(set(direct)) == len(direct), '分片必须非空且互斥')
    elif plan['mode'] == 'standard':
        require(slots and all(s['paths'] == slots[0]['paths'] for s in slots), '副本必须独立全覆盖')
    else:
        require(not slots and not ctx['paths'], 'skip 不能包含审查范围')
    references = []
    if 'classification' in plan:
        groups = plan['classification']['reference_groups']
        references = [p for group in groups for p in group['paths']]
        require(all(g['paths'] for g in groups) and sorted(direct + references) == sorted(ctx['paths']), '合流分组遗漏或重复')
        actual = {p: g['boundary_id'] for g in groups for p in g['paths']}
        require(actual == {r['path']: r['boundary_id'] for r in plan['classification']['paths'] if r['kind'] == 'reference'}, '参考组错派')
    require(sorted(set(direct + references)) == sorted(ctx['paths']), '本轮覆盖不完整')
    reopened = set()
    for slot, row in zip(slots, reviewers):
        reopened.update(validate_slot(ctx, slot, row))
    edges = obligations(plan, reviewers)
    reopened.update(validate_boundary(ctx, boundary, [e['boundary_id'] for e in edges], plan['assigned_previous_findings']['boundary']))
    if ctx.get('previous_report'):
        previous = old_findings(ctx['previous_report'])
        assigned = [f['id'] for row in [*reviewers, boundary] for f in row['previous_findings']]
        require(sorted(assigned) == sorted(previous), '上轮 finding 未唯一复核')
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
    found, reopened = receipts(context, reviewers, boundary)
    pending = bool(context['incomplete'] or report['incomplete'] or any(r['incomplete'] or r.get('unreviewed') for r in [*reviewers, boundary]))
    accepted, adjudicated = set(), set()
    for item in report['adjudications']:
        key = item['id']
        require(key in found and key not in adjudicated, '裁定引用不存在或重复的 finding')
        require(item['reason'].strip() and item['evidence'] and all(e.strip() for e in item['evidence']), '裁定需要理由与证据指针')
        adjudicated.add(key)
        pending |= item['decision'] == 'needs-review' or item['needs_reproduction']
        if item['decision'] == 'accepted':
            accepted.add(key)
    require(adjudicated == set(found), '仍有未裁定 finding')
    decision = report['decision']
    if pending:
        require(decision in {'needs-review', 'error'}, '未完成或待复现时不能批准或拒绝')
    elif any(found[key]['priority'] <= 1 for key in accepted):
        require(decision == 'changes_requested', '已采纳阻断项不能批准')
    elif decision == 'changes_requested':
        require(accepted, 'request changes 需要已采纳问题')
    require(not reopened or decision != 'pass', '重新打开项不能批准')
    return dict(valid=True, decision=decision, review_head=context['review_head'])


def command_report_check(args):
    context = read_json(Path(args.context_file))
    report = read_json(Path(args.report_file))
    if report.get("type") == "result":
        require(report.get("subtype") == "success" and report.get("is_error", False) is False
                and isinstance(report.get("result"), str), "离线 result envelope 无效")
        try:
            from .reviewer_cli import unique
            report = json.loads(report["result"], object_pairs_hook=unique)
        except (KeyError, TypeError, ValueError) as exc:
            raise MDFError("result 不是完整 JSON 报告", code="invalid_review_report") from exc
    require(isinstance(report, dict), "报告必须是 JSON object")
    result = validate(context, report)
    emit({"ok": True, "result": result, "report": report})
