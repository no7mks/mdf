"""本地清单、分页签收、汇总与精确文件集合。"""
from mdf_core.hub.envelope import HUB_WRAPPER_BYTES
from mdf_core.lifecycle.delivery_state import digest
from .reviewer_cli import read_json
from .capacity import MAX_BOUNDARY_BYTES, enforce, serialized
from .report import empty_boundary, require, validate_boundary

LIMIT = MAX_BOUNDARY_BYTES - HUB_WRAPPER_BYTES


def indexes(ctx):
    return {**ctx['review_plan'].get('indexes', {}), **ctx.get('commit_indexes', {}), **ctx.get('item_indexes', {})}


def version_file(root, ctx, *, create=False):
    from .local_context import write
    path = root / 'versions.json'
    if ctx['review_plan']['dirty']:
        value = dict(snapshot=ctx['snapshot_digest'], versions=ctx['versions'])
        if create:
            write(path, value)
        require(not path.is_symlink() and read_json(path) == value, '逐路径快照缺失或变化')
    else:
        require(not path.exists(), 'clean 请求不能附加工作树快照')


def index_files(root, ctx, *, create=False):
    from .local_context import write
    require(not root.is_symlink() and (not root.exists() or root.is_dir()), '索引目录无效')
    files = set()
    for key, entries in indexes(ctx).items():
        value = dict(items=entries, sha256=key)
        enforce(value, LIMIT)
        file = root / f'index-{key}.json'
        if create:
            write(file, value)
        require(not file.is_symlink() and read_json(file) == value and digest(entries) == key, '审查索引内容或顺序被修改')
        files.add(file)
    require(set(root.glob('index-*.json')) == files, '审查索引不符')


def compact_items(body, ctx):
    from .interaction import windows
    slot = body['slot']
    items = slot.pop('items')
    slot.pop('paths')
    slot.pop('binary')
    table = []
    for page in windows(items):
        key = digest(page)
        enforce(dict(items=page, sha256=key), LIMIT)
        ctx.setdefault('item_indexes', {})[key] = page
        table.append(dict(first=page[0]['item'], last=page[-1]['item'], sha256=key))
    body['item_pages'] = table
    for name in ('files', 'packages'):
        pages = []
        for values in windows(body['measurement'].pop(name)):
            key = digest(values)
            enforce(dict(items=values, sha256=key), LIMIT)
            ctx.setdefault('item_indexes', {})[key] = values
            pages.append(key)
        body['measurement'][name + '_indexes'] = pages


def compact_evidence(body, ctx):
    from .interaction import windows
    import json
    raw = json.dumps(body.pop('commit_evidence'), ensure_ascii=False)
    chunks = [raw[i:i + 12000] for i in range(0, len(raw), 12000)]
    keys = []
    for chunk in windows(chunks):
        key = digest(chunk)
        ctx.setdefault('commit_indexes', {})[key] = chunk
        keys.append(key)
    body['commit_evidence'] = dict(left=body['left'], head=body['head'], indexes=keys, sha256=digest(raw))


def page_index(ctx, batches):
    from .local_context import seal
    if len(batches) == 1:
        return batches[0]
    packet = dict(rules_sha256=ctx['rules_sha256'], plan_sha256=ctx['review_plan']['plan_sha256'],
                  total_pages=len(batches), pages=[p['packet_sha256'] for p in batches])
    limit = MAX_BOUNDARY_BYTES - ctx.get('hub_overhead', {}).get('boundary_index', 0)
    if serialized(dict(packet, packet_sha256='0' * 64)) > limit:
        packet['pages_sha256'] = digest(packet.pop('pages'))
    return seal(packet, limit)


def check_inputs(root, boundary):
    expected = set()
    if boundary:
        packet, batches = boundary
        expected.add(root / 'boundary-packet.json')
        require(read_json(root / 'boundary-packet.json') == packet, '边界输入失效')
        if len(batches) > 1:
            for page in batches:
                file = root / f"boundary-{page['page_index']}.json"
                expected.add(file)
                require(read_json(file) == page, '分页输入失效')
    require(set(root.glob('boundary-*.json')) == expected, '边界输入文件集合不符')


def validate_page(ctx, row, page, number):
    from .dispatch import budget
    reserve = ctx.get('hub_overhead', {}).get('boundary', 0)
    budget(page, MAX_BOUNDARY_BYTES, reserve)
    reopened = validate_boundary(ctx, row, page['expected_boundary_ids'], page['assigned_previous_findings'])
    for finding in row['findings']:
        if finding['id'] not in reopened:
            require(finding['id'] == f"r{page['round_number']}-boundary-f{number}", '跨页 finding 序号不连续')
            number += 1
    return number


def bind_boundary(ctx, page, raw, number):
    """主会话先验原始对象，仅为本地副本追加页绑定。"""
    number = validate_page(ctx, raw, page, number)
    require(not raw['incomplete'], '边界审查尚未完成')
    bound = dict(raw, packet_sha256=page['packet_sha256'])
    if page['total_pages'] > 1:
        bound['page_index'] = page['page_index']
    return bound, number


def aggregate_pages(ctx, pages, rows):
    result = empty_boundary(ctx)
    require(len(rows) == len(pages), '分页回执数量不符')
    number = 1
    for page, raw in zip(pages, rows):
        row = dict(raw)
        require(row.pop('packet_sha256', None) == page['packet_sha256'] and row.pop('page_index', None) == page['page_index']
                and not row.get('incomplete'), '分页回执失效')
        number = validate_page(ctx, row, page, number)
        result['executed'] = True
        result['independence_degraded'] |= row['independence_degraded']
        for key in ('checks', 'findings', 'previous_findings', 'incomplete'):
            if key in result:
                result[key].extend(row[key])
    return result


def boundary_result(root, ctx, boundary, expected, aggregate):
    check_inputs(root, boundary)
    if not boundary:
        return empty_boundary(ctx)
    reports = root / 'reports'
    packet, pages = boundary
    expected.add('boundary')
    summary = reports / 'boundary.json'
    if len(pages) == 1:
        result = read_json(summary)
        require(result.pop('packet_sha256', None) == packet['packet_sha256'] and not result.get('incomplete'), '边界回执失效')
        return result
    names = [f'boundary-{i+1}' for i in range(len(pages))]
    expected.update(names)
    rows = [read_json(reports / (key + '.json')) for key in names]
    result = aggregate_pages(ctx, pages, rows)
    sealed = dict(result, packet_sha256=packet['packet_sha256'])
    if aggregate and not summary.exists():
        from .local_context import write
        write(summary, sealed)
    require(read_json(summary) == sealed, '边界汇总不符')
    return result
