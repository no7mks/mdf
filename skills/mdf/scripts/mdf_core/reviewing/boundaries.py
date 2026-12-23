"""静态边界图、动态 handoff 义务与按边分页。"""
from copy import deepcopy
from sys import maxsize

from mdf_core.lifecycle.delivery_state import digest
from mdf_core.lifecycle.incremental_plan import dependents
from .capacity import MAX_BOUNDARY_BYTES, hunks, serialized


def graph(plan, config, contracts, moves, interaction):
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
    return [edges[k] for k in sorted(edges)]


def obligations(plan, reviewers):
    edges = [e for e in plan['boundaries'] if 'cumulative' not in e]
    fields = [('boundary_hints', 'hint')]
    if plan['mode'] == 'sharded' and len(plan['slots']) > 1:
        fields.append(('exported_changes', 'export'))
    for row in reviewers:
        slot = row['slot_id']
        for name, prefix in fields:
            for i, text in enumerate(row['handoff_digest'][name]):
                edges.append(dict(boundary_id=f'{prefix}:{slot}:{i}', slots=[slot], evidence=text))
    return edges + [e for e in plan['boundaries'] if 'cumulative' in e]


def pages(ctx, reviewers, submission=None, *, checked=None):
    plan = ctx['review_plan']
    edges = obligations(plan, reviewers)
    assigned = sorted(plan['assigned_previous_findings']['boundary'], key=lambda f: f['id'])
    if not edges and not assigned:
        return []
    from .prompts import protocol
    base = dict(instructions=protocol('影响与复核') + '\n' + '只读核对接口契约、数据流转、错误传播与共享状态。按边、摘要或旧项引用路径查证，允许 grep、'
                             'git diff <left> <head> -- <path> 和 git show <ref>:<path>。禁止改写文件或运行 tests。'
                             '只为 expected_boundary_ids 逐项给出带定位证据的 check。旧项另填复核表，未触及却判已修须引本轮变化的 path:line。',
                left=ctx['review_base'], head=ctx['review_head'], policy_ref=ctx['policy_ref'],
                rules_sha256=ctx['rules_sha256'], round_number=plan['round_number'],
                receipts_sha256=digest(reviewers), model=plan['slots'][0]['model'])
    if plan.get('segment'):
        base['instructions'] += ' 累计边限本边 origins 和 anchors，引用准确 path:line 或 ref:path。纯 chmod 引完整 commit、路径和新旧 mode。'
    digests = {r['slot_id']: r['handoff_digest'] for r in reviewers}
    base.update(plan_sha256=plan.get('plan_sha256'), submission_sha256=submission or digest(reviewers))
    from mdf_core.hub.envelope import HUB_WRAPPER_BYTES
    reserve = ctx.get('hub_overhead', {}).get('boundary', HUB_WRAPPER_BYTES if submission else 0)
    if not submission:
        from .prompts import boundary_prompt
        reserve = len(boundary_prompt(plan['round_number'], 1).encode())
    limit = MAX_BOUNDARY_BYTES - reserve

    # 首个新 ID 固定为 1。后页合并条目时按聚合列表的最大长度预留起号，单项不可拆，CI 派发时用实际起号复核。
    later = limit if submission else MAX_BOUNDARY_BYTES - len(boundary_prompt(plan['round_number'], maxsize + 1).encode())

    if checked is not None:
        # base 包含本次重读的协议、回执摘要和交卷时间摘要。
        inputs = digest([base, edges, assigned, plan['parent_adjudications']['boundary'], ctx['contract_diffs'],
                         limit, later, MAX_BOUNDARY_BYTES, bool(submission)])
        prior = checked.get('pages')
        if prior and prior[0] == inputs:
            return deepcopy(prior[1])
    batches = _paginate(ctx, edges, assigned, base, digests, limit, later, submission)
    if checked is not None:
        checked['pages'] = inputs, deepcopy(batches)
    return batches


def _paginate(ctx, edges, assigned, base, digests, limit, later, submission):
    plan = ctx['review_plan']
    bound = len(edges) + len(assigned)

    headers = {}

    def packet(start, stop, compact=False):
        group = edges[start:stop]
        previous = assigned[max(0, start - len(edges)):max(0, stop - len(edges))]
        contracts = {e['contract'] for e in group if e.get('kind') == 'contract_change' and 'cumulative' not in e}
        patches = {p: ctx['contract_diffs'].get(p, '') for p in sorted(contracts)}
        if compact:
            patches = {p: headers.get(p, []) for p in patches}
            group = [dict(e, cumulative=dict(e['cumulative'], contract_diffs={
                p: [h['range'] for h in hunks(raw)] for p, raw in e['cumulative']['contract_diffs'].items()
            })) if 'cumulative' in e else e for e in group]
        # 分页时每条动态边已携带完整原文。只附当前页涉及的条目，避免静态边重复注入所有交接摘要。
        selected = {}
        if compact:
            for edge in group:
                if edge['boundary_id'].startswith(('hint:', 'export:')):
                    prefix, slot, i = edge['boundary_id'].split(':')
                    name = 'boundary_hints' if prefix == 'hint' else 'exported_changes'
                    row = selected.setdefault(slot, dict(boundary_hints=[], exported_changes=[]))
                    row[name].append(digests[slot][name][int(i)])
        prior = plan['parent_adjudications']['boundary']
        return dict(**base, boundaries=group, contracts=patches, expected_boundary_ids=[e['boundary_id'] for e in group],
                    handoff_digest=selected if compact else digests,
                    parent_adjudications={f['id']: prior[f['id']] for f in previous if f['id'] in prior},
                    assigned_previous_findings=previous, page_index=bound, total_pages=bound)

    def fits(page, available):
        return serialized(dict(page, packet_sha256='0' * 64)) <= available

    full = packet(0, bound)
    full.update(page_index=1, total_pages=1)
    batches = []
    if fits(full, limit):
        batches.append(full)
    else:
        headers.update({p: [h['range'] for h in hunks(raw)] for p, raw in ctx['contract_diffs'].items()})
        # Hub 多页时 claim 只带索引。每个独立授权页不重复计算索引和 claim 外壳。
        compact = packet(0, bound, True)
        compact.update(page_index=1, total_pages=1)
        if fits(compact, limit):
            return [dict(compact, packet_sha256=digest(compact))]
        if submission and bound > 1:
            limit = later = MAX_BOUNDARY_BYTES
        start = 0
        while start < bound:
            low, high = start + 1, bound - 1 if start == 0 and bound > 1 else bound
            while low < high:
                mid = (low + high + 1) // 2
                if fits(packet(start, mid, True), later if start else limit):
                    low = mid
                else:
                    high = mid - 1
            batches.append(packet(start, low, True))
            start = low
    for i, page in enumerate(batches, 1):
        page.update(page_index=i, total_pages=len(batches))
        page['packet_sha256'] = digest(page)
        enforce_page(page, limit)
    return batches


def enforce_page(page, limit):
    size = serialized(page)
    if size > limit:
        from mdf_core.foundation.errors import MDFError
        key = (page['expected_boundary_ids'] or [page['assigned_previous_findings'][0]['id']])[0]
        raise MDFError(f"边界项 {key} 超限，需要 {size} B，可用 {limit} B", code="review_capacity")
