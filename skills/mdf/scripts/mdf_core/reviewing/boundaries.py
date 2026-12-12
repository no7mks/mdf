"""静态边界图、动态 handoff 义务与按边分页。"""
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.lifecycle.incremental_plan import dependents
from .capacity import MAX_BOUNDARY_BYTES, enforce, hunks, serialized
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
    paths = sorted(index)
    for edge in affected_edges(previous, prior_plan, paths, contracts, config):
        if 'kind' in edge:
            extra = {'interaction': edge['interaction']} if 'interaction' in edge else {}
            add(edge['kind'], edge['source'], edge['target'], edge['contract'], **extra)
        else:
            key = digest(edge)
            edges[key] = dict(edge, boundary_id='prior-' + key[:20], slots=sorted(set(index.values())))
    return [edges[k] for k in sorted(edges)]


def obligations(plan, reviewers):
    edges = list(plan['boundaries'])
    if edges or plan['mode'] == 'sharded' and len(reviewers) > 1:
        for row in reviewers:
            slot = row['slot_id']
            for name, prefix in [('boundary_hints', 'hint'), ('exported_changes', 'export')]:
                for i, text in enumerate(row['handoff_digest'][name]):
                    edges.append(dict(boundary_id=f'{prefix}:{slot}:{i}', slots=[slot], evidence=text))
    return edges


def pages(ctx, reviewers):
    plan = ctx['review_plan']
    edges = obligations(plan, reviewers)
    if not edges:
        return []
    base = dict(instructions='只读核对接口契约、数据流转、错误传播与共享状态。仅按边或摘要引用查证，允许 grep、'
                             'git diff <left> <head> -- <path> 和 git show <ref>:<path>。禁止改写文件或运行 tests。',
                left=ctx['review_base'], head=ctx['review_head'], policy_ref=ctx['policy_ref'],
                rules_sha256=ctx['rules_sha256'], round_number=plan['round_number'],
                receipts_sha256=digest(reviewers), model=plan['slots'][0]['model'])
    digests = {r['slot_id']: r['handoff_digest'] for r in reviewers}
    previous = plan['assigned_previous_findings']['boundary']

    headers = {}

    def packet(group, compact=False, first=True):
        contracts = {e['contract'] for e in group if e.get('kind') == 'contract_change'}
        patches = {p: ctx['contract_diffs'].get(p, '') for p in sorted(contracts)}
        if compact:
            patches = {p: headers.get(p, []) for p in patches}
        # 分页时每条动态边已携带完整原文。只附当前页涉及的条目，避免静态边重复注入所有交接摘要。
        selected = {}
        if compact:
            for edge in group:
                if edge['boundary_id'].startswith(('hint:', 'export:')):
                    prefix, slot, i = edge['boundary_id'].split(':')
                    name = 'boundary_hints' if prefix == 'hint' else 'exported_changes'
                    row = selected.setdefault(slot, dict(boundary_hints=[], exported_changes=[]))
                    row[name].append(digests[slot][name][int(i)])
        return dict(**base, boundaries=group, contracts=patches, expected_boundary_ids=[e['boundary_id'] for e in group],
                    handoff_digest=selected if compact else digests,
                    assigned_previous_findings=previous if first else [])

    limit = MAX_BOUNDARY_BYTES - 256
    full = packet(edges)
    if serialized(full) <= limit:
        return [full]
    headers.update({p: [h['range'] for h in hunks(raw)] for p, raw in ctx['contract_diffs'].items()})
    batches = []
    start = 0
    while start < len(edges):
        low, high = start + 1, len(edges)
        while low < high:
            mid = (low + high + 1) // 2
            if serialized(packet(edges[start:mid], True, not batches)) <= limit:
                low = mid
            else:
                high = mid - 1
        page = packet(edges[start:low], True, not batches)
        enforce(page, limit)
        batches.append(page)
        start = low
    return batches
