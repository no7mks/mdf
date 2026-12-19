"""将调用方的固定范围、Git 数据与执行计划绑定为一份可重算的审查输入。"""
from mdf_core.lifecycle.delivery_state import digest
from .boundaries import graph
from .capacity import exact_moves, measure_changes
from .incremental_route import old_findings, route
from .scope import changed_paths, review_paths
from .sharding import plan_review


def pointers(slot, config, files, contracts):
    own = set(slot['modules'])
    direct = {d for name in own for d in config.get(name).depends_on}
    direct.update(m.name for m in config.modules.values() if own.intersection(m.depends_on))
    return [dict(path=p, reason=('module:' if name in own else 'dependency:') + name)
            for name in sorted(own | direct) for p in (files if name in own else contracts) if config.get(name).contract(p)]


def freeze(repo, left, head, config, rules, *, roster=None, single=False, max_shards=None, dirty=False, required=False,
           frozen=None, previous=None, prior_plan=None, rules_changed=False, review_snapshot=None, history_verified=False):
    changed = changed_paths(repo, left, head, dirty)
    contracts = sorted(p for p in changed if any(m.contract(p) for m in config.modules.values()))
    paths = sorted(set(frozen['paths'])) if frozen is not None else review_paths(changed, config)
    rows, _, files = measure_changes(repo, left, head, set(paths) | set(contracts), dirty)
    from .versions import freeze_versions
    versions = freeze_versions(repo, left, head, dirty, rows)
    evidence = frozen or {}
    required = bool(required or dirty or contracts or old_findings(previous) or rules_changed or
                    evidence.get('action') == 'focused' or any(evidence.get('interaction', {}).values()))
    direct, groups, fields = paths, [], {}
    if frozen is not None:
        from .classification import classify
        direct, groups, fields = classify(repo, left, head, config, evidence, paths, rows, changed, dirty,
                                          review_snapshot, history_verified, previous, prior_plan)
        required |= bool(groups)
    plan = plan_review(direct, config, rows, rules, roster=roster, single=single, max_shards=max_shards, required=required)
    if fields:
        plan.update(**fields)
        plan['size']['files'] = len(paths)
    for p in direct:
        if p not in versions:
            versions[p] = [dict(layer='clean', comparison=1, before=None, after=None, review_mode='required_zero')]
    moves = exact_moves({p: rows[p] for p in paths})
    plan.update(left=left, head=head, dirty=dirty, single_incremental=single, contract_changes=contracts, exact_moves=moves,
                round_number=prior_plan['round_number'] + 1 if prior_plan else 1,
                rules_changed=rules_changed, integration=evidence)
    boundary_contracts = contracts
    if review_snapshot and ('rules_or_contract_changed' in evidence['reasons'] or any(m.contracts for m in config.modules.values())):
        from mdf_core.lifecycle.incremental_plan import rule_paths, surface
        # 临时修改也要核对，但不能把已撤销的契约当成 resolved 的净变更证据。
        touched = surface(repo, set(evidence['own_commits']) | set(evidence['incoming_commits']))
        touched.update(p for m in evidence['merges'] for p in m['resolution_paths'])
        if 'rules_or_contract_changed' in evidence['reasons']:
            plan['rule_paths'] = sorted(touched & (rule_paths(repo, left) | rule_paths(repo, head)))
        boundary_contracts = sorted(set(contracts) | {p for p in touched if any(m.contract(p) for m in config.modules.values())})
    edges = graph(plan, config, boundary_contracts, moves, None, previous, prior_plan)
    if direct != paths:
        full = plan_review(paths, config, rows, rules, roster=roster, single=True)
        for edge in graph(full, config, boundary_contracts, moves, None, None, None):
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
            require(dict(edge, slots=[], historical=False) == dict(unique[key], slots=[], historical=False), '边界 ID 冲突')
            if edge.get('historical'):
                unique[key]['historical'] = True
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
    independent = []
    checks = []
    for edge in plan['boundaries']:
        own = plan['mode'] == 'standard' and edge.get('kind') in {'contract_change', 'shared_overlap'} and not edge.get('historical')
        (checks if own else independent).append(edge['boundary_id'])
    plan['independent_boundary_ids'] = independent
    plan['assigned_previous_findings'] = route(plan, config, previous, moves)
    from mdf_core.inspection.code_size import code_size_measurements
    names = {p: layers[-1]['after'] for p, layers in versions.items() if layers[-1]['after']}
    for slot in plan['slots']:
        slot['contracts'] = pointers(slot, config, files, contracts)
        counts = {p: names[p]['lines'] for p in slot['paths'] if p in names and names[p]['mode'].startswith('100') and not names[p]['binary']}
        slot['measurement'] = dict(code_size_measurements(counts, names, config), source_ref=None if dirty else head, policy_ref=None if dirty else head)
        slot['binary'] = [p for p in slot['paths'] if rows[p]['is_binary']]
        slot['assigned_boundary_ids'] = checks
        slot['items'] = [dict(item=i, path=p, comparisons=versions[p]) for i, p in enumerate(slot['paths'], 1)]
        slot['list_sha256'] = digest(slot['items'])
        slot['shard_digest'] = slot['list_sha256']
    from .context import rules_fingerprint
    plan['rules_sha256'] = rules_fingerprint(rules)
    plan['contract_versions_sha256'] = digest({p: versions.get(p) for p in boundary_contracts})
    plan['plan_sha256'] = digest(plan)
    return dict(paths=paths, versions=versions,
                review_plan=plan, numstat=[{k: rows[p][k] for k in ('path', 'added', 'deleted')} for p in paths])
