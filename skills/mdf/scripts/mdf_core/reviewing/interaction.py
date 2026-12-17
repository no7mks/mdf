"""按 module 对构造固定的双向索引。清单只在本地派发时落盘。"""
from collections import defaultdict

from mdf_core.lifecycle.delivery_state import digest
from .capacity import MAX_BOUNDARY_BYTES, enforce, serialized

LIMIT = MAX_BOUNDARY_BYTES // 2


def windows(items):
    chunk, size = [], 2
    for item in items:
        width = serialized(item) + 2
        if chunk and size + width > LIMIT:
            yield chunk
            chunk, size = [], 2
        chunk.append(item)
        size += width
    if chunk:
        yield chunk


def descriptor(side, module, number, paths):
    return dict(side=side, module=module, block=number, first=paths[0], last=paths[-1],
                count=len(paths), paths_sha256=digest(paths))


def interaction_groups(config, interaction, left, head, indexes):
    sides = {'branch': defaultdict(list), 'upstream': defaultdict(list)}
    shared = set(interaction.get('files', ()))
    for side, key in [('branch', 'branch_paths'), ('upstream', 'upstream')]:
        for path in sorted(shared | set(interaction.get(key, ())), key=lambda p: (p.rpartition('/')[0], p)):
            owners = config.modules_for_paths(None, [path])
            for name in owners or ['_unowned']:
                sides[side][name].append(path)
    blocks = {}
    for side, modules in sides.items():
        for name in sorted(modules):
            group = blocks[side, name] = []
            for i, chunk in enumerate(windows(modules[name]), 1):
                desc = descriptor(side, name, i, chunk)
                indexes[desc['paths_sha256']] = chunk
                group.append(desc)
    edges, primary = [], {}

    def add(source, target, body):
        contract = digest(body)
        key = digest([1, 'integration_interaction', source, target, contract])
        edge = dict(kind='integration_interaction', source=source, target=target, contract=contract,
                    interaction=body, boundary_id='b01-' + key[:20], slots=[])
        enforce(edge, LIMIT)
        edges.append(edge)
        return edge['boundary_id']

    for (side, name), group in blocks.items():
        other = 'upstream' if side == 'branch' else 'branch'
        peers = [desc for peer in sorted(sides[other])
                 if name == peer or ('_unowned' not in (name, peer) and config.interacting([name], [peer]))
                 for desc in blocks[other, peer]]
        refs = []
        for chunk in windows(peers):
            key = digest(chunk)
            indexes[key] = chunk
            refs.append(key)
        for desc in group:
            paths = indexes[desc['paths_sha256']]
            common = sorted(shared.intersection(paths))
            if common:
                indexes[digest(common)] = common
            body = dict(left=left, head=head, block=desc, peers=refs, shared_sha256=digest(common) if common else None)
            key = add(side, other, body)
            if side == 'upstream':
                primary.update(dict.fromkeys(paths, key))
    for oid in sorted(set(interaction.get('unknown_merges', ()))):
        add('merge', 'unknown', dict(commit=oid))
    return edges, primary


def members(plan, edge):
    body = edge.get('interaction', {})
    if 'block' not in body:
        return [], []
    indexes = plan['indexes']
    paths = indexes[body['block']['paths_sha256']]
    peers = [desc for key in body['peers'] for desc in indexes[key]]
    return paths, peers


def inherit(plan, prior, edge):
    body = edge['interaction']
    if 'block' in body:
        _, peers = members(prior, edge)
        keys = [body['block']['paths_sha256'], body['shared_sha256'], *body['peers'], *(d['paths_sha256'] for d in peers)]
        plan.setdefault('indexes', {}).update({k: prior['indexes'][k] for k in keys if k})
