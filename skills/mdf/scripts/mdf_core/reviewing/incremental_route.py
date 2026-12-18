"""由已验收的回执确定上一轮 seam 和本轮唯一复核槽位。"""
from mdf_core.foundation.errors import MDFError


def old_findings(previous):
    found = {}
    if previous:
        for receipt in [*previous['reviewers'], previous['boundary_review']]:
            for finding in receipt['findings']:
                key = finding['id']
                if key in found:
                    raise MDFError('上轮 finding ID 重复', code='invalid_previous_review')
                found[key] = (receipt['id'], finding)
    return found


def affected_edges(previous, prior_plan, paths, contracts, config):
    if not previous:
        return []
    from .boundaries import obligations
    affected = set(paths) | set(contracts)
    touched_modules = {m.name for p in affected for m in config.fact_owners(p)}
    touched = {s['slot_id'] for s in prior_plan['slots']
               if affected.intersection(s['paths']) or touched_modules.intersection(s['modules'])}
    result = []
    checks = [previous['boundary_review']['checks'], *(row['boundary_checks'] for row in previous['reviewers'])]
    unresolved = {c['boundary_id'] for group in checks for c in group if c['result'] == 'finding'}
    edges = obligations(prior_plan, previous['reviewers'])
    seen = {e['boundary_id'] for e in edges}
    edges.extend(e for e in prior_plan['boundaries'] if e['boundary_id'] not in seen)
    if previous.get('superseded'):
        return edges
    from .interaction import members
    for edge in edges:
        paths_in_group, peers = members(prior_plan, edge)
        block = edge.get('interaction', {}).get('block', {})
        hit = (affected.intersection(paths_in_group) or block.get('module') in touched_modules
               or any(p['module'] in touched_modules or affected.intersection(prior_plan['indexes'][p['paths_sha256']]) for p in peers))
        if (hit or edge.get('source') in affected or edge.get('target') in affected or edge['boundary_id'] in unresolved or edge.get('contract') in affected
                or touched.intersection(edge['slots'])
                or (edge.get('kind') in {'module_dependency', 'contract_change'}
                    and touched_modules.intersection((edge['source'], edge['target'])))):
            result.append(edge)
    # 未关联到具体 check 的上轮边界问题也必须有独立复核槽。
    if previous['boundary_review']['findings'] and not result:
        return edges
    return result


def route(plan, config, previous, moves):
    slots = plan['slots']
    assignments = {s['slot_id']: [] for s in slots}
    assignments['boundary'] = []
    integration = 'classification' in plan
    if integration:
        changed = {p['path'] for p in plan['classification']['paths'] if p['kind'] == 'changed'}
    for origin, finding in old_findings(previous).values():
        path = moves.get(finding['path'], finding['path'])
        owners = {m.name for m in config.fact_owners(path)}
        recipient = next((s for s in slots if path in s['paths']), None)
        if recipient is None:
            recipient = next((s for s in slots if owners.intersection(s['modules'])), None)
        untouched = not any(path in s["paths"] for s in slots) and path not in plan.get("contract_changes", [])
        if integration:
            untouched = path not in changed and path not in plan['contract_changes']
        if origin == 'boundary' or ((plan['independent_boundary_ids'] or integration) and recipient is None):
            key = 'boundary'
        else:
            key = (recipient or slots[0])['slot_id']
        assignments[key].append(dict(**finding, untouched_path=untouched, current_path=path))
    return assignments
