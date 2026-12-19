"""只分配已冻结的路径。按依赖、目录和路径全序连续装箱。"""
from bisect import bisect_left
from itertools import accumulate
import re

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

    def key(path):
        label = labels[path]
        rank = order[label[7:]] if label.startswith('module:') else min(
            (order[m.name] for m in config.fact_owners(path)), default=len(order))
        return rank, label, path

    # 保持依赖和目录顺序。按剩余工作量选最近切点，等距时优先在 module 间切。
    ordered = sorted(paths, key=key)
    weights = [max(1, rows[p]['added'] + rows[p]['deleted'], rows[p]['diff_bytes'] // 64) for p in ordered]
    total = list(accumulate(weights, initial=0))
    chunks = []
    start = 0
    for remaining in range(min(target, len(paths)), 1, -1):
        goal = total[start] + (total[-1] - total[start]) / remaining
        last = len(paths) - remaining + 1
        end = bisect_left(total, goal, start + 1, last)
        if end > start + 1:
            end = min((end, end - 1), key=lambda i: (abs(total[i] - goal), labels[ordered[i-1]] == labels[ordered[i]]))
        chunks.append(ordered[start:end])
        start = end
    return [*chunks, ordered[start:]]


def _verify_plan_invariants(paths, plan):
    seen = set()
    for slot in plan['slots']:
        own = set(slot['paths'])
        if ((paths and not own) or len(own) != len(slot['paths']) or
                (plan['mode'] == 'sharded' and seen & own) or
                (plan['mode'] == 'standard' and own != set(paths))):
            raise MDFError('分片覆盖或互斥异常', code='invalid_review_plan')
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
    overlaps = {}
    labels = {p: bucket(config, p, overlaps) for p in paths}
    if not paths:
        chunks = [[]] if required else []
    elif strategy == 'partition':
        chunks = partition(paths, config, rows, labels, count)
    else:
        chunks = [paths.copy() for _ in range(count)]
    sharded = strategy == 'partition' and len(chunks) > 1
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
                effective_strategy=strategy, auto_switched=False,
                size=dict(**size, lines=size['diff_lines'], files=len(paths), fixed_overhead_bytes=serialized(rules), reviewers=len(slots)))
    _verify_plan_invariants(paths, plan)
    return plan
