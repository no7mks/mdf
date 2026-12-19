"""按冻结分配生成完整、可修改的正向回执 fixture。"""
from mdf_core.reviewing.boundaries import obligations
from mdf_core.reviewing.report import IDENTITY, empty_boundary, history
from mdf_core.reviewing.local_context import shard_packet
from mdf_core.reviewing.attestation import attributes
from mdf_core.reviewing.versions import readable


def point(path, layer, head=None):
    side = 'after' if layer['after'] else 'before'
    version = layer[side]
    text = readable(version) and layer['review_mode'] != 'metadata_only'
    return dict(path=path, layer=layer['layer'], comparison=layer['comparison'], side=side,
                object_id=version['oid'] if version else head, line=1, location_kind='text' if text else 'metadata',
                attributes='' if text else attributes(layer))


def issue(ctx, key, path, *, edge='', cause='', priority=1):
    anchor = dict(path=cause, comparison=1 if cause else 0, boundary_id=edge)
    return dict(id=key, priority=priority, **point(path, ctx['versions'][path][-1]),
                anchors=[anchor] if edge or cause else [], trigger='输入', impact='越界', evidence=path + ':1')


def checked(edge, versions):
    paths = (edge.get(k) for k in ('contract', 'source', 'source_path', 'target_path', 'target'))
    name = next((p for p in paths if versions.get(p)), None)
    return dict(boundary_id=edge['boundary_id'], result='ok', evidence=(name or 'service.py') + ':1',
                locations=[point(name, versions[name][-1])] if name else [], finding_ids=[])


def shard(body, against=False):
    slot = body['slot']
    row = {k: slot[k] for k in ('slot_id', 'shard_id', 'list_sha256')}
    versions = {i['path']: i['comparisons'] for i in slot['items']}
    versions.update(body['contract_versions'])
    checks = [checked(e, versions) for e in body['boundaries']]
    reviewed = []
    for item in slot['items']:
        layers = [dict(comparison=c['comparison'], review_mode=c['review_mode'], evidence=item['path'] + ' 已核对',
                       location=point(item['path'], c, body['head'])) for c in item['comparisons']]
        reviewed.append(dict(item=item['item'], layer_checks=layers))
    row.update(rules_sha256=body['rules_sha256'], handoff_digest=dict(exported_changes=[], boundary_hints=[]),
               incomplete=[], findings=[], reviewed=reviewed, unreviewed=[], boundary_checks=checks, packet_sha256=body['packet_sha256'])
    if not against:
        row.update(id=slot['slot_id'], previous_findings=resolved(body['assigned_previous_findings'], versions))
    return row


def resolved(items, versions):
    result = []
    for f in items:
        path = f.get('current_path', f['path'])
        if path not in versions or f.get('untouched_path'):
            path = next(p for p in versions if versions[p] and versions[p][-1]['review_mode'] != 'required_zero')
        result.append(dict(id=f['id'], state='resolved', evidence=path + ':1', locations=[point(path, versions[path][-1])]))
    return result


def passing(ctx):
    plan = ctx['review_plan']
    against = ctx.get('mode') == 'against'
    assigned = plan['assigned_previous_findings']
    rows = [shard(shard_packet(None, dict(ctx), s), against) for s in plan['slots']]
    boundary = empty_boundary(ctx)
    edges = obligations(plan, rows)
    if edges or assigned['boundary']:
        boundary.update(executed=True, checks=[checked(e, ctx['versions']) for e in edges])
        if not against:
            boundary.update(previous_findings=resolved(assigned['boundary'], ctx['versions']))
    base = dict(schema_version=3, decision='pass', incomplete=[], boundary_review=boundary)
    if against:
        keys = ('mode', 'against', 'head', 'rules_sha256', 'context_sha256', 'paths', 'max_shards')
        return dict(**base, **{key: ctx[key] for key in keys}, plan_mode=plan['mode'], shard_reports=rows, findings=[])
    return dict(**base, **{key: ctx[key] for key in IDENTITY}, reviewers=rows, history=history(ctx), adjudications=[])


def version(path):
    from mdf_core.reviewing.versions import comparison
    return comparison('clean', None, dict(type='blob', mode='100644', oid='e' * 40, size=80, lines=50, binary=False), 1)


def synthetic(ctx):
    from mdf_core.lifecycle.delivery_state import digest
    ctx['versions'] = {p: [version(p)] for p in ctx['paths']}
    plan = ctx['review_plan']
    plan['independent_boundary_ids'] = []
    for slot in plan['slots']:
        items = [dict(item=i, path=p, comparisons=ctx['versions'][p]) for i, p in enumerate(slot['paths'], 1)]
        slot.update(items=items, measurement={}, contracts=[], list_sha256=digest(items), assigned_boundary_ids=[])
    return ctx
