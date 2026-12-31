"""由已验收的回执确定旧项和本轮唯一复核槽位。"""
import re

from mdf_core.foundation.errors import MDFError


def old_findings(previous):
    found = {}
    if previous:
        for receipt in [*previous['reviewers'], previous['boundary_review']]:
            for finding in receipt['findings']:
                key = finding['id']
                if key in found:
                    raise MDFError('上轮 finding ID 重复', code='invalid_previous_review')
                found[key] = finding
    return found


def route(plan, config, previous, moves):
    slots = plan['slots']
    assignments = {s['slot_id']: [] for s in slots}
    assignments['boundary'] = []
    changed = {path for slot in slots for path in slot['paths']}
    if 'classification' in plan:
        changed = {p['path'] for p in plan['classification']['paths'] if p['kind'] == 'changed'}
    changed.update(plan.get('contract_changes', ()))
    changed.difference_update(plan.get('testing_restored', ()))
    for key, finding in old_findings(previous).items():
        path = moves.get(finding['path'], finding['path'])
        recipient = None
        if not re.fullmatch(r'r[1-9][0-9]*-boundary-f[1-9][0-9]*', key):
            recipient = next((s for s in slots if path in s['paths']), None)
            if recipient is None:
                owners = {m.name for m in config.fact_owners(path)}
                recipient = next((s for s in slots if owners.intersection(s['modules'])), None)
        target = recipient['slot_id'] if recipient else 'boundary'
        assignments[target].append(dict(**finding, untouched_path=path not in changed, current_path=path))
    return assignments
