"""按冻结分配生成完整、可修改的正向回执 fixture。"""
from mdf_core.reviewing.boundaries import obligations
from mdf_core.reviewing.report import IDENTITY, empty_boundary, history


def shard(slot, rules, against=False, assigned=()):
    row = {k: slot[k] for k in ('slot_id', 'shard_id', 'paths')}
    row.update(rules_sha256=rules, handoff_digest=dict(exported_changes=[], boundary_hints=[]), incomplete=[], findings=[])
    if not against:
        row.update(id=slot['slot_id'], previous_findings=resolved(assigned))
    return row


def resolved(items):
    return [dict(id=f['id'], state='resolved', evidence=f["path"] + ':1') for f in items]


def passing(ctx):
    plan = ctx['review_plan']
    against = ctx.get('mode') == 'against'
    assigned = plan['assigned_previous_findings']
    rows = [shard(s, ctx['rules_sha256'], against, assigned[s['slot_id']]) for s in plan['slots']]
    boundary = empty_boundary(ctx)
    edges = obligations(plan, rows)
    if edges or assigned['boundary']:
        boundary.update(executed=True, checks=[dict(boundary_id=e['boundary_id'], result='ok', evidence=plan['head']) for e in edges])
        if not against:
            boundary.update(previous_findings=resolved(assigned['boundary']))
    base = dict(schema_version=3, decision='pass', incomplete=[], boundary_review=boundary)
    if against:
        keys = ('mode', 'against', 'head', 'rules_sha256', 'context_sha256', 'paths')
        return dict(**base, **{key: ctx[key] for key in keys}, plan_mode=plan['mode'], shard_reports=rows, findings=[])
    return dict(**base, **{key: ctx[key] for key in IDENTITY}, reviewers=rows, history=history(ctx), closures=[], adjudications=[])


def local_request(run):
    import json
    plan = json.loads((run / 'plan.json').read_text())
    rows = [json.loads(p.read_text()) for p in (run / 'reports').glob('*.json')
            if p.name != 'boundary.json' or not (run / 'reports/boundary-1.json').exists()]
    items = []
    closed = []
    for row in rows:
        for finding in row['findings']:
            level = finding['priority']
            items.append(dict(id=finding['id'], decision='accepted', reason='仅影响局部诊断，待跟进' if level > 1 else '合法入口失败',
                              evidence=[f"{finding['path']}:{finding['line']}"], needs_reproduction=False,
                              impact_priority=level, disposition='must_fix' if level <= 1 else 'follow_up', impact_basis='',
                              reproduction='static', reproduction_result='静态证据，未构造红测', processing_priority=min(3, level + 1)))
        for old in row['previous_findings']:
            if old['state'] == 'not_applicable':
                closed.append(dict(id=old['id'], reason='已核实唯一入口固定传值，旧前提不成立', evidence=[old['evidence']]))
    return dict(plan_sha256=plan['plan_sha256'], previous_sha256=None, basis='核实各入口和测试', adjudications=items, closures=closed)


def submit_verdict(exe, repo, run, request):
    import json
    from mdf_test_support import mdf
    path = repo.parent / 'decisions.json'
    path.write_text(json.dumps(request))
    return mdf(exe, 'review-packet', '--repo', str(repo), '--output-dir', str(run), '--stage', 'adjudicate', '--adjudications-file', str(path))


def adjudicate(exe, repo, run, *, downgrade=False):
    from mdf_test_support import payload
    request = local_request(run)
    if downgrade:
        request['adjudications'][0].update(impact_priority=2, disposition='follow_up', impact_basis='入口回退生效，只有可选诊断缺失')
    return payload(submit_verdict(exe, repo, run, request))['result']


def new_id(packet):
    """规则变化保全旧包后，完整重审沿用轮次，须避开同轮已交 ID。"""
    old = {f['id'] for f in packet['assigned_previous_findings']}
    prefix = f"r{packet['round_number']}-{packet['slot']['slot_id']}-f"
    return next(prefix + str(n) for n in range(1, len(old) + 2) if prefix + str(n) not in old)
