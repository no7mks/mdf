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
    if not previous or not previous['boundary_review']['executed']:
        return []
    from .boundaries import obligations
    affected = set(paths) | set(contracts)
    touched_modules = {m.name for p in affected for m in config.fact_owners(p)}
    touched = {s['slot_id'] for s in prior_plan['slots']
               if affected.intersection(s['paths']) or touched_modules.intersection(s['modules'])}
    result = []
    unresolved = {c['boundary_id'] for c in previous['boundary_review']['checks'] if c['result'] == 'finding'}
    edges = obligations(prior_plan, previous['reviewers'])
    for edge in edges:
        if (edge['boundary_id'] in unresolved or edge.get('contract') in affected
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
    for origin, finding in old_findings(previous).values():
        path = moves.get(finding['path'], finding['path'])
        owners = {m.name for m in config.fact_owners(path)}
        recipient = next((s for s in slots if path in s['paths']), None)
        if recipient is None:
            recipient = next((s for s in slots if owners.intersection(s['modules'])), None)
        if plan['boundaries'] and (origin == 'boundary' or recipient is None):
            key = 'boundary'
        else:
            key = (recipient or slots[0])['slot_id']
        assignments[key].append(dict(**finding, untouched_path=recipient is None, current_path=path))
    return assignments
