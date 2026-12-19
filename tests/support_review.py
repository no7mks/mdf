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
    return dict(**base, **{key: ctx[key] for key in IDENTITY}, reviewers=rows, history=history(ctx), adjudications=[])
