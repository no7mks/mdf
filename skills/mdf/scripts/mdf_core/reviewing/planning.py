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


def freeze(repo, left, head, config, rules, *, roster=None, single=False, waive=False, dirty=False, required=False,
           frozen=None, previous=None, prior_plan=None, rules_changed=False):
    changed = changed_paths(repo, left, head, dirty)
    contracts = sorted(p for p in changed if any(m.contract(p) for m in config.modules.values()))
    paths = sorted(set(frozen['paths'])) if frozen is not None else review_paths(changed, config)
    rows, patches, files = measure_changes(repo, left, head, set(paths) | set(contracts), dirty)
    evidence = frozen or {}
    required = bool(required or dirty or contracts or old_findings(previous) or rules_changed or
                    evidence.get('action') == 'focused' or any(evidence.get('interaction', {}).values()))
    plan = plan_review(paths, config, rows, rules, roster=roster, single=single, waive=waive, required=required)
    moves = exact_moves({p: rows[p] for p in paths})
    plan.update(left=left, head=head, dirty=dirty, single_incremental=single, contract_changes=contracts, exact_moves=moves,
                round_number=prior_plan['round_number'] + 1 if prior_plan else 1,
                rules_changed=rules_changed, integration=evidence)
    plan['boundaries'] = graph(plan, config, contracts, moves, evidence.get('interaction'), previous, prior_plan)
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
    plan['assigned_previous_findings'] = route(plan, config, previous, moves)
    for slot in plan['slots']:
        slot['contracts'] = pointers(slot, config, files, contracts)
        slot['binary'] = [rows[p] for p in slot['paths'] if rows[p]['is_binary']]
        if slot['oversized_single_file']:
            slot['hunks'] = rows[slot['paths'][0]]['hunks']
    from .context import rules_fingerprint
    plan['rules_sha256'] = rules_fingerprint(rules)
    plan['plan_sha256'] = digest(plan)
    return dict(paths=paths, diff=''.join(patches[p] for p in paths), contract_diffs={p: patches[p] for p in contracts},
                review_plan=plan, numstat=[{k: rows[p][k] for k in ('path', 'added', 'deleted')} for p in paths])
