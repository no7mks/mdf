"""只分配已冻结的路径。按依赖、目录和路径全序连续装箱。"""
import os
import re
from bisect import bisect_left
from collections import defaultdict
from itertools import groupby

from mdf_core.execution.modules import match
from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest
from .capacity import enforce, metrics, serialized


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


def partition(paths, config, rows, labels, target):
    order = module_order(config)
    groups = defaultdict(list)
    n, k = len(paths), min(len(paths), target)
    for name in paths:
        label = labels[name]
        prefix = name.partition('/')[0] if label == '_unowned' and '/' in name else ''
        groups[label, prefix].append(name)
    values = {p: (r['added'] + r['deleted'], int(not r['is_binary']), r['diff_bytes']) for p in paths for r in [rows[p]]}
    totals = [sum(column) for column in zip(*values.values())]
    weights = {p: max([1] + [(n * x + total - 1) // total for x, total in zip(row, totals) if total]) for p, row in values.items()}
    total = sum(weights.values())
    limit = (total + k - 1) // k

    def rank(key):
        label, _ = key
        if label.startswith('module:'):
            return order[label[7:]], key
        return min((order[m.name] for m in config.fact_owners(groups[key][0])), default=len(order)), key

    units, ends, prefix = [], set(), [0]
    for key in sorted(groups, key=rank):
        group = sorted(groups[key], key=lambda p: (os.path.dirname(p), p))
        parts = [group] if sum(weights[p] for p in group) <= limit else [list(g) for _, g in groupby(group, os.path.dirname)]
        for part in parts:
            units.append(part)
            prefix.append(prefix[-1] + sum(weights[p] for p in part))
        ends.add(len(units))
    count = min(k, len(units))
    cuts = [0]
    for j in range(1, count):
        lo, hi = cuts[-1] + 1, len(units) - count + j
        pos = bisect_left(prefix, (j * total + count - 1) // count, lo, hi + 1)
        choices = {min(pos, hi), max(lo, pos - 1)}
        cuts.append(min(choices, key=lambda i: (abs(count * prefix[i] - j * total), i not in ends, i)))
    cuts.append(len(units))
    return [[p for unit in units[a:b] for p in unit] for a, b in zip(cuts, cuts[1:])]


def _verify_plan_invariants(paths, plan):
    seen = set()
    for slot in plan['slots']:
        own = set(slot['paths'])
        if ((paths and not own) or len(own) != len(slot['paths']) or
                (plan['mode'] == 'sharded' and seen & own) or
                (plan['mode'] == 'standard' and own != set(paths))):
            raise MDFError('分片覆盖、互斥或容量异常', code='invalid_review_plan')
        seen.update(own)
    if seen != set(paths):
        raise MDFError('分片覆盖不完整', code='invalid_review_plan')


def plan_review(paths, config, rows, rules, *, roster=None, single=False, max_shards=None, required=False):
    paths = sorted(set(paths))
    enforce(rules)
    roster = roster or {}
    if max_shards is not None:
        if type(max_shards) is not int or max_shards < 1 or single or roster:
            raise MDFError('非法独立分片请求', code='invalid_arguments')
        roster = dict(review_strategy='partition' if max_shards > 1 else 'replicate', reviewers=max_shards)
    strategy = 'replicate' if single else roster.get('review_strategy', 'replicate')
    count = 1 if single or not paths else roster.get('reviewers', 1)
    size = metrics(rows[p] for p in paths)
    overlaps = {}
    labels = {p: bucket(config, p, overlaps) for p in paths}
    if not paths:
        chunks = [[]] if required else []
    elif strategy == 'partition':
        chunks = partition(paths, config, rows, labels, count)
    else:
        chunks = [paths.copy() for _ in range(count)]
    sharded = (strategy == 'partition' and len(chunks) > 1)
    mode = 'sharded' if sharded else 'standard' if chunks else 'skip'
    request = roster.get('models', {}).get('code-review', '')
    models = [m.strip() for m in re.split('[,，、]', request) if m.strip()] or [None]
    slots = []
    for i, chunk in enumerate(chunks):
        buckets = sorted({labels[p] for p in chunk})
        slug = re.sub('[^a-z0-9_-]+', '-', buckets[0].lower()).strip('-')[:40] if buckets else ''
        capacity = metrics(rows[p] for p in chunk)
        slots.append(dict(slot_id=f'r{i+1}', shard_id=f's{i+1:02}-{slug}' if sharded else 'full',
                          paths=chunk, buckets=buckets, modules=sorted({m.name for p in chunk for m in config.fact_owners(p)}),
                          model=models[i % len(models)], shard_digest=digest([(p, rows[p]['diff_sha256']) for p in chunk]), **capacity))
    plan = dict(mode=mode, slots=slots, shared_overlaps=overlaps, effective_strategy=strategy,
                allocation_reason='cohesion' if len(chunks) < count and paths else 'request',
                size=dict(**size, lines=size['diff_lines'], files=len(paths), fixed_overhead_bytes=serialized(rules), reviewers=len(slots)))
    plan['independent_boundary_ids'] = []
    if max_shards is not None:
        plan["max_shards"] = max_shards
    _verify_plan_invariants(paths, plan)
    return plan
