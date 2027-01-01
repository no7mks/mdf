"""将调用方的固定范围、Git 数据与执行计划绑定为一份可重算的审查输入。"""
from copy import deepcopy

from mdf_core.lifecycle.delivery_state import digest
from .boundaries import graph
from .capacity import exact_moves, measure_changes
from .incremental_route import old_findings, route
from .repair_scope import added_paths, change_index
from .scope import changed_paths, review_paths
from .sharding import plan_review
from .testing_inputs import testing_page


def pointers(slot, config, files, contracts):
    own = set(slot['modules'])
    direct = {d for name in own for d in config.get(name).depends_on}
    direct.update(m.name for m in config.modules.values() if own.intersection(m.depends_on))
    return [dict(path=p, reason=('module:' if name in own else 'dependency:') + name)
            for name in sorted(own | direct) for p in (files if name in own else contracts) if config.get(name).contract(p)]


def freeze(repo, left, head, config, rules, *, roster=None, single=False, waive=False, dirty=False, required=False,
           frozen=None, previous=None, prior_plan=None, rules_changed=False, review_snapshot=None, history_verified=False,
           selected=None, repair=False, planned=None, testing_pages=True):
    changed = changed_paths(repo, left, head, dirty)
    contracts = sorted(p for p in changed if any(m.contract(p) for m in config.modules.values()))
    selected_paths = sorted(set(selected)) if selected is not None else (
        sorted(set(frozen['paths'])) if frozen is not None else review_paths(changed, config))
    added = []
    if repair and not dirty and previous and frozen is None:
        added = added_paths(repo, left, head, config, changed, selected_paths, contracts, previous,
                            testing_pages=testing_pages)
    paths = sorted(set(selected_paths) | set(added))
    rows, patches, files = measure_changes(repo, left, head, set(paths) | set(contracts), dirty)
    # 只复用普通历史层的纯计算。diff、属性、树项和补审范围必须先重新取证。
    if planned is not None and frozen is None and not review_snapshot:
        inputs = (config, tuple(config.modules), digest([left, head, rules, roster, single, waive, dirty, required,
                  previous, rules_changed, prior_plan['round_number'] if prior_plan else None,
                  contracts, selected_paths, added, rows, files]))
        if planned.get('inputs') == inputs:
            return materialize(repo, deepcopy(planned['plan']), paths, rows, patches, contracts, added)
    else:
        planned = None
    evidence = frozen or {}
    required = bool(required or dirty or contracts or old_findings(previous) or rules_changed or
                    evidence.get('action') == 'focused' or any(evidence.get('interaction', {}).values()))
    direct, groups, fields = paths, [], {}
    if frozen is not None:
        from .classification import classify, dimensions
        direct, groups, fields = classify(repo, left, head, config, evidence, paths, rows, changed, dirty,
                                          review_snapshot, history_verified, previous, prior_plan)
        required |= bool(groups)
    plan = plan_review(direct, config, rows, rules, roster=roster, single=single, waive=waive, required=required)
    if fields:
        plan.update(**fields, over_capacity_dimensions=dimensions(plan['size']))
        plan['size']['files'] = len(paths)
    moves = exact_moves({p: rows[p] for p in paths})
    plan.update(left=left, head=head, dirty=dirty, single_incremental=single, contract_changes=contracts, exact_moves=moves,
                round_number=prior_plan['round_number'] + 1 if prior_plan else 1,
                rules_changed=rules_changed, integration=evidence)
    if added:
        plan['permission_moves'] = exact_moves({p: rows[p] for p in selected_paths})
    boundary_contracts = contracts
    if review_snapshot and ('rules_or_contract_changed' in evidence['reasons'] or any(m.contracts for m in config.modules.values())):
        from mdf_core.lifecycle.incremental_plan import rule_paths, surface
        # 临时修改也要核对，但不能把已撤销的契约当成 resolved 的净变更证据。
        touched = surface(repo, set(evidence['own_commits']) | set(evidence['incoming_commits']))
        touched.update(p for m in evidence['merges'] for p in m['resolution_paths'])
        if 'rules_or_contract_changed' in evidence['reasons']:
            plan['rule_paths'] = sorted(touched & (rule_paths(repo, left) | rule_paths(repo, head)))
        boundary_contracts = sorted(set(contracts) | {p for p in touched if any(m.contract(p) for m in config.modules.values())})
    edges = graph(plan, config, boundary_contracts, moves, None)
    if direct != paths:
        full = plan_review(paths, config, rows, rules, roster=roster, single=True, waive=waive)
        for edge in graph(full, config, boundary_contracts, moves, None):
            edge['slots'] = sorted(s['slot_id'] for s in plan['slots'] if
                                   {edge['source'], edge['target'], edge['contract']}.intersection(s['modules'] + s['paths']))
            edges.append(edge)
    from .report import require
    from .capacity import enforce
    from .interaction import LIMIT
    unique = {}
    for edge in edges + groups:
        key = edge['boundary_id']
        if key in unique:
            require(dict(edge, slots=[]) == dict(unique[key], slots=[]), '边界 ID 冲突')
            continue
        unique[key] = edge
    plan['boundaries'] = list(unique.values())
    # 边上给出稳定的两端查证入口。未变的消费方也需要在固定树中可定位。
    anchors = {}
    for edge in plan['boundaries']:
        if edge.get('kind') not in {'module_dependency', 'contract_change'}:
            continue
        for side in ('source', 'target'):
            name = edge[side]
            if name in config.modules and name not in anchors:
                module = config.get(name)
                anchors[name] = next((p for p in paths if module in config.fact_owners(p)), None)
                if not anchors[name]:
                    anchors[name] = next((p for p in files if module in config.fact_owners(p)), '.mdf/modules.yaml')
            if name in anchors:
                edge[side + '_path'] = anchors[name]
    for edge in plan['boundaries']:
        enforce(edge, LIMIT)
    if frozen is None:
        restored = sorted(p for p in set(paths) - changed if testing_page(p))
        if restored:
            plan['testing_restored'] = restored
    plan['assigned_previous_findings'] = route(plan, config, previous, moves)
    from .adjudication import summaries
    prior = summaries(previous)
    plan['parent_adjudications'] = {
        key: {f['id']: prior[f['id']] for f in items if f['id'] in prior}
        for key, items in plan['assigned_previous_findings'].items()}
    if previous:
        plan['parent_report_sha256'] = digest({k: v for k, v in previous.items() if k not in ('history', 'local_commits')})
    for slot in plan['slots']:
        slot['contracts'] = pointers(slot, config, files, contracts)
        slot['binary'] = [rows[p] for p in slot['paths'] if rows[p]['is_binary']]
    from .context import rules_fingerprint
    plan['rules_sha256'] = rules_fingerprint(rules)
    plan['plan_sha256'] = digest(plan)
    if planned is not None:
        planned.update(inputs=inputs, plan=deepcopy(plan))
    return materialize(repo, plan, paths, rows, patches, contracts, added)


def materialize(repo, plan, paths, rows, patches, contracts, added):
    result = dict(paths=paths, diff=''.join(patches[p] for p in paths), contract_diffs={p: patches[p] for p in contracts},
                  review_plan=plan, numstat=[{k: rows[p][k] for k in ('path', 'added', 'deleted')} for p in paths])
    if added:
        result.update(repair_added=added, repair_lines=change_index(repo, plan['left'], plan['head'], rows, patches))
        result['testing_repairs'] = {p: dict(path=p, left=plan['left'], head=plan['head'], diff=patches[p],
                                             lines=result['repair_lines'][p]) for p in added if testing_page(p)}
    return result
