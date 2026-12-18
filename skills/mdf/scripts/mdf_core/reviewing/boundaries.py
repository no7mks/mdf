"""静态边界图、动态 handoff 义务与按边分页。"""
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.lifecycle.incremental_plan import dependents
from .capacity import MAX_BOUNDARY_BYTES, serialized
from .incremental_route import affected_edges


def graph(plan, config, contracts, moves, interaction, previous, prior_plan):
    slots = plan['slots']
    index = {p: s['slot_id'] for s in slots for p in s['paths']}
    by_module = {m: set() for m in config.names()}
    for slot in slots:
        for module in slot['modules']:
            by_module[module].add(slot['slot_id'])
    edges = {}

    def add(kind, source, target, contract='', **extra):
        key = digest([1, kind, source, target, contract])
        involved = by_module.get(source, set()) | by_module.get(target, set())
        involved.update(index[p] for p in (source, target, contract) if p in index)
        edges[key] = dict(kind=kind, source=source, target=target, contract=contract,
                          slots=sorted(involved), boundary_id='b01-' + key[:20], **extra)

    for name in config.names():
        module = config.get(name)
        for dep in module.depends_on:
            here, there = by_module[name], by_module[dep]
            if plan['mode'] == 'sharded' and len(slots) > 1 and (here or there) and (not here or not there or len(here | there) > 1):
                add('module_dependency', name, dep)
        for path in contracts:
            if module.contract(path):
                for consumer in sorted(set(dependents(config, [name])) - {name}) or [name]:
                    add('contract_change', name, consumer, path)
    for path, names in plan['shared_overlaps'].items():
        add('shared_overlap', path, '+'.join(names))
    for old, new in moves.items():
        if index.get(old) != index.get(new) and old in index and new in index:
            add('cross_shard_move', old, new)
    if interaction and any(interaction.values()):
        add('integration_interaction', 'branch', 'upstream', digest(interaction), interaction=interaction)
    paths = [row['path'] for row in plan['classification']['paths']] if 'classification' in plan else sorted(index)
    for edge in affected_edges(previous, prior_plan, paths, contracts, config):
        if 'kind' in edge:
            if 'interaction' in edge:
                from .interaction import inherit
                inherit(plan, prior_plan, edge)
            extra = {'interaction': edge['interaction']} if 'interaction' in edge else {}
            add(edge['kind'], edge['source'], edge['target'], edge['contract'], historical=True, **extra)
        else:
            key = digest(edge)
            edges[key] = dict(edge, boundary_id='prior-' + key[:20], slots=sorted(set(index.values())))
    return [edges[k] for k in sorted(edges)]


def obligations(plan, reviewers):
    selected = set(plan['independent_boundary_ids'])
    edges = [edge for edge in plan['boundaries'] if edge['boundary_id'] in selected]
    if edges or plan['mode'] == 'sharded' and len(reviewers) > 1:
        for row in reviewers:
            slot = row['slot_id']
            for name, prefix in [('boundary_hints', 'hint'), ('exported_changes', 'export')]:
                for i, text in enumerate(row['handoff_digest'][name]):
                    edges.append(dict(boundary_id=f'{prefix}:{slot}:{i}', slots=[slot], evidence=text))
    return edges


def pages(ctx, reviewers, submission=None, *, next_finding=1):
    plan = ctx['review_plan']
    edges = obligations(plan, reviewers)
    assigned = sorted(plan['assigned_previous_findings']['boundary'], key=lambda f: f['id'])
    if not edges and not assigned:
        return []
    from .dispatch import boundary, overhead, budget
    base = dict(instructions='独立核对本页义务。按冻结版本自主查证，禁止写入、运行测试或读取其他报告。',
                left=ctx['review_base'], head=ctx['review_head'], policy_ref=ctx['policy_ref'],
                rules_sha256=ctx['rules_sha256'], round_number=plan['round_number'],
                receipts_sha256=digest(reviewers), model=plan['slots'][0]['model'])
    digests = {r['slot_id']: r['handoff_digest'] for r in reviewers}
    base.update(plan_sha256=plan.get('plan_sha256'), submission_sha256=submission or digest(reviewers))
    bound = len(edges) + len(assigned)

    def packet(start, stop, compact=False):
        group = edges[start:stop]
        previous = assigned[max(0, start - len(edges)):max(0, stop - len(edges))]
        contracts = {e.get(k) for e in group if e.get('kind') != 'integration_interaction'
                     for k in ('contract', 'source', 'target', 'source_path', 'target_path') if e.get(k) in ctx['versions']}
        pointers = {p: dict(left=plan['left'], head=plan['head'], comparisons=ctx['versions'].get(p, [])) for p in sorted(contracts)}
        # 分页时每条动态边已携带完整原文。只附当前页涉及的条目，避免静态边重复注入所有交接摘要。
        selected = {}
        if compact:
            for edge in group:
                if edge['boundary_id'].startswith(('hint:', 'export:')):
                    prefix, slot, i = edge['boundary_id'].split(':')
                    name = 'boundary_hints' if prefix == 'hint' else 'exported_changes'
                    row = selected.setdefault(slot, dict(boundary_hints=[], exported_changes=[]))
                    row[name].append(digests[slot][name][int(i)])
        return dict(**base, boundaries=group, contracts=pointers, expected_boundary_ids=[e['boundary_id'] for e in group],
                    handoff_digest=selected if compact else digests,
                    assigned_previous_findings=previous, page_index=bound, total_pages=bound)

    reserve = ctx.get('hub_overhead', {}).get('boundary', 0)
    if 'delivery_binding' in ctx:
        base['delivery_binding'] = ctx['delivery_binding']

    def reserved(page):
        return max(reserve, overhead(boundary(page, next_finding), 'cursor'))

    def fits(page):
        return serialized(dict(page, packet_sha256='0' * 64)) <= MAX_BOUNDARY_BYTES - reserved(page)

    full = packet(0, bound)
    full.update(page_index=1, total_pages=1)
    batches = []
    if fits(full):
        batches.append(full)
    else:
        start = 0
        while start < bound:
            low, high = start + 1, bound
            smallest = packet(start, low, True)
            if not fits(smallest):
                # 搜索预留最大页数，单项先核对页号与页数的下界，再以实际页表终检。
                minimum = len(batches) + 1
                first = dict(smallest, page_index=minimum, total_pages=minimum, packet_sha256='0' * 64)
                budget(first, MAX_BOUNDARY_BYTES, reserved(first))
                batches.append(smallest)
                start = low
                continue
            while low < high:
                mid = (low + high + 1) // 2
                if fits(packet(start, mid, True)):
                    low = mid
                else:
                    high = mid - 1
            batches.append(packet(start, low, True))
            start = low
    for i, page in enumerate(batches, 1):
        page.update(page_index=i, total_pages=len(batches))
        page['packet_sha256'] = digest(page)
        budget(page, MAX_BOUNDARY_BYTES, reserved(page))
    return batches
