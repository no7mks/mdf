"""只分配已冻结的路径。按依赖、目录和路径全序连续装箱。"""
import os
import re
from collections import defaultdict

from mdf_core.execution.modules import match
from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest
from .capacity import enforce, metrics, serialized

MAX_MODULES_PER_SHARD = 4


def specificity(pattern):
    parts = pattern.replace('\\', '/').split('/')
    literal = next((i for i, part in enumerate(parts) if re.search(r'[*?\[]', part)), len(parts))
    return literal, len(re.sub(r'[*?\[\]]', '', pattern))


def bucket(config, path, overlaps):
    owners = {m.name: max((specificity(p) for p in m.sourceset if match(path, p)), default=(0, 0))
              for m in config.fact_owners(path)}
    if not owners:
        return '_unowned'
    if len(owners) > 1:
        overlaps[path] = sorted(owners)
    best = max(owners.values())
    winners = [name for name in owners if owners[name] == best]
    return 'module:' + winners[0] if len(winners) == 1 else 'shared:' + '+'.join(sorted(owners))


def module_order(config):
    ordered = []
    seen = set()

    def visit(name):
        if name not in seen:
            seen.add(name)
            for dependency in sorted(config.get(name).depends_on):
                visit(dependency)
            ordered.append(name)

    for name in config.names():
        visit(name)
    return {name: i for i, name in enumerate(ordered)}


def split_directory(paths, over):
    if not paths:
        return
    if not over(paths):
        yield paths
        return
    base = os.path.commonpath([os.path.dirname(p) for p in paths])
    groups = defaultdict(list)
    for path in paths:
        first, slash, _ = path.removeprefix(base + '/' if base else '').partition('/')
        groups[first if slash else ''].append(path)
    for key, group in sorted(groups.items()):
        if key:
            yield from split_directory(group, over)
            continue
        pending = []
        for path in group:
            if pending and over([*pending, path]):
                yield pending
                pending = []
            pending.append(path)
        if pending:
            yield pending


def partition(paths, config, rows, labels, target):
    def over(names):
        return metrics(rows[p] for p in names)['over_capacity']

    order = module_order(config)
    groups = defaultdict(list)
    for p in paths:
        label = labels[p]
        groups[label, p.split('/')[0] if label == '_unowned' and '/' in p else ''].append(p)
    atoms = []
    for (label, _), group in sorted(groups.items()):
        rank = order[label[7:]] if label.startswith('module:') else min(
            (order[m.name] for m in config.fact_owners(group[0])), default=len(order))
        small = []
        for p in group:
            if over([p]):
                atoms.append((rank, label, [p]))
            else:
                small.append(p)
        atoms.extend((rank, label, unit) for unit in split_directory(small, over))
    packed = []
    names = set()
    for i, (_, label, unit) in enumerate(sorted(atoms)):
        modules = {m.name for p in unit for m in config.fact_owners(p)}
        if (packed and len(packed) + len(atoms) - i > target and len(names | modules) <= MAX_MODULES_PER_SHARD
                and not over(packed[-1] + unit)):
            packed[-1].extend(unit)
            names.update(modules)
        else:
            packed.append(unit)
            names = modules
    return packed


def _verify_plan_invariants(paths, plan):
    seen = set()
    for slot in plan['slots']:
        own = set(slot['paths'])
        if ((paths and not own) or len(own) != len(slot['paths']) or
                (plan['mode'] == 'sharded' and seen & own) or
                (plan['mode'] == 'standard' and own != set(paths)) or
                (not plan['capacity_waived'] and not slot['within_capacity'] and len(own) != 1)):
            raise MDFError('分片覆盖、互斥或容量异常', code='invalid_review_plan')
        seen.update(own)
    if seen != set(paths):
        raise MDFError('分片覆盖不完整', code='invalid_review_plan')


def plan_review(paths, config, rows, rules, *, roster=None, single=False, waive=False, required=False):
    paths = sorted(set(paths))
    enforce(rules)
    roster = roster or {}
    strategy = 'replicate' if single else roster.get('review_strategy', 'replicate')
    count = 1 if single or not paths else roster.get('reviewers', 1)
    size = metrics(rows[p] for p in paths)
    automatic = size['over_capacity'] and not waive
    overlaps = {}
    labels = {p: bucket(config, p, overlaps) for p in paths}
    if not paths:
        chunks = [[]] if required else []
    elif automatic or strategy == 'partition':
        chunks = partition(paths, config, rows, labels, count if strategy == 'partition' else 1)
    else:
        chunks = [paths.copy() for _ in range(count)]
    sharded = automatic or (strategy == 'partition' and len(chunks) > 1)
    mode = 'sharded' if sharded else 'standard' if chunks else 'skip'
    request = roster.get('models', {}).get('code-review', '')
    models = [m.strip() for m in re.split('[,，、]', request) if m.strip()] or [None]
    slots = []
    for i, chunk in enumerate(chunks):
        chunk.sort()
        buckets = sorted({labels[p] for p in chunk})
        slug = re.sub('[^a-z0-9_-]+', '-', buckets[0].lower()).strip('-')[:40] if buckets else ''
        capacity = metrics(rows[p] for p in chunk)
        oversized = len(chunk) == 1 and capacity['over_capacity']
        slots.append(dict(slot_id=f'r{i+1}', shard_id=f's{i+1:02}-{slug}' if sharded else 'full',
                          paths=chunk, buckets=buckets, modules=sorted({m.name for p in chunk for m in config.fact_owners(p)}),
                          model=models[i % len(models)], within_capacity=not capacity['over_capacity'],
                          oversized_single_file=oversized, shard_digest=digest([(p, rows[p]['diff_sha256']) for p in chunk]), **capacity))
    plan = dict(mode=mode, slots=slots, shared_overlaps=overlaps, capacity_waived=waive,
                effective_strategy='partition' if sharded else strategy, auto_switched=automatic and strategy == 'replicate',
                size=dict(**size, lines=size['diff_lines'], files=len(paths), fixed_overhead_bytes=serialized(rules), reviewers=len(slots)))
    _verify_plan_invariants(paths, plan)
    return plan
