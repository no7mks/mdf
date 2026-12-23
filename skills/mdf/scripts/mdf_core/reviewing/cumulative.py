"""跨段契约检查以实际 Git 输入去重，授权只随所属边进入 2B。"""
from mdf_core.execution.modules import source_modules
from mdf_core.lifecycle.delivery_state import digest, read_json
from .capacity import measure_changes
from .report import require


def inputs(repo, edge, left, head, rules, changed):
    config = source_modules(repo, head)[0]
    consumer = config.get(edge['target'])
    paths = sorted(p for p in changed if consumer in config.fact_owners(p) and p != edge['contract'])
    if not paths:
        from .capacity import tree
        files = sorted(tree(repo, left).keys() | tree(repo, head).keys())
        paths = [next((p for p in files if consumer in config.fact_owners(p)), '.mdf/modules.yaml')]
    sides = [('contract', edge['contract']), *(('consumer', p) for p in paths)]
    rows, patches, _ = measure_changes(repo, left, head, {p for _, p in sides})
    anchors, evidence = [], []
    for side, path in sides:
        row = rows[path]
        blob = row['after'] or row['before']
        require(blob, f'{path} 缺少固定锚点')
        anchors.append(dict(side=side, path=path, ref=head if row['after'] else left, mode=blob['mode'], oid=blob['oid']))
        evidence.append([side, path, row['before'], row['after'], row['diff_sha256']])
    key = digest([edge['kind'], edge['source'], edge['target'], edge['contract'], rules, evidence])
    return key, anchors, patches[edge['contract']]


def build(ctx, reviewers):
    repo, outer, step, last, coverage, origins = ctx['segment_range']
    plan = ctx['review_plan']
    paths = ctx['paths']
    origin = dict(index=step['index'], parent=step['parent'], commit=step['commit'], step_sha256=digest(step),
                  paths=paths, inputs_sha256=digest(ctx['packets']), receipts_sha256=digest(reviewers))
    edges = [e for e in plan['boundaries'] if e.get('kind') == 'contract_change' and 'cumulative' not in e]
    keys = {}
    for edge in edges:
        key, _, _ = inputs(repo, edge, plan['left'], plan['head'], plan['rules_sha256'], paths)
        keys[key] = edge['boundary_id']
    ctx['coverage'] = keys
    ctx['origin'] = dict(origin=origin, edges=edges, keys=[])
    if step['index'] != last:
        return
    left, head = outer['left'], outer['head']
    sources = [*origins, ctx['origin']]
    candidates = {e['boundary_id']: e for source in sources for e in source['edges']}
    if not candidates:
        return
    from .rechecks import changes_net
    net = changes_net(repo, left, head)
    touched = {p for source in sources for p in source['origin']['paths']} & set(net)
    extra = {}
    for edge in candidates.values():
        if edge['contract'] not in net:
            continue
        key, anchors, patch = inputs(repo, edge, left, head, plan['rules_sha256'], touched)
        ctx['origin']['keys'].append(key)
        if key in coverage or key in keys:
            continue
        relevant = {a['path'] for a in anchors}
        relevant.add(edge.get('target_path'))
        refs = []
        for source in sources:
            row = source['origin']
            used = sorted(relevant.intersection(row['paths']))
            if used:
                refs.append(dict(row, paths=used))
        if len(refs) < 2:
            ctx['origin']['keys'].pop()
            continue
        cumulative = dict(left=left, head=head, coverage_key=key, origins=refs, anchors=anchors,
                          contract_diffs={edge['contract']: patch})
        bid = 'cum:' + digest([outer['delivery'], plan['segment']['parent_layer_sha256'], last, cumulative])
        extra[key] = dict(edge, boundary_id=bid, cumulative=cumulative, source_path=edge['contract'], target_path=anchors[1]['path'])
        keys[key] = bid
    if extra:
        regular = [e for e in plan['boundaries'] if 'cumulative' not in e]
        ctx['review_plan'] = dict(plan, boundaries=regular + [extra[k] for k in sorted(extra)])


def collect_coverage(ctx, folder, coverage, origins):
    origins.append(ctx['origin'])
    if not ctx['coverage']:
        return
    packet = read_json(folder / 'boundary-packet.json')
    pages = packet.get('total_pages', 1)
    for i in range(1, pages + 1):
        name = 'boundary' if pages == 1 else f'boundary-{i}'
        page = packet if pages == 1 else read_json(folder / (name + '.json'))
        receipt = read_json(folder / 'reports' / (name + '.json'))
        for key, bid in ctx['coverage'].items():
            if bid in page['expected_boundary_ids']:
                coverage.setdefault(key, dict(coverage_key=key, index=ctx['origin']['origin']['index'], boundary_id=bid,
                                              page=i, receipts_sha256=digest(receipt)))
    require(ctx['coverage'].keys() <= coverage.keys(), '累计交互缺少原始 check')
